package service

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// seedDriftedClient links one client to two inbounds and replaces the settings of the second.
func seedDriftedClient(t *testing.T, email string, port int, onNode bool, secondSettings string) (model.ClientRecord, [2]int) {
	t.Helper()
	client := model.Client{Email: email, ID: "11111111-1111-1111-1111-111111111111", SubID: "sub-" + email, Enable: true}
	settings := clientsSettings(t, []model.Client{client})
	first := mkInbound(t, port, model.VLESS, settings)
	second := mkInbound(t, port+1, model.VLESS, settings)
	if onNode {
		second = mkNodeInbound(t, port+2, model.VLESS, settings)
	}
	for _, ib := range []*model.Inbound{first, second} {
		if err := (&ClientService{}).SyncInbound(nil, ib.Id, []model.Client{client}); err != nil {
			t.Fatal(err)
		}
	}
	mkTraffic(t, first.Id, email, 1, 1, 0, 0, true)
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", second.Id).Update("settings", secondSettings).Error; err != nil {
		t.Fatal(err)
	}
	return lookupClientRecord(t, email), [2]int{first.Id, second.Id}
}

// seedLocalDrift leaves the client on a local inbound with these settings, alone or beside one on a node that
// still holds it, and returns the id of the local one.
func seedLocalDrift(t *testing.T, email string, port int, besideNode bool, settings string) (model.ClientRecord, int) {
	t.Helper()
	setupBulkDB(t)
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
	t.Cleanup(func() { runtime.SetManager(nil) })
	rec, ids := seedDriftedClient(t, email, port, false, settings)
	if besideNode {
		node := mkNodeInbound(t, port+10, model.VLESS, settings)
		if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", ids[0]).Update("node_id", *node.NodeID).Error; err != nil {
			t.Fatal(err)
		}
	} else if _, err := (&ClientService{}).Detach(&InboundService{}, rec.Id, []int{ids[0]}); err != nil {
		t.Fatal(err)
	}
	return rec, ids[1]
}

func TestAClientMissingFromTheSettingsOfAnInboundCanBeTakenOffIt(t *testing.T) {
	removals := map[string]func(rec model.ClientRecord, inboundID int) error{
		"detach": func(rec model.ClientRecord, inboundID int) error {
			_, err := (&ClientService{}).Detach(&InboundService{}, rec.Id, []int{inboundID})
			return err
		},
		"bulk detach": func(rec model.ClientRecord, inboundID int) error {
			res, _, err := (&ClientService{}).BulkDetach(&InboundService{}, []string{rec.Email}, []int{inboundID})
			if err == nil && (len(res.Detached) != 1 || len(res.Errors) != 0) {
				err = fmt.Errorf("result %+v", res)
			}
			return err
		},
	}
	for name, remove := range removals {
		for _, onNode := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s node=%t", name, onNode), func(t *testing.T) {
				setupBulkDB(t)
				rec, ids := seedDriftedClient(t, "drift@detach", 21100, onNode, `{"clients":[],"decryption":"none"}`)
				if err := remove(rec, ids[1]); err != nil {
					t.Fatal(err)
				}
				left, err := (&ClientService{}).GetInboundIdsForRecord(rec.Id)
				if err != nil || len(left) != 1 || left[0] != ids[0] {
					t.Fatalf("still on inbounds %v (%v), want only %d", left, err, ids[0])
				}
			})
		}
	}

	t.Run("delete", func(t *testing.T) {
		setupBulkDB(t)
		rec, _ := seedDriftedClient(t, "drift@delete", 21110, false, `{"clients":[],"decryption":"none"}`)
		if _, err := (&ClientService{}).Delete(&InboundService{}, rec.Id, false); err != nil {
			t.Fatal(err)
		}
		var rows int64
		if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", rec.Email).Count(&rows).Error; err != nil || rows != 0 {
			t.Fatalf("%d records left (%v) of a deleted client", rows, err)
		}
	})
}

