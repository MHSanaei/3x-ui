package panel

import (
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/web/permission"
)

// AdminView is the API shape of a panel account: never the password hash.
type AdminView struct {
	Id          int      `json:"id"`
	Username    string   `json:"username"`
	Role        string   `json:"role"`
	Permissions []string `json:"permissions"`
}

// AdminService manages panel accounts and their capabilities.
type AdminService struct{}

func roleOrDefault(role string) string {
	return permission.NormalizeRole(role)
}

func viewOf(user *model.User) AdminView {
	role := permission.NormalizeRole(user.Role)
	set := permission.Parse(user.Permissions)
	keys := make([]string, 0, len(set))
	for _, key := range permission.Keys {
		if set.Has(key) {
			keys = append(keys, key)
		}
	}
	return AdminView{Id: user.Id, Username: user.Username, Role: role, Permissions: keys}
}

// GetView loads one account.
func (s *AdminService) GetView(id int) (*AdminView, error) {
	user := &model.User{}
	if err := database.GetDB().First(user, id).Error; err != nil {
		return nil, err
	}
	view := viewOf(user)
	return &view, nil
}

// List returns every account, oldest first.
func (s *AdminService) List() ([]AdminView, error) {
	users := []model.User{}
	if err := database.GetDB().Order("id").Find(&users).Error; err != nil {
		return nil, err
	}
	views := make([]AdminView, 0, len(users))
	for i := range users {
		views = append(views, viewOf(&users[i]))
	}
	return views, nil
}

func validateName(name string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("username can not be empty")
	}
	if len(name) > MaxUsernameLength {
		return fmt.Errorf("username can not be longer than %d bytes", MaxUsernameLength)
	}
	return nil
}

func uniqueName(name string, exceptID int) error {
	var count int64
	q := database.GetDB().Model(&model.User{}).Where("username = ?", name)
	if exceptID > 0 {
		q = q.Where("id <> ?", exceptID)
	}
	if err := q.Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return errors.New("username already exists")
	}
	return nil
}

// Create adds an account. role is normalised; permissions are ignored for admins.
func (s *AdminService) Create(username, password, role string, perms []string) (*AdminView, error) {
	username = strings.TrimSpace(username)
	if err := validateName(username); err != nil {
		return nil, err
	}
	if password == "" {
		return nil, errors.New("password can not be empty")
	}
	if err := uniqueName(username, 0); err != nil {
		return nil, err
	}
	hash, err := crypto.HashPasswordAsBcrypt(password)
	if err != nil {
		return nil, err
	}
	newRole := roleOrDefault(role)
	set := permission.DefaultSet(newRole)
	if perms != nil {
		set = permission.Set{}
		for _, key := range perms {
			set[key] = true
		}
	}
	user := &model.User{
		Username:    username,
		Password:    hash,
		Role:        newRole,
		Permissions: permission.Encode(set),
	}
	if err := database.GetDB().Create(user).Error; err != nil {
		return nil, err
	}
	view := viewOf(user)
	return &view, nil
}

// Update changes an account. An empty password keeps the stored one; an
// operator can never rewrite its own role or capabilities.
func (s *AdminService) Update(id int, username, password, role string, perms []string, actorID int) error {
	if id == actorID {
		return errors.New("you can not edit your own account")
	}
	username = strings.TrimSpace(username)
	if err := validateName(username); err != nil {
		return err
	}
	user := &model.User{}
	if err := database.GetDB().First(user, id).Error; err != nil {
		return err
	}
	if err := uniqueName(username, id); err != nil {
		return err
	}
	newRole := roleOrDefault(role)
	if user.Role == permission.RoleAdmin && newRole != permission.RoleAdmin {
		var admins int64
		if err := database.GetDB().Model(&model.User{}).Where("role = ? OR role IS NULL OR role = ''", permission.RoleAdmin).Count(&admins).Error; err != nil {
			return err
		}
		if admins <= 1 {
			return errors.New("at least one admin is required")
		}
	}
	set := permission.Parse(user.Permissions)
	if perms != nil {
		set = permission.Set{}
		for _, key := range perms {
			set[key] = true
		}
	} else if newRole != permission.NormalizeRole(user.Role) {
		set = permission.DefaultSet(newRole)
	}
	updates := map[string]any{
		"username":    username,
		"role":        newRole,
		"permissions": permission.Encode(set),
		"login_epoch": gorm.Expr("login_epoch + 1"),
	}
	if password != "" {
		hash, err := crypto.HashPasswordAsBcrypt(password)
		if err != nil {
			return err
		}
		updates["password"] = hash
	}
	return database.GetDB().Model(&model.User{}).Where("id = ?", id).Updates(updates).Error
}

// Delete removes an account; the caller's own account and the last admin stay.
func (s *AdminService) Delete(id, actorID int) error {
	if id == actorID {
		return errors.New("you can not delete your own account")
	}
	user := &model.User{}
	if err := database.GetDB().First(user, id).Error; err != nil {
		return err
	}
	if user.Role == permission.RoleAdmin || user.Role == "" {
		var admins int64
		if err := database.GetDB().Model(&model.User{}).Where("role = ? OR role IS NULL OR role = ''", permission.RoleAdmin).Count(&admins).Error; err != nil {
			return err
		}
		if admins <= 1 {
			return errors.New("at least one admin is required")
		}
	}
	var owned int64
	if err := database.GetDB().Model(&model.Inbound{}).Where("user_id = ?", id).Count(&owned).Error; err != nil {
		return err
	}
	if owned > 0 {
		return errors.New("this admin still owns inbounds; move or delete them first")
	}
	return database.GetDB().Delete(&model.User{}, id).Error
}
