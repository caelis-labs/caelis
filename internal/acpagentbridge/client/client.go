package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"
	sdkstdio "github.com/caelis-labs/acp-go-sdk/transport/stdio"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/endpoint"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/internal/acpmeta"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/steeringwire"
)

const maxFrameSize = 64 * 1024 * 1024

type PermissionHandler func(context.Context, RequestPermissionRequest) (RequestPermissionResponse, error)

type Config struct {
	MCPServers []acpsdk.McpServer
	MCPGrant   interface {
		Bind(string) error
		Close()
		Valid() bool
	}
	HostedAdapterID string
	TaskID          string
	// ModelImageInput is a Host-frozen native capability for local presentation.
	ModelImageInput          *bool
	ConnectionID             string
	EndpointResolver         endpoint.Resolver
	Command                  string
	Args                     []string
	Env                      map[string]string
	WorkDir                  string
	ClientInfo               *acpsdk.Implementation
	OnUpdate                 func(UpdateEnvelope)
	OnPermissionRequest      PermissionHandler
	OnDraftPermissionRequest func(context.Context, v2.RequestPermissionRequest) (v2.RequestPermissionResponse, error)
	TerminalAuth             bool
	StableACP                bool
}

// Client owns the Caelis policy around one SDK connection and optional SDK
// subprocess. JSON-RPC ordering, request lifecycle, and process waiting stay
// owned by acp-go-sdk.
type Client struct {
	conn            *acpsdk.Connection
	proc            *sdkstdio.Process
	stream          *endpoint.Stream
	cfg             Config
	draft           *draftClient
	mcpCapabilities acpsdk.McpCapabilities

	stderrMu    sync.Mutex
	stderrBuf   bytes.Buffer
	closeOnce   sync.Once
	closeErr    error
	releaseOnce sync.Once
	release     func()

	promptRouteRetired           atomic.Bool
	pendingCollaborationDisplays map[collaborationCall]string
}

func Start(ctx context.Context, cfg Config) (started *Client, startErr error) {
	defer func() {
		if startErr != nil && cfg.MCPGrant != nil {
			cfg.MCPGrant.Close()
		}
	}()
	if ctx == nil {
		return nil, errors.New("acp client context is required")
	}
	if adapterID := strings.TrimSpace(cfg.HostedAdapterID); adapterID != "" {
		if strings.TrimSpace(cfg.Command) != "" || len(cfg.Args) != 0 || len(cfg.Env) != 0 {
			return nil, errors.New("acp client: hosted endpoint cannot include a process declaration")
		}
		process, err := endpoint.Resolve(ctx, cfg.EndpointResolver, endpoint.Request{
			AdapterID: adapterID, ConnectionID: firstNonEmpty(cfg.ConnectionID, adapterID), CWD: cfg.WorkDir, TaskID: cfg.TaskID, ModelImageInput: cfg.ModelImageInput,
		})
		if err != nil {
			return nil, err
		}
		cfg.Command = process.Command
		cfg.Args = process.Args
		cfg.Env = process.Env
		cfg.WorkDir = firstNonEmpty(process.WorkDir, cfg.WorkDir)
		client := &Client{cfg: cfg, release: process.Release}
		if process.Open != nil {
			stream, err := process.Open(ctx)
			if err != nil {
				client.releaseEndpoint()
				return nil, err
			}
			client.stream = &stream
			if stream.Input == nil || stream.Output == nil || stream.Close == nil || stream.Wait == nil {
				var cleanupErr error
				if stream.Close != nil {
					cleanupErr = stream.Close()
				} else {
					if stream.Input != nil {
						cleanupErr = errors.Join(cleanupErr, stream.Input.Close())
					}
					if stream.Output != nil {
						cleanupErr = errors.Join(cleanupErr, stream.Output.Close())
					}
				}
				if stream.Wait != nil {
					cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultProcessExitGrace)
					cleanupErr = errors.Join(cleanupErr, stream.Wait(cleanupCtx))
					cancel()
				}
				client.releaseEndpoint()
				return nil, errors.Join(errors.New("acp client: incomplete owned local stream"), cleanupErr)
			}
			if err := client.bind(stream.Input, stream.Output); err != nil {
				// Startup cancellation does not waive the owned server join proof.
				return nil, errors.Join(err, client.Close(context.WithoutCancel(ctx)))
			}
			return client, nil
		}
		return client.start(ctx)
	}
	client := &Client{cfg: cfg}
	return client.start(ctx)
}

