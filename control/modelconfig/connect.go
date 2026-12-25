package modelconfig

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/control/modelcatalog"
)

// AuthenticateRequest carries the endpoint context required by a provider's
// interactive authentication flow.
type AuthenticateRequest struct {
	Provider        string
	BaseURL         string
	HTTPClient      *http.Client
	CredentialPath  string
	OpenBrowser     bool
	CallbackTimeout time.Duration
}

// AuthenticateFunc performs provider-specific authentication for Control.
type AuthenticateFunc func(context.Context, AuthenticateRequest) error

// AuthenticateProvider runs the maintained authentication implementation for
// a provider. Providers that do not require an interactive flow are no-ops.
func AuthenticateProvider(ctx context.Context, req AuthenticateRequest) error {
	template, ok := LookupProvider(req.Provider)
	if !ok {
		return fmt.Errorf("modelconfig: provider %q is not supported", strings.TrimSpace(req.Provider))
	}
	if template.AuthFlow == "" {
		return nil
	}
	if template.AuthFlow == AuthFlowChatGPTOAuth || template.AuthFlow == AuthFlowGrokOAuth {
		return fmt.Errorf("modelconfig: %s authentication must be provided by the Control host", template.Provider)
	}
	return fmt.Errorf("modelconfig: provider %q has unsupported authentication flow %q", template.Provider, template.AuthFlow)
}

// ModelSelection contains the model-specific part of one provider connection.
// A nil ReasoningLevels slice selects maintained defaults; a provided empty
// slice explicitly disables selectable reasoning effort levels.
type ModelSelection struct {
	Name                string
	ContextWindowTokens int
	MaxOutputTokens     int
	ReasoningEffort     string
	ReasoningLevels     []string
	ImageInput          *bool
	AudioInput          *bool
}

// ConnectRequest is the transport-neutral input used to authenticate one
// provider profile and assemble one or more complete configured models.
// Surface/protocol request types must be mapped into it.
type ConnectRequest struct {
	// IncludeJudgments includes typed evaluators in the gateway discovery menu.
	// Existing HTTP clients retain their chat-only menu unless explicitly requested.
	IncludeJudgments bool
	// ClientVersion is the Host build version used for catalog HTTP attribution.
	ClientVersion                  string
	Provider                       string
	EndpointID                     string
	Models                         []ModelSelection
	BaseURL                        string
	HTTPClient                     *http.Client
	TimeoutSeconds                 int
	StreamFirstEventTimeoutSeconds int
	APIKey                         string
	AuthType                       string
}

// DefaultProviderRequestTimeoutSeconds is the default whole-request budget for
// non-streaming provider calls and explicit provider-native tool requests.
// Streaming generation uses caller cancellation and its separate first-event
// timeout instead.
const DefaultProviderRequestTimeoutSeconds = 600

// ConnectOptions supplies runtime facts needed while assembling a connection.
type ConnectOptions struct {
	// ChatGPTModels resolves the newly authenticated account before accepting selections.
	ChatGPTModels   func(context.Context) ([]SelectableModel, error)
	HasReusableAuth func(context.Context, string, string) bool
	Authenticate    AuthenticateFunc
	// ResolveDiscoveryToken reads an already validated retained credential for an
	// authenticated gateway list request. It is not persisted as a new credential.
	ResolveDiscoveryToken func(context.Context) (string, error)
}

// ModelDefaults contains Control-selected limits, reasoning behavior, and
// maintained capability metadata for a model choice.
type ModelDefaults struct {
	ContextWindowTokens    int
	MaxOutputTokens        int
	ReasoningLevels        []string
	ReasoningMode          string
	DefaultReasoningEffort string
	// ImageInput is non-nil when the selected endpoint or native preset declares
	// image-input support or non-support for this model.
	ImageInput *bool
	// AudioInput is non-nil when the selected endpoint or native preset declares
	// audio-input support or non-support for this model.
	AudioInput *bool
	SpeedModes []modelcatalog.SpeedMode
}

// SelectableModel is one endpoint-scoped model choice. MetadataComplete is
// true only when Control can assemble limits and reasoning behavior without
// asking the user for advanced configuration. ImageInputKnown separately
// reports whether the selected source declares image-input support or
// non-support for this exact model.
type SelectableModel struct {
	DisplayName string
	// Judgment identifies a model whose declared protocol evaluates typed questions.
	Judgment         bool
	Name             string
	Detail           string
	MetadataComplete bool
	ImageInputKnown  bool
	Defaults         ModelDefaults
}

