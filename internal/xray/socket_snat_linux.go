//go:build linux

package xray

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"os"
	"slices"
	"syscall"
	"time"

	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

const (
	ctGet = unix.NFNL_SUBSYS_CTNETLINK<<8 | nl.IPCTNL_MSG_CT_GET
	ctNew = unix.NFNL_SUBSYS_CTNETLINK<<8 | nl.IPCTNL_MSG_CT_NEW

	// Status bits from linux/netfilter/nf_conntrack_common.h.
	ctSeenReply = 1 << 1
	ctConfirmed = 1 << 3
	ctSourceNAT = 1 << 4
	ctDestNAT   = 1 << 5
	ctDying     = 1 << 9
	ctTupleZone = 3 // CTA_TUPLE_ZONE
)

var errNoLoopbackSNAT = errors.New("no confirmed loopback source translation for the API connection")

func tcpSNATRequest(client, server netip.AddrPort) *nl.NetlinkRequest {
	request := nl.NewNetlinkRequest(ctGet, unix.NLM_F_REQUEST)
	request.AddData(&nl.Nfgenmsg{NfgenFamily: unix.AF_INET, Version: nl.NFNETLINK_V0})
	tuple := nl.NewRtAttr(nl.CTA_TUPLE_ORIG|int(nl.NLA_F_NESTED), nil)
	ip := nl.NewRtAttrChild(tuple, nl.CTA_TUPLE_IP|int(nl.NLA_F_NESTED), nil)
	nl.NewRtAttrChild(ip, nl.CTA_IP_V4_SRC, client.Addr().AsSlice())
	nl.NewRtAttrChild(ip, nl.CTA_IP_V4_DST, server.Addr().AsSlice())
	proto := nl.NewRtAttrChild(tuple, nl.CTA_TUPLE_PROTO|int(nl.NLA_F_NESTED), nil)
	nl.NewRtAttrChild(proto, nl.CTA_PROTO_NUM, []byte{unix.IPPROTO_TCP})
	nl.NewRtAttrChild(proto, nl.CTA_PROTO_SRC_PORT, binary.BigEndian.AppendUint16(nil, client.Port()))
	nl.NewRtAttrChild(proto, nl.CTA_PROTO_DST_PORT, binary.BigEndian.AppendUint16(nil, server.Port()))
	request.AddData(tuple)
	return request
}

func lookupLoopbackSNAT(ctx context.Context, conn *net.TCPConn, client, server netip.AddrPort) (netip.AddrPort, error) {
	if err := ctx.Err(); err != nil {
		return netip.AddrPort{}, err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return netip.AddrPort{}, errors.New("missing conntrack lookup deadline")
	}
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, unix.NETLINK_NETFILTER)
	if err != nil {
		return netip.AddrPort{}, err
	}
	file := os.NewFile(uintptr(fd), "conntrack")
	defer file.Close()

	// A goroutine may run on a thread in another network namespace after dialing.
	cookie, err := unix.GetsockoptUint64(fd, unix.SOL_SOCKET, unix.SO_NETNS_COOKIE)
	if err != nil {
		return netip.AddrPort{}, err
	}
	rawTCP, err := conn.SyscallConn()
	if err != nil {
		return netip.AddrPort{}, err
	}
	var tcpCookie uint64
	var cookieErr error
	if err := rawTCP.Control(func(tcpFD uintptr) {
		tcpCookie, cookieErr = unix.GetsockoptUint64(int(tcpFD), unix.SOL_SOCKET, unix.SO_NETNS_COOKIE)
	}); err != nil {
		return netip.AddrPort{}, err
	}
	if cookieErr != nil || cookie == 0 || cookie != tcpCookie {
		return netip.AddrPort{}, errors.New("could not verify the API connection network namespace")
	}

	kernel := &unix.SockaddrNetlink{Family: unix.AF_NETLINK}
	if err := unix.Bind(fd, kernel); err != nil {
		return netip.AddrPort{}, err
	}
	bound, err := unix.Getsockname(fd)
	if err != nil {
		return netip.AddrPort{}, err
	}
	portID := bound.(*unix.SockaddrNetlink).Pid
	request := tcpSNATRequest(client, server)
	if err := file.SetReadDeadline(deadline); err != nil {
		return netip.AddrPort{}, err
	}
	stop := context.AfterFunc(ctx, func() { _ = file.SetReadDeadline(time.Now()) })
	defer stop()
	if err := unix.Sendto(fd, request.Serialize(), 0, kernel); err != nil {
		return netip.AddrPort{}, err
	}

	socket, err := file.SyscallConn()
	if err != nil {
		return netip.AddrPort{}, err
	}
	var buf [4096]byte
	var n, flags int
	var from unix.Sockaddr
	var readErr error
	if err := socket.Read(func(fd uintptr) bool {
		n, _, flags, from, readErr = unix.Recvmsg(int(fd), buf[:], nil, unix.MSG_DONTWAIT)
		return !errors.Is(readErr, unix.EAGAIN) && !errors.Is(readErr, unix.EINTR)
	}); err != nil {
		return netip.AddrPort{}, err
	}
	if err := ctx.Err(); err != nil {
		return netip.AddrPort{}, err
	}
	if readErr != nil {
		return netip.AddrPort{}, readErr
	}
	sender, ok := from.(*unix.SockaddrNetlink)
	if !ok || sender.Pid != 0 || sender.Groups != 0 || flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 {
		return netip.AddrPort{}, errors.New("invalid conntrack response sender or size")
	}
	return parseSNATResponse(buf[:n], request.Seq, portID, client, server)
}