func (c *Client) start(ctx context.Context) (*Client, error) {
	workDir, err := absoluteWorkDir(c.cfg.WorkDir)
	if err != nil {
		c.releaseEndpoint()
		return nil, err
	}
	proc, err := sdkstdio.Start(ctx, sdkstdio.Command{
		Executable: c.cfg.Command,
		Args:       append([]string(nil), c.cfg.Args...),
		Dir:        workDir,
		Env:        mergedEnv(c.cfg.Env),
		Stderr:     stderrBufferWriter{client: c},
	})
	if err != nil {
		c.releaseEndpoint()
		return nil, err
	}
	c.proc = proc
	if err := c.bind(proc.Input(), proc.Output()); err != nil {
		_ = proc.Close()
		c.releaseEndpoint()
		return nil, err
	}
	return c, nil
}

// NewStreamClient binds an already-owned stream pair. It exists for focused
// bridge tests and does not assume process ownership.
func NewStreamClient(peerInput io.Writer, peerOutput io.Reader, cfg Config) (*Client, error) {
	client := &Client{cfg: cfg}
	if err := client.bind(peerInput, peerOutput); err != nil {
		return nil, err
	}
	return client, nil
}

func (c *Client) bind(peerInput io.Writer, peerOutput io.Reader) error {
	conn, err := acpsdk.NewUnstartedConnection(
		c.handleMethod,
		peerInput,
		peerOutput,
		// Permit a complete bounded history burst while the ordered response hook
		// runs. The independent byte cap prevents the frame limit multiplying into
		// unbounded queue memory. Unsupported extension methods use no queue slots.
		acpsdk.ConnectionOptions{MaxFrameSize: maxFrameSize, MaxQueuedNotifications: 8192, MaxNotificationBytes: 32 << 20,
			AcceptNotification: func(method string) bool { return method == MethodSessionUpdate },
		},
	)
	if err != nil {
		return err
	}
	c.conn = conn
	c.draft = newDraftClient(c)
	c.draft.peer = v2.NewClientSideConnectionView(conn, c.draft)
	conn.Start()
	if c.cfg.MCPGrant != nil {
		go func() { _ = conn.Wait(context.Background()); c.cfg.MCPGrant.Close() }()
	}
	return nil
}

func (c *Client) usingV2() bool {
	return c != nil && c.draft != nil && c.draft.peer.ProtocolVersion() == v2.ProtocolVersionNumber
}

func (c *Client) Initialize(ctx context.Context) (result InitializeResponse, resultErr error) {
	defer func() {
		if resultErr == nil {
			c.mcpCapabilities = result.AgentCapabilities.McpCapabilities
		}
	}()
	if c.cfg.StableACP {
		return c.initializeStable(ctx)
	}
	request := v2.InitializeRequest{
		ProtocolVersion: v2.ProtocolVersionNumber,
		Info:            v2.Implementation{Name: "caelis", Version: "development"},
	}
	if source := c.cfg.ClientInfo; source != nil {
		request.Info.Name, request.Info.Title, request.Info.Version = source.Name, source.Title, source.Version
	}
	if c.cfg.TerminalAuth {
		request.Capabilities.Auth = &v2.ClientAuthCapabilities{Terminal: &v2.TerminalAuthCapabilities{}}
	}
	_, err := c.draft.peer.Negotiate(ctx, request, func(response v2.NegotiatedInitializeResponse) error {
		if response.V2 == nil {
			return json.Unmarshal(response.V1, &result)
		}
		var err error
		result, err = c.draft.initialize(*response.V2)
		return err
	})
	// A v1 peer may ignore the offered v2 capabilities. Reinitialize with
	// the native v1 shape before submitting any Session work.
	if err == nil && result.ProtocolVersion == int(acpsdk.ProtocolVersionNumber) {
		stable, stableErr := c.initializeStable(ctx)
		if code, ok := ErrorCode(stableErr); ok && (code == -32600 || code == -32601) {
			return result, nil // A legacy v1 peer may only initialize once.
		}
		return stable, stableErr
	}
	if code, ok := ErrorCode(err); ok && code == -32602 {
		// Some legacy v1 Agents validate the v1 capability shape before
		// selecting a version. This retry still precedes all Session work.
		return c.initializeStable(ctx)
	}
	return result, err
}

