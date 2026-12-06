package nodee2e

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	panelruntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func TestDepletionCutoffAcrossTwoNodes(t *testing.T) {
	if runtime.GOOS != "linux" || os.Getenv("XUI_NODE_E2E_XRAY_BINARY") == "" {
		t.Skip("requires Linux and a real Xray binary")
	}
	bin := panelBinary(t)
	master := newPanel(t, bin, "cutoff-master")
	nodes := [2]*panel{newPanel(t, bin, "cutoff-first"), newPanel(t, bin, "cutoff-second")}
	target, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = target.Close() })
	go func() {
		for {
			conn, err := target.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	targetPort := target.Addr().(*net.TCPAddr).Port

	configure := func(p *panel, enabled string) {
		db, closeDB := p.openDB(false)
		defer closeDB()
		for key, value := range map[string]string{
			"restartXrayOnClientDepleted": enabled,
			"restartXrayOnClientDisable":  "false",
		} {
			if err := db.Where(model.Setting{Key: key}).Assign(model.Setting{Value: value}).FirstOrCreate(&model.Setting{}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	configure(master, "true")
	master.start()

	affected := [2]string{"quota-first", "quota-second"}
	control := [2]string{"control-first", "control-second"}
	var replays [2]*panelruntime.Remote
	var ports [2]int
	var sessions [2][2]net.Conn
	for i, node := range nodes {
		configure(node, "false")
		node.allowFixturePayload(targetPort)
		replays[i] = panelruntime.NewRemote(&model.Node{
			Name: node.name, Scheme: "http", Address: "127.0.0.1", Port: node.port,
			BasePath: "/", ApiToken: node.mintToken("cutoff-replay", "node-sync"), AllowPrivateAddress: true,
		}, nil)
		node.start()
		ports[i] = freePort(t)
		client := vlessClient(affected[i])
		client["totalGB"] = 1_000_000
		node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound(node.name, ports[i], nil, client, vlessClient(control[i])))
		enrollTrafficNode(t, master, node)
	}
	for i := range nodes {
		for j, email := range [2]string{affected[i], control[i]} {
			eventually(t, settleTimeout, "open live session for "+nodes[i].name+"/"+email, func() (bool, string) {
				session, err := dialDepletionSession(ports[i], targetPort, email)
				sessions[i][j] = session
				return err == nil, fmt.Sprint(err)
			})
			t.Cleanup(func() { _ = sessions[i][j].Close() })
		}
	}
	eventually(t, settleTimeout, "master adopts both remote inbounds", func() (bool, string) {
		count := 0
		for _, inbound := range master.inbounds() {
			if inbound.NodeID != nil && (inbound.client(affected[0]) != nil || inbound.client(affected[1]) != nil) {
				count++
			}
		}
		return count == len(nodes), fmt.Sprintf("%d adopted", count)
	})

	before := moveCorePIDs(t, master, nodes[0], nodes[1])
	for _, email := range affected {
		master.call(http.MethodPost, "/panel/api/clients/updateTraffic/"+email, map[string]any{"upload": 2_000_000, "download": 0})
	}
	for i, node := range nodes {
		conn := sessions[i][0]
		if err := conn.SetReadDeadline(time.Now().Add(settleTimeout)); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("%s: affected session did not close: %v", node.name, err)
		}
	}
	after := moveCorePIDs(t, master, nodes[0], nodes[1])
	if before[0] != after[0] || before[1] == after[1] || before[2] == after[2] {
		t.Fatalf("unexpected core replacements: before=%v after=%v", before, after)
	}
	for i, node := range nodes {
		if err := replays[i].DropDepletedSessions(t.Context(), []string{affected[i]}); err != nil {
			t.Fatalf("%s: replay cutoff: %v", node.name, err)
		}
		conn, err := dialDepletionSession(ports[i], targetPort, control[i])
		if err != nil {
			t.Fatalf("%s: unaffected client failed to reconnect: %v", node.name, err)
		}
		_ = conn.Close()
		if conn, err := dialDepletionSession(ports[i], targetPort, affected[i]); err == nil {
			_ = conn.Close()
			t.Fatalf("%s: depleted client still authenticated", node.name)
		}
	}
	if got := moveCorePIDs(t, master, nodes[0], nodes[1]); got != after {
		t.Fatalf("replayed cutoff replaced a core: before=%v after=%v", after, got)
	}
}

func dialDepletionSession(inboundPort, targetPort int, email string) (_ net.Conn, err error) {
	conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(inboundPort)), time.Second)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = conn.Close()
		}
	}()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return nil, err
	}
	id := uuid.MustParse(newUUID(email))
	request := append([]byte{0}, id[:]...)
	request = append(request, 0, 1) // no addons, TCP command
	request = binary.BigEndian.AppendUint16(request, uint16(targetPort))
	request = append(request, 1, 127, 0, 0, 1, 'a')
	if _, err := conn.Write(request); err != nil {
		return nil, err
	}
	var response [3]byte
	if _, err := io.ReadFull(conn, response[:]); err != nil {
		return nil, err
	}
	if response != [3]byte{0, 0, 'a'} {
		return nil, fmt.Errorf("unexpected VLESS response %v", response)
	}
	return conn, conn.SetDeadline(time.Time{})
}
