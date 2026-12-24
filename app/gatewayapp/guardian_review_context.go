package gatewayapp

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/approval"
	"github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/tool/builtin/spawn"
	"github.com/caelis-labs/caelis/internal/kernel"
)

const (
	guardianDelegationEvidencePage  = 96
	guardianDelegationEvidencePages = 8
	guardianDelegationPromptLimit   = 2048
	guardianSensitiveFieldMarker    = "[sensitive field supplied]"
)

type guardianReviewContext struct {
	Identity          guardianIdentityContext    `json:"identity"`
	Workspace         guardianWorkspaceContext   `json:"workspace"`
	Sandbox           guardianSandboxContext     `json:"sandbox"`
	Delegation        *guardianDelegationContext `json:"delegation,omitempty"`
	ActionEvidence    guardianActionEvidence     `json:"action_evidence"`
	OptionsContract   []guardianOptionContract   `json:"options_contract,omitempty"`
	EvidenceGaps      []string                   `json:"evidence_gaps,omitempty"`
	EvidenceConflicts []string                   `json:"evidence_conflicts,omitempty"`
}

type guardianIdentityContext struct {
	Source            string `json:"source"`
	Role              string `json:"role,omitempty"`
	Endpoint          string `json:"endpoint,omitempty"`
	Agent             string `json:"agent,omitempty"`
	SessionID         string `json:"session_id,omitempty"`
	SessionController string `json:"session_controller,omitempty"`
}

type guardianWorkspaceContext struct {
	SessionCWD           string `json:"session_cwd,omitempty"`
	OriginCWD            string `json:"origin_cwd,omitempty"`
	EffectiveBoundCWD    string `json:"effective_bound_cwd,omitempty"`
	EffectiveBoundSource string `json:"effective_bound_source"`
	RequestedWorkdir     string `json:"requested_workdir,omitempty"`
	Status               string `json:"status"`
}

type guardianSandboxContext struct {
	Reported      bool   `json:"reported"`
	Source        string `json:"source"`
	RequestedMode string `json:"requested_mode,omitempty"`
}

type guardianDelegationContext struct {
	Relationship    string                  `json:"relationship"`
	ParentSessionID string                  `json:"parent_session_id,omitempty"`
	ChildSessionID  string                  `json:"child_session_id,omitempty"`
	TaskID          string                  `json:"task_id,omitempty"`
	ParentCallID    string                  `json:"parent_call_id,omitempty"`
	ParentTool      string                  `json:"parent_tool,omitempty"`
	Participant     *guardianParticipantRef `json:"participant,omitempty"`
	TaskBrief       *guardianDelegationTask `json:"task_brief,omitempty"`
	TaskBriefStatus string                  `json:"task_brief_status,omitempty"`
}

type guardianParticipantRef struct {
	Source       string `json:"source"`
	ID           string `json:"id,omitempty"`
	Kind         string `json:"kind,omitempty"`
	Role         string `json:"role,omitempty"`
	Agent        string `json:"agent,omitempty"`
	Label        string `json:"label,omitempty"`
	DelegationID string `json:"delegation_id,omitempty"`
}

type guardianDelegationTask struct {
	Source          string `json:"source"`
	GrantsAuthority bool   `json:"grants_authority"`
	TargetAgent     string `json:"target_agent,omitempty"`
	Handle          string `json:"handle,omitempty"`
	IncludeContext  *bool  `json:"include_context,omitempty"`
	Prompt          string `json:"prompt"`
}

type guardianActionEvidence struct {
	ToolSource           string   `json:"tool_source"`
	UntrustedFields      []string `json:"untrusted_fields,omitempty"`
	HasStructuredArgs    bool     `json:"has_structured_arguments"`
	HasLocations         bool     `json:"has_locations,omitempty"`
	HasPermissionContext bool     `json:"has_permission_context,omitempty"`
}

type guardianOptionContract struct {
	ID             string `json:"id"`
	Kind           string `json:"kind"`
	Decision       string `json:"decision"`
	Duration       string `json:"duration"`
	DurationSource string `json:"duration_source"`
	DisplayName    string `json:"display_name,omitempty"`
}

func guardianBuildReviewContext(ctx context.Context, service session.Service, active session.Session, req kernel.ApprovalReviewRequest) *guardianReviewContext {
	var brief *guardianDelegationTask
	if origin := req.RuntimeRequest.Origin; origin != nil && origin.Role == approval.RoleSubagent && strings.TrimSpace(origin.ParentCallID) != "" {
		brief = guardianLookupSpawnDelegationBrief(ctx, service, req.SessionRef, origin.ParentCallID)
	}
	return guardianReviewContextForRequest(active, req, brief)
}

