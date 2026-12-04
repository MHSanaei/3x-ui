package xray

import (
	"context"
	"errors"

	"github.com/xtls/xray-core/app/proxyman/command"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// HasInboundUser reads the running core, including inbounds no longer in the panel DB.
func (x *XrayAPI) HasInboundUser(ctx context.Context, email string) (bool, error) {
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
			// The panel's Xray API handler does not serve clients.
			if st := status.Convert(err); inbound.GetTag() == "api" && st.Code() == codes.Unknown && st.Message() == "app/proxyman/command: proxy is not a UserManager" {
				continue
			}
			return false, err
		}
		for _, user := range users.GetUsers() {
			if user.GetEmail() != "" {
				return true, nil
			}
		}
	}
	return false, ctx.Err()
}
