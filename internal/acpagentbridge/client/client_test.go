package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acpsdk "github.com/caelis-labs/acp-go-sdk"
	"github.com/caelis-labs/caelis/control/appserver/eventstream"
	"github.com/caelis-labs/caelis/internal/acpagentbridge/internal/acpmeta"
)

func TestInitializeUsesSDKClientCapabilities(t *testing.T) {
	t.Parallel()

	clientSide, peerSide := net.Pipe()
	defer peerSide.Close()
	acpClient, err := NewStreamClient(clientSide, clientSide, Config{
		TerminalAuth: true,
		ClientInfo: &acpsdk.Implementation{
			Name:    "caelis-test",
			Version: "test",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer acpClient.Close(context.Background())

	requestCh := make(chan acpsdk.InitializeRequest, 1)
	errCh := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(peerSide)
		for range 2 {
			if !scanner.Scan() {
				errCh <- scanner.Err()
				return
			}
			var request struct {
				ID     json.RawMessage `json:"id"`
				Params json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
				errCh <- err
				return
			}
			var initialize acpsdk.InitializeRequest
			if err := json.Unmarshal(request.Params, &initialize); err != nil {
				errCh <- err
				return
			}
			if initialize.ProtocolVersion == acpsdk.ProtocolVersionNumber {
				requestCh <- initialize
			}
			response, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      request.ID,
				"result": InitializeResponse{
					ProtocolVersion: 1,
					AuthMethods:     []json.RawMessage{},
				},
			})
			if err != nil {
				errCh <- err
				return
			}
			_, err = peerSide.Write(append(response, '\n'))
			if err != nil {
				errCh <- err
				return
			}
		}
		errCh <- nil
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := acpClient.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	request := <-requestCh
	if request.ProtocolVersion != acpsdk.ProtocolVersionNumber {
		t.Fatalf("protocol version = %d, want %d", request.ProtocolVersion, acpsdk.ProtocolVersionNumber)
	}
	if !request.ClientCapabilities.Auth.Terminal {
		t.Fatal("terminal auth capability = false, want true")
	}
	if got := string(request.ClientCapabilities.Meta[acpmeta.TerminalOutputKey]); got != "true" {
		t.Fatalf("terminal output capability = %s, want true", got)
	}
	if request.ClientInfo == nil || request.ClientInfo.Name != "caelis-test" || request.ClientInfo.Version != "test" {
		t.Fatalf("client info = %#v, want SDK implementation", request.ClientInfo)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
}

func TestPendingPromptAndSteeringResponsesShareUpdateBarrier(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprintf("batch=%t", batch), func(t *testing.T) {
			testPendingPromptAndSteeringResponsesShareUpdateBarrier(t, batch)
		})
	}
}