func guardianReviewContextForRequest(active session.Session, req kernel.ApprovalReviewRequest, taskBrief *guardianDelegationTask) *guardianReviewContext {
	var gaps, conflicts []string
	addGap := func(code string) {
		if code != "" && !slices.Contains(gaps, code) {
			gaps = append(gaps, code)
		}
	}
	addConflict := func(code string) {
		if code != "" && !slices.Contains(conflicts, code) {
			conflicts = append(conflicts, code)
		}
	}

	if active.SessionID == "" && req.RuntimeRequest.Session.SessionID != "" {
		active = req.RuntimeRequest.Session
	}
	sessionCWD := firstNonEmpty(strings.TrimSpace(active.CWD), strings.TrimSpace(req.RuntimeRequest.Session.CWD))
	controller := active.Controller
	if controller.Kind == "" {
		controller = req.RuntimeRequest.Session.Controller
	}

	origin := req.RuntimeRequest.Origin
	identity := guardianIdentityContext{
		Source:            "missing",
		SessionController: guardianSessionControllerLabel(controller),
	}
	originCWD := ""
	if origin != nil {
		identity.Source = "control_origin"
		identity.Role = strings.TrimSpace(string(origin.Role))
		identity.Endpoint = strings.TrimSpace(string(origin.Endpoint))
		identity.Agent = strings.TrimSpace(origin.Agent)
		identity.SessionID = strings.TrimSpace(origin.SessionID)
		originCWD = strings.TrimSpace(origin.WorkingDirectory)
		if identity.Role == "" {
			addGap("origin_role_missing")
		}
		if identity.Endpoint == "" {
			addGap("origin_endpoint_missing")
		}
	} else {
		addGap("origin_missing")
	}

	action := guardianPlannedAction(req)
	args, _ := action["arguments"].(map[string]any)
	requestedWorkdir, requestedWorkdirSensitive, requestedWorkdirConflict := guardianRequestedWorkdir(req, args)
	if requestedWorkdirConflict {
		addConflict("requested_workdir_conflict")
	}

	workspace := guardianWorkspaceContext{
		SessionCWD:       sessionCWD,
		OriginCWD:        originCWD,
		RequestedWorkdir: requestedWorkdir,
	}
	switch {
	case originCWD != "":
		workspace.EffectiveBoundCWD = originCWD
		workspace.EffectiveBoundSource = "runtime_origin"
	case sessionCWD != "":
		workspace.EffectiveBoundCWD = sessionCWD
		workspace.EffectiveBoundSource = "control_session_fallback"
		if origin != nil {
			addGap("origin_working_directory_unreported")
		}
	default:
		workspace.EffectiveBoundSource = "missing"
		addGap("working_directory_missing")
	}
	originDiffersFromSession := originCWD != "" && sessionCWD != "" && filepath.Clean(originCWD) != filepath.Clean(sessionCWD)
	if originDiffersFromSession {
		addConflict("origin_working_directory_differs_from_session_cwd")
	}
	workspace.Status = guardianWorkspaceStatus(workspace.EffectiveBoundCWD, workspace.EffectiveBoundSource, originDiffersFromSession, requestedWorkdir, requestedWorkdirSensitive, addGap, addConflict)

	sandboxCtx := guardianSandboxContext{
		Source: "unreported",
	}
	if req.Approval != nil {
		sandboxCtx.RequestedMode = strings.TrimSpace(req.Approval.SandboxPermissions)
	}
	if snapshot, ok := req.RuntimeRequest.Metadata[policy.MetadataSandboxPolicy].(sandbox.PolicySnapshot); ok && !sandbox.PolicySnapshotEmpty(snapshot) {
		sandboxCtx.Reported = true
		sandboxCtx.Source = "control_runtime_sandbox"
	} else if origin != nil && origin.Endpoint == approval.EndpointExternalACP {
		sandboxCtx.Source = "external_agent_unreported"
		addGap("runtime_sandbox_unreported_for_external_acp")
	} else {
		addGap("runtime_sandbox_unreported")
	}
	if _, spoofed := args["runtime_sandbox"]; spoofed {
		addConflict("untrusted_arguments_include_runtime_sandbox_claim")
	}

	var delegation *guardianDelegationContext
	if guardianHasDelegation(origin, req.RuntimeRequest.Metadata) {
		delegation = guardianDelegationSummary(active, origin, req, taskBrief, addGap, addConflict)
	}

	actionEvidence := guardianBuildActionEvidence(req, action, args, addGap, addConflict)
	optionsContract := guardianBuildOptionsContract(req, addGap, addConflict)

	return &guardianReviewContext{
		Identity:          identity,
		Workspace:         workspace,
		Sandbox:           sandboxCtx,
		Delegation:        delegation,
		ActionEvidence:    actionEvidence,
		OptionsContract:   optionsContract,
		EvidenceGaps:      gaps,
		EvidenceConflicts: conflicts,
	}
}

