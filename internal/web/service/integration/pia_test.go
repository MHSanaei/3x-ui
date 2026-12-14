package integration

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/crypto/nodetoken"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	piaprotocol "github.com/mhsanaei/3x-ui/v3/internal/pia"
)

type fakePiaAuth struct{ token string }

func (f fakePiaAuth) Authenticate(context.Context, string, []byte) (piaprotocol.Token, error) {
	return piaprotocol.Token{Value: []byte(f.token), ExpiresAt: time.Now().Add(24 * time.Hour)}, nil
}

type fakePiaCatalog struct{ payload []byte }

func (f fakePiaCatalog) Fetch(context.Context) (piaprotocol.ServerListSnapshot, error) {
	return piaprotocol.ServerListSnapshot{Payload: f.payload, SchemaHint: "6", SignatureVerified: true}, nil
}

type fakePiaRegistrar struct {
	n     int
	token string
}

func (f *fakePiaRegistrar) RegisterKey(_ context.Context, server piaprotocol.WireGuardServer, token string, _ string) (piaprotocol.Registration, error) {
	f.n++
	f.token = token
	key := make([]byte, 32)
	key[0] = byte(f.n)
	return piaprotocol.Registration{
		PeerIP:     netip.MustParsePrefix("10.8.0." + strconv.Itoa(f.n) + "/32"),
		ServerKey:  base64.StdEncoding.EncodeToString(key),
		ServerIP:   server.IP,
		ServerPort: 1337,
	}, nil
}

func setupPiaService(t *testing.T) *PiaService {
	t.Helper()
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	payload := []byte(`{"version":6,"groups":{"wg":[{"name":"wireguard","ports":[1337]}]},"regions":[{"id":"us-east","name":"US East","country":"US","geo":false,"offline":false,"port_forward":true,"servers":{"wg":[{"ip":"198.51.100.10","cn":"useast1"},{"ip":"198.51.100.20","cn":"useast2"}]}},{"id":"de-berlin","name":"Berlin","country":"DE","geo":false,"offline":false,"port_forward":false,"servers":{"wg":[{"ip":"203.0.113.10","cn":"berlin1"}]}}]}`)
	svc := NewPiaService()
	svc.Auth = fakePiaAuth{token: "tokentokentokentoken12"}
	svc.Catalog = piaprotocol.NewCatalog(fakePiaCatalog{payload: payload})
	svc.Registrar = &fakePiaRegistrar{}
	return svc
}

func TestPiaLoginStoresTokenAndHidesItFromData(t *testing.T) {
	svc := setupPiaService(t)
	view, err := svc.Login("p1234567", "TEST-PIA-PASSWORD-MUST-NOT-LEAK")
	if err != nil {
		t.Fatal(err)
	}
	if view.Username != "p1234567" || view.AccountHint != "p1****67" {
		t.Fatalf("account view: %+v", view)
	}
	data, err := svc.GetPiaData()
	if err != nil || data == nil || data.AccountHint != "p1****67" {
		t.Fatalf("data: %+v err=%v", data, err)
	}
	raw, _ := json.Marshal(data)
	if strings.Contains(string(raw), "TEST-PIA-PASSWORD-MUST-NOT-LEAK") || strings.Contains(string(raw), "tokentokentokentoken12") {
		t.Fatalf("secret leaked in data: %s", raw)
	}
	stored, err := svc.GetPia()
	if err != nil || !strings.Contains(stored, "tokentokentokentoken12") {
		t.Fatalf("token must be stored in settings: %q err=%v", stored, err)
	}
	if view.AutoRenew || strings.Contains(stored, "TEST-PIA-PASSWORD-MUST-NOT-LEAK") {
		t.Fatalf("password persisted with NODE_TOKEN_ENCRYPTION off: autoRenew=%v stored=%q", view.AutoRenew, stored)
	}
}

func TestPiaCountriesAndServers(t *testing.T) {
	svc := setupPiaService(t)
	countries, err := svc.GetCountries()
	if err != nil {
		t.Fatal(err)
	}
	if len(countries) != 2 || countries[0].Code != "DE" || countries[1].Code != "US" {
		t.Fatalf("countries: %+v", countries)
	}
	servers, err := svc.GetServers("US")
	if err != nil {
		t.Fatal(err)
	}
	if len(servers.Regions) != 1 || servers.Regions[0].ID != "us-east" || len(servers.Servers) != 2 {
		t.Fatalf("us servers: %+v", servers)
	}
	if servers.Servers[0].Hostname != "useast1" || servers.Servers[0].RegionID != "us-east" {
		t.Fatalf("first server: %+v", servers.Servers[0])
	}
}

