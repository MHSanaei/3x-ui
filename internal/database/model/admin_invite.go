package model

type AdminInvite struct {
	Email     string `gorm:"primaryKey" json:"email"`
	OwnerID   int    `json:"-"`
	Epoch     int64  `json:"-"`
	Digest    string `gorm:"uniqueIndex" json:"-"`
	ExpiresAt int64  `json:"expiresAt"`
}

func (u *User) InboundOwnerID() int {
	if u.OwnerID != 0 {
		return u.OwnerID
	}
	return u.Id
}
