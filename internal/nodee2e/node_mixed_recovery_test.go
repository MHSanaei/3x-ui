package nodee2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/xtls/xray-core/app/proxyman/command"
	"github.com/xtls/xray-core/proxy/vless"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const mixedDeleteEmail = "mixed-pending-delete@fixture"

type mixedLoadOwner struct {
	panel     *panel
	db        *gorm.DB
	core      *xray.XrayAPI
	inbounds  []model.Inbound
	masterIDs []int
}

func (o mixedLoadOwner) start() {
	o.panel.t.Helper()
	ports := make([]int, 0, len(o.inbounds))
	for _, inbound := range o.inbounds {
		ports = append(ports, inbound.Port)
	}
	o.panel.start(ports...)
}

type mixedLoadFixture struct {
	owners      []mixedLoadOwner
	target      *httptest.Server
	timeout     time.Duration
	blockDelete atomic.Bool
	refused     atomic.Int32
	accounted   []payloadBytes
}

func TestNodeMixedCRUDAndAccountingAfterRestart(t *testing.T) {
	binary := panelBinary(t)
	if os.Getenv("XUI_NODE_E2E_XRAY_BINARY") == "" {
		t.Skip("requires Xray")
	}
	f := newMixedLoadFixture(t, binary, []int{2, 1, 2, 1}, 8, 0, nil)
	f.runPhase(t, "before-restart", 0, 0, 1, time.Second)
	generation := f.prepareRestart(t, true)
	f.runPhase(t, "restart", 2, 2, 2, time.Second)
	f.finishDelete(t, generation)
}