func guardianSessionControllerLabel(binding session.ControllerBinding) string {
	switch binding.Kind {
	case session.ControllerKindKernel:
		return "kernel"
	case session.ControllerKindACP:
		agent := firstNonEmpty(strings.TrimSpace(binding.AgentName), strings.TrimSpace(binding.ControllerID))
		if agent != "" {
			return "acp:" + agent
		}
		return "acp"
	default:
		return ""
	}
}

func guardianRequestedWorkdir(req kernel.ApprovalReviewRequest, args map[string]any) (value string, sensitive bool, conflict bool) {
	schema := req.RuntimeRequest.Tool.InputSchema
	subjectSensitive := req.Approval != nil && req.Approval.Subject != nil && (req.Approval.Subject.SensitiveInput || req.Approval.Subject.OpaqueInput)
	var found []string
	for _, key := range []string{"workdir", "cwd"} {
		raw, present := args[key]
		if !present {
			continue
		}
		if subjectSensitive || approval.InputFieldSensitive(schema, key) {
			return guardianSensitiveFieldMarker, true, false
		}
		text, ok := raw.(string)
		if !ok || strings.TrimSpace(text) == "" {
			continue
		}
		found = append(found, strings.TrimSpace(text))
	}
	if len(found) == 2 && filepath.Clean(found[0]) != filepath.Clean(found[1]) {
		return found[0], false, true
	}
	if len(found) > 0 {
		return found[0], false, false
	}
	if !subjectSensitive && req.Approval != nil && req.Approval.Context != nil && len(req.Approval.Context.RawSubject) > 0 {
		var subject struct {
			Type string `json:"type"`
			Cwd  string `json:"cwd"`
		}
		if json.Unmarshal(req.Approval.Context.RawSubject, &subject) == nil && strings.TrimSpace(subject.Cwd) != "" {
			return strings.TrimSpace(subject.Cwd), false, false
		}
	}
	return "", false, false
}

func guardianWorkspaceStatus(
	boundCWD string,
	boundSource string,
	originDiffersFromSession bool,
	requestedWorkdir string,
	requestedSensitive bool,
	addGap func(string),
	addConflict func(string),
) string {
	if requestedWorkdir != "" && !requestedSensitive {
		if boundCWD == "" {
			if !filepath.IsAbs(requestedWorkdir) {
				addGap("relative_workdir_without_bound_cwd")
			}
			return "missing"
		}
		cleanBound := filepath.Clean(boundCWD)
		resolved := requestedWorkdir
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(cleanBound, resolved)
		}
		cleanTarget := filepath.Clean(resolved)
		if cleanTarget == cleanBound {
			if originDiffersFromSession {
				return "origin_differs_from_session"
			}
			return "aligned"
		}
		if guardianPathWithinRoot(cleanBound, cleanTarget) {
			return "requested_within_bound"
		}
		addConflict("requested_workdir_outside_bound_cwd")
		return "requested_outside_bound"
	}
	switch {
	case boundSource == "missing":
		return "missing"
	case originDiffersFromSession:
		return "origin_differs_from_session"
	case boundSource == "control_session_fallback":
		return "origin_unreported_using_session"
	default:
		return "aligned"
	}
}

func guardianPathWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return !filepath.IsAbs(rel)
}

func guardianHasDelegation(origin *approval.Origin, metadata map[string]any) bool {
	if origin != nil {
		if origin.Role == approval.RoleSubagent || origin.Role == approval.RoleParticipant ||
			strings.TrimSpace(origin.ParentSessionID) != "" || strings.TrimSpace(origin.TaskID) != "" ||
			strings.TrimSpace(origin.ParentCallID) != "" || strings.TrimSpace(origin.ParticipantID) != "" {
			return true
		}
	}
	if subagent, _ := metadata["subagent"].(bool); subagent {
		return true
	}
	if scope, _ := metadata["scope"].(string); scope == "subagent" || scope == "participant" {
		return true
	}
	return false
}

