package gatewayapp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/model"
	"github.com/caelis-labs/caelis/app/gatewayapp/internal/configstore"
	appserver "github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelconfig/chatgptauth"
	"github.com/caelis-labs/caelis/control/modelconfig/credentialstore"
	"github.com/caelis-labs/caelis/control/modelprofile"
	"github.com/caelis-labs/caelis/internal/version"
)

func (s *controlCommandBackend) executeHostModelConfigurationCommand(ctx context.Context, action appserver.Action, request any) (appserver.CommandResult, error) {
	var result configurationMutation
	var err error
	switch req := request.(type) {
	case appserver.ConnectModelRequest:
		if action != appserver.ActionModelConnect {
			return configurationCommandResult(0), configurationRejectedError(
				errorcode.New(errorcode.InvalidArgument, "gatewayapp: connect request/action mismatch"),
			)
		}
		candidate, preflightErr := s.preflightHostModelConnect(ctx, req.ExpectedRevision)
		if preflightErr != nil {
			return configurationCommandResult(configurationErrorRevision(preflightErr, 0)), classifyHostModelMutationError(configurationMutation{}, preflightErr)
		}
		releaseAuthentication, gateErr := s.beginHostModelAuthentication(req.Config.Provider)
		if gateErr != nil {
			return configurationCommandResult(expectedConfigurationRevision(req.ExpectedRevision)), classifyHostModelMutationError(configurationMutation{}, gateErr)
		}
		if releaseAuthentication != nil {
			defer releaseAuthentication()
		}
		if req.AuthenticateOnly {
			err := s.authenticateModelProvider(ctx, modelconfig.AuthenticateRequest{
				Provider: req.Config.Provider, OpenBrowser: true, CallbackTimeout: 5 * time.Minute,
			})
			started, err := classifyAuthentication(err)
			return configurationCommandResult(expectedConfigurationRevision(req.ExpectedRevision)), classifyHostModelMutationError(
				configurationMutation{EffectStarted: started}, err,
			)
		}
		configs, authenticationStarted, assembleErr := s.assembleHostModelConnect(ctx, req.Config, candidate)
		if assembleErr != nil {
			revision := uint64(0)
			if req.ExpectedRevision != nil {
				revision = *req.ExpectedRevision
			}
			return configurationCommandResult(revision), classifyHostModelMutationError(
				configurationMutation{Revision: revision, EffectStarted: authenticationStarted},
				assembleErr,
			)
		}
		result, err = s.connectModelsAtRevision(ctx, configs, req.ExpectedRevision)
		if authenticationStarted && err != nil {
			result.EffectStarted = true
		}
	case appserver.UseModelRequest:
		if action != appserver.ActionModelUse {
			return configurationCommandResult(0), configurationRejectedError(
				errorcode.New(errorcode.InvalidArgument, "gatewayapp: use-model request/action mismatch"),
			)
		}
		result, err = s.useHostModelAtRevision(ctx, req.Model, req.ReasoningEffort, req.FastMode, req.ExpectedRevision)
	case appserver.DeleteModelRequest:
		if action != appserver.ActionModelDelete {
			return configurationCommandResult(0), configurationRejectedError(
				errorcode.New(errorcode.InvalidArgument, "gatewayapp: delete-model request/action mismatch"),
			)
		}
		result, err = s.deleteHostModelAtRevision(ctx, req.Model, req.ExpectedRevision)
	case appserver.DeleteModelsRequest:
		if action != appserver.ActionModelDelete {
			return configurationCommandResult(0), configurationRejectedError(
				errorcode.New(errorcode.InvalidArgument, "gatewayapp: delete-models request/action mismatch"),
			)
		}
		result, err = s.deleteHostModelProfilesAtRevision(ctx, req.ProfileIDs, req.ExpectedRevision)
	default:
		return configurationCommandResult(0), configurationRejectedError(
			errorcode.New(errorcode.InvalidArgument, "gatewayapp: invalid Host model configuration request"),
		)
	}
	commandResult := configurationCommandResult(result.Revision)
	if result.Warning != nil {
		commandResult.Detail = "model configuration committed; " + result.Warning.Error()
	}
	return commandResult, classifyHostModelMutationError(result, err)
}

func expectedConfigurationRevision(expected *uint64) uint64 {
	if expected == nil {
		return 0
	}
	return *expected
}

type hostModelConnectPreflight struct {
	lookup   *modelLookup
	profiles modelprofile.Configuration
}

func (s *controlCommandBackend) preflightHostModelConnect(ctx context.Context, expected *uint64) (*hostModelConnectPreflight, error) {
	doc, candidate, err := s.loadModelConfigurationCandidate(ctx, expected)
	if err != nil {
		return nil, err
	}
	return &hostModelConnectPreflight{lookup: candidate, profiles: doc.ModelProfiles}, nil
}

