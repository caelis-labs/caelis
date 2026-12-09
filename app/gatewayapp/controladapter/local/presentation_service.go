package local

import (
	"context"
	"errors"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/app/gatewayapp"
	appserver "github.com/caelis-labs/caelis/control/appserver"
)

// PresentationService projects protocol-neutral mode, config, model, and
// command state while all writes remain owned by focused Configuration
// commands. ACP wire mapping belongs outside this local Host adapter.
type PresentationService struct {
	sessions   session.Reader
	source     gatewayapp.PresentationSource
	authorizer appserver.Authorizer
}

func newPresentationService(
	sessions session.Reader,
	source gatewayapp.PresentationSource,
	authorizer appserver.Authorizer,
) (*PresentationService, error) {
	if sessions == nil || source == nil || authorizer == nil {
		return nil, errors.New("app/gatewayapp/controladapter/local: presentation service dependencies are required")
	}
	return &PresentationService{sessions: sessions, source: source, authorizer: authorizer}, nil
}

func (s *PresentationService) PresentationSnapshot(ctx context.Context, principal appserver.Principal, req appserver.PresentationRequest) (appserver.PresentationSnapshot, error) {
	active, err := s.authorizedSession(ctx, principal, appserver.ActionSessionInspect, req.SessionID)
	if err != nil {
		return appserver.PresentationSnapshot{}, err
	}
	modes, err := s.source.SessionModes(ctx, active)
	if err != nil {
		return appserver.PresentationSnapshot{}, err
	}
	configs, err := s.source.SessionConfigOptions(ctx, active)
	if err != nil {
		return appserver.PresentationSnapshot{}, err
	}
	models, err := s.source.SessionModels(ctx, active)
	if err != nil {
		return appserver.PresentationSnapshot{}, err
	}
	commands, err := s.source.AvailableCommands(ctx, active.SessionID)
	if err != nil {
		return appserver.PresentationSnapshot{}, err
	}
	return appserver.PresentationSnapshot{Modes: modes, ConfigOptions: configs, Models: models, Commands: commands}, nil
}

func (s *PresentationService) PresentationCapabilities(ctx context.Context, principal appserver.Principal) (appserver.PresentationCapabilities, error) {
	if err := authorizeHostCapability(principal); err != nil {
		return appserver.PresentationCapabilities{}, err
	}
	caps, err := s.source.PromptCapabilities(ctx)
	if err != nil {
		return appserver.PresentationCapabilities{}, err
	}
	return caps, nil
}

func (s *PresentationService) authorizedSession(ctx context.Context, principal appserver.Principal, action appserver.Action, sessionID string) (session.Session, error) {
	if s == nil || s.sessions == nil || s.source == nil {
		return session.Session{}, errors.New("app/gatewayapp/controladapter/local: presentation service is unavailable")
	}
	sessionID = strings.TrimSpace(sessionID)
	if err := s.authorizer.Authorize(ctx, principal, action, sessionID); err != nil {
		return session.Session{}, err
	}
	return s.sessions.Session(ctx, session.SessionRef{SessionID: sessionID})
}

var _ appserver.PresentationService = (*PresentationService)(nil)