func guardianDelegationSummary(
	active session.Session,
	origin *approval.Origin,
	req kernel.ApprovalReviewRequest,
	taskBrief *guardianDelegationTask,
	addGap func(string),
	addConflict func(string),
) *guardianDelegationContext {
	rel := "subagent"
	if origin != nil && origin.Role == approval.RoleParticipant {
		rel = "participant"
	} else if scope, _ := req.RuntimeRequest.Metadata["scope"].(string); scope == "participant" {
		rel = "participant"
	}
	parentTool, _ := req.RuntimeRequest.Metadata["parent_tool"].(string)
	out := &guardianDelegationContext{
		Relationship: rel,
		ParentTool:   strings.TrimSpace(parentTool),
	}
	if origin != nil {
		out.ParentSessionID = strings.TrimSpace(origin.ParentSessionID)
		out.ChildSessionID = strings.TrimSpace(origin.SessionID)
		out.TaskID = strings.TrimSpace(origin.TaskID)
		out.ParentCallID = strings.TrimSpace(origin.ParentCallID)
	}
	reviewSessionID := firstNonEmpty(strings.TrimSpace(req.SessionRef.SessionID), strings.TrimSpace(active.SessionID))
	if out.ParentSessionID != "" && reviewSessionID != "" && out.ParentSessionID != reviewSessionID {
		addConflict("parent_session_id_mismatch")
	}

	participants := active.Participants
	if len(participants) == 0 {
		participants = req.RuntimeRequest.Session.Participants
	}
	if binding, ok := guardianMatchParticipant(participants, origin); ok {
		out.Participant = &guardianParticipantRef{
			Source:       "control_session_binding",
			ID:           strings.TrimSpace(binding.ID),
			Kind:         strings.TrimSpace(string(binding.Kind)),
			Role:         strings.TrimSpace(string(binding.Role)),
			Agent:        strings.TrimSpace(binding.AgentName),
			Label:        strings.TrimSpace(binding.Label),
			DelegationID: strings.TrimSpace(binding.DelegationID),
		}
		if origin != nil && strings.TrimSpace(origin.Agent) != "" {
			agent := strings.TrimSpace(origin.Agent)
			if binding.ID != "" && binding.AgentName != "" &&
				!strings.EqualFold(agent, strings.TrimSpace(binding.ID)) &&
				!strings.EqualFold(agent, strings.TrimSpace(binding.AgentName)) {
				addConflict("delegation_agent_mismatch")
			}
		}
	} else {
		addGap("participant_binding_unavailable")
	}

	if rel == "subagent" {
		switch {
		case taskBrief != nil && strings.TrimSpace(taskBrief.Prompt) != "":
			cloned := *taskBrief
			cloned.Source = "parent_spawn_tool_call"
			cloned.GrantsAuthority = false
			out.TaskBrief = &cloned
			out.TaskBriefStatus = "present"
			if target := strings.TrimSpace(cloned.TargetAgent); target != "" && !strings.EqualFold(target, "self") && origin != nil && strings.TrimSpace(origin.Agent) != "" {
				agent := strings.TrimSpace(origin.Agent)
				bindingAgent := ""
				if out.Participant != nil {
					bindingAgent = strings.TrimSpace(out.Participant.Agent)
				}
				if !strings.EqualFold(target, agent) && (bindingAgent == "" || !strings.EqualFold(target, bindingAgent)) {
					addConflict("spawn_target_agent_mismatch")
				}
			}
		case out.ParentCallID == "":
			out.TaskBriefStatus = "unavailable"
			addGap("delegation_parent_call_missing")
		default:
			out.TaskBriefStatus = "unavailable"
			addGap("delegation_task_brief_unavailable")
		}
	}
	return out
}

func guardianMatchParticipant(participants []session.ParticipantBinding, origin *approval.Origin) (session.ParticipantBinding, bool) {
	if origin == nil || len(participants) == 0 {
		return session.ParticipantBinding{}, false
	}
	participantID := strings.TrimSpace(origin.ParticipantID)
	taskID := strings.TrimSpace(origin.TaskID)
	childSessionID := strings.TrimSpace(origin.SessionID)
	agentID := strings.TrimSpace(origin.Agent)

	for _, binding := range participants {
		if participantID != "" && strings.TrimSpace(binding.ID) == participantID {
			return binding, true
		}
	}
	for _, binding := range participants {
		if taskID != "" && strings.TrimSpace(binding.DelegationID) == taskID {
			return binding, true
		}
	}
	for _, binding := range participants {
		if childSessionID != "" && strings.TrimSpace(binding.SessionID) == childSessionID {
			return binding, true
		}
	}
	for _, binding := range participants {
		if agentID != "" && strings.TrimSpace(binding.ID) == agentID {
			return binding, true
		}
	}
	return session.ParticipantBinding{}, false
}

