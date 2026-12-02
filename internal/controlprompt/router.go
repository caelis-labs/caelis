package controlprompt

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	controlagents "github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
)

// router dispatches surface-neutral prompt input through RouterService.
type router struct {
	service               RouterService
	skillResolver         SkillResolver
	commandNames          func(context.Context, RouterService) []string
	coreCommandAllowed    func(context.Context, string) bool
	dynamicCommandAllowed func(context.Context, string) bool
	privateSlashHandler   PrivateSlashHandler
}

// New builds the shared surface-neutral prompt router.
func New(cfg RouterConfig) Router {
	resolver, _ := cfg.Service.(SkillResolver)
	return router{
		service:               cfg.Service,
		skillResolver:         resolver,
		commandNames:          cfg.CommandNames,
		coreCommandAllowed:    cfg.CoreCommandAllowed,
		dynamicCommandAllowed: cfg.DynamicCommandAllowed,
		privateSlashHandler:   cfg.PrivateSlashHandler,
	}
}

func (r router) Route(ctx context.Context, req Request) (Result, error) {
	ctx = contextOrBackground(ctx)
	if r.service == nil {
		return Result{}, fmt.Errorf("control prompt: service is required")
	}
	text := strings.TrimSpace(req.Submission.Text)
	if cmd, args, argsStart, ok := ParseSlash(text); ok {
		if result, handled, err := r.dispatchPrivateSlash(ctx, PrivateSlashRequest{
			Command:     cmd,
			Args:        args,
			ArgsStart:   argsStart,
			FullText:    text,
			Attachments: req.Submission.Attachments,
		}); handled || err != nil {
			return result, err
		}
		status, statusErr := r.service.AgentStatus(ctx)
		if statusErr != nil {
			if cmd == "compact" {
				return Result{}, fmt.Errorf("cannot determine whether to run /compact: %w", statusErr)
			}
			status = AgentStatusSnapshot{}
		}
		host := ReadHostAgentSlashes(ctx, r.service, status, func(name string) bool {
			return r.dynamicSlashAllowed(ctx, name)
		})
		if config, found := controllerConfigCommand(ControllerConfigCommands(status, host), cmd); found {
			if err := req.beforeCommand(ctx); err != nil {
				return Result{}, err
			}
			return r.configureController(ctx, status, config, args)
		}
		if remote := ControllerAgentSlashes(status, host)[cmd]; remote != "" {
			if strings.HasPrefix(cmd, agentSlashPrefix) {
				// Replace only the disambiguating prefix. Keep arguments and attachment offsets.
				line := []rune(req.Submission.Text)
				start := 0
				for start < len(line) && unicode.IsSpace(line[start]) {
					start++
				}
				offset := len([]rune(agentSlashPrefix))
				req.Submission.Text = string(line[:start+1]) + string(line[start+1+offset:])
				for i := range req.Submission.Attachments {
					req.Submission.Attachments[i].Offset -= offset
				}
			}
			req.Submission.ExpectedSessionID = status.SessionID
			req.Submission.ExpectedControllerEpoch = status.ControllerEpoch
			return r.submit(ctx, req)
		}
		activeACP := status.ControllerKind == string(session.ControllerKindACP)
		if (cmd != "compact" || !activeACP) && r.shouldDispatchSlash(ctx, cmd, host) {
			if err := req.beforeCommand(ctx); err != nil {
				return Result{}, err
			}
			// A bound role starts work even when a participant shares its bare
			// handle. A qualified run name still continues that participant.
			return r.dispatchSlash(ctx, cmd, args, argsStart, text, req, !host.starts(cmd) && host.continues(cmd))
		}
		// ACP compaction without an announcement is ordinary input.
		if cmd != "compact" {
			if result, handled, err := r.dispatchDirectSkill(ctx, cmd, args, argsStart, req); handled || err != nil {
				return result, err
			}
		}
		// Best-effort: slash-like prose that does not exactly resolve a
		// configured command or skill is an ordinary prompt.
	}
	return r.submit(ctx, req)
}

func (r router) submit(ctx context.Context, req Request) (Result, error) {
	turn, err := r.service.Submit(ctx, req.Submission)
	if err != nil {
		return Result{}, FriendlyCommandError("submit", err)
	}
	if turn == nil {
		return Result{Handled: true, ContinueRunning: true, SuppressTurnDivider: true}, nil
	}
	return Result{Handled: true, Turn: turn}, nil
}

func (req Request) beforeCommand(ctx context.Context) error {
	if req.BeforeCommand != nil {
		return req.BeforeCommand(ctx)
	}
	return nil
}

func (r router) shouldDispatchSlash(ctx context.Context, cmd string, host HostAgentSlashes) bool {
	if IsSharedKnown(cmd) && !r.coreSlashAllowed(ctx, cmd) {
		return false
	}
	return (IsSharedKnown(cmd) && hostSlash(cmd)) || host.starts(cmd) || host.continues(cmd)
}

func (r router) dispatchPrivateSlash(ctx context.Context, req PrivateSlashRequest) (Result, bool, error) {
	if r.privateSlashHandler == nil {
		return Result{}, false, nil
	}
	result, handled, err := r.privateSlashHandler(contextOrBackground(ctx), req)
	if !handled || err != nil {
		return result, handled, err
	}
	if !result.Handled {
		result.Handled = true
	}
	return result, true, nil
}

func (r router) coreSlashAllowed(ctx context.Context, cmd string) bool {
	if r.coreCommandAllowed == nil {
		return true
	}
	return r.coreCommandAllowed(contextOrBackground(ctx), strings.ToLower(strings.TrimSpace(cmd)))
}

func (r router) dynamicSlashAllowed(ctx context.Context, cmd string) bool {
	if r.dynamicCommandAllowed == nil {
		return true
	}
	return r.dynamicCommandAllowed(contextOrBackground(ctx), strings.ToLower(strings.TrimSpace(cmd)))
}

func (r router) helpCommandNames(ctx context.Context) []string {
	if r.commandNames != nil {
		return r.commandNames(ctx, r.service)
	}
	return DefaultSharedNames()
}

func (r router) noticeResult(text string) Result {
	return Result{
		Handled:             true,
		Events:              []eventstream.Envelope{notice(text)},
		SuppressTurnDivider: true,
	}
}

func (r router) slashResult(result SlashCommandResult) Result {
	return Result{
		Handled:             true,
		SlashResult:         &result,
		SuppressTurnDivider: true,
	}
}

func directAgentRuns(status AgentStatusSnapshot) []controlagents.Run {
	runs := make([]controlagents.Run, 0, len(status.Participants))
	for _, participant := range status.Participants {
		runs = append(runs, controlagents.DirectRunFromParticipant(participant.Label, participant.Kind, participant.Role, participant.Source))
	}
	return runs
}

func notice(text string) eventstream.Envelope {
	return eventstream.Envelope{
		Kind:   eventstream.KindNotice,
		Notice: strings.TrimSpace(text),
	}
}

func contextOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}