// The switch belongs to the client, so its usage row and record follow it once any inbound did.
func TestBulkEnableKeepsTheClientAndItsInboundsTogether(t *testing.T) {
	for _, onNode := range []bool{false, true} {
		for _, tc := range []struct {
			name, second string
			changed      int
		}{
			{"missing from one inbound", `{"clients":[],"decryption":"none"}`, 1},
			{"one inbound fails", `{"clients":"broken","decryption":"none"`, 0},
		} {
			t.Run(fmt.Sprintf("%s node=%t", tc.name, onNode), func(t *testing.T) {
				setupBulkDB(t)
				svc, inboundSvc := &ClientService{}, &InboundService{}
				rec, ids := seedDriftedClient(t, "switch@drift", 21120, onNode, tc.second)
				for _, enable := range []bool{false, true} {
					res, _, err := svc.BulkSetEnable(inboundSvc, []string{rec.Email}, enable)
					if err != nil {
						t.Fatal(err)
					}
					if res.Changed != tc.changed || len(res.Skipped) != 1-tc.changed {
						t.Errorf("enable=%t: result %+v, want %d changed", enable, res, tc.changed)
					}
					inbound := jsonClientEnable(t, inboundSvc, ids[0], rec.Email)
					usage := trafficOf(t, rec.Email).Enable
					record := recordEnableOf(t, svc, rec.Email)
					if inbound != enable || usage != enable || record != enable {
						t.Fatalf("enable=%t: inbound %t, usage row %t, record %t", enable, inbound, usage, record)
					}
				}
			})
		}
	}
}

func TestBulkAdjustReachesAClientMissingFromOneInbound(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	rec, ids := seedDriftedClient(t, "adjust@drift", 21140, false, `{"clients":[],"decryption":"none"}`)
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("id = ?", rec.Id).Update("total_gb", 1000).Error; err != nil {
		t.Fatal(err)
	}
	limitHwid := 3
	res, _, err := svc.BulkAdjust(&InboundService{}, []string{rec.Email}, 0, 500, "", &limitHwid, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Adjusted != 1 || len(res.Skipped) != 0 {
		t.Fatalf("result %+v, want one adjusted client and none skipped", res)
	}
	got := lookupClientRecord(t, rec.Email)
	if peer := inboundClientByEmail(t, ids[0], rec.Email); peer.TotalGB != 1500 || got.TotalGB != 1500 || got.LimitHwid != 3 {
		t.Fatalf("quota %d on the inbound and %d on the record, device limit %d; want 1500, 1500, 3", peer.TotalGB, got.TotalGB, got.LimitHwid)
	}
}

// TestTheCoreLosesAClientItsInboundSettingsDoNotServe: Xray reads its users from the links and records,
// so it goes on serving a client the settings lost, or hold as switched off, until its config is rebuilt.
func TestTheCoreLosesAClientItsInboundSettingsDoNotServe(t *testing.T) {
	svc, inboundSvc := &ClientService{}, &InboundService{}
	writes := map[string]func(rec model.ClientRecord, inboundID int) (bool, error){
		"detach": func(rec model.ClientRecord, inboundID int) (bool, error) {
			return svc.Detach(inboundSvc, rec.Id, []int{inboundID})
		},
		"bulk detach": func(rec model.ClientRecord, inboundID int) (bool, error) {
			_, restart, err := svc.BulkDetach(inboundSvc, []string{rec.Email}, []int{inboundID})
			return restart, err
		},
		"delete": func(rec model.ClientRecord, _ int) (bool, error) { return svc.Delete(inboundSvc, rec.Id, false) },
		"bulk delete": func(rec model.ClientRecord, _ int) (bool, error) {
			_, restart, err := svc.BulkDelete(inboundSvc, []string{rec.Email}, false)
			return restart, err
		},
		"bulk disable": func(rec model.ClientRecord, _ int) (bool, error) {
			_, restart, err := svc.BulkSetEnable(inboundSvc, []string{rec.Email}, false)
			return restart, err
		},
	}
	for name, write := range writes {
		for state, settings := range map[string]string{
			"lost": `{"clients":[],"decryption":"none"}`,
			"off":  `{"clients":[{"email":"drift@core","id":"11111111-1111-1111-1111-111111111111","enable":false}],"decryption":"none"}`,
		} {
			for _, served := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s %s served=%t", name, state, served), func(t *testing.T) {
					setupBulkDB(t)
					rec, ids := seedDriftedClient(t, "drift@core", 21160, false, settings)
					if _, err := svc.Detach(inboundSvc, rec.Id, []int{ids[0]}); err != nil {
						t.Fatal(err)
					}
					if !served {
						if err := database.GetDB().Model(&model.ClientRecord{}).Where("id = ?", rec.Id).Update("enable", false).Error; err != nil {
							t.Fatal(err)
						}
					}
					restart, err := write(rec, ids[1])
					if err != nil {
						t.Fatal(err)
					}
					if restart != served {
						t.Errorf("a new config is asked for: %t, want %t", restart, served)
					}
				})
			}
		}
	}
}

