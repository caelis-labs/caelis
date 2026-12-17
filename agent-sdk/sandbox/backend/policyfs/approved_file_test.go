package policyfs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/backend/fsboundary"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/backend/policy"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/host"
)

func approvedFiles(t *testing.T, cfg sandbox.Config, paths ...string) sandbox.FileSystem {
	t.Helper()
	base, err := host.New(host.Config{CWD: cfg.CWD})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = base.Close() })
	c := sandbox.Constraints{PathRules: []sandbox.PathRule{{Access: sandbox.PathAccessHidden, Path: filepath.Join(cfg.CWD, "hidden")}}}
	for _, path := range paths {
		target, err := fsboundary.ResolvePath(path)
		if err != nil {
			t.Fatal(err)
		}
		c.PathRules = append(c.PathRules, sandbox.PathRule{Access: sandbox.PathAccessWriteFile, Path: path, Physical: target})
	}
	p := policy.Default(cfg, c)
	return New(base.FileSystem(), func() policy.Policy { return p })
}

func requireFileDenial(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, sandbox.ErrFilePolicyDenied) || !errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "require_escalated") {
		t.Fatalf("want file policy denial without command hints, got %v", err)
	}
}

func TestFileApprovalsDoNotGrantRootsOrOverrideRestrictions(t *testing.T) {
	dir := t.TempDir()
	workspace := t.TempDir()
	cfg := sandbox.Config{CWD: workspace, WritableRoots: []string{workspace}, ReadOnlySubpaths: []string{filepath.Join(dir, "protected")}}
	first, second := filepath.Join(dir, "one"), filepath.Join(dir, "two")
	protected := filepath.Join(dir, "protected", "file")
	git := filepath.Join(workspace, ".git", "config")
	third := filepath.Join(dir, "third")
	hidden := filepath.Join(workspace, "hidden", "file")
	f := approvedFiles(t, cfg, first, second, protected, git, hidden)
	for _, path := range []string{protected, git, hidden, third, filepath.Join(first, "child"), filepath.Join(workspace, "local")} {
		requireFileDenial(t, f.WriteFile(path, []byte("no"), 0600))
	}
	_, err := f.ReadFile(hidden)
	requireFileDenial(t, err)
	mkdirer := f.(interface {
		MkdirAll(string, os.FileMode) error
	})
	requireFileDenial(t, mkdirer.MkdirAll(dir, 0700))
	if err := os.WriteFile(second, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{first, second} {
		if err := f.WriteFile(path, []byte("ok"), 0600); err != nil {
			t.Fatal(err)
		}
		if data, err := f.ReadFile(path); err != nil || string(data) != "ok" {
			t.Fatalf("read = %q, %v", data, err)
		}
	}
	cfg.ResourceLimits = &sandbox.ResourceLimits{ReadPaths: []string{workspace}, WritePaths: []string{workspace}}
	restricted := approvedFiles(t, cfg, first)
	_, err = restricted.ReadFile(first)
	requireFileDenial(t, err)
	requireFileDenial(t, restricted.WriteFile(first, nil, 0600))
	cfg.ResourceLimits = &sandbox.ResourceLimits{WritePaths: []string{dir}}
	limited := approvedFiles(t, cfg, first, protected)
	requireFileDenial(t, limited.WriteFile(protected, nil, 0600))
	requireFileDenial(t, limited.WriteFile(second, nil, 0600))
}

func TestFileApprovalRejectsRetargetedLink(t *testing.T) {
	for _, parent := range []bool{false, true} {
		name := "file"
		if parent {
			name = "parent"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			a, b := t.TempDir(), t.TempDir()
			for _, d := range []string{a, b} {
				if err := os.WriteFile(filepath.Join(d, "target"), []byte("original"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			link := filepath.Join(dir, "link")
			path := link
			from, to := filepath.Join(a, "target"), filepath.Join(b, "target")
			if parent {
				path = filepath.Join(link, "target")
				from, to = a, b
			}
			if err := os.Symlink(from, link); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}
			f := approvedFiles(t, sandbox.Config{CWD: dir, WritableRoots: []string{dir}}, path)
			if _, err := f.ReadFile(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(to, link); err != nil {
				t.Fatal(err)
			}
			_, err := f.Stat(path)
			requireFileDenial(t, err)
			_, err = f.ReadFile(path)
			requireFileDenial(t, err)
			requireFileDenial(t, f.WriteFile(path, []byte("changed"), 0600))
			for _, d := range []string{a, b} {
				if data, err := os.ReadFile(filepath.Join(d, "target")); err != nil || string(data) != "original" {
					t.Fatalf("retargeted write: %q, %v", data, err)
				}
			}
		})
	}
}

func TestFileApprovalPreservesProtectedPathInspectionError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix directory search permissions")
	}
	root := t.TempDir()
	blocked := filepath.Join(root, "unsearchable")
	if err := os.Mkdir(blocked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(blocked, 0700); err != nil {
			t.Error(err)
		}
	})
	metadata := filepath.Join(blocked, ".git")
	if _, err := os.Lstat(metadata); !errors.Is(err, os.ErrPermission) {
		t.Skip("process can search mode 000 directory")
	}
	target := filepath.Join(t.TempDir(), "target")
	f := approvedFiles(t, sandbox.Config{CWD: root, WritableRoots: []string{root}}, target)
	err := f.WriteFile(target, nil, 0600)
	var pe *os.PathError
	if !errors.As(err, &pe) || pe.Path != metadata || !errors.Is(err, os.ErrPermission) || errors.Is(err, sandbox.ErrFilePolicyDenied) || strings.Contains(err.Error(), "require_escalated") {
		t.Fatalf("expected underlying OS metadata error, got %v", err)
	}
}