func (c *Client) initializeStable(ctx context.Context) (InitializeResponse, error) {
	caps := acpsdk.ClientCapabilities{
		Meta:    map[string]json.RawMessage{acpmeta.TerminalOutputKey: json.RawMessage("true")},
		Session: &acpsdk.ClientSessionCapabilities{Notices: &acpsdk.NoticeCapabilities{}},
	}
	caps.Auth.Terminal = c.cfg.TerminalAuth
	result, err := sendRequest[InitializeResponse](c, ctx, MethodInitialize, acpsdk.InitializeRequest{
		ProtocolVersion: acpsdk.ProtocolVersionNumber, ClientInfo: c.cfg.ClientInfo, ClientCapabilities: caps,
	})
	if err != nil {
		return InitializeResponse{}, err
	}
	if result.ProtocolVersion != int(acpsdk.ProtocolVersionNumber) {
		return InitializeResponse{}, fmt.Errorf("acp client: unsupported negotiated protocol version %d for a v1 offer", result.ProtocolVersion)
	}
	return result, nil
}

// Authenticate invokes the stable ACP v1 agent-managed authentication flow.
func (c *Client) Authenticate(ctx context.Context, methodID string) error {
	if c.usingV2() {
		return c.draft.authenticate(ctx, methodID)
	}
	_, err := sendRequest[AuthenticateResponse](c, ctx, MethodAuthenticate, AuthenticateRequest{
		MethodId: acpsdk.AuthMethodId(strings.TrimSpace(methodID)),
	})
	return err
}

func (c *Client) validateStableMCPServers() error {
	for _, server := range c.cfg.MCPServers {
		if server.Http != nil && !c.mcpCapabilities.Http {
			return fmt.Errorf("acp v1: peer does not support HTTP MCP server %q", server.Http.Name)
		}
		if server.Sse != nil && !c.mcpCapabilities.Sse {
			return fmt.Errorf("acp v1: peer does not support SSE MCP server %q", server.Sse.Name)
		}
	}
	return nil
}

func (c *Client) NewSession(ctx context.Context, cwd string, meta map[string]any) (NewSessionResponse, error) {
	if c.usingV2() {
		return c.draft.newSession(ctx, cwd)
	}
	if err := c.validateStableMCPServers(); err != nil {
		return NewSessionResponse{}, err
	}
	rawMeta, err := rawMessagesFromValues(meta)
	if err != nil {
		return NewSessionResponse{}, err
	}
	result, err := sendRequest[NewSessionResponse](c, ctx, MethodSessionNew, NewSessionRequest{
		Cwd:        cwd,
		McpServers: append([]acpsdk.McpServer{}, c.cfg.MCPServers...),
		Meta:       rawMeta,
	})
	if err == nil && c.cfg.MCPGrant != nil {
		err = c.cfg.MCPGrant.Bind(result.SessionID)
	}
	return result, err
}

func (c *Client) ListSessions(ctx context.Context, req acpsdk.ListSessionsRequest) (acpsdk.ListSessionsResponse, error) {
	if c.usingV2() {
		return c.draft.listSessions(ctx, req)
	}
	return sendRequest[acpsdk.ListSessionsResponse](c, ctx, MethodSessionList, req)
}

func (c *Client) LoadSession(ctx context.Context, sessionID string, cwd string, meta map[string]any) (LoadSessionResponse, error) {
	return c.LoadSessionWithReplayEnd(ctx, sessionID, cwd, meta, nil)
}

// LoadSessionWithReplayEnd marks the ordered boundary between complete replay
// and later notifications. replayEnd must not wait for later connection output.
func (c *Client) LoadSessionWithReplayEnd(ctx context.Context, sessionID string, cwd string, meta map[string]any, replayEnd func(context.Context) error) (LoadSessionResponse, error) {
	if c.usingV2() {
		return c.draft.loadSession(ctx, sessionID, cwd, replayEnd)
	}
	if c == nil || c.conn == nil {
		return LoadSessionResponse{}, errors.New("acp client is unavailable")
	}
	if err := c.validateStableMCPServers(); err != nil {
		return LoadSessionResponse{}, err
	}
	rawMeta, err := rawMessagesFromValues(meta)
	if err != nil {
		return LoadSessionResponse{}, err
	}
	result, err := acpsdk.SendRequestWithResponseHook[LoadSessionResponse](c.conn, ctx, MethodSessionLoad, LoadSessionRequest{
		SessionId:  acpsdk.SessionId(sessionID),
		Cwd:        cwd,
		McpServers: append([]acpsdk.McpServer{}, c.cfg.MCPServers...),
		Meta:       rawMeta,
	}, func(hookCtx context.Context, _ LoadSessionResponse) error {
		if replayEnd != nil {
			return replayEnd(hookCtx)
		}
		return nil
	})
	if err == nil && c.cfg.MCPGrant != nil {
		err = c.cfg.MCPGrant.Bind(sessionID)
	}
	return result, err
}

