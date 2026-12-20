package presets

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/policy"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/backend/fsboundary"
)

func decideFilesystemWrite(input policy.ToolContext, def sandbox.Constraints) (policy.Decision, error) {
	paths, err := candidatePaths(input)
	if err != nil {
		return policyErrorOrDeny(err)
	}
	if err := ensurePathsOutsideDefaultHiddenRoots(paths, approvedOverrideRoots(input.Options), "write"); err != nil {
		return deny(err.Error()), nil
	}
	if err := ensureFilesystemWritePaths(paths, writableRoots(input.Options)); err == nil {
		return allow(def), nil
	}
	return askPathWriteApproval(input, def, paths)
}

func askPathWriteApproval(input policy.ToolContext, def sandbox.Constraints, paths []string) (policy.Decision, error) {
	reason := "write outside allowed roots requires approval"
	constraints, err := withPathWriteGrants(def, paths)
	if err != nil {
		return policy.Decision{}, err
	}
	decision, err := askApproval(reason, constraints, input, "edit", "path")
	if err != nil {
		return policy.Decision{}, err
	}
	if decision.Metadata == nil {
		decision.Metadata = map[string]any{}
	}
	decision.Metadata["approval_reason"] = reason
	decision.Metadata["risk_class"] = riskClassPathEscape
	return decision, nil
}

// Resolve before displaying the request. Re-resolving both sides of the
// comparison after approval would let a replaced symlink move the grant.
func withPathWriteGrants(base sandbox.Constraints, paths []string) (sandbox.Constraints, error) {
	out := sandbox.NormalizeConstraints(base)
	for _, path := range paths {
		physical, err := fsboundary.ResolvePath(path)
		if err != nil {
			return sandbox.Constraints{}, fmt.Errorf("resolve write target %s: %w", path, err)
		}
		out.PathRules = append(out.PathRules, sandbox.PathRule{
			Path: path, Physical: physical, Access: sandbox.PathAccessWriteFile,
		})
	}
	return out, nil
}

func ensureReadPathsOutsideDefaultHiddenRoots(input policy.ToolContext) error {
	if input.ReadPathArgument != "" {
		args, err := policy.CallArgs(input.Call)
		if err != nil {
			return err
		}
		paths := resolvePathsAgainstWorkspace(stringValues(args[input.ReadPathArgument]), input.Options.WorkspaceRoot)
		return ensurePathsOutsideDefaultHiddenRoots(paths, approvedOverrideRoots(input.Options), "read")
	}
	paths, err := candidatePaths(input)
	if err != nil {
		return err
	}
	return ensurePathsOutsideDefaultHiddenRoots(paths, approvedOverrideRoots(input.Options), "read")
}

func ensureFilesystemWritePaths(paths []string, roots []string) error {
	for _, one := range paths {
		if strings.TrimSpace(one) == "" {
			continue
		}
		// Use the same physical-path and scratch-root authority as policyfs.
		// A lexical /tmp prefix must not grant a symlink target elsewhere.
		if !fsboundary.IsWithinRoots(one, roots, nil) && !fsboundary.IsWithinScratchRoots(one, nil) {
			return fmt.Errorf("write target %q is outside allowed roots", one)
		}
	}
	return nil
}

func writableRoots(opts policy.ModeOptions) []string {
	roots := make([]string, 0, 1+len(opts.WritableRoots))
	roots = appendNonEmpty(roots, opts.TempRoot)
	roots = appendNonEmpty(roots, opts.WritableRoots...)
	return roots
}

func appendNonEmpty(dst []string, values ...string) []string {
	for _, one := range values {
		if trimmed := strings.TrimSpace(one); trimmed != "" {
			dst = append(dst, filepath.Clean(trimmed))
		}
	}
	return dst
}

func approvedOverrideRoots(opts policy.ModeOptions) []string {
	roots := make([]string, 0, len(opts.ExtraReadRoots)+len(opts.WritableRoots))
	roots = appendNonEmpty(roots, opts.WritableRoots...)
	roots = appendNonEmpty(roots, opts.ExtraReadRoots...)
	return roots
}

