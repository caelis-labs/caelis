package controller

import (
	"context"
	"errors"

	"fmt"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/runtime/controller"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/client"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/internal/acputil"
)

var errACPPermissionSessionMismatchEndpoint = fmt.Errorf("ACP permission Session does not match bound endpoint")

func (r *controllerRun) permissionHandler(ctx context.Context, req client.RequestPermissionRequest) (client.RequestPermissionResponse, error) {
	if r == nil {
		return client.RequestPermissionResponse{}, errACPPermissionSessionMismatchEndpoint
	}
	r.mu.Lock()
	remoteID := r.remoteSessionID
	mode := strings.TrimSpace(r.turnMode)
	requester, handle := r.approvalRequester, r.handle
	agent := strings.TrimSpace(r.agent)
	workdir := pickWorkDir(r.cfg.WorkDir, r.cwd)
	r.mu.Unlock()
	ctx, stop := bindPermissionToTurn(ctx, handle)
	defer stop()
	return dispatchBoundEndpointPermission(ctx, remoteID, workdir, agent, mode, requester, req)
}

func (r *participantRun) permissionHandler(ctx context.Context, req client.RequestPermissionRequest) (client.RequestPermissionResponse, error) {
	if r == nil {
		return client.RequestPermissionResponse{}, errACPPermissionSessionMismatchEndpoint
	}
	r.mu.Lock()
	remoteID := r.remoteSessionID
	mode := strings.TrimSpace(r.turnMode)
	requester, handle := r.approvalRequester, r.handle
	agent := strings.TrimSpace(r.agent)
	workdir := strings.TrimSpace(r.cwd)
	r.mu.Unlock()
	ctx, stop := bindPermissionToTurn(ctx, handle)
	defer stop()
	return dispatchBoundEndpointPermission(ctx, remoteID, workdir, agent, mode, requester, req)
}

// dispatchBoundEndpointPermission fails closed when the local endpoint Session
// is unknown or the request does not name that exact Session. Activate and
// attach fail closed until the remote Session is bound. Reconnect already has
// that identity, so a matching request may proceed during resume. A bound
// request never proceeds with a blank EndpointSessionID.
func dispatchBoundEndpointPermission(
	ctx context.Context,
	boundID string,
	workingDirectory string,
	agent string,
	mode string,
	requester controller.ApprovalRequester,
	req client.RequestPermissionRequest,
) (client.RequestPermissionResponse, error) {
	boundID = strings.TrimSpace(boundID)
	if boundID == "" || boundID != string(req.SessionId) {
		return client.RequestPermissionResponse{}, errACPPermissionSessionMismatchEndpoint
	}
	select {
	case <-ctx.Done():
		return client.CancelledPermission(), nil
	default:
	}
	if requester != nil {
		approvalReq, err := translateApprovalRequest(agent, mode, req)
		if err != nil {
			return client.RequestPermissionResponse{}, err
		}
		approvalReq.EndpointSessionID = boundID
		approvalReq.WorkingDirectory = strings.TrimSpace(workingDirectory)
		resp, err := requester.RequestControllerApproval(ctx, approvalReq)
		if err != nil {
			if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				return client.CancelledPermission(), nil
			}
			return client.RequestPermissionResponse{}, err
		}
		if resp.Outcome == "cancelled" {
			return client.CancelledPermission(), nil
		}
		if selected, ok := acputil.SelectedOutcome(resp.Outcome, resp.OptionID); ok {
			for _, option := range req.Options {
				if option.OptionId == selected.Outcome.Selected.OptionId {
					return selected, nil
				}
			}
			return client.RequestPermissionResponse{}, fmt.Errorf("selected ACP permission option was not offered")
		}
	}
	return client.DenyPermission(req), nil
}

// bindPermissionToTurn keeps the inbound RPC context (including request
// correlation) while ending the review with its owning Turn.
func bindPermissionToTurn(ctx context.Context, handle *turnHandle) (context.Context, func()) {
	if handle == nil {
		return ctx, func() {}
	}
	requestCtx, cancel := context.WithCancel(ctx)
	if handle.ctx.Err() != nil {
		cancel()
	}
	stop := context.AfterFunc(handle.ctx, cancel)
	return requestCtx, func() {
		stop()
		cancel()
	}
}
