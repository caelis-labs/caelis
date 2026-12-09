package gatewayapp_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/httpclient"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

func TestSessionCreationSharesWorkspaceAndConcurrentReceipts(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store, notebook, nextWorkspace := filepath.Join(root, "store"), filepath.Join(root, "Notebook 空 格"), filepath.Join(root, "next")
	for _, dir := range []string{notebook, nextWorkspace} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	provider := newRevisionProvider()
	host := startApplicationHTTPHostWithSavedModels(t, store, root, provider)
	defer func() { host.close(t) }()

	profile := sessionprofile.Profile{Version: "test/1", Model: "openai/gpt-5.4", ToolsVersion: "tools/1", Execution: "tools-only", ToolSets: []sessionprofile.ToolSet{}}
	notebookProfile := profile
	notebookProfile.Execution = "workspace-write"
	notebookProfile.Workspace.CWD = notebook
	type creation struct {
		request appserver.CreateSessionRequest
		cwd     string
		result  appserver.CommandResult
		state   appserver.SessionState
	}
	cases := []creation{
		{request: appserver.CreateSessionRequest{WriteBase: appserver.WriteBase{OperationID: "create-ordinary"}}, cwd: root},
		{request: appserver.CreateSessionRequest{WriteBase: appserver.WriteBase{OperationID: "create-profile"}, Profile: &profile}, cwd: root},
		{request: appserver.CreateSessionRequest{WriteBase: appserver.WriteBase{OperationID: "create-notebook"}, Profile: &notebookProfile}, cwd: notebook},
	}
	create := func(client *httpclient.Client, entry *creation) {
		t.Helper()
		entry.result, err = client.CreateSession(ctx, entry.request)
		if err != nil || entry.result.Outcome != appserver.OutcomeCommitted {
			t.Fatalf("create %s: %+v, %v", entry.request.OperationID, entry.result, err)
		}
		entry.state, err = client.InspectSession(ctx, appserver.StateRequest{SessionID: entry.result.SessionID})
		if err != nil || entry.state.CWD != entry.cwd || entry.state.Metadata["system_managed_agent"] != nil || entry.state.WorkspaceKey != entry.cwd {
			t.Fatalf("workspace or classification for %s: %+v, %v", entry.request.OperationID, entry.state, err)
		}
	}
	for i := range cases {
		create(host.host, &cases[i])
	}
	request := cases[1].request
	type reply struct {
		result appserver.CommandResult
		err    error
	}
	// Compete on a fresh operation so one caller executes the creation while all
	// the others read its original receipt.
	request.OperationID = "concurrent-profile"
	const retries = 12
	replies := make(chan reply, retries)
	for range retries {
		go func() {
			result, err := host.host.CreateSession(ctx, request)
			replies <- reply{result: result, err: err}
		}()
	}
	var concurrent appserver.CommandResult
	for i := range retries {
		got := <-replies
		if i == 0 {
			concurrent = got.result
		}
		if got.err != nil || got.result.Outcome != appserver.OutcomeCommitted || !reflect.DeepEqual(got.result, concurrent) {
			t.Errorf("concurrent reply: %+v, %v; want %+v", got.result, got.err, concurrent)
		}
	}
	changed := request
	changed.Title = "different create payload"
	if _, err := host.host.CreateSession(ctx, changed); errorcode.CodeOf(err) != errorcode.Conflict {
		t.Fatalf("changed create payload did not conflict: %v", err)
	}
	host.close(t)
	host = startApplicationHTTPHostWithSavedModels(t, store, nextWorkspace, provider)
	for _, entry := range cases {
		retried, err := host.host.CreateSession(ctx, entry.request)
		if err != nil || !reflect.DeepEqual(retried, entry.result) {
			t.Fatalf("restart retry %s: %+v, %v; want %+v", entry.request.OperationID, retried, err, entry.result)
		}
		read, err := host.host.InspectSession(ctx, appserver.StateRequest{SessionID: retried.SessionID})
		if err != nil || read.CWD != entry.state.CWD || read.WorkspaceKey != entry.state.WorkspaceKey ||
			!reflect.DeepEqual(read.Controller, entry.state.Controller) || !reflect.DeepEqual(read.Metadata, entry.state.Metadata) {
			t.Fatalf("restart changed %s: %+v, %v", entry.request.OperationID, read, err)
		}
		listed, err := host.host.ListSessions(ctx, appserver.ListSessionsRequest{CWD: entry.cwd})
		index := slices.IndexFunc(listed.Sessions, func(item session.SessionSummary) bool { return item.SessionID == retried.SessionID })
		if err != nil || index < 0 {
			t.Fatalf("workspace list omitted %s: %+v, %v", entry.request.OperationID, listed, err)
		}
		if listed.Sessions[index].Metadata["system_managed_agent"] != nil {
			t.Fatalf("workspace list exposed the activation marker for %s", entry.request.OperationID)
		}
	}
	if retried, err := host.host.CreateSession(ctx, request); err != nil || !reflect.DeepEqual(retried, concurrent) {
		t.Fatalf("concurrent receipt after restart: %+v, %v", retried, err)
	}
	if _, err := os.Stat(filepath.Join(store, "applications")); !os.IsNotExist(err) {
		t.Fatalf("new profiled Sessions touched the legacy workspace directory: %v", err)
	}
	if len(provider.snapshot()) != 0 {
		t.Fatal("creation or observation dispatched model work")
	}
}
