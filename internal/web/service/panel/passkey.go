package panel

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const maxPasskeys = 32

var errPasskey = errors.New("invalid or inactive passkey")

type PasskeyFlow struct {
	Origin, Name, Handle string
	UserID               int
	Epoch                int64
	Deadline             time.Time
	Data                 webauthn.SessionData
}

// A signed cookie alone could be replayed after a successful ceremony.
type PasskeyChallenges struct {
	mu                  sync.Mutex
	logins, enrollments map[string]PasskeyFlow
}

// Anonymous traffic must not evict an enrollment confirmed with administrator credentials.
func (s *PasskeyChallenges) pool(userID int) (map[string]PasskeyFlow, int) {
	pool, limit := &s.logins, 1024
	if userID != 0 {
		pool, limit = &s.enrollments, 64
	}
	if *pool == nil {
		*pool = make(map[string]PasskeyFlow)
	}
	return *pool, limit
}

func (s *PasskeyChallenges) Put(key string, flow PasskeyFlow) bool {
	if key == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pending, limit := s.pool(flow.UserID)
	now := time.Now()
	for k, f := range pending {
		if !now.Before(f.Deadline) {
			delete(pending, k)
		}
	}
	if flow.Deadline.IsZero() {
		flow.Deadline = now.Add(3 * time.Minute)
	}
	if _, retry := pending[key]; !retry && len(pending) >= limit {
		var oldestKey string
		var oldestDeadline time.Time
		for k, f := range pending {
			if oldestKey == "" || f.Deadline.Before(oldestDeadline) {
				oldestKey, oldestDeadline = k, f.Deadline
			}
		}
		delete(pending, oldestKey)
	}
	pending[key] = flow
	return true
}

func (s *PasskeyChallenges) Take(key, origin string, id int) (PasskeyFlow, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending, _ := s.pool(id)
	f, ok := pending[key]
	delete(pending, key)
	return f, ok && f.Origin == origin && f.UserID == id && time.Now().Before(f.Deadline)
}

type passkeyUser struct {
	*model.User
	handle      string
	credentials []webauthn.Credential
}

func (u passkeyUser) WebAuthnID() []byte                         { return []byte(u.handle) }
func (u passkeyUser) WebAuthnName() string                       { return u.Username }
func (u passkeyUser) WebAuthnDisplayName() string                { return u.Username }
func (u passkeyUser) WebAuthnCredentials() []webauthn.Credential { return u.credentials }

func (s *UserService) Passkeys(id int) ([]model.Passkey, error) {
	var keys []model.Passkey
	err := database.GetDB().Where("user_id = ?", id).Order("id").Find(&keys).Error
	return keys, err
}

