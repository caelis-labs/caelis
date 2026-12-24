package controller

import (
	"context"
	"errors"
	"strings"

	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/controller"
	"github.com/caelis-labs/caelis/control/acppermission"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/client"
)

type draftPermissionHandler func(context.Context, v2.RequestPermissionRequest) (v2.RequestPermissionResponse, error)
type draftPermissionSetupKey struct{}

// The setup context passes the callback alongside the existing injected client
// starter. It carries no principal or grant authority; each invocation checks
// the same bound endpoint and uses its existing Runtime requester.
func withDraftPermissionHandler(ctx context.Context, handler draftPermissionHandler) context.Context {
	return context.WithValue(ctx, draftPermissionSetupKey{}, handler)
}

func (r *controllerRun) draftPermissionHandler(ctx context.Context, req v2.RequestPermissionRequest) (v2.RequestPermissionResponse, error) {
	if r == nil {
		return v2.RequestPermissionResponse{}, errACPPermissionSessionMismatchEndpoint
	}
	r.mu.Lock()
	remote, mode, requester, agent, handle := r.remoteSessionID, r.turnMode, r.approvalRequester, r.agent, r.handle
	workdir := pickWorkDir(r.cfg.WorkDir, r.cwd)
	r.mu.Unlock()
	ctx, stop := bindPermissionToTurn(ctx, handle)
	defer stop()
	return dispatchBoundDraftPermission(ctx, remote, workdir, agent, mode, requester, req)
}

func (r *participantRun) draftPermissionHandler(ctx context.Context, req v2.RequestPermissionRequest) (v2.RequestPermissionResponse, error) {
	if r == nil {
		return v2.RequestPermissionResponse{}, errACPPermissionSessionMismatchEndpoint
	}
	r.mu.Lock()
	remote, mode, requester, agent, handle := r.remoteSessionID, r.turnMode, r.approvalRequester, r.agent, r.handle
	workdir := strings.TrimSpace(r.cwd)
	r.mu.Unlock()
	ctx, stop := bindPermissionToTurn(ctx, handle)
	defer stop()
	return dispatchBoundDraftPermission(ctx, remote, workdir, agent, mode, requester, req)
}

func dispatchBoundDraftPermission(ctx context.Context, boundID string, workingDirectory, agent, mode string, requester controller.ApprovalRequester, req v2.RequestPermissionRequest) (v2.RequestPermissionResponse, error) {
	if boundID == "" || boundID != string(req.SessionId) {
		return v2.RequestPermissionResponse{}, errACPPermissionSessionMismatchEndpoint
	}
	if requester == nil || ctx.Err() != nil {
		return acppermission.ResponseToDraft(req, controller.ApprovalResponse{})
	}
	permission, err := client.ResolveDraftPermission(ctx, req)
	if err != nil {
		return v2.RequestPermissionResponse{}, err
	}
	response, err := requester.RequestControllerApproval(ctx, controller.ApprovalRequest{EndpointSessionID: boundID, WorkingDirectory: strings.TrimSpace(workingDirectory), Agent: agent, Mode: mode, Approval: permission})
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return acppermission.ResponseToDraft(req, controller.ApprovalResponse{})
		}
		return v2.RequestPermissionResponse{}, err
	}
	return acppermission.ResponseToDraft(req, response)
}
