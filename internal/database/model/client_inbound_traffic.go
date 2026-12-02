package model

type ClientInboundTraffic struct {
	ClientID        int `gorm:"primaryKey;autoIncrement:false"`
	InboundID       int `gorm:"primaryKey;autoIncrement:false;index"`
	InboundName     string
	Up              int64
	Down            int64
	StartedAt       int64
	Period          int64
	LifetimeUp      int64
	LifetimeDown    int64
	SourceInboundID int `gorm:"not null;default:0"`
	SourceClientID  int `gorm:"not null;default:0"`
	SourcePeriod    int64
	SourceUp        int64
	SourceDown      int64
	Synchronized    int64
	AwaitingReset   bool
	SourceEpoch     string `gorm:"not null;default:''"`
}

type NodeInboundUsageSnapshot struct {
	NodeID    int `gorm:"primaryKey;autoIncrement:false"`
	Epoch     string
	FetchedAt int64
}