func testPendingPromptAndSteeringResponsesShareUpdateBarrier(t *testing.T, batch bool) {
	t.Helper()
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	clientSide, peerSide := net.Pipe()
	notificationStarted := make(chan struct{})
	releaseNotification := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseNotification) })
	var handlerCompleted atomic.Bool
	var workers sync.WaitGroup
	var acpClient *Client
	t.Cleanup(func() {
		// Release the callback before joining the connection, even on Fatal.
		release()
		cancel()
		_ = peerSide.Close()
		_ = clientSide.Close()
		joined := make(chan struct{})
		go func() {
			defer close(joined)
			if acpClient != nil {
				closeCtx, closeCancel := context.WithTimeout(context.Background(), time.Second)
				defer closeCancel()
				_ = acpClient.Close(closeCtx)
			}
			workers.Wait()
		}()
		select {
		case <-joined:
		case <-time.After(2 * time.Second):
			t.Error("client or response workers did not stop")
		}
	})
	deadline, _ := ctx.Deadline()
	if err := peerSide.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	var err error
	acpClient, err = NewStreamClient(clientSide, clientSide, Config{
		OnUpdate: func(UpdateEnvelope) {
			close(notificationStarted)
			<-releaseNotification
			handlerCompleted.Store(true)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	responsesWritten := make(chan error, 1)
	workers.Go(func() { responsesWritten <- servePromptAndSteering(peerSide, batch) })
	prompt, err := acpClient.PreparePromptParts("session-1", []json.RawMessage{
		mustMarshalRaw(TextContent{Type: "text", Text: "start"}),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := prompt.Dispatch(ctx); err != nil {
		t.Fatal(err)
	}
	type completion struct {
		err              error
		handlerCompleted bool
	}
	promptDone := make(chan completion, 1)
	workers.Go(func() {
		_, waitErr := prompt.Wait(ctx)
		promptDone <- completion{err: waitErr, handlerCompleted: handlerCompleted.Load()}
	})
	steeringDone := make(chan completion, 1)
	workers.Go(func() {
		response, steerErr := acpClient.SteerPartsWithAbort(ctx, "session-1", []json.RawMessage{
			mustMarshalRaw(TextContent{Type: "text", Text: "adjust"}),
		}, nil, nil)
		completed := handlerCompleted.Load()
		if steerErr == nil && response.Outcome != SessionSteeringInjected {
			steerErr = errors.New("steering response was not injected")
		}
		steeringDone <- completion{err: steerErr, handlerCompleted: completed}
	})

	select {
	case <-notificationStarted:
	case <-ctx.Done():
		t.Fatal("notification handler did not start:", ctx.Err())
	}
	select {
	case err := <-responsesWritten:
		if err != nil {
			t.Fatal("peer could not write responses:", err)
		}
	case <-ctx.Done():
		t.Fatal("peer did not finish writing responses:", ctx.Err())
	}
	// Both responses are in the receive path. Keep the handler blocked long enough
	// to observe early completion; one select/default can miss a runnable waiter.
	timer := time.NewTimer(100 * time.Millisecond)
	defer timer.Stop()
	select {
	case got := <-promptDone:
		t.Fatalf("prompt completed before notification release: %+v", got)
	case got := <-steeringDone:
		t.Fatalf("steering completed before notification release: %+v", got)
	case <-ctx.Done():
		t.Fatal("response observation timed out:", ctx.Err())
	case <-timer.C:
	}
	release()
	for name, done := range map[string]<-chan completion{"prompt": promptDone, "steering": steeringDone} {
		select {
		case got := <-done:
			if got.err != nil {
				t.Fatalf("%s response: %v", name, got.err)
			}
			if !got.handlerCompleted {
				t.Fatalf("%s completed before notification handler finished", name)
			}
		case <-ctx.Done():
			t.Fatalf("%s response did not finish: %v", name, ctx.Err())
		}
	}
}

func TestDecodeStandardSessionStateUpdatesUsesSDKValidation(t *testing.T) {
	t.Parallel()

	mode, err := decodeUpdate(json.RawMessage(`{"sessionUpdate":"current_mode_update","currentModeId":"review"}`))
	if err != nil {
		t.Fatal(err)
	}
	modeUpdate, ok := mode.(CurrentModeUpdate)
	if !ok || modeUpdate.SessionUpdate != UpdateCurrentMode || modeUpdate.CurrentModeId != "review" {
		t.Fatalf("mode update = %#v (%T), want SDK current-mode update", mode, mode)
	}

	commands, err := decodeUpdate(json.RawMessage(`{"sessionUpdate":"available_commands_update","availableCommands":[{"name":"search","description":"remote search"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	commandUpdate, ok := commands.(AvailableCommandsUpdate)
	if !ok || len(commandUpdate.AvailableCommands) != 1 || commandUpdate.AvailableCommands[0].Name != "search" {
		t.Fatalf("available commands update = %#v (%T), want SDK available-commands update", commands, commands)
	}

	config, err := decodeUpdate(json.RawMessage(`{"sessionUpdate":"config_option_update","configOptions":[{"type":"select","id":"model","name":"Model","currentValue":"fast","options":[{"value":"fast","name":"Fast"}]},{"type":"boolean","id":"verbose","name":"Verbose","currentValue":true}]}`))
	if err != nil {
		t.Fatal(err)
	}
	configUpdate, ok := config.(ConfigOptionUpdate)
	if !ok || len(configUpdate.ConfigOptions) != 2 || configUpdate.ConfigOptions[0].CurrentValue != "fast" || configUpdate.ConfigOptions[1].CurrentValue != true {
		t.Fatalf("config option update = %#v (%T), want SDK-validated normalized update", config, config)
	}

	info, err := decodeUpdate(json.RawMessage(`{"sessionUpdate":"session_info_update","title":"Remote title","updatedAt":"2026-08-28T00:00:00Z"}`))
	if err != nil {
		t.Fatal(err)
	}
	infoUpdate, ok := info.(SessionInfoUpdate)
	if !ok || infoUpdate.SessionUpdate != UpdateSessionInfo || !infoUpdate.TitlePresent || infoUpdate.Title == nil || *infoUpdate.Title != "Remote title" || !infoUpdate.UpdatedAtPresent {
		t.Fatalf("session info update = %#v (%T), want SDK session-info update", info, info)
	}
}

func TestDecodeSessionInfoUpdatePreservesAbsentAndNull(t *testing.T) {
	t.Parallel()

	missing, err := decodeUpdate(json.RawMessage(`{"sessionUpdate":"session_info_update"}`))
	if err != nil {
		t.Fatal(err)
	}
	missingUpdate := missing.(SessionInfoUpdate)
	if missingUpdate.TitlePresent || missingUpdate.UpdatedAtPresent {
		t.Fatalf("missing fields = %#v, want both absent", missingUpdate)
	}

	cleared, err := decodeUpdate(json.RawMessage(`{"sessionUpdate":"session_info_update","title":null,"updatedAt":null}`))
	if err != nil {
		t.Fatal(err)
	}
	clearedUpdate := cleared.(SessionInfoUpdate)
	if !clearedUpdate.TitlePresent || clearedUpdate.Title != nil || !clearedUpdate.UpdatedAtPresent || clearedUpdate.UpdatedAt != nil {
		t.Fatalf("null fields = %#v, want present nil values", clearedUpdate)
	}
}

func TestDecodeUsageUpdateUsesSDKCost(t *testing.T) {
	t.Parallel()

	decoded, err := decodeUpdate(json.RawMessage(`{"sessionUpdate":"usage_update","size":200000,"used":42000,"cost":{"amount":0.47,"currency":"USD","_meta":{"vendor":{"trace":"abc"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	usage, ok := decoded.(UsageUpdate)
	if !ok || usage.Cost == nil || usage.Cost.Amount != 0.47 || usage.Cost.Currency != "USD" || string(usage.Cost.Meta["vendor"]) != `{"trace":"abc"}` {
		t.Fatalf("usage update = %#v (%T), want SDK cost amount/currency/meta", decoded, decoded)
	}
}

func TestDecodeStandardSessionStateUpdatesRejectsInvalidVariants(t *testing.T) {
	t.Parallel()

	tests := map[string]json.RawMessage{
		"current mode missing id":               json.RawMessage(`{"sessionUpdate":"current_mode_update"}`),
		"available command missing description": json.RawMessage(`{"sessionUpdate":"available_commands_update","availableCommands":[{"name":"search"}]}`),
		"available commands null":               json.RawMessage(`{"sessionUpdate":"available_commands_update","availableCommands":null}`),
		"config option missing name":            json.RawMessage(`{"sessionUpdate":"config_option_update","configOptions":[{"type":"boolean","id":"verbose","currentValue":true}]}`),
		"usage cost missing standard amount":    json.RawMessage(`{"sessionUpdate":"usage_update","size":200000,"used":42000,"cost":{"total":0.47,"currency":"USD"}}`),
	}
	for name, raw := range tests {
		name, raw := name, raw
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if update, err := decodeUpdate(raw); err == nil {
				t.Fatalf("decodeUpdate() = %#v, want strict SDK validation error", update)
			}
		})
	}
}

func servePromptAndSteering(peer net.Conn, batch bool) error {
	scanner := bufio.NewScanner(peer)
	ids := make(map[string]json.RawMessage)
	for len(ids) < 2 && scanner.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
			return fmt.Errorf("decode request: %w", err)
		}
		ids[request.Method] = request.ID
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if len(ids) != 2 {
		return errors.New("peer closed before prompt and steering requests")
	}
	messages := []map[string]any{
		{
			"jsonrpc": "2.0",
			"method":  MethodSessionUpdate,
			"params": SessionNotification{
				SessionID: "session-1",
				Update: mustMarshalRaw(ContentChunk{
					SessionUpdate: UpdateAgentMessage,
					MessageID:     "message-1",
					Content:       mustMarshalRaw(TextContent{Type: "text", Text: "progress"}),
				}),
			},
		},
		{
			"jsonrpc": "2.0",
			"id":      ids[MethodSessionSteering],
			"result":  SessionSteeringResponse{Outcome: SessionSteeringInjected},
		},
		{
			"jsonrpc": "2.0",
			"id":      ids[MethodSessionPrompt],
			"result":  PromptResponse{StopReason: "end_turn"},
		},
	}
	frames := make([]any, 0, len(messages))
	if batch {
		frames = append(frames, messages)
	} else {
		for _, message := range messages {
			frames = append(frames, message)
		}
	}
	for _, frame := range frames {
		raw, err := json.Marshal(frame)
		if err != nil {
			return fmt.Errorf("encode response: %w", err)
		}
		if _, err := peer.Write(append(raw, '\n')); err != nil {
			return err
		}
	}
	return nil
}

func TestDispatchMayHaveCommittedClassifiesCompletedResponses(t *testing.T) {
	t.Parallel()

	if DispatchMayHaveCommitted(&acpsdk.RequestError{Code: -32000, Message: "rejected"}) {
		t.Fatal("peer RequestError classified as ambiguous")
	}
	if !DispatchMayHaveCommitted(&acpsdk.ResponseDecodeError{Err: errors.New("bad result")}) {
		t.Fatal("successful undecodable response classified as retry-safe")
	}
}

func TestIsConnectionErrorUsesSDKTransportClassification(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "connection closed", err: acpsdk.ErrConnectionClosed, want: true},
		{name: "peer closed", err: acpsdk.ErrPeerClosed, want: true},
		{
			name: "wrapped transport read",
			err: fmt.Errorf("wait for peer: %w", &acpsdk.TransportError{
				Op:    acpsdk.TransportOperationRead,
				Cause: errors.New("read failed"),
			}),
			want: true,
		},
		{
			name: "wrapped transport write",
			err: fmt.Errorf("send prompt: %w", &acpsdk.TransportError{
				Op:    acpsdk.TransportOperationWrite,
				Cause: errors.New("write failed"),
			}),
			want: true,
		},
		{name: "ordinary product error", err: errors.New("model backend reported broken pipe"), want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := IsConnectionError(test.err); got != test.want {
				t.Fatalf("IsConnectionError(%v) = %v, want %v", test.err, got, test.want)
			}
		})
	}
}

func TestSubmissionProvenNotStartedRequiresSDKClassification(t *testing.T) {
	t.Parallel()

	clientSide, peerSide := net.Pipe()
	acpClient, err := NewStreamClient(clientSide, clientSide, Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := acpClient.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = peerSide.Close()

	_, err = acpClient.PreparePromptParts("session-1", []json.RawMessage{mustMarshalRaw(TextContent{Type: "text", Text: "work"})}, nil)
	if err == nil {
		t.Fatal("PreparePromptParts() error = nil for closed connection")
	}
	if !SubmissionProvenNotStarted(err) {
		t.Fatalf("SubmissionProvenNotStarted(%v) = false, want SDK pre-write proof", err)
	}
	if SubmissionProvenNotStarted(errors.New("connection closed")) {
		t.Fatal("unclassified connection error treated as retry-safe")
	}
}

func TestCancelUsesSDKNotificationContract(t *testing.T) {
	t.Parallel()

	clientSide, peerSide := net.Pipe()
	defer peerSide.Close()
	acpClient, err := NewStreamClient(clientSide, clientSide, Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer acpClient.Close(context.Background())

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cancelErr := make(chan error, 1)
	go func() { cancelErr <- acpClient.Cancel(ctx, "session-1") }()

	var notification struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	scanner := bufio.NewScanner(peerSide)
	if !scanner.Scan() {
		t.Fatal("peer received no cancellation notification")
	}
	if err := json.Unmarshal(scanner.Bytes(), &notification); err != nil {
		t.Fatalf("decode cancellation notification: %v", err)
	}
	if notification.Method != acpsdk.AgentMethodSessionCancel {
		t.Fatalf("cancel method = %q, want %q", notification.Method, acpsdk.AgentMethodSessionCancel)
	}
	var req acpsdk.CancelNotification
	if err := json.Unmarshal(notification.Params, &req); err != nil {
		t.Fatalf("decode SDK cancel params: %v", err)
	}
	if req.SessionId != "session-1" {
		t.Fatalf("cancel sessionId = %q, want session-1", req.SessionId)
	}
	if err := <-cancelErr; err != nil {
		t.Fatalf("Cancel() error = %v", err)
	}
}

func TestDefaultPermissionPolicyUsesOfferedRejection(t *testing.T) {
	t.Parallel()

	c := &Client{}
	request := validPermissionRequest()
	result, rpcErr := c.handleRequest(t.Context(), MethodSessionReqPermission, mustMarshalRaw(request))
	if rpcErr != nil || result.(RequestPermissionResponse).Outcome.Cancelled == nil {
		t.Fatalf("allow-only permission response = %#v, %v", result, rpcErr)
	}
	request.Options = append(request.Options, acpsdk.PermissionOption{OptionId: "deny", Name: "Deny", Kind: acpsdk.PermissionOptionKindRejectOnce})
	result, rpcErr = c.handleRequest(t.Context(), MethodSessionReqPermission, mustMarshalRaw(request))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	response := result.(RequestPermissionResponse)
	if response.Outcome.Selected == nil || response.Outcome.Selected.OptionId != "deny" {
		t.Fatalf("permission response = %#v", result)
	}
}

func TestPermissionRequestRejectsMalformedStandardOption(t *testing.T) {
	t.Parallel()

	client := &Client{}
	_, rpcErr := client.handleRequest(
		context.Background(),
		MethodSessionReqPermission,
		json.RawMessage(`{"sessionId":"session-1","toolCall":{"toolCallId":"call-1"},"options":[{"optionId":"allow_once","name":"Allow once"}]}`),
	)
	if rpcErr == nil || rpcErr.Code != -32602 {
		t.Fatalf("permission request error = %#v, want invalid params for missing standard kind", rpcErr)
	}
}

func TestPermissionRequestRejectsMissingStandardFields(t *testing.T) {
	t.Parallel()

	client := &Client{}
	_, rpcErr := client.handleRequest(context.Background(), MethodSessionReqPermission, json.RawMessage(`{}`))
	if rpcErr == nil || rpcErr.Code != -32602 {
		t.Fatalf("permission request error = %#v, want invalid params for missing standard fields", rpcErr)
	}
}

func TestPermissionRequestRejectsAmbiguousOrNonstandardOptionsBeforeCallback(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"unknown kind":   `{"sessionId":"session-1","toolCall":{"toolCallId":"call-1"},"options":[{"optionId":"allow_once","name":"Allow once","kind":"vendor_custom"}]}`,
		"uppercase kind": `{"sessionId":"session-1","toolCall":{"toolCallId":"call-1"},"options":[{"optionId":"allow_once","name":"Allow once","kind":"ALLOW_ONCE"}]}`,
		"spaced kind":    `{"sessionId":"session-1","toolCall":{"toolCallId":"call-1"},"options":[{"optionId":"allow_once","name":"Allow once","kind":" allow_once "}]}`,
		"duplicate id":   `{"sessionId":"session-1","toolCall":{"toolCallId":"call-1"},"options":[{"optionId":"same","name":"Allow","kind":"allow_once"},{"optionId":"same","name":"Reject","kind":"reject_once"}]}`,
		"blank id":       `{"sessionId":"session-1","toolCall":{"toolCallId":"call-1"},"options":[{"optionId":" ","name":"Allow","kind":"allow_once"}]}`,
		"spaced id":      `{"sessionId":"session-1","toolCall":{"toolCallId":"call-1"},"options":[{"optionId":" allow_once ","name":"Allow","kind":"allow_once"}]}`,
	}
	for name, raw := range tests {
		t.Run(name, func(t *testing.T) {
			calls := 0
			client := &Client{cfg: Config{OnPermissionRequest: func(context.Context, RequestPermissionRequest) (RequestPermissionResponse, error) {
				calls++
				return RequestPermissionResponse{}, nil
			}}}
			_, rpcErr := client.handleRequest(context.Background(), MethodSessionReqPermission, json.RawMessage(raw))
			if rpcErr == nil || rpcErr.Code != -32602 {
				t.Fatalf("permission request error = %#v, want invalid params", rpcErr)
			}
			if calls != 0 {
				t.Fatalf("permission callback calls = %d, want zero", calls)
			}
		})
	}
}

func TestPermissionHandlerErrorUsesInternalErrorCode(t *testing.T) {
	t.Parallel()

	client := &Client{cfg: Config{OnPermissionRequest: func(context.Context, RequestPermissionRequest) (RequestPermissionResponse, error) {
		return RequestPermissionResponse{}, errors.New("permission backend unavailable")
	}}}
	_, rpcErr := client.handleRequest(context.Background(), MethodSessionReqPermission, mustMarshalRaw(validPermissionRequest()))
	if rpcErr == nil {
		t.Fatal("permission handler error = nil")
		return
	}
	if rpcErr.Code != -32603 {
		t.Fatalf("permission handler code = %d, want -32603", rpcErr.Code)
	}
}

func TestClientRejectsWrongACPMessageDirection(t *testing.T) {
	t.Parallel()

	clientSide, peerSide := net.Pipe()
	permissionCalls := 0
	updateCalls := 0
	updateObserved := make(chan struct{}, 1)
	acpClient, err := NewStreamClient(clientSide, clientSide, Config{
		OnPermissionRequest: func(context.Context, RequestPermissionRequest) (RequestPermissionResponse, error) {
			permissionCalls++
			return RequestPermissionResponse{Outcome: acpsdk.NewRequestPermissionOutcomeSelected("allow_once")}, nil
		},
		OnUpdate: func(UpdateEnvelope) {
			updateCalls++
			updateObserved <- struct{}{}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer acpClient.Close(context.Background())
	peer, err := acpsdk.NewConnectionWithOptions(nil, peerSide, peerSide, acpsdk.ConnectionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := peer.SendNotification(ctx, MethodSessionReqPermission, validPermissionRequest()); err != nil {
		t.Fatalf("request_permission notification error = %v", err)
	}
	update := SessionNotification{
		SessionID: "session-1",
		Update: mustMarshalRaw(ContentChunk{
			SessionUpdate: UpdateAgentMessage,
			MessageID:     "message-1",
			Content:       mustMarshalRaw(TextContent{Type: "text", Text: "progress"}),
		}),
	}
	if err := peer.SendNotification(ctx, MethodSessionUpdate, update); err != nil {
		t.Fatalf("session/update notification error = %v", err)
	}
	select {
	case <-updateObserved:
	case <-ctx.Done():
		t.Fatal("timed out waiting for valid session/update notification")
	}
	if permissionCalls != 0 {
		t.Fatalf("permission calls after notification = %d, want 0", permissionCalls)
	}

	_, err = acpsdk.SendRequest[struct{}](peer, ctx, MethodSessionUpdate, update)
	var requestErr *acpsdk.RequestError
	if !errors.As(err, &requestErr) || requestErr.Code != -32601 {
		t.Fatalf("session/update request error = %v, want method not found", err)
	}
	if updateCalls != 1 {
		t.Fatalf("update calls after request = %d, want only the notification", updateCalls)
	}

	response, err := acpsdk.SendRequest[RequestPermissionResponse](peer, ctx, MethodSessionReqPermission, validPermissionRequest())
	if err != nil {
		t.Fatalf("request_permission request error = %v", err)
	}
	if response.Outcome.Selected == nil || response.Outcome.Selected.OptionId != "allow_once" {
		t.Fatalf("permission response = %#v", response)
	}
	if permissionCalls != 1 {
		t.Fatalf("permission calls after request = %d, want 1", permissionCalls)
	}
}

func TestSDKWireIngressPreservesStandardGrokToolLifecycle(t *testing.T) {
	t.Parallel()

	clientSide, peerSide := net.Pipe()
	updates := make(chan UpdateEnvelope, 2)
	acpClient, err := NewStreamClient(clientSide, clientSide, Config{
		OnUpdate: func(update UpdateEnvelope) { updates <- update },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer acpClient.Close(context.Background())
	peer, err := acpsdk.NewConnectionWithOptions(nil, peerSide, peerSide, acpsdk.ConnectionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	wire := []json.RawMessage{
		json.RawMessage(`{"sessionId":"grok-session","update":{"sessionUpdate":"tool_call","toolCallId":"list-1","title":"List \u0060docs\u0060","kind":"other","status":"in_progress","rawInput":{"variant":"ListDir","target_directory":"docs"},"content":[{"type":"content","content":{"type":"text","text":"listing docs"}}],"_meta":{"x.ai/tool":{"version":1,"name":"list_dir","kind":"list","namespace":"grok_build","label":"List Files","read_only":true,"input":{"directory":"docs"}}}}}`),
		json.RawMessage(`{"sessionId":"grok-session","update":{"sessionUpdate":"tool_call_update","toolCallId":"list-1","status":"completed"}}`),
	}
	for _, params := range wire {
		if err := peer.SendNotification(ctx, MethodSessionUpdate, params); err != nil {
			t.Fatalf("session/update notification error = %v", err)
		}
	}

	got := make([]UpdateEnvelope, 0, len(wire))
	for range wire {
		select {
		case update := <-updates:
			got = append(got, update)
		case <-ctx.Done():
			t.Fatal("timed out waiting for standard tool lifecycle")
		}
	}

	providerMeta := grokListMeta(true)
	providerMeta[xAIToolMetaKey].(map[string]any)["version"] = float64(1)
	expectedCall := NormalizeInboundUpdate(ToolCall{
		SessionUpdate: UpdateToolCall,
		ToolCallID:    "list-1",
		Title:         "List `docs`",
		Kind:          "other",
		Status:        "in_progress",
		RawInput:      map[string]any{"variant": "ListDir", "target_directory": "docs"},
		Content: []ToolCallContent{{
			Type:    "content",
			Content: map[string]any{"type": "text", "text": "listing docs"},
		}},
		Meta: providerMeta,
	}).(ToolCall)
	completed := "completed"
	expected := []UpdateEnvelope{
		{SessionID: "grok-session", Update: expectedCall},
		{SessionID: "grok-session", Update: ToolCallUpdate{
			SessionUpdate: UpdateToolCallState,
			ToolCallID:    "list-1",
			Status:        &completed,
		}},
	}
	for i := range expected {
		if got[i].SessionID != expected[i].SessionID || !reflect.DeepEqual(got[i].Update, expected[i].Update) {
			t.Fatalf("wire update %d = %#v, want %#v", i, got[i], expected[i])
		}
	}

	var rawCall map[string]any
	if err := json.Unmarshal(got[0].Raw, &rawCall); err != nil {
		t.Fatalf("decode retained raw tool call: %v", err)
	}
	if rawCall["title"] != "List `docs`" || rawCall["kind"] != "other" || !reflect.DeepEqual(rawCall["rawInput"], map[string]any{
		"variant": "ListDir", "target_directory": "docs",
	}) {
		t.Fatalf("retained raw tool call = %#v, want original standard fields", rawCall)
	}
	if update := got[1].Update.(ToolCallUpdate); update.Title != nil || update.Kind != nil || update.RawInput != nil {
		t.Fatalf("sparse terminal update = %#v, want omitted fields to remain absent", update)
	}
}

func TestSDKWireIngressRestoresMissingGrokExecuteKindWithoutExactIdentity(t *testing.T) {
	t.Parallel()

	clientSide, peerSide := net.Pipe()
	updates := make(chan UpdateEnvelope, 1)
	acpClient, err := NewStreamClient(clientSide, clientSide, Config{
		OnUpdate: func(update UpdateEnvelope) { updates <- update },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer acpClient.Close(context.Background())
	peer, err := acpsdk.NewConnectionWithOptions(nil, peerSide, peerSide, acpsdk.ConnectionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	wire := json.RawMessage(`{"sessionId":"grok-session","update":{"sessionUpdate":"tool_call","toolCallId":"execute-1","title":"run_terminal_command","rawInput":{"command":"git status --short"},"_meta":{"x.ai/tool":{"version":1,"name":"run_terminal_command","kind":"execute","namespace":"grok_build","label":"Run Command","read_only":false}}}}`)
	if err := peer.SendNotification(ctx, MethodSessionUpdate, wire); err != nil {
		t.Fatalf("session/update notification error = %v", err)
	}

	var got UpdateEnvelope
	select {
	case got = <-updates:
	case <-ctx.Done():
		t.Fatal("timed out waiting for Grok execute tool call")
	}
	call, ok := got.Update.(ToolCall)
	if !ok {
		t.Fatalf("wire update = %T, want ToolCall", got.Update)
	}
	rawInput, _ := call.RawInput.(map[string]any)
	if call.Kind != eventstream.ToolKindExecute || call.Title != "run_terminal_command" || rawInput["command"] != "git status --short" {
		t.Fatalf("normalized Grok execute call = %#v", call)
	}
	if exactName := acpmeta.ToolName(call.Meta); exactName != "" {
		t.Fatalf("runtime exact tool name = %q, want provider name to remain presentation-only evidence", exactName)
	}
	var rawCall map[string]any
	if err := json.Unmarshal(got.Raw, &rawCall); err != nil {
		t.Fatalf("decode retained raw execute call: %v", err)
	}
	if _, present := rawCall["kind"]; present {
		t.Fatalf("retained raw execute call = %#v, want original missing standard kind", rawCall)
	}
}

func TestSDKWireIngressPreservesOrderedIdenticalAssistantDeltas(t *testing.T) {
	t.Parallel()

	clientSide, peerSide := net.Pipe()
	updates := make(chan UpdateEnvelope, 3)
	acpClient, err := NewStreamClient(clientSide, clientSide, Config{
		OnUpdate: func(update UpdateEnvelope) { updates <- update },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer acpClient.Close(context.Background())
	peer, err := acpsdk.NewConnectionWithOptions(nil, peerSide, peerSide, acpsdk.ConnectionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, text := range []string{"ha", "ha", "!"} {
		params := json.RawMessage(`{"sessionId":"child-session","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":` + string(mustMarshalRaw(text)) + `}}}`)
		if err := peer.SendNotification(ctx, MethodSessionUpdate, params); err != nil {
			t.Fatalf("session/update notification error = %v", err)
		}
	}

	var got []string
	for range 3 {
		select {
		case envelope := <-updates:
			chunk, ok := envelope.Update.(ContentChunk)
			if !ok {
				t.Fatalf("wire update = %T, want ContentChunk", envelope.Update)
			}
			if chunk.MessageID != "" {
				t.Fatalf("message id = %q, want real Grok omission preserved", chunk.MessageID)
			}
			var content TextChunk
			if err := json.Unmarshal(chunk.Content, &content); err != nil {
				t.Fatalf("decode assistant chunk content: %v", err)
			}
			got = append(got, content.Text)
		case <-ctx.Done():
			t.Fatal("timed out waiting for assistant deltas")
		}
	}
	if !reflect.DeepEqual(got, []string{"ha", "ha", "!"}) {
		t.Fatalf("assistant deltas = %#v, want ordered exact wire chunks", got)
	}
}

func TestConcurrentStderrTail(t *testing.T) {
	t.Parallel()

	client := &Client{}
	writer := stderrBufferWriter{client: client}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = writer.Write([]byte("diagnostic\n"))
			_ = client.StderrTail(128)
		}()
	}
	wg.Wait()
	if client.StderrTail(128) == "" {
		t.Fatal("stderr tail is empty")
	}
}

func validPermissionRequest() RequestPermissionRequest {
	title := "Run command"
	kind := acpsdk.ToolKindExecute
	status := acpsdk.ToolCallStatusPending
	return RequestPermissionRequest{
		SessionId: "session-1",
		ToolCall: acpsdk.ToolCallUpdate{
			ToolCallId: "call-1",
			Title:      &title,
			Kind:       &kind,
			Status:     &status,
			RawInput:   map[string]any{"command": "pwd"},
		},
		Options: []acpsdk.PermissionOption{{
			OptionId: "allow_once",
			Name:     "Allow once",
			Kind:     acpsdk.PermissionOptionKindAllowOnce,
		}},
	}
}
