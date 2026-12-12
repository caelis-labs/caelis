package acpagentbridge

import (
	"context"
	"errors"
	"strings"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/control/appserver/projection"
)

// LoadSession replays history before returning current options. A failed replay
// or presentation read must not grant ownership of a managed Session.
func (a *RuntimeAgent) LoadSession(ctx context.Context, req acpsdk.LoadSessionRequest, cb PromptCallbacks) (acpsdk.LoadSessionResponse, error) {
	sessionID := strings.TrimSpace(string(req.SessionId))
	meta := acpRawMeta(req.Meta)
	active, err := a.reconnectTarget(ctx, sessionID, meta)
	if err != nil {
		return acpsdk.LoadSessionResponse{}, err
	}
	if cb != nil {
		cb = normalizingPromptCallbacks{inner: cb}
	}
	if a.sessionClient != nil {
		if err := a.replayClient(ctx, sessionID, cb); err != nil {
			return acpsdk.LoadSessionResponse{}, err
		}
		// Reload the authorized target after consuming the feed. A Host
		// replacement may have occurred while the client was receiving it.
		active, err = a.reconnectTarget(ctx, sessionID, meta)
	} else {
		active, err = a.replayDirect(ctx, active.SessionRef, cb)
	}
	if err != nil {
		return acpsdk.LoadSessionResponse{}, err
	}
	modes, options, err := a.sessionOptions(ctx, active)
	if err != nil {
		return acpsdk.LoadSessionResponse{}, err
	}
	a.rememberManagedSession(active)
	return acpsdk.LoadSessionResponse{Modes: modes, ConfigOptions: options}, nil
}

func (a *RuntimeAgent) replayDirect(ctx context.Context, ref session.SessionRef, cb PromptCallbacks) (session.Session, error) {
	loaded, err := a.sessions.LoadSession(ctx, session.LoadSessionRequest{SessionRef: ref})
	if err != nil || cb == nil {
		return loaded.Session, err
	}
	for _, event := range loaded.Events {
		if event == nil {
			continue
		}
		notifications, err := projectSessionEventNotifications(ref.SessionID, event)
		if err != nil {
			return session.Session{}, err
		}
		for _, notification := range notifications {
			if err := cb.SessionUpdate(ctx, normalizeSpawnReplay(event, notification)); err != nil {
				return session.Session{}, err
			}
		}
	}
	return loaded.Session, nil
}

func (a *RuntimeAgent) replayClient(ctx context.Context, sessionID string, cb PromptCallbacks) error {
	reconnected, err := a.sessionClient.Reconnect(ctx, appserver.ReconnectRequest{SessionID: sessionID})
	if err != nil {
		return err
	}
	if reconnected.Subscription == nil {
		return errors.New("internal/acpagentbridge: Session reconnect returned no subscription")
	}
	defer reconnected.Subscription.Close()
	if cb != nil {
		filter := newACPNarrativeFilter(false)
		assembler := &appserver.FeedDeliveryAssembler{}
		irreversible := false
		for delivery := range reconnected.Subscription.Deliveries() {
			events, replacement, err := assembler.Accept(delivery)
			if err != nil {
				return err
			}
			if replacement && irreversible {
				return errors.New("internal/acpagentbridge: Session replacement crossed emitted ACP load output")
			}
			for _, envelope := range events {
				if err := a.emitControlBackfillEnvelope(ctx, cb, sessionID, envelope, filter); err != nil {
					return err
				}
				irreversible = true
			}
			if delivery.Kind == appserver.FeedDeliverySync {
				break
			}
		}
	}
	return reconnected.Subscription.Err()
}

// projectSessionEventNotifications owns the session/load-specific wrapping of
// durable events as ACP notifications. Eventstream-only extensions and stored
// permission prompts are intentionally not replayed through this adapter.
func projectSessionEventNotifications(fallbackSessionID string, event *session.Event) ([]eventstream.SessionNotification, error) {
	updates, err := projection.ProjectEvent(event)
	if err != nil {
		return nil, err
	}
	eventSessionID := ""
	if event != nil {
		eventSessionID = strings.TrimSpace(event.SessionID)
	}
	out := make([]eventstream.SessionNotification, 0, len(updates)+1)
	for _, update := range updates {
		if update == nil {
			continue
		}
		out = append(out, eventstream.SessionNotification{
			SessionID: firstNonEmpty(eventSessionID, fallbackSessionID),
			Update:    eventstream.CloneUpdate(update),
		})
	}
	if usage := session.UsageSnapshotFromSessionEvent(event); usage != nil && !containsUsageNotification(out) {
		update := eventstream.UsageUpdateFromSnapshot(*usage, nil)
		if event != nil && event.ContextUsage != nil {
			update = eventstream.UsageUpdateFromContextUsage(*event.ContextUsage, nil)
		}
		out = append(out, eventstream.SessionNotification{
			SessionID: firstNonEmpty(fallbackSessionID, eventSessionID),
			Update:    update,
		})
	}
	return out, nil
}

func containsUsageNotification(notifications []eventstream.SessionNotification) bool {
	for _, notification := range notifications {
		if eventstream.UpdateType(notification.Update) == eventstream.UpdateUsage {
			return true
		}
	}
	return false
}
