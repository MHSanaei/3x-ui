package model

// MasterRouting holds the routing rules one master panel sent to this panel;
// Rules is the JSON array merged ahead of this panel's own rules.
type MasterRouting struct {
	MasterGuid string `json:"masterGuid" gorm:"primaryKey;size:64" example:"6f0c2f0e-8a52-4b0e-9d5e-3f1c2a7b9e10"`
	Rules      string `json:"rules" gorm:"type:text;not null" example:"[{\"type\":\"field\",\"domain\":[\"geosite:category-ads-all\"],\"outboundTag\":\"blocked\"}]"`
	Hash       string `json:"hash" gorm:"size:64;not null" example:"9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"`
	UpdatedAt  int64  `json:"updatedAt" gorm:"autoUpdateTime:milli" example:"1700000000000"`
}