func TestPiaAddKeyRegistersWireGuardPeer(t *testing.T) {
	svc := setupPiaService(t)
	if _, err := svc.AddKey("useast1"); err == nil || piaprotocol.CodeOf(err) != piaprotocol.CodeTokenRejected {
		t.Fatalf("addKey before login: %v", err)
	}
	if _, err := svc.Login("p1234567", "password-long-enough"); err != nil {
		t.Fatal(err)
	}
	key, err := svc.AddKey("useast1")
	if err != nil {
		t.Fatal(err)
	}
	if key.Tag != "pia-us-east-useast1" || key.Hostname != "useast1" || key.SecretKey == "" || key.PublicKey == "" {
		t.Fatalf("key: %+v", key)
	}
	if key.Address != "10.8.0.1/32" || key.Endpoint != "198.51.100.10:1337" {
		t.Fatalf("peer: %+v", key)
	}
	byTag, err := svc.AddKey("pia-us-east-useast1")
	if err != nil || byTag.Hostname != "useast1" || byTag.Tag != "pia-us-east-useast1" {
		t.Fatalf("addKey by tag: %+v err=%v", byTag, err)
	}
	if _, err := svc.AddKey("1a"); err == nil || piaprotocol.CodeOf(err) != piaprotocol.CodeServerNotFound {
		t.Fatalf("truncated hostname must not match: %v", err)
	}
}

func TestPiaExpiredTokenNeverReachesRegistrar(t *testing.T) {
	svc := setupPiaService(t)
	if _, err := svc.Login("p1234567", "password-long-enough"); err != nil {
		t.Fatal(err)
	}
	raw, err := svc.GetPia()
	if err != nil {
		t.Fatal(err)
	}
	var stored piaStored
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		t.Fatal(err)
	}
	stored.TokenExpiresAt = time.Now().Add(-time.Minute).Unix()
	rewritten, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SetPia(string(rewritten)); err != nil {
		t.Fatal(err)
	}
	reg := svc.Registrar.(*fakePiaRegistrar)
	before := reg.n
	_, err = svc.AddKey("useast1")
	if err == nil || piaprotocol.CodeOf(err) != piaprotocol.CodeTokenRejected {
		t.Fatalf("expired token: %v", err)
	}
	if piaprotocol.MessageOf(err) != "The PIA token has expired. Sign in again." {
		t.Fatalf("expired token message: %v", err)
	}
	if reg.n != before {
		t.Fatalf("expired token reached registrar: calls=%d", reg.n)
	}
}

func TestPiaDelClearsAccount(t *testing.T) {
	svc := setupPiaService(t)
	if _, err := svc.Login("p1234567", "password-long-enough"); err != nil {
		t.Fatal(err)
	}
	if err := svc.DelPiaData(); err != nil {
		t.Fatal(err)
	}
	data, err := svc.GetPiaData()
	if err != nil || data != nil {
		t.Fatalf("want nil data after logout, got %+v err=%v", data, err)
	}
}

func TestPiaOutboundTag(t *testing.T) {
	tests := []struct {
		region, host, want string
	}{
		{"us-east", "useast1", "pia-us-east-useast1"},
		{"US-East", "useast401.privacy.network", "pia-us-east-useast401"},
		{"us_california", "silicon_valley", "pia-us-california-silicon-valley"},
		{"", "berlin1", "pia-berlin1"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			if got := piaOutboundTag(tt.region, tt.host); got != tt.want {
				t.Fatalf("piaOutboundTag(%q, %q) = %q, want %q", tt.region, tt.host, got, tt.want)
			}
		})
	}
}

func TestPiaCorruptSettingIsNotTreatedAsLoggedOut(t *testing.T) {
	svc := setupPiaService(t)
	if err := svc.SetPia(`{"username":`); err != nil {
		t.Fatal(err)
	}
	data, err := svc.GetPiaData()
	if err == nil || data != nil {
		t.Fatalf("corrupt pia setting must not look logged-out: data=%+v err=%v", data, err)
	}
}

func enablePiaTokenEncryption(t *testing.T) {
	t.Helper()
	var k [32]byte
	for i := range k {
		k[i] = byte(i + 1)
	}
	ring := &nodetoken.Keyring{ActiveID: "t1", Keys: map[string][32]byte{"t1": k}}
	codec, err := nodetoken.NewCodec(nodetoken.ModeRequired, ring)
	if err != nil {
		t.Fatalf("new codec: %v", err)
	}
	nodetoken.Init(codec)
	t.Cleanup(func() {
		off, _ := nodetoken.NewCodec(nodetoken.ModeOff, nil)
		nodetoken.Init(off)
	})
}

