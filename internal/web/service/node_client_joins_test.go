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
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// The values of a client that only joins another inbound are the node's to keep, unless they changed here.
func TestPushNamesTheClientsThatOnlyJoin(t *testing.T) {
	inbound := func(tag string, port int, remark, client string) model.Inbound {
		ib := identityInbound(tag, port, remark, "", 0)
		ib.Settings = `{"decryption":"none","clients":[` + client + `]}`
		return ib
	}
	n := newSyncedNodeOf(t, "data/first/10", "all", nil,
		inbound("in-443-tcp", 443, "one", subscriberEntry("joins", oursUUID, "sub-joins")),
		inbound("in-444-tcp", 444, "two", subscriberEntry("other", heldUUID, "sub-other")),
		inbound("in-445-tcp", 445, "three", subscriberEntry("third", "44444444-4444-4444-8444-444444444444", "sub-third")))
	// Entries of older builds and of API callers can lack values the client's record has.
	n.remote.change(1, func(row *model.Inbound) {
		row.Settings = `{"decryption":"none","clients":[{"email":"joins","id":"` + oursUUID + `","enable":true}]}`
	})
	n.sequence++
	n.sync()
	clients := &ClientService{}
	attach := func(remark string) {
		t.Helper()
		if _, err := clients.AttachByEmail(n.svc, "joins", []int{n.row(remark).Id}); err != nil {
			t.Fatal(err)
		}
	}
	pushed := func(want ...string) {
		t.Helper()
		n.joined, n.clientCalls = nil, nil
		n.sync()
		if slices.Sort(n.joined); !slices.Equal(n.joined, want) || len(n.clientCalls) > 0 {
			t.Fatalf("pushed %q and per client %q, want %q", n.joined, n.clientCalls, want)
		}
		n.sync()
	}

	n.clientCalls = nil
	attach("two")
	if len(n.clientCalls) > 0 {
		t.Fatalf("the node got %q, which claims the values of the client", n.clientCalls)
	}
	pushed("two:joins")

	n.setStatus("offline")
	record := lookupClientRecord(t, "joins")
	edited := *record.ToClient()
	edited.TotalGB = 5 << 30
	if _, err := clients.UpdateByEmail(n.svc, "joins", edited, 0); err != nil {
		t.Fatal(err)
	}
	attach("three")
	n.setStatus("online")
	pushed("one:", "three:", "two:")

	// Made again under its name and subscription, a client gets the limits it is made with on all its inbounds.
	n.setStatus("offline")
	n.add("four", 446, "55555555-5555-4555-8555-555555555555")
	again := *record.ToClient()
	again.TotalGB = 7 << 30
	if _, err := clients.Create(n.svc, &ClientCreatePayload{Client: again, InboundIds: []int{n.row("four").Id}}); err != nil {
		t.Fatal(err)
	}
	n.setStatus("online")
	pushed("four:", "one:", "three:", "two:")

	// The node's admin deleted an inbound that is edited here, so its clients join the one that is made again.
	n.remote.mu.Lock()
	delete(n.remote.rows, n.row("two").Id)
	n.remote.mu.Unlock()
	n.edit("two", func(ib *model.Inbound) { ib.Remark = "two again" })
	pushed("two again:other,joins")
}

