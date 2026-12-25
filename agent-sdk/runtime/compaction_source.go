package runtime

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	agent "github.com/caelis-labs/caelis/agent-sdk"
	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/internal/runtimeinput"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/chat"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/compact"
	"github.com/caelis-labs/caelis/agent-sdk/runtime/internal/requestmeta"
	"github.com/caelis-labs/caelis/agent-sdk/session"
)

type compactionAssemblyKey struct{}

type compactionAssembler interface {
	AssembleCompactionRequest(agent.Context) (model.LLM, *model.Request, func(context.Context) (func(), error), func(), error)
}

func (r *Runtime) assembleCompactionRequest(ctx context.Context, loaded session.LoadedSession, spec agent.RunRequest, turnID string) (model.LLM, *model.Request, checkpointValidator, func(), error) {
	ctx = runtimeinput.WithManagedProvenance(context.WithValue(ctx, compactionAssemblyKey{}, struct{}{}))
	a, err := r.resolveAgent(ctx, loaded.Session, loaded.Session.SessionRef, loaded.State, "", turnID, spec, nil)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	assembler, ok := a.(compactionAssembler)
	if !ok {
		return nil, nil, nil, nil, errorcode.New(errorcode.Unsupported, "agent cannot assemble model context for compaction")
	}
	llm, req, validate, release, err := assembler.AssembleCompactionRequest(agent.NewContext(agent.ContextSpec{
		Context: ctx, Session: loaded.Session, Events: compact.PromptEventsFromLatestCompact(mainInvocationEvents(loaded.Events)),
	}))
	switch wrapped := llm.(type) {
	case *autoCompactGatedLLM:
		llm = wrapped.inner
	case *autoCompactGatedSearchLLM:
		llm = wrapped.inner
	}
	return llm, req, validate, release, err
}

// Select originals from the model-visible view at the cutoff. A previous
// context replacement may already have excluded events from this view.
func retainedCompactionInputs(events []*session.Event, turnID string) []*session.Event {
	view := compact.PromptEventsFromLatestCompact(events)
	var sampledThrough uint64
	if slices.ContainsFunc(view, compactionMail) {
		sampledThrough = verifiedSampledThrough(events)
	}
	var inputs []*session.Event
	for _, e := range view {
		if e.ID == "" || e.Seq == 0 {
			continue
		}
		inTurn := turnID != "" && e.Scope != nil && e.Scope.TurnID == turnID
		mail := compactionMail(e)
		turnInput := inTurn && (e.Type == session.EventTypeUser || mail && strings.HasPrefix(e.IdempotencyKey, "turn-input:"))
		if turnInput || mail && e.Seq > sampledThrough {
			inputs = append(inputs, e)
		}
	}
	return inputs
}

func compactionMail(event *session.Event) bool {
	return session.EventTypeOf(event) == session.EventTypeContext && session.IsAgentCommunicationProtocol(event)
}

// A reply's append position can follow mail that arrived during inference.
// Verify the last sampled source against the durable prefix before dropping mail.
func verifiedSampledThrough(events []*session.Event) uint64 {
	events = mainInvocationEvents(events)
	for _, event := range slices.Backward(events) {
		if event.Scope != nil && event.Scope.Participant.ID != "" {
			continue
		}
		in := event.Invocation
		if in == nil || in.SampledThroughSeq == 0 || (event.Type != session.EventTypeAssistant && event.Type != session.EventTypeToolCall) {
			continue
		}
		end := slices.IndexFunc(events, func(e *session.Event) bool { return e.Seq == in.SampledThroughSeq })
		if end >= 0 && in.SampledThroughSeq < event.Seq {
			hash, err := requestmeta.Fingerprint(events[:end+1])
			if err == nil && hash == in.SampledPrefixHash {
				return in.SampledThroughSeq
			}
		}
		// Partial and legacy histories can lack evidence. Preserve their mail.
		break
	}
	return 0
}

// compactionCuts returns the raw cuts at which every begun model tool batch has
// all its results. A batch with unobserved results protects the remainder.
func compactionCuts(delta []*session.Event) ([]int, error) {
	pairs, err := session.PairToolFacts(delta)
	if err != nil {
		return nil, err
	}
	type span struct{ first, end int }
	batches := make(map[string]span)
	index := make(map[uint64]int, len(delta))
	for i, event := range delta {
		index[event.Seq] = i
	}
	for _, pair := range pairs {
		first := index[pair.Call.Seq]
		end := len(delta)
		if pair.Result != nil {
			end = index[pair.Result.Seq]
		}
		if prior, ok := batches[pair.BatchID]; ok {
			first, end = min(first, prior.first), max(end, prior.end)
		}
		batches[pair.BatchID] = span{first, end}
	}
	changes := make([]int, len(delta)+2)
	for _, batch := range batches {
		changes[batch.first+1]++
		changes[batch.end+1]--
	}
	var cuts []int
	var open int
	for i := 1; i <= len(delta); i++ {
		open += changes[i]
		if open == 0 {
			cuts = append(cuts, i)
		}
	}
	return cuts, nil
}

