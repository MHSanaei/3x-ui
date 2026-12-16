package panel

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/mail"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
)

var ErrInvalidInvite = errors.New("invalid or expired invitation")

func inviteDigest(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

func (s *UserService) NewInvite(owner *model.User, email string, now time.Time) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	addr, err := mail.ParseAddress(email)
	if owner.OwnerID != 0 || owner.Id == 0 || err != nil || addr.Address != email || strings.ContainsAny(email, "\r\n,;<> ") || len(email) > 254 {
		return "", ErrInvalidInvite
	}
	db := database.GetDB()
	token := rand.Text()
	err = db.Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&model.User{}).Where("LOWER(username) = ?", email).Count(&count).Error; err != nil || count != 0 {
			return ErrInvalidInvite
		}
		if err := tx.Where("expires_at <= ? OR (owner_id = ? AND epoch <> ?)", now.Unix(), owner.Id, owner.LoginEpoch).Delete(&model.AdminInvite{}).Error; err != nil {
			return err
		}
		return tx.Create(&model.AdminInvite{Email: email, OwnerID: owner.Id, Epoch: owner.LoginEpoch, Digest: inviteDigest(token), ExpiresAt: now.Add(12 * time.Hour).Unix()}).Error
	})
	return token, err
}

func (s *UserService) CancelDelivery(token string) error {
	return database.GetDB().Where("digest = ?", inviteDigest(token)).Delete(&model.AdminInvite{}).Error
}

func (s *UserService) AcceptInvite(token, password string, now time.Time) error {
	if len(token) < 26 || len(password) < 12 || len(password) > 72 || strings.TrimSpace(password) == "" {
		return ErrInvalidInvite
	}
	db := database.GetDB()
	var invite model.AdminInvite
	if err := db.Where("digest = ? AND expires_at > ?", inviteDigest(token), now.Unix()).First(&invite).Error; err != nil {
		return ErrInvalidInvite
	}
	hash, err := crypto.HashPasswordAsBcrypt(password)
	if err != nil {
		return err
	}
	return db.Transaction(func(tx *gorm.DB) error {
		result := tx.Where("digest = ? AND expires_at > ?", invite.Digest, now.Unix()).Delete(&model.AdminInvite{})
		if result.Error != nil || result.RowsAffected != 1 {
			return ErrInvalidInvite
		}
		var owner model.User
		if err := tx.First(&owner, invite.OwnerID).Error; err != nil || owner.LoginEpoch != invite.Epoch || owner.OwnerID != 0 {
			return ErrInvalidInvite
		}
		return tx.Create(&model.User{Username: invite.Email, Password: hash, OwnerID: owner.Id}).Error
	})
}

type AdminAccess struct {
	Email   string `json:"email"`
	Pending bool   `json:"pending"`
}

func (s *UserService) Admins(owner *model.User) ([]AdminAccess, error) {
	db := database.GetDB()
	var pending []model.AdminInvite
	var admins []model.User
	if err := db.Where("owner_id = ? AND epoch = ? AND expires_at > ?", owner.Id, owner.LoginEpoch, time.Now().Unix()).Order("email").Find(&pending).Error; err != nil {
		return nil, err
	}
	if err := db.Select("username").Where("owner_id = ?", owner.Id).Order("username").Find(&admins).Error; err != nil {
		return nil, err
	}
	rows := make([]AdminAccess, 0, len(pending)+len(admins))
	for _, p := range pending {
		rows = append(rows, AdminAccess{p.Email, true})
	}
	for _, u := range admins {
		rows = append(rows, AdminAccess{u.Username, false})
	}
	return rows, nil
}

func (s *UserService) RevokeAdmin(owner *model.User, email string, pending bool) error {
	if owner.OwnerID != 0 || owner.Id == 0 {
		return ErrInvalidInvite
	}
	db := database.GetDB()
	var result *gorm.DB
	if pending {
		result = db.Where("owner_id = ? AND email = ?", owner.Id, email).Delete(&model.AdminInvite{})
	} else {
		result = db.Where("owner_id = ? AND username = ?", owner.Id, email).Delete(&model.User{})
	}
	if result.Error != nil || result.RowsAffected != 1 {
		return ErrInvalidInvite
	}
	return nil
}

func (s *UserService) HasAdminTOTP() (bool, error) {
	var count int64
	err := database.GetDB().Model(&model.User{}).Where("owner_id <> 0 AND totp_secret <> ''").Count(&count).Error
	return count > 0, err
}

func (s *UserService) HasInvitedAdmins() (bool, error) {
	var count int64
	err := database.GetDB().Model(&model.User{}).Where("owner_id <> 0").Count(&count).Error
	return count > 0, err
}
