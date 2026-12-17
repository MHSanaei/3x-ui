package nodee2e

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	panelruntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestDepletionCutoffAcrossTwoNodes(t *testing.T) {
	if runtime.GOOS != "linux" || os.Getenv("XUI_NODE_E2E_XRAY_BINARY") == "" {
		t.Skip("requires Linux and a real Xray binary")
	}
	bin := panelBinary(t)
	t.Run("master-first", func(t *testing.T) { runDepletionCutoffAcrossTwoNodes(t, bin, bin, false) })
	t.Run("local-first", func(t *testing.T) { runDepletionCutoffAcrossTwoNodes(t, bin, bin, true) })
	if old := os.Getenv("XUI_NODE_E2E_OLD_BINARY"); old != "" {
		t.Run("legacy-receiver", func(t *testing.T) { runDepletionCutoffAcrossTwoNodes(t, bin, old, false) })
	}
}

func recordDepletionCoreLaunches(t *testing.T, node *panel) string {
	t.Helper()
	core := filepath.Join(node.dir, "bin", xray.GetBinaryName())
	if err := os.Rename(core, core+".real"); err != nil {
		t.Fatal(err)
	}
	const wrapper = `#!/bin/sh
if [ "$1" = "-c" ] || { [ "$1" = "run" ] && [ "$2" != "-test" ]; }; then
	printf '%s\n' "$$" >> "$0.starts"
fi
exec "$0.real" "$@"
`
	if err := os.WriteFile(core, []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	return core + ".starts"
}

func runDepletionCutoffAcrossTwoNodes(t *testing.T, bin, secondBin string, localFirst bool) {
	master := newPanel(t, bin, "cutoff-master")
	nodes := [2]*panel{newPanel(t, bin, "cutoff-first"), newPanel(t, secondBin, "cutoff-second")}
	launchLogs := [2]string{recordDepletionCoreLaunches(t, nodes[0]), recordDepletionCoreLaunches(t, nodes[1])}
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
		policy := "false"
		if localFirst && i == 0 {
			policy = "true"
		}
		configure(node, policy)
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
	before := moveCorePIDs(t, master, nodes[0], nodes[1])
	triggered := [2]time.Time{}
	var cutoffDelay [2]time.Duration
	if localFirst {
		triggered[0] = time.Now()
		nodes[0].call(http.MethodPost, "/panel/api/clients/updateTraffic/"+affected[0], map[string]any{"upload": 2_000_000, "download": 0})
		waitDepletionSessionClosed(t, nodes[0], sessions[0][0])
		cutoffDelay[0] = time.Since(triggered[0])
	}
	for _, node := range nodes {
		enrollTrafficNode(t, master, node)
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

	for i, email := range affected {
		if !localFirst || i != 0 {
			triggered[i] = time.Now()
			master.call(http.MethodPost, "/panel/api/clients/updateTraffic/"+email, map[string]any{"upload": 2_000_000, "download": 0})
		}
	}
	for i, node := range nodes {
		if !localFirst || i != 0 {
			waitDepletionSessionClosed(t, node, sessions[i][0])
			cutoffDelay[i] = time.Since(triggered[i])
		}
		waitDepletionSessionClosed(t, node, sessions[i][1])
		t.Logf("%s: affected session closed within %s of the update; original control session also disconnected", node.name, cutoffDelay[i].Round(time.Millisecond))
		eventually(t, settleTimeout, node.name+" accepts the control client after cutoff", func() (bool, string) {
			conn, err := dialDepletionSession(ports[i], targetPort, control[i])
			if err != nil {
				return false, err.Error()
			}
			_ = conn.Close()
			return true, ""
		})
	}
	after := moveCorePIDs(t, master, nodes[0], nodes[1])
	if before[0] != after[0] || before[1] == after[1] || before[2] == after[2] {
		t.Fatalf("unexpected core replacements: before=%v after=%v", before, after)
	}
	for i, node := range nodes {
		if i != 1 || secondBin == bin {
			var identity struct {
				PanelGuid string
			}
			status := node.call(http.MethodGet, "/panel/api/server/status", nil)
			if err := json.Unmarshal(status, &identity); err != nil || identity.PanelGuid == "" {
				t.Fatalf("%s: missing receiver identity: %v", node.name, err)
			}
			if err := replays[i].ConfirmDepletionCutoff(t.Context(), identity.PanelGuid, []string{affected[i]}); err != nil {
				t.Fatalf("%s: replay cutoff: %v", node.name, err)
			}
		}
		log, err := os.ReadFile(launchLogs[i])
		if err != nil {
			t.Fatal(err)
		}
		starts := len(strings.Fields(string(log)))
		if starts != 2 {
			t.Fatalf("%s: observed %d core launches, want startup plus exactly one replacement", node.name, starts)
		}
		if conn, err := dialDepletionSession(ports[i], targetPort, affected[i]); err == nil {
			_ = conn.Close()
			t.Fatalf("%s: depleted client still authenticated", node.name)
		}
	}
	if got := moveCorePIDs(t, master, nodes[0], nodes[1]); got != after {
		t.Fatalf("replayed cutoff replaced a core: before=%v after=%v", after, got)
	}
}

func waitDepletionSessionClosed(t *testing.T, node *panel, conn net.Conn) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(settleTimeout)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("%s: expected EOF or reset from cutoff, got %v", node.name, err)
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
