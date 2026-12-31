package integration

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/crypto/nodetoken"
	piaprotocol "github.com/mhsanaei/3x-ui/v3/internal/pia"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

var (
	piaTokenAAD    = []byte("settings/pia_token")
	piaPasswordAAD = []byte("settings/pia_password")
)

type PiaService struct {
	service.SettingService
	Auth       piaprotocol.Authenticator
	Catalog    *piaprotocol.Catalog
	Registrar  piaprotocol.Registrar
	authMu     sync.Mutex
	accountGen uint64
}

type piaStored struct {
	Username       string `json:"username"`
	Token          string `json:"token"`
	TokenExpiresAt int64  `json:"tokenExpiresAt"`
	Password       string `json:"password,omitempty"`
}

type PiaAccountView struct {
	Username          string `json:"username"`
	AccountHint       string `json:"accountHint"`
	AutoRenew         bool   `json:"autoRenew"`
	EncryptionEnabled bool   `json:"encryptionEnabled"`
}

type PiaCountryView struct {
	Code string `json:"code"`
}

type PiaRegionView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type PiaServerView struct {
	Hostname   string `json:"hostname"`
	IP         string `json:"ip"`
	RegionID   string `json:"regionId"`
	RegionName string `json:"regionName"`
}

type PiaServersView struct {
	Regions []PiaRegionView `json:"regions"`
	Servers []PiaServerView `json:"servers"`
}

type PiaKeyView struct {
	Tag       string `json:"tag"`
	Hostname  string `json:"hostname"`
	SecretKey string `json:"secretKey"`
	Address   string `json:"address"`
	PublicKey string `json:"publicKey"`
	Endpoint  string `json:"endpoint"`
}

func NewPiaService() *PiaService {
	s := &PiaService{}
	auth := piaprotocol.NewAuthClient(piaprotocol.DefaultTokenEndpoint)
	catalog := piaprotocol.NewCatalogClient(piaprotocol.DefaultServerListEndpoint, piaprotocol.EmbeddedServerListPublicKey)
	registrar := piaprotocol.NewRegistrationClient(piaprotocol.EmbeddedPIACA)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// A kept connection would go on through the outbound that was the panel's when it opened.
	transport.DisableKeepAlives = true
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		if bridge, err := s.panelEgressProxy(req); bridge != nil || err != nil {
			return bridge, err
		}
		return http.ProxyFromEnvironment(req)
	}
	auth.HTTPClient.Transport, catalog.HTTPClient.Transport = transport, transport
	registrar.Proxy = s.panelEgressProxy
	s.Auth, s.Catalog, s.Registrar = auth, piaprotocol.NewCatalog(catalog), registrar
	return s
}

// panelEgressProxy leads a request through the panel outbound, read again for each one. The
// protocol client hides network errors, so a refusal has to be one of its own to be shown.
func (s *PiaService) panelEgressProxy(*http.Request) (*url.URL, error) {
	bridge, err := s.PanelEgressProxyURL()
	if err != nil {
		return nil, piaprotocol.WrapError(piaprotocol.CodeNetworkUnavailable, err.Error(), err)
	}
	if bridge == "" {
		return nil, nil
	}
	return url.Parse(bridge)
}

// Login authenticates with PIA and stores the token; password retention for automatic
// renewal requires explicit opt-in (autoRenew=true) while NODE_TOKEN_ENCRYPTION is enabled.
func (s *PiaService) Login(username, password string, autoRenew ...bool) (*PiaAccountView, error) {
	wantRenew := len(autoRenew) > 0 && autoRenew[0]
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if wantRenew && !nodetoken.Enabled() {
		return nil, piaprotocol.NewError(piaprotocol.CodeInvalidInput, "Enable NODE_TOKEN_ENCRYPTION before enabling automatic PIA renewal.")
	}
	tok, err := s.Auth.Authenticate(context.Background(), username, []byte(password))
	if err != nil {
		return nil, err
	}
	stored := piaStored{
		Username:       strings.TrimSpace(username),
		Token:          string(tok.Value),
		TokenExpiresAt: tok.ExpiresAt.Unix(),
	}
	if wantRenew {
		stored.Password = password
	}
	if err := s.saveStored(stored); err != nil {
		return nil, err
	}
	s.accountGen++
	return accountView(stored), nil
}