// ResolveModelDefaultsForEndpoint resolves maintained metadata with the
// endpoint's catalog identity. This keeps endpoint-specific model semantics out
// of callers and presentation adapters.
func ResolveModelDefaultsForEndpoint(provider string, baseURL string, modelName string) (ModelDefaults, error) {
	template, ok := LookupProvider(provider)
	if !ok {
		return ModelDefaults{}, fmt.Errorf("modelconfig: provider %q is not supported", strings.TrimSpace(provider))
	}
	if judgmentAPI(template.API) {
		return ModelDefaults{ContextWindowTokens: 32000, MaxOutputTokens: 4096, DefaultReasoningEffort: "none", ImageInput: boolPointer(false), AudioInput: boolPointer(false)}, nil
	}
	catalogProvider := catalogProviderFor(template.Provider)
	caps, known := modelcatalog.LookupModelCapabilities(catalogProvider, modelName)
	var imageInput *bool
	var audioInput *bool
	if known {
		imageInput = boolPointer(caps.SupportsImages)
		audioInput = boolPointer(caps.SupportsAudio)
	}
	if !known {
		caps = modelcatalog.DefaultModelCapabilities()
		if template.API == model.APIChatGPT {
			imageInput = boolPointer(false)
			audioInput = boolPointer(false)
		}
		if template.DefaultContextWindowTokens > 0 {
			caps.ContextWindowTokens = template.DefaultContextWindowTokens
		}
		if template.DefaultMaxOutputTokens > 0 {
			caps.MaxOutputTokens = template.DefaultMaxOutputTokens
			caps.DefaultMaxOutputTokens = template.DefaultMaxOutputTokens
		}

	}
	contextWindow := caps.ContextWindowTokens
	if contextWindow <= 0 {
		contextWindow = template.DefaultContextWindowTokens
	}
	if contextWindow <= 0 {
		contextWindow = modelcatalog.DefaultModelCapabilities().ContextWindowTokens
	}
	maxOutput := caps.DefaultMaxOutputTokens
	if maxOutput <= 0 {
		maxOutput = caps.MaxOutputTokens
	}
	if maxOutput <= 0 {
		maxOutput = template.DefaultMaxOutputTokens
	}
	if maxOutput <= 0 {
		maxOutput = modelcatalog.DefaultModelCapabilities().DefaultMaxOutputTokens
	}
	reasoningLevels := NormalizeReasoningLevels(modelcatalog.ReasoningLevelsForModel(catalogProvider, modelName))
	if len(reasoningLevels) == 0 {
		reasoningLevels = NormalizeReasoningLevels(caps.ReasoningEfforts)
	}
	reasoningMode := modelcatalog.NormalizeReasoningMode(caps.ReasoningMode)
	if reasoningMode == "" {
		reasoningMode = modelcatalog.ReasoningModeForModel(catalogProvider, modelName)
	}
	return ModelDefaults{
		ContextWindowTokens:    contextWindow,
		MaxOutputTokens:        maxOutput,
		ReasoningLevels:        reasoningLevels,
		ReasoningMode:          reasoningMode,
		DefaultReasoningEffort: modelcatalog.NormalizeReasoningEffort(caps.DefaultReasoningEffort),
		ImageInput:             imageInput,
		AudioInput:             audioInput,
		SpeedModes:             caps.SpeedModes,
	}, nil
}