func parseSNATResponse(raw []byte, seq, portID uint32, client, server netip.AddrPort) (netip.AddrPort, error) {
	bad := errors.New("invalid conntrack response")
	messages, err := syscall.ParseNetlinkMessage(raw)
	if err != nil || len(messages) != 1 {
		return netip.AddrPort{}, bad
	}
	msg := messages[0]
	// A targeted CT_GET can return CT_NEW with the kernel's MULTI flag set.
	if msg.Header.Seq != seq || msg.Header.Pid != portID || int(msg.Header.Len) != len(raw) {
		return netip.AddrPort{}, bad
	}
	if msg.Header.Type == unix.NLMSG_ERROR && len(msg.Data) >= 4 {
		code := int32(binary.NativeEndian.Uint32(msg.Data))
		if code < 0 && code >= -4095 {
			if errno := unix.Errno(-code); errno == unix.ENOENT {
				return netip.AddrPort{}, errNoLoopbackSNAT
			} else {
				return netip.AddrPort{}, errno
			}
		}
	}
	if msg.Header.Type != ctNew || len(msg.Data) < nl.SizeofNfgenmsg ||
		msg.Data[0] != unix.AF_INET || msg.Data[1] != nl.NFNETLINK_V0 {
		return netip.AddrPort{}, bad
	}
	attr, ok := conntrackAttrs(msg.Data[nl.SizeofNfgenmsg:], nl.CTA_TUPLE_ORIG, nl.CTA_TUPLE_REPLY, nl.CTA_STATUS, nl.CTA_ZONE)
	if !ok || len(attr[nl.CTA_STATUS]) != 4 {
		return netip.AddrPort{}, bad
	}
	if !defaultConntrackZone(attr[nl.CTA_ZONE]) {
		return netip.AddrPort{}, errNoLoopbackSNAT
	}
	status := binary.BigEndian.Uint32(attr[nl.CTA_STATUS])
	const required = ctSeenReply | ctConfirmed | ctSourceNAT
	if status&required != required || status&(ctDestNAT|ctDying) != 0 {
		return netip.AddrPort{}, errNoLoopbackSNAT
	}
	origSrc, origDst, ok := conntrackTCP4Tuple(attr[nl.CTA_TUPLE_ORIG])
	if !ok || origSrc != client || origDst != server {
		return netip.AddrPort{}, errNoLoopbackSNAT
	}
	replySrc, replyDst, ok := conntrackTCP4Tuple(attr[nl.CTA_TUPLE_REPLY])
	if !ok || replySrc != server || replyDst == client ||
		!(replyDst.Addr().IsGlobalUnicast() || replyDst.Addr().IsLoopback()) {
		return netip.AddrPort{}, errNoLoopbackSNAT
	}
	return replyDst, nil
}

func conntrackAttrs(raw []byte, want ...uint16) (map[uint16][]byte, bool) {
	attrs, err := nl.ParseRouteAttr(raw)
	if err != nil {
		return nil, false
	}
	values := make(map[uint16][]byte, len(want))
	length := 0
	for _, attr := range attrs {
		length += (int(attr.Attr.Len) + 3) &^ 3
		typ := attr.Attr.Type & nl.NLA_TYPE_MASK
		if slices.Contains(want, typ) {
			if _, duplicate := values[typ]; duplicate || len(attr.Value) == 0 {
				return nil, false
			}
			values[typ] = attr.Value
		}
	}
	return values, length == len(raw)
}

func defaultConntrackZone(value []byte) bool {
	return value == nil || (len(value) == 2 && binary.BigEndian.Uint16(value) == 0)
}

func conntrackTCP4Tuple(raw []byte) (netip.AddrPort, netip.AddrPort, bool) {
	var zero netip.AddrPort
	attrs, ok := conntrackAttrs(raw, nl.CTA_TUPLE_IP, nl.CTA_TUPLE_PROTO, ctTupleZone)
	if !ok || !defaultConntrackZone(attrs[ctTupleZone]) {
		return zero, zero, false
	}
	ips, ok := conntrackAttrs(attrs[nl.CTA_TUPLE_IP], nl.CTA_IP_V4_SRC, nl.CTA_IP_V4_DST)
	if !ok || len(ips[nl.CTA_IP_V4_SRC]) != 4 || len(ips[nl.CTA_IP_V4_DST]) != 4 {
		return zero, zero, false
	}
	proto, ok := conntrackAttrs(attrs[nl.CTA_TUPLE_PROTO], nl.CTA_PROTO_NUM, nl.CTA_PROTO_SRC_PORT, nl.CTA_PROTO_DST_PORT)
	if !ok || len(proto[nl.CTA_PROTO_NUM]) != 1 || proto[nl.CTA_PROTO_NUM][0] != unix.IPPROTO_TCP ||
		len(proto[nl.CTA_PROTO_SRC_PORT]) != 2 || len(proto[nl.CTA_PROTO_DST_PORT]) != 2 {
		return zero, zero, false
	}
	src := netip.AddrPortFrom(netip.AddrFrom4([4]byte(ips[nl.CTA_IP_V4_SRC])), binary.BigEndian.Uint16(proto[nl.CTA_PROTO_SRC_PORT]))
	dst := netip.AddrPortFrom(netip.AddrFrom4([4]byte(ips[nl.CTA_IP_V4_DST])), binary.BigEndian.Uint16(proto[nl.CTA_PROTO_DST_PORT]))
	return src, dst, src.Port() != 0 && dst.Port() != 0 && !src.Addr().IsUnspecified() && !dst.Addr().IsUnspecified()
}
