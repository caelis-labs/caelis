package configstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"

	controlagents "github.com/caelis-labs/caelis/control/agents"
	"github.com/caelis-labs/caelis/control/mcpconfig"
	"github.com/caelis-labs/caelis/control/modelcatalog"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/control/modelconfig/credentialstore"
	"github.com/caelis-labs/caelis/platform/filelock"
)

// Load reads the current AppConfig. A pre-v2 document is converted once when
// it contains settings that can be adopted safely. When none can be adopted,
// Load preserves the file and returns current defaults with any conservative
// execution settings required by malformed legacy fields.
func (s *Store) Load() (AppConfig, error) {
	return s.LoadContext(context.Background())
}

// LoadContext reads one complete AppConfig snapshot. Current-schema documents
// use the atomic replacement boundary directly and never wait for the writer
// lock. Legacy documents still enter the write transaction because loading
// them may migrate credentials and replace config.json.
func (s *Store) LoadContext(ctx context.Context) (AppConfig, error) {
	if s == nil {
		return AppConfig{SchemaVersion: SchemaVersionV2}, nil
	}
	data, version, err := s.readSource(ctx)
	if err != nil {
		return AppConfig{}, err
	}
	if version == SchemaVersionV2 {
		return decodeCurrentAppConfig(data, s.catalog)
	}
	// Re-read after locking. A competing process may already have migrated.
	doc, release, err := s.loadExclusive(ctx)
	if err != nil {
		return doc, err
	}
	return doc, release()
}

// readSource accepts missing files as empty current configurations. Only
// callers that hold the writer lock may act on pre-v2 bytes.
func (s *Store) readSource(ctx context.Context) ([]byte, int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	data, err := readAppConfigSnapshot(ctx, s.path)
	if os.IsNotExist(err) {
		return nil, SchemaVersionV2, nil
	}
	if err != nil {
		return nil, 0, err
	}
	version, err := appConfigSchemaVersion(data)
	if err != nil {
		return nil, 0, err
	}
	switch version {
	case 0, 1, SchemaVersionV2:
		return data, version, nil
	default:
		return nil, 0, fmt.Errorf("gatewayapp: unsupported AppConfig schema version %d", version)
	}
}

// loadExclusive protects both legacy migration and permission consumption.
// On success the caller owns release. No permission can outlive this lock.
func (s *Store) loadExclusive(ctx context.Context) (AppConfig, func() error, error) {
	if s == nil {
		return AppConfig{}, nil, errors.New("gatewayapp: app config store unavailable")
	}
	lock, err := filelock.Acquire(ctx, s.path+".lock")
	if err != nil {
		return AppConfig{}, nil, fmt.Errorf("gatewayapp: lock app config: %w", err)
	}
	var doc AppConfig
	var committed bool
	data, version, err := s.readSource(ctx)
	if err == nil {
		if version == SchemaVersionV2 {
			doc, err = decodeCurrentAppConfig(data, s.catalog)
		} else {
			doc, committed, err = s.migrateLocked(data, version)
		}
	}
	release := func() error {
		err := lock.Close()
		if committed {
			return MarkWriteCommitted(err)
		}
		return err
	}
	if err != nil {
		return doc, nil, errors.Join(err, release())
	}
	return doc, release, nil
}

func (s *Store) migrateLocked(data []byte, version int) (AppConfig, bool, error) {
	path := s.path
	s.migrationMu.Lock()
	defer s.migrationMu.Unlock()
	migrated, err := decodeLegacyAppConfig(data)
	if err != nil {
		return AppConfig{}, false, err
	}
	migrated.Report.FromSchema = version
	s.migration = cloneMigrationReport(migrated.Report)
	if !migrated.HasSafeContent {
		s.migration.SourcePreserved = true
		return migrated.Document, false, nil
	}
	if err := s.backupLegacy(data, version); err != nil {
		return AppConfig{}, false, err
	}
	rollback, err := applyLegacyCredentialWrites(filepath.Dir(path), migrated.CredentialWrites)
	if err != nil {
		return AppConfig{}, false, err
	}
	migrated.Document.ConfigurationRevision = 1
	if err := s.saveUnlocked(migrated.Document, data, true); err != nil {
		persistErr := fmt.Errorf("gatewayapp: persist migrated app config: %w", err)
		if WriteCommitted(err) {
			return migrated.Document, true, persistErr
		}
		return AppConfig{}, false, errors.Join(persistErr, rollback())
	}
	return migrated.Document, true, nil
}

