package gatewayapp

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/internal/testenv/plugintest"
)

func newGatewayAppTestStack(t *testing.T, cfg Config) (*Stack, error) {
	t.Helper()
	// Tests using a full production Stack intentionally remain serial: each
	// Stack opens SQLite and durable stores whose fsync barriers contend under
	// top-level test parallelism.
	if strings.TrimSpace(cfg.Sandbox.RequestedType) == "" {
		cfg.Sandbox.RequestedType = "host"
	}
	if cfg.SkillDirs == nil {
		cfg.SkillDirs = []string{t.TempDir()}
	}
	model := cfg.Model
	cfg.Model = ModelConfig{}
	if model.HTTPClient != nil {
		cfg.ResolveProviderHTTPClient = func(context.Context, ModelConfig) (*http.Client, error) {
			return model.HTTPClient, nil
		}
	}
	stack, err := newTestLocalStack(cfg)
	if err == nil {
		// Release background workers and stores before this test's directories.
		t.Cleanup(func() { _ = stack.Close() })
	}
	if err != nil || !modelConfigSupplied(model) {
		return stack, err
	}
	if _, err := stack.connectTestModel(model); err != nil {
		_ = stack.Close()
		return nil, err
	}
	return stack, nil
}

func newTestLocalStack(cfg Config) (*Stack, error) {
	if cfg.BuiltinPackage == nil {
		cfg.BuiltinPackage = plugintest.EmptyPackage
	}
	if cfg.ModelCatalog == nil {
		cfg.ModelCatalog = modelcatalog.NewStore(modelcatalog.StoreOptions{DisableRemote: true})
	}
	return NewLocalStack(cfg)
}
