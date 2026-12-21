//go:build windows

package mxc

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/backend/fsboundary"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/backend/policy"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/executil"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/winproc"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/winps"
	"golang.org/x/sys/windows"
)

type filesystemRequest struct {
	ReadWrite []string `json:"readwritePaths,omitempty"`
	ReadOnly  []string `json:"readonlyPaths,omitempty"`
	Denied    []string `json:"deniedPaths,omitempty"`
}

func (r *runtimeState) filesystemPolicy(dir string, constraints sandbox.Constraints) (policy.Policy, error) {
	constraints = sandbox.NormalizeConstraints(constraints)
	if sandbox.ConstraintsRequestExplicitHost(constraints) {
		return policy.Policy{}, fmt.Errorf("MXC cannot grant Host execution")
	}
	p := policy.Default(r.cfg, constraints)
	if r.cfg.ResourceLimits != nil {
		p.GitProtectionRoots = append([]string(nil), p.WritableRoots...)
		p.ReadOnlySubpaths = append(slices.Clone(p.ReadOnlySubpaths), ".git")
	}
	for i, path := range p.WritableRoots {
		base := r.cfg.CWD
		for _, override := range p.WriteOverrides {
			if override == path {
				base = dir
				break
			}
		}
		p.WritableRoots[i] = policy.ResolveSandboxPath(base, path)
	}
	for i, path := range p.HiddenRoots {
		p.HiddenRoots[i] = policy.ResolveSandboxPath(dir, path)
	}
	for i, path := range p.WriteOverrides {
		p.WriteOverrides[i] = policy.ResolveSandboxPath(dir, path)
	}
	privatePaths := pathVariants(r.private, r.cfg.HostAuthorityDir)
	storePaths := pathVariants(r.cfg.StateDir)
	for _, root := range pathVariants(p.WritableRoots...) {
		if filepath.Dir(root) == root {
			return policy.Policy{}, fmt.Errorf("MXC requires writable directories below the volume root")
		}
		for _, path := range privatePaths {
			if within(root, path) || within(path, root) {
				return policy.Policy{}, fmt.Errorf("MXC workspace overlaps Host state")
			}
		}
		for _, store := range storePaths {
			if within(root, store) {
				return policy.Policy{}, fmt.Errorf("MXC workspace overlaps the Host Store")
			}
			if within(store, root) {
				return policy.Policy{}, errorcode.New(errorcode.Unavailable, "MXC cannot bind a workspace inside the protected Host Store")
			}
		}
	}
	p.HiddenRoots = append(p.HiddenRoots, privatePaths...)
	p.HiddenRoots = append(p.HiddenRoots, storePaths...)
	return p, nil
}

func (r *runtimeState) filesystemPlan(dir string, constraints sandbox.Constraints, workspaceProbe bool) (policy.Policy, error) {
	p, err := r.filesystemPolicy(dir, constraints)
	if err != nil {
		return policy.Policy{}, err
	}
	// The fixed probe applies declared paths without discovering Git storage.
	if workspaceProbe {
		p.GitProtectionRoots = nil
	}
	readonly, err := policy.ReadOnlyPaths(p, r.cfg.CWD)
	if err != nil {
		return policy.Policy{}, err
	}
	// The fixed workspace probe only starts and exits a process. File operations
	// and user commands resolve supplemental aliases when applying their policy.
	if !workspaceProbe {
		aliases, err := protectedAliases(readonly, append(slices.Clone(p.WritableRoots), r.temporary))
		if err != nil {
			r.aliasWarning.Do(func() {
				slog.Warn("MXC supplemental read-only alias coverage is incomplete", "reason", err)
			})
		}
		readonly = append(readonly, aliases...)
	}
	p.ReadOnlySubpaths = pathVariants(readonly...)
	p.GitProtectionRoots = nil // The same concrete paths feed both execution and file tools.
	return p, nil
}

func (r *runtimeState) request(ctx context.Context, req sandbox.CommandRequest, workspaceProbe bool) ([]byte, error) {
	dir := sandbox.CommandDirectory(r.cfg.CWD, req.Dir)
	p, err := r.filesystemPlan(dir, req.Constraints, workspaceProbe)
	if err != nil {
		return nil, err
	}
	fs := r.filesystemRequest(dir, p)
	if err := fs.validateCommandWorkDir(dir); err != nil {
		return nil, err
	}
	system, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return nil, err
	}
	var shell string
	var args []string
	if workspaceProbe {
		shell = filepath.Join(system, "System32", "cmd.exe")
		args = []string{"/d", "/c", "exit", "0"}
	} else {
		shell, err = winps.ProcessContainerExecutable(append([]string{r.cfg.CWD, dir}, fs.ReadWrite...)...)
		if err != nil {
			return nil, err
		}
		args = winps.Args(req.Command, winps.Options{TTY: req.TTY, Interactive: len(req.Stdin) != 0})
	}
	fs.ReadOnly = outsideDenied(pathVariants(append(fs.ReadOnly, system, filepath.Dir(shell))...), fs.Denied)
	if !workspaceProbe {
		inherited := r.baseEnv.ForCommand(sandbox.CommandRequest{})
		hostPath, _ := envValue(inherited, "PATH")
		configDir, _ := envValue(inherited, "XDG_CONFIG_HOME")
		var volumeRoots []string
		if p.Type == policy.TypeWorkspaceWrite && p.ResourceLimits == nil {
			volumeRoots = logicalDriveRoots()
		}
		commandReadGrants(ctx, &fs, volumeRoots, append([]string{configDir}, filepath.SplitList(hostPath)...))
	}
	encoded, err := winproc.CommandLine(shell, args)
	if err != nil {
		return nil, err
	}
	local, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil {
		return nil, err
	}
	settings := map[string]string{"LOCALAPPDATA": local, "SystemDrive": filepath.VolumeName(system)}
	commandEnv := sandbox.NewEnvironmentSnapshot(nil, r.baseEnv.ForCommand(req)).Build(nil, settings)
	access, loopback := "deny", "deny"
	if p.NetworkAccess {
		access = "allow"
		if r.hostLoopback {
			loopback = "allow"
		}
	}
	container := map[string]any{"ui": map[string]string{"isolation": "desktop"}, "capabilities": []string{"registryRead"}}
	if r.enumerate {
		covered := append(append([]string{}, fs.ReadWrite...), fs.ReadOnly...)
		covered = append(covered, fs.Denied...)
		if paths := workspaceAncestors(fs.ReadWrite, covered); len(paths) != 0 {
			container["filesystem"] = map[string][]string{"enumeratePaths": paths}
		}
	}
	return json.Marshal(map[string]any{
		"version": "1.0.0", "containment": "processcontainer",
		"process":    map[string]any{"commandLine": windows.UTF16ToString(encoded), "cwd": dir, "env": commandEnv},
		"filesystem": fs,
		"network": map[string]any{
			"egress":  map[string]string{"default": access},
			"ingress": map[string]string{"default": access, "hostLoopback": loopback},
		},
		"ui":               map[string]any{"disable": false, "clipboard": "none", "injection": false},
		"processContainer": container,
	})
}