func (s *UserService) passkeyHandle(userID int, rpID string, keys []model.Passkey) (string, error) {
	// Older credentials have random handles. Keep the oldest one for this RP across ports.
	for _, key := range keys {
		u, err := url.Parse(key.Origin)
		if err == nil && strings.EqualFold(u.Hostname(), rpID) && key.Handle != "" {
			return key.Handle, nil
		}
	}

	// Overlapping first registrations must agree before either has a stored credential.
	secret, err := s.settingService.GetSecret()
	if err != nil {
		return "", err
	}
	if len(secret) == 0 {
		return "", errPasskey
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("3x-ui:webauthn:user-handle:v1\x00" + strings.ToLower(rpID) + "\x00" + strconv.Itoa(userID)))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func (s *UserService) BeginPasskey(w *webauthn.WebAuthn, user *model.User, origin, name string) (any, PasskeyFlow, error) {
	keys, err := s.Passkeys(user.Id)
	if err != nil || len(keys) >= maxPasskeys {
		return nil, PasskeyFlow{}, errPasskey
	}
	handle, err := s.passkeyHandle(user.Id, w.Config.RPID, keys)
	if err != nil {
		return nil, PasskeyFlow{}, err
	}
	u := passkeyUser{User: user, handle: handle}
	var exclude []protocol.CredentialDescriptor
	for _, key := range keys {
		if key.Origin != origin {
			continue
		}
		var cred webauthn.Credential
		if err = json.Unmarshal([]byte(key.Credential), &cred); err != nil {
			return nil, PasskeyFlow{}, err
		}
		exclude = append(exclude, cred.Descriptor())
	}
	options, data, err := w.BeginRegistration(u, webauthn.WithResidentKeyRequirement(protocol.ResidentKeyRequirementRequired), webauthn.WithExclusions(exclude))
	if err != nil {
		return nil, PasskeyFlow{}, err
	}
	return options.Response, PasskeyFlow{Origin: origin, Name: name, Handle: u.handle, UserID: user.Id, Epoch: user.LoginEpoch, Data: *data}, nil
}

func (s *UserService) CreatePasskey(w *webauthn.WebAuthn, user *model.User, f PasskeyFlow, response *protocol.ParsedCredentialCreationData) error {
	if f.Epoch != user.LoginEpoch || f.UserID != user.Id {
		return errPasskey
	}
	cred, err := w.CreateCredential(passkeyUser{User: user, handle: f.Handle}, f.Data, response)
	if err != nil || !cred.Flags.UserVerified {
		return errPasskey
	}
	raw, err := json.Marshal(cred)
	if err != nil {
		return err
	}
	return savePasskey(database.GetDB(), &model.Passkey{
		UserID: user.Id, Name: f.Name, Origin: f.Origin, Handle: f.Handle,
		CredentialID: base64.RawURLEncoding.EncodeToString(cred.ID), Credential: string(raw),
	}, f.Epoch)
}

func savePasskey(db *gorm.DB, key *model.Passkey, epoch int64) error {
	return db.Transaction(func(tx *gorm.DB) error {
		// Resets update this row first. SQLite already holds the writer lock
		// from BEGIN IMMEDIATE; Postgres needs the row lock until commit.
		query := tx.Select("login_epoch")
		if tx.Name() == database.DialectPostgres {
			query = query.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		var user model.User
		if err := query.First(&user, key.UserID).Error; err != nil {
			return err
		}
		if user.LoginEpoch != epoch {
			return errPasskey
		}
		var count int64
		if err := tx.Model(&model.Passkey{}).Where("user_id = ?", key.UserID).Count(&count).Error; err != nil {
			return err
		}
		if count >= maxPasskeys {
			return errPasskey
		}
		return tx.Create(key).Error
	})
}

func (s *UserService) PasskeyLogin(w *webauthn.WebAuthn, f PasskeyFlow, response *protocol.ParsedCredentialAssertionData) (*model.User, error) {
	db := database.GetDB()
	var key model.Passkey
	var user model.User
	find := func(id, handle []byte) (webauthn.User, error) {
		if err := db.Where("credential_id = ? AND origin = ? AND handle = ?", base64.RawURLEncoding.EncodeToString(id), f.Origin, string(handle)).First(&key).Error; err != nil {
			return nil, errPasskey
		}
		var cred webauthn.Credential
		if json.Unmarshal([]byte(key.Credential), &cred) != nil || db.First(&user, key.UserID).Error != nil {
			return nil, errPasskey
		}
		return passkeyUser{&user, key.Handle, []webauthn.Credential{cred}}, nil
	}
	_, cred, err := w.ValidatePasskeyLogin(find, f.Data, response)
	if err != nil || !cred.Flags.UserVerified || cred.Authenticator.CloneWarning {
		return nil, errPasskey
	}
	raw, err := json.Marshal(cred)
	if err != nil {
		return nil, err
	}
	result := db.Model(&key).Where("credential = ?", key.Credential).Updates(map[string]any{"credential": string(raw), "last_used": time.Now().Unix()})
	if result.Error != nil || result.RowsAffected != 1 {
		return nil, errPasskey
	}
	return &user, nil
}

func (s *UserService) RevokePasskey(userID, id int) error {
	result := database.GetDB().Where("user_id = ? AND id = ?", userID, id).Delete(&model.Passkey{})
	if result.Error != nil || result.RowsAffected != 1 {
		return errPasskey
	}
	return nil
}
