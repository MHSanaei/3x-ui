package xray

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/xtls/xray-core/app/proxyman/command"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/proxy/vless"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// HasInboundUser reads the running core, including inbounds no longer in the panel DB.
func (x *XrayAPI) HasInboundUser(ctx context.Context, email string) (bool, error) {
	return x.visitInboundUsers(ctx, email, func(_ string, users []*protocol.User) bool {
		for _, user := range users {
			if user.GetEmail() != "" {
				return true
			}
		}
		return false
	})
}

// RemoveBoundVLESSUsers removes only live VLESS users matching both parts of the bound credential.
// The caller serializes Xray writes and supplies a fresh desired-state check before the first removal.
func (x *XrayAPI) RemoveBoundVLESSUsers(ctx context.Context, email, id string, requireDetached func() error) error {
	bound, err := uuid.Parse(id)
	if err != nil || bound == uuid.Nil {
		return nil
	}
	credential := bound.String()
	var tags []string
	unknown, err := x.visitInboundUsers(ctx, email, func(tag string, users []*protocol.User) bool {
		if len(users) == 0 || users[0].GetEmail() != email {
			return false
		}
		if len(users) != 1 || users[0].GetAccount() == nil {
			return true
		}
		account, err := users[0].GetAccount().GetInstance()
		if err != nil {
			return true
		}
		if v, ok := account.(*vless.Account); ok && strings.EqualFold(v.GetId(), credential) {
			tags = append(tags, tag)
		}
		return false
	})
	if err != nil {
		return err
	}
	if unknown {
		return errors.New("cannot verify the live credential type for bound removal")
	}
	// Check desired and legacy memberships even if the live inventory found no match.
	if err := requireDetached(); err != nil {
		return err
	}
	for _, tag := range tags {
		if err := x.removeUser(ctx, tag, email); err != nil {
			return err
		}
	}
	return nil
}

func (x *XrayAPI) visitInboundUsers(ctx context.Context, email string, visit func(string, []*protocol.User) bool) (bool, error) {
	if x.HandlerServiceClient == nil || email == "" {
		return false, errors.New("cannot verify Xray user presence")
	}
	client := *x.HandlerServiceClient
	list, err := client.ListInbounds(ctx, &command.ListInboundsRequest{IsOnlyTags: true})
	if err != nil {
		return false, err
	}
	for _, inbound := range list.GetInbounds() {
		users, err := client.GetInboundUsers(ctx, &command.GetInboundUserRequest{Tag: inbound.GetTag(), Email: email})
		if err != nil {
			// Xray reports this capability result only after it finds the live handler.
			if st := status.Convert(err); st.Code() == codes.Unknown && st.Message() == "app/proxyman/command: proxy is not a UserManager" {
				continue
			}
			return false, err
		}
		if visit(inbound.GetTag(), users.GetUsers()) {
			return true, nil
		}
	}
	return false, ctx.Err()
}
