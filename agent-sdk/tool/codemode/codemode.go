// Package codemode defines the controlled script boundary. Runtime supplies
// the only authoritative Host; the language worker receives bounded JSON only.
package codemode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/caelis-labs/caelis/agent-sdk/internal/sandboxmeta"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
)

// ToolKind identifies declarations that require Runtime Code Mode binding.
const ToolKind = "code_mode"

const metadataKind = "caelis.tool.kind"

// IsDefinition recognizes a Code Mode declaration installed by the host.
func IsDefinition(def tool.Definition) bool { return def.Metadata[metadataKind] == ToolKind }

// ToolName is the fixed model-facing script entry.
const ToolName = "js_exec"

// Outcome values project existing execution receipts without granting retry authority.
const (
	OutcomeSucceeded = "succeeded"
	OutcomeFailed    = "failed"
	OutcomeUnknown   = "unknown_outcome"
)

// Source is one immutable read. Adapters execute Code, never reopen Path.
type Source struct {
	Code   string `json:"code"`
	Path   string `json:"path,omitempty"`
	SHA256 string `json:"sha256"`
}

// Part is an internal bridge projection of a tool part. Body.media exposes only
// opaque media references; paths, credentials and media bytes stay in Go.
type Part struct {
	Kind     string          `json:"kind"`
	Text     string          `json:"text,omitempty"`
	JSON     json.RawMessage `json:"json,omitempty"`
	Handle   string          `json:"handle,omitempty"`
	MimeType string          `json:"mime_type,omitempty"`
}

// Reply retains tool disposition independently of its projected content.
type Reply struct {
	CallID string `json:"call_id"`
	// Origin is the Runtime locator for returning this original Body. It is private to the bridge.
	Origin  string `json:"origin,omitempty"`
	Outcome string `json:"outcome"`
	// FailureMessage is the public diagnostic selected by the tool.
	FailureMessage string `json:"-"`
	Parts          []Part `json:"parts,omitempty"`
	// BodyText joins text parts in order for successful replies. Failure diagnostics
	// also include JSON parts with their original tokens.
	BodyText string `json:"body_text,omitempty"`
	// Value is explicitly structured, successful JSON, validated against an
	// output schema when declared. Search supplies its typed result directly.
	Value   json.RawMessage `json:"value,omitempty"`
	IsError bool            `json:"is_error,omitempty"`
}

// Text joins text and JSON parts in order for failure diagnostics, retaining JSON tokens.
func (r Reply) Text() string { return r.joinText(true) }

// PlainText joins only text parts in order, separated by newlines.
func (r Reply) PlainText() string { return r.joinText(false) }

// MarshalTransfer fills BodyText and encodes the reply within its UTF-8 JSON
// budget. The raw field sizes bound temporary allocations before JSON escaping.
func (r *Reply) MarshalTransfer(budget int, diagnostic bool) ([]byte, error) {
	size := 128 + len(r.CallID) + len(r.Origin) + len(r.Outcome) + len(r.Value)
	lines := 0
	for _, part := range r.Parts {
		size += 64 + len(part.Kind) + len(part.Text) + len(part.JSON) + len(part.Handle) + len(part.MimeType)
		switch {
		case part.Kind == "text":
			size += len(part.Text)
			lines++
		case diagnostic && part.Kind == "json":
			size += len(part.JSON)
			lines++
		}
		if size > budget {
			return nil, ErrReplyTransferBudget
		}
	}
	if size+max(0, lines-1) > budget {
		return nil, ErrReplyTransferBudget
	}
	r.BodyText = r.joinText(diagnostic)
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	if len(raw) > budget {
		return nil, ErrReplyTransferBudget
	}
	return raw, nil
}

func (r Reply) joinText(includeJSON bool) string {
	var entries []string
	for _, p := range r.Parts {
		switch p.Kind {
		case "text":
			entries = append(entries, p.Text)
		case "json":
			if includeJSON {
				entries = append(entries, string(p.JSON))
			}
		}
	}
	return strings.Join(entries, "\n")
}

// Host is the executor's complete effect capability. Call arguments must be a
// JSON object. Returned media is selected by Runtime from the final script value.
// Cancellation of a supplied context may shorten, never extend, Runtime scope.
type Host interface {
	Call(context.Context, string, json.RawMessage) (Reply, error)
}

// JSONOutputHost optionally requests typed JSON output on the original
// tool call, using the same Runtime admission as Host.Call.
type JSONOutputHost interface {
	CallJSON(context.Context, string, json.RawMessage) (Reply, error)
}

