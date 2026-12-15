package sessionprofile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/sessionvisibility"
)

var mcpServerName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// ValidateProfile validates the executable fields of a current or stored profile.
// Legacy callback definitions are inert and retained as configuration evidence.
func ValidateProfile(p Profile) error {
	if !validID(p.Version) || !validID(p.Model) || !validID(p.ToolsVersion) {
		return fmt.Errorf("%w: explicit profile version, model and tools_version required", ErrInvalid)
	}
	if p.Execution != "tools-only" && p.Execution != "workspace-write" {
		return fmt.Errorf("%w: execution must be tools-only or workspace-write", ErrInvalid)
	}
	if err := p.validateToolSets(); err != nil {
		return err
	}
	if p.ExecutionConfig != nil && p.Execution != "workspace-write" {
		return fmt.Errorf("%w: execution_config requires native workspace-write execution", ErrInvalid)
	}
	if err := sandbox.ValidateExecutionConfig(p.ExecutionConfig); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if p.Inherit.CWDInstructions || p.Inherit.WorkspaceMemory {
		return fmt.Errorf("%w: workspace instructions and memory inheritance are unavailable", ErrUnsupported)
	}
	if p.Workspace.CWD != "" && (!filepath.IsAbs(p.Workspace.CWD) || strings.TrimSpace(p.Workspace.CWD) != p.Workspace.CWD) {
		return fmt.Errorf("%w: workspace cwd must be an absolute path", ErrInvalid)
	}
	if len(p.Workspace.Access) > 32 {
		return fmt.Errorf("%w: too many workspace access directories", ErrInvalid)
	}
	for _, access := range p.Workspace.Access {
		if !filepath.IsAbs(access.Path) || strings.TrimSpace(access.Path) != access.Path || (access.Mode != "read-only" && access.Mode != "read-write") {
			return fmt.Errorf("%w: workspace access requires an absolute path and read-only or read-write mode", ErrInvalid)
		}
	}
	switch p.Permissions.Mode {
	case "", "workspace-write":
	case "danger-full-access":
		if p.Execution != "workspace-write" {
			return fmt.Errorf("%w: full access requires native workspace-write execution", ErrUnsupported)
		}
	default:
		return fmt.Errorf("%w: unsupported application permission mode", ErrUnsupported)
	}
	if err := validateReviewer(p); err != nil {
		return err
	}
	if len(p.MCPServers) > 16 || len(p.Plugins) > 16 || len(p.SkillDirs)+len(p.SkillRoots) > 64 {
		return fmt.Errorf("%w: profile size limit", ErrInvalid)
	}
	if err := validatePlugins(p.Plugins); err != nil {
		return err
	}
	seenServers := map[string]bool{}
	for _, server := range p.MCPServers {
		if !mcpServerName.MatchString(server.Name) || seenServers[server.Name] {
			return fmt.Errorf("%w: duplicate or invalid MCP server name %q", ErrInvalid, server.Name)
		}
		seenServers[server.Name] = true
		if err := validateMCPSourceConsents(server); err != nil {
			return err
		}
		if len(server.Command) > 4096 || len(server.WorkDir) > 4096 || len(server.URL) > 8192 {
			return fmt.Errorf("%w: MCP launch or URL field is too long", ErrInvalid)
		}
		if len(server.Args) > 64 {
			return fmt.Errorf("%w: too many MCP arguments", ErrInvalid)
		}
		for _, arg := range server.Args {
			if len(arg) > 4096 {
				return fmt.Errorf("%w: MCP argument is too long", ErrInvalid)
			}
		}
		switch server.Transport {
		case "stdio":
			if strings.TrimSpace(server.Command) == "" || !filepath.IsAbs(server.WorkDir) || server.URL != "" {
				return fmt.Errorf("%w: stdio MCP requires command and absolute work_dir without url", ErrInvalid)
			}
		case "streamable_http", "sse":
			endpoint, err := url.Parse(server.URL)
			if err != nil || endpoint.Host == "" || endpoint.User != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || server.Command != "" || server.WorkDir != "" || len(server.Args) != 0 {
				return fmt.Errorf("%w: remote MCP requires an HTTP url without command fields", ErrInvalid)
			}
		default:
			return fmt.Errorf("%w: unsupported MCP transport", ErrUnsupported)
		}
	}
	for _, path := range append(append([]string(nil), p.SkillDirs...), p.SkillRoots...) {
		if !filepath.IsAbs(path) || strings.TrimSpace(path) != path || path == "" {
			return fmt.Errorf("%w: Skill directories and roots must be absolute paths", ErrInvalid)
		}
	}
	if p.Execution == "tools-only" && len(p.NativeTools) != 0 {
		return fmt.Errorf("%w: native tools require workspace-write execution", ErrInvalid)
	}
	knownNative := make(map[string]bool)
	for _, name := range NativeToolNames() {
		knownNative[name] = true
	}
	seenNative := make(map[string]bool, len(p.NativeTools))
	for _, name := range p.NativeTools {
		if !knownNative[name] || seenNative[name] {
			return fmt.Errorf("%w: unknown or duplicate native tool %q", ErrInvalid, name)
		}
		seenNative[name] = true
	}
	return nil
}

// ValidateNewProfile validates creation and rejects new callback catalogs.
func ValidateNewProfile(p Profile) error {
	if len(p.Tools) != 0 {
		return ErrCallbackRetired
	}
	return ValidateProfile(p)
}

