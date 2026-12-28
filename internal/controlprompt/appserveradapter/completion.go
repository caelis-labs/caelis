package appserveradapter

import (
	"context"
	"errors"
	"strings"

	controlagents "github.com/caelis-labs/caelis/control/agents"
	appserver "github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/internal/controlprompt"
	"github.com/caelis-labs/caelis/internal/controlprompt/connectwizard"
)

func (a *SessionClientAdapter) CompleteFile(ctx context.Context, query string, limit int) ([]controlprompt.CompletionCandidate, error) {
	request, err := a.completionRequest(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	return a.completionClient.CompleteFile(ctx, request)
}

func (a *SessionClientAdapter) CompleteSkill(ctx context.Context, query string, limit int) ([]controlprompt.CompletionCandidate, error) {
	request, err := a.completionRequest(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	request.SessionID = a.clientSessionID()
	candidates, err := a.completionClient.CompleteSkill(ctx, request)
	if err != nil && request.SessionID != "" {
		request.SessionID = ""
		return a.completionClient.CompleteSkill(ctx, request)
	}
	return candidates, err
}

func (a *SessionClientAdapter) CompleteResume(ctx context.Context, query string, limit int) ([]controlprompt.ResumeCandidate, error) {
	request, err := a.completionRequest(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	return a.completionClient.CompleteResume(ctx, request)
}

func (a *SessionClientAdapter) CompleteSlashArg(ctx context.Context, command, query string, limit int) ([]controlprompt.SlashArgCandidate, error) {
	trimmedCommand := strings.TrimSpace(command)
	if raw, ok := strings.CutPrefix(trimmedCommand, "connect-acp-model:"); ok {
		state, err := controlagents.DecodeConnectState(raw)
		if err != nil {
			return nil, err
		}
		snapshot, err := a.DiscoverACPConnection(ctx, state.ConnectRequest(a.WorkspaceDir()))
		if err != nil {
			return nil, err
		}
		return projectConnectACPModels(snapshot, query, limit), nil
	}
	request, err := a.completionRequest(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	request.Command = trimmedCommand
	kind, payload, _ := strings.Cut(trimmedCommand, ":")
	if (kind == "connect-models" || kind == "connect-model") && connectwizard.ParseConnectWizardStatePayload(payload).Provider == "chatgpt" {
		// Sign-in is one explicit Host command. Neither it nor the Host catalog
		// belongs to the selected Session's completion fallback.
		if err := a.authenticateChatGPT(ctx); err != nil {
			return nil, err
		}
		modelconfig.ReportAuthProgress(ctx, modelconfig.AuthProgress{Provider: "chatgpt", Phase: modelconfig.AuthProgressAuthenticated})
		rows, err := a.completionClient.CompleteSlashArg(ctx, request)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return nil, context.Canceled
			}
			return nil, connectwizard.ErrChatGPTModels
		}
		return rows, nil
	}
	if request.Command == "disconnect-models" {
		if err := a.requireDeleteModels(ctx); err != nil {
			return nil, err
		}
	}
	if request.Command == "connect-options" && request.Query == "" {
		candidates, err := a.completionClient.CompleteSlashArg(ctx, request)
		if err != nil || len(candidates) > 0 {
			return candidates, err
		}
		// Older Hosts return no rows for the new selector. They own the
		// original ACP submenu until the minimum compatible Host supports it.
		request.Command = "connect-presets"
	}
	request.SessionID = a.clientSessionID()
	candidates, err := a.completionClient.CompleteSlashArg(ctx, request)
	if err != nil && request.SessionID != "" {
		request.SessionID = ""
		return a.completionClient.CompleteSlashArg(ctx, request)
	}
	return candidates, err
}

func (a *SessionClientAdapter) ResolveSkill(ctx context.Context, name string) (controlprompt.SkillResolveResult, error) {
	request, err := a.completionRequest(ctx, "", 0)
	if err != nil {
		return controlprompt.SkillResolveResult{}, err
	}
	request.Name = strings.TrimSpace(name)
	request.SessionID = a.clientSessionID()
	result, err := a.completionClient.ResolveSkill(ctx, request)
	if err != nil && request.SessionID != "" {
		request.SessionID = ""
		return a.completionClient.ResolveSkill(ctx, request)
	}
	return result, err
}

func (a *SessionClientAdapter) completionRequest(ctx context.Context, query string, limit int) (appserver.CompletionRequest, error) {
	if a == nil || a.completionClient == nil {
		return appserver.CompletionRequest{}, errors.New("app/gatewayapp/controladapter: completion client is unavailable")
	}
	workspace := a.workspaceAddress()
	return appserver.CompletionRequest{
		WorkspaceKey: workspace.Key,
		CWD:          workspace.CWD,
		Surface:      a.surface,
		Query:        query,
		Limit:        limit,
	}, nil
}
