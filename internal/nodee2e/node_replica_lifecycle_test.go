package nodee2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestNodeReplicaLifecycleRetiresDetachedManagedClients(t *testing.T) {
	bin := panelBinary(t)
	if os.Getenv("XUI_NODE_E2E_XRAY_BINARY") == "" {
		t.Skip("requires XUI_NODE_E2E_XRAY_BINARY")
	}
	master := newPanel(t, bin, "replica-master")
	slave := newPanel(t, bin, "replica-slave")
	master.start()
	slave.start()

	masterLocalPort := freePort(t)
	master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("master-local", masterLocalPort, nil))

	slavePort1 := freePort(t)
	slavePort2 := freePort(t)
	slave.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("slave-ib-1", slavePort1, nil, vlessClient("standalone-local")))
	slave.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("slave-ib-2", slavePort2, nil))

	// Detach standalone-local directly on slave so it exists as an unattached standalone client.
	slaveIb1, ok := slave.inboundOnPort(slavePort1)
	if !ok {
		t.Fatalf("slave inbound 1 missing")
	}
	slave.call(http.MethodPost, "/panel/api/clients/standalone-local/detach", map[string][]int{"inboundIds": {slaveIb1.Id}})

	// Import an unattached portable client directly on slave (must survive).
	importData, err := json.Marshal([]map[string]any{{
		"client":     map[string]any{"email": "imported-local", "subId": "sub-imported-local", "enable": true},
		"inboundIds": []int{},
	}})
	if err != nil {
		t.Fatal(err)
	}
	slave.call(http.MethodPost, "/panel/api/clients/import", map[string]string{"data": string(importData)})

	enrollTrafficNode(t, master, slave)
	var masterLocalID, ib1ID, ib2ID int
	eventually(t, settleTimeout, "master sees local and adopted slave inbounds", func() (bool, string) {
		ml, ok0 := master.inboundOnPort(masterLocalPort)
		ib1, ok1 := master.inboundOnPort(slavePort1)
		ib2, ok2 := master.inboundOnPort(slavePort2)
		if ok0 {
			masterLocalID = ml.Id
		}
		if ok1 {
			ib1ID = ib1.Id
		}
		if ok2 {
			ib2ID = ib2.Id
		}
		return ok0 && ok1 && ok2, fmt.Sprintf("ok0=%t ok1=%t ok2=%t", ok0, ok1, ok2)
	})

	const (
		singleDel    = "replica-single-del"
		orphanDel    = "replica-orphan-del"
		bulkDel      = "replica-bulk-del"
		inboundDel   = "replica-inbound-del"
		stayDetached = "replica-stay-detached"
		reattached   = "replica-reattached"
	)
	for _, email := range []string{singleDel, orphanDel, bulkDel, stayDetached, reattached} {
		master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
			"client":     map[string]any{"email": email, "subId": "sub-" + email, "enable": true},
			"inboundIds": []int{ib1ID},
		})
	}
	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client":     map[string]any{"email": inboundDel, "subId": "sub-" + inboundDel, "enable": true},
		"inboundIds": []int{ib2ID},
	})

	eventually(t, settleTimeout, "slave receives all managed clients", func() (bool, string) {
		ib1, ok1 := slave.inboundOnPort(slavePort1)
		ib2, ok2 := slave.inboundOnPort(slavePort2)
		return ok1 && ok2 &&
			ib1.client(singleDel) != nil &&
			ib1.client(orphanDel) != nil &&
			ib1.client(bulkDel) != nil &&
			ib1.client(stayDetached) != nil &&
			ib1.client(reattached) != nil &&
			ib2.client(inboundDel) != nil, fmt.Sprintf("ib1=%v ib2=%v", ib1.emails(), ib2.emails())
	})

	// Detach from slave inbound 1; move stayDetached onto master local inbound so
	// it remains detached from slave while delOrphans only deletes orphanDel.
	for _, email := range []string{singleDel, orphanDel, bulkDel, stayDetached, reattached} {
		master.call(http.MethodPost, "/panel/api/clients/"+email+"/detach", map[string][]int{"inboundIds": {ib1ID}})
	}
	master.call(http.MethodPost, "/panel/api/clients/"+stayDetached+"/attach", map[string][]int{"inboundIds": {masterLocalID}})
	master.call(http.MethodPost, fmt.Sprintf("/panel/api/inbounds/del/%d", ib2ID), nil)
	master.call(http.MethodPost, "/panel/api/clients/"+reattached+"/attach", map[string][]int{"inboundIds": {ib1ID}})

	eventually(t, settleTimeout, "detach and inbound delete converge on slave while retaining detached records", func() (bool, string) {
		ib1, ok1 := slave.inboundOnPort(slavePort1)
		_, ok2 := slave.inboundOnPort(slavePort2)
		stayRes, err := slave.try(http.MethodGet, "/panel/api/clients/get/"+stayDetached, nil)
		return ok1 && !ok2 && ib1.client(singleDel) == nil && ib1.client(reattached) != nil && err == nil && stayRes.Success,
			fmt.Sprintf("ok1=%t ok2=%t ib1=%v stay=%v", ok1, ok2, ib1.emails(), stayRes)
	})

	// Explicitly delete detached clients on master via single delete, bulk delete, and delOrphans.
	master.call(http.MethodPost, "/panel/api/clients/del/"+singleDel, nil)
	master.call(http.MethodPost, "/panel/api/clients/del/"+inboundDel, nil)
	master.call(http.MethodPost, "/panel/api/clients/bulkDel", map[string]any{"emails": []string{bulkDel}})
	var orphanRes struct{ Deleted int }
	if err := json.Unmarshal(master.call(http.MethodPost, "/panel/api/clients/delOrphans", nil), &orphanRes); err != nil || orphanRes.Deleted != 1 {
		t.Fatalf("delOrphans = %+v err=%v, want deleted=1", orphanRes, err)
	}

	// Verify slave conditionally retires all four explicitly deleted managed replicas.
	// Allow headroom for slave's 30s coalesced post-detach Xray restart cadence.
	eventually(t, 60*time.Second, "slave retires explicitly deleted managed replicas", func() (bool, string) {
		for _, gone := range []string{singleDel, orphanDel, bulkDel, inboundDel} {
			res, err := slave.try(http.MethodGet, "/panel/api/clients/get/"+gone, nil)
			if err != nil || res.Success {
				return false, fmt.Sprintf("%s still present on slave: res=%+v err=%v", gone, res, err)
			}
		}
		return true, "all retired"
	})

	for _, keep := range []string{"standalone-local", "imported-local", stayDetached, reattached} {
		res, err := slave.try(http.MethodGet, "/panel/api/clients/get/"+keep, nil)
		if err != nil || !res.Success {
			t.Fatalf("client %s should survive on slave: res=%+v err=%v", keep, res, err)
		}
	}

	// Verify master retirement queue drained cleanly.
	masterDB, closeMasterDB := master.openDB(true)
	defer closeMasterDB()
	eventually(t, settleTimeout, "master retirement queue drains", func() (bool, string) {
		var pending int64
		if err := masterDB.Model(&model.NodePendingReplicaRetirement{}).Where("recovery_state = ''").Count(&pending).Error; err != nil {
			t.Fatal(err)
		}
		return pending == 0, fmt.Sprintf("pending=%d", pending)
	})

	// Verify legitimate recreate with the same email works without any permanent blacklist.
	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client":     map[string]any{"email": singleDel, "subId": "sub-" + singleDel + "-v2", "enable": true},
		"inboundIds": []int{ib1ID},
	})
	eventually(t, settleTimeout, "recreated client converges on slave", func() (bool, string) {
		ib1, ok := slave.inboundOnPort(slavePort1)
		return ok && ib1.client(singleDel) != nil, fmt.Sprint(ib1.emails())
	})

	// Verify read-only unattached audit endpoint on slave returns redacted counts with no raw emails.
	auditRaw := slave.call(http.MethodGet, "/panel/api/clients/unattachedAudit?limit=50&includeSummary=true", nil)
	if strings.Contains(string(auditRaw), "standalone-local") || strings.Contains(string(auditRaw), "imported-local") || strings.Contains(string(auditRaw), stayDetached) {
		t.Fatalf("unattachedAudit leaked raw email: %s", auditRaw)
	}
	var audit struct {
		Summary struct {
			TotalUnattached int64            `json:"totalUnattached"`
			CountsByClass   map[string]int64 `json:"countsByClass"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(auditRaw, &audit); err != nil {
		t.Fatalf("decode unattachedAudit: %v (%s)", err, auditRaw)
	}
	if audit.Summary.TotalUnattached < 3 || audit.Summary.CountsByClass["confirmed_managed_replica"] < 1 || audit.Summary.CountsByClass["explicit_local_or_import"] < 2 {
		t.Fatalf("unexpected slave unattachedAudit summary: %+v", audit.Summary)
	}

	// Mixed-version check when baseline binary is provided: unsupported legacy peer
	// must quarantine as unsupported_peer without falling back to unbound delete or starving config sync.
	old := os.Getenv("XUI_NODE_E2E_OLD_BINARY")
	if old == "" {
		return
	}
	legacy := newPanel(t, old, "replica-legacy")
	legacy.start()
	legacyPort := freePort(t)
	legacy.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("legacy-ib", legacyPort, nil))
	enrollTrafficNode(t, master, legacy)

	var legacyIbID int
	eventually(t, settleTimeout, "master adopts legacy inbound", func() (bool, string) {
		ib, ok := master.inboundOnPort(legacyPort)
		if ok {
			legacyIbID = ib.Id
		}
		return ok, fmt.Sprint(legacyPort)
	})
	const legacyEmail = "legacy-detached-client"
	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client":     map[string]any{"email": legacyEmail, "subId": "sub-legacy-detached", "enable": true},
		"inboundIds": []int{legacyIbID},
	})
	eventually(t, settleTimeout, "legacy peer receives client", func() (bool, string) {
		ib, ok := legacy.inboundOnPort(legacyPort)
		return ok && ib.client(legacyEmail) != nil, fmt.Sprint(ib.emails())
	})
	master.call(http.MethodPost, "/panel/api/clients/"+legacyEmail+"/detach", map[string][]int{"inboundIds": {legacyIbID}})
	master.call(http.MethodPost, "/panel/api/clients/del/"+legacyEmail, nil)

	eventually(t, settleTimeout, "master quarantines unsupported legacy peer retirement without dirtying config", func() (bool, string) {
		var row model.NodePendingReplicaRetirement
		err := masterDB.Where("email = ?", legacyEmail).Take(&row).Error
		return err == nil && row.RecoveryState == "unsupported_peer", fmt.Sprintf("err=%v state=%q", err, row.RecoveryState)
	})
	// Adding another client to the legacy peer must still converge cleanly (no config starvation).
	const legacyFollowup = "legacy-followup-client"
	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client":     map[string]any{"email": legacyFollowup, "subId": "sub-legacy-followup", "enable": true},
		"inboundIds": []int{legacyIbID},
	})
	eventually(t, settleTimeout, "legacy peer config still progresses while replica retirement is unsupported", func() (bool, string) {
		ib, ok := legacy.inboundOnPort(legacyPort)
		return ok && ib.client(legacyFollowup) != nil, fmt.Sprint(ib.emails())
	})
}
