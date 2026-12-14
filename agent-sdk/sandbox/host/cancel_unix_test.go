//go:build !windows

package host

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox/internal/processtest"
)

func TestHostCancelAfterRootExitDuringOutput(t *testing.T) {
	rt, err := New(Config{CWD: t.TempDir(), BaseEnv: []string{"PATH=/usr/bin:/bin"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Close() }()
	ready := make(chan string, 1)
	release := make(chan struct{})
	defer close(release)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	session, err := rt.Start(ctx, sandbox.CommandRequest{
		Command: `printf '%s\n' "$$"; exit 7`,
		OnOutput: func(c sandbox.OutputChunk) {
			if c.Stream == "stdout" {
				ready <- c.Text
				<-release
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var output string
	select {
	case output = <-ready:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	pid, err := strconv.Atoi(strings.TrimSpace(output))
	if err != nil {
		t.Fatal(err)
	}
	if err := processtest.WaitForExit(pid, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if status, err := session.Status(ctx); err != nil || !status.Running {
		t.Fatalf("output gate = %+v, %v", status, err)
	}
	if err := session.Terminate(ctx); err != nil {
		t.Fatal(err)
	}
	release <- struct{}{}
	status, err := session.Wait(ctx, 5*time.Second)
	result, resultErr := session.Result(ctx)
	if err != nil || status.Running || status.ExitCode != 7 || status.Outcome != "" || result.ExitCode != 7 || result.Stdout != output || !sandbox.IsCommandExit(resultErr) {
		t.Fatalf("late cancel: status=%+v err=%v result=%+v resultErr=%v", status, err, result, resultErr)
	}
}
