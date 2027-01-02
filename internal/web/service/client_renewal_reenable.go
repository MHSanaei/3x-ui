package service

import (
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// renewalReenables reports whether the quota loop switched the client off and
// this renewal (newTotal/newExpiry, usage unchanged) clears the depletion (#5619).
func (s *ClientService) renewalReenables(email string, newTotal, newExpiry int64) bool {
	db := database.GetDB()
	var traffic xray.ClientTraffic
	if err := db.Where("email = ?", email).First(&traffic).Error; err != nil {
		return false // no enforcement row: the quota loop never switched this client off
	}
	if traffic.Enable {
		return false
	}

	if depleted, err := depletedByAnyServer(db, []xray.ClientTraffic{traffic}); err != nil || len(depleted) == 0 {
		return false // off for another reason than depletion: the operator's off stands
	}
	// The renewed limits have to clear what every server of the client has counted.
	traffic.Total, traffic.ExpiryTime = newTotal, newExpiry
	still, err := depletedByAnyServer(db, []xray.ClientTraffic{traffic})
	return err == nil && len(still) == 0
}

// cutOffWhileSaving reports a client that a traffic tick switched off during its save, by the limits that
// the save replaced: under those it has now it would have stayed on.
func cutOffWhileSaving(email string, oldTotal, oldExpiry int64) (bool, error) {
	db := database.GetDB()
	var now []xray.ClientTraffic
	if err := db.Where("email = ? AND enable = ?", email, false).Find(&now).Error; err != nil || len(now) == 0 {
		return false, err
	}
	if depleted, err := depletedByAnyServer(db, now); err != nil || len(depleted) > 0 {
		return false, err
	}
	now[0].Total, now[0].ExpiryTime = oldTotal, oldExpiry
	depleted, err := depletedByAnyServer(db, now)
	return len(depleted) > 0, err
}

// storedTrafficLimits reads a client's enforcement row; ok is false when the
// client has no row, in which case no quota state can be projected for it.
func storedTrafficLimits(email string) (total, expiry int64, ok bool) {
	var row xray.ClientTraffic
	if err := database.GetDB().Where("email = ?", email).First(&row).Error; err != nil {
		return 0, 0, false
	}
	return row.Total, row.ExpiryTime, true
}
