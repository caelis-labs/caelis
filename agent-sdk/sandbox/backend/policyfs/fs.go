package policyfs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/backend/fsboundary"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/backend/policy"
)

type rootOpener interface {
	OpenRoot(string) (*os.Root, error)
}

type policyFileSystem struct {
	base   sandbox.FileSystem
	policy func() policy.Policy
	native rootOpener
}

// New constrains file-tool filesystem access using the active sandbox policy.
func New(base sandbox.FileSystem, policyFn func() policy.Policy) sandbox.FileSystem {
	if base == nil || policyFn == nil {
		return base
	}
	f := &policyFileSystem{base: base, policy: policyFn}
	f.native, _ = base.(rootOpener)
	return f
}

func (f *policyFileSystem) Getwd() (string, error)       { return f.base.Getwd() }
func (f *policyFileSystem) UserHomeDir() (string, error) { return f.base.UserHomeDir() }
func (f *policyFileSystem) Open(path string) (*os.File, error) {
	p, err := f.readPolicy()
	if err != nil {
		return nil, err
	}
	path, target, err := f.resolveReadPath(path, p)
	if err != nil {
		return nil, err
	}
	if f.needsPhysicalHandle(p, path) {
		return f.openPhysicalFile(target)
	}
	file, err := f.base.Open(target)
	if err != nil || !p.restricted() {
		return file, err
	}
	// A raw directory handle would allow enumeration without the policy.
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, fmt.Errorf("%w: not a regular file", fs.ErrInvalid)
	}
	return file, nil
}

func (f *policyFileSystem) ReadDir(path string) ([]os.DirEntry, error) {
	p, err := f.readPolicy()
	if err != nil {
		return nil, err
	}
	return f.readDir(path, p)
}

func (f *policyFileSystem) Stat(path string) (os.FileInfo, error) {
	p, err := f.readPolicy()
	if err != nil {
		return nil, err
	}
	return f.stat(path, p)
}

func (f *policyFileSystem) stat(path string, p readPolicy) (os.FileInfo, error) {
	path, target, err := f.resolveReadPath(path, p)
	if err != nil {
		return nil, err
	}
	if !f.needsPhysicalHandle(p, path) {
		return f.base.Stat(target)
	}
	parent, name, err := f.openPhysicalParent(target)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	return physicalInfo(parent, name)
}

func (f *policyFileSystem) ReadFile(path string) ([]byte, error) {
	p, err := f.readPolicy()
	if err != nil {
		return nil, err
	}
	path, target, err := f.resolveReadPath(path, p)
	if err != nil {
		return nil, err
	}
	if !f.needsPhysicalHandle(p, path) {
		return f.base.ReadFile(target)
	}
	file, err := f.openPhysicalFile(target)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file)
}

func (f *policyFileSystem) Glob(pattern string) ([]string, error) {
	p, err := f.readPolicy()
	if err != nil {
		return nil, err
	}
	if !p.restricted() {
		return f.base.Glob(pattern)
	}
	if _, err := filepath.Match(pattern, ""); err != nil {
		return nil, err
	}
	matches, err := f.glob(pattern, p, 0)
	slices.Sort(matches)
	return matches, err
}