// DisableRenewal erases the stored PIA password while keeping the current token and expiry.
func (s *PiaService) DisableRenewal() (*PiaAccountView, error) {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	stored, err := s.loadStored()
	if err != nil {
		return nil, err
	}
	if stored == nil || stored.Token == "" {
		return nil, piaprotocol.NewError(piaprotocol.CodeTokenRejected, "Sign in with a PIA account first.")
	}
	if stored.Password == "" {
		return accountView(*stored), nil
	}
	stored.Password = ""
	if err := s.saveStored(*stored); err != nil {
		return nil, err
	}
	s.accountGen++
	return accountView(*stored), nil
}

func (s *PiaService) GetPiaData() (*PiaAccountView, error) {
	stored, _, err := s.activeAccount()
	if err != nil {
		return nil, err
	}
	if stored == nil || stored.Token == "" {
		return nil, nil
	}
	if stored.TokenExpiresAt > 0 && time.Now().Unix() >= stored.TokenExpiresAt {
		return nil, nil
	}
	return accountView(*stored), nil
}

func (s *PiaService) DelPiaData() error {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if err := s.SetPia(""); err != nil {
		return err
	}
	s.accountGen++
	return nil
}

func (s *PiaService) GetCountries() ([]PiaCountryView, error) {
	regions, err := s.regions()
	if err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	out := make([]PiaCountryView, 0)
	for _, region := range regions {
		code := strings.ToUpper(strings.TrimSpace(region.CountryCode))
		if !validCountryCode(code) {
			continue
		}
		if _, ok := seen[code]; ok {
			continue
		}
		seen[code] = struct{}{}
		out = append(out, PiaCountryView{Code: code})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out, nil
}

func (s *PiaService) GetServers(countryCode string) (*PiaServersView, error) {
	code := strings.ToUpper(strings.TrimSpace(countryCode))
	if !validCountryCode(code) {
		return nil, piaprotocol.NewError(piaprotocol.CodeInvalidInput, "Select a country.")
	}
	regions, err := s.regions()
	if err != nil {
		return nil, err
	}
	view := &PiaServersView{Regions: []PiaRegionView{}, Servers: []PiaServerView{}}
	for _, region := range regions {
		if strings.ToUpper(strings.TrimSpace(region.CountryCode)) != code {
			continue
		}
		view.Regions = append(view.Regions, PiaRegionView{ID: region.ID, Name: region.Name})
		for _, server := range region.WireGuard {
			view.Servers = append(view.Servers, PiaServerView{
				Hostname:   server.Hostname,
				IP:         server.IP.String(),
				RegionID:   region.ID,
				RegionName: region.Name,
			})
		}
	}
	sort.Slice(view.Regions, func(i, j int) bool { return view.Regions[i].Name < view.Regions[j].Name })
	return view, nil
}

func (s *PiaService) AddKey(hostname string) (*PiaKeyView, error) {
	hostname = strings.TrimSpace(hostname)
	if hostname == "" {
		return nil, piaprotocol.NewError(piaprotocol.CodeInvalidInput, "Select a PIA server.")
	}
	stored, accountGen, err := s.activeAccount()
	if err != nil {
		return nil, err
	}
	if stored == nil || stored.Token == "" {
		return nil, piaprotocol.NewError(piaprotocol.CodeTokenRejected, "Sign in with a PIA account first.")
	}
	if stored.TokenExpiresAt > 0 && time.Now().Unix() >= stored.TokenExpiresAt {
		return nil, piaprotocol.NewError(piaprotocol.CodeTokenRejected, "The PIA token has expired. Sign in again.")
	}
	region, server, err := s.findServer(hostname)
	if err != nil {
		return nil, err
	}
	priv, pub, err := wireguard.GenerateWireguardKeypair()
	if err != nil {
		return nil, err
	}
	reg, err := s.Registrar.RegisterKey(context.Background(), server, stored.Token, pub)
	if piaprotocol.CodeOf(err) == piaprotocol.CodeTokenRejected && stored.Password != "" {
		stored, err = s.renewRejectedToken(stored.Token, stored.Username, accountGen)
		if err == nil {
			reg, err = s.Registrar.RegisterKey(context.Background(), server, stored.Token, pub)
		}
	}
	if err != nil {
		return nil, err
	}
	return &PiaKeyView{
		Tag:       piaOutboundTag(region.ID, server.Hostname),
		Hostname:  server.Hostname,
		SecretKey: priv,
		Address:   reg.PeerIP.String(),
		PublicKey: reg.ServerKey,
		Endpoint:  net.JoinHostPort(reg.ServerIP.String(), strconv.Itoa(int(reg.ServerPort))),
	}, nil
}

func (s *PiaService) regions() ([]piaprotocol.Region, error) {
	if s.Catalog == nil {
		return nil, piaprotocol.NewError(piaprotocol.CodeCatalogUnavailable, "The PIA server list is not available.")
	}
	regions, _, err := s.Catalog.ListRegions(context.Background())
	return regions, err
}

func (s *PiaService) findServer(hostname string) (piaprotocol.Region, piaprotocol.WireGuardServer, error) {
	regions, err := s.regions()
	if err != nil {
		return piaprotocol.Region{}, piaprotocol.WireGuardServer{}, err
	}
	for _, region := range regions {
		for _, server := range region.WireGuard {
			if server.Hostname == hostname || piaOutboundTag(region.ID, server.Hostname) == hostname {
				return region, server, nil
			}
		}
	}
	return piaprotocol.Region{}, piaprotocol.WireGuardServer{}, piaprotocol.NewError(piaprotocol.CodeServerNotFound, "The selected PIA server was not found.")
}

func piaOutboundTag(regionID, hostname string) string {
	region := piaTagPart(regionID, false)
	server := piaTagPart(hostname, true)
	if region == "" {
		return "pia-" + server
	}
	return "pia-" + region + "-" + server
}

func piaTagPart(s string, stripDomain bool) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if stripDomain {
		if i := strings.IndexByte(s, '.'); i > 0 {
			s = s[:i]
		}
	}
	return strings.ReplaceAll(s, "_", "-")
}