func (c *Client) ResumeSession(ctx context.Context, sessionID string, cwd string, meta map[string]any) (ResumeSessionResponse, error) {
	if c.usingV2() {
		return c.draft.resumeSession(ctx, sessionID, cwd)
	}
	if err := c.validateStableMCPServers(); err != nil {
		return ResumeSessionResponse{}, err
	}
	rawMeta, err := rawMessagesFromValues(meta)
	if err != nil {
		return ResumeSessionResponse{}, err
	}
	result, err := sendRequest[ResumeSessionResponse](c, ctx, MethodSessionResume, ResumeSessionRequest{
		SessionId:  acpsdk.SessionId(sessionID),
		Cwd:        cwd,
		McpServers: append([]acpsdk.McpServer{}, c.cfg.MCPServers...),
		Meta:       rawMeta,
	})
	if err == nil && c.cfg.MCPGrant != nil {
		err = c.cfg.MCPGrant.Bind(sessionID)
	}
	return result, err
}

func (c *Client) CloseSession(ctx context.Context, sessionID string) error {
	var err error
	sessionID = strings.TrimSpace(sessionID)
	if c.usingV2() {
		if err := c.draft.requireSession(); err != nil {
			return err
		}
		_, err = c.draft.peer.CloseSession(ctx, v2.CloseSessionRequest{SessionId: v2.SessionId(sessionID)})
	} else {
		_, err = sendRequest[CloseSessionResponse](c, ctx, MethodSessionClose, CloseSessionRequest{SessionId: acpsdk.SessionId(sessionID)})
	}
	if err == nil && c.cfg.MCPGrant != nil {
		c.cfg.MCPGrant.Close()
	}
	return err
}

func (c *Client) SetMode(ctx context.Context, sessionID string, modeID string) error {
	if c.usingV2() {
		_, err := c.draft.setConfig(ctx, sessionID, "mode", modeID)
		return err
	}
	_, err := sendRequest[SetSessionModeResponse](c, ctx, MethodSessionSetMode, SetSessionModeRequest{
		SessionId: acpsdk.SessionId(sessionID),
		ModeId:    acpsdk.SessionModeId(modeID),
	})
	return err
}

func (c *Client) SetConfigOption(ctx context.Context, sessionID string, configID string, value any) (SetSessionConfigOptionResponse, error) {
	if c.usingV2() {
		return c.draft.setConfig(ctx, sessionID, configID, value)
	}
	request := SetSessionConfigOptionRequest{}
	switch typed := value.(type) {
	case string:
		request.ValueId = &acpsdk.SetSessionConfigOptionValueId{
			SessionId: acpsdk.SessionId(sessionID),
			ConfigId:  acpsdk.SessionConfigId(configID),
			Value:     acpsdk.SessionConfigValueId(typed),
		}
	case bool:
		request.Boolean = &acpsdk.SetSessionConfigOptionBoolean{
			SessionId: acpsdk.SessionId(sessionID),
			ConfigId:  acpsdk.SessionConfigId(configID),
			Type:      "boolean",
			Value:     typed,
		}
	default:
		return SetSessionConfigOptionResponse{}, fmt.Errorf("acp client: unsupported config value %T", value)
	}
	wire, err := sendRequest[acpsdk.SetSessionConfigOptionResponse](c, ctx, MethodSessionSetConfig, request)
	if err != nil {
		return SetSessionConfigOptionResponse{}, err
	}
	return SetSessionConfigOptionResponse{ConfigOptions: sessionConfigOptionsFromSDK(wire.ConfigOptions)}, nil
}

func (c *Client) SetModel(ctx context.Context, sessionID string, modelID string) error {
	if c.usingV2() {
		_, err := c.draft.setConfig(ctx, sessionID, "model", modelID)
		return err
	}
	_, err := sendRequest[SetSessionModelResponse](c, ctx, MethodSessionSetModel, SetSessionModelRequest{
		SessionID: sessionID,
		ModelID:   modelID,
	})
	return err
}