// TestAnEditReachesAClientItsInboundSettingsDoNotServe: the edit failed with "empty client ID" where the
// settings had lost the client, and left the core serving it where they already had it switched off.
func TestAnEditReachesAClientItsInboundSettingsDoNotServe(t *testing.T) {
	svc, inboundSvc := &ClientService{}, &InboundService{}
	for state, settings := range map[string]string{
		"lost": `{"clients":[],"decryption":"none"}`,
		"off":  `{"clients":[{"email":"drift@edit","id":"11111111-1111-1111-1111-111111111111","subId":"sub-drift@edit","enable":false}],"decryption":"none"}`,
	} {
		for _, besideNode := range []bool{false, true} {
			for _, served := range []bool{true, false} {
				for _, body := range []string{`{"enable":false}`, `{"enable":false,"totalGB":1000}`} {
					t.Run(fmt.Sprintf("%s besideNode=%t served=%t %s", state, besideNode, served, body), func(t *testing.T) {
						rec, inboundID := seedLocalDrift(t, "drift@edit", 21180, besideNode, settings)
						db := database.GetDB()
						if !served {
							if err := db.Model(&model.ClientRecord{}).Where("id = ?", rec.Id).Update("enable", false).Error; err != nil {
								t.Fatal(err)
							}
						}

						restart, err := svc.UpdateByEmailJSON(inboundSvc, rec.Email, []byte(body))
						if err != nil {
							t.Fatal(err)
						}
						if restart != served {
							t.Errorf("a new config is asked for: %t, want %t", restart, served)
						}
						entry, record := inboundClientByEmail(t, inboundID, rec.Email), lookupClientRecord(t, rec.Email)
						want := int64(0)
						if strings.Contains(body, "totalGB") {
							want = 1000
						}
						if entry.Enable || entry.TotalGB != want || record.Enable || record.TotalGB != want {
							t.Errorf("settings: enable %t, quota %d; record: enable %t, quota %d; want false and %d",
								entry.Enable, entry.TotalGB, record.Enable, record.TotalGB, want)
						}
					})
				}
			}
		}
	}
}