func newMixedLoadFixture(t *testing.T, binary string, shape []int, members, settingsBytes int, launchers [][]string) *mixedLoadFixture {
	t.Helper()
	f := &mixedLoadFixture{target: newPayloadTarget(t), timeout: 3 * settleTimeout, accounted: make([]payloadBytes, len(shape))}
	if settingsBytes != 0 {
		f.timeout = 4 * time.Minute
	}
	clients := make([]model.Client, members)
	for i := range clients {
		email := mixedLoadEmail(i)
		clients[i] = model.Client{Email: email, ID: mixedLoadUUID(email), SubID: email, Enable: true, CreatedAt: 1700000000000, Comment: "x"}
	}
	encode := func() []byte {
		raw, err := json.Marshal(map[string]any{"clients": clients, "decryption": "none"})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	inboundCount := 0
	for _, count := range shape {
		inboundCount += count
	}
	raw := encode()
	if settingsBytes > 0 {
		pad := (settingsBytes/inboundCount - len(raw)) / members
		for i := range clients {
			clients[i].Comment = strings.Repeat("x", max(1, pad+1))
		}
		raw = encode()
		got := len(raw) * inboundCount
		if got < settingsBytes-members*inboundCount || got > settingsBytes {
			t.Fatalf("settings size=%d, want approximately %d", got, settingsBytes)
		}
	}
	for i, count := range shape {
		p := newPanel(t, binary, fmt.Sprintf("mixed-owner-%d", i))
		p.requestTimeout = f.timeout / 2
		if i > 0 && len(launchers) > 0 {
			p.runPrefix = launchers[i-1]
		}
		p.allowFixturePayload(f.target.Listener.Addr().(*net.TCPAddr).Port)
		inbounds := seedMixedLoadOwner(p, clients, string(raw), count)
		var token string
		if i > 0 {
			token = p.mintToken("mixed-load-peer", "node-sync")
		}
		owner := mixedLoadOwner{panel: p, inbounds: inbounds}
		owner.start()
		db, closeDB := p.openDB(true)
		t.Cleanup(closeDB)
		core := &xray.XrayAPI{}
		if err := core.Init(p.corePort); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(core.Close)
		owner.db, owner.core = db, core
		f.owners = append(f.owners, owner)
		if i > 0 {
			f.enroll(t, p, token, i == 1)
		}
	}
	m := f.owners[0].db
	eventually(t, f.timeout, "master adopts the inbound catalog", func() (bool, string) {
		var inbounds []model.Inbound
		err := m.Select("id", "port").Find(&inbounds).Error
		if err != nil || len(inbounds) != inboundCount {
			return false, fmt.Sprintf("inbounds=%d err=%v", len(inbounds), err)
		}
		byPort := make(map[int]int, len(inbounds))
		for _, ib := range inbounds {
			byPort[ib.Port] = ib.Id
		}
		for i := range f.owners {
			owner := &f.owners[i]
			owner.masterIDs = owner.masterIDs[:0]
			for _, ib := range owner.inbounds {
				id := byPort[ib.Port]
				if id == 0 {
					return false, fmt.Sprintf("port %d has not been adopted", ib.Port)
				}
				owner.masterIDs = append(owner.masterIDs, id)
			}
		}
		return true, ""
	})
	f.seedMasterRemoteMemberships(t, string(raw))
	var links int64
	if err := m.Model(&model.ClientInbound{}).Count(&links).Error; err != nil || links != int64(inboundCount*members) {
		t.Fatalf("master memberships=%d want=%d err=%v", links, inboundCount*members, err)
	}
	t.Logf("shape=%v memberships=%d initial_settings_bytes=%d", shape, inboundCount*members, inboundCount*len(raw))
	return f
}

func (f *mixedLoadFixture) seedMasterRemoteMemberships(t *testing.T, settings string) {
	t.Helper()
	// Seed the shared memberships as master desired state after catalog adoption.
	master := f.owners[0].panel
	master.stop()
	db, closeDB := master.openDB(false)
	var clientIDs []int
	if err := db.Model(&model.ClientRecord{}).Pluck("id", &clientIDs).Error; err != nil {
		closeDB()
		t.Fatal(err)
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		links := make([]model.ClientInbound, len(clientIDs))
		for _, remote := range f.owners[1:] {
			for _, id := range remote.masterIDs {
				if err := tx.Model(&model.Inbound{}).Where("id = ?", id).UpdateColumn("settings", settings).Error; err != nil {
					return err
				}
				for i, clientID := range clientIDs {
					links[i] = model.ClientInbound{ClientId: clientID, InboundId: id}
				}
				if err := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(links, 300).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
	closeDB()
	if err != nil {
		t.Fatal(err)
	}
	f.owners[0].start()
}

func mixedLoadEmail(i int) string { return fmt.Sprintf("mixed-member-%05d@fixture", i) }

func mixedLoadUUID(label string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(label)).String()
}

func seedMixedLoadOwner(p *panel, clients []model.Client, settings string, inboundCount int) []model.Inbound {
	p.t.Helper()
	db, closeDB := p.openDB(false)
	defer closeDB()
	var userID int
	if err := db.Table("users").Where("username = ?", "e2e").Pluck("id", &userID).Error; err != nil || userID == 0 {
		p.t.Fatalf("fixture user: id=%d err=%v", userID, err)
	}
	inbounds := make([]model.Inbound, inboundCount)
	for i := range inbounds {
		inbounds[i] = model.Inbound{
			UserId: userID, Protocol: model.VLESS, Tag: fmt.Sprintf("%s-%d", p.name, i), Port: freePort(p.t),
			Enable: true, Settings: settings, StreamSettings: tcpStream, Sniffing: "{}", Remark: p.name,
		}
	}
	if err := db.CreateInBatches(&inbounds, 2).Error; err != nil {
		p.t.Fatal(err)
	}
	records := make([]*model.ClientRecord, len(clients))
	traffic := make([]xray.ClientTraffic, len(clients))
	for i := range clients {
		records[i] = clients[i].ToRecord()
		traffic[i] = xray.ClientTraffic{InboundId: inbounds[0].Id, Email: clients[i].Email, Enable: true}
	}
	if err := db.CreateInBatches(records, 100).Error; err != nil {
		p.t.Fatal(err)
	}
	links := make([]model.ClientInbound, len(records))
	for _, ib := range inbounds {
		for i, record := range records {
			links[i] = model.ClientInbound{ClientId: record.Id, InboundId: ib.Id}
		}
		if err := db.CreateInBatches(links, 300).Error; err != nil {
			p.t.Fatal(err)
		}
	}
	if err := db.CreateInBatches(traffic, 250).Error; err != nil {
		p.t.Fatal(err)
	}
	return inbounds
}

func (f *mixedLoadFixture) enroll(t *testing.T, p *panel, token string, faultTarget bool) {
	t.Helper()
	target, err := url.Parse(p.url())
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oldDelete := strings.HasSuffix(r.URL.Path, "/clients/del/"+mixedDeleteEmail)
		boundDelete := r.Method == http.MethodDelete && r.URL.Query().Get("email") == mixedDeleteEmail
		if faultTarget && f.blockDelete.Load() && (oldDelete || boundDelete) {
			f.refused.Add(1)
			http.Error(w, "fixture: delete temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	f.owners[0].panel.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
		"name": p.name, "scheme": "http", "address": "127.0.0.1", "port": front.Listener.Addr().(*net.TCPAddr).Port,
		"basePath": "/", "apiToken": token, "enable": true, "allowPrivateAddress": true,
	})
}

func (f *mixedLoadFixture) pendingState() (generation string, dirty bool, err error) {
	err = f.owners[0].db.Raw(`SELECT COALESCE((SELECT generation FROM node_pending_client_deletes
		WHERE node_id = nodes.id AND email = ?), ''), config_dirty FROM nodes WHERE name = ?`,
		mixedDeleteEmail, f.owners[1].panel.name).Row().Scan(&generation, &dirty)
	return
}

func (f *mixedLoadFixture) prepareRestart(t *testing.T, blocked bool) string {
	t.Helper()
	master := f.owners[0].panel
	var generation string
	if blocked {
		id := mixedLoadUUID(mixedDeleteEmail)
		master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
			"client":     model.Client{Email: mixedDeleteEmail, ID: id, SubID: mixedDeleteEmail, Enable: true},
			"inboundIds": f.owners[1].masterIDs[:1],
		})
		if err := f.waitClient(t.Context(), mixedDeleteEmail, id, f.owners[:2], true); err != nil {
			t.Fatal(err)
		}
		f.blockDelete.Store(true)
		master.call(http.MethodPost, "/panel/api/clients/del/"+mixedDeleteEmail, nil)
		eventually(t, f.timeout, "blocked delete has a durable generation", func() (bool, string) {
			got, dirty, err := f.pendingState()
			generation = got
			return err == nil && got != "" && dirty && f.refused.Load() > 0, fmt.Sprintf("generation=%q dirty=%t err=%v", got, dirty, err)
		})
	}
	master.stop()
	if blocked {
		if got, dirty, err := f.pendingState(); err != nil || got != generation || !dirty {
			t.Fatalf("stopped master lost the tombstone: generation=%q dirty=%t err=%v", got, dirty, err)
		}
	}
	f.owners[0].start()
	if blocked {
		if got, dirty, err := f.pendingState(); err != nil || got != generation || !dirty {
			t.Fatalf("restarted master lost the tombstone: generation=%q dirty=%t err=%v", got, dirty, err)
		}
	}
	return generation
}

func (f *mixedLoadFixture) finishDelete(t *testing.T, generation string) {
	t.Helper()
	if got, dirty, err := f.pendingState(); err != nil || got != generation || !dirty {
		t.Fatalf("blocked tombstone lost during workload: generation=%q dirty=%t err=%v", got, dirty, err)
	}
	// Only the deletion of the record is refused: the inbound push already took the user off the core.
	receiver := f.owners[1]
	eventually(t, f.timeout, "the receiver stops serving the client whose record deletion is refused", func() (bool, string) {
		present, err := receiver.core.HasInboundUser(t.Context(), mixedDeleteEmail)
		return err == nil && !present, fmt.Sprintf("present=%t err=%v", present, err)
	})
	f.blockDelete.Store(false)
	if err := f.waitClient(t.Context(), mixedDeleteEmail, "", f.owners, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, f.timeout, "unblocking clears the persisted tombstone and dirty flag", func() (bool, string) {
		got, dirty, err := f.pendingState()
		return err == nil && got == "" && !dirty, fmt.Sprintf("generation=%q dirty=%t err=%v", got, dirty, err)
	})
}

func (f *mixedLoadFixture) waitClient(ctx context.Context, email, credential string, owners []mixedLoadOwner, firstRemoteOnly bool) error {
	check := func(ctx context.Context) error {
		for i, owner := range owners {
			expected := owner.inbounds
			var wantLinks []int
			if i == 0 {
				for _, host := range owners {
					wantLinks = append(wantLinks, host.masterIDs...)
				}
			} else {
				for _, ib := range expected {
					wantLinks = append(wantLinks, ib.Id)
				}
			}
			if firstRemoteOnly {
				if i == 0 {
					expected = nil
					wantLinks = owners[1].masterIDs[:1]
				} else {
					expected = expected[:1]
					wantLinks = wantLinks[:1]
				}
			}
			if credential == "" {
				wantLinks = nil
			}
			var rows []struct {
				UUID      string
				InboundID int
			}
			if err := owner.db.WithContext(ctx).Raw(`SELECT c.uuid, COALESCE(ci.inbound_id, 0) AS inbound_id FROM clients c
				LEFT JOIN client_inbounds ci ON ci.client_id = c.id WHERE c.email = ?`, email).Scan(&rows).Error; err != nil {
				return err
			}
			if len(rows) != len(wantLinks) {
				return fmt.Errorf("%s: durable links=%d want=%d", owner.panel.name, len(rows), len(wantLinks))
			}
			for _, row := range rows {
				if row.UUID != credential || !slices.Contains(wantLinks, row.InboundID) {
					return fmt.Errorf("%s: durable identity or membership differs at inbound %d", owner.panel.name, row.InboundID)
				}
			}
			for _, ib := range expected {
				users, err := (*owner.core.HandlerServiceClient).GetInboundUsers(ctx, &command.GetInboundUserRequest{Tag: ib.Tag, Email: email})
				if err != nil {
					return err
				}
				found := users.GetUsers()
				if credential == "" && (len(found) == 0 || len(found) == 1 && found[0].GetEmail() == "" && found[0].GetAccount() == nil) {
					continue
				}
				if len(found) != 1 || found[0].GetEmail() != email || found[0].GetAccount() == nil {
					return fmt.Errorf("%s: unexpected Xray user lookup result", ib.Tag)
				}
				value, err := found[0].GetAccount().GetInstance()
				if account, ok := value.(*vless.Account); err != nil || !ok || account.Id != credential {
					return fmt.Errorf("%s has a different runtime credential", ib.Tag)
				}
			}
		}
		return nil
	}
	return waitMixedLoad(ctx, f.timeout, check)
}

func waitMixedLoad(ctx context.Context, timeout time.Duration, check func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var lastMismatch error
	for {
		err := check(ctx)
		if err == nil {
			return nil
		}
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			lastMismatch = err
		}
		select {
		case <-ctx.Done():
			if lastMismatch != nil {
				return fmt.Errorf("%w (last mismatch: %w)", ctx.Err(), lastMismatch)
			}
			return fmt.Errorf("%w: %w", ctx.Err(), err)
		case <-ticker.C:
		}
	}
}