func sendRequest[T any](c *Client, ctx context.Context, method string, params any) (T, error) {
	var zero T
	if c == nil || c.conn == nil {
		return zero, errors.New("acp client is unavailable")
	}
	return acpsdk.SendRequest[T](c.conn, ctx, method, params)
}

func (c *Client) Prompt(ctx context.Context, sessionID string, text string, meta map[string]any) (PromptResponse, error) {
	return c.PromptParts(ctx, sessionID, []json.RawMessage{
		mustMarshalRaw(TextContent{Type: "text", Text: text}),
	}, meta)
}

func (c *Client) PromptParts(ctx context.Context, sessionID string, prompt []json.RawMessage, meta map[string]any) (PromptResponse, error) {
	return c.PromptPartsGuarded(ctx, sessionID, prompt, meta, nil, nil)
}

// PromptPartsGuarded holds the admission guard only through dispatch. It calls
// accept after positive admission evidence: a v2 insertion receipt or a v1
// terminal prompt response. An accept error is returned after settlement.
func (c *Client) PromptPartsGuarded(ctx context.Context, sessionID string, prompt []json.RawMessage, meta map[string]any, guard func(context.Context) (func(), error), accept func() error) (PromptResponse, error) {
	call, err := c.PreparePromptParts(sessionID, prompt, meta)
	if err != nil {
		return PromptResponse{}, err
	}
	release := func() {}
	if guard != nil {
		release, err = guard(ctx)
		if err != nil {
			call.Abandon()
			return PromptResponse{}, &promptGuardRejection{err: err}
		}
	}
	err = call.Dispatch(ctx)
	release()
	if err != nil {
		call.Abandon()
		if call.draft == nil && ctx.Err() != nil && DispatchMayHaveCommitted(err) {
			err = c.retirePromptRoute(ctx, err)
		}
		return PromptResponse{}, err
	}
	var response PromptResponse
	if call.draft != nil {
		response, err = call.draft.wait(ctx, accept)
	} else {
		response, err = call.Wait(ctx)
	}
	if call.draft == nil && ctx.Err() != nil && PromptOutcomeUnknown(err) {
		if !errors.Is(err, context.Cause(ctx)) {
			call.Abandon()
			return PromptResponse{}, c.retirePromptRoute(ctx, err)
		}
		// A canceled wait does not cancel or join the remote prompt. Keep
		// observing its terminal response while permission callbacks settle.
		cancelCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), DefaultProcessExitGrace)
		defer stop()
		if cancelErr := c.Cancel(cancelCtx, sessionID); cancelErr != nil {
			call.Abandon()
			return PromptResponse{}, c.retirePromptRoute(ctx, errors.Join(err, cancelErr))
		}
		response, err = call.Wait(cancelCtx)
		if PromptOutcomeUnknown(err) {
			call.Abandon()
			return PromptResponse{}, c.retirePromptRoute(ctx, err)
		}
	}
	if err != nil {
		call.Abandon()
	}
	if call.draft == nil && response.Accepted && accept != nil {
		err = errors.Join(err, accept())
	}
	return response, err
}

// PromptRouteRetired reports whether an unconfirmed cancellation made this
// connection and its previously bound remote Session unsafe for another Turn.
func (c *Client) PromptRouteRetired() bool {
	return c != nil && c.promptRouteRetired.Load()
}

func (c *Client) retirePromptRoute(ctx context.Context, cause error) error {
	c.promptRouteRetired.Store(true)
	return errors.Join(cause, c.Close(context.WithoutCancel(ctx)))
}

// PromptCall transfers response ownership from request admission to the Turn
// producer without transferring transport ownership.
type PromptCall struct {
	inner *acpsdk.PreparedRequest[PromptResponse]
	draft *draftPromptCall
}

func (c *Client) PreparePromptParts(sessionID string, prompt []json.RawMessage, meta map[string]any) (*PromptCall, error) {
	if c.usingV2() {
		return c.draft.preparePrompt(sessionID, prompt)
	}
	if c == nil || c.conn == nil {
		return nil, errors.New("acp client is unavailable")
	}
	if c.PromptRouteRetired() {
		return nil, acpsdk.ErrConnectionClosed
	}
	_ = meta
	call, err := acpsdk.PrepareRequest[PromptResponse](c.conn, MethodSessionPrompt, PromptRequest{
		SessionID: sessionID,
		Prompt:    append([]json.RawMessage(nil), prompt...),
	})
	if err != nil {
		return nil, err
	}
	return &PromptCall{inner: call}, nil
}

