package service

import (
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Read exact local normalized traffic identity in a consistent snapshot, not generic cross-panel overlays or node detail.
// Tsubasa counters are sampled local records, not remote/global counters.
func withTsubasaRecordedUsage(email string, read func(*gorm.DB, xray.ClientTraffic) error) (bool, error) {
	db := database.GetDB()
	if db == nil {
		return false, ErrDatabaseRestoring
	}
	handled := false
	err := readNodeSnapshot(db, func(tx *gorm.DB) error {
		var ids []int
		if err := tx.Table("clients c").Distinct("ci.inbound_id").
			Joins("JOIN client_inbounds ci ON ci.client_id = c.id").
			Joins("JOIN inbounds ib ON ib.id = ci.inbound_id").
			Where("c.email = ? AND ib.protocol = ?", email, model.Tsubasa).
			Limit(2).Pluck("ci.inbound_id", &ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		handled = true
		if len(ids) != 1 {
			return ErrTsubasaAccountingStale
		}
		projection, err := ReadTsubasaQuotaProjection(tx, ids[0], time.Now())
		if err != nil {
			return err
		}
		peer, ok := projection.Peers[email]
		if !ok {
			return ErrTsubasaAccountingStale
		}
		var traffic xray.ClientTraffic
		if err := tx.Where("id = ? AND email = ?", peer.Binding.TrafficID, email).Take(&traffic).Error; err != nil {
			return tsubasaAccountingMissing(err)
		}
		if traffic.Up != peer.State.Up || traffic.Down != peer.State.Down ||
			traffic.Total != peer.State.Total || traffic.Enable != peer.State.OperatorEnabled {
			return ErrTsubasaAccountingStale
		}
		var client model.ClientRecord
		if err := tx.Select("id", "email", "uuid", "sub_id").Where("id = ? AND email = ?", peer.Binding.ClientID, email).
			Take(&client).Error; err != nil {
			return tsubasaAccountingMissing(err)
		}
		traffic.UUID, traffic.SubId = client.UUID, client.SubID
		return read(tx, traffic)
	})
	return handled, err
}

// TsubasaRecordedTrafficByEmail serves only the verified local recorded row.
// handled=false indicates the existing non-Tsubasa read path should be used.
func TsubasaRecordedTrafficByEmail(email string) (*xray.ClientTraffic, bool, error) {
	var result *xray.ClientTraffic
	handled, err := withTsubasaRecordedUsage(email, func(_ *gorm.DB, traffic xray.ClientTraffic) error {
		result = &traffic
		return nil
	})
	return result, handled, err
}

// TsubasaRecordedHistoryByEmail exposes archived local sampled usage windows.
// No destination/session/IP or cross-panel node detail is included.
func TsubasaRecordedHistoryByEmail(email string) (*ClientUsageHistory, bool, error) {
	var result *ClientUsageHistory
	handled, err := withTsubasaRecordedUsage(email, func(tx *gorm.DB, traffic xray.ClientTraffic) error {
		history := &ClientUsageHistory{
			Email: email, CurrentUp: traffic.Up, CurrentDown: traffic.Down,
			LifetimeUp: traffic.Up, LifetimeDown: traffic.Down,
			Windows: []model.ClientTrafficWindow{}, Nodes: []ClientNodeUsage{}, Changes: []model.ClientChangeLog{},
		}
		if err := tx.Where("email = ?", email).Order("at DESC, id DESC").Find(&history.Windows).Error; err != nil {
			return err
		}
		for _, window := range history.Windows {
			if window.Up < 0 || window.Up > database.TrafficMax || window.Down < 0 || window.Down > database.TrafficMax {
				return errTsubasaQuotaSnapshot
			}
			history.LifetimeUp = clampedTrafficAdd(history.LifetimeUp, window.Up)
			history.LifetimeDown = clampedTrafficAdd(history.LifetimeDown, window.Down)
		}
		// Keep only the recorded usage policy changes, not other historical
		// identity/token or unsupported IP/HWID metadata.
		if err := tx.Where("email = ? AND field IN ?", email, []string{"dataLimit", "enable", "expiry"}).
			Order("at DESC, id DESC").Find(&history.Changes).Error; err != nil {
			return err
		}
		result = history
		return nil
	})
	return result, handled, err
}
