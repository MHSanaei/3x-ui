package model

// ClientNodeLimit caps what one client may use on one node (#7379). Total is in bytes, as are Up and Down, the
// usage of the running period there; it also counts toward the client's own quota.
type ClientNodeLimit struct {
	ClientId int   `json:"clientId" gorm:"primaryKey;autoIncrement:false"`
	NodeId   int   `json:"nodeId" gorm:"primaryKey;autoIncrement:false;index"`
	Total    int64 `json:"total" gorm:"not null;default:0"`
	Up       int64 `json:"up" gorm:"not null;default:0"`
	Down     int64 `json:"down" gorm:"not null;default:0"`
}

func (ClientNodeLimit) TableName() string { return "client_node_limits" }

// UsedUp reports whether nothing of the limit is left.
func (l *ClientNodeLimit) UsedUp() bool { return l.Total > 0 && l.Up+l.Down >= l.Total }
