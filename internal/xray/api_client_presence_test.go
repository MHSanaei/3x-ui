package xray

import (
	"context"
	"testing"

	"github.com/xtls/xray-core/app/proxyman/command"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/core"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type unavailableUserInventory struct {
	command.HandlerServiceClient
	unknownCredential bool
}

func (unavailableUserInventory) ListInbounds(context.Context, *command.ListInboundsRequest, ...grpc.CallOption) (*command.ListInboundsResponse, error) {
	return &command.ListInboundsResponse{Inbounds: []*core.InboundHandlerConfig{{Tag: "unavailable"}}}, nil
}

func (f unavailableUserInventory) GetInboundUsers(_ context.Context, req *command.GetInboundUserRequest, _ ...grpc.CallOption) (*command.GetInboundUserResponse, error) {
	if f.unknownCredential {
		return &command.GetInboundUserResponse{Users: []*protocol.User{{Email: req.GetEmail()}}}, nil
	}
	return nil, status.Error(codes.Unavailable, "fixture inventory unavailable")
}

func TestBoundVLESSCleanupRejectsUnavailableInventory(t *testing.T) {
	var client command.HandlerServiceClient = unavailableUserInventory{}
	api := &XrayAPI{HandlerServiceClient: &client}
	const email = "client@example.test"
	if _, err := api.HasInboundUser(t.Context(), email); status.Code(err) != codes.Unavailable {
		t.Fatalf("unavailable inventory counted as absence: %v", err)
	}
	err := api.RemoveBoundVLESSUsers(t.Context(), email, "b831381d-6324-4d53-ad4f-8cda48b30812", func() error {
		t.Fatal("cleanup considered removing users after an inventory error")
		return nil
	})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("cleanup masked an unavailable inventory: %v", err)
	}
	client = unavailableUserInventory{unknownCredential: true}
	if err := api.RemoveBoundVLESSUsers(t.Context(), email, "b831381d-6324-4d53-ad4f-8cda48b30812", func() error {
		t.Fatal("cleanup advanced past an unreadable credential")
		return nil
	}); err == nil {
		t.Fatal("cleanup accepted a missing live credential")
	}
}