func (s *PiaService) saveStored(stored piaStored) error {
	enc, err := nodetoken.EncryptPlaintextBound(piaTokenAAD, stored.Token)
	if err != nil {
		return err
	}
	stored.Token = enc
	if stored.Password != "" {
		if !nodetoken.Enabled() {
			return piaprotocol.NewError(piaprotocol.CodeTokenRejected, "Enable NODE_TOKEN_ENCRYPTION before saving PIA credentials.")
		}
		stored.Password, err = nodetoken.EncryptPlaintextBound(piaPasswordAAD, stored.Password)
		if err != nil {
			return err
		}
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	return s.SetPia(string(raw))
}

func (s *PiaService) loadStored() (*piaStored, error) {
	raw, err := s.GetPia()
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, err
	}
	var stored piaStored
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return nil, err
	}
	atRest := stored.Token
	if atRest == "" {
		return &stored, nil
	}
	if nodetoken.IsEncrypted(atRest) && !nodetoken.Enabled() {
		return nil, piaprotocol.NewError(piaprotocol.CodeTokenRejected, "The PIA token is encrypted but NODE_TOKEN_ENCRYPTION is off. Sign in again.")
	}
	plain, err := nodetoken.DecryptBound(piaTokenAAD, atRest)
	if err != nil {
		return nil, err
	}
	stored.Token = plain
	pwAtRest := stored.Password
	if pwAtRest != "" {
		if !nodetoken.IsEncrypted(pwAtRest) || !nodetoken.Enabled() {
			return nil, piaprotocol.NewError(piaprotocol.CodeTokenRejected, "The saved PIA credentials cannot be decrypted. Sign in again.")
		}
		stored.Password, err = nodetoken.DecryptBound(piaPasswordAAD, pwAtRest)
		if err != nil {
			return nil, err
		}
	}
	needsReencrypt := !nodetoken.IsEncrypted(atRest) || !nodetoken.Active().EncryptedWithActive(atRest) ||
		(pwAtRest != "" && !nodetoken.Active().EncryptedWithActive(pwAtRest))
	if nodetoken.Enabled() && needsReencrypt {
		if err := s.saveStored(stored); err != nil {
			return nil, err
		}
	}
	return &stored, nil
}