// TestTheBotReachesAClientItsInboundSettingsDoNotServe: the Telegram bot answered "disabled" for a client the
// core went on serving, or failed to find it, where the inbound settings had lost it or held it as off.
func TestTheBotReachesAClientItsInboundSettingsDoNotServe(t *testing.T) {
	svc, inboundSvc := &ClientService{}, &InboundService{}
	for state, settings := range map[string]string{
		"lost": `{"clients":[],"decryption":"none"}`,
		"off":  `{"clients":[{"email":"drift@bot","id":"11111111-1111-1111-1111-111111111111","subId":"sub-drift@bot","enable":false}],"decryption":"none"}`,
	} {
		for _, besideNode := range []bool{false, true} {
			t.Run(fmt.Sprintf("disable %s besideNode=%t", state, besideNode), func(t *testing.T) {
				rec, inboundID := seedLocalDrift(t, "drift@bot", 21200, besideNode, settings)
				enabled, restart, err := svc.ToggleClientEnableByEmail(inboundSvc, rec.Email)
				if err != nil {
					t.Fatal(err)
				}
				entry, record := inboundClientByEmail(t, inboundID, rec.Email), lookupClientRecord(t, rec.Email)
				if enabled || !restart || entry.Enable || record.Enable {
					t.Errorf("on %t, new config asked for %t, settings on %t, record on %t; want it off everywhere and a new config",
						enabled, restart, entry.Enable, record.Enable)
				}
			})
			t.Run(fmt.Sprintf("limit %s besideNode=%t", state, besideNode), func(t *testing.T) {
				rec, inboundID := seedLocalDrift(t, "drift@bot", 21200, besideNode, settings)
				if _, err := svc.ResetClientIpLimitByEmail(inboundSvc, rec.Email, 3); err != nil {
					t.Fatal(err)
				}
				entry, record := inboundClientByEmail(t, inboundID, rec.Email), lookupClientRecord(t, rec.Email)
				if !entry.Enable || entry.LimitIP != 3 || !record.Enable || record.LimitIP != 3 {
					t.Errorf("settings: on %t, limit %d; record: on %t, limit %d; want on and 3",
						entry.Enable, entry.LimitIP, record.Enable, record.LimitIP)
				}
			})
		}
	}
}

// TestMendingADriftKeepsWhatTheInboundHadForTheClient: an edit in the bot put a client back with the password
// of its record and the flow of another inbound, so the links already handed out for this one stopped working.
func TestMendingADriftKeepsWhatTheInboundHadForTheClient(t *testing.T) {
	const email = "own@drift"
	svc, inboundSvc := &ClientService{}, &InboundService{}
	edits := map[string]func() error{
		"bot": func() error {
			_, err := svc.ResetClientIpLimitByEmail(inboundSvc, email, 3)
			return err
		},
		"panel": func() error {
			_, err := svc.UpdateByEmailJSON(inboundSvc, email, []byte(`{"limitIp":3}`))
			return err
		},
	}
	for name, edit := range edits {
		for _, onNode := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s onNode=%t", name, onNode), func(t *testing.T) {
				setupBulkDB(t)
				cipher := func(method, key string) string {
					return fmt.Sprintf(`{"method":%q,"password":%q,"network":"tcp","clients":[]}`, method, key)
				}
				withFlow := mkInbound(t, 21220, model.VLESS, `{"clients":[],"decryption":"none"}`)
				withoutFlow := mkInbound(t, 21221, model.VLESS, `{"clients":[],"decryption":"none"}`)
				short := mkInbound(t, 21222, model.Shadowsocks, cipher("2022-blake3-aes-128-gcm", "MTIzNDU2Nzg5MDEyMzQ1Ng=="))
				long := mkInbound(t, 21223, model.Shadowsocks, cipher("2022-blake3-aes-256-gcm", coreCheckKey))
				if onNode {
					long = mkNodeInbound(t, 21224, model.Shadowsocks, cipher("2022-blake3-aes-256-gcm", coreCheckKey))
				}
				db := database.GetDB()
				if err := db.Model(&model.Inbound{}).Where("id IN ?", []int{withFlow.Id, withoutFlow.Id}).
					Update("stream_settings", `{"network":"tcp","security":"reality"}`).Error; err != nil {
					t.Fatal(err)
				}
				if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
					Client:     model.Client{Email: email, SubID: "sub-own", Enable: true, Flow: "xtls-rprx-vision"},
					InboundIds: []int{withFlow.Id, withoutFlow.Id, short.Id, long.Id},
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := svc.UpdateByEmailJSON(inboundSvc, email, []byte(`{"flow":""}`), withoutFlow.Id); err != nil {
					t.Fatal(err)
				}
				lost := map[int]model.Client{}
				for _, ib := range []*model.Inbound{withoutFlow, short, long} {
					lost[ib.Id] = inboundClientByEmail(t, ib.Id, email)
					if err := db.Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("settings", ib.Settings).Error; err != nil {
						t.Fatal(err)
					}
				}
				rec := lookupClientRecord(t, email)

				if err := edit(); err != nil {
					t.Fatal(err)
				}
				for id, had := range lost {
					got := inboundClientByEmail(t, id, email)
					if got.Password != had.Password || got.Flow != had.Flow || got.LimitIP != 3 {
						t.Errorf("inbound %d has password %q, flow %q and limit %d, want %q, %q and 3", id, got.Password, got.Flow, got.LimitIP, had.Password, had.Flow)
					}
				}
				if after := lookupClientRecord(t, email); after.Password != rec.Password {
					t.Errorf("the record has password %q, want %q", after.Password, rec.Password)
				}
			})
		}
	}
}