func (f *policyFileSystem) WalkDir(root string, fn fs.WalkDirFunc) error {
	p, err := f.readPolicy()
	if err != nil {
		return err
	}
	path, err := f.checkReadPath(root, p)
	if err != nil {
		return err
	}
	if p.ceiling != nil {
		walk := ceilingWalk{fsys: f, policy: p, dir: path}
		return fs.WalkDir(walk, ".", func(name string, entry fs.DirEntry, err error) error {
			return fn(walk.path(name), entry, err)
		})
	}
	if !p.restricted() {
		return f.base.WalkDir(path, fn)
	}
	return f.base.WalkDir(path, func(name string, entry fs.DirEntry, walkErr error) error {
		if _, err := f.checkReadPath(name, p); err != nil {
			if entry != nil && entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		return fn(name, entry, walkErr)
	})
}

func (f *policyFileSystem) WriteFile(path string, data []byte, perm os.FileMode) error {
	p := f.policy()
	approved := len(p.FileWrites) != 0
	if approved {
		target, err := approvedTarget(path, p.FileWrites)
		if err != nil {
			return err
		}
		path = target
	}
	if err := f.checkWritePath(path, p, approved); err != nil {
		return err
	}
	if approved && f.native != nil {
		return f.writePhysicalFile(path, data, perm)
	}
	return f.base.WriteFile(path, data, perm)
}

func (f *policyFileSystem) MkdirAll(path string, perm os.FileMode) error {
	p := f.policy()
	if len(p.FileWrites) != 0 {
		return permissionError("mkdir", "file approval does not grant directory creation")
	}
	if err := f.checkWritePath(path, p, false); err != nil {
		return err
	}
	mkdirer, ok := f.base.(interface {
		MkdirAll(string, os.FileMode) error
	})
	if !ok {
		return fmt.Errorf("sandbox filesystem does not support recursive directory creation")
	}
	return mkdirer.MkdirAll(path, perm)
}

func (f *policyFileSystem) checkWritePath(path string, p policy.Policy, approved bool) error {
	if p.ResourceLimits != nil {
		target := fsboundary.ResolveAbsPath(path, f.base)
		if target == "" || !fsboundary.IsWithinRoots(target, p.ResourceLimits.WritePaths, f.base) {
			return permissionError("write", "outside explicit writable roots")
		}
		if !approved {
			return nil
		}
	}
	switch p.Type {
	case policy.TypeDangerFull, policy.TypeExternal:
		return nil
	case policy.TypeReadOnly:
		return permissionError("write", "read-only sandbox policy")
	}
	targetPath := fsboundary.ResolveAbsPath(path, f.base)
	if targetPath == "" {
		return nil
	}
	if fsboundary.IsWithinRoots(targetPath, p.HiddenRoots, f.base) {
		return permissionError("write", "path is hidden by sandbox policy")
	}
	workDir, err := f.base.Getwd()
	if err != nil {
		return fmt.Errorf("get sandbox working directory: %w", err)
	}
	readOnlyPaths, err := policy.ReadOnlyPaths(p, workDir)
	if err != nil {
		return fmt.Errorf("check sandbox protected paths: %w", err)
	}
	if fsboundary.IsWithinReadOnlySubpaths(targetPath, readOnlyPaths, f.base) {
		return permissionError("write", "path is under read-only sandbox subpath")
	}
	// Only the ordinary root check can be satisfied by a file approval.
	if approved || fsboundary.IsWithinRoots(targetPath, p.WritableRoots, f.base) || fsboundary.IsWithinScratchRoots(targetPath, f.base) {
		return nil
	}
	return permissionError("write", "path is outside writable sandbox roots")
}

type readPolicy struct {
	ceiling []policy.ReadRoot
	hidden  []string
	files   map[string]string
}

func (f *policyFileSystem) needsPhysicalHandle(p readPolicy, path string) bool {
	return p.ceiling != nil || (p.files[path] != "" && f.native != nil)
}

func (p readPolicy) restricted() bool {
	return p.ceiling != nil || len(p.hidden) > 0 || len(p.files) > 0
}

func (f *policyFileSystem) readPolicy() (readPolicy, error) {
	p := f.policy()
	roots, err := p.ReadCeiling()
	if errors.Is(err, os.ErrPermission) {
		return readPolicy{}, fmt.Errorf("check sandbox read ceiling: %w", err)
	}
	if err != nil {
		return readPolicy{}, permissionError("read", "invalid read ceiling")
	}
	result := readPolicy{ceiling: roots, files: p.FileWrites}
	if p.Type != policy.TypeDangerFull && p.Type != policy.TypeExternal {
		result.hidden = p.HiddenRoots
	}
	return result, nil
}

func (f *policyFileSystem) checkReadPath(path string, p readPolicy) (string, error) {
	path, _, err := f.resolveReadPath(path, p)
	return path, err
}

func (f *policyFileSystem) resolveReadPath(path string, p readPolicy) (logical, physical string, err error) {
	if !p.restricted() {
		return path, path, nil
	}
	if path == "" {
		return "", "", permissionError("read", "missing path")
	}
	if !filepath.IsAbs(path) {
		wd, err := f.base.Getwd()
		if err != nil {
			return "", "", fmt.Errorf("get sandbox working directory: %w", err)
		}
		if !filepath.IsAbs(wd) || filepath.VolumeName(path) != "" || os.IsPathSeparator(path[0]) {
			return "", "", permissionError("read", "cannot resolve path against sandbox working directory")
		}
		path = filepath.Join(wd, path)
	}
	path = filepath.Clean(path)
	target := path
	if _, ok := p.files[path]; ok {
		target, err = approvedTarget(path, p.files)
		if err != nil {
			return "", "", err
		}
	} else if p.ceiling != nil {
		target, err = fsboundary.ResolvePath(path)
		if errors.Is(err, os.ErrPermission) {
			return "", "", err
		}
		if err != nil {
			return "", "", permissionError("read", "cannot resolve path against read ceiling")
		}
	}
	if p.ceiling != nil {
		allowed := false
		for _, root := range p.ceiling {
			if fsboundary.PathIsUnder(target, root.Physical) {
				allowed = true
				break
			}
		}
		if !allowed {
			return "", "", permissionError("read", "outside explicit read ceiling")
		}
	}
	if p.ceiling == nil && len(p.hidden) > 0 && fsboundary.IsWithinRoots(target, p.hidden, f.base) {
		return "", "", permissionError("read", "path is hidden by sandbox policy")
	}
	if p.ceiling != nil {
		for _, root := range p.hidden {
			root = fsboundary.ResolveAbsRoot(root, f.base)
			if fsboundary.PathIsUnder(path, root) || fsboundary.PathIsUnder(target, fsboundary.ResolvePathWithSymlinks(root)) {
				return "", "", permissionError("read", "path is hidden by sandbox policy")
			}
		}
	}
	return path, target, nil
}

func (f *policyFileSystem) readDir(path string, p readPolicy) ([]os.DirEntry, error) {
	path, target, err := f.resolveReadPath(path, p)
	if err != nil {
		return nil, err
	}
	if p.ceiling != nil {
		return f.readPhysicalDir(path, target, p)
	}
	entries, err := f.base.ReadDir(path)
	if len(entries) == 0 || !p.restricted() {
		return entries, err
	}
	visible := make([]os.DirEntry, 0, len(entries))
	for _, entry := range entries {
		if _, err := f.checkReadPath(filepath.Join(path, entry.Name()), p); err == nil {
			visible = append(visible, entry)
		}
	}
	return visible, err
}

// Policy failures may involve hidden host paths. Report the operation
// and rule, without disclosing the path or suggesting command escalation.
func permissionError(op, reason string) error {
	return fmt.Errorf("%w (%s: %s)", sandbox.ErrFilePolicyDenied, op, reason)
}

// glob expands each wildcard component through the same policy as ReadDir so
// a disallowed directory cannot be enumerated by a later component.
func (f *policyFileSystem) glob(pattern string, p readPolicy, depth int) ([]string, error) {
	// Match filepath.Glob's recursion limit for untrusted patterns.
	if depth >= 10000 {
		return nil, filepath.ErrBadPattern
	}
	if !globHasMeta(pattern) {
		if _, err := f.checkReadPath(pattern, p); err != nil {
			return nil, err
		}
		// As in filepath.Glob, an inaccessible entry is omitted.
		if _, err := f.stat(pattern, p); err == nil {
			return []string{pattern}, nil
		}
		return nil, nil
	}
	dir, file := filepath.Split(pattern)
	if dir == "" {
		dir = "."
	}
	dirs := []string{dir}
	if globHasMeta(dir) {
		var err error
		parent := strings.TrimRightFunc(dir, func(r rune) bool {
			return r <= 127 && os.IsPathSeparator(byte(r))
		})
		dirs, err = f.glob(parent, p, depth+1)
		if err != nil {
			return nil, err
		}
	} else if _, err := f.checkReadPath(dir, p); err != nil {
		return nil, err
	}
	var matches []string
	for _, dir := range dirs {
		entries, _ := f.readDir(dir, p)
		for _, entry := range entries {
			if matched, _ := filepath.Match(file, entry.Name()); matched {
				matches = append(matches, filepath.Join(dir, entry.Name()))
			}
		}
	}
	return matches, nil
}

func globHasMeta(path string) bool {
	magic := "*?["
	if filepath.Separator != '\\' {
		magic += `\`
	}
	return strings.ContainsAny(path[len(filepath.VolumeName(path)):], magic)
}