func TestPiaLoginEncryptsTokenWhenRequired(t *testing.T) {
	svc := setupPiaService(t)
	enablePiaTokenEncryption(t)
	// Default sign-in (omitted / false autoRenew) stores only the encrypted token, never the password.
	view, err := svc.Login("p1234567", "password-long-enough")
	if err != nil {
		t.Fatal(err)
	}
	if view.AutoRenew || !view.EncryptionEnabled {
		t.Fatalf("default encrypted login view = %+v, want AutoRenew=false EncryptionEnabled=true", view)
	}
	stored, err := svc.GetPia()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "tokentokentokentoken12") || strings.Contains(stored, "password-long-enough") {
		t.Fatalf("secret leaked at rest: %s", stored)
	}
	var parsed piaStored
	if err := json.Unmarshal([]byte(stored), &parsed); err != nil {
		t.Fatal(err)
	}
	if !nodetoken.IsEncrypted(parsed.Token) || parsed.Password != "" {
		t.Fatalf("default login must encrypt token and omit password: %+v", parsed)
	}

	// Explicit opt-in (autoRenew=true) stores both token and password encrypted at rest.
	if _, err := svc.Login("p1234567", "password-long-enough", true); err != nil {
		t.Fatal(err)
	}
	stored, err = svc.GetPia()
	if err != nil {
		t.Fatal(err)
	}
	parsed = piaStored{}
	if err := json.Unmarshal([]byte(stored), &parsed); err != nil {
		t.Fatal(err)
	}
	if !nodetoken.IsEncrypted(parsed.Token) {
		t.Fatalf("token at rest is not encrypted: %q", parsed.Token)
	}
	if !nodetoken.IsEncrypted(parsed.Password) || strings.Contains(stored, "password-long-enough") {
		t.Fatalf("PIA password is not encrypted at rest: %q", parsed.Password)
	}
	data, err := svc.GetPiaData()
	if err != nil || data == nil || data.AccountHint != "p1****67" || !data.AutoRenew || !data.EncryptionEnabled {
		t.Fatalf("data: %+v err=%v", data, err)
	}
	raw, _ := json.Marshal(data)
	if strings.Contains(string(raw), "tokentokentokentoken12") || strings.Contains(string(raw), "password-long-enough") {
		t.Fatalf("secret leaked in data: %s", raw)
	}
}

func TestPiaAddKeyDecryptsEncryptedToken(t *testing.T) {
	svc := setupPiaService(t)
	enablePiaTokenEncryption(t)
	if _, err := svc.Login("p1234567", "password-long-enough"); err != nil {
		t.Fatal(err)
	}
	key, err := svc.AddKey("useast1")
	if err != nil {
		t.Fatal(err)
	}
	if key.Tag != "pia-us-east-useast1" {
		t.Fatalf("key: %+v", key)
	}
	reg := svc.Registrar.(*fakePiaRegistrar)
	if reg.token != "tokentokentokentoken12" {
		t.Fatalf("addKey must decrypt the stored token, got %q", reg.token)
	}
}

func TestPiaEncryptedTokenRejectedWhenEncryptionOff(t *testing.T) {
	svc := setupPiaService(t)
	enablePiaTokenEncryption(t)
	if _, err := svc.Login("p1234567", "password-long-enough"); err != nil {
		t.Fatal(err)
	}
	off, _ := nodetoken.NewCodec(nodetoken.ModeOff, nil)
	nodetoken.Init(off)
	if _, err := svc.AddKey("useast1"); err == nil || piaprotocol.CodeOf(err) != piaprotocol.CodeTokenRejected {
		t.Fatalf("addKey with encrypted token and encryption off: %v", err)
	}
}

func TestPiaWrongAADCiphertextRejected(t *testing.T) {
	svc := setupPiaService(t)
	enablePiaTokenEncryption(t)
	enc, err := nodetoken.Encrypt(1, "tokentokentokentoken12")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(piaStored{Username: "p1234567", Token: enc, TokenExpiresAt: time.Now().Add(time.Hour).Unix()})
	if err := svc.SetPia(string(raw)); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddKey("useast1"); err == nil {
		t.Fatal("node-bound ciphertext must not decrypt as a PIA token")
	} else if !strings.Contains(err.Error(), "authentication failed") {
		t.Fatalf("wrong-AAD error: %v", err)
	}
}

func TestPiaPlaintextMigratesWhenEncryptionEnabled(t *testing.T) {
	svc := setupPiaService(t)
	if _, err := svc.Login("p1234567", "password-long-enough"); err != nil {
		t.Fatal(err)
	}
	before, err := svc.GetPia()
	if err != nil || !strings.Contains(before, "tokentokentokentoken12") {
		t.Fatalf("want plaintext before migrate: %q err=%v", before, err)
	}
	enablePiaTokenEncryption(t)
	if _, err := svc.GetPiaData(); err != nil {
		t.Fatal(err)
	}
	after, err := svc.GetPia()
	if err != nil || strings.Contains(after, "tokentokentokentoken12") {
		t.Fatalf("want ciphertext after migrate: %q err=%v", after, err)
	}
	var parsed piaStored
	if err := json.Unmarshal([]byte(after), &parsed); err != nil || !nodetoken.IsEncrypted(parsed.Token) {
		t.Fatalf("migrated token: %+v err=%v", parsed, err)
	}
}