// guardianLookupSpawnDelegationBrief reads only the exact matching parent Spawn
// tool call in bounded reverse pages. It never reads tool outputs or unrelated
// tool invocations, and the returned prompt is strictly non-authoritative.
func guardianLookupSpawnDelegationBrief(ctx context.Context, service session.Service, ref session.SessionRef, parentCallID string) *guardianDelegationTask {
	parentCallID = strings.TrimSpace(parentCallID)
	if service == nil || parentCallID == "" || strings.TrimSpace(ref.SessionID) == "" {
		return nil
	}
	reader, paged := service.(session.PagedReader)
	checkpoints, checkpointed := service.(session.EventCheckpointReader)
	if !paged || !checkpointed {
		return nil
	}
	_, through, err := session.ReadEventHighWater(ctx, checkpoints, ref)
	if err != nil || through == 0 {
		return nil
	}
	for range guardianDelegationEvidencePages {
		start := max(through, guardianDelegationEvidencePage) - guardianDelegationEvidencePage
		page, err := reader.EventsPage(ctx, session.EventPageRequest{
			SessionRef: ref,
			AfterSeq:   start,
			ThroughSeq: through,
			Limit:      guardianDelegationEvidencePage,
			Visibility: session.EventPageCanonical,
		})
		if err != nil || page.HasMore {
			return nil
		}
		for i := len(page.Events) - 1; i >= 0; i-- {
			event := page.Events[i]
			if event == nil || !session.IsCanonicalHistoryEvent(event) || session.EventTypeOf(event) != session.EventTypeToolCall || event.Tool == nil {
				continue
			}
			if event.ChildOrigin != nil || (event.Scope != nil && strings.TrimSpace(event.Scope.Participant.ID) != "") {
				continue
			}
			if strings.TrimSpace(event.Tool.ID) != parentCallID || strings.TrimSpace(event.Tool.Name) != spawn.ToolName {
				continue
			}
			prompt, _ := event.Tool.Input["prompt"].(string)
			prompt = strings.TrimSpace(prompt)
			if prompt == "" {
				return nil
			}
			targetAgent, _ := event.Tool.Input["agent"].(string)
			handle, _ := event.Tool.Input["handle"].(string)
			var includeContext *bool
			if raw, ok := event.Tool.Input["include_context"].(bool); ok {
				includeContext = new(raw)
			}
			return &guardianDelegationTask{
				Source:          "parent_spawn_tool_call",
				GrantsAuthority: false,
				TargetAgent:     strings.TrimSpace(targetAgent),
				Handle:          strings.TrimSpace(handle),
				IncludeContext:  includeContext,
				Prompt:          guardianFold(prompt, guardianDelegationPromptLimit),
			}
		}
		if start == 0 {
			break
		}
		through = start
	}
	return nil
}

func guardianBuildActionEvidence(
	req kernel.ApprovalReviewRequest,
	action map[string]any,
	args map[string]any,
	addGap func(string),
	addConflict func(string),
) guardianActionEvidence {
	source := "missing"
	approvalTool := ""
	if req.Approval != nil {
		approvalTool = strings.TrimSpace(req.Approval.ToolName)
	}
	runtimeTool := strings.TrimSpace(req.RuntimeRequest.Tool.Name)
	callTool := strings.TrimSpace(req.RuntimeRequest.Call.Name)
	switch {
	case approvalTool != "":
		source = "approval_payload"
	case runtimeTool != "":
		source = "runtime_tool_def"
	case callTool != "":
		source = "runtime_call"
	default:
		addGap("tool_name_missing")
	}
	if approvalTool != "" && callTool != "" && approvalTool != callTool {
		addConflict("approval_tool_name_differs_from_call")
	}

	var untrusted []string
	for _, field := range []string{"arguments", "title", "kind", "locations", "content", "reason", "justification", "sandbox_permissions", "request_diagnostics", "permission_context"} {
		if _, present := action[field]; present {
			untrusted = append(untrusted, field)
		}
	}
	hasArgs := len(args) > 0
	_, hasPermCtx := action["permission_context"]
	_, hasLocations := action["locations"]
	if !hasArgs && !hasPermCtx {
		addGap("structured_arguments_missing")
	}
	if req.Approval != nil && strings.TrimSpace(req.Approval.SandboxPermissions) != "" {
		if argPerm, ok := args["sandbox_permissions"].(string); ok && strings.TrimSpace(argPerm) != "" && strings.TrimSpace(argPerm) != strings.TrimSpace(req.Approval.SandboxPermissions) {
			addConflict("sandbox_permissions_mismatch")
		}
	}
	return guardianActionEvidence{
		ToolSource:           source,
		UntrustedFields:      untrusted,
		HasStructuredArgs:    hasArgs,
		HasLocations:         hasLocations,
		HasPermissionContext: hasPermCtx,
	}
}