// ToolRoute maps a script-visible original name to a canonical Runtime target.
// MCP routes retain the exact server, remote tool and optional plugin names;
// native routes have only Name. Routes convey no schemas or execution authority.
type ToolRoute struct {
	Name   string `json:"name"`
	Server string `json:"server,omitempty"`
	Tool   string `json:"tool,omitempty"`
	Plugin string `json:"plugin,omitempty"`
	Prefix bool   `json:"prefix,omitempty"`
}

// ExecutionState identifies the current disposable environment and execution.
type ExecutionState struct {
	Generation string `json:"generation"`
	Execution  string `json:"execution"`
}

// StateHost supplies Runtime-owned identities without extending call authority.
type StateHost interface{ ExecutionState() ExecutionState }

// NamedHost supplies the current invocation's name-only routing snapshot.
// Every generated entry must call Host.Call, retaining Runtime admission.
type NamedHost interface {
	Host
	ToolNames(context.Context) ([]ToolRoute, error)
}

// SearchRequest selects exact schemas or a filtered directory page.
type SearchRequest struct {
	Name  string   `json:"name,omitempty"`
	Names []string `json:"names,omitempty"`
	Query string   `json:"query,omitempty"`
	After string   `json:"after,omitempty"`
}

// MaxSearchNames bounds the work within a single batched bridge request.
const MaxSearchNames = 16

// Validate checks the mutually exclusive search selectors at the Host boundary.
func (r SearchRequest) Validate() error {
	for _, value := range []string{r.Name, r.Query, r.After} {
		if len(value) > 1024 {
			return tool.NewError(tool.ErrorCodeInvalidInput, "search fields must be at most 1024 bytes")
		}
	}
	if r.Names != nil {
		if len(r.Names) == 0 || len(r.Names) > MaxSearchNames {
			return tool.NewError(tool.ErrorCodeInvalidInput, "names requires 1 to 16 tool names")
		}
		for _, name := range r.Names {
			if len(name) == 0 || len(name) > 1024 {
				return tool.NewError(tool.ErrorCodeInvalidInput, "each name must be 1 to 1024 bytes")
			}
		}
	}
	if r.Name != "" && r.Names != nil || (r.Name != "" || r.Names != nil) && (r.Query != "" || r.After != "") {
		return tool.NewError(tool.ErrorCodeInvalidInput, "use name or names for exact lookup")
	}
	return nil
}

// DiscoveryHost adds the existing scoped discovery owner to the bridge.
// Search returns full schemas and records discovery through the existing owner.
type DiscoveryHost interface {
	Host
	Search(context.Context, SearchRequest) (Reply, error)
}

// Output separates ordinary script JSON from adapter-authenticated returned parts.
// Reply is true only for a real bridge reply returned directly. Otherwise Value
// is ordinary JSON and Parts may contain only selected opaque media references.
// These fields are internal executor metadata, never markers in business JSON.
type Output struct {
	Value json.RawMessage `json:"value,omitempty"`
	Parts []Part          `json:"parts,omitempty"`
	Reply bool            `json:"reply,omitempty"`
	// CallID selects a complete original reply using the bridge locator.
	// Only bridge-owned object identity can produce this adapter metadata.
	CallID string `json:"call_id,omitempty"`
}

// Executor is the trusted Go adapter for one engine invocation. The adapter must
// translate Host into bounded JSON RPC; it must never expose Host or other Go
// objects to the untrusted language engine. Implementations bound CPU and report
// their memory enforcement limits, stop on cancellation, exclude idle Host
// waits, and enforce Limits before RPC allocation/encoding. The engine receives
// only JSON data and
// opaque handles, never Session, tool registry, credentials or filesystem access.
type Executor interface {
	Execute(context.Context, Source, Limits, Host) (Output, error)
}

// Environment is one disposable language environment. Close interrupts its
// execution and releases its process without replaying Host calls.
type Environment interface {
	Executor
	Close() error
}

// EnvironmentFactory creates independent environments for Runtime Session
// activations. The Runtime retains ownership of execution and Host authority.
type EnvironmentFactory interface {
	NewEnvironment() Environment
}

// Limits bound allocations/transfers at the common boundary. Tool-internal
// allocations and argument sizes remain the owning tool's responsibility.
// Zero selects defaults.
type Limits struct {
	SourceBytes int `json:"source_bytes"`
	ReplyBytes  int `json:"reply_bytes"`
	// OutputBytes bounds executor JSON. Calls also bounds selected media.
	// RetainedBytes bounds in-memory reply content owned by an invocation.
	// Durable replies use generation-scoped locators instead of retained bodies.
	OutputBytes   int `json:"output_bytes"`
	RetainedBytes int `json:"retained_bytes"`
	Calls         int `json:"calls"`
}

