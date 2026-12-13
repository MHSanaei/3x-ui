package xray

import (
	"context"
	"errors"

	"github.com/xtls/xray-core/app/proxyman/command"
)

// ListInboundTags reads the live handler tags without touching their users.
func (x *XrayAPI) ListInboundTags(ctx context.Context) ([]string, error) {
	if x.HandlerServiceClient == nil {
		return nil, errors.New("xray HandlerServiceClient is not initialized")
	}
	client := *x.HandlerServiceClient
	list, err := client.ListInbounds(ctx, &command.ListInboundsRequest{IsOnlyTags: true})
	if err != nil {
		return nil, err
	}
	tags := make([]string, 0, len(list.GetInbounds()))
	for _, inbound := range list.GetInbounds() {
		if tag := inbound.GetTag(); tag != "" {
			tags = append(tags, tag)
		}
	}
	return tags, nil
}