func (fs filesystemRequest) validateCommandWorkDir(dir string) error {
	// Leave denied working directories to native enforcement. Resolve missing
	// suffixes too so the check also respects protection behind a junction.
	denied := func(path string) bool {
		return slices.ContainsFunc(fs.Denied, func(root string) bool { return within(root, path) })
	}
	if denied(dir) || (len(fs.Denied) != 0 && denied(fsboundary.ResolvePathWithSymlinks(dir))) {
		return nil
	}
	return executil.ValidateCommandWorkDir(dir)
}

func workspaceAncestors(writable, covered []string) []string {
	var paths []string
	// PowerShell checks parent directories during operations such as Move-Item.
	// Give those lookups directory metadata without granting reads of file contents.
	for _, root := range writable {
		for dir := root; filepath.Dir(dir) != dir; {
			dir = filepath.Dir(dir)
			explicit := false
			for _, path := range covered {
				explicit = explicit || within(path, dir)
			}
			if !explicit {
				paths = append(paths, dir)
			}
		}
	}
	return pathVariants(paths...)
}

func (r *runtimeState) filesystemRequest(dir string, p policy.Policy) filesystemRequest {
	readonly := append([]string(nil), p.ReadOnlySubpaths...)
	// Native ProcessContainer resolves path aliases and applies specific read-only
	// metadata rules inside broader write grants. NTFS hardlinks retain their
	// own path permissions, so this does not assert an object-wide write ban.
	fs := filesystemRequest{Denied: pathVariants(p.HiddenRoots...)}
	fs.ReadWrite = outsideDenied(pathVariants(append(slices.Clone(p.WritableRoots), r.temporary)...), fs.Denied)
	for _, path := range pathVariants(r.cfg.CWD, dir) {
		covered := false
		for _, root := range fs.ReadWrite {
			covered = covered || within(root, path)
		}
		if !covered {
			readonly = append(readonly, path)
		}
	}
	fs.ReadOnly = outsideDenied(pathVariants(readonly...), fs.Denied)
	return fs
}

// MXC allows a more specific grant to override an ancestor. Hidden roots
// remain dominant in the SDK policy regardless of specificity.
func outsideDenied(paths, denied []string) []string {
	return slices.DeleteFunc(paths, func(path string) bool {
		return slices.ContainsFunc(denied, func(root string) bool { return within(root, path) })
	})
}

func bootstrapEnvironment(payload string) []string {
	count := (len(payload) + payloadChunk - 1) / payloadChunk
	env := []string{payloadPrefix + "COUNT=" + strconv.Itoa(count)}
	for _, key := range []string{"SystemDrive", "SystemRoot", "LOCALAPPDATA"} {
		env = append(env, key+"="+os.Getenv(key))
	}
	for i := range count {
		offset := i * payloadChunk
		env = append(env, payloadPrefix+strconv.Itoa(i)+"="+payload[offset:min(offset+payloadChunk, len(payload))])
	}
	return env
}

func pathVariants(paths ...string) []string {
	seen := make(map[string]bool)
	var result []string
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			continue
		}
		for _, variant := range policy.SandboxPathVariants(path) {
			key := strings.ToLower(variant)
			if !seen[key] {
				result = append(result, variant)
				seen[key] = true
			}
		}
	}
	return result
}

func within(root, path string) bool {
	// Treat case variants conservatively when comparing Windows policy paths.
	rel, err := filepath.Rel(strings.ToLower(filepath.Clean(root)), strings.ToLower(filepath.Clean(path)))
	return err == nil && filepath.IsLocal(rel)
}

func readGrantOverlaps(path string, writable, denied []string) bool {
	for _, root := range writable {
		if within(root, path) || within(path, root) {
			return true
		}
	}
	for _, root := range denied {
		if within(root, path) || within(path, root) {
			return true
		}
	}
	return false
}

func envValue(env []string, key string) (string, bool) {
	for _, entry := range env {
		name, val, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(name, key) {
			return val, true
		}
	}
	return "", false
}

func hiddenConsole() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
}