func ensurePathsOutsideDefaultHiddenRoots(paths []string, approvedRoots []string, action string) error {
	for _, one := range paths {
		target := fsboundary.ResolvePathWithSymlinks(normalizeTarget(one))
		if target == "" {
			continue
		}
		if fsboundary.IsWithinRoots(target, approvedRoots, nil) {
			continue
		}
		if fsboundary.IsWithinRoots(target, defaultHiddenUserRoots(), nil) {
			return fmt.Errorf("%s target %q is under a sensitive user configuration path and is blocked", action, one)
		}
	}
	return nil
}

func defaultHiddenUserRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return nil
	}
	return []string{
		filepath.Join(home, ".ssh"),
		filepath.Join(home, ".gnupg"),
		filepath.Join(home, ".aws"),
		filepath.Join(home, ".kube"),
		filepath.Join(home, ".docker"),
		filepath.Join(home, ".netrc"),
		filepath.Join(home, ".npmrc"),
		filepath.Join(home, ".config", "gh"),
		filepath.Join(home, ".config", "gcloud"),
	}
}

func withinAnyRoot(target string, roots []string) bool {
	target = normalizeTarget(target)
	if target == "" {
		return true
	}
	for _, root := range roots {
		root = normalizeTarget(root)
		if root == "" {
			continue
		}
		if target == root || strings.HasPrefix(target, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func normalizeTarget(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if !filepath.IsAbs(value) {
		value = filepath.Join(string(filepath.Separator), value)
	}
	return filepath.Clean(value)
}

func candidatePaths(input policy.ToolContext) ([]string, error) {
	args, err := policy.CallArgs(input.Call)
	if err != nil {
		return nil, err
	}
	switch policyClass(input) {
	case builtinPolicyReadPath, builtinPolicyWritePath:
		return resolvePathsAgainstWorkspace(stringValues(args["path"]), input.Options.WorkspaceRoot), nil
	case builtinPolicySearchPath:
		if roots := resolvePathsAgainstWorkspace(stringValues(args["path"]), input.Options.WorkspaceRoot); len(roots) > 0 {
			return roots, nil
		}
		return resolvePathsAgainstWorkspace([]string{"."}, input.Options.WorkspaceRoot), nil
	case builtinPolicyGlobPath:
		if roots := resolvePathsAgainstWorkspace(stringValues(args["path"]), input.Options.WorkspaceRoot); len(roots) > 0 {
			return roots, nil
		}
		return globRoots(stringValues(args["pattern"]), input.Options.WorkspaceRoot), nil
	default:
		return nil, nil
	}
}

func resolvePathsAgainstWorkspace(paths []string, workspaceRoot string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		if resolved := resolvePolicyPath(path, workspaceRoot); resolved != "" {
			out = append(out, resolved)
		}
	}
	return out
}

func resolvePolicyPath(value string, workspaceRoot string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if strings.HasPrefix(value, "~/") {
		if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
			value = filepath.Join(home, value[2:])
		}
	}
	if filepath.IsAbs(value) {
		return filepath.Clean(value)
	}
	base := strings.TrimSpace(workspaceRoot)
	if base == "" {
		base = string(filepath.Separator)
	}
	return filepath.Clean(filepath.Join(base, value))
}

func globRoots(patterns []string, workspaceRoot string) []string {
	if len(patterns) == 0 {
		return nil
	}
	out := make([]string, 0, len(patterns))
	for _, pattern := range patterns {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		pattern = resolvePolicyPath(pattern, workspaceRoot)
		root := pattern
		for i, r := range pattern {
			if r == '*' || r == '?' || r == '[' {
				root = pattern[:i]
				break
			}
		}
		root = strings.TrimRight(root, string(filepath.Separator))
		if root == "" {
			root = string(filepath.Separator)
		}
		out = append(out, root)
	}
	return out
}

func stringValues(value any) []string {
	switch typed := value.(type) {
	case string:
		if trimmed := strings.TrimSpace(typed); trimmed != "" {
			return []string{trimmed}
		}
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			out = append(out, stringValues(item)...)
		}
		return out
	case []string:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	}
	return nil
}
