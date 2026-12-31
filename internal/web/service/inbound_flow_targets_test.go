package service

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const flowTargetTestEncryption = `{"clients":[],"decryption":"mlkem768x25519plus.native.0rtt.G3cdPSd1-NnlpTbWNSM5vHsT5VNzWfFzYSKwbUMnV1Y"}`

func TestInboundFlowTargetsCapabilityMatrixAndMissingIDs(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	const reality = `{"network":"tcp","security":"reality"}`
	cases := []struct {
		name     string
		protocol model.Protocol
		stream   string
		settings string
		mutate   func(*model.Inbound)
		want     bool
	}{
		{name: "vless tcp reality", protocol: model.VLESS, stream: reality, settings: `{"clients":[],"decryption":"none"}`, want: true},
		{name: "vless raw tls", protocol: model.VLESS, stream: `{"network":"raw","security":"tls"}`, settings: `{"clients":[],"decryption":"none"}`, want: true},
		{name: "vless raw none", protocol: model.VLESS, stream: `{"network":"raw","security":"none"}`, settings: `{"clients":[],"decryption":"none"}`},
		{name: "vless ws tls", protocol: model.VLESS, stream: `{"network":"ws","security":"tls"}`, settings: `{"clients":[],"decryption":"none"}`},
		{name: "vless ws vlessenc", protocol: model.VLESS, stream: `{"network":"ws","security":"none"}`, settings: flowTargetTestEncryption, want: true},
		{name: "vless xhttp vlessenc", protocol: model.VLESS, stream: `{"network":"xhttp","security":"none"}`, settings: flowTargetTestEncryption, want: true},
		{name: "vless xdrive vlessenc", protocol: model.VLESS, stream: `{"network":"xdrive","security":"none"}`, settings: flowTargetTestEncryption},
		{name: "vless disabled flow on reality", protocol: model.VLESS, stream: reality, settings: `{"clients":[],"decryption":"none"}`, mutate: func(ib *model.Inbound) { ib.DisableFlow = true }},
		{name: "vless disabled inbound still capable", protocol: model.VLESS, stream: reality, settings: `{"clients":[],"decryption":"none"}`, mutate: func(ib *model.Inbound) { ib.Enable = false }, want: true},
		{name: "vmess tcp tls", protocol: model.VMESS, stream: `{"network":"tcp","security":"tls"}`, settings: `{"clients":[]}`},
		{name: "wireguard", protocol: model.WireGuard, settings: `{"clients":[]}`},
	}
	ids := make([]int, 0, len(cases))
	want := make(map[int]bool, len(cases))
	byID := make(map[int]struct {
		name string
		ib   *model.Inbound
	}, len(cases))
	var disabledInboundID int
	for i, tc := range cases {
		ib := &model.Inbound{
			UserId: 2, Tag: "flow-target-" + tc.name, Remark: tc.name, Port: 20000 + i,
			Protocol: tc.protocol, Settings: tc.settings, StreamSettings: tc.stream, Enable: true,
		}
		if tc.mutate != nil {
			tc.mutate(ib)
		}
		if err := db.Create(ib).Error; err != nil {
			t.Fatalf("create %s: %v", tc.name, err)
		}
		if tc.name == "vless disabled inbound still capable" {
			disabledInboundID = ib.Id
		}
		ids = append(ids, ib.Id)
		want[ib.Id] = tc.want
		byID[ib.Id] = struct {
			name string
			ib   *model.Inbound
		}{tc.name, ib}
	}
	unselectedID := seedFlowTargetInbound(t, "unselected", model.VLESS, reality, `{"clients":[],"decryption":"none"}`)

	// The panel-wide lookup must ignore user scope and never return unselected rows.
	targets, errs := (&InboundService{}).GetInboundFlowTargets(ids)
	if len(errs) != 0 {
		t.Fatalf("errs = %v, want none", errs)
	}
	if len(targets) != len(ids) {
		t.Fatalf("targets = %d, want %d", len(targets), len(ids))
	}
	if _, found := targets[unselectedID]; found {
		t.Errorf("unselected inbound %d appeared in targets", unselectedID)
	}
	for _, id := range ids {
		got, ok := targets[id]
		if !ok {
			t.Fatalf("target %d missing", id)
		}
		entry := byID[id]
		if got.Remark != entry.name || got.Protocol != entry.ib.Protocol || got.FlowCapable != want[id] {
			t.Errorf("%s target = %+v, want remark %q protocol %q capable %v", entry.name, got, entry.name, entry.ib.Protocol, want[id])
		}
	}
	var disabled model.Inbound
	if err := db.First(&disabled, disabledInboundID).Error; err != nil {
		t.Fatal(err)
	}
	if disabled.Enable {
		t.Error("flow lookup auto-enabled a disabled inbound")
	}

	missingID := 999999
	targets, errs = (&InboundService{}).GetInboundFlowTargets([]int{ids[0], missingID})
	if len(targets) != 1 || targets[ids[0]].Id != ids[0] {
		t.Fatalf("targets = %+v, want only %d", targets, ids[0])
	}
	if !errors.Is(errs[missingID], gorm.ErrRecordNotFound) {
		t.Errorf("missing err = %v, want record not found", errs[missingID])
	}
}