func TestPiaReencryptsTokenToActiveKey(t *testing.T) {
	svc := setupPiaService(t)
	var k1, k2 [32]byte
	for i := range k1 {
		k1[i] = byte(i + 1)
		k2[i] = byte(i + 2)
	}
	c1, err := nodetoken.NewCodec(nodetoken.ModeRequired, &nodetoken.Keyring{
		ActiveID: "k1", Keys: map[string][32]byte{"k1": k1, "k2": k2},
	})
	if err != nil {
		t.Fatal(err)
	}
	nodetoken.Init(c1)
	t.Cleanup(func() {
		off, _ := nodetoken.NewCodec(nodetoken.ModeOff, nil)
		nodetoken.Init(off)
	})
	if _, err := svc.Login("p1234567", "password-long-enough"); err != nil {
		t.Fatal(err)
	}
	before, err := svc.GetPia()
	if err != nil || !strings.Contains(before, "enc:v1:k1:") {
		t.Fatalf("want k1 ciphertext: %q err=%v", before, err)
	}
	c2, err := nodetoken.NewCodec(nodetoken.ModeRequired, &nodetoken.Keyring{
		ActiveID: "k2", Keys: map[string][32]byte{"k1": k1, "k2": k2},
	})
	if err != nil {
		t.Fatal(err)
	}
	nodetoken.Init(c2)
	if _, err := svc.GetPiaData(); err != nil {
		t.Fatal(err)
	}
	after, err := svc.GetPia()
	if err != nil || !strings.Contains(after, "enc:v1:k2:") {
		t.Fatalf("want k2 ciphertext: %q err=%v", after, err)
	}
	if strings.Contains(after, "tokentokentokentoken12") {
		t.Fatalf("plaintext leaked after rotation: %s", after)
	}
}

type renewingPiaAuth struct {
	calls int
	err   error
}

func (f *renewingPiaAuth) Authenticate(context.Context, string, []byte) (piaprotocol.Token, error) {
	f.calls++
	return piaprotocol.Token{Value: []byte("new-renewed-pia-token"), ExpiresAt: time.Now().Add(24 * time.Hour)}, f.err
}

type rejectFirstPiaRegistrar struct {
	fakePiaRegistrar
	rejected []string
}

func (f *rejectFirstPiaRegistrar) RegisterKey(ctx context.Context, server piaprotocol.WireGuardServer, token string, pub string) (piaprotocol.Registration, error) {
	if len(f.rejected) == 0 {
		f.rejected = append(f.rejected, token)
		return piaprotocol.Registration{}, piaprotocol.NewError(piaprotocol.CodeTokenRejected, "token rejected")
	}
	return f.fakePiaRegistrar.RegisterKey(ctx, server, token, pub)
}

func expirePiaToken(t *testing.T, svc *PiaService) {
	t.Helper()
	stored, err := svc.loadStored()
	if err != nil {
		t.Fatal(err)
	}
	stored.TokenExpiresAt = time.Now().Add(-time.Hour).Unix()
	if err := svc.saveStored(*stored); err != nil {
		t.Fatal(err)
	}
}

func TestPiaRenewsExpiredEncryptedCredentialsOnce(t *testing.T) {
	svc := setupPiaService(t)
	enablePiaTokenEncryption(t)
	if _, err := svc.Login("p1234567", "password-long-enough", true); err != nil {
		t.Fatal(err)
	}
	expirePiaToken(t, svc)
	auth := &renewingPiaAuth{}
	svc.Auth = auth
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			view, err := svc.GetPiaData()
			if err != nil || view == nil || !view.AutoRenew {
				t.Errorf("expired encrypted account did not renew: view=%+v err=%v", view, err)
			}
		})
	}
	wg.Wait()
	if auth.calls != 1 {
		t.Fatalf("concurrent expiry caused %d renewals, want 1", auth.calls)
	}
	if _, err := svc.AddKey("useast1"); err != nil {
		t.Fatal(err)
	}
	if got := svc.Registrar.(*fakePiaRegistrar).token; got != "new-renewed-pia-token" {
		t.Fatalf("registration used token %q, want the renewed one", got)
	}
	raw, _ := svc.GetPia()
	if strings.Contains(raw, "password-long-enough") || strings.Contains(raw, "new-renewed-pia-token") {
		t.Fatalf("renewal leaked credentials to settings: %s", raw)
	}
}

