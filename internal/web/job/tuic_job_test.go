package job

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tuic"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func generateTestCertForJob(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv)})
	return
}

func TestTuicJob_TrafficAccounting(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "tuic_job.db")); err != nil {
		t.Fatalf("database.InitDB failed: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })

	certPEM, keyPEM := generateTestCertForJob(t)

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	_ = pc.Close()

	email := "tuic-user@example.com"
	settings := fmt.Sprintf(`{
		"certificate": %q,
		"private_key": %q,
		"congestion_control": "bbr",
		"alpn": ["h3"],
		"udp_relay_mode": "native",
		"zero_rtt_handshake": false,
		"clients": [
			{
				"uuid": "a0000000-0000-0000-0000-000000000001",
				"password": "password123",
				"email": %q,
				"enable": true
			}
		]
	}`, string(certPEM), string(keyPEM), email)

	inbound := &model.Inbound{
		Id:       42,
		Tag:      "tuic-in-42",
		Protocol: model.TUIC,
		Listen:   "127.0.0.1",
		Port:     port,
		Enable:   true,
		Settings: settings,
	}
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatalf("create inbound failed: %v", err)
	}

	clientTraffic := &xray.ClientTraffic{
		InboundId: inbound.Id,
		Email:     email,
		Up:        0,
		Down:      0,
		Enable:    true,
	}
	if err := database.GetDB().Create(clientTraffic).Error; err != nil {
		t.Fatalf("create clientTraffic failed: %v", err)
	}

	mgr := tuic.GetManager()
	t.Cleanup(mgr.StopAll)

	job := NewTuicJob()

	// Initial run reconciles desired instances and starts the server
	job.Run()

	// Add test traffic to the running client
	const wantUp = int64(1024)
	const wantDown = int64(2048)
	if !mgr.AddTestTraffic(inbound.Id, email, wantUp, wantDown) {
		t.Fatalf("failed to add test traffic for %s on inbound %d", email, inbound.Id)
	}

	// Second run collects and writes traffic to database
	job.Run()

	// Verify client traffic in database
	var dbClient xray.ClientTraffic
	if err := database.GetDB().Where("inbound_id = ? AND email = ?", inbound.Id, email).First(&dbClient).Error; err != nil {
		t.Fatalf("find client traffic in DB failed: %v", err)
	}
	if dbClient.Up != wantUp || dbClient.Down != wantDown {
		t.Fatalf("client traffic mismatch: got up=%d down=%d, want up=%d down=%d", dbClient.Up, dbClient.Down, wantUp, wantDown)
	}

	// Verify inbound total traffic in database: TuicJob leaves inbound total
	// accounting to xray_traffic_job (metered on the SOCKS relay tag, matching mtproto),
	// preventing double-counting.
	var dbInbound model.Inbound
	if err := database.GetDB().First(&dbInbound, inbound.Id).Error; err != nil {
		t.Fatalf("find inbound in DB failed: %v", err)
	}
	if dbInbound.Up != 0 || dbInbound.Down != 0 {
		t.Fatalf("expected inbound traffic to remain 0 in TuicJob (metered by Xray bridge), got up=%d down=%d", dbInbound.Up, dbInbound.Down)
	}
}

func TestAggregateTuicClientTrafficSumsAcrossInbounds(t *testing.T) {
	got := aggregateTuicClientTraffic([]tuic.ClientTrafficDelta{
		{Email: "shared@example.test", Up: 100, Down: 200},
		{Email: "shared@example.test", Up: 300, Down: 400},
		{Email: "other@example.test", Up: 5, Down: 6},
	}, []string{"shared@example.test", "online-only@example.test"})
	byEmail := make(map[string]struct{ up, down int64 }, len(got))
	for _, traffic := range got {
		byEmail[traffic.Email] = struct{ up, down int64 }{traffic.Up, traffic.Down}
	}
	if shared := byEmail["shared@example.test"]; shared.up != 400 || shared.down != 600 {
		t.Fatalf("shared client traffic = %+v, want (400, 600)", shared)
	}
	if other := byEmail["other@example.test"]; other.up != 5 || other.down != 6 {
		t.Fatalf("other client traffic = %+v, want (5, 6)", other)
	}
	if online, ok := byEmail["online-only@example.test"]; !ok || online.up != 0 || online.down != 0 {
		t.Fatalf("online-only client traffic = %+v, present=%v", online, ok)
	}
	if len(got) != 3 {
		t.Fatalf("got %d aggregated clients, want 3", len(got))
	}
}

