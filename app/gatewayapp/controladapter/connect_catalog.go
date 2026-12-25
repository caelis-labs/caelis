package controladapter

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/app/gatewayapp/internal/agentregistry"
	controlagents "github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelprofile"
	"github.com/caelis-labs/caelis/internal/controlprompt"
	"github.com/caelis-labs/caelis/internal/controlprompt/connectwizard"
	"github.com/caelis-labs/caelis/internal/version"
)

type connectModelChoice struct {
	Name             string
	Display          string
	Detail           string
	MetadataComplete bool
	ImageInputKnown  bool
}

type connectWizardPayload = connectwizard.ConnectWizardState

func completeConnectArgs(ctx context.Context, driver *assembler, command string, query string, limit int) ([]controlprompt.SlashArgCandidate, error) {
	switch {
	case command == "connect-options":
		return completeConnectOptions(ctx, driver, query, limit)
	case command == "connect-presets":
		// Older TUI clients expand the ACP catalog from a separate root item.
		candidates := completeConnectProviders(ctx, driver, "", "", 0)
		candidates = append(candidates, controlprompt.SlashArgCandidate{Value: "acp", Display: "local acp agent", Detail: "Run a local agent over ACP"})
		return filterSlashArgCandidates(candidates, query, limit), nil
	case command == "connect":
		return completeConnectSources(query, limit), nil
	case command == "connect-provider-account":
		return completeConnectProviders(ctx, driver, "account", query, limit), nil
	case command == "connect-provider-judgment":
		return completeConnectProviders(ctx, driver, "judgment", query, limit), nil
	case command == "connect-provider-api-key":
		return completeConnectProviders(ctx, driver, "api-key", query, limit), nil
	case command == "connect-acp-agent":
		return completeConnectACPAgents(query, limit), nil
	case strings.HasPrefix(command, "connect-acp-launcher:"):
		return completeConnectACPLaunchers(strings.TrimPrefix(command, "connect-acp-launcher:"), query, limit), nil
	case command == "connect-custom-protocol":
		var candidates []controlprompt.SlashArgCandidate
		for _, protocol := range modelconfig.CustomProtocols() {
			candidates = append(candidates, controlprompt.SlashArgCandidate{Value: protocol, Display: strings.TrimPrefix(protocol, "custom-"), Detail: "Endpoint API protocol"})
		}
		return filterSlashArgCandidates(candidates, query, limit), nil
	case strings.HasPrefix(command, "connect-baseurl:"):
		return completeConnectBaseURL(ctx, driver, strings.TrimPrefix(command, "connect-baseurl:"), query, limit), nil
	case strings.HasPrefix(command, "connect-apikey:"):
		return nil, nil
	case strings.HasPrefix(command, "connect-model:"):
		return completeConnectModels(ctx, driver, connectwizard.ParseConnectWizardStatePayload(strings.TrimPrefix(command, "connect-model:")), query, limit, false)
	case strings.HasPrefix(command, "connect-models:"):
		return completeConnectModels(ctx, driver, connectwizard.ParseConnectWizardStatePayload(strings.TrimPrefix(command, "connect-models:")), query, limit, true)
	case strings.HasPrefix(command, "connect-model-type:"):
		return completeConnectModelType(ctx, driver, connectwizard.ParseConnectWizardStatePayload(strings.TrimPrefix(command, "connect-model-type:")), query, limit)
	case strings.HasPrefix(command, "connect-image-input:"):
		return completeConnectImageInput(query, limit), nil
	case strings.HasPrefix(command, "connect-context:"):
		return completeConnectContext(ctx, driver, connectwizard.ParseConnectWizardStatePayload(strings.TrimPrefix(command, "connect-context:")), query, limit)
	case strings.HasPrefix(command, "connect-maxout:"):
		return completeConnectMaxOutput(ctx, driver, connectwizard.ParseConnectWizardStatePayload(strings.TrimPrefix(command, "connect-maxout:")), query, limit)
	case strings.HasPrefix(command, "connect-reasoning-levels:"):
		return completeConnectReasoningLevels(ctx, driver, connectwizard.ParseConnectWizardStatePayload(strings.TrimPrefix(command, "connect-reasoning-levels:")), query, limit)
	default:
		return nil, nil
	}
}

