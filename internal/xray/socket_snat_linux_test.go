//go:build linux

package xray

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

func TestLoopbackSNATProofRequiresExactMapping(t *testing.T) {
	client := netip.MustParseAddrPort("127.0.0.1:45678")
	server := netip.MustParseAddrPort("127.0.0.1:38190")
	translated := netip.MustParseAddrPort("192.0.2.11:45120")
	const status = ctSeenReply | ctConfirmed | ctSourceNAT

	for _, tc := range []struct {
		name   string
		change func(*nl.NetlinkRequest, *nl.RtAttr, *nl.RtAttr)
		valid  bool
	}{
		{name: "source address and port translated", valid: true},
		{name: "wrong original port", change: func(req *nl.NetlinkRequest, orig, _ *nl.RtAttr) {
			req.Data[1] = mutateTuple(t, orig, nl.CTA_TUPLE_PROTO, nl.CTA_PROTO_SRC_PORT, []byte{7, 8})
		}},
		{name: "wrong protocol", change: func(req *nl.NetlinkRequest, _, reply *nl.RtAttr) {
			req.Data[2] = mutateTuple(t, reply, nl.CTA_TUPLE_PROTO, nl.CTA_PROTO_NUM, []byte{unix.IPPROTO_UDP})
		}},
		{name: "destination changed", change: func(req *nl.NetlinkRequest, _, reply *nl.RtAttr) {
			req.Data[2] = mutateTuple(t, reply, nl.CTA_TUPLE_PROTO, nl.CTA_PROTO_SRC_PORT, []byte{7, 8})
		}},
		{name: "missing reply", change: func(req *nl.NetlinkRequest, _, _ *nl.RtAttr) {
			req.Data = req.Data[:2]
		}},
		{name: "duplicate original tuple", change: func(req *nl.NetlinkRequest, orig, _ *nl.RtAttr) {
			req.AddData(orig)
		}},
		{name: "unconfirmed", change: func(req *nl.NetlinkRequest, _, _ *nl.RtAttr) {
			req.Data[3] = nl.NewRtAttr(nl.CTA_STATUS, binary.BigEndian.AppendUint32(nil, status&^ctConfirmed))
		}},
		{name: "DNAT flag", change: func(req *nl.NetlinkRequest, _, _ *nl.RtAttr) {
			req.Data[3] = nl.NewRtAttr(nl.CTA_STATUS, binary.BigEndian.AppendUint32(nil, status|ctDestNAT))
		}},
		{name: "wrong zone", change: func(req *nl.NetlinkRequest, _, _ *nl.RtAttr) {
			req.AddData(nl.NewRtAttr(nl.CTA_ZONE, []byte{0, 1}))
		}},
		{name: "wrong sequence", change: func(req *nl.NetlinkRequest, _, _ *nl.RtAttr) {
			req.Seq++
		}},
		{name: "wrong port ID", change: func(req *nl.NetlinkRequest, _, _ *nl.RtAttr) {
			req.Pid++
		}},
		{name: "kernel MULTI flag on one targeted reply", valid: true, change: func(req *nl.NetlinkRequest, _, _ *nl.RtAttr) {
			req.Flags |= unix.NLM_F_MULTI
		}},
		{name: "malformed nested address", change: func(req *nl.NetlinkRequest, _, _ *nl.RtAttr) {
			req.Data[2] = nl.NewRtAttr(nl.CTA_TUPLE_REPLY|int(nl.NLA_F_NESTED), []byte{4, 0, 1})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := tcpSNATRequest(server, translated).Data[1].(*nl.RtAttr)
			reply.Type = nl.CTA_TUPLE_REPLY | nl.NLA_F_NESTED
			req := tcpSNATRequest(client, server)
			req.Type = ctNew
			req.Flags = 0
			req.Pid = 321
			req.AddData(reply)
			req.AddData(nl.NewRtAttr(nl.CTA_STATUS, binary.BigEndian.AppendUint32(nil, status)))
			seq, pid := req.Seq, req.Pid
			if tc.change != nil {
				tc.change(req, req.Data[1].(*nl.RtAttr), reply)
			}
			wire := req.Serialize()
			if got, err := parseSNATResponse(append(append([]byte(nil), wire...), wire...), seq, pid, client, server); err == nil || got.IsValid() {
				t.Fatalf("accepted ambiguous multiple messages: %v, %v", got, err)
			}
			got, err := parseSNATResponse(wire, seq, pid, client, server)
			if tc.valid {
				if err != nil || got != translated {
					t.Fatalf("translated endpoint = %v, %v, want %v", got, err, translated)
				}
			} else if err == nil || got.IsValid() {
				t.Fatalf("accepted malformed or unrelated mapping: %v, %v", got, err)
			}
		})
	}
}

func mutateTuple(t *testing.T, tuple *nl.RtAttr, group, field uint16, replacement []byte) *nl.RtAttr {
	t.Helper()
	data := tuple.Serialize()[4:]
	attrs, ok := conntrackAttrs(data, group)
	if !ok {
		t.Fatal("invalid fixture tuple group")
	}
	fields, ok := conntrackAttrs(attrs[group], field)
	if !ok || len(fields[field]) != len(replacement) {
		t.Fatal("invalid fixture tuple field")
	}
	copy(fields[field], replacement)
	return nl.NewRtAttr(int(tuple.Type), data)
}