func (c *PromptCall) Dispatch(ctx context.Context) error {
	if c != nil && c.draft != nil {
		return c.draft.inner.Dispatch(ctx, acpsdk.DispatchOptions{})
	}
	if c == nil || c.inner == nil {
		return errors.New("acp prompt call is unavailable")
	}
	return c.inner.Dispatch(ctx, acpsdk.DispatchOptions{})
}

func (c *PromptCall) DispatchWithAbort(ctx context.Context, abort func()) error {
	if c != nil && c.draft != nil {
		return c.draft.inner.Dispatch(ctx, acpsdk.DispatchOptions{Abort: adaptAbort(abort)})
	}
	if c == nil || c.inner == nil {
		return errors.New("acp prompt call is unavailable")
	}
	return c.inner.Dispatch(ctx, acpsdk.DispatchOptions{Abort: adaptAbort(abort)})
}

func (c *PromptCall) ObserveAuthRequired(observer func() error) error {
	if c != nil && c.draft != nil {
		return c.draft.observeAuthRequired(observer)
	}
	if c == nil || c.inner == nil {
		return errors.New("acp prompt call is unavailable")
	}
	return c.inner.ObserveResponse(func(_ context.Context, response acpsdk.RPCResponse) error {
		if response.Error == nil || response.Error.Code != ErrorCodeAuthRequired || observer == nil {
			return nil
		}
		return observer()
	})
}

func (c *PromptCall) Wait(ctx context.Context) (PromptResponse, error) {
	if c != nil && c.draft != nil {
		return c.draft.wait(ctx, nil)
	}
	if c == nil || c.inner == nil {
		return PromptResponse{}, errors.New("acp prompt call is unavailable")
	}
	result, err := c.inner.Wait(ctx)
	switch result.StopReason {
	case "end_turn", "max_tokens", "max_turn_requests", "refusal":
		result.Accepted = err == nil
	}
	return result, err
}

func (c *PromptCall) Abandon() {
	if c != nil && c.draft != nil {
		c.draft.abandon()
		return
	}
	if c != nil && c.inner != nil {
		c.inner.Abandon()
	}
}

func (c *Client) SteerPartsWithAbort(
	ctx context.Context,
	sessionID string,
	prompt []json.RawMessage,
	meta map[string]json.RawMessage,
	abort func(),
) (SessionSteeringResponse, error) {
	if c.usingV2() {
		return SessionSteeringResponse{}, errors.New("acp v2: conditional steering is unavailable")
	}
	if c == nil || c.conn == nil {
		return SessionSteeringResponse{}, errors.New("acp client is unavailable")
	}
	call, err := acpsdk.PrepareRequest[SessionSteeringResponse](c.conn, MethodSessionSteering, SessionSteeringRequest{
		SessionID: sessionID,
		Prompt:    append([]json.RawMessage(nil), prompt...),
		Meta:      cloneRawMessages(meta),
	})
	if err != nil {
		return SessionSteeringResponse{}, err
	}
	if err := call.Dispatch(ctx, acpsdk.DispatchOptions{Abort: adaptAbort(abort)}); err != nil {
		call.Abandon()
		return SessionSteeringResponse{}, err
	}
	response, err := call.Wait(ctx)
	if err != nil {
		call.Abandon()
	}
	return response, err
}

func adaptAbort(abort func()) func(error) error {
	if abort == nil {
		return nil
	}
	return func(error) error {
		abort()
		return nil
	}
}

func cloneRawMessages(in map[string]json.RawMessage) map[string]json.RawMessage {
	if in == nil {
		return nil
	}
	out := make(map[string]json.RawMessage, len(in))
	for key, value := range in {
		out[key] = append(json.RawMessage(nil), value...)
	}
	return out
}

func rawMessagesFromValues(in map[string]any) (map[string]json.RawMessage, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make(map[string]json.RawMessage, len(in))
	for key, value := range in {
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("acp client: encode _meta.%s: %w", key, err)
		}
		out[key] = raw
	}
	return out, nil
}