func guardianBuildOptionsContract(req kernel.ApprovalReviewRequest, addGap func(string), addConflict func(string)) []guardianOptionContract {
	if req.Approval == nil {
		return nil
	}
	options := approval.NormalizeOptions(req.Approval.Options)
	if len(options) == 0 || approval.ValidateStrictOptions(options) != nil {
		return nil
	}
	contracts := make([]guardianOptionContract, 0, len(options))
	hasAllow, hasDeny, hasOnceAllow := false, false, false
	auth := req.RuntimeRequest.Authorization
	for _, opt := range options {
		_, decision, err := approval.ResolveStrictOption(options, opt.ID)
		if err != nil {
			continue
		}
		decisionLabel := string(decision)
		duration := "once"
		durationSource := "option_kind"
		if opt.Kind == "allow_always" || opt.Kind == "reject_always" {
			duration = "persistent"
		}
		if auth != nil {
			if persistence, ok := auth.Choice(opt.ID); ok {
				duration = string(persistence)
				durationSource = "mcp_scope_options"
			}
		}
		if decision == approval.OptionDecisionAllow {
			hasAllow = true
			if duration == "once" {
				hasOnceAllow = true
			}
		} else {
			hasDeny = true
		}
		if guardianOptionNameConflictsWithDecision(opt.Name, decision) {
			addConflict("option_name_conflicts_with_kind")
		}
		contracts = append(contracts, guardianOptionContract{
			ID:             opt.ID,
			Kind:           opt.Kind,
			Decision:       decisionLabel,
			Duration:       duration,
			DurationSource: durationSource,
			DisplayName:    opt.Name,
		})
	}
	if hasAllow != hasDeny {
		addGap("single_outcome_options_only")
	}
	if hasAllow && !hasOnceAllow {
		addGap("no_one_time_allow_option")
	}
	return contracts
}

func guardianOptionNameConflictsWithDecision(name string, decision approval.OptionDecision) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return false
	}
	switch decision {
	case approval.OptionDecisionAllow:
		return strings.HasPrefix(lower, "reject") || strings.HasPrefix(lower, "deny") || strings.HasPrefix(lower, "cancel") || strings.HasPrefix(lower, "decline") || strings.HasPrefix(lower, "block")
	case approval.OptionDecisionDeny:
		return strings.HasPrefix(lower, "allow") || strings.HasPrefix(lower, "approve") || strings.HasPrefix(lower, "accept") || strings.HasPrefix(lower, "permit") || strings.HasPrefix(lower, "grant")
	default:
		return false
	}
}

func guardianReviewContextJSON(reviewCtx *guardianReviewContext, omitTaskBrief bool) (string, error) {
	if reviewCtx == nil {
		return "{}", nil
	}
	cloned := *reviewCtx
	cloned.EvidenceGaps = slices.Clone(reviewCtx.EvidenceGaps)
	cloned.EvidenceConflicts = slices.Clone(reviewCtx.EvidenceConflicts)
	if reviewCtx.Delegation != nil {
		d := *reviewCtx.Delegation
		if d.Participant != nil {
			p := *d.Participant
			d.Participant = &p
		}
		if omitTaskBrief && d.TaskBrief != nil {
			d.TaskBrief = nil
			d.TaskBriefStatus = "omitted_for_budget"
			if !slices.Contains(cloned.EvidenceGaps, "delegation_task_brief_omitted_for_budget") {
				cloned.EvidenceGaps = append(cloned.EvidenceGaps, "delegation_task_brief_omitted_for_budget")
			}
		} else if d.TaskBrief != nil {
			b := *d.TaskBrief
			d.TaskBrief = &b
		}
		cloned.Delegation = &d
	}
	raw, err := json.MarshalIndent(cloned, "", "  ")
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