func TestDirectTCPPeerDoesNotLookUpConntrack(t *testing.T) {
	for _, address := range []string{"127.0.0.1:0", "[::1]:0"} {
		t.Run(address, func(t *testing.T) {
			ln, err := net.Listen("tcp", address)
			if err != nil {
				t.Skipf("loopback %s unavailable: %v", address, err)
			}
			defer ln.Close()
			conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			accepted, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer accepted.Close()

			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			proof := connectedPeerVerifier{conn: conn.(*net.TCPConn)}
			if err := proof.verify(ctx, os.Getpid(), conn.LocalAddr().(*net.TCPAddr), conn.RemoteAddr().(*net.TCPAddr)); err != nil || proof.checkedSNAT {
				t.Fatalf("direct verification = %v, conntrack lookup attempted = %v", err, proof.checkedSNAT)
			}
		})
	}
}

func TestConntrackSocketLookupHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	orig := netip.MustParseAddrPort("127.0.0.1:45678")
	dst := netip.MustParseAddrPort("127.0.0.1:38190")
	if got, err := lookupLoopbackSNAT(ctx, nil, orig, dst); got.IsValid() || !errors.Is(err, context.Canceled) {
		t.Fatalf("lookup after cancellation = %v, %v", got, err)
	}
}

func TestKernelLoopbackSNATMapping(t *testing.T) {
	mode := os.Getenv("XUI_TEST_XRAY_LOOPBACK_SNAT")
	var expected string
	switch mode {
	case "snat-address", "snat-port", "snat-nondefault-zone":
		expected = "127.0.0.2"
	case "snat-local-address":
		expected = "192.0.2.11"
	default:
		t.Skip("requires the isolated loopback SNAT fixture")
	}

	ln, err := net.Listen("tcp4", "127.0.0.1:38190")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := (&net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 45120}}).DialContext(ctx, "tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	local := client.LocalAddr().(*net.TCPAddr)
	remote := client.RemoteAddr().(*net.TCPAddr)
	orig := netip.AddrPortFrom(local.AddrPort().Addr().Unmap(), uint16(local.Port))
	dst := netip.AddrPortFrom(remote.AddrPort().Addr().Unmap(), uint16(remote.Port))
	peer := server.RemoteAddr().(*net.TCPAddr).AddrPort()
	want := netip.AddrPortFrom(peer.Addr().Unmap(), peer.Port())
	serverLocal := server.LocalAddr().(*net.TCPAddr).AddrPort()
	if orig.Addr() != netip.MustParseAddr("127.0.0.1") ||
		dst != netip.MustParseAddrPort("127.0.0.1:38190") ||
		dst != netip.AddrPortFrom(serverLocal.Addr().Unmap(), serverLocal.Port()) ||
		want.Addr() != netip.MustParseAddr(expected) {
		t.Fatalf("unexpected fixture endpoints: original %v -> %v, accepted %v <- %v", orig, dst, serverLocal, want)
	}
	if mode == "snat-port" {
		if want.Port() == orig.Port() || want.Port() < 30120 || want.Port() > 30135 {
			t.Fatalf("source port did not translate to the fixture range: %v -> %v", orig, want)
		}
	} else if want.Port() != orig.Port() {
		t.Fatalf("address-only fixture changed the source port: %v -> %v", orig, want)
	}
	if err := VerifyConnectedTCPPeer(os.Getpid(), local, remote); !errors.Is(err, ErrXrayEndpointOwnership) {
		t.Fatalf("exact tuple unexpectedly verified: %v", err)
	}
	proof := connectedPeerVerifier{conn: client.(*net.TCPConn)}
	settle, stop := context.WithTimeout(ctx, maxPeerOwnershipSettle)
	defer stop()
	err = proof.verify(settle, os.Getpid(), local, remote)
	if mode == "snat-nondefault-zone" {
		if !errors.Is(err, ErrXrayEndpointOwnership) || !proof.checkedSNAT || proof.translated.IsValid() {
			t.Fatalf("a nondefault-zone flow verified: %v, translation %v", err, proof.translated)
		}
		return
	}
	if err != nil || proof.translated != want {
		t.Fatalf("kernel proof of %v -> %v = %v, %v; accepted peer %v", orig, dst, proof.translated, err, want)
	}
	t.Logf("kernel proved %v -> %v, Xray-side peer %v", orig, dst, want)
}

func TestKernelDirectProofSettlesWithoutNetAdmin(t *testing.T) {
	if os.Getenv("XUI_TEST_XRAY_LOOPBACK_SNAT") != "direct-without-net-admin" {
		t.Skip("requires the isolated fixture without CAP_NET_ADMIN")
	}

	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := ln.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	dial := func() *net.TCPConn {
		t.Helper()
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn.(*net.TCPConn)
	}
	accept := func() {
		t.Helper()
		conn, err := ln.AcceptTCP()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
	}

	dial()
	accept()
	client := dial()
	proof := connectedPeerVerifier{conn: client}
	verify := func() error {
		return proof.verify(ctx, os.Getpid(), client.LocalAddr().(*net.TCPAddr), client.RemoteAddr().(*net.TCPAddr))
	}
	if err := verify(); !errors.Is(err, ErrSocketOwnershipUnavailable) || !errors.Is(err, ErrXrayEndpointOwnership) {
		t.Fatalf("unaccepted connection must retain both missing proofs: %v", err)
	}
	accept()
	if err := verify(); err != nil {
		t.Fatalf("accepted direct connection must verify without conntrack: %v", err)
	}
}
