package main

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/control/appserver"
	"github.com/caelis-labs/caelis/control/appserver/httpclient"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

type matrixSession struct {
	Create  appserver.CommandResult
	State   appserver.SessionState
	Binding sessionprofile.Binding
}

func notebookRequest(root string, profile sessionprofile.Profile) appserver.CreateSessionRequest {
	profile.Execution = "workspace-write"
	profile.Workspace.CWD = matrixDirectory(filepath.Join(root, "Notebook 空 格"))
	return appserver.CreateSessionRequest{
		WriteBase: appserver.WriteBase{OperationID: "create-notebook"}, Profile: &profile, Title: "Notebook",
	}
}

func matrixDirectory(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	must(err)
	return resolved
}

func readMatrixSession(ctx context.Context, client *httpclient.Client, result appserver.CommandResult) matrixSession {
	state, err := client.InspectSession(ctx, appserver.StateRequest{SessionID: result.SessionID})
	must(err)
	binding, err := client.SessionProfile(ctx, result.SessionID)
	must(err)
	check(state.SessionID == result.SessionID && binding.SessionID == result.SessionID &&
		binding.CreationRevision != nil && *binding.CreationRevision == result.Revision, "creation evidence does not match Session")
	check(binding.CreationDigest != "" && binding.CreationDigest == state.Metadata["application_creation_digest"], "digest differs from native Session anchor")
	return matrixSession{Create: result, State: state, Binding: binding}
}

func verifyMatrixCreation(root string, profiled, notebook matrixSession) {
	check(notebook.State.CWD == matrixDirectory(filepath.Join(root, "Notebook 空 格")), "explicit Notebook was replaced")
	switch os.Getenv("MATRIX_WORKSPACE_POLICY") {
	case "current":
		check(profiled.State.CWD == matrixDirectory(filepath.Join(root, "workspace")), "omitted profile CWD did not select the ordinary workspace")
		check(profiled.State.Metadata["system_managed_agent"] == nil && notebook.State.Metadata["system_managed_agent"] == nil, "new root has a managed marker")
	case "legacy":
		check(profiled.State.CWD == matrixDirectory(filepath.Join(root, "store", "applications", profiled.State.SessionID)), "peer did not produce legacy CWD")
		check(profiled.State.Metadata["system_managed_agent"] == "application" && notebook.State.Metadata["system_managed_agent"] == "application", "peer did not produce legacy metadata")
	}
}

func verifyMatrixReopen(ctx context.Context, client *httpclient.Client, request appserver.CreateSessionRequest, original matrixSession) {
	// Retry exact original input before observing the result. For the legacy
	// Notebook fixture this reconciles an intent that has no final receipt.
	retry, err := client.CreateSession(ctx, request)
	must(err)
	check(reflect.DeepEqual(retry, original.Create), "restart retry changed original creation outcome")
	operation, err := client.Operation(ctx, request.OperationID)
	must(err)
	check(reflect.DeepEqual(operation, original.Create), "creation receipt differed from original")
	current := readMatrixSession(ctx, client, original.Create)
	check(reflect.DeepEqual(current.Binding, original.Binding), "immutable profile evidence changed")
	expectedMetadata := maps.Clone(original.State.Metadata)
	switch os.Getenv("MATRIX_WORKSPACE_POLICY") {
	case "current":
		delete(expectedMetadata, "system_managed_agent")
	case "legacy":
		expectedMetadata["system_managed_agent"] = "application"
	}
	check(current.State.CWD == original.State.CWD && current.State.WorkspaceKey == original.State.WorkspaceKey &&
		reflect.DeepEqual(current.State.Controller, original.State.Controller) &&
		reflect.DeepEqual(current.State.Metadata, expectedMetadata), "restart changed workspace, controller or metadata")
}

func verifyMatrixPresentation(ctx context.Context, client *httpclient.Client, original matrixSession) {
	presentation, err := client.PresentationSnapshot(ctx, appserver.PresentationRequest{SessionID: original.State.SessionID})
	must(err)
	check(presentation.Models != nil && presentation.Models.CurrentModelID == original.Binding.Profile.Model &&
		len(presentation.Models.AvailableModels) == 0 && len(presentation.ConfigOptions) == 0 &&
		presentation.Modes != nil && len(presentation.Modes.AvailableModes) == 0, "profiled Session advertised a Host-default mutation")
	listed, err := client.ListSessions(ctx, appserver.ListSessionsRequest{WorkspaceKey: original.State.WorkspaceKey, CWD: original.State.CWD})
	must(err)
	found := slices.ContainsFunc(listed.Sessions, func(summary session.SessionSummary) bool {
		return summary.SessionID == original.State.SessionID && summary.CWD == original.State.CWD
	})
	check(found, "profiled root missing from ordinary workspace listing")
}
