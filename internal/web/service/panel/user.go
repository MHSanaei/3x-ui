package panel

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	ldaputil "github.com/mhsanaei/3x-ui/v3/internal/util/ldap"
	"github.com/mhsanaei/3x-ui/v3/internal/util/totp"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

// UserService provides business logic for user management and authentication.
// It handles user creation, login, password management, and 2FA operations.
type UserService struct {
	settingService service.SettingService
}

// GetFirstUser retrieves the first user from the database.
// This is typically used for initial setup or when there's only one admin user.
func (s *UserService) GetFirstUser() (*model.User, error) {
	db := database.GetDB()

	user := &model.User{}
	err := db.Model(model.User{}).
		First(user).
		Error
	if err != nil {
		return nil, err
	}
	return user, nil
}

// HasDefaultCredential reports that nobody has chosen the login yet: a database
// holds no user before the first start, and an older one may still hold admin/admin.
func (s *UserService) HasDefaultCredential() (bool, error) {
	user, err := s.GetFirstUser()
	if database.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return user.Username == "admin" && crypto.CheckPasswordHash(user.Password, "admin"), nil
}

// dummyCredentialHash is a bcrypt.DefaultCost hash of a discarded random
// preimage, compared on the unknown-username path to equalize login timing.
const dummyCredentialHash = "$2a$10$oqYgWXtZr3s8tiOjCr3YZ.DP6fA7OHxg7sVeDsy3djwDtdJI7L3wy"

func (s *UserService) CheckUser(username string, password string, twoFactorCode string) (*model.User, error) {
	db := database.GetDB()

	user := &model.User{}

	err := db.Model(model.User{}).
		Where("username = ?", username).
		First(user).
		Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		_ = crypto.CheckPasswordHash(dummyCredentialHash, password)
		return nil, errors.New("invalid credentials")
	} else if err != nil {
		logger.Warning("check user err:", err)
		return nil, err
	}

	if !crypto.CheckPasswordHash(user.Password, password) {
		ldapEnabled, _ := s.settingService.GetLdapEnable()
		if !ldapEnabled {
			return nil, errors.New("invalid credentials")
		}

		host, _ := s.settingService.GetLdapHost()
		port, _ := s.settingService.GetLdapPort()
		useTLS, _ := s.settingService.GetLdapUseTLS()
		skipVerify, _ := s.settingService.GetLdapInsecureSkipVerify()
		bindDN, _ := s.settingService.GetLdapBindDN()
		ldapPass, _ := s.settingService.GetLdapPassword()
		baseDN, _ := s.settingService.GetLdapBaseDN()
		userFilter, _ := s.settingService.GetLdapUserFilter()
		userAttr, _ := s.settingService.GetLdapUserAttr()

		cfg := ldaputil.Config{
			Host:               host,
			Port:               port,
			UseTLS:             useTLS,
			InsecureSkipVerify: skipVerify,
			BindDN:             bindDN,
			Password:           ldapPass,
			BaseDN:             baseDN,
			UserFilter:         userFilter,
			UserAttr:           userAttr,
		}
		ok, err := ldaputil.AuthenticateUser(cfg, username, password)
		if err != nil || !ok {
			return nil, errors.New("invalid credentials")
		}
	}

	twoFactorEnable, err := s.settingService.GetTwoFactorEnable()
	if err != nil {
		logger.Warning("check two factor err:", err)
		return nil, err
	}

	if twoFactorEnable {
		twoFactorToken, err := s.settingService.GetTwoFactorToken()
		if err != nil {
			logger.Warning("check two factor token err:", err)
			return nil, err
		}

		if !totp.VerifyWithSkew(twoFactorToken, twoFactorCode, time.Now()) {
			return nil, errors.New("invalid 2fa code")
		}
	}

	return user, nil
}

// EndLogin ends one login and every copy of its cookie. A login from before sessions had an id
// passes "" and takes all the others with it, since nothing tells it apart from them.
func (s *UserService) EndLogin(id string) error {
	if id == "" {
		return s.BumpLoginEpoch()
	}
	db, now := database.GetDB(), time.Now()
	ended := &model.RevokedSession{Id: id, ExpiresAt: now.Add(session.SignedCookieLifetime).UnixMilli()}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(ended).Error; err != nil {
		return err
	}
	if err := db.Where("expires_at < ?", now.UnixMilli()).Delete(&model.RevokedSession{}).Error; err != nil {
		logger.Warning("unable to drop expired session records:", err)
	}
	return nil
}

func (s *UserService) BumpLoginEpoch() error {
	db := database.GetDB()
	return db.Model(model.User{}).
		Where("1 = 1").
		Update("login_epoch", gorm.Expr("login_epoch + 1")).
		Error
}

var ErrUserEpochConflict = errors.New("user session epoch changed; please sign in again")

// UpdateUserWithEpoch commits credentials and their 2FA reset only at the
// authenticated epoch, returning the epoch created by this write.
func (s *UserService) UpdateUserWithEpoch(id int, expectedEpoch int64, username, password string) (int64, error) {
	if len(username) > MaxUsernameLength {
		return 0, fmt.Errorf("username can not be longer than %d bytes", MaxUsernameLength)
	}
	if username == "" || password == "" {
		return 0, errors.New("username and password must not be empty")
	}
	db := database.GetDB()
	hashedPassword, err := crypto.HashPasswordAsBcrypt(password)
	if err != nil {
		return 0, err
	}

	nextEpoch := expectedEpoch + 1
	err = db.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(model.User{}).
			Where("id = ? AND login_epoch = ?", id, expectedEpoch).
			Updates(map[string]any{
				"username":    username,
				"password":    hashedPassword,
				"login_epoch": nextEpoch,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrUserEpochConflict
		}
		return s.settingService.ResetTwoFactorOnCredentialUpdate(tx)
	})
	if err != nil {
		return 0, err
	}
	service.InvalidateSettingKey("twoFactorEnable")
	service.InvalidateSettingKey("twoFactorToken")
	return nextEpoch, nil
}

func (s *UserService) UpdateFirstUser(username string, password string) error {
	if username == "" {
		return errors.New("username can not be empty")
	} else if len(username) > MaxUsernameLength {
		return fmt.Errorf("username can not be longer than %d bytes", MaxUsernameLength)
	} else if password == "" {
		return errors.New("password can not be empty")
	}
	hashedPassword, er := crypto.HashPasswordAsBcrypt(password)

	if er != nil {
		return er
	}

	db := database.GetDB()
	user := &model.User{}
	err := db.Model(model.User{}).First(user).Error
	if database.IsNotFound(err) {
		user.Username = username
		user.Password = hashedPassword
		return db.Model(model.User{}).Create(user).Error
	} else if err != nil {
		return err
	}
	user.Username = username
	user.Password = hashedPassword
	user.LoginEpoch++
	return db.Save(user).Error
}

// MaxUsernameLength bounds a panel username: the login route refuses longer names before
// logging or recording them, so no stored name may exceed it.
const MaxUsernameLength = 256
