package gatewayapp

import (
	"context"
	"errors"
	"fmt"

	"github.com/caelis-labs/caelis/app/gatewayapp/internal/configstore"
)

type AppConfig = configstore.AppConfig
type SandboxConfig = configstore.SandboxConfig
type RuntimeConfig = configstore.RuntimeConfig
type persistedModelConfig = configstore.PersistedModelConfig
type PluginConfig = configstore.PluginConfig
type MarketplaceConfig = configstore.MarketplaceConfig

// LoadAppConfig reads the canonical Host configuration, migrating supported
// legacy settings through the same store used by a running Host.
func LoadAppConfig(root string) (AppConfig, error) {
	return configstore.New(root).Load()
}

// ConfigurationRevision returns the canonical persisted Host configuration
// revision. It reads the shared document instead of a process-local cache so
// status and later compare-and-save operations observe external writers.
func (s *runtimeComposition) ConfigurationRevision(ctx context.Context) (uint64, error) {
	if s == nil || s.authorities.store == nil {
		return 0, fmt.Errorf("gatewayapp: app config store unavailable")
	}
	doc, err := s.authorities.store.LoadContext(ctx)
	if err != nil {
		return 0, err
	}
	return doc.ConfigurationRevision, nil
}

// configurationMutation carries the canonical revision and warnings about
// durability or live observation. EffectStarted distinguishes model operations
// that can have external effects before the configuration is committed.
type configurationMutation struct {
	Revision      uint64
	Warning       error
	EffectStarted bool
}

// commitConfiguration writes the same revision the command validated. Once
// config.json has been replaced, CompareAndSave returns its assigned revision
// even if syncing the directory or releasing the lock failed. A later read
// may see a different writer and must never determine this command's receipt.
func (s *controlCommandBackend) commitConfiguration(ctx context.Context, doc AppConfig, subject string) (configurationMutation, error) {
	saved, err := s.composition.authorities.store.CompareAndSave(ctx, doc)
	if err != nil && !configstore.WriteCommitted(err) {
		return configurationMutation{Revision: configurationErrorRevision(err, saved.ConfigurationRevision)}, err
	}
	return configurationMutation{
		Revision: saved.ConfigurationRevision,
		Warning:  wrapOptionalError("gatewayapp: "+subject+" configuration durability warning", err),
	}, nil
}

func configurationErrorRevision(err error, fallback uint64) uint64 {
	var conflict *configstore.ConfigurationRevisionConflict
	if errors.As(err, &conflict) {
		return conflict.Actual
	}
	return fallback
}
