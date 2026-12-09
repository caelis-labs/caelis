//go:build windows

package mxc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/backend/policy"
)

func TestWindowsPolicyPathBoundaries(t *testing.T) {
	for _, tc := range []struct {
		root, path string
		want       bool
	}{
		{`C:\Host\State`, `c:\HOST\STATE`, true},
		{`C:\Host\State`, `c:\HOST\STATE\Sessions\Job`, true},
		{`C:\Host\State`, `c:\HOST\STATE-other\Job`, false},
		{`C:\Host\State`, `c:\HOST\STATE\..\Job`, false},
		{`C:\Host\State`, `D:\Host\State\Job`, false},
		{`\\server\Share\State`, `\\SERVER\SHARE\STATE\Job`, true},
		{`\\server\Share\State`, `\\SERVER\SHARE2\STATE\Job`, false},
	} {
		if got := within(tc.root, tc.path); got != tc.want {
			t.Errorf("within(%q, %q) = %v, want %v", tc.root, tc.path, got, tc.want)
		}
	}
	if !readGrantOverlaps(`c:\host\STATE\tools`, nil, []string{`C:\HOST\State`}) {
		t.Fatal("read grant overlaps a differently cased denied root")
	}
}

func TestWorkspaceInDifferentlyCasedStoreReturnsUnavailable(t *testing.T) {
	store := filepath.Join(t.TempDir(), "HostStore")
	work := filepath.Join(store, "Workspace")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	r := runtimeState{cfg: sandbox.Config{CWD: work, StateDir: strings.ToUpper(store), WritableRoots: []string{work}}}
	if _, err := r.filesystemPlan(work, sandbox.Constraints{}, false); !errorcode.Is(err, errorcode.Unavailable) {
		t.Fatalf("Store workspace policy error = %v, want unavailable", err)
	}
}

func TestRequestLocalReadVolumes(t *testing.T) {
	work := t.TempDir()
	volume := filepath.VolumeName(work) + `\`
	for _, limited := range []bool{false, true} {
		cfg := sandbox.Config{CWD: work, WritableRoots: []string{work}}
		if limited {
			cfg.ResourceLimits = &sandbox.ResourceLimits{WritePaths: []string{work}}
		}
		r := runtimeState{cfg: cfg}
		raw, err := r.request(sandbox.CommandRequest{}, true)
		if err != nil {
			t.Fatal(err)
		}
		var request struct{ Filesystem filesystemRequest }
		if err := json.Unmarshal(raw, &request); err != nil {
			t.Fatal(err)
		}
		fs := request.Filesystem
		if slices.ContainsFunc(fs.ReadOnly, func(root string) bool { return strings.EqualFold(volume, root) }) == limited {
			t.Fatalf("limited=%v, volume %q, read-only grants %v", limited, volume, fs.ReadOnly)
		}
		if slices.ContainsFunc(fs.ReadWrite, func(root string) bool { return strings.EqualFold(volume, root) }) {
			t.Fatalf("writable volume %q in %v", volume, fs.ReadWrite)
		}
	}
}

func TestRequestDeduplicatesReadOnlyPaths(t *testing.T) {
	root := t.TempDir()
	work, tools := filepath.Join(root, "work"), filepath.Join(root, "Tools")
	for _, dir := range []string{work, tools} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r := runtimeState{
		cfg:     sandbox.Config{CWD: work, WritableRoots: []string{work}, ReadOnlySubpaths: []string{tools}},
		baseEnv: sandbox.NewEnvironmentSnapshot(nil, []string{"PATH=" + strings.ToUpper(tools), "XDG_CONFIG_HOME=" + tools}),
	}
	payload, err := r.request(sandbox.CommandRequest{}, true)
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		Filesystem filesystemRequest
	}
	if err := json.Unmarshal(payload, &request); err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, path := range request.Filesystem.ReadOnly {
		if strings.EqualFold(path, tools) {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("read-only tools directory appeared %d times in %v", count, request.Filesystem.ReadOnly)
	}
}

// Assert the policy projection itself rather than attempting a command against a
// protected path.
func TestFileSystemRequestDoesNotOverrideHiddenRoots(t *testing.T) {
	root := t.TempDir()
	hidden := filepath.Join(root, "private")
	child := filepath.Join(hidden, "fixture")
	sibling := filepath.Join(root, "public")
	r := runtimeState{cfg: sandbox.Config{CWD: root}}
	fs := r.filesystemRequest(root, policy.Policy{
		WritableRoots:    []string{root, child, sibling},
		HiddenRoots:      []string{hidden},
		ReadOnlySubpaths: []string{filepath.Join(child, "report")},
	})
	for _, grant := range append(append([]string(nil), fs.ReadWrite...), fs.ReadOnly...) {
		if within(hidden, grant) {
			t.Fatalf("allow rule overlaps a hidden subtree: %q", grant)
		}
	}
	if len(fs.ReadWrite) < 2 || len(fs.Denied) == 0 {
		t.Fatalf("policy lost ordinary access or its deny rule: %+v", fs)
	}
}