// DefaultLimits returns conservative transfer and environment retention limits.
func DefaultLimits() Limits {
	return Limits{SourceBytes: 256 << 10, ReplyBytes: 1 << 20, OutputBytes: 1 << 20, RetainedBytes: 16 << 20, Calls: 64}
}

// MetadataSelectedTools is an optional AgentSpec.Metadata []string of canonical
// tool names selected by the embedder for the bounded Session hint snapshot.
// It is presentation policy, never discovery or authorization.
const MetadataSelectedTools = "code_mode_selected_tools"

// MetadataCatalog carries the Runtime-owned guidance and partial hint snapshot
// through both static AgentSpec metadata and dynamic request instructions.
const MetadataCatalog = "code_mode_catalog_v11"

// MetadataScriptCompletion records whether script execution returned normally.
// Its "completed"/"failed" value is presentation-only, independent of tool call
// failures, Task state, authorization and durable effect outcomes.
const MetadataScriptCompletion = "code_mode_script_completion"

// Guidance supplies usage preferences; Tool.Definition owns the script API.
// Runtime appends partial catalog hints separately.
const Guidance = `Call available tools directly when you know their names and arguments from Skills or prior context. No initial search is required, even in a new JS VM. Use tools.search for unknown tools or arguments, or to refresh a stale MCP binding. Await dependent operations; express independent work concurrently. Runtime schedules execution. Submit js_exec scripts sequentially. After yield, observe the original Task to completion before the next script, or use reset:true to abort the old script. Task controls work independently of the VM.`

const description = `Top-level await works. Use return to select output (default null), e.g. return await Read(args). Known available tools need no search, even in a new JS VM. Use tools.call(name,args) as a fallback.
Top-level bindings persist and can be redeclared in later scripts. Scope and const rules apply within a script. runtime.sha256(input) hashes a UTF-8 string, unsigned byte view or integer byte array (up to 1 MiB) to lowercase hex.

Success returns a Body. result.data is schema-checked structured output (undefined if absent, null if JSON null). result.text joins only text blocks with newlines. Return the original Body to preserve raw JSON, or select fields and original result.media references. Copies cannot attach media. Numbers may round. Omit undefined and stringify BigInt.

await tools.search({query?,after?}) returns {tools,next:string|null}. Browse with tools.search() or query by service and method. Pass next as after with the same query. await tools.search({name}) returns one entry. The first direct MCP call pins the tool identity and version. Exact search can set or refresh that binding. Read input_schema, call_path and output_format:"body". Optional output_schema describes .data. tools.search({names}) returns {tools:[{name,entry} or {name,error_code}]} in input order (1–16 names).

Search ignores extra options. Recoverable call errors fulfill with {ok:false,code,message,outcome,call_id?}; check r.ok===false before using the success shape. If present, r.result holds diagnostic text and original media. Select it explicitly to include it. On stale_revision, use tools.search({name}) and review input_schema before rebuilding args. Do not retry automatically. Never replay unknown outcomes; inspect the original call ID. runtime.state() reports generation/execution.`

// Tool is a concrete declaration, retained until Runtime injects its Host.
// Product assembly uses the fixed ToolName. Runtime binds one environment to each active Session.
type Tool struct {
	Name     string
	Executor Executor
	Sandbox  sandbox.Runtime
	Limits   Limits
	// JSONOutputMetadataKey returns a trusted MCP extension key for a
	// tool supporting explicit JSON output, or empty to reject the option.
	JSONOutputMetadataKey func(tool.Definition) string
}

// Definition declares inline source and reset, plus file source when a filesystem is available.
func (t *Tool) Definition() tool.Definition {
	properties := map[string]any{
		"code":          map[string]any{"type": "string", "minLength": 1, "description": "Async JavaScript function body."},
		"reset":         map[string]any{"type": "boolean", "const": true, "description": "Clear JavaScript variables and interrupt any active script without undoing its effects."},
		"yield_time_ms": map[string]any{"type": "integer", "minimum": 0, "maximum": 60000, "default": 10000, "description": "Foreground wait in milliseconds, not an execution timeout. After yield, use Task outside the VM with the original script handle, not a child command handle."},
	}
	sources := []any{map[string]any{"required": []string{"code"}}}
	sourceDescription := "Set code or reset:true. "
	if t.Sandbox != nil {
		properties["file"] = map[string]any{"type": "string", "minLength": 1, "description": "JavaScript source file path relative to the working directory."}
		sources = append(sources, map[string]any{"required": []string{"file"}})
		sourceDescription = "Set code, file or reset:true. "
	}
	sources = append(sources, map[string]any{"required": []string{"reset"}})
	return tool.Definition{Name: t.Name, Metadata: map[string]any{metadataKind: ToolKind}, Description: sourceDescription + description, InputSchema: map[string]any{
		"type": "object", "additionalProperties": false, "properties": properties, "oneOf": sources,
	}}
}