type mixedLoadResult struct {
	create, update, delete []int
}

func (f *mixedLoadFixture) runPhase(t *testing.T, phase string, workers, rounds, probes int, interval time.Duration) mixedLoadResult {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var ids []int
	for _, owner := range f.owners {
		ids = append(ids, owner.masterIDs...)
	}
	var wg sync.WaitGroup
	failures := make(chan error, workers+len(f.owners))
	results := make([]mixedLoadResult, workers)
	sent := make([]payloadBytes, len(f.owners))
	start := make(chan struct{})
	for i, owner := range f.owners {
		wg.Go(func() {
			<-start
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			email := mixedLoadEmail(i)
			for j := range probes {
				if j > 0 {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
					}
				}
				n, err := measureVLESSPayload(owner.inbounds[0].Port, mixedLoadUUID(email), f.target)
				if err != nil {
					failures <- fmt.Errorf("payload for %s: %w", owner.panel.name, err)
					cancel()
					return
				}
				sent[i].up += n.up
				sent[i].down += n.down
			}
		})
	}
	for i := range workers {
		wg.Go(func() {
			<-start
			result, err := f.crud(ctx, phase, i, rounds, ids)
			results[i] = result
			if err != nil {
				failures <- err
				cancel()
			}
		})
	}
	close(start)
	wg.Wait()
	close(failures)
	for err := range failures {
		t.Error(err)
	}
	if t.Failed() {
		t.FailNow()
	}
	f.assertExactAccounting(t, sent)
	var result mixedLoadResult
	for _, r := range results {
		result.create = append(result.create, r.create...)
		result.update = append(result.update, r.update...)
		result.delete = append(result.delete, r.delete...)
	}
	return result
}