// activeAccount returns the current stored account and generation, renewing an expiring token once.
func (s *PiaService) activeAccount() (*piaStored, uint64, error) {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	stored, err := s.loadStored()
	if err != nil || stored == nil || stored.Password == "" {
		return stored, s.accountGen, err
	}
	if stored.TokenExpiresAt == 0 || time.Now().Add(5*time.Minute).Unix() < stored.TokenExpiresAt {
		return stored, s.accountGen, nil
	}
	if err := s.renewStoredLocked(stored); err != nil {
		return nil, s.accountGen, err
	}
	return stored, s.accountGen, nil
}

// renewRejectedToken coalesces concurrent retries for the same rejected token and fences account switches.
func (s *PiaService) renewRejectedToken(rejectedToken, expectedUser string, expectedGen uint64) (*piaStored, error) {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.accountGen != expectedGen {
		return nil, piaprotocol.NewError(piaprotocol.CodeTokenRejected, "The PIA account changed. Try again.")
	}
	stored, err := s.loadStored()
	if err != nil {
		return nil, err
	}
	if stored == nil || stored.Token == "" {
		return nil, piaprotocol.NewError(piaprotocol.CodeTokenRejected, "Sign in with a PIA account first.")
	}
	if stored.Username != expectedUser {
		return nil, piaprotocol.NewError(piaprotocol.CodeTokenRejected, "The PIA account changed. Try again.")
	}
	if stored.Token != rejectedToken && (stored.TokenExpiresAt == 0 || time.Now().Add(5*time.Minute).Unix() < stored.TokenExpiresAt) {
		return stored, nil
	}
	if stored.Password == "" {
		return nil, piaprotocol.NewError(piaprotocol.CodeTokenRejected, "The PIA token has expired. Sign in again.")
	}
	if err := s.renewStoredLocked(stored); err != nil {
		return nil, err
	}
	return stored, nil
}

func (s *PiaService) renewStoredLocked(stored *piaStored) error {
	tok, err := s.Auth.Authenticate(context.Background(), stored.Username, []byte(stored.Password))
	if err != nil {
		return err
	}
	stored.Token = string(tok.Value)
	stored.TokenExpiresAt = tok.ExpiresAt.Unix()
	return s.saveStored(*stored)
}

func accountView(stored piaStored) *PiaAccountView {
	return &PiaAccountView{
		Username:          stored.Username,
		AccountHint:       piaAccountHint(stored.Username),
		AutoRenew:         stored.Password != "",
		EncryptionEnabled: nodetoken.Enabled(),
	}
}

func piaAccountHint(username string) string {
	u := strings.TrimSpace(username)
	if len(u) <= 4 {
		return strings.Repeat("*", len(u))
	}
	return u[:2] + strings.Repeat("*", len(u)-4) + u[len(u)-2:]
}

func validCountryCode(code string) bool {
	if len(code) != 2 {
		return false
	}
	return code[0] >= 'A' && code[0] <= 'Z' && code[1] >= 'A' && code[1] <= 'Z'
}