// AssembleConnect validates and authenticates a provider connection once, then
// produces complete model configurations consumed by persistence and SDK
// construction. Result order matches the requested model-selection order.
func AssembleConnect(ctx context.Context, req ConnectRequest, opts ConnectOptions) ([]Config, error) {
	template, ok := LookupProvider(req.Provider)
	if !ok {
		return nil, fmt.Errorf("provider %q is not supported", strings.TrimSpace(req.Provider))
	}
	if template.Provider == "ollama" && NormalizeBaseURL(req.BaseURL) == "https://ollama.com" {
		return nil, fmt.Errorf("modelconfig: Ollama Cloud no longer accepts new connections; use Magpie")
	}
	if template.Provider == "magpie" && req.EndpointID == "judgment" {
		template, _ = LookupProvider("magpie-judgment")
	}
	req.Provider = template.Provider
	req.Models = normalizeModelSelections(req.Models)
	req.BaseURL = strings.TrimSpace(req.BaseURL)
	req.APIKey = strings.TrimSpace(req.APIKey)
	if strings.HasPrefix(strings.ToLower(req.APIKey), "env:") || strings.HasPrefix(req.APIKey, "$") {
		return nil, fmt.Errorf("modelconfig: environment credential references are unsupported; paste the API key in /connect")
	}
	if req.BaseURL == "" {
		req.BaseURL = template.DefaultBaseURL
	}
	endpoint, hasEndpoint := EndpointForBaseURL(template, req.BaseURL)
	if template.Provider == "magpie" && template.API == APISystemOne {
		endpoint.API = APISystemOne
		if NormalizeBaseURL(req.BaseURL) == "http://127.0.0.1:3425/v1" {
			endpoint.AuthType, endpoint.NoAuthRequired, hasEndpoint = model.AuthNone, true, true
		}
	}
	if strings.TrimSpace(req.EndpointID) == "" && hasEndpoint {
		req.EndpointID = endpoint.ID
	}
	reusableAuth := opts.HasReusableAuth != nil && opts.HasReusableAuth(ctx, template.Provider, req.BaseURL)
	if err := validateConnectRequest(template, req, reusableAuth); err != nil {
		return nil, err
	}
	if template.AuthFlow != "" {
		if opts.Authenticate == nil {
			return nil, fmt.Errorf("modelconfig: %s authentication is unavailable", template.Provider)
		}
		if err := opts.Authenticate(ctx, AuthenticateRequest{
			Provider:        template.Provider,
			BaseURL:         req.BaseURL,
			HTTPClient:      req.HTTPClient,
			OpenBrowser:     true,
			CallbackTimeout: 5 * time.Minute,
		}); err != nil {
			return nil, err
		}
	}
	api := template.API
	if hasEndpoint && endpoint.API != "" {
		api = endpoint.API
	}
	authType := connectAuthType(template, endpoint, hasEndpoint, req.AuthType)
	// A supplied or retained gateway key can scope a loopback catalog too.
	if template.Provider == "magpie" && (req.APIKey != "" || reusableAuth) && req.AuthType != string(model.AuthNone) {
		authType = model.AuthAPIKey
	}
	timeout := time.Duration(req.TimeoutSeconds) * time.Second
	if req.TimeoutSeconds <= 0 {
		timeout = DefaultProviderRequestTimeoutSeconds * time.Second
	}
	var discovered []SelectableModel
	if template.API == model.APIChatGPT {
		if opts.ChatGPTModels == nil {
			return nil, fmt.Errorf("ChatGPT account catalog unavailable")
		}
		var err error
		discovered, err = opts.ChatGPTModels(ctx)
		if err != nil {
			return nil, err
		}
	}
	if template.Provider == "magpie" {
		discoveryToken := req.APIKey
		if discoveryToken == "" && reusableAuth && opts.ResolveDiscoveryToken != nil {
			var err error
			discoveryToken, err = opts.ResolveDiscoveryToken(ctx)
			if err != nil {
				return nil, err
			}
		}
		var err error
		discovered, err = selectableMagpieModels(ctx, template, req.BaseURL, req.HTTPClient, discoveryToken, template.API != APISystemOne, req.ClientVersion)
		if err != nil {
			return nil, err
		}
	}
	out := make([]Config, 0, len(req.Models))
	for _, selection := range req.Models {
		modelAPI, modelEndpointID := api, req.EndpointID
		modelName, modelAlias := selection.Name, ""
		var defaults ModelDefaults
		if template.API == model.APIChatGPT {
			found := false
			for _, entry := range discovered {
				if entry.Name == selection.Name {
					defaults = entry.Defaults
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("model %q unavailable for this ChatGPT account; reopen /connect chatgpt", selection.Name)
			}
		} else {
			var err error
			defaults, err = ResolveModelDefaultsForEndpoint(template.Label, req.BaseURL, selection.Name)
			if err != nil {
				return nil, err
			}
		}
		if template.Provider == "magpie" {
			found := false
			for _, entry := range discovered {
				if entry.Name == selection.Name {
					defaults, found = entry.Defaults, true
					// Never let an explicit classifier endpoint overwrite a chat
					// profile, or accidentally dispatch that selection to Responses.
					if !entry.Judgment && NormalizeEndpointID("magpie", req.EndpointID, req.BaseURL, api) == NormalizeEndpointID("magpie", "", req.BaseURL, APIOpenAIDecisions) {
						return nil, fmt.Errorf("modelconfig: select %s for the Magpie Decisions endpoint", MagpieLunaDecisions)
					}
					if entry.Judgment {
						modelAPI = APISystemOne
						if entry.Name == MagpieLunaDecisions {
							modelAPI, modelName = APIOpenAIDecisions, magpieLuna
							modelAlias = BuildAlias(template.Provider, selection.Name)
						}
						modelEndpointID = NormalizeEndpointID(template.Provider, "", req.BaseURL, modelAPI)
					}
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("modelconfig: model %q is absent from the selected Magpie catalog", selection.Name)
			}
		}
		contextWindow := selection.ContextWindowTokens
		if contextWindow <= 0 {
			contextWindow = defaults.ContextWindowTokens
		}
		maxOutput := selection.MaxOutputTokens
		if maxOutput <= 0 {
			maxOutput = defaults.MaxOutputTokens
		}
		if template.API == model.APIChatGPT {
			for _, effort := range append(slices.Clone(selection.ReasoningLevels), selection.ReasoningEffort) {
				if effort != "" && effort != "none" && !modelcatalog.SupportsReasoningEffortList(defaults.ReasoningLevels, effort) {
					return nil, fmt.Errorf("ChatGPT model %q does not support effort %q", modelName, effort)
				}
			}
		}
		reasoningLevels := defaults.ReasoningLevels
		reasoningMode := defaults.ReasoningMode
		defaultReasoningEffort := defaults.DefaultReasoningEffort
		if selection.ReasoningLevels != nil {
			reasoningLevels = NormalizeReasoningLevels(selection.ReasoningLevels)
			if len(reasoningLevels) == 0 {
				reasoningMode = modelcatalog.ReasoningModeNone
				defaultReasoningEffort = ""
			} else if reasoningMode == "" || reasoningMode == modelcatalog.ReasoningModeNone {
				reasoningMode = modelcatalog.ReasoningModeEffort
			}
			if defaultReasoningEffort != "" &&
				!modelcatalog.SupportsReasoningEffortList(reasoningLevels, defaultReasoningEffort) {
				defaultReasoningEffort = ""
			}
		}
		reasoningEffort := modelcatalog.NormalizeReasoningEffort(selection.ReasoningEffort)
		if reasoningEffort == "" {
			reasoningEffort = defaultReasoningEffort
		}
		if reasoningEffort == "" {
			reasoningEffort = modelcatalog.PreferredReasoningEffort(reasoningLevels)
		}
		if reasoningMode == modelcatalog.ReasoningModeNone {
			reasoningEffort = ""
		}
		imageInput := selection.ImageInput
		if imageInput == nil {
			imageInput = defaults.ImageInput
		}
		audioInput := selection.AudioInput
		if audioInput == nil {
			audioInput = defaults.AudioInput
		}

		out = append(out, NormalizeConfig(Config{
			Provider:                template.Provider,
			EndpointID:              strings.TrimSpace(modelEndpointID),
			API:                     modelAPI,
			Model:                   modelName,
			Alias:                   modelAlias,
			BaseURL:                 req.BaseURL,
			HTTPClient:              req.HTTPClient,
			Token:                   req.APIKey,
			CredentialRef:           credentialRefForTemplate(template),
			PersistToken:            req.APIKey != "",
			AuthType:                authType,
			ContextWindowTokens:     contextWindow,
			DefaultReasoningEffort:  reasoningEffort,
			ReasoningEffort:         reasoningEffort,
			ReasoningLevels:         reasoningLevels,
			ReasoningMode:           reasoningMode,
			ImageInput:              imageInput,
			AudioInput:              audioInput,
			SpeedModes:              defaults.SpeedModes,
			MaxOutputTok:            maxOutput,
			Timeout:                 timeout,
			StreamFirstEventTimeout: time.Duration(req.StreamFirstEventTimeoutSeconds) * time.Second,
		}))
	}
	return out, nil
}

// SelectableModels returns the endpoint-scoped choices used by completion.
// Managed OAuth providers use their bundled fallback without opening a browser,
// refreshing a token, or writing credentials; authentication belongs to the
// explicit ConnectModel command.
func SelectableModels(ctx context.Context, req ConnectRequest) ([]SelectableModel, error) {
	template, ok := LookupProvider(req.Provider)
	baseURL := req.BaseURL
	if !ok {
		return nil, nil
	}
	if template.Provider == "magpie" && req.EndpointID == "judgment" {
		template, _ = LookupProvider("magpie-judgment")
	}
	if template.Provider == "magpie" {
		return selectableMagpieModels(ctx, template, firstNonEmpty(baseURL, template.DefaultBaseURL), req.HTTPClient, req.APIKey, req.IncludeJudgments, req.ClientVersion)
	}
	if template.API == model.APIOllama {
		return selectableOllamaModels(ctx, firstNonEmpty(baseURL, template.DefaultBaseURL), req.HTTPClient, req.ClientVersion)
	}
	if judgmentAPI(template.API) {
		return nil, nil
	}
	if template.API == model.APIChatGPT {
		return nil, fmt.Errorf("ChatGPT model discovery requires Host sign-in")
	}
	maintained := modelcatalog.ListRecommendedModels(template.Provider)
	return selectableModelsFromMaintained(template, baseURL, maintained), nil
}

func selectableModelsFromMaintained(template ProviderTemplate, baseURL string, maintained []string) []SelectableModel {
	models := make([]SelectableModel, 0, len(maintained))
	for _, name := range maintained {
		metadataComplete := hasCompleteModelMetadataForEndpoint(template.Provider, baseURL, name)
		defaults, _ := ResolveModelDefaultsForEndpoint(template.Label, baseURL, name)

		models = append(models, SelectableModel{
			Name:             name,
			Detail:           selectableModelDetail(template.Provider, baseURL, name),
			MetadataComplete: metadataComplete,
			ImageInputKnown:  hasKnownImageInputForEndpoint(template.Provider, baseURL, name),
			Defaults:         defaults,
		})
	}
	return uniqueSelectableModels(models)
}

// NormalizeReasoningLevels normalizes a user- or catalog-provided effort list.
func NormalizeReasoningLevels(levels []string) []string {
	if len(levels) == 0 {
		return nil
	}
	out := make([]string, 0, len(levels))
	seen := map[string]struct{}{}
	for _, level := range levels {
		normalized := modelcatalog.NormalizeReasoningEffort(level)
		if normalized == "" || normalized == "-" {
			continue
		}
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	return out
}

func validateConnectRequest(template ProviderTemplate, req ConnectRequest, reusableAuth bool) error {
	if template.PromptForBaseURL && req.BaseURL == "" {
		return fmt.Errorf("base URL is required for a custom endpoint")
	}
	if len(req.Models) == 0 {
		return fmt.Errorf("model is required; use /connect and choose or type a model name")
	}
	if req.BaseURL != "" {
		parsed, err := url.Parse(req.BaseURL)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return fmt.Errorf("base URL is invalid; use a full URL such as %s", template.DefaultBaseURL)
		}
	}
	if template.AuthFlow == AuthFlowChatGPTOAuth && (req.APIKey != "" || req.AuthType != "" && req.AuthType != string(model.AuthOAuthToken)) {
		return fmt.Errorf("ChatGPT requires browser OAuth")
	}
	if template.AuthFlow == AuthFlowChatGPTOAuth && NormalizeBaseURL(req.BaseURL) != NormalizeBaseURL(template.DefaultBaseURL) {
		return fmt.Errorf("modelconfig: chatgpt OAuth requires the maintained endpoint %s", template.DefaultBaseURL)
	}
	if template.AuthFlow == AuthFlowGrokOAuth && NormalizeBaseURL(req.BaseURL) != NormalizeBaseURL(template.DefaultBaseURL) {
		return fmt.Errorf("modelconfig: grok OAuth requires the maintained endpoint %s", template.DefaultBaseURL)
	}
	endpoint, hasEndpoint := EndpointForBaseURL(template, req.BaseURL)
	noAuthRequired := connectAuthType(template, endpoint, hasEndpoint, req.AuthType) == model.AuthNone
	if noAuthRequired || template.AuthFlow != "" || reusableAuth || req.APIKey != "" {
		return nil
	}
	return fmt.Errorf("API key is missing; paste a key in /connect")
}

func connectAuthType(template ProviderTemplate, endpoint EndpointTemplate, hasEndpoint bool, requested string) model.AuthType {
	authType := DefaultAuthTypeForProvider(template.Provider)
	if hasEndpoint && endpoint.AuthType != "" {
		authType = endpoint.AuthType
	}
	if strings.TrimSpace(requested) != "" {
		authType = parseAuthType(requested)
	}
	if template.NoAuthRequired || (hasEndpoint && endpoint.NoAuthRequired) {
		return model.AuthNone
	}
	return authType
}

func credentialRefForTemplate(template ProviderTemplate) string {
	if template.AuthFlow == AuthFlowChatGPTOAuth {
		return ChatGPTOAuthCredentialRef
	}
	if template.AuthFlow == AuthFlowGrokOAuth {
		return GrokOAuthCredentialRef
	}
	return ""
}

func normalizeModelSelections(selections []ModelSelection) []ModelSelection {
	seen := map[string]struct{}{}
	out := make([]ModelSelection, 0, len(selections))
	for _, selection := range selections {
		selection.Name = strings.TrimSpace(selection.Name)
		if selection.Name == "" {
			continue
		}
		key := strings.ToLower(selection.Name)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		if selection.ReasoningLevels != nil {
			selection.ReasoningLevels = append([]string{}, selection.ReasoningLevels...)
		}
		selection.ImageInput = cloneBoolPointer(selection.ImageInput)
		selection.AudioInput = cloneBoolPointer(selection.AudioInput)
		out = append(out, selection)
	}
	return out
}

func boolPointer(value bool) *bool {
	return &value
}

func cloneBoolPointer(value *bool) *bool {
	if value == nil {
		return nil
	}
	return boolPointer(*value)
}

func hasCompleteModelMetadataForEndpoint(provider string, baseURL string, modelName string) bool {
	catalogProvider := catalogProviderFor(provider)
	caps, ok := modelcatalog.LookupModelCapabilities(catalogProvider, modelName)
	if !ok || caps.ContextWindowTokens <= 0 {
		return false
	}
	if caps.DefaultMaxOutputTokens <= 0 && caps.MaxOutputTokens <= 0 {
		return false
	}
	return modelcatalog.NormalizeReasoningMode(caps.ReasoningMode) != ""
}

func hasKnownImageInputForEndpoint(provider string, baseURL string, modelName string) bool {
	defaults, err := ResolveModelDefaultsForEndpoint(provider, baseURL, modelName)
	return err == nil && defaults.ImageInput != nil
}

func uniqueSelectableModels(values []SelectableModel) []SelectableModel {
	seen := map[string]SelectableModel{}
	keys := make([]string, 0, len(values))
	for _, value := range values {
		value.Name = strings.TrimSpace(value.Name)
		if value.Name == "" {
			continue
		}
		key := strings.ToLower(value.Name)
		if existing, ok := seen[key]; ok {
			existing.MetadataComplete = existing.MetadataComplete || value.MetadataComplete
			existing.ImageInputKnown = existing.ImageInputKnown || value.ImageInputKnown
			if strings.TrimSpace(existing.Detail) == "" {
				existing.Detail = strings.TrimSpace(value.Detail)
			}
			seen[key] = existing
			continue
		}
		value.Detail = strings.TrimSpace(value.Detail)
		seen[key] = value
		keys = append(keys, key)
	}
	out := make([]SelectableModel, 0, len(keys))
	for _, key := range keys {
		out = append(out, seen[key])
	}
	return out
}

func parseAuthType(value string) model.AuthType {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "api_key", "apikey":
		return model.AuthAPIKey
	case "bearer_token", "bearer":
		return model.AuthBearerToken
	case "oauth_token", "oauth":
		return model.AuthOAuthToken
	case "none":
		return model.AuthNone
	default:
		return model.AuthAPIKey
	}
}
