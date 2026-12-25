package gatewayapp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelconfig/credentialstore"
	"github.com/caelis-labs/caelis/control/modelprofile"
	modelprofilebuilder "github.com/caelis-labs/caelis/control/modelprofile/builder"
)

func (s *controlCommandBackend) connectModelsAtRevision(ctx context.Context, configs []ModelConfig, expected *uint64) (result configurationMutation, returnErr error) {
	if s == nil {
		return result, fmt.Errorf("gatewayapp: stack is unavailable")
	}
	if len(configs) == 0 {
		return result, fmt.Errorf("gatewayapp: at least one model config is required")
	}
	doc, candidate, err := s.loadModelConfigurationCandidate(ctx, expected)
	if err != nil {
		result.Revision = configurationErrorRevision(err, doc.ConfigurationRevision)
		return result, err
	}
	result.Revision = doc.ConfigurationRevision

	prepared, credentialTxn, err := s.prepareProviderCredentials(ctx, configs)
	if err != nil {
		if errors.Is(err, credentialstore.ErrRollbackIncomplete) {
			result.EffectStarted = true
		}
		return result, rollbackModelCredentials(credentialTxn, err, &result)
	}
	defer func() {
		if returnErr != nil {
			returnErr = rollbackModelCredentials(credentialTxn, returnErr, &result)
		}
	}()

	modelIDs := make([]string, 0, len(prepared))
	for _, cfg := range prepared {
		// Reconnection refreshes channel metadata. The file-only working
		// window belongs to this exact configured model across reconnects.
		if previous, ok := candidate.Config(cfg.ID); ok && previous.ID == cfg.ID && cfg.WorkingWindowTokens == 0 {
			cfg.WorkingWindowTokens = previous.WorkingWindowTokens
		}
		modelID, upsertErr := candidate.upsert(cfg)
		if upsertErr != nil {
			return result, fmt.Errorf("gatewayapp: invalid model config: %w", upsertErr)
		}
		modelIDs = append(modelIDs, modelID)
	}

	profiles := make([]modelprofile.ModelProfile, 0, len(modelIDs))
	for _, modelID := range modelIDs {
		configured, ok := candidate.Config(modelID)
		if !ok {
			return result, fmt.Errorf("gatewayapp: connected model %q is unavailable", modelID)
		}
		profile, profileErr := modelprofilebuilder.FromProviderWithCatalog(s.composition.authorities.modelCatalog, configured)
		if profileErr != nil {
			return result, fmt.Errorf("gatewayapp: build model profile for %q: %w", modelID, profileErr)
		}
		profiles = append(profiles, profile)
	}
	doc.ModelProfiles, err = modelprofile.Upsert(doc.ModelProfiles, profiles...)
	if err != nil {
		return result, fmt.Errorf("gatewayapp: update model profile catalog: %w", err)
	}
	// Provider lookup omits ACP defaults, so a still-valid unified default
	// (ACP or provider) must be preserved instead of inferred from DefaultID.
	if _, ok := modelprofile.Lookup(doc.ModelProfiles, doc.ModelProfiles.DefaultProfileID); !ok {
		for _, profile := range profiles {
			if profile.Judgment {
				continue
			}
			doc.ModelProfiles, err = modelprofile.SelectDefault(doc.ModelProfiles, profile.ID, "")
			if err != nil {
				return result, fmt.Errorf("gatewayapp: select default model profile: %w", err)
			}
			break
		}
	}
	doc.Models = candidate.providerConfig()

	result, err = s.commitConfiguration(ctx, doc, "model")
	if err != nil {
		return result, err
	}
	// A committed document can already reference the replacement credential.
	// Release it before observing the latest catalog, even on a durability warning.
	result.Warning = errors.Join(
		result.Warning,
		wrapOptionalError("gatewayapp: commit provider credentials", credentialTxn.commit()),
		s.observeCommittedModelConfiguration(ctx, result.Revision),
	)
	return result, nil
}

func (s *controlCommandBackend) useHostModelAtRevision(ctx context.Context, alias string, reasoningEffort string, fastMode bool, expected *uint64) (result configurationMutation, returnErr error) {
	if s == nil {
		return result, fmt.Errorf("gatewayapp: stack is unavailable")
	}
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return result, fmt.Errorf("gatewayapp: model alias is required")
	}
	doc, candidate, err := s.loadModelConfigurationCandidate(ctx, expected)
	if err != nil {
		result.Revision = configurationErrorRevision(err, doc.ConfigurationRevision)
		return result, err
	}
	result.Revision = doc.ConfigurationRevision
	reasoning := strings.TrimSpace(reasoningEffort)
	profile, profileSelected := modelprofile.Lookup(doc.ModelProfiles, alias)
	if !profileSelected {
		cfg, resolveErr := candidate.ResolveConfig(alias)
		if resolveErr != nil {
			return result, errorcode.Wrap(errorcode.InvalidArgument, resolveErr.Error(), resolveErr)
		}
		profile, profileSelected = modelprofile.Lookup(doc.ModelProfiles, modelprofile.BuildProviderID(cfg.ID))
		if !profileSelected {
			return result, errorcode.New(errorcode.InvalidArgument, fmt.Sprintf("gatewayapp: model %q has no selectable profile", alias))
		}
	}
	if reasoning == "" {
		reasoning = profile.Effort.DefaultEffort
	}
	if !profile.SupportsEffort(reasoning) {
		return result, errorcode.New(errorcode.InvalidArgument, fmt.Sprintf("gatewayapp: model profile %q does not support reasoning level %q", profile.ID, reasoning))
	}
	if fastMode && (profile.Kind() == modelprofile.BackendProvider || !profile.SupportsFast()) {
		if profile.Kind() != modelprofile.BackendProvider || profile.Backend.Provider == nil {
			return result, errorcode.New(errorcode.InvalidArgument, fmt.Sprintf("gatewayapp: model profile %q does not support fast mode", profile.ID))
		}
		configured, ok := candidate.Config(profile.Backend.Provider.ModelConfigID)
		if !ok || !modelconfig.SupportsSpeedModeWithCatalog(s.composition.authorities.modelCatalog, configured, "fast") {
			return result, errorcode.New(errorcode.InvalidArgument, fmt.Sprintf("gatewayapp: model profile %q does not support fast mode", profile.ID))
		}
	}
	doc.ModelProfiles, err = modelprofile.SelectDefaultWithFastMode(doc.ModelProfiles, profile.ID, reasoning, fastMode)
	if err != nil {
		return result, err
	}

	result, err = s.commitConfiguration(ctx, doc, "model")
	if err != nil {
		return result, err
	}
	result.Warning = errors.Join(result.Warning, s.observeCommittedModelConfiguration(ctx, result.Revision))
	return result, nil
}

