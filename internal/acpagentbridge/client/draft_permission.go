package client

import (
	"context"
	"errors"
	"slices"

	acp "github.com/caelis-labs/acp-go-sdk"
	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/acppermission"
)

type localApprovalReaderKey struct{}

// ResolveDraftPermission projects a standard v2 request. On a scoped local
// channel it also verifies the currently pending approval with its native owner.
func ResolveDraftPermission(ctx context.Context, request v2.RequestPermissionRequest) (*session.ProtocolApproval, error) {
	inbound, _ := acp.InboundInfoFromContext(ctx)
	wire, err := acppermission.RequestFromDraft(request, inbound.RequestID)
	if err != nil {
		return nil, err
	}
	inspect, _ := ctx.Value(localApprovalReaderKey{}).(func(context.Context, string) (*session.ProtocolApproval, error))
	if inspect == nil {
		return wire, nil
	}
	native, err := inspect(ctx, string(request.SessionId))
	if err != nil {
		return nil, err
	}
	if native == nil || native.ToolCall.ID != wire.ToolCall.ID || !slices.Equal(native.Options, wire.Options) {
		return nil, errors.New("acp v2: native pending approval differs from the wire request")
	}
	return native, nil
}