// The node's admin can have given the client another name or subscription since the panel last heard of it.
func TestClientJoinsUnderWhatItIsCalledHere(t *testing.T) {
	const pushed = `{"email":"joins","id":"` + oursUUID + `","subId":"sub-joins","enable":true,"totalGB":1000}`
	entry := func(email, subID string) string {
		return fmt.Sprintf(`{"email":%q,"id":%q,"subId":%q,"enable":true,"totalGB":5000}`, email, oursUUID, subID)
	}
	for name, tc := range map[string]struct {
		here, onIt string
		want       []string
		// unnamed is a push that claims all it lists.
		unnamed bool
	}{
		"renamed":                            {entry("renamed", "sub-joins"), "", []string{"renamed 5000 sub-joins"}, false},
		"another subscription":               {entry("joins", "sub-changed"), "", []string{"joins 5000 sub-changed"}, false},
		"renamed and added there too":        {entry("renamed", "sub-joins"), entry("renamed", "sub-joins"), []string{"renamed 5000 sub-joins"}, false},
		"added there too":                    {entry("joins", "sub-joins"), strings.Replace(entry("joins", "sub-joins"), "{", `{"flow":"xtls-rprx-vision",`, 1), []string{"joins 5000 sub-joins xtls-rprx-vision"}, false},
		"added there too, unnamed push":      {entry("joins", "sub-joins"), entry("joins", "sub-joins"), []string{"joins 5000 sub-joins"}, true},
		"another client of the subscription": {subscriberEntry("sibling", heldUUID, "sub-joins"), "", []string{"joins 1000 sub-joins"}, false},
	} {
		for _, existing := range []bool{true, false} {
			if tc.onIt != "" && !existing {
				continue
			}
			t.Run(fmt.Sprintf("%s, existing inbound %t", name, existing), func(t *testing.T) {
				setupConflictDB(t)
				inbound := func(port int, clients string) *model.Inbound {
					ib := identityInbound(fmt.Sprintf("in-%d-tcp", port), port, "in", "", 0)
					ib.UserId, ib.Settings = 1, `{"decryption":"none","clients":[`+clients+`]}`
					return &ib
				}
				add := func(ib *model.Inbound) int {
					t.Helper()
					stored, _, err := (&InboundService{}).AddInbound(ib)
					if err != nil {
						t.Fatal(err)
					}
					return stored.Id
				}
				add(inbound(41001, tc.here))
				push, svc := inbound(41002, pushed), &InboundService{FromNodeSync: true, MasterGuid: "master"}
				push.JoinedClients = []string{"joins"}
				var err error
				if existing {
					push.Id = add(inbound(41002, tc.onIt))
					push.RosterScoped, push.NamesChanges, push.ChangedClients = true, !tc.unnamed, []string{"joins"}
					_, _, err = svc.UpdateInbound(push)
				} else {
					_, _, err = svc.AddInbound(push)
				}
				if err != nil {
					t.Fatal(err)
				}
				var stored model.Inbound
				if err := database.GetDB().Where("port = 41002").Take(&stored).Error; err != nil {
					t.Fatal(err)
				}
				clients, err := ParseInboundSettingsClients(stored.Settings)
				if err != nil {
					t.Fatal(err)
				}
				got := make([]string, 0, len(clients))
				for _, c := range clients {
					got = append(got, strings.TrimSpace(fmt.Sprintf("%s %d %s %s", c.Email, c.TotalGB, c.SubID, c.Flow)))
				}
				if !slices.Equal(got, tc.want) {
					t.Fatalf("the inbound has %q, want %q", got, tc.want)
				}
			})
		}
	}
}

// An edit made on the node between reading a joining client and storing the push must not be undone by it.
func TestPushIsRefusedWhenAJoiningClientChangesMeanwhile(t *testing.T) {
	for _, existing := range []bool{true, false} {
		t.Run(fmt.Sprintf("existing inbound %t", existing), func(t *testing.T) {
			setupConflictDB(t)
			inbound := func(port int, clients string) *model.Inbound {
				ib := identityInbound(fmt.Sprintf("in-%d-tcp", port), port, "in", "", 0)
				ib.UserId, ib.Settings = 1, `{"decryption":"none","clients":[`+clients+`]}`
				return &ib
			}
			if _, _, err := (&InboundService{}).AddInbound(inbound(41001, subscriberEntry("joins", oursUUID, "sub-joins"))); err != nil {
				t.Fatal(err)
			}
			push, svc := inbound(41002, subscriberEntry("joins", oursUUID, "sub-joins")), &InboundService{FromNodeSync: true, MasterGuid: "master"}
			push.JoinedClients = []string{"joins"}
			send := func() error { _, _, err := svc.AddInbound(push); return err }
			if existing {
				stored, _, err := (&InboundService{}).AddInbound(inbound(41002, ""))
				if err != nil {
					t.Fatal(err)
				}
				push.Id, push.RosterScoped, push.NamesChanges, push.ChangedClients = stored.Id, true, true, []string{"joins"}
				send = func() error { _, _, err := svc.UpdateInbound(push); return err }
			}
			db := database.GetDB()
			const edit = "test:edit_joining_client"
			var once sync.Once
			if err := db.Callback().Query().After("gorm:query").Register(edit, func(tx *gorm.DB) {
				if _, records := tx.Statement.Dest.(*[]*model.ClientRecord); !records || !strings.Contains(tx.Statement.SQL.String(), "EXISTS") {
					return
				}
				once.Do(func() {
					if err := db.Model(&model.ClientRecord{}).Where("email = ?", "joins").Update("total_gb", 7000).Error; err != nil {
						t.Error(err)
					}
				})
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Callback().Query().Remove(edit) })
			if err := send(); !errors.Is(err, errPushOutrun) {
				t.Fatalf("push: %v, want %v", err, errPushOutrun)
			}
		})
	}
}