func (s *controlCommandBackend) loadModelConfigurationCandidate(ctx context.Context, expected *uint64) (AppConfig, *modelLookup, error) {
	if s == nil || s.composition.authorities.store == nil {
		return AppConfig{}, nil, fmt.Errorf("gatewayapp: app config store unavailable")
	}
	if s.composition.lookup == nil {
		return AppConfig{}, nil, fmt.Errorf("gatewayapp: model lookup unavailable")
	}
	if err := recoverProviderCredentialRetirements(
		ctx,
		s.composition.authorities.store,
		s.composition.authorities.apiKeyCredentials,
	); err != nil {
		return AppConfig{}, nil, err
	}
	doc, err := s.composition.authorities.store.LoadForUpdate(ctx, expected)
	if err != nil {
		return doc, nil, err
	}
	s.composition.lookup.mu.RLock()
	contextWindow := s.composition.lookup.contextWindow
	s.composition.lookup.mu.RUnlock()
	candidate, err := newModelLookupFromDocumentWithCatalog(doc, contextWindow, s.composition.authorities.modelCatalog)
	if err != nil {
		return doc, nil, err
	}
	return doc, candidate, nil
}

// observeCommittedModelConfiguration refreshes Host catalog/status state after
// a CAS commit. Ordinary additions and default changes do not rebuild activated
// Session Runtimes; explicit profile deletion is reconciled separately below.
func (s *controlCommandBackend) observeCommittedModelConfiguration(ctx context.Context, committedRevision uint64) error {
	if s == nil || s.composition.lookup == nil || s.composition.authorities.store == nil {
		return errors.New("gatewayapp: model lookup unavailable after configuration commit")
	}
	reconcileCtx, cancel := context.WithTimeout(context.WithoutCancel(contextOrBackground(ctx)), 5*time.Second)
	defer cancel()
	doc, err := s.composition.authorities.store.LoadContext(reconcileCtx)
	if err != nil {
		return fmt.Errorf("gatewayapp: observe canonical model configuration after commit: %w", err)
	}
	if doc.ConfigurationRevision < committedRevision {
		return fmt.Errorf(
			"gatewayapp: canonical model configuration revision %d is older than committed revision %d",
			doc.ConfigurationRevision,
			committedRevision,
		)
	}
	candidate, err := s.composition.canonicalModelLookup(doc)
	if err != nil {
		return err
	}
	s.composition.installCanonicalModelLookup(doc, candidate)
	if _, err := s.composition.placementSnapshot(reconcileCtx); err != nil {
		return fmt.Errorf("gatewayapp: refresh committed model profile catalog: %w", err)
	}
	return nil
}

func (s *runtimeComposition) canonicalModelLookup(doc AppConfig) (*modelLookup, error) {
	s.lookup.mu.RLock()
	contextWindow := s.lookup.contextWindow
	s.lookup.mu.RUnlock()
	candidate, err := newModelLookupFromDocumentWithCatalog(doc, contextWindow, s.authorities.modelCatalog)
	if err != nil {
		return nil, fmt.Errorf("gatewayapp: rebuild committed model lookup: %w", err)
	}
	if s.authorities.apiKeyCredentials != nil {
		candidate.resolveAPIKey = s.authorities.apiKeyCredentials.Get
	}
	return candidate, nil
}

func (s *runtimeComposition) installCanonicalModelLookup(doc AppConfig, candidate *modelLookup) {
	s.lookup.replaceCatalog(candidate.snapshot())
	if pins := s.authorities.sessionModelPins; pins != nil {
		pins.syncConfiguredModels(candidate.configs)
	}
	s.invalidateOwnPlacementSnapshot()
	s.setRuntimeDefaultProfile(doc.ModelProfiles)
	if gw := s.currentGateway(); gw != nil && gw.Resolver() != nil {
		gw.Resolver().SetModelLookup(s.lookup, s.lookup.DefaultID())
	}
}

func rollbackModelCredentials(txn *providerCredentialTransaction, cause error, result *configurationMutation) error {
	rollbackErr := txn.rollback()
	if rollbackErr == nil {
		return cause
	}
	if result != nil {
		result.EffectStarted = true
	}
	return errors.Join(cause, fmt.Errorf("gatewayapp: rollback provider credentials: %w", rollbackErr))
}