func TestPiaRenewalFailurePreservesEncryptedAccount(t *testing.T) {
	svc := setupPiaService(t)
	enablePiaTokenEncryption(t)
	if _, err := svc.Login("p1234567", "password-long-enough", true); err != nil {
		t.Fatal(err)
	}
	expirePiaToken(t, svc)
	before, _ := svc.GetPia()
	svc.Auth = &renewingPiaAuth{err: piaprotocol.NewError(piaprotocol.CodeAuthenticationUnavailable, "PIA unavailable")}
	if _, err := svc.GetPiaData(); piaprotocol.CodeOf(err) != piaprotocol.CodeAuthenticationUnavailable {
		t.Fatalf("renewal failure was hidden: %v", err)
	}
	if _, err := svc.AddKey("useast1"); piaprotocol.CodeOf(err) != piaprotocol.CodeAuthenticationUnavailable {
		t.Fatalf("addKey with failed renewal: %v", err)
	}
	if after, _ := svc.GetPia(); before != after {
		t.Fatal("a temporary renewal failure changed the saved account")
	}
	if n := svc.Registrar.(*fakePiaRegistrar).n; n != 0 {
		t.Fatalf("failed renewal still registered %d keys with a stale token", n)
	}
}

func TestPiaRejectedTokenIsRenewedAndRetriedOnce(t *testing.T) {
	svc := setupPiaService(t)
	enablePiaTokenEncryption(t)
	if _, err := svc.Login("p1234567", "password-long-enough", true); err != nil {
		t.Fatal(err)
	}
	reg := &rejectFirstPiaRegistrar{}
	svc.Registrar = reg
	auth := &renewingPiaAuth{}
	svc.Auth = auth
	key, err := svc.AddKey("useast1")
	if err != nil {
		t.Fatal(err)
	}
	if key.Endpoint != "198.51.100.10:1337" {
		t.Fatalf("endpoint %q", key.Endpoint)
	}
	if len(reg.rejected) != 1 || reg.rejected[0] != "tokentokentokentoken12" || auth.calls != 1 || reg.token != "new-renewed-pia-token" || reg.n != 1 {
		t.Fatalf("want one rejection of the old token, one renewal, one retry with the new token: rejected=%v renewals=%d retryToken=%q registrations=%d", reg.rejected, auth.calls, reg.token, reg.n)
	}
}

func TestPiaRejectedTokenWithoutSavedPasswordIsNotRetried(t *testing.T) {
	svc := setupPiaService(t)
	if _, err := svc.Login("p1234567", "password-long-enough"); err != nil {
		t.Fatal(err)
	}
	reg := &rejectFirstPiaRegistrar{}
	svc.Registrar = reg
	auth := &renewingPiaAuth{}
	svc.Auth = auth
	if _, err := svc.AddKey("useast1"); piaprotocol.CodeOf(err) != piaprotocol.CodeTokenRejected {
		t.Fatalf("token-only account must surface the rejection: %v", err)
	}
	if auth.calls != 0 || reg.n != 0 {
		t.Fatalf("token-only account renewed=%d registered=%d, want 0 and 0", auth.calls, reg.n)
	}
}

type barrierRejectRegistrar struct {
	mu       sync.Mutex
	expected int
	entered  int
	reject   string
	allIn    chan struct{}
	retried  []string
	n        int
}

func (b *barrierRejectRegistrar) RegisterKey(_ context.Context, server piaprotocol.WireGuardServer, token string, _ string) (piaprotocol.Registration, error) {
	b.mu.Lock()
	if token == b.reject {
		b.entered++
		if b.entered == b.expected {
			close(b.allIn)
		}
		b.mu.Unlock()
		<-b.allIn
		return piaprotocol.Registration{}, piaprotocol.NewError(piaprotocol.CodeTokenRejected, "token rejected")
	}
	b.n++
	idx := b.n
	b.retried = append(b.retried, token)
	b.mu.Unlock()
	key := make([]byte, 32)
	key[0] = byte(idx)
	return piaprotocol.Registration{
		PeerIP:     netip.MustParsePrefix("10.8.0." + strconv.Itoa(idx) + "/32"),
		ServerKey:  base64.StdEncoding.EncodeToString(key),
		ServerIP:   server.IP,
		ServerPort: 1337,
	}, nil
}

type countingPiaAuth struct {
	mu        sync.Mutex
	calls     int
	lastUser  string
	lastPass  string
	nextToken func(call int, user string) string
}

func (c *countingPiaAuth) Authenticate(_ context.Context, user string, pass []byte) (piaprotocol.Token, error) {
	c.mu.Lock()
	c.calls++
	call := c.calls
	c.lastUser = user
	c.lastPass = string(pass)
	tok := "new-renewed-pia-token"
	if c.nextToken != nil {
		tok = c.nextToken(call, user)
	}
	c.mu.Unlock()
	return piaprotocol.Token{Value: []byte(tok), ExpiresAt: time.Now().Add(24 * time.Hour)}, nil
}

