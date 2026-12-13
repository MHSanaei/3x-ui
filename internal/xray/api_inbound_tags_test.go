package xray

import (
	"context"
	"testing"

	"github.com/xtls/xray-core/app/proxyman/command"
	"github.com/xtls/xray-core/core"
	"google.golang.org/grpc"
)

type tagInventory struct {
	command.HandlerServiceClient
	tags []string
}

func (f tagInventory) ListInbounds(context.Context, *command.ListInboundsRequest, ...grpc.CallOption) (*command.ListInboundsResponse, error) {
	inbounds := make([]*core.InboundHandlerConfig, 0, len(f.tags))
	for _, tag := range f.tags {
		inbounds = append(inbounds, &core.InboundHandlerConfig{Tag: tag})
	}
	return &command.ListInboundsResponse{Inbounds: inbounds}, nil
}

func TestListInboundTags(t *testing.T) {
	var client command.HandlerServiceClient = tagInventory{tags: []string{"alpha", "", "beta"}}
	api := &XrayAPI{HandlerServiceClient: &client}
	tags, err := api.ListInboundTags(context.Background())
	if err != nil {
		t.Fatalf("ListInboundTags: %v", err)
	}
	if len(tags) != 2 || tags[0] != "alpha" || tags[1] != "beta" {
		t.Fatalf("tags = %v, want [alpha beta]", tags)
	}
}
