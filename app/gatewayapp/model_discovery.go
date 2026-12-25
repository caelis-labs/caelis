package gatewayapp

import (
	"context"
	"fmt"

	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/internal/version"
)

// ConnectionModels reads the same endpoint-scoped catalog used by connection
// assembly. Retained credentials are resolved privately and never returned to
// a presentation client or saved as new connection input.
func (s ModelService) ConnectionModels(ctx context.Context, req modelconfig.ConnectRequest) ([]modelconfig.SelectableModel, error) {
	req.ClientVersion = version.String()
	if req.Catalog == nil && s.composition != nil {
		req.Catalog = s.composition.authorities.modelCatalog
	}
	template, ok := modelconfig.LookupProvider(req.Provider)
	if ok && template.AuthFlow == modelconfig.AuthFlowChatGPTOAuth {
		if s.composition == nil || s.composition.authorities.chatGPTAuth == nil {
			return nil, fmt.Errorf("ChatGPT authentication unavailable")
		}
		return s.composition.chatGPTModels(ctx)
	}
	if !ok || template.Provider != "magpie" || req.APIKey != "" || s.composition == nil {
		return modelconfig.SelectableModels(ctx, req)
	}
	doc, err := s.composition.authorities.store.LoadContext(ctx)
	if err != nil {
		return nil, err
	}
	lookup, err := newModelLookupFromDocumentWithCatalog(doc, 0, s.composition.authorities.modelCatalog)
	if err != nil {
		return nil, err
	}
	ref, reusable := s.composition.reusableProviderCredentialRef(ctx, lookup, doc.ModelProfiles, req.Provider, req.EndpointID, req.BaseURL)
	if reusable {
		source, err := s.composition.authorities.apiKeyCredentials.LookupSource(ctx, ref)
		if err != nil {
			return nil, err
		}
		req.APIKey = source.APIKey
	}
	return modelconfig.SelectableModels(ctx, req)
}

// ResolveModelDefaults triggers bounded on-demand models.dev sync on this Host
// and returns resolved defaults for one onboarding endpoint/model selection.
func (s ModelService) ResolveModelDefaults(ctx context.Context, provider, baseURL, modelName string) (modelconfig.ModelDefaults, error) {
	var catalog *modelcatalog.Store
	if s.composition != nil {
		catalog = s.composition.authorities.modelCatalog
	}
	return modelconfig.ResolveModelDefaultsForConnect(ctx, catalog, provider, baseURL, modelName)
}

// RefreshModelCatalog forces one conditional models.dev refresh on the Host's
// shared catalog store without altering already-persisted model configurations.
func (s ModelService) RefreshModelCatalog(ctx context.Context) (modelcatalog.RefreshResult, error) {
	if s.composition == nil || s.composition.authorities.modelCatalog == nil {
		return modelcatalog.RefreshResult{Status: modelcatalog.RefreshDisabled}, nil
	}
	return s.composition.authorities.modelCatalog.Refresh(ctx)
}

func (s *runtimeComposition) chatGPTModels(ctx context.Context) ([]modelconfig.SelectableModel, error) {
	return s.authorities.chatGPTAuth.ModelsWithCatalog(ctx, s.authorities.modelCatalog)
}