func seedFlowTargetInbound(t *testing.T, name string, protocol model.Protocol, stream, settings string) int {
	t.Helper()
	ib := &model.Inbound{Tag: "flow-target-" + name, Remark: name, Port: 20999, Protocol: protocol, Settings: settings, StreamSettings: stream, Enable: true}
	if err := database.GetDB().Create(ib).Error; err != nil {
		t.Fatalf("create inbound %s: %v", name, err)
	}
	return ib.Id
}

func TestInboundFlowTargetsZeroIDsAndNilDB(t *testing.T) {
	targets, errs := inboundFlowTargets(nil, nil)
	if len(targets) != 0 || len(errs) != 0 {
		t.Fatalf("zero ids = (%v, %v), want empty without touching a database", targets, errs)
	}
	targets, errs = inboundFlowTargets(nil, []int{7, 8})
	if len(targets) != 0 {
		t.Fatalf("nil DB targets = %v, want none", targets)
	}
	for _, id := range []int{7, 8} {
		if !errors.Is(errs[id], gorm.ErrInvalidDB) {
			t.Errorf("nil DB err[%d] = %v, want gorm.ErrInvalidDB", id, errs[id])
		}
	}
}

func TestInboundFlowTargetsReadsOnlySelectedIDsAndRefreshesOnRevision(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	reality := &model.Inbound{
		Tag: "flow-reads-reality", Remark: "reality", Port: 21001, Protocol: model.VLESS,
		StreamSettings: `{"network":"tcp","security":"reality"}`, Settings: `{"clients":[],"decryption":"none"}`, Enable: true,
	}
	ws := &model.Inbound{
		Tag: "flow-reads-ws", Remark: "ws", Port: 21002, Protocol: model.VLESS,
		StreamSettings: `{"network":"ws","security":"tls"}`, Settings: `{"clients":[],"decryption":"none"}`, Enable: true,
	}
	unselected := &model.Inbound{
		Tag: "flow-reads-unselected", Remark: "unselected", Port: 21003, Protocol: model.VLESS,
		StreamSettings: `{"network":"tcp","security":"reality"}`, Settings: `{"clients":[],"decryption":"none","padding":"` + strings.Repeat("x", 4096) + `"}`, Enable: true,
	}
	for _, ib := range []*model.Inbound{reality, ws, unselected} {
		if err := db.Create(ib).Error; err != nil {
			t.Fatalf("create %s: %v", ib.Tag, err)
		}
	}
	var mu sync.Mutex
	var fullReads [][]string
	var allReads [][]string
	const hook = "test:track_inbound_flow_target_settings"
	if err := db.Callback().Row().After("gorm:row").Register(hook, func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Error != nil {
			return
		}
		sql := strings.ToLower(tx.Statement.SQL.String())
		if !strings.Contains(sql, "inbounds") {
			return
		}
		vars := make([]string, len(tx.Statement.Vars))
		for i, v := range tx.Statement.Vars {
			vars[i] = fmt.Sprint(v)
		}
		mu.Lock()
		defer mu.Unlock()
		allReads = append(allReads, vars)
		if strings.Contains(sql, "settings") {
			fullReads = append(fullReads, vars)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Row().Remove(hook) })
	readState := func() ([][]string, [][]string) {
		mu.Lock()
		defer mu.Unlock()
		clone := func(in [][]string) [][]string {
			out := make([][]string, len(in))
			for i := range in {
				out[i] = slices.Clone(in[i])
			}
			return out
		}
		return clone(fullReads), clone(allReads)
	}

	svc := &InboundService{}
	targets, errs := svc.GetInboundFlowTargets([]int{reality.Id, ws.Id})
	if len(errs) != 0 || !targets[reality.Id].FlowCapable || targets[ws.Id].FlowCapable {
		t.Fatalf("initial targets = %+v, errs = %v", targets, errs)
	}
	full, all := readState()
	if len(full) != 1 {
		t.Fatalf("settings reads on first lookup = %d, want one batched read", len(full))
	}
	wantSelected := []string{fmt.Sprint(ws.Id), fmt.Sprint(reality.Id)}
	slices.Sort(wantSelected)
	gotSelected := slices.Clone(full[0])
	slices.Sort(gotSelected)
	if !slices.Equal(gotSelected, wantSelected) {
		t.Fatalf("settings read ids = %v, want only selected %v", full[0], wantSelected)
	}
	for _, vars := range all {
		if slices.Contains(vars, fmt.Sprint(unselected.Id)) {
			t.Fatalf("flow lookup queried unselected inbound %d: %v", unselected.Id, vars)
		}
	}

	if _, errs = svc.GetInboundFlowTargets([]int{reality.Id, ws.Id}); len(errs) != 0 {
		t.Fatalf("second lookup errs = %v", errs)
	}
	if fullAgain, _ := readState(); len(fullAgain) != len(full) {
		t.Fatalf("second lookup read %d settings blobs, want cache hit", len(fullAgain)-len(full))
	}

	if err := db.Model(&model.Inbound{}).Where("id = ?", reality.Id).
		Updates(map[string]any{"stream_settings": `{"network":"ws","security":"tls"}`}).Error; err != nil {
		t.Fatal(err)
	}
	targets, errs = svc.GetInboundFlowTargets([]int{reality.Id, ws.Id})
	if len(errs) != 0 || targets[reality.Id].FlowCapable {
		t.Fatalf("after external change targets = %+v, errs = %v; want reality no longer capable", targets, errs)
	}
	fullAfter, _ := readState()
	if len(fullAfter) != len(full)+1 || !slices.Equal(fullAfter[len(fullAfter)-1], []string{fmt.Sprint(reality.Id)}) {
		t.Fatalf("settings reads after one revision change = %v, want one reread of %d", fullAfter, reality.Id)
	}
}

func TestInboundFlowTargetsReportsQueryErrors(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	id := seedFlowTargetInbound(t, "flow-query-error", model.VLESS, `{"network":"tcp","security":"reality"}`, `{"clients":[],"decryption":"none"}`)
	if err := db.Exec("ALTER TABLE inbounds RENAME TO inbounds_offline").Error; err != nil {
		t.Fatal(err)
	}

	targets, errs := (&InboundService{}).GetInboundFlowTargets([]int{id})
	if len(targets) != 0 {
		t.Fatalf("targets on query failure = %+v, want none", targets)
	}
	if errs[id] == nil || !strings.Contains(errs[id].Error(), "inbounds") {
		t.Fatalf("errs[%d] = %v, want the query error naming inbounds", id, errs[id])
	}
}