// TestAnEditClosesADriftTheSettingsAlreadyAnswer: with the client off in settings the panel itself wrote, switching
// it off changes nothing there. The edit stopped at that, and the record and usage row kept it running for good.
func TestAnEditClosesADriftTheSettingsAlreadyAnswer(t *testing.T) {
	const email = "answered@drift"
	svc, inboundSvc := &ClientService{}, &InboundService{}
	offs := map[string]func() error{
		"bot": func() error {
			_, _, err := svc.ToggleClientEnableByEmail(inboundSvc, email)
			return err
		},
		"panel": func() error {
			_, err := svc.UpdateByEmailJSON(inboundSvc, email, []byte(`{"enable":false}`))
			return err
		},
	}
	for name, switchOff := range offs {
		for _, protocol := range []model.Protocol{model.VLESS, model.WireGuard} {
			t.Run(name+" "+string(protocol), func(t *testing.T) {
				setupBulkDB(t)
				settings := `{"clients":[],"decryption":"none"}`
				if protocol == model.WireGuard {
					settings = wgServerSettings()
				}
				ib := mkInbound(t, 21260, protocol, settings)
				if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
					Client: model.Client{Email: email, SubID: "sub-answered", Enable: true}, InboundIds: []int{ib.Id},
				}); err != nil {
					t.Fatal(err)
				}
				db := database.GetDB()
				for range 2 {
					if err := switchOff(); err != nil {
						t.Fatal(err)
					}
					if entry, record, usage := inboundClientByEmail(t, ib.Id, email), lookupClientRecord(t, email), trafficOf(t, email); entry.Enable || record.Enable || usage.Enable {
						t.Fatalf("switched off, but on in the settings %t, the record %t, the usage row %t", entry.Enable, record.Enable, usage.Enable)
					}
					for _, table := range []string{"clients", "client_traffics"} {
						if err := db.Table(table).Where("email = ?", email).Update("enable", true).Error; err != nil {
							t.Fatal(err)
						}
					}
				}
			})
		}
	}
}