func completeConnectOptions(ctx context.Context, driver *assembler, query string, limit int) ([]controlprompt.SlashArgCandidate, error) {
	candidates := completeConnectProviders(ctx, driver, "", "", 0)
	for _, agent := range agentregistry.ConnectableAgents() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		label, detail := strings.ToLower(agent.DisplayName), "ACP · "+agent.Description
		switch agent.Preferred {
		case controlagents.LauncherChoiceHosted:
			if driver == nil || driver.deps == nil || driver.deps.Agent.InspectHostedAdapterFn == nil {
				continue
			}
			descriptor, err := driver.deps.Agent.InspectHostedAdapterFn(ctx, agent.ID)
			if err != nil {
				return nil, err
			}
			if !descriptor.Available {
				continue
			}
		case controlagents.LauncherChoiceInstalled:
			if agentregistry.FindInstalledCommand(agent.ID) == "" {
				continue
			}
		case controlagents.LauncherChoiceCommand:
			label = "custom acp command"
		default:
			continue
		}
		candidates = append(candidates, controlprompt.SlashArgCandidate{
			Value: "acp:" + agent.ID + ":" + string(agent.Preferred), Display: label, Detail: detail,
		})
	}
	return filterSlashArgCandidates(candidates, query, limit), nil
}

func completeConnectSources(query string, limit int) []controlprompt.SlashArgCandidate {
	// Control retains the original menu for existing settings clients and older
	// TUI fallback. Remove it when the minimum client uses connect-presets.
	candidates := []controlprompt.SlashArgCandidate{
		{Value: "account", Display: "Sign in with an account", Detail: "ChatGPT, Grok · account sign-in (OAuth)"},
		{Value: "api-key", Display: "Use an API key", Detail: "DeepSeek, MiMo, Magpie, Ollama · API or local gateway"},
		{Value: "judgment", Display: "Connect a judgment model", Detail: "Magpie or custom System One endpoint · Jev scoring"},
		{Value: "acp", Display: "Use a local ACP Agent", Detail: "Codex CLI, Gemini CLI · run a local agent"},
	}
	return filterSlashArgCandidates(candidates, query, limit)
}

func completeConnectACPAgents(query string, limit int) []controlprompt.SlashArgCandidate {
	agents := agentregistry.ConnectableAgents()
	candidates := make([]controlprompt.SlashArgCandidate, 0, len(agents))
	for _, agent := range agents {
		candidates = append(candidates, controlprompt.SlashArgCandidate{
			Value: agent.ID, Display: agent.DisplayName, Detail: connectableACPAgentDetail(agent),
		})
	}
	return filterSlashArgCandidates(candidates, query, limit)
}

func completeConnectACPLaunchers(agent string, query string, limit int) []controlprompt.SlashArgCandidate {
	entry, ok := agentregistry.LookupConnectableAgent(agent)
	if !ok {
		return nil
	}
	candidates := make([]controlprompt.SlashArgCandidate, 0, len(entry.Launchers))
	for _, launcher := range entry.Launchers {
		candidate, ok := connectACPLauncherCandidate(entry, launcher)
		if ok {
			candidates = append(candidates, candidate)
		}
	}
	return filterSlashArgCandidates(candidates, query, limit)
}

func connectACPLauncherCandidate(
	agent agentregistry.ConnectableAgent,
	launcher controlagents.LauncherChoice,
) (controlprompt.SlashArgCandidate, bool) {
	recommended := launcher == agent.Preferred
	display := func(label string) string {
		if recommended {
			return label + " · Recommended"
		}
		return label
	}
	switch launcher {
	case controlagents.LauncherChoiceHosted:
		return controlprompt.SlashArgCandidate{
			Value: string(launcher), Display: display("Built in"),
			Detail: "Use the adapter managed by the running Caelis Host",
		}, true
	case controlagents.LauncherChoiceInstalled:
		installed, ok := agentregistry.LookupInstalledAgent(agent.ID)
		if !ok {
			return controlprompt.SlashArgCandidate{}, false
		}
		commands := agentregistry.InstalledAgentCommandCandidates(agent.ID)
		detail := fmt.Sprintf("Use %q from PATH", installed.Command)
		if len(commands) > 1 {
			quoted := make([]string, 0, len(commands))
			for _, command := range commands {
				quoted = append(quoted, fmt.Sprintf("%q", command))
			}
			detail = "Use " + strings.Join(quoted, " or ") + " from PATH"
		}
		return controlprompt.SlashArgCandidate{
			Value: string(launcher), Display: display("Installed command"),
			Detail: detail,
		}, true
	case controlagents.LauncherChoiceCommand:
		return controlprompt.SlashArgCandidate{
			Value: string(launcher), Display: display("Custom command"),
			Detail: "Use an executable and arguments you provide",
		}, true
	default:
		return controlprompt.SlashArgCandidate{}, false
	}
}

