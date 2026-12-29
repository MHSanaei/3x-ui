package model

type Passkey struct {
	ID           int    `json:"id" gorm:"primaryKey"`
	UserID       int    `json:"-" gorm:"index"`
	Origin       string `json:"origin"`
	Name         string `json:"name"`
	Handle       string `json:"-"`
	CredentialID string `json:"-" gorm:"uniqueIndex"`
	Credential   string `json:"-"`
	CreatedAt    int64  `json:"createdAt"`
	LastUsed     int64  `json:"lastUsed"`
}