func (c *Client) Cancel(ctx context.Context, sessionID string) error {
	if c == nil || c.conn == nil {
		return errors.New("acp client is unavailable")
	}
	if c.usingV2() {
		if err := c.draft.requireSession(); err != nil {
			return err
		}
		return c.draft.peer.Cancel(ctx, v2.CancelSessionNotification{SessionId: v2.SessionId(sessionID)})
	}
	return c.conn.SendNotification(ctx, MethodSessionCancel, CancelRequest{SessionId: acpsdk.SessionId(sessionID)})
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func (c *Client) StderrTail(limit int) string {
	if c == nil || limit <= 0 {
		return ""
	}
	c.stderrMu.Lock()
	defer c.stderrMu.Unlock()
	data := c.stderrBuf.Bytes()
	if len(data) > limit {
		data = data[len(data)-limit:]
	}
	return strings.TrimSpace(string(data))
}

// handleMethod restores the ACP request/notification split that the SDK's
// shared MethodHandler intentionally leaves to the adapter.
func (c *Client) handleMethod(ctx context.Context, method string, params json.RawMessage) (any, *acpsdk.RequestError) {
	inbound, ok := acpsdk.InboundInfoFromContext(ctx)
	if !ok {
		return nil, acpsdk.NewInternalError(map[string]any{"error": "ACP inbound message metadata is unavailable"})
	}
	if c.usingV2() {
		response, err := c.draft.peer.Handle(ctx, method, params)
		if err != nil && inbound.Kind == acpsdk.InboundNotification && method == v2.ClientMethodSessionUpdate {
			c.draft.fail(err)
		}
		return response, err
	}
	switch inbound.Kind {
	case acpsdk.InboundRequest:
		return c.handleRequest(ctx, method, params)
	case acpsdk.InboundNotification:
		return c.handleNotification(method, params)
	default:
		return nil, acpsdk.NewInternalError(map[string]any{"error": fmt.Sprintf("unknown ACP inbound message kind %d", inbound.Kind)})
	}
}

func (c *Client) handleRequest(ctx context.Context, method string, params json.RawMessage) (any, *acpsdk.RequestError) {
	switch method {
	case MethodSessionReqPermission:
		var req RequestPermissionRequest
		if err := decodeParams(params, &req); err != nil {
			return nil, acpsdk.NewInvalidParams(map[string]any{"error": err.Error()})
		}
		if err := validatePermissionRequest(req); err != nil {
			return nil, acpsdk.NewInvalidParams(map[string]any{"error": err.Error()})
		}
		if c.PromptRouteRetired() {
			return CancelledPermission(), nil
		}
		if c.cfg.OnPermissionRequest != nil {
			resp, err := c.cfg.OnPermissionRequest(ctx, req)
			if err != nil {
				return nil, acpsdk.NewInternalError(map[string]any{"error": err.Error()})
			}
			return resp, nil
		}
		return DenyPermission(req), nil
	default:
		return nil, acpsdk.NewMethodNotFound(method)
	}
}

func (c *Client) handleNotification(method string, params json.RawMessage) (any, *acpsdk.RequestError) {
	switch method {
	case MethodSessionUpdate:
		c.handleUpdate(params)
		return nil, nil
	default:
		return nil, acpsdk.NewMethodNotFound(method)
	}
}

func (c *Client) handleUpdate(params json.RawMessage) {
	if c == nil || c.cfg.OnUpdate == nil || c.PromptRouteRetired() {
		return
	}
	var note SessionNotification
	if err := decodeParams(params, &note); err != nil {
		return
	}
	update, err := decodeUpdate(note.Update)
	if err != nil || update == nil {
		return
	}
	sessionID := strings.TrimSpace(note.SessionID)
	c.cfg.OnUpdate(UpdateEnvelope{
		SessionID: sessionID,
		Update:    c.normalizeCollaborationDisplay(sessionID, NormalizeInboundUpdate(update)),
		Raw:       append(json.RawMessage(nil), note.Update...),
	})
}

func decodeParams(raw json.RawMessage, out any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func SupportsSessionSteering(response InitializeResponse) (bool, error) {
	capability, err := steeringwire.DecodeSessionSteeringCapability(response.Meta)
	return capability.Supported, err
}

func ErrorCode(err error) (int, bool) {
	var requestErr *acpsdk.RequestError
	if !errors.As(err, &requestErr) || requestErr == nil {
		return 0, false
	}
	return requestErr.Code, true
}

// DispatchMayHaveCommitted reports transport submission ambiguity. A peer
// RequestError completes the RPC, but says nothing about an admitted prompt's
// execution outcome; prompt callers must also use PromptOutcomeUnknown.
func DispatchMayHaveCommitted(err error) bool {
	if err == nil {
		return false
	}
	var insertion *draftInsertionOutcomeError
	if errors.As(err, &insertion) {
		return true
	}
	var requestErr *acpsdk.RequestError
	if errors.As(err, &requestErr) {
		return false
	}
	var decodeErr *acpsdk.ResponseDecodeError
	if errors.As(err, &decodeErr) {
		return true
	}
	state, ok := acpsdk.RequestSubmissionStateOf(err)
	return ok && state != acpsdk.RequestSubmissionNotStarted
}

// PromptOutcomeUnknown distinguishes a completed RPC from a completed Turn.
// Standard validation, authentication and overload errors reject admission.
// Internal errors, request cancellation and unrecognized peer errors do not
// prove that an already admitted execution stopped. No message-text matching
// or product-specific ACP error code participates in this decision.
func PromptOutcomeUnknown(err error) bool {
	if err == nil {
		return false
	}
	var insertion *draftInsertionOutcomeError
	if errors.As(err, &insertion) {
		return true
	}
	var settled *draftActivityError
	if errors.As(err, &settled) {
		return false
	}
	var requestErr *acpsdk.RequestError
	if errors.As(err, &requestErr) {
		switch requestErr.Code {
		case -32700, -32600, -32601, -32602, -32000, -32001:
			return false
		default:
			return true
		}
	}
	return !SubmissionProvenNotStarted(err)
}

type promptGuardRejection struct{ err error }

func (e *promptGuardRejection) Error() string { return e.err.Error() }
func (e *promptGuardRejection) Unwrap() error { return e.err }

// SubmissionProvenNotStarted reports positive proof that a prompt's transport
// writer was never invoked and can no longer be invoked. A false result is not
// retry-safe: it includes Possible, Pending, and unknown errors.
func SubmissionProvenNotStarted(err error) bool {
	var rejected *promptGuardRejection
	if errors.As(err, &rejected) {
		return true
	}
	state, ok := acpsdk.RequestSubmissionStateOf(err)
	return ok && state == acpsdk.RequestSubmissionNotStarted
}

// IsConnectionError identifies transport loss without parsing peer RequestError
// text or assigning it a protocol error code.
func IsConnectionError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, acpsdk.ErrConnectionClosed) ||
		errors.Is(err, acpsdk.ErrPeerClosed) ||
		errors.Is(err, acpsdk.ErrTransportFailure)
}