func connectableACPAgentDetail(agent agentregistry.ConnectableAgent) string {
	return strings.TrimSpace(agent.Description)
}

func completeConnectProviders(ctx context.Context, driver *assembler, authSource string, query string, limit int) []controlprompt.SlashArgCandidate {
	templates := modelconfig.ProviderTemplates()
	out := make([]controlprompt.SlashArgCandidate, 0, len(templates))
	for _, template := range templates {
		if authSource == "judgment" {
			label := modelconfig.JudgmentProvider(template.Label)
			if !modelconfig.IsJudgmentProvider(label) {
				continue
			}
			template, _ = modelconfig.LookupProvider(label)
		} else if modelconfig.IsJudgmentProvider(template.Label) {
			continue
		}
		accountProvider := strings.TrimSpace(string(template.AuthFlow)) != ""
		if (authSource == "account" && !accountProvider) || (authSource == "api-key" && accountProvider) {
			continue
		}
		if query != "" && !strings.Contains(strings.ToLower(template.Label+" "+template.Provider+" "+template.Description), strings.ToLower(strings.TrimSpace(query))) {
			continue
		}
		// Older clients without a default endpoint step still use this hint.
		// Clients with an endpoint picker use the exact endpoint candidate.
		reusableAuth := driver != nil && len(template.Endpoints) == 0 && !template.PromptForBaseURL &&
			driver.hasReusableConnectAuth(ctx, template.Provider, template.DefaultBaseURL)
		detail := strings.TrimSpace(template.Description)
		if reusableAuth {
			detail = strings.Join(compactNonEmpty([]string{detail, "configured auth"}), " · ")
		}
		display := template.Label
		if authSource == "judgment" {
			display = template.Provider
		}
		out = append(out, controlprompt.SlashArgCandidate{
			Value:   template.Label,
			Display: display,
			Detail:  detail,
			NoAuth:  template.NoAuthRequired || template.AuthFlow != "" || reusableAuth,
		})
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func completeConnectBaseURL(ctx context.Context, driver *assembler, provider string, query string, limit int) []controlprompt.SlashArgCandidate {
	template, ok := modelconfig.LookupProvider(provider)
	if !ok {
		return nil
	}
	candidates := connectEndpointCandidates(template)
	if len(candidates) == 0 && template.DefaultBaseURL != "" {
		candidates = append(candidates, controlprompt.SlashArgCandidate{Value: template.DefaultBaseURL, Display: "default"})
	}
	for i := range candidates {
		if driver != nil && driver.hasReusableConnectAuth(ctx, template.Label, candidates[i].Value) {
			candidates[i].NoAuth = true
			candidates[i].Detail = strings.Join(compactNonEmpty([]string{strings.TrimSpace(candidates[i].Detail), "configured auth"}), " · ")
		}
	}
	return filterSlashArgCandidates(candidates, query, limit)
}

func connectEndpointCandidates(template modelconfig.ProviderTemplate) []controlprompt.SlashArgCandidate {
	if len(template.Endpoints) == 0 {
		return nil
	}
	out := make([]controlprompt.SlashArgCandidate, 0, len(template.Endpoints))
	for _, endpoint := range template.Endpoints {
		out = append(out, controlprompt.SlashArgCandidate{
			Value:   endpoint.BaseURL,
			Display: endpoint.Display,
			Detail:  strings.TrimSpace(endpoint.Detail),
			NoAuth:  endpoint.NoAuthRequired,
		})
	}
	return out
}

func completeConnectModels(ctx context.Context, driver *assembler, payload connectWizardPayload, query string, limit int, includeJudgments bool) ([]controlprompt.SlashArgCandidate, error) {
	template, ok := modelconfig.LookupProvider(payload.Provider)
	if !ok {
		return nil, nil
	}
	models, err := connectModelCatalog(ctx, driver, payload, includeJudgments)
	if err != nil {
		return nil, err
	}
	connected := map[string]bool{}
	if driver != nil && driver.deps != nil && driver.deps.Model.ListChoicesFn != nil {
		// Connect adds models. Read the current Host catalog without a Session
		// override, and omit existing models only on the selected endpoint.
		configured, err := driver.deps.Model.ListChoicesFn(ctx, session.SessionRef{})
		if err != nil {
			return nil, err
		}
		for _, choice := range configured {
			if choice.Backend == string(modelprofile.BackendACP) ||
				!strings.EqualFold(strings.TrimSpace(choice.Provider), template.Provider) {
				continue
			}
			api := template.API
			name := choice.Model
			if template.Provider == "magpie" && choice.Judgment && (includeJudgments || modelconfig.IsJudgmentProvider(template.Label)) {
				api = modelconfig.APISystemOne
				if choice.EndpointID == modelconfig.NormalizeEndpointID("magpie", "", choice.BaseURL, modelconfig.APIOpenAIDecisions) {
					api = modelconfig.APIOpenAIDecisions
					name = modelconfig.MagpieLunaDecisions
				}
			}
			endpointID := modelconfig.NormalizeEndpointID(template.Provider, "", firstNonEmpty(payload.BaseURL, template.DefaultBaseURL), api)
			if modelconfig.NormalizeEndpointID(choice.Provider, choice.EndpointID, choice.BaseURL, "") == endpointID {
				connected[strings.ToLower(strings.TrimSpace(name))] = true
			}
		}
	}
	choices := buildConnectModelChoices(template.Provider, models)
	out := make([]controlprompt.SlashArgCandidate, 0, len(choices))
	for _, choice := range choices {
		if connected[strings.ToLower(choice.Name)] {
			continue
		}
		if query != "" && !strings.Contains(strings.ToLower(choice.Name+" "+choice.Display+" "+choice.Detail), strings.ToLower(strings.TrimSpace(query))) {
			continue
		}
		out = append(out, controlprompt.SlashArgCandidate{
			Value:                 choice.Name,
			Display:               choice.Display,
			Detail:                choice.Detail,
			ModelMetadataComplete: choice.MetadataComplete,
			ModelImageInputKnown:  choice.ImageInputKnown,
		})
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func completeConnectImageInput(query string, limit int) []controlprompt.SlashArgCandidate {
	return filterSlashArgCandidates([]controlprompt.SlashArgCandidate{
		{
			Value:   "false",
			Display: "Text only",
			Detail:  "Keep image input disabled · conservative default",
		},
		{
			Value:   "true",
			Display: "Supports images",
			Detail:  "Enable image attachments and ViewImage",
		},
	}, query, limit)
}

func completeConnectContext(ctx context.Context, driver *assembler, payload connectWizardPayload, query string, limit int) ([]controlprompt.SlashArgCandidate, error) {
	defaults, err := connectModelDefaults(ctx, driver, payload)
	if err != nil {
		return nil, err
	}
	return filterSlashArgCandidates([]controlprompt.SlashArgCandidate{{Value: strconv.Itoa(defaults.ContextWindowTokens), Display: strconv.Itoa(defaults.ContextWindowTokens), Detail: "context window tokens"}}, query, limit), nil
}

func completeConnectMaxOutput(ctx context.Context, driver *assembler, payload connectWizardPayload, query string, limit int) ([]controlprompt.SlashArgCandidate, error) {
	defaults, err := connectModelDefaults(ctx, driver, payload)
	if err != nil {
		return nil, err
	}
	return filterSlashArgCandidates([]controlprompt.SlashArgCandidate{{Value: strconv.Itoa(defaults.MaxOutputTokens), Display: strconv.Itoa(defaults.MaxOutputTokens), Detail: "max output tokens"}}, query, limit), nil
}

func completeConnectReasoningLevels(ctx context.Context, driver *assembler, payload connectWizardPayload, query string, limit int) ([]controlprompt.SlashArgCandidate, error) {
	defaults, err := connectModelDefaults(ctx, driver, payload)
	if err != nil {
		return nil, err
	}
	value := "-"
	detail := "no reasoning levels"
	if len(defaults.ReasoningLevels) > 0 {
		value = strings.Join(defaults.ReasoningLevels, ",")
		detail = "suggested reasoning levels"
	}
	return filterSlashArgCandidates([]controlprompt.SlashArgCandidate{{Value: value, Display: value, Detail: detail}}, query, limit), nil
}

func filterSlashArgCandidates(candidates []controlprompt.SlashArgCandidate, query string, limit int) []controlprompt.SlashArgCandidate {
	query = strings.ToLower(strings.TrimSpace(query))
	out := make([]controlprompt.SlashArgCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if query != "" && !hasConnectCandidatePrefix(query, candidate.Value, candidate.Display, candidate.Detail) {
			continue
		}
		out = append(out, candidate)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func hasConnectCandidatePrefix(query string, values ...string) bool {
	if query == "" {
		return true
	}
	for _, value := range values {
		normalized := strings.ToLower(strings.TrimSpace(value))
		if normalized == "" {
			continue
		}
		if strings.HasPrefix(normalized, query) {
			return true
		}
	}
	return false
}

func buildConnectModelChoices(provider string, fallbackModels []modelconfig.SelectableModel) []connectModelChoice {
	seen := map[string]struct{}{}
	out := make([]connectModelChoice, 0, len(fallbackModels))
	add := func(modelChoice modelconfig.SelectableModel) {
		name := modelChoice.Name
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		key := strings.ToLower(name)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		detail := strings.TrimSpace(modelChoice.Detail)
		if detail == "" {
			detail = "suggested model"
		}
		out = append(out, connectModelChoice{
			Name:             name,
			Display:          firstNonEmpty(modelChoice.DisplayName, connectDisplayModelRef(provider, name)),
			Detail:           strings.TrimSpace(detail),
			MetadataComplete: modelChoice.MetadataComplete,
			ImageInputKnown:  modelChoice.ImageInputKnown,
		})
	}
	for _, item := range fallbackModels {
		add(item)
	}

	return out
}

func connectDisplayModelRef(provider, modelName string) string {
	provider = strings.TrimSpace(provider)
	modelName = strings.TrimSpace(modelName)
	if provider == "" || provider == "magpie" {
		return modelName
	}
	if modelName == "" {
		return provider
	}
	if strings.HasPrefix(strings.ToLower(modelName), strings.ToLower(provider)+"/") {
		return modelName
	}
	return provider + "/" + modelName
}

func compactNonEmpty(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		out = append(out, trimmed)
	}
	return out
}

func connectModelCatalog(ctx context.Context, driver *assembler, payload connectWizardPayload, includeJudgments bool) ([]modelconfig.SelectableModel, error) {
	req := modelconfig.ConnectRequest{ClientVersion: version.String(), Provider: payload.Provider, BaseURL: payload.BaseURL, APIKey: payload.TokenRef, IncludeJudgments: includeJudgments}
	if driver != nil && driver.deps != nil && driver.deps.Model.ConnectionModelsFn != nil {
		return driver.deps.Model.ConnectionModelsFn(ctx, req)
	}
	return modelconfig.SelectableModels(ctx, req)
}
func connectModelDefaults(ctx context.Context, driver *assembler, payload connectWizardPayload) (modelconfig.ModelDefaults, error) {
	models, err := connectModelCatalog(ctx, driver, payload, false)
	if err != nil {
		return modelconfig.ModelDefaults{}, err
	}
	for _, entry := range models {
		if entry.Name == payload.Model {
			return entry.Defaults, nil
		}
	}
	if payload.Provider == "chatgpt" {
		return modelconfig.ModelDefaults{}, fmt.Errorf("model is not in the ChatGPT account catalog")
	}
	if driver != nil && driver.deps != nil && driver.deps.Model.ResolveModelDefaultsFn != nil {
		return driver.deps.Model.ResolveModelDefaultsFn(ctx, payload.Provider, payload.BaseURL, payload.Model)
	}
	return modelconfig.ResolveModelDefaultsForEndpoint(payload.Provider, payload.BaseURL, payload.Model)
}
