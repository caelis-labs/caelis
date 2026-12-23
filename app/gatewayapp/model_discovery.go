package gatewayapp

import (
	"context"
	"fmt"
	"time"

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
	if ok && template.AuthFlow == modelconfig.AuthFlowChatGPTOAuth {
		if s.composition == nil || s.composition.authorities.chatGPTAuth == nil {
			return nil, fmt.Errorf("ChatGPT authentication unavailable")
		}
		if err := s.composition.authorities.chatGPTAuth.EnsureAuthenticated(ctx, chatgptauth.LoginOptions{OpenBrowser: true, CallbackTimeout: 5 * time.Minute}); err != nil {
			return nil, err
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
	return s.authorities.chatGPTAuth.Models(ctx)
}
