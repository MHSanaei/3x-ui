package service

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestBulkCreateAllocatesSubscriptionIDsAcrossConcurrentBatches(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)
	db := database.GetDB()
	const prefix = "test_%!"
	for i, suffix := range []int{1, 3} {
		row := model.ClientRecord{Email: fmt.Sprintf("existing-%d@example.test", i), SubID: fmt.Sprintf("%s-%d", prefix, suffix)}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	inbounds := []*model.Inbound{
		mkInbound(t, 27601, model.VLESS, `{"clients":[]}`),
		mkInbound(t, 27602, model.VLESS, `{"clients":[]}`),
	}
	start := make(chan struct{})
	done := make(chan error, len(inbounds))
	for i, inbound := range inbounds {
		go func() {
			items := make([]ClientCreatePayload, 2)
			for j := range items {
				items[j] = ClientCreatePayload{
					Client:      model.Client{Email: fmt.Sprintf("batch-%d-%d@example.test", i, j), Enable: true},
					InboundIds:  []int{inbound.Id},
					SubIDPrefix: prefix,
				}
			}
			<-start
			result, _, err := (&ClientService{}).BulkCreate(&InboundService{}, items)
			if err == nil && (result.Created != len(items) || len(result.Skipped) != 0) {
				err = fmt.Errorf("created %d, skipped %v", result.Created, result.Skipped)
			}
			done <- err
		}()
	}
	close(start)
	for range inbounds {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	var got []string
	if err := db.Model(&model.ClientRecord{}).Order("sub_id").Pluck("sub_id", &got).Error; err != nil {
		t.Fatal(err)
	}
	want := make([]string, 6)
	for i := range want {
		want[i] = fmt.Sprintf("%s-%d", prefix, i+1)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("stored IDs = %q, want %q", got, want)
	}
}

func TestBulkCreateSubscriptionPrefixRequest(t *testing.T) {
	setupBulkDB(t)
	var request []ClientCreatePayload
	err := json.Unmarshal([]byte(`[
		{"client":{"email":"allocated@example.test"},"subIdPrefix":"label","inboundIds":[1]},
		{"client":{"email":"explicit@example.test","subId":"label-1"},"inboundIds":[1]}
	]`), &request)
	if err != nil {
		t.Fatal(err)
	}
	items, err := allocateBulkSubIDs(database.GetDB(), request)
	if err != nil {
		t.Fatal(err)
	}
	if items[0].Client.SubID != "label-2" || items[1].Client.SubID != "label-1" || request[0].Client.SubID != "" {
		t.Fatalf("allocated IDs = %q, %q", items[0].Client.SubID, items[1].Client.SubID)
	}
	request[0].Client.SubID = "conflicting"
	if _, err := allocateBulkSubIDs(database.GetDB(), request); err == nil {
		t.Fatal("expected a request with both an explicit ID and a prefix to be rejected")
	}
}