// beginHostModelAuthentication rejects overlapping interactive authentication
// in this Control Host. It deliberately does not create a cross-process lock or
// wait behind another user interaction.
func (s *controlCommandBackend) beginHostModelAuthentication(provider string) (func(), error) {
	template, ok := modelconfig.LookupProvider(provider)
	if !ok {
		return nil, nil
	}
	switch template.AuthFlow {
	case modelconfig.AuthFlowChatGPTOAuth, modelconfig.AuthFlowGrokOAuth:
	default:
		return nil, nil
	}
	if s == nil {
		return nil, errors.New("gatewayapp: stack is unavailable")
	}
	key := string(template.AuthFlow)
	s.hostAuthenticationMu.Lock()
	defer s.hostAuthenticationMu.Unlock()
	if s.hostAuthentications == nil {
		s.hostAuthentications = map[string]struct{}{}
	}
	if _, running := s.hostAuthentications[key]; running {
		return nil, errorcode.New(errorcode.Conflict, "gatewayapp: provider authentication is already in progress")
	}
	s.hostAuthentications[key] = struct{}{}
	return func() {
		s.hostAuthenticationMu.Lock()
		delete(s.hostAuthentications, key)
		s.hostAuthenticationMu.Unlock()
	}, nil
}

func (s *controlCommandBackend) assembleHostModelConnect(ctx context.Context, cfg appserver.ConnectConfig, candidate *hostModelConnectPreflight) ([]ModelConfig, bool, error) {
	_, ok := modelconfig.LookupProvider(cfg.Provider)
	if !ok {
		return nil, false, fmt.Errorf("gatewayapp: provider %q is not supported", strings.TrimSpace(cfg.Provider))
	}
	authenticationStarted := false
	reusableCredentialRef := ""
	authenticate := func(ctx context.Context, req modelconfig.AuthenticateRequest) error {
		var err error
		authenticationStarted, err = classifyAuthentication(s.authenticateModelProvider(ctx, req))
		return err
	}
	assembled, err := modelconfig.AssembleConnect(ctx, modelconfig.ConnectRequest{
		Provider:                       cfg.Provider,
		ClientVersion:                  version.String(),
		EndpointID:                     cfg.EndpointID,
		Models:                         hostConnectModelSelections(cfg),
		BaseURL:                        cfg.BaseURL,
		TimeoutSeconds:                 cfg.TimeoutSeconds,
		StreamFirstEventTimeoutSeconds: cfg.StreamFirstEventTimeoutSeconds,
		APIKey:                         cfg.APIKey,
		AuthType:                       cfg.AuthType,
	}, modelconfig.ConnectOptions{
		HasReusableAuth: func(ctx context.Context, provider, baseURL string) bool {
			if candidate == nil {
				return false
			}
			var reusable bool
			reusableCredentialRef, reusable = s.composition.reusableProviderCredentialRef(
				ctx, candidate.lookup, candidate.profiles, cfg.Provider, cfg.EndpointID, baseURL,
			)
			return reusable
		},
		ResolveDiscoveryToken: func(ctx context.Context) (string, error) {
			source, err := s.composition.authorities.apiKeyCredentials.LookupSource(ctx, reusableCredentialRef)
			return source.APIKey, err
		},
		Authenticate:  authenticate,
		ChatGPTModels: s.composition.chatGPTModels,
	})
	if err != nil {
		return nil, authenticationStarted, err
	}
	assembled, err = s.bindReusableAPIKeyCredential(ctx, assembled, reusableCredentialRef)
	return assembled, authenticationStarted, err
}

func (s *runtimeComposition) reusableProviderCredentialRef(
	ctx context.Context,
	lookup *modelLookup,
	profiles modelprofile.Configuration,
	provider, endpointID, baseURL string,
) (string, bool) {
	if s == nil || s.authorities.apiKeyCredentials == nil {
		return "", false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return "", false
	}
	provider = strings.TrimSpace(provider)
	baseURL = modelconfig.NormalizeBaseURL(baseURL)
	providerEndpointID := retainedProviderEndpointID(provider, endpointID, baseURL)
	if lookup == nil {
		return "", false
	}
	lookup.mu.RLock()
	endpoint, foundEndpoint := lookup.providerEndpoints[strings.ToLower(providerEndpointID)]
	reachable := false
	if foundEndpoint {
		for _, profile := range modelprofile.NormalizeConfiguration(profiles).Profiles {
			if profile.Backend.Provider == nil {
				continue
			}
			configured, ok := lookup.configs[profile.Backend.Provider.ModelConfigID]
			if ok && strings.EqualFold(configured.ProviderEndpointID, endpoint.ID) {
				reachable = true
				break
			}
		}
	}
	lookup.mu.RUnlock()
	if !foundEndpoint || !reachable {
		return "", false
	}
	ref := strings.ToLower(strings.TrimSpace(endpoint.CredentialRef))
	if !strings.HasPrefix(ref, "apikey:") {
		return "", false
	}
	source, err := s.authorities.apiKeyCredentials.LookupSource(ctx, ref)
	return ref, err == nil && strings.TrimSpace(source.APIKey) != ""
}