func TestPiaConcurrentRejectedTokenRenewalIsCoalesced(t *testing.T) {
	svc := setupPiaService(t)
	enablePiaTokenEncryption(t)
	if _, err := svc.Login("p1234567", "password-long-enough", true); err != nil {
		t.Fatal(err)
	}
	const workers = 4
	reg := &barrierRejectRegistrar{
		expected: workers,
		reject:   "tokentokentokentoken12",
		allIn:    make(chan struct{}),
	}
	auth := &countingPiaAuth{}
	svc.Registrar = reg
	svc.Auth = auth

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			key, err := svc.AddKey("useast1")
			if err != nil || key == nil || key.Endpoint != "198.51.100.10:1337" {
				t.Errorf("AddKey retry failed: key=%+v err=%v", key, err)
			}
		})
	}
	wg.Wait()
	if auth.calls != 1 {
		t.Fatalf("concurrent rejected tokens caused %d authentications, want 1", auth.calls)
	}
	if len(reg.retried) != workers {
		t.Fatalf("retried registrations = %d, want %d", len(reg.retried), workers)
	}
	for _, tok := range reg.retried {
		if tok != "new-renewed-pia-token" {
			t.Fatalf("retry used token %q, want renewed token", tok)
		}
	}
}

type blockingRejectRegistrar struct {
	entered chan string
	release chan struct{}
	calls   atomic.Int32
}

func (b *blockingRejectRegistrar) RegisterKey(_ context.Context, _ piaprotocol.WireGuardServer, token string, _ string) (piaprotocol.Registration, error) {
	if b.calls.Add(1) == 1 {
		b.entered <- token
		<-b.release
		return piaprotocol.Registration{}, piaprotocol.NewError(piaprotocol.CodeTokenRejected, "token rejected")
	}
	return piaprotocol.Registration{}, piaprotocol.NewError(piaprotocol.CodeTokenRejected, "unexpected retry with "+token)
}

