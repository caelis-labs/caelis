package gatewayapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/caelis-labs/caelis/agent-sdk/tool"
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

// applicationResourceStore is the narrow Host-private boundary between native
// execution files and the immutable, session-owned resource store.
type applicationResourceStore interface {
	CreateResource(context.Context, sessionprofile.Scope, string, string, string, string, []byte) (sessionprofile.Resource, error)
	ReadResource(context.Context, sessionprofile.Scope, string, string) (sessionprofile.Resource, []byte, error)
}

// newApplicationResourceTools admits bytes only from the bound Store or from an
// already isolated execution workspace. The caller adds these tools only to a
// workspace-write application profile, whose workspace has a native sandbox.
func newApplicationResourceTools(store applicationResourceStore, binding sessionprofile.Binding, workspace string) []tool.Tool {
	bridge := applicationResourceBridge{store: store, binding: binding, workspace: workspace}
	resource := tool.NamedTool{Def: tool.Definition{
		Name: "ReadResource", Description: "Copy one immutable uploaded resource into the isolated execution workspace. Returns its relative path and metadata; use the path with workspace tools to inspect bytes.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"resource_id": map[string]any{"type": "string"}}, "required": []string{"resource_id"}, "additionalProperties": false},
	}, Invoke: func(ctx context.Context, call tool.Call) (tool.Result, error) {
		return bridge.read(ctx, call.Input, tool.InvocationFromContext(ctx))
	}}
	artifact := tool.NamedTool{Def: tool.Definition{
		Name: "PublishArtifact", Description: "Snapshot one regular file from the isolated execution workspace as an immutable, application-owned resource readable via the resource HTTP endpoint. Path must be relative to the workspace.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}, "name": map[string]any{"type": "string"}, "media_type": map[string]any{"type": "string"}}, "required": []string{"path", "name", "media_type"}, "additionalProperties": false},
	}, Invoke: func(ctx context.Context, call tool.Call) (tool.Result, error) {
		return bridge.publish(ctx, call.Input, tool.InvocationFromContext(ctx))
	}}
	return []tool.Tool{resource, artifact}
}

type applicationResourceBridge struct {
	store     applicationResourceStore
	binding   sessionprofile.Binding
	workspace string
}

func (b applicationResourceBridge) read(ctx context.Context, inputJSON json.RawMessage, id tool.InvocationContext) (tool.Result, error) {
	if err := validateResourceInvocation(id, b.binding); err != nil {
		return tool.Result{}, err
	}
	var input struct {
		ResourceID string `json:"resource_id"`
	}
	if err := decodeResourceInput(inputJSON, &input); err != nil {
		return tool.Result{}, err
	}
	if input.ResourceID == "" || b.store == nil {
		return tool.Result{}, sessionprofile.ErrInvalid
	}
	meta, data, err := b.store.ReadResource(ctx, b.binding.Scope, b.binding.SessionID, input.ResourceID)
	if err != nil {
		return tool.Result{}, err
	}
	if err := validateResourceSnapshot(meta, data, b.binding.SessionID, input.ResourceID); err != nil {
		return tool.Result{}, err
	}
	root, err := os.OpenRoot(b.workspace)
	if err != nil {
		return tool.Result{}, err
	}
	defer root.Close()
	path, err := materializeResource(root, input.ResourceID, data)
	if err != nil {
		return tool.Result{}, err
	}
	return resourceToolResult(struct {
		Resource sessionprofile.Resource `json:"resource"`
		Path     string                  `json:"path"`
	}{meta, path})
}

func (b applicationResourceBridge) publish(ctx context.Context, inputJSON json.RawMessage, id tool.InvocationContext) (tool.Result, error) {
	if err := validateResourceInvocation(id, b.binding); err != nil {
		return tool.Result{}, err
	}
	var input struct {
		Path      string `json:"path"`
		Name      string `json:"name"`
		MediaType string `json:"media_type"`
	}
	if err := decodeResourceInput(inputJSON, &input); err != nil {
		return tool.Result{}, err
	}
	// Convert only separators before validation. Cleaning here would hide dot
	// components and repeated separators from the workspace path check.
	input.Path = filepath.FromSlash(input.Path)
	if !localArtifactPath(input.Path) {
		return tool.Result{}, fmt.Errorf("%w: PublishArtifact path must be workspace-relative without empty, '.' or '..' components", sessionprofile.ErrInvalid)
	}
	if strings.TrimSpace(input.Name) == "" {
		return tool.Result{}, fmt.Errorf("%w: PublishArtifact name must not be blank", sessionprofile.ErrInvalid)
	}
	if strings.TrimSpace(input.MediaType) == "" {
		return tool.Result{}, fmt.Errorf("%w: PublishArtifact media_type must not be blank", sessionprofile.ErrInvalid)
	}
	if b.store == nil {
		return tool.Result{}, sessionprofile.ErrInvalid
	}
	root, err := os.OpenRoot(b.workspace)
	if err != nil {
		return tool.Result{}, err
	}
	defer root.Close()
	data, err := readStableWorkspaceFile(root, input.Path, nil, nil)
	if err != nil {
		return tool.Result{}, err
	}
	// A native durable ItemID distinguishes two invocations even if the
	// provider reuses its untrusted Call.ID. Retrying the same native item
	// retains exactly one Store operation and conflicts on changed bytes.
	op := resourceOperationID(id)
	meta, err := b.store.CreateResource(ctx, b.binding.Scope, b.binding.SessionID, op, input.Name, input.MediaType, data)
	if err != nil {
		return tool.Result{}, err
	}
	if err := validateResourceSnapshot(meta, data, b.binding.SessionID, meta.ID); err != nil {
		return tool.Result{}, err
	}
	return resourceToolResult(struct {
		Resource sessionprofile.Resource `json:"resource"`
	}{meta})
}