func decodeCurrentAppConfig(data []byte, catalog *modelcatalog.Store) (AppConfig, error) {
	if data == nil {
		return AppConfig{SchemaVersion: SchemaVersionV2}, nil
	}
	var doc AppConfig
	if err := json.Unmarshal(data, &doc); err != nil {
		return AppConfig{}, fmt.Errorf("gatewayapp: decode app config: %w", err)
	}
	// Older v2 writers omitted the 4096 request budget. Pin it before a
	// newer offline catalog can increase the limit. Remove this adapter
	// when configurations from those writers are no longer supported.
	for i := range doc.Models.Configs {
		// A bare reference with no saved capability snapshot still requests
		// offline catalog defaults. The old writer materialized a window.
		cfg := doc.Models.Configs[i]
		if cfg.MaxOutputTok == 0 && (cfg.ContextWindowTokens > 0 || cfg.ReasoningMode != "") {
			doc.Models.Configs[i].MaxOutputTok = 4096
		}
	}
	discardRetiredCodex(&doc)
	if err := validateCurrentRecordIdentities(doc); err != nil {
		return AppConfig{}, err
	}
	// Only adopt a cached exact match on disk read. Runtime snapshot
	// normalization can also receive a live catalog and must never upgrade.
	for i, cfg := range doc.Models.Configs {
		if cfg.CatalogFallback != (modelconfig.CatalogFallback{}) {
			doc.Models.Configs[i] = restoreSavedModel(cfg, doc.Models.ProviderEndpoints, catalog, modelconfig.CompleteCatalogFallback)
		}
	}
	doc = NormalizeWithCatalog(doc, catalog)
	if err := validateForLoadWithCatalog(doc, catalog); err != nil {
		return AppConfig{}, err
	}
	return doc, nil
}

// Migration never replaces an existing credential. An identical source is
// already adopted, and a conflicting source aborts the whole conversion.
func applyLegacyCredentialWrites(root string, writes []legacyCredentialWrite) (func() error, error) {
	store, err := credentialstore.New(root)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	var created []string
	rollback := func() error {
		var errs []error
		for i := len(created) - 1; i >= 0; i-- {
			errs = append(errs, store.Delete(ctx, created[i]))
		}
		return errors.Join(errs...)
	}
	for _, write := range writes {
		previous, err := store.LookupSource(ctx, write.Ref)
		if err == nil {
			if previous == write.Source {
				continue
			}
			err = fmt.Errorf("gatewayapp: migrate provider credential %q: existing source conflicts with legacy config", write.Ref)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, errors.Join(err, rollback())
		}
		// Put can report a durability failure after replacement.
		created = append(created, write.Ref)
		if err := store.Put(ctx, write.Ref, write.Source.APIKey); err != nil {
			return nil, errors.Join(err, rollback())
		}
	}
	return rollback, nil
}

// CompareAndSave checks the loaded document revision under the writer lock.
// A fresh document can only create revision one. The returned document carries
// the committed revision even when subsequent durability checks fail.
func (s *Store) CompareAndSave(ctx context.Context, doc AppConfig) (saved AppConfig, returnErr error) {
	if s == nil {
		return AppConfig{}, errors.New("gatewayapp: app config store unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return AppConfig{}, err
	}
	path := s.path
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return AppConfig{}, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return AppConfig{}, err
	}
	lock, err := filelock.Acquire(ctx, path+".lock")
	if err != nil {
		return AppConfig{}, fmt.Errorf("gatewayapp: lock app config: %w", err)
	}
	committed := false
	defer func() {
		closeErr := lock.Close()
		if committed {
			closeErr = MarkWriteCommitted(closeErr)
		}
		returnErr = errors.Join(returnErr, closeErr)
		if committed && s.AfterSave != nil {
			s.AfterSave()
		}
	}()
	previous, version, err := s.readSource(ctx)
	if err != nil {
		return AppConfig{}, err
	}
	var current uint64
	if version == SchemaVersionV2 && previous != nil {
		var header struct {
			ConfigurationRevision uint64 `json:"configuration_revision"`
		}
		if err := json.Unmarshal(previous, &header); err != nil {
			return AppConfig{}, fmt.Errorf("gatewayapp: decode app config revision: %w", err)
		}
		current = header.ConfigurationRevision
	}
	if current != doc.ConfigurationRevision {
		return AppConfig{}, &ConfigurationRevisionConflict{Expected: doc.ConfigurationRevision, Actual: current}
	}
	if current == math.MaxUint64 {
		return AppConfig{}, errors.New("gatewayapp: configuration revision exhausted")
	}
	// Normalization discards empty roster entries. Explicit writes must
	// reject them instead of silently changing the requested catalog.
	if err := controlagents.ValidateConfiguration(doc.ExternalAgents); err != nil {
		return AppConfig{}, fmt.Errorf("gatewayapp: invalid external Agent configuration: %w", err)
	}
	doc.ConfigurationRevision = current + 1
	s.migrationMu.Lock()
	err = s.saveUnlocked(doc, previous, false)
	s.migrationMu.Unlock()
	if err != nil && !WriteCommitted(err) {
		return AppConfig{}, err
	}
	committed = true
	return doc, err
}