func TestPiaRejectedTokenRetryFencedAcrossLoginAndLogout(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, svc *PiaService)
	}{
		{
			name: "account_switch_via_login",
			mutate: func(t *testing.T, svc *PiaService) {
				if _, err := svc.Login("p2222222", "password-account-b", true); err != nil {
					t.Fatalf("switch login: %v", err)
				}
			},
		},
		{
			name: "logout_via_del",
			mutate: func(t *testing.T, svc *PiaService) {
				if err := svc.DelPiaData(); err != nil {
					t.Fatalf("logout: %v", err)
				}
			},
		},
		{
			name: "logout_and_relogin_same_user",
			mutate: func(t *testing.T, svc *PiaService) {
				if err := svc.DelPiaData(); err != nil {
					t.Fatalf("logout: %v", err)
				}
				if _, err := svc.Login("p1111111", "password-account-a", true); err != nil {
					t.Fatalf("relogin: %v", err)
				}
			},
		},
		{
			name: "disable_renewal_in_flight",
			mutate: func(t *testing.T, svc *PiaService) {
				if _, err := svc.DisableRenewal(); err != nil {
					t.Fatalf("disableRenewal: %v", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := setupPiaService(t)
			enablePiaTokenEncryption(t)
			auth := &countingPiaAuth{
				nextToken: func(call int, user string) string {
					return "tok-" + user + "-" + strconv.Itoa(call)
				},
			}
			svc.Auth = auth
			if _, err := svc.Login("p1111111", "password-account-a", true); err != nil {
				t.Fatal(err)
			}
			reg := &blockingRejectRegistrar{
				entered: make(chan string, 1),
				release: make(chan struct{}),
			}
			svc.Registrar = reg

			done := make(chan error, 1)
			go func() {
				_, err := svc.AddKey("useast1")
				done <- err
			}()

			gotTok := <-reg.entered
			if gotTok != "tok-p1111111-1" {
				t.Fatalf("initial registration token = %q", gotTok)
			}
			tc.mutate(t, svc)
			authBeforeUnblock := auth.calls
			close(reg.release)

			err := <-done
			if piaprotocol.CodeOf(err) != piaprotocol.CodeTokenRejected {
				t.Fatalf("fenced retry error = %v, want CodeTokenRejected", err)
			}
			if auth.calls != authBeforeUnblock {
				t.Fatalf("fenced retry triggered %d extra authentications", auth.calls-authBeforeUnblock)
			}
			if reg.calls.Load() != 1 {
				t.Fatalf("fenced retry issued %d registrations, want 1", reg.calls.Load())
			}
		})
	}
}

func TestPiaPasswordWithEncPrefixSignsInAndRenews(t *testing.T) {
	for _, password := range []string{"enc:literal-password", "enc:v1:t1:not-ciphertext"} {
		t.Run(password, func(t *testing.T) {
			svc := setupPiaService(t)
			enablePiaTokenEncryption(t)
			auth := &countingPiaAuth{}
			svc.Auth = auth
			view, err := svc.Login("p1234567", password, true)
			if err != nil || !view.AutoRenew {
				t.Fatalf("Login(%q) = (%+v, %v), want AutoRenew=true", password, view, err)
			}
			raw, err := svc.GetPia()
			if err != nil || strings.Contains(raw, password) {
				t.Fatalf("plaintext password leaked or unreadable: %q err=%v", raw, err)
			}
			expirePiaToken(t, svc)
			if view, err := svc.GetPiaData(); err != nil || view == nil || !view.AutoRenew {
				t.Fatalf("renewal with enc:-prefixed password failed: view=%+v err=%v", view, err)
			}
			if auth.lastPass != password {
				t.Fatalf("renewed with password %q, want %q", auth.lastPass, password)
			}
		})
	}
}

func TestPiaPasswordSecurityAADRotationAndRemoval(t *testing.T) {
	t.Run("password AAD substitution rejected", func(t *testing.T) {
		svc := setupPiaService(t)
		enablePiaTokenEncryption(t)
		tokEnc, err := nodetoken.EncryptPlaintextBound(piaTokenAAD, "tokentokentokentoken12")
		if err != nil {
			t.Fatal(err)
		}
		// Encrypting a password under the token AAD must fail decryption under piaPasswordAAD.
		wrongAADPass, err := nodetoken.EncryptPlaintextBound(piaTokenAAD, "stolen-password")
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(piaStored{
			Username:       "p1234567",
			Token:          tokEnc,
			TokenExpiresAt: time.Now().Add(time.Hour).Unix(),
			Password:       wrongAADPass,
		})
		if err := svc.SetPia(string(raw)); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.GetPiaData(); err == nil || !strings.Contains(err.Error(), "authentication failed") {
			t.Fatalf("password AAD substitution error = %v, want authentication failed", err)
		}
	})

	t.Run("key rotation re-encrypts both token and password", func(t *testing.T) {
		svc := setupPiaService(t)
		var k1, k2 [32]byte
		for i := range k1 {
			k1[i] = byte(i + 1)
			k2[i] = byte(i + 2)
		}
		c1, err := nodetoken.NewCodec(nodetoken.ModeRequired, &nodetoken.Keyring{
			ActiveID: "k1", Keys: map[string][32]byte{"k1": k1, "k2": k2},
		})
		if err != nil {
			t.Fatal(err)
		}
		nodetoken.Init(c1)
		t.Cleanup(func() {
			off, _ := nodetoken.NewCodec(nodetoken.ModeOff, nil)
			nodetoken.Init(off)
		})
		if _, err := svc.Login("p1234567", "enc:rotatable-password", true); err != nil {
			t.Fatal(err)
		}
		c2, err := nodetoken.NewCodec(nodetoken.ModeRequired, &nodetoken.Keyring{
			ActiveID: "k2", Keys: map[string][32]byte{"k1": k1, "k2": k2},
		})
		if err != nil {
			t.Fatal(err)
		}
		nodetoken.Init(c2)
		if _, err := svc.GetPiaData(); err != nil {
			t.Fatal(err)
		}
		after, err := svc.GetPia()
		if err != nil {
			t.Fatal(err)
		}
		var parsed piaStored
		if err := json.Unmarshal([]byte(after), &parsed); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(parsed.Token, "enc:v1:k2:") || !strings.HasPrefix(parsed.Password, "enc:v1:k2:") {
			t.Fatalf("token/password not rotated to k2: token=%q password=%q", parsed.Token, parsed.Password)
		}
		// Drop k1 completely and verify renewal still succeeds using k2-only keyring.
		c2Only, err := nodetoken.NewCodec(nodetoken.ModeRequired, &nodetoken.Keyring{
			ActiveID: "k2", Keys: map[string][32]byte{"k2": k2},
		})
		if err != nil {
			t.Fatal(err)
		}
		nodetoken.Init(c2Only)
		expirePiaToken(t, svc)
		auth := &countingPiaAuth{}
		svc.Auth = auth
		if view, err := svc.GetPiaData(); err != nil || view == nil || !view.AutoRenew {
			t.Fatalf("k2-only renewal failed: view=%+v err=%v", view, err)
		}
		if auth.calls != 1 || auth.lastPass != "enc:rotatable-password" {
			t.Fatalf("unexpected renewal after rotation: calls=%d pass=%q", auth.calls, auth.lastPass)
		}
	})

	t.Run("DelPiaData erases both token and encrypted password", func(t *testing.T) {
		svc := setupPiaService(t)
		enablePiaTokenEncryption(t)
		if _, err := svc.Login("p1234567", "password-to-remove", true); err != nil {
			t.Fatal(err)
		}
		if err := svc.DelPiaData(); err != nil {
			t.Fatal(err)
		}
		if raw, err := svc.GetPia(); err != nil || raw != "" {
			t.Fatalf("DelPiaData left stored setting: %q err=%v", raw, err)
		}
		auth := &countingPiaAuth{}
		svc.Auth = auth
		if view, err := svc.GetPiaData(); err != nil || view != nil {
			t.Fatalf("GetPiaData after removal = (%+v, %v), want (nil, nil)", view, err)
		}
		if _, err := svc.AddKey("useast1"); piaprotocol.CodeOf(err) != piaprotocol.CodeTokenRejected {
			t.Fatalf("AddKey after removal = %v, want CodeTokenRejected", err)
		}
		if auth.calls != 0 || svc.Registrar.(*fakePiaRegistrar).n != 0 {
			t.Fatalf("removed credentials still triggered auth=%d reg=%d", auth.calls, svc.Registrar.(*fakePiaRegistrar).n)
		}
	})
}

func TestPiaOptInConsentAndDisableRenewal(t *testing.T) {
	t.Run("opt-in rejected before auth when encryption is unavailable", func(t *testing.T) {
		svc := setupPiaService(t)
		auth := &countingPiaAuth{}
		svc.Auth = auth
		if _, err := svc.Login("p1234567", "password-long-enough", true); piaprotocol.CodeOf(err) != piaprotocol.CodeInvalidInput {
			t.Fatalf("opt-in without encryption = %v, want CodeInvalidInput", err)
		}
		if auth.calls != 0 {
			t.Fatalf("opt-in without encryption called Authenticate %d time(s), want 0", auth.calls)
		}
		if raw, err := svc.GetPia(); err != nil || raw != "" {
			t.Fatalf("rejected opt-in stored setting %q err=%v", raw, err)
		}
	})

	t.Run("disableRenewal erases password, keeps token and expiry, and handles persistence error", func(t *testing.T) {
		svc := setupPiaService(t)
		enablePiaTokenEncryption(t)
		if _, err := svc.Login("p1234567", "password-to-erase", true); err != nil {
			t.Fatal(err)
		}
		before, err := svc.loadStored()
		if err != nil || before.Password == "" {
			t.Fatalf("expected saved password before disable: %+v err=%v", before, err)
		}
		genBefore := svc.accountGen

		// Inject a persistence failure on settings update: DB and accountGen must stay untouched.
		db := database.GetDB()
		const cb = "test:fail_pia_disable_renewal"
		if err := db.Callback().Update().Before("gorm:update").Register(cb, func(tx *gorm.DB) {
			if st, ok := tx.Statement.Model.(*model.Setting); ok && st.Key == "pia" {
				tx.AddError(piaprotocol.NewError(piaprotocol.CodeAuthenticationUnavailable, "injected db error"))
			}
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.DisableRenewal(); err == nil {
			t.Fatal("DisableRenewal succeeded despite injected DB write error")
		}
		_ = db.Callback().Update().Remove(cb)
		if svc.accountGen != genBefore {
			t.Fatalf("failed DisableRenewal advanced accountGen %d -> %d", genBefore, svc.accountGen)
		}
		afterFail, err := svc.loadStored()
		if err != nil || afterFail.Password != "password-to-erase" {
			t.Fatalf("failed DisableRenewal mutated stored password: %+v err=%v", afterFail, err)
		}

		// Successful DisableRenewal clears only Password while preserving Username, Token, and TokenExpiresAt.
		view, err := svc.DisableRenewal()
		if err != nil || view == nil || view.AutoRenew || !view.EncryptionEnabled || view.AccountHint != "p1****67" {
			t.Fatalf("DisableRenewal view = (%+v, %v), want AutoRenew=false EncryptionEnabled=true", view, err)
		}
		if svc.accountGen != genBefore+1 {
			t.Fatalf("DisableRenewal did not advance accountGen: got %d want %d", svc.accountGen, genBefore+1)
		}
		viewJSON, _ := json.Marshal(view)
		if strings.Contains(string(viewJSON), "password-to-erase") || strings.Contains(string(viewJSON), "tokentokentokentoken12") {
			t.Fatalf("DisableRenewal response leaked secret: %s", viewJSON)
		}
		after, err := svc.loadStored()
		if err != nil || after.Password != "" || after.Token != before.Token || after.TokenExpiresAt != before.TokenExpiresAt || after.Username != before.Username {
			t.Fatalf("stored after DisableRenewal = %+v, want password empty and token/expiry preserved", after)
		}
		// Current token still works for AddKey after disabling renewal.
		if _, err := svc.AddKey("useast1"); err != nil {
			t.Fatalf("AddKey after DisableRenewal failed: %v", err)
		}
		// Rejected token no longer renews once password is erased.
		svc.Registrar = &rejectFirstPiaRegistrar{}
		auth := &countingPiaAuth{}
		svc.Auth = auth
		if _, err := svc.AddKey("useast1"); piaprotocol.CodeOf(err) != piaprotocol.CodeTokenRejected {
			t.Fatalf("AddKey rejected after DisableRenewal = %v, want CodeTokenRejected", err)
		}
		if auth.calls != 0 {
			t.Fatalf("disabled renewal still called Authenticate %d time(s)", auth.calls)
		}
	})
}
