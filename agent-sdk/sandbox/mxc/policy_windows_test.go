//go:build windows

package mxc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
	for _, tc := range []struct{ limited, probe, wantVolume bool }{
		{wantVolume: true},
		{limited: true},
		{probe: true},
	} {
		cfg := sandbox.Config{CWD: work, WritableRoots: []string{work}}
		if tc.limited {
			cfg.ResourceLimits = &sandbox.ResourceLimits{WritePaths: []string{work}}
		}
		r := runtimeState{cfg: cfg}
		raw, err := r.request(t.Context(), sandbox.CommandRequest{}, tc.probe)
		if err != nil {
			t.Fatal(err)
		}
		var request struct{ Filesystem filesystemRequest }
		if err := json.Unmarshal(raw, &request); err != nil {
			t.Fatal(err)
		}
		fs := request.Filesystem
		if slices.ContainsFunc(fs.ReadOnly, func(root string) bool { return strings.EqualFold(volume, root) }) != tc.wantVolume {
			t.Fatalf("limited=%v probe=%v, volume %q, read-only grants %v", tc.limited, tc.probe, volume, fs.ReadOnly)
		}
		if slices.ContainsFunc(fs.ReadWrite, func(root string) bool { return strings.EqualFold(volume, root) }) {
			t.Fatalf("writable volume %q in %v", volume, fs.ReadWrite)
		}
	}
}

func TestRequestDeduplicatesReadOnlyPaths(t *testing.T) {
	root := t.TempDir()
	work, tools, config := filepath.Join(root, "work"), filepath.Join(root, "Tools"), filepath.Join(root, "config")
	for _, dir := range []string{work, tools, config} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r := runtimeState{
		cfg: sandbox.Config{CWD: work, ReadOnlySubpaths: []string{tools},
			ResourceLimits: &sandbox.ResourceLimits{WritePaths: []string{work}}},
		baseEnv: sandbox.NewEnvironmentSnapshot(nil, []string{"PATH=" + strings.ToUpper(tools), "XDG_CONFIG_HOME=" + config}),
	}
	for _, probe := range []bool{true, false} {
		payload, err := r.request(t.Context(), sandbox.CommandRequest{}, probe)
		if err != nil {
			t.Fatal(err)
		}
		var request struct{ Filesystem filesystemRequest }
		if err := json.Unmarshal(payload, &request); err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, path := range request.Filesystem.ReadOnly {
			if strings.EqualFold(path, tools) {
				count++
			}
		}
		if count != 1 || slices.Contains(request.Filesystem.ReadOnly, config) == probe {
			t.Fatalf("probe=%v, read grants = %v, want one declared tools entry and config only for commands", probe, request.Filesystem.ReadOnly)
		}
	}
}

func TestCommandReadGrantsBudgetAndNarrowShares(t *testing.T) {
	const slow, ready, missing, remote = `E:\`, `D:\`, `F:\`, `Z:\`
	const tool, config, explicit = `Z:\tools`, `\\fixture\share\config`, `\\fixture\share\explicit`
	const hidden = `\\fixture\share\private`
	blocked := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(blocked) })
	t.Cleanup(unblock)
	var slowChecks atomic.Int32
	oldVolumes, oldEnvironment := volumeReadProbes, environmentReadProbes
	volumeReadProbes = &readPathProbes{limit: driveLetters, resolve: func(path string) []string {
		switch path {
		case slow:
			slowChecks.Add(1)
			<-blocked
		case ready:
			return []string{path}
		}
		return nil
	}}
	environmentReadProbes = &readPathProbes{limit: 1, resolve: func(path string) []string {
		return []string{path}
	}}
	t.Cleanup(func() {
		volumeReadProbes, environmentReadProbes = oldVolumes, oldEnvironment
	})
	var fs filesystemRequest
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for range 2 {
			fs = filesystemRequest{ReadOnly: []string{explicit}, Denied: []string{hidden}}
			commandReadGrants(t.Context(), &fs, []string{slow, ready, missing, remote},
				[]string{tool, config, remote, `\\fixture\share`, filepath.Join(hidden, "child")})
		}
	}()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		unblock()
		<-finished
		t.Fatal("optional volume discovery blocked command preparation")
	}
	if got := slowChecks.Load(); got != 1 {
		t.Fatalf("slow volume probed %d times during two requests", got)
	}
	if want := []string{explicit, ready, tool, config}; !slices.Equal(fs.ReadOnly, want) {
		t.Fatalf("read grants = %v, want %v", fs.ReadOnly, want)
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