// TestSwitchingOnReachesTheCoreWhenTheSettingsAlreadySayOn: Xray was built without a client whose record is off,
// so settings that need no change are no reason to leave it out.
func TestSwitchingOnReachesTheCoreWhenTheSettingsAlreadySayOn(t *testing.T) {
	const email = "answered@drift"
	svc, inboundSvc := &ClientService{}, &InboundService{}
	ons := map[string]func() (bool, error){
		"bot": func() (bool, error) {
			_, needRestart, err := svc.ToggleClientEnableByEmail(inboundSvc, email)
			return needRestart, err
		},
		"panel": func() (bool, error) {
			return svc.UpdateByEmailJSON(inboundSvc, email, []byte(`{"enable":true}`))
		},
	}
	for name, switchOn := range ons {
		for _, tc := range []struct {
			name     string
			protocol model.Protocol
			off      []string
		}{
			{"VLESS", model.VLESS, []string{"clients", "client_traffics"}},
			{"VLESS with the record alone off", model.VLESS, []string{"clients"}},
			{"WireGuard", model.WireGuard, []string{"clients", "client_traffics"}},
		} {
			t.Run(name+" "+tc.name, func(t *testing.T) {
				setupBulkDB(t)
				core := &recordingBatchRuntime{}
				useTestRuntimeManager(t).SetLocalRuntimeOverride(core)
				settings := `{"clients":[],"decryption":"none"}`
				if tc.protocol == model.WireGuard {
					settings = wgServerSettings()
				}
				ib := mkInbound(t, 21261, tc.protocol, settings)
				if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
					Client: model.Client{Email: email, SubID: "sub-answered", Enable: true}, InboundIds: []int{ib.Id},
				}); err != nil {
					t.Fatal(err)
				}
				// A save of its own brings the settings to the form the next one compares with.
				if _, err := svc.UpdateByEmailJSON(inboundSvc, email, []byte(`{"comment":"settled"}`)); err != nil {
					t.Fatal(err)
				}
				for _, table := range tc.off {
					if err := database.GetDB().Table(table).Where("email = ?", email).Update("enable", false).Error; err != nil {
						t.Fatal(err)
					}
				}
				core.resetCounts()
				needRestart, err := switchOn()
				if err != nil {
					t.Fatal(err)
				}
				if entry, record, usage := inboundClientByEmail(t, ib.Id, email), lookupClientRecord(t, email), trafficOf(t, email); !entry.Enable || !record.Enable || !usage.Enable {
					t.Fatalf("switched on, but on in the settings %t, the record %t, the usage row %t", entry.Enable, record.Enable, usage.Enable)
				}
				if !needRestart && len(core.addedEmails) == 0 {
					t.Error("the core neither got the client nor a new config")
				}
			})
		}
	}
}

// Two inbounds are written at the same time, and the first to finish switches on the rows both are judged by.
func TestSwitchingOnReachesTheCoreAfterAnotherInboundSwitchedTheRows(t *testing.T) {
	const email = "second@drift"
	svc, inboundSvc := &ClientService{}, &InboundService{}
	for name, switchOn := range map[string]func() (bool, error){
		"bot": func() (bool, error) {
			_, needRestart, err := svc.SetClientEnableByEmail(inboundSvc, email, true)
			return needRestart, err
		},
		"panel": func() (bool, error) {
			return svc.UpdateByEmailJSON(inboundSvc, email, []byte(`{"enable":true}`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			setupBulkDB(t)
			useTestRuntimeManager(t).SetLocalRuntimeOverride(&recordingBatchRuntime{})
			tunnel := mkInbound(t, 21262, model.WireGuard, wgServerSettings())
			vless := mkInbound(t, 21263, model.VLESS, `{"clients":[],"decryption":"none"}`)
			if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
				Client: model.Client{Email: email, SubID: "sub-second", Enable: true}, InboundIds: []int{tunnel.Id, vless.Id},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.UpdateByEmailJSON(inboundSvc, email, []byte(`{"comment":"settled"}`)); err != nil {
				t.Fatal(err)
			}
			push := &ClientService{FromNodeSync: true, MasterGuid: "master"}
			if _, err := push.UpdateByEmailJSON(inboundSvc, email, []byte(`{"enable":false}`), tunnel.Id); err != nil {
				t.Fatal(err)
			}
			if entry, record := inboundClientByEmail(t, vless.Id, email), lookupClientRecord(t, email); !entry.Enable || record.Enable {
				t.Fatalf("seed: on in the settings %t, in the record %t; want true, false", entry.Enable, record.Enable)
			}

			held := beginInboundClientMutation(vless.Id)
			var needRestart bool
			done := make(chan error, 1)
			go func() {
				var err error
				needRestart, err = switchOn()
				done <- err
			}()
			for deadline := time.Now().Add(5 * time.Second); !lookupClientRecord(t, email).Enable; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					held.close()
					t.Fatalf("the tunnel never switched the record on: %v", <-done)
				}
			}
			held.close()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if !needRestart {
				t.Error("no new config was asked for, and the core was built without the client")
			}
		})
	}
}