func validateResourceInvocation(id tool.InvocationContext, binding sessionprofile.Binding) error {
	if id.SessionID == "" || id.TurnID == "" || id.ItemID == "" || id.SessionID != binding.SessionID || binding.Archived {
		return fmt.Errorf("%w: resource invocation lacks bound native execution identity", sessionprofile.ErrUnauthorized)
	}
	return nil
}

func resourceOperationID(id tool.InvocationContext) string {
	encoded, _ := json.Marshal([]string{id.SessionID, id.TurnID, id.ItemID, "PublishArtifact"})
	sum := sha256.Sum256(encoded)
	return "artifact-" + hex.EncodeToString(sum[:])
}

func decodeResourceInput(raw json.RawMessage, out any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("%w: invalid resource tool input: %w", sessionprofile.ErrInvalid, err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("%w: resource tool requires one JSON object", sessionprofile.ErrInvalid)
	}
	return nil
}

func resourceToolResult(value any) (tool.Result, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return tool.Result{}, err
	}
	return tool.Result{Content: []tool.ContentBlock{tool.StructuredContent{Value: data}}}, nil
}

func validateResourceSnapshot(meta sessionprofile.Resource, data []byte, sessionID, resourceID string) error {
	sum := sha256.Sum256(data)
	if meta.ID == "" || meta.ID != resourceID || meta.SessionID != sessionID || len(data) > sessionprofile.MaxResourceBytes || meta.Size != int64(len(data)) || meta.SHA256 != hex.EncodeToString(sum[:]) {
		return fmt.Errorf("%w: resource snapshot metadata does not match bytes and owner", sessionprofile.ErrInvalid)
	}
	return nil
}

func localArtifactPath(path string) bool {
	return path != "." && filepath.IsLocal(path) && filepath.Clean(path) == path
}

// readStableWorkspaceFile rejects nonregular files and checks both the original
// descriptor and directory entry after reading. A second read detects in-place
// changes even when the size or timestamps are preserved. The hooks permit tests
// to inject replacements at either boundary without timing races.
func readStableWorkspaceFile(root *os.Root, path string, beforeOpen, afterRead func()) ([]byte, error) {
	if !localArtifactPath(path) {
		return nil, sessionprofile.ErrInvalid
	}
	before, err := root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: artifact is not a regular file", sessionprofile.ErrInvalid)
	}
	if beforeOpen != nil {
		beforeOpen()
	}
	// Use the platform-confined opener: on Unix, a FIFO swapped in after
	// Lstat must not block before fstat gets a chance to reject it.
	file, err := openConfinedArtifact(root, path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(before, opened) || opened.Size() > sessionprofile.MaxResourceBytes {
		return nil, fmt.Errorf("%w: artifact changed or exceeds resource limit", sessionprofile.ErrInvalid)
	}
	read := func() ([]byte, error) {
		data, err := io.ReadAll(io.LimitReader(file, int64(sessionprofile.MaxResourceBytes)+1))
		if err != nil {
			return nil, err
		}
		if len(data) > sessionprofile.MaxResourceBytes {
			return nil, fmt.Errorf("%w: artifact exceeds resource limit", sessionprofile.ErrInvalid)
		}
		return data, nil
	}
	data, err := read()
	if err != nil {
		return nil, err
	}
	if afterRead != nil {
		afterRead()
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	verified, err := read()
	if err != nil {
		return nil, err
	}
	end, err := file.Stat()
	if err != nil {
		return nil, err
	}
	current, err := root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(data, verified) || !os.SameFile(before, current) || !end.Mode().IsRegular() || end.Size() != int64(len(data)) || opened.Size() != end.Size() || !opened.ModTime().Equal(end.ModTime()) {
		return nil, fmt.Errorf("%w: artifact changed during snapshot", sessionprofile.ErrConflict)
	}
	return data, nil
}

func materializeResource(root *os.Root, resourceID string, data []byte) (string, error) {
	const dir = ".resources"
	if err := root.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	info, err := root.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: resource directory is not a directory", sessionprofile.ErrInvalid)
	}
	folder, err := root.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer folder.Close()
	pinned, err := folder.Stat(".")
	if err != nil || !os.SameFile(info, pinned) {
		return "", fmt.Errorf("resource directory changed before delivery: %w", errors.Join(sessionprofile.ErrConflict, err))
	}
	sum := sha256.Sum256([]byte(resourceID))
	name := hex.EncodeToString(sum[:])
	path := filepath.Join(dir, name)
	file, err := folder.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		// Never follow an existing symlink or silently accept modified bytes.
		existing, readErr := readStableWorkspaceFile(folder, name, nil, nil)
		if readErr != nil || !bytes.Equal(existing, data) {
			return "", fmt.Errorf("%w: existing resource file differs", sessionprofile.ErrConflict)
		}
		current, err := root.Lstat(dir)
		if err != nil || !os.SameFile(info, current) {
			return "", fmt.Errorf("resource directory changed during delivery: %w", errors.Join(sessionprofile.ErrConflict, err))
		}
		return path, nil
	}
	if err != nil {
		return "", err
	}
	written, writeErr := file.Write(data)
	closeErr := file.Close()
	if written != len(data) && writeErr == nil {
		writeErr = io.ErrShortWrite
	}
	if writeErr != nil || closeErr != nil {
		_ = folder.Remove(name)
		return "", errors.Join(writeErr, closeErr)
	}
	current, err := root.Lstat(dir)
	if err != nil || !os.SameFile(info, current) {
		return "", fmt.Errorf("resource directory changed during delivery: %w", errors.Join(sessionprofile.ErrConflict, err))
	}
	return path, nil
}