func mustMarshalRaw(value any) json.RawMessage {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return raw
}

func absoluteWorkDir(workDir string) (string, error) {
	workDir = strings.TrimSpace(workDir)
	if workDir == "" || filepath.IsAbs(workDir) {
		return workDir, nil
	}
	abs, err := filepath.Abs(workDir)
	if err != nil {
		return "", fmt.Errorf("resolve ACP work directory: %w", err)
	}
	return abs, nil
}

func mergedEnv(overrides map[string]string) []string {
	values := make(map[string]string)
	for _, item := range os.Environ() {
		name, value, ok := strings.Cut(item, "=")
		if ok {
			values[name] = value
		}
	}
	for name, value := range overrides {
		values[name] = value
	}
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, name+"="+values[name])
	}
	return out
}

type stderrBufferWriter struct{ client *Client }

func (w stderrBufferWriter) Write(p []byte) (int, error) {
	if w.client == nil || len(p) == 0 {
		return len(p), nil
	}
	w.client.stderrMu.Lock()
	defer w.client.stderrMu.Unlock()
	const limit = 32 * 1024
	if w.client.stderrBuf.Len()+len(p) > limit {
		trim := w.client.stderrBuf.Len() + len(p) - limit
		if trim >= w.client.stderrBuf.Len() {
			w.client.stderrBuf.Reset()
		} else {
			rest := append([]byte(nil), w.client.stderrBuf.Bytes()[trim:]...)
			w.client.stderrBuf.Reset()
			_, _ = w.client.stderrBuf.Write(rest)
		}
	}
	_, err := w.client.stderrBuf.Write(p)
	return len(p), err
}

// CollaborationReady reports whether injected authority can admit another turn.
func (c *Client) CollaborationReady() bool {
	return c == nil || c.cfg.MCPGrant == nil || c.cfg.MCPGrant.Valid()
}
