package service

import (
	"slices"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// TestCreateMixedScopeKeepsLocalBatchedSplice catches a mixed local/node create
// re-encoding the local settings and minting a second UUID because one remote
// target disabled the batched splice path for the whole request.
func TestCreateMixedScopeKeepsLocalBatchedSplice(t *testing.T) {
	setupClientNodeOrderDB(t)
	useTestRuntimeManager(t)
	fake := newFakeNodeHTTP(t)
	remote := realNodeInbound(t, fake, 46401, nil)
	const compact = `{"clients":[],"decryption":"none","fallbacks":[]}`
	local := mkInbound(t, 46402, model.VLESS, compact)

	const email = "mixed-splice@x"
	if _, err := (&ClientService{}).Create(&InboundService{}, &ClientCreatePayload{
		Client:     model.Client{Email: email, Enable: true},
		InboundIds: []int{local.Id, remote.Id},
	}); err != nil {
		t.Fatalf("Create across mixed scope: %v", err)
	}

	var stored model.Inbound
	if err := database.GetDB().Select("settings").First(&stored, local.Id).Error; err != nil {
		t.Fatal(err)
	}
	// The splice keeps the raw prefix and tail; the slow path reindents them.
	if strings.Contains(stored.Settings, "\n") || !strings.HasSuffix(stored.Settings, `],"decryption":"none","fallbacks":[]}`) {
		t.Fatalf("local settings were re-encoded instead of spliced: %q", stored.Settings)
	}
	localClient, ok := settingsClient(t, local.Id, email)
	if !ok {
		t.Fatalf("local settings missing %s: %q", email, stored.Settings)
	}

	fake.mu.Lock()
	adds := slices.Clone(fake.clientAdds)
	fake.mu.Unlock()
	if len(adds) != 1 || len(adds[0].InboundIds) != 1 {
		t.Fatalf("remote pushes = %+v, want one for the node inbound", adds)
	}
	rec := lookupClientRecord(t, email)
	if localClient.ID != rec.UUID || adds[0].Client.ID != rec.UUID {
		t.Fatalf("credentials diverged: local %q, record %q, node %q", localClient.ID, rec.UUID, adds[0].Client.ID)
	}
}