// historyBeforeInput plans against the resolved request, including dynamic
// instructions and tools. Keep every submission of this Turn outside coverage.
func (view autoCompactModelRequestView) historyBeforeInput(ctx context.Context, llm model.LLM, req *model.Request) (*model.Request, int, error) {
	end := -1
	var turn string
	for i, e := range slices.Backward(view.delta) {
		if session.EventTypeOf(e) != session.EventTypeUser {
			continue
		}
		if end >= 0 && (turn == "" || e.Scope == nil || e.Scope.TurnID != turn) {
			break
		}
		end = i
		if e.Scope != nil {
			turn = e.Scope.TurnID
		}
	}
	if end <= 0 {
		return nil, 0, noCompactionPrefix("no uncovered history before the current input")
	}
	if view.usage.Source == compact.UsageSourceEstimated {
		fixed := *req
		fixed.Messages = nil
		if estimateModelRequestTokens(&fixed)+estimatePromptEventsTokens(view.delta[end:], llm) > view.usage.EffectiveInputBudget {
			return nil, 0, noCompactionPrefix("the resolved prefix and protected input alone exceed the effective input budget")
		}
	}
	source := append(compact.LatestCompactBase(view.events), view.delta[:end]...)
	selected, err := selectCompactionPrefix(ctx, compact.Request{
		Session: view.active, Model: llm, InContextRequest: req, Events: source,
	}, false, 0, view.usage.EffectiveInputBudget)
	if err != nil {
		return nil, 0, err
	}
	return selected.InContextRequest, len(compact.EventsAfterLatestCompact(selected.Events)), nil
}

func (c *codexStyleCompactor) selectCompactionPrefix(ctx context.Context, req compact.Request, rejected bool, limit int) (compact.Request, error) {
	return selectCompactionPrefix(ctx, req, rejected, limit, compactionBudget(req.Model, c.cfg))
}

// selectCompactionPrefix projects each candidate through Chat. The latest
// checkpoint may be physically newer than the uncovered tail it precedes.
func selectCompactionPrefix(ctx context.Context, req compact.Request, rejected bool, limit, target int) (compact.Request, error) {
	base := compact.LatestCompactBase(req.Events)
	delta := compact.EventsAfterLatestCompact(req.Events)
	if len(delta) == 0 {
		if rejected {
			return compact.Request{}, noCompactionPrefix("no uncovered history")
		}
		return req, nil
	}
	cuts, err := compactionCuts(delta)
	if err != nil {
		return compact.Request{}, err
	}
	if limit > 0 {
		count := sort.SearchInts(cuts, limit)
		// Retreat geometrically when the provider window was underestimated.
		cuts = cuts[:(count+1)/2]
	}
	if rejected && len(cuts) > 0 && cuts[len(cuts)-1] == len(delta) && len(req.PendingEvents) == 0 {
		// The provider already rejected the complete request, even when local
		// estimates fit its advertised budget. Do not resend it with more input.
		cuts = cuts[:len(cuts)-1]
	}
	template := req.InContextRequest
	fixed := *template
	fixed.Messages = nil
	overhead := estimateModelRequestTokens(buildCompactionRequest(&fixed, syncCompactionPrompt))
	caps, _ := model.CapabilitiesOf(req.Model)
	prefix := func(cut int) ([]*session.Event, []model.Message, int, error) {
		events := delta[:cut]
		if base != nil {
			events = append(slices.Clone(base), events...)
		}
		messages, err := chat.ProjectMessages(ctx, req.Session, compact.PromptEventsFromLatestCompact(events))
		if !caps.ImageInput || !caps.AudioInput {
			for i, message := range messages {
				messages[i], _ = requestmeta.HistoryMedia(message, caps)
			}
		}
		total := overhead
		for _, message := range messages {
			total += estimateMessageTokens(message)
		}
		return events, messages, total, err
	}
	var projectionErr error
	n := sort.Search(len(cuts), func(i int) bool {
		_, _, total, err := prefix(cuts[i])
		if err != nil {
			projectionErr = err
		}
		return err != nil || total > target
	})
	if projectionErr != nil {
		return compact.Request{}, projectionErr
	}
	if n == 0 {
		return compact.Request{}, noCompactionPrefix("first complete message or tool batch exceeds the compaction budget")
	}
	cut := cuts[n-1]
	selected, messages, _, err := prefix(cut)
	if err != nil {
		return compact.Request{}, err
	}
	if len(messages) == 0 || !compactionPrefixSafe(messages) {
		return compact.Request{}, noCompactionPrefix("no model-visible history fits")
	}
	req.InContextRequest = compactionRequestWithMessages(template, messages)
	req.Events = selected
	return req, nil
}

func compactionRequestWithMessages(template *model.Request, messages []model.Message) *model.Request {
	if reflect.DeepEqual(template.Messages, messages) {
		return template
	}
	req := *template
	req.Messages, req.Source = messages, nil
	return &req
}

func compactionBudget(llm model.LLM, cfg CompactionConfig) int {
	window := resolveContextWindowTokens(llm, cfg.DefaultContextWindowTokens)
	effective := resolveEffectiveInputBudgetWithLimit(window, resolveMaxInputTokens(llm), resolveReserveOutputTokens(window, cfg.ReserveOutputTokens), resolveSafetyMarginTokens(window, cfg.SafetyMarginTokens))
	soft, _ := dynamicWatermarks(window, cfg.WatermarkRatio, cfg.ForceWatermarkRatio)
	return min(effective, int(float64(effective)*soft))
}

func noCompactionPrefix(detail string) error {
	return &model.ContextOverflowError{Cause: fmt.Errorf("compaction cannot make progress: %s", detail)}
}
