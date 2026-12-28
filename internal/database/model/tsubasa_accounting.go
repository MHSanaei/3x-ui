package model

// TsubasaCounterGeneration identifies one explicitly owned process; tokens are never reused.
// Closed generations reject samples, including after inbound or client recreation.
type TsubasaCounterGeneration struct {
	Generation   string `json:"-" gorm:"primaryKey;size:36"`
	InboundID    int    `json:"-" gorm:"not null;index:idx_tsubasa_generation_active,priority:1"`
	Active       bool   `json:"-" gorm:"not null;index:idx_tsubasa_generation_active,priority:2"`
	StartedAt    int64  `json:"-" gorm:"not null"`
	BootID       string `json:"-" gorm:"size:36;not null;default:''"`
	PIDNamespace string `json:"-" gorm:"column:pid_namespace;size:64;not null;default:''"`
	PID          int    `json:"-" gorm:"not null;default:0"`
	StartTicks   int64  `json:"-" gorm:"not null;default:0"`
	LastSampleAt int64  `json:"-" gorm:"not null;default:0"`
	ClosedAt     int64  `json:"-" gorm:"not null;default:0"`
}

func (TsubasaCounterGeneration) TableName() string { return "tsubasa_counter_generations" }

// TsubasaCounterCursor pins cumulative core counters to exact normalized membership and traffic row.
// Stores no password, address or subscription token; upstream peer names alone are insufficient.
type TsubasaCounterCursor struct {
	Generation   string `json:"-" gorm:"primaryKey;size:36;uniqueIndex:idx_tsubasa_cursor_peer,priority:1"`
	ClientID     int    `json:"-" gorm:"primaryKey;autoIncrement:false"`
	InboundID    int    `json:"-" gorm:"not null;index"`
	Incarnation  string `json:"-" gorm:"not null"`
	PeerName     string `json:"-" gorm:"not null;size:64;uniqueIndex:idx_tsubasa_cursor_peer,priority:2"`
	Email        string `json:"-" gorm:"not null"`
	TrafficID    int    `json:"-" gorm:"not null"`
	RawFrom      int64  `json:"-" gorm:"not null;default:0"`
	RawTo        int64  `json:"-" gorm:"not null;default:0"`
	SinceUnix    int64  `json:"-" gorm:"not null;default:0"`
	Sessions     int64  `json:"-" gorm:"not null;default:0"`
	Flows        int64  `json:"-" gorm:"not null;default:0"`
	LastSampleAt int64  `json:"-" gorm:"not null;default:0"`
}

func (TsubasaCounterCursor) TableName() string { return "tsubasa_counter_cursors" }