func (s *controlCommandBackend) bindReusableAPIKeyCredential(ctx context.Context, configs []ModelConfig, reusableRef string) ([]ModelConfig, error) {
	if s == nil || s.composition.authorities.apiKeyCredentials == nil {
		return configs, nil
	}
	bound := append([]ModelConfig(nil), configs...)
	for index := range bound {
		configured := modelconfig.NormalizeConfig(bound[index])
		if strings.TrimSpace(configured.Token) != "" || strings.TrimSpace(configured.CredentialRef) != "" ||
			configured.AuthType == model.AuthNone {
			continue
		}
		ref := strings.ToLower(strings.TrimSpace(reusableRef))
		if ref == "" {
			ref = credentialstore.BuildReference(configured.Provider, configured.ProviderEndpointID)
		}
		if ref == "" {
			continue
		}
		source, err := s.composition.authorities.apiKeyCredentials.LookupSource(ctx, ref)
		if err != nil {
			return nil, fmt.Errorf("gatewayapp: retained provider credential %q is unavailable: %w", ref, err)
		}
		if strings.TrimSpace(source.APIKey) == "" {
			return nil, fmt.Errorf("gatewayapp: retained provider credential %q is empty", ref)
		}
		bound[index].CredentialRef = ref
	}
	return bound, nil
}

func retainedAPIKeyReference(provider, endpointID, baseURL string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	return credentialstore.BuildReference(provider, retainedProviderEndpointID(provider, endpointID, baseURL))
}

func retainedProviderEndpointID(provider, endpointID, baseURL string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	api := modelconfig.DefaultAPIForProvider(provider)
	if template, ok := modelconfig.LookupProvider(provider); ok {
		provider, api = template.Provider, template.API
	}
	endpointID = modelconfig.NormalizeEndpointID(provider, endpointID, baseURL, api)
	return modelconfig.BuildProviderEndpointID(provider, endpointID, baseURL)
}

func hostConnectModelSelections(cfg appserver.ConnectConfig) []modelconfig.ModelSelection {
	names := strings.Split(cfg.Model, ",")
	selections := make([]modelconfig.ModelSelection, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		key := strings.ToLower(name)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		levels := append([]string(nil), cfg.ReasoningLevels...)
		if cfg.ReasoningLevels != nil && levels == nil {
			levels = []string{}
		}
		selections = append(selections, modelconfig.ModelSelection{
			Name:                name,
			ContextWindowTokens: cfg.ContextWindowTokens,
			MaxOutputTokens:     cfg.MaxOutputTokens,
			ReasoningEffort:     cfg.ReasoningEffort,
			ReasoningLevels:     levels,
			ImageInput:          cfg.ImageInput,
		})
	}
	return selections
}

func classifyHostModelMutationError(result configurationMutation, err error) error {
	if err == nil {
		return nil
	}
	if !result.EffectStarted && errors.Is(err, configstore.ErrConfigurationRevisionConflict) {
		coded := errorcode.Wrap(errorcode.Conflict, "gatewayapp: configuration conflict", err)
		return appserver.NewOutcomeError(appserver.OutcomeConflicted, coded)
	}
	if !result.EffectStarted && errorcode.CodeOf(err) == errorcode.Conflict {
		return appserver.NewOutcomeError(appserver.OutcomeConflicted, err)
	}
	if !result.EffectStarted {
		if errorcode.CodeOf(err) == errorcode.Unknown {
			err = errorcode.Wrap(errorcode.FailedPrecondition, err.Error(), err)
		}
		return configurationRejectedError(err)
	}
	return appserver.NewOutcomeError(
		appserver.OutcomeUnknown,
		errorcode.Wrap(errorcode.UnknownOutcome, "gatewayapp: Host model effect outcome cannot be proven", err),
	)
}

// Once an exchange starts even a local persistence failure can leave a
// rotated grant. Only a proven preparation failure is safe to reject.
func classifyAuthentication(err error) (bool, error) {
	if !errors.Is(err, chatgptauth.ErrPreparation) {
		return true, err
	}
	if errors.Is(err, chatgptauth.ErrAuthorizationDenied) {
		return false, chatgptauth.ErrAuthorizationDenied
	}
	kind := appserver.ErrorKindChatGPTPreparation
	switch {
	case errors.Is(err, chatgptauth.ErrDamaged):
		kind = appserver.ErrorKindChatGPTCorrupt
	case errors.Is(err, chatgptauth.ErrVersion):
		kind = appserver.ErrorKindChatGPTVersion
	case errors.Is(err, chatgptauth.ErrListener):
		kind = appserver.ErrorKindChatGPTListener
	case errors.Is(err, chatgptauth.ErrStorage):
		kind = appserver.ErrorKindChatGPTStorage
	}
	return false, &appserver.ModelSignInError{Kind: kind}
}