func (s *Store) saveUnlocked(doc AppConfig, previous []byte, migratingLegacy bool) error {
	path := s.path
	// In-memory callers may construct a fresh document without spelling the
	// current version. Any explicit version remains subject to validation.
	if doc.SchemaVersion == 0 {
		doc.SchemaVersion = SchemaVersionV2
	}
	if doc.SchemaVersion != SchemaVersionV2 {
		return fmt.Errorf("gatewayapp: unsupported AppConfig schema version %d", doc.SchemaVersion)
	}
	discardRetiredCodex(&doc)
	if err := validateCurrentRecordIdentities(doc); err != nil {
		return err
	}
	doc = NormalizeWithCatalog(doc, s.catalog)
	if err := validateForSave(previous, doc, s.catalog); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	data, err := encodeConfig(doc, previous, s.catalog)
	if err != nil {
		return fmt.Errorf("gatewayapp: encode app config: %w", err)
	}
	// Inspect the destination immediately before replacement. Migration has
	// already copied the original before credential writes. Recheck that
	// the backup still agrees, including after an interrupted migration.
	source, version, err := s.readSource(context.Background())
	if err != nil {
		return err
	}
	if version == SchemaVersionV2 {
		return atomicWriteFile(path, data, 0o600, s.WriteOps)
	}
	if err := s.backupLegacy(source, version); err != nil {
		return err
	}
	err = atomicWriteFile(path, data, 0o600, s.WriteOps)
	if err == nil || WriteCommitted(err) {
		s.migration.Migrated = migratingLegacy
		s.migration.ExplicitReplacement = !migratingLegacy
		s.migration.SourcePreserved = false
	}

	return err
}

// Unrelated Host writes may preserve an already-persisted malformed optional
// MCP entry. A new or changed MCP catalog must still pass strict validation.
func validateForSave(data []byte, doc AppConfig, catalog *modelcatalog.Store) error {
	if data == nil || mcpconfig.Validate(doc.MCPServers) == nil {
		return validateWithCatalog(doc, catalog)
	}
	previous, err := decodeCurrentAppConfig(data, catalog)
	if err != nil || !reflect.DeepEqual(previous.MCPServers, doc.MCPServers) {
		return validateWithCatalog(doc, catalog)
	}
	return validateForLoadWithCatalog(doc, catalog)
}

type legacyBackupWriteError struct {
	err error
}

func (e *legacyBackupWriteError) Error() string {
	if e == nil || e.err == nil {
		return "gatewayapp: backup legacy app config"
	}
	return "gatewayapp: backup legacy app config: " + e.err.Error()
}

// Is preserves sentinel inspection without exposing a backup's commit marker
// through errors.As. WriteCommitted must describe config.json, not its backup.
func (e *legacyBackupWriteError) Is(target error) bool {
	return e != nil && errors.Is(e.err, target)
}

// backupLegacy runs with the writer and migration locks held. Only an
// exact byte-for-byte copy can be reused after an interrupted conversion.
func (s *Store) backupLegacy(data []byte, version int) error {
	s.migration.FromSchema = version
	s.migration.SourcePreserved = true
	backupPath := s.path + ".v1.bak"
	info, err := os.Lstat(backupPath)
	switch {
	case os.IsNotExist(err):
		err = atomicWriteFile(backupPath, data, 0o600, s.backupWriteOps)
		if err == nil || WriteCommitted(err) {
			s.migration.BackupPath = backupPath
		}
	case err != nil:
		return &legacyBackupWriteError{err: err}
	case !info.Mode().IsRegular():
		return &legacyBackupWriteError{err: errors.New("existing backup is not a regular file")}
	default:
		existing, readErr := os.ReadFile(backupPath)
		if readErr != nil {
			return &legacyBackupWriteError{err: readErr}
		}
		if !bytes.Equal(existing, data) {
			return &legacyBackupWriteError{err: errors.New("existing backup conflicts with the legacy source")}
		}
		s.migration.BackupPath = backupPath
		err = os.Chmod(backupPath, 0o600)
	}
	if err != nil {
		return &legacyBackupWriteError{err: err}
	}
	return nil
}

func appConfigSchemaVersion(data []byte) (int, error) {
	var header struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return 0, fmt.Errorf("gatewayapp: decode app config schema version: %w", err)
	}
	return header.SchemaVersion, nil
}
