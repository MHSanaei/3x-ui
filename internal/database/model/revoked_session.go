package model

// RevokedSession is a panel login that was ended while copies of its signed cookie could still
// be accepted. ExpiresAt (Unix milliseconds) is when none of them can be any more.
type RevokedSession struct {
	Id        string `gorm:"primaryKey;size:32"`
	ExpiresAt int64  `gorm:"index"`
}
