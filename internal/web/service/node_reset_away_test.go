package service

import (
	"fmt"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// A node keeps the counters of a client that is taken off it, and cuts it off by them once it is back.
func TestResetWhileAClientIsOffItsNode(t *testing.T) {
	const email = "a"
	oneReset := func(p *cutOffPanel) error {
		_, err := (&ClientService{}).ResetTrafficByEmail(p.svc, email)
		return err
	}
	for _, tc := range []struct {
		name string
		// elsewhere is whether the client stays on an inbound of this panel.
		elsewhere bool
		reset     func(p *cutOffPanel) error
	}{
		{"on another inbound", true, oneReset},
		{"on no inbound", false, oneReset},
		{"with all clients", true, func(*cutOffPanel) error {
			_, err := (&ClientService{}).ResetAllTraffics()
			return err
		}},
		{"on schedule, which the node missed", true, func(p *cutOffPanel) error {
			_, _, err := (&ClientService{}).BulkResetTrafficFor(p.svc, []string{email}, ResetMissed)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newCutOffPanel(t, true, 0)
			db, svc, reports := database.GetDB(), &ClientService{}, 0
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			tick := func(attached bool) {
				t.Helper()
				must(p.svc.DeliverNodeResets(t.Context(), p.node.Id, p.rt))
				reports++
				ib := identityInbound("in-443-tcp", 443, email, oursUUID, 0)
				ib.Id, ib.CounterEpoch, ib.Settings = 7, 1, `{"clients":[],"decryption":"none"}`
				if attached {
					ib.Settings = `{"clients":[{"email":"a","id":"` + oursUUID + `","enable":true,"subId":"s-a","totalGB":5000}],"decryption":"none"}`
				}
				ib.ClientStats = []xray.ClientTraffic{{Email: email, Enable: p.rt.client < 5000, Up: p.rt.client, Total: 5000, CounterEpoch: p.rt.clientEpoch}}
				_, err := p.svc.SetRemoteTraffic(p.node.Id, &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{&ib}, StructuralRevision: fmt.Sprint(reports)}, false, false)
				must(err)
			}
			tick(true)
			p.rt.client = 4500
			tick(true)

			if tc.elsewhere {
				local := model.Inbound{UserId: 1, Tag: "local", Port: 8443, Protocol: model.VLESS, Enable: true, StreamSettings: `{"network":"tcp"}`, Settings: `{"clients":[],"decryption":"none"}`}
				must(db.Create(&local).Error)
				_, err := svc.AttachByEmail(p.svc, email, []int{local.Id})
				must(err)
			}
			_, err := svc.DetachByEmailMany(p.svc, email, []int{p.ib.Id})
			must(err)
			tick(false)
			must(tc.reset(p))
			tick(false)
			if len(p.rt.told) != 0 {
				t.Fatalf("the node was sent %v for a client it does not have", p.rt.told)
			}
			_, err = svc.AttachByEmail(p.svc, email, []int{p.ib.Id})
			must(err)
			for range 3 {
				must(db.Model(&model.Node{}).Where("id = ?", p.node.Id).Update("config_dirty", false).Error)
				tick(true)
			}
			p.rt.client += 600
			tick(true)
			tick(true)
			if got := readTraffic(t, db, email); !got.Enable || got.Up != 600 || p.rt.client != 600 {
				t.Fatalf("panel: enable=%v used=%d, node: used=%d, want it on with 600 used on both", got.Enable, got.Up, p.rt.client)
			}
		})
	}

	t.Run("deleted meanwhile", func(t *testing.T) {
		p := newCutOffPanel(t, true, 900)
		db := database.GetDB()
		if err := db.Create(&model.NodePendingReset{NodeId: p.node.Id, Email: "gone", QueuedAt: 1, NodeSeen: true}).Error; err != nil {
			t.Fatal(err)
		}
		if err := p.svc.DeliverNodeResets(t.Context(), p.node.Id, p.rt); err != nil {
			t.Fatal(err)
		}
		var left int64
		if err := db.Model(&model.NodePendingReset{}).Count(&left).Error; err != nil || left != 0 || len(p.rt.told) != 0 {
			t.Fatalf("%d resets left and %v sent for a deleted client (%v), want none", left, p.rt.told, err)
		}
	})
}

// Usage that is set by hand to less than a node has counted has to hold on that node as well.
func TestUsageSetByHand(t *testing.T) {
	const email = "a"
	for _, tc := range []struct {
		name             string
		used, set, after int64
		on               bool
		// node is what the node has counted in the end, of which 500 were used after the change.
		node int64
	}{
		{"to less", 4500, 500, 1000, true, 500},
		{"to more", 500, 4000, 4500, true, 1000},
		{"below the quota it was cut off by", 5000, 500, 1000, true, 500},
		{"to its quota", 4500, 5000, 5000, false, 4500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newCutOffPanel(t, true, 0)
			p.limits = true
			p.tick()
			p.rt.client = tc.used
			p.tick()
			if _, _, err := p.svc.AddTraffic(nil, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := (&ClientService{}).SetTrafficByEmail(p.svc, email, tc.set, 0); err != nil {
				t.Fatal(err)
			}
			p.tick()
			if tc.on {
				p.rt.client += 500
			}
			p.tick()
			if _, _, err := p.svc.AddTraffic(nil, nil); err != nil {
				t.Fatal(err)
			}
			got := readTraffic(t, database.GetDB(), email)
			if got.Up != tc.after || got.Enable != tc.on || p.rt.client != tc.node {
				t.Fatalf("panel: used=%d on=%v, node: used=%d, want %d, %v and %d", got.Up, got.Enable, p.rt.client, tc.after, tc.on, tc.node)
			}
			if on := recordEnableOf(t, &ClientService{}, email); on != tc.on {
				t.Fatalf("the client is on = %v, want %v", on, tc.on)
			}
		})
	}
}