func (f *mixedLoadFixture) crud(ctx context.Context, phase string, worker, rounds int, ids []int) (mixedLoadResult, error) {
	master := f.owners[0].panel
	var result mixedLoadResult
	for i := range rounds {
		email := fmt.Sprintf("mixed-%s-%d-%d@fixture", phase, worker, i)
		credential := mixedLoadUUID(email)
		updated := mixedLoadUUID(email + "-updated")
		client := model.Client{Email: email, ID: credential, SubID: email, Enable: true}
		for _, op := range []struct {
			path string
			body any
			want string
			ms   *[]int
		}{
			{"/add", map[string]any{"client": client, "inboundIds": ids}, credential, &result.create},
			{"/update/" + email, map[string]any{"id": updated}, updated, &result.update},
			{"/del/" + email, nil, "", &result.delete},
		} {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			start := time.Now()
			env, err := master.try(http.MethodPost, "/panel/api/clients"+op.path, op.body)
			*op.ms = append(*op.ms, int(time.Since(start).Milliseconds()))
			if err != nil {
				return result, fmt.Errorf("%s: %w", op.path, err)
			}
			if !env.Success {
				return result, fmt.Errorf("%s: %s", op.path, env.Msg)
			}
			if err := f.waitClient(ctx, email, op.want, f.owners, false); err != nil {
				return result, fmt.Errorf("%s convergence for %s: %w", op.path, email, err)
			}
		}
	}
	return result, nil
}

func (f *mixedLoadFixture) assertExactAccounting(t *testing.T, sent []payloadBytes) {
	t.Helper()
	master := f.owners[0].db
	for i, amount := range sent {
		f.accounted[i].up += amount.up
		f.accounted[i].down += amount.down
	}
	eventually(t, f.timeout, "the receiver baselines and master report exactly the forwarded bytes", func() (bool, string) {
		for i, owner := range f.owners {
			email := mixedLoadEmail(i)
			var total, reported struct{ Up, Down int64 }
			if err := master.Raw("SELECT up, down FROM client_traffics WHERE email = ?", email).Scan(&total).Error; err != nil {
				return false, err.Error()
			}
			if i > 0 {
				if err := master.Raw(`SELECT up, down FROM node_client_traffics
					WHERE node_id = (SELECT id FROM nodes WHERE name = ?) AND email = ?`, owner.panel.name, email).Scan(&reported).Error; err != nil {
					return false, err.Error()
				}
			} else {
				reported = total
			}
			if want := f.accounted[i]; total.Up != want.up || total.Down != want.down || reported != total {
				return false, fmt.Sprintf("%s up/down=%v baseline=%v want=%v", owner.panel.name, total, reported, want)
			}
		}
		return true, ""
	})
}
