package service

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// tickAfterRead runs one traffic tick right after the read-th query that write does outside a transaction,
// and returns how many such queries there were.
func tickAfterRead(t *testing.T, inboundSvc *InboundService, read int, tick *xray.ClientTraffic, write func() error) int {
	t.Helper()
	var reads atomic.Int64
	var ticking, done atomic.Bool
	if err := database.GetDB().Callback().Query().After("gorm:after_query").Register("test:tick", func(db *gorm.DB) {
		if _, inTx := db.Statement.ConnPool.(gorm.TxCommitter); inTx || ticking.Load() || done.Load() {
			return
		}
		if reads.Add(1)-1 != int64(read) {
			return
		}
		ticking.Store(true)
		defer ticking.Store(false)
		if _, _, err := inboundSvc.AddTraffic(nil, []*xray.ClientTraffic{tick}); err != nil {
			t.Errorf("tick: %v", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := write(); err != nil {
		t.Errorf("write: %v", err)
	}
	done.Store(true)
	return int(reads.Load())
}

// A traffic tick can cut a client off or start its period while a write of that client is under way. The write
// kept that in the inbound settings only: its record and usage row got the values read before the tick.
func TestATickDuringAClientWriteReachesItsRecordAndUsageRow(t *testing.T) {
	const email = "tick@x"
	// The tick runs inside the write here, so a wait for that write's push to a node would take its full time.
	shortenTimeout(t, &nodeClientPushTimeout, time.Millisecond)
	week, future := int64(-7*86400000), time.Now().Add(240*time.Hour).UnixMilli()
	svc, inboundSvc := &ClientService{}, &InboundService{}
	adjust := func(days int, bytes int64, flow string) func() error {
		return func() error {
			_, _, err := svc.BulkAdjust(inboundSvc, []string{email}, days, bytes, flow, nil, "")
			return err
		}
	}
	update := func(body string) func() error {
		return func() error {
			_, err := svc.UpdateByEmailJSON(inboundSvc, email, []byte(body))
			return err
		}
	}
	for _, tc := range []struct {
		name         string
		expiry, used int64
		write        func() error
		staysOn      bool
	}{
		{"bulk flow, cut off", 0, 200, adjust(0, 0, "none"), false},
		{"bulk days, cut off", future, 200, adjust(7, 0, ""), false},
		{"bulk bytes, first use", week, 1, adjust(0, 1000, ""), true},
		{"bulk disable, first use", week, 1, func() error {
			_, _, err := svc.BulkSetEnable(inboundSvc, []string{email}, false)
			return err
		}, false},
		{"comment, first use", week, 1, update(`{"comment":"hi"}`), true},
		{"quota raised, cut off", 0, 200, update(`{"totalGB":1000}`), true},
		{"bot limit, first use", week, 1, func() error {
			_, err := svc.ResetClientIpLimitByEmail(inboundSvc, email, 3)
			return err
		}, true},
	} {
		for _, onNode := range []bool{false, true} {
			reads := 1
			for read := 0; read < reads; read++ {
				t.Run(fmt.Sprintf("%s onNode=%t read=%d", tc.name, onNode, read), func(t *testing.T) {
					setupBulkDB(t)
					ib := mkInbound(t, 21240, model.VLESS, `{"clients":[],"decryption":"none"}`)
					if onNode {
						ib = mkNodeInbound(t, 21241, model.VLESS, `{"clients":[],"decryption":"none"}`)
					}
					if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
						Client:     model.Client{Email: email, SubID: "sub-tick", Enable: true, TotalGB: 100, ExpiryTime: tc.expiry},
						InboundIds: []int{ib.Id},
					}); err != nil {
						t.Fatal(err)
					}
					reads = tickAfterRead(t, inboundSvc, read, &xray.ClientTraffic{Email: email, Up: tc.used}, tc.write)
					if _, _, err := inboundSvc.AddTraffic(nil, nil); err != nil {
						t.Fatal(err)
					}

					entry, record, usage := inboundClientByEmail(t, ib.Id, email), lookupClientRecord(t, email), trafficOf(t, email)
					type state struct {
						on            bool
						quota, expiry int64
					}
					settings := state{entry.Enable, entry.TotalGB, entry.ExpiryTime}
					if settings != (state{record.Enable, record.TotalGB, record.ExpiryTime}) || settings != (state{usage.Enable, usage.Total, usage.ExpiryTime}) {
						t.Errorf("settings %+v, record on=%t quota=%d expiry=%d, usage row on=%t quota=%d expiry=%d", settings,
							record.Enable, record.TotalGB, record.ExpiryTime, usage.Enable, usage.Total, usage.ExpiryTime)
					}
					if entry.Enable != tc.staysOn {
						t.Errorf("client is on: %t, want %t", entry.Enable, tc.staysOn)
					}
				})
			}
		}
	}
}