// Call fails closed outside Runtime; a declaration never grants a raw bridge.
func (*Tool) Call(context.Context, tool.Call) (tool.Result, error) {
	return tool.Result{}, tool.NewError(tool.ErrorCodeInvalidInput, "Code Mode requires Runtime host binding")
}

// EffectiveLimits validates and fills the boundary limits.
func (t *Tool) EffectiveLimits() (Limits, error) {
	l, d := t.Limits, DefaultLimits()
	for _, pair := range [][2]*int{{&l.SourceBytes, &d.SourceBytes}, {&l.ReplyBytes, &d.ReplyBytes}, {&l.OutputBytes, &d.OutputBytes}, {&l.RetainedBytes, &d.RetainedBytes}, {&l.Calls, &d.Calls}} {
		if *pair[0] < 0 {
			return Limits{}, fmt.Errorf("code mode limits must be positive")
		}
		if *pair[0] == 0 {
			*pair[0] = *pair[1]
		}
	}
	return l, nil
}

// ReadSource freezes one bounded input using the supplied sandbox filesystem,
// including policy-selected filesystem constraints from Runtime admission.
func (t *Tool) ReadSource(call tool.Call, limit int) (Source, error) {
	if len(call.Input) > limit*6+1024 { // JSON escaping can expand one source byte.
		return Source{}, fmt.Errorf("code mode source input exceeds budget")
	}
	var input struct {
		Code  json.RawMessage `json:"code"`
		File  json.RawMessage `json:"file"`
		Yield *int            `json:"yield_time_ms"`
	}
	dec := json.NewDecoder(strings.NewReader(string(call.Input)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&input); err != nil {
		return Source{}, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return Source{}, fmt.Errorf("code mode requires exactly one source object")
	}
	if (len(input.Code) == 0) == (len(input.File) == 0) {
		return Source{}, fmt.Errorf("supply exactly one of code and file")
	}
	source := Source{}
	if len(input.Code) > 0 {
		if err := json.Unmarshal(input.Code, &source.Code); err != nil {
			return Source{}, err
		}
	} else {
		var filePath string
		if err := json.Unmarshal(input.File, &filePath); err != nil {
			return Source{}, err
		}
		if t.Sandbox == nil || filePath == "" {
			return Source{}, fmt.Errorf("code mode file requires a sandbox filesystem and path")
		}
		constraints, _, err := sandboxmeta.DecodeConstraints(call.Metadata)
		if err != nil {
			return Source{}, err
		}
		fsys := t.Sandbox.FileSystemFor(constraints)
		if fsys == nil {
			return Source{}, fmt.Errorf("code mode filesystem is unavailable")
		}
		path := filePath
		if strings.HasPrefix(path, "~/") {
			home, err := fsys.UserHomeDir()
			if err != nil {
				return Source{}, err
			}
			path = filepath.Join(home, path[2:])
		}
		if !filepath.IsAbs(path) {
			cwd, err := fsys.Getwd()
			if err != nil {
				return Source{}, err
			}
			path = filepath.Join(cwd, path)
		}
		source.Path = filepath.Clean(path)
		file, err := fsys.Open(source.Path)
		if err != nil {
			return Source{}, err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return Source{}, err
		}
		if !info.Mode().IsRegular() || info.Size() > int64(limit) {
			return Source{}, fmt.Errorf("code mode source must be a bounded regular file")
		}
		data, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
		if err != nil {
			return Source{}, err
		}
		source.Code = string(data)
	}
	if len(source.Code) == 0 || len(source.Code) > limit || !utf8.ValidString(source.Code) {
		return Source{}, fmt.Errorf("code mode source must be nonempty bounded UTF-8")
	}
	sum := sha256.Sum256([]byte(source.Code))
	source.SHA256 = hex.EncodeToString(sum[:])
	return source, nil
}