// ValidateSource verifies Control-bound prompt provenance, not background grant
// liveness. Only AdmitBackgroundSource can attach an authorized background source.
func ValidateSource(source Source) error {
	if !validID(source.OperationID) {
		return fmt.Errorf("%w: source operation required", ErrInvalid)
	}
	switch source.Kind {
	case "user", "application_summary", "external_material":
		if source.GrantID != "" || source.AuthorizedSource != "" {
			return ErrInvalid
		}
	case "authorized_background":
		if !validID(source.GrantID) || !validID(source.AuthorizedSource) {
			return ErrInvalid
		}
	default:
		return fmt.Errorf("%w: unsupported input source", ErrUnsupported)
	}
	return nil
}

// PutBinding persists a Host-created Session binding. Every field, including the
// creation digest and complete profile, participates in immutable idempotency.
func (s *Store) PutBinding(ctx context.Context, b Binding) error {
	if !validID(b.SessionID) || !validID(b.CreationDigest) || b.Archived {
		return ErrInvalid
	}
	if b.Child != nil && (!validID(b.Child.RootSessionID) || !validID(b.Child.ParentSessionID) || b.Child.ParentSessionID == b.SessionID || ValidateSource(b.Child.Source) != nil) {
		return ErrInvalid
	}
	body, err := encode(b)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err = s.checkScope(ctx, b.Scope); err != nil {
		return err
	}
	var previous []byte
	err = s.db.QueryRowContext(ctx, `SELECT body FROM session_profiles WHERE session=?`, b.SessionID).Scan(&previous)
	if err == nil {
		// Compare the decoded immutable value, not historical encoder key
		// order or the current tool catalog's rules for new bindings.
		var old Binding
		if err = json.Unmarshal(previous, &old); err != nil {
			return err
		}
		canonical, err := encode(old)
		if err != nil {
			return err
		}
		if !bytes.Equal(canonical, body) {
			return ErrConflict
		}
		return nil
	}
	if !errors.Is(notFound(err), ErrNotFound) {
		return err
	}
	if err := ValidateNewProfile(b.Profile); err != nil {
		return err
	}
	config := Configuration{SessionID: b.SessionID, Revision: 1, Profile: b.Profile}
	configBody, err := encode(config)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `INSERT INTO session_profiles(session,principal,body) VALUES(?,?,?)`, b.SessionID, b.PrincipalID, body); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO session_configurations(session,revision,body) VALUES(?,?,?)`, b.SessionID, config.Revision, configBody); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) binding(ctx context.Context, scope Scope, id string) (Binding, error) {
	if err := s.checkScope(ctx, scope); err != nil {
		return Binding{}, err
	}
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT body FROM session_profiles WHERE session=? AND principal=? `, id, scope.PrincipalID).Scan(&raw)
	if err != nil {
		return Binding{}, notFound(err)
	}
	var b Binding
	if isNativeConfigurationBinding(raw) {
		return Binding{}, ErrNotFound
	}
	err = json.Unmarshal(raw, &b)
	return b, err
}

// GetBinding returns the immutable creation profile and ownership in the caller's
// exact connection scope. Configuration is the authoritative desired profile.
func (s *Store) GetBinding(ctx context.Context, scope Scope, id string) (Binding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.binding(ctx, scope, id)
}

// BindingForSession is a trusted Host lookup for authorizers and Runtime assembly.
// A public adapter must use GetBinding after authenticating its scope.
func (s *Store) BindingForSession(ctx context.Context, id string) (Binding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Binding{}, ErrClosed
	}
	var raw []byte
	if err := s.db.QueryRowContext(ctx, `SELECT body FROM session_profiles WHERE session=?`, id).Scan(&raw); err != nil {
		return Binding{}, notFound(err)
	}
	var b Binding
	if isNativeConfigurationBinding(raw) {
		return Binding{}, ErrNotFound
	}
	err := json.Unmarshal(raw, &b)
	return b, err
}

// BindingForActiveSession resolves assembly from the stored profile and checks
// its canonical Session owner. ErrNotFound selects Host defaults. An incomplete
// profile create must fail closed even if it never wrote a binding.
func (s *Store) BindingForActiveSession(ctx context.Context, active session.Session) (Binding, error) {
	digest, marked := active.Metadata[CreationDigestMetadataKey]
	binding, err := Binding{}, error(ErrNotFound)
	if s != nil {
		binding, err = s.BindingForSession(ctx, active.SessionID)
	}
	if errors.Is(err, ErrNotFound) && (marked || sessionvisibility.HasLegacyApplicationMarker(active.Metadata)) {
		return Binding{}, errorcode.New(errorcode.PermissionDenied, "control: Session is missing its execution profile binding")
	}
	if err != nil {
		return Binding{}, err
	}
	if binding.SessionID != active.SessionID || binding.PrincipalID != active.UserID || marked && digest != binding.CreationDigest {
		return Binding{}, errorcode.New(errorcode.PermissionDenied, "control: Session execution profile binding does not match its owner")
	}
	return binding, nil
}

// ListBindings returns creation profiles, not latest desired configurations, for
// bindings owned by this exact connection.
func (s *Store) ListBindings(ctx context.Context, scope Scope) ([]Binding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkScope(ctx, scope); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT body FROM session_profiles WHERE principal=?  ORDER BY session`, scope.PrincipalID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Binding{}
	for rows.Next() {
		var raw []byte
		var b Binding
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		if isNativeConfigurationBinding(raw) {
			continue
		}
		if err = json.Unmarshal(raw, &b); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// ArchiveBinding seals a binding after the Host proves the canonical close.
// This trusted completion does not require a live lease or grant new admission;
// the caller must retain the original operation's committed close receipt.
// Read-only history and resources remain available under the original scope.
func (s *Store) ArchiveBinding(ctx context.Context, scope Scope, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.binding(ctx, scope, id)
	if err != nil {
		return err
	}
	if b.Archived {
		return nil
	}
	b.Archived = true
	body, err := encode(b)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE session_profiles SET body=? WHERE session=? AND principal=?`, body, id, scope.PrincipalID)
	return err
}