func TestAggregateTuicClientTrafficPreservesStableIdentityAcrossEmailRename(t *testing.T) {
	const (
		inboundID  = 82
		clientUUID = "a0000000-0000-0000-0000-000000000082"
	)
	got := aggregateTuicClientTraffic([]tuic.ClientTrafficDelta{
		{Email: "old@example.test", UUID: clientUUID, InboundID: inboundID, Up: 10, Down: 20},
		{Email: "old@example.test", UUID: clientUUID, InboundID: inboundID, Up: 30, Down: 40},
	}, nil)
	if len(got) != 1 {
		t.Fatalf("aggregate returned %d records, want 1", len(got))
	}
	if got[0].Email != "old@example.test" || got[0].TuicUUID != clientUUID || got[0].TuicInboundId != inboundID {
		t.Fatalf("aggregate lost retired TUIC identity: %+v", got[0])
	}
	if got[0].Up != 40 || got[0].Down != 60 {
		t.Fatalf("aggregate counters = (%d,%d), want (40,60)", got[0].Up, got[0].Down)
	}
}

func TestTuicSpeedSampleIntervalUsesElapsedPollTime(t *testing.T) {
	current := time.Date(2026, time.October, 3, 12, 0, 10, 0, time.UTC)
	previous := current.Add(-12 * time.Second)
	if got := tuicSpeedSampleInterval(previous, current); got != 12*time.Second {
		t.Fatalf("sample interval = %s, want 12s", got)
	}
	if got := tuicSpeedSampleInterval(time.Time{}, current); got != defaultTuicSpeedSampleInterval {
		t.Fatalf("initial sample interval = %s, want %s", got, defaultTuicSpeedSampleInterval)
	}
}

// Authenticated idle TUIC clients emit 0/0 rows via aggregateTuicClientTraffic and must convert delayed expiry (#7536).
func TestTuicZeroDeltaOnlineClientConvertsDelayedStartExpiry(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	dbtest.InitDB(t, filepath.Join(dir, "tuic-delayed.db"))
	db := database.GetDB()

	const sevenDays = int64(7 * 86400000)
	ibSvc := &service.InboundService{}
	active := model.Client{Email: "tuic-online@example.test", ID: "b0000000-0000-4000-8000-000000000001", Password: "pw1", Enable: true, ExpiryTime: -sevenDays}
	unobserved := model.Client{Email: "tuic-idle@example.test", ID: "b0000000-0000-4000-8000-000000000002", Password: "pw2", Enable: true, ExpiryTime: -sevenDays}
	ib := &model.Inbound{
		UserId: 1, Tag: "tuic-delayed-in", Enable: true, Port: 45199, Protocol: model.TUIC,
		Settings: fmt.Sprintf(`{"clients":[{"email":%q,"id":%q,"password":"pw1","enable":true,"expiryTime":%d},{"email":%q,"id":%q,"password":"pw2","enable":true,"expiryTime":%d}]}`,
			active.Email, active.ID, -sevenDays, unobserved.Email, unobserved.ID, -sevenDays),
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&service.ClientService{}).SyncInbound(db, ib.Id, []model.Client{active, unobserved}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []model.Client{active, unobserved} {
		if err := db.Create(&xray.ClientTraffic{InboundId: ib.Id, Email: c.Email, Enable: true, ExpiryTime: -sevenDays}).Error; err != nil {
			t.Fatal(err)
		}
	}

	rows := aggregateTuicClientTraffic(nil, []string{active.Email})
	if len(rows) != 1 || rows[0].Email != active.Email || rows[0].Up != 0 || rows[0].Down != 0 {
		t.Fatalf("aggregateTuicClientTraffic = %+v, want one 0/0 row for %s", rows, active.Email)
	}
	if _, _, err := ibSvc.AddTraffic(nil, rows); err != nil {
		t.Fatalf("AddTraffic: %v", err)
	}

	var activeRow, unobservedRow xray.ClientTraffic
	if err := db.Where("email = ?", active.Email).First(&activeRow).Error; err != nil {
		t.Fatal(err)
	}
	if activeRow.ExpiryTime <= 0 || activeRow.Up != 0 || activeRow.Down != 0 {
		t.Fatalf("active TUIC row = %+v, want converted positive expiry with 0/0 bytes", activeRow)
	}
	var activeRec model.ClientRecord
	if err := db.Where("email = ?", active.Email).First(&activeRec).Error; err != nil || activeRec.ExpiryTime != activeRow.ExpiryTime {
		t.Fatalf("active ClientRecord expiry = %d (%v), want %d", activeRec.ExpiryTime, err, activeRow.ExpiryTime)
	}
	if err := db.Where("email = ?", unobserved.Email).First(&unobservedRow).Error; err != nil || unobservedRow.ExpiryTime != -sevenDays {
		t.Fatalf("unobserved TUIC row expiry = %d (%v), want %d", unobservedRow.ExpiryTime, err, -sevenDays)
	}
}