// A switched-off inbound and a cut-off client are sent at once, with the whole inbound and whoever just joined it.
func TestInboundSentAtOnceNamesWhoJoins(t *testing.T) {
	for name, send := range map[string]func(*testing.T, *syncedNode){
		"inbound switched off": func(t *testing.T, n *syncedNode) {
			if _, err := n.svc.SetInboundEnable(n.row("two").Id, false); err != nil {
				t.Fatal(err)
			}
		},
		"quota reached": func(t *testing.T, n *syncedNode) {
			if err := database.GetDB().Model(&xray.ClientTraffic{}).Where("email = ?", "two").
				Updates(map[string]any{"total": 100, "up": 200}).Error; err != nil {
				t.Fatal(err)
			}
			if _, _, err := n.svc.AddTraffic(nil, nil); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := newSyncedNodeOf(t, "data/first/10", "all", nil,
				identityInbound("in-443-tcp", 443, "joins", oursUUID, 0), identityInbound("in-444-tcp", 444, "two", heldUUID, 0))
			n.sync()
			if _, err := (&ClientService{}).AttachByEmail(n.svc, "joins", []int{n.row("two").Id}); err != nil {
				t.Fatal(err)
			}
			n.joined = nil
			send(t, n)
			if want := []string{"two:joins"}; !slices.Equal(n.joined, want) {
				t.Fatalf("pushed %q, want %q", n.joined, want)
			}
		})
	}
}

// What the panel knows of a client can be older than what the node's admin set there.
func TestNodeKeepsItsVersionOfAClientThatJoins(t *testing.T) {
	const (
		ssKey    = "MDEyMzQ1Njc4OWFiY2RlZg=="
		trojan   = `{"clients":[%s]}`
		ss2022   = `{"method":"2022-blake3-aes-128-gcm","password":"` + ssKey + `","network":"tcp","clients":[%s]}`
		older    = `{"email":"joins","subId":"sub-joins","enable":true,"totalGB":1000,"password":%q,"flow":"","limitIp":1}`
		here     = `{"email":"joins","subId":"sub-joins","enable":true,"totalGB":5000,"password":"new-secret","expiryTime":1900000000000,"comment":"ours"}`
		stranger = `{"email":"stranger","subId":"sub-stranger","enable":true,"password":"MDEyMzQ1Njc4OWFiY2RlZg=="}`
	)
	for _, tc := range []struct {
		name     string
		protocol model.Protocol
		settings string
		joined   []string
		pushed   string
		password string
		total    int64
	}{
		{"joins", model.Trojan, trojan, []string{"joins"}, "old-secret", "new-secret", 5000},
		{"joins where its password does not fit", model.Shadowsocks, ss2022, []string{"joins"}, ssKey, ssKey, 5000},
		{"was changed by the panel", model.Trojan, trojan, nil, "old-secret", "old-secret", 1000},
	} {
		for _, existing := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, existing inbound %t", tc.name, existing), func(t *testing.T) {
				setupConflictDB(t)
				svc := &InboundService{FromNodeSync: true, MasterGuid: "master"}
				inbound := func(port int, protocol model.Protocol, settings string) *model.Inbound {
					return &model.Inbound{
						UserId: 1, Tag: fmt.Sprintf("in-%d-tcp", port), Port: port, Protocol: protocol, Enable: true,
						Settings: settings, StreamSettings: `{"network":"tcp"}`,
					}
				}
				add := func(svc *InboundService, port int, protocol model.Protocol, settings string) *model.Inbound {
					t.Helper()
					stored, _, err := svc.AddInbound(inbound(port, protocol, settings))
					if err != nil {
						t.Fatal(err)
					}
					return stored
				}
				add(&InboundService{}, 41001, model.Trojan, fmt.Sprintf(trojan, here))
				push := inbound(41002, tc.protocol, fmt.Sprintf(tc.settings, stranger+","+fmt.Sprintf(older, tc.pushed)))
				push.JoinedClients = append(tc.joined, "stranger")
				var err error
				if existing {
					push.Id = add(&InboundService{}, 41002, tc.protocol, fmt.Sprintf(tc.settings, "")).Id
					push.RosterScoped, push.NamesChanges, push.ChangedClients = true, true, []string{"joins", "stranger"}
					_, _, err = svc.UpdateInbound(push)
				} else {
					_, _, err = svc.AddInbound(push)
				}
				if err != nil {
					t.Fatal(err)
				}
				var stored model.Inbound
				if err := database.GetDB().Where("port = 41002").Take(&stored).Error; err != nil {
					t.Fatal(err)
				}
				entry, record := inboundClientByEmail(t, stored.Id, "joins"), lookupClientRecord(t, "joins")
				if entry.Password != tc.password || entry.TotalGB != tc.total || record.TotalGB != tc.total || record.Password != "new-secret" {
					t.Fatalf("on the inbound %q with a quota of %d, record %q with %d", entry.Password, entry.TotalGB, record.Password, record.TotalGB)
				}
				if tc.joined != nil && (entry.ExpiryTime != 1900000000000 || entry.LimitIP != 0 || record.Comment != "ours") {
					t.Fatalf("deadline %d, ip limit %d, comment %q are not this panel's", entry.ExpiryTime, entry.LimitIP, record.Comment)
				}
				if other := inboundClientByEmail(t, stored.Id, "stranger"); other.Password == "" {
					t.Fatal("a client that is not here did not come as pushed")
				}
			})
		}
	}
}
