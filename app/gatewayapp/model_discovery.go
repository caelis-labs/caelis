package gatewayapp

import (
	"context"
	"errors"

	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelconfig/chatgptauth"
	"github.com/caelis-labs/caelis/internal/version"
)

// ConnectionModels reads the same endpoint-scoped catalog used by connection
// assembly. Retained credentials are resolved privately and never returned to
// a presentation client or saved as new connection input.
func (s ModelService) ConnectionModels(ctx context.Context, req modelconfig.ConnectRequest) ([]modelconfig.SelectableModel, error) {
	req.ClientVersion = version.String()
	template, ok := modelconfig.LookupProvider(req.Provider)
	if ok && template.AuthFlow == modelconfig.AuthFlowChatGPTOAuth && s.composition != nil {
		manager := s.composition.authorities.chatGPTAuth
		if manager != nil && manager.HasCredentials(ctx) {
			models, err := s.composition.chatGPTModels(ctx)
			if !errors.Is(err, chatgptauth.ErrReauthenticationRequired) && !errors.Is(err, chatgptauth.ErrNoCredentials) {
				return models, err
			}
		}
		// A configured model can outlive its grant. Keep it selectable so a
		// signed-out user can authorize even when every suggestion is configured.
		models, err := modelconfig.SelectableModels(ctx, req)
		for i := range models {
			models[i].RequiresSignIn = true
		}
		return models, err
	}
	if !ok || template.Provider != "magpie" || req.APIKey != "" || s.composition == nil {
		return modelconfig.SelectableModels(ctx, req)
	}
	doc, err := s.composition.authorities.store.LoadContext(ctx)
	if err != nil {
		return nil, err
	}
	lookup, err := newModelLookupFromDocument(doc, 0)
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

func (s *runtimeComposition) chatGPTModels(ctx context.Context) ([]modelconfig.SelectableModel, error) {
	client, err := s.authorities.chatGPTAuth.AuthenticatedClient(nil)
	if err != nil {
		return nil, err
	}
	return modelconfig.ChatGPTModels(ctx, client)
}
