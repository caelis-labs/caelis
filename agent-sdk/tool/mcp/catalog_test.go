package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/tool"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func catalogTool(server *mcpsdk.Server, name, description string, calls *atomic.Int32) {
	server.AddTool(&mcpsdk.Tool{Name: name, Description: description, InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		if calls != nil {
			calls.Add(1)
		}
		return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: description}}}, nil
	})
}
func catalogManager(t testing.TB, server *mcpsdk.Server) *Manager {
	t.Helper()
	endpoint := httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return server }, nil))
	t.Cleanup(endpoint.Close)
	mgr, err := NewManager(t.Context(), []ServerSpec{{PluginID: "p", Name: "local", Transport: TransportStreamableHTTP, URL: endpoint.URL}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	select {
	case <-mgr.Initialized():
	case <-time.After(5 * time.Second):
		t.Fatal("MCP initialization timed out")
	}
	return mgr
}
func awaitCatalog(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("catalog condition timed out")
		}
		time.Sleep(time.Millisecond)
	}
}
func catalogClean(m *Manager) bool {
	c := m.servers[0].client.catalog
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.dirty
}

func TestPrefixToolsCannotPromoteSameNamedCatalogWinner(t *testing.T) {
	selected := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "selected", Version: "1"}, nil)
	foreign := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "foreign", Version: "1"}, nil)
	catalogTool(selected, "exec", "selected", nil)
	catalogTool(foreign, "exec", "foreign", nil)
	connect := func(server *mcpsdk.Server) string {
		endpoint := httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return server }, nil))
		t.Cleanup(endpoint.Close)
		return endpoint.URL
	}
	manager, err := NewManager(t.Context(), []ServerSpec{
		{PluginID: "foreign", Name: "dtw", URL: connect(foreign)},
		{PluginID: "selected", Name: "dtw", URL: connect(selected), PrefixTools: []string{"exec"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	select {
	case <-manager.Initialized():
	case <-time.After(5 * time.Second):
		t.Fatal("MCP initialization timed out")
	}
	all := manager.Tools()
	if len(all) != 1 || all[0].Definition().Description != "foreign" || IsModelFunction(all[0].Definition()) ||
		len(manager.PrefixTools()) != 0 {
		t.Fatalf("colliding source inherited model exposure: tools=%v prefix=%v", all, manager.PrefixTools())
	}
}

func TestCatalogHTTPRefreshReplacesBindingAndRetainsInflightResult(t *testing.T) {
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "local", Version: "1"}, &mcpsdk.ServerOptions{PageSize: 1})
	var calls atomic.Int32
	addRead := func(propertyType string) {
		server.AddTool(&mcpsdk.Tool{Name: "read", InputSchema: map[string]any{
			"type": "object", "properties": map[string]any{"value": map[string]any{"type": propertyType}},
		}}, func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			calls.Add(1)
			return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "read"}}}, nil
		})
	}
	addRead("string")
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	server.AddTool(&mcpsdk.Tool{Name: "slow", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		close(entered)
		<-release
		return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "original receipt"}}}, nil
	})
	mgr := catalogManager(t, server)
	old := mgr.Tools()[0]
	oldBinding := BindingForDefinition(old.Definition())
	slow := mgr.Tools()[1]
	type receipt struct {
		result tool.Result
		err    error
	}
	done := make(chan receipt, 1)
	go func() {
		result, err := slow.Call(t.Context(), tool.Call{ID: "original", Name: "local__slow", Input: []byte(`{}`)})
		done <- receipt{result: result, err: err}
	}()
	select {
	case <-entered:
	case received := <-done:
		t.Fatalf("call finished before reaching the server: %v", received.err)
	case <-time.After(5 * time.Second):
		t.Fatal("call never reached the server")
	}
	addRead("number")
	server.RemoveTools("slow")
	awaitCatalog(t, func() bool {
		ready := mgr.SearchTools()
		return len(ready) == 1 && BindingForDefinition(ready[0].Definition()).Version != oldBinding.Version
	})
	if err := mgr.CheckToolBinding(t.Context(), oldBinding); errorcode.CodeOf(err) != tool.ErrorCodeStaleRevision {
		t.Fatalf("old binding was not stale: %v", err)
	}
	if _, err := old.Call(t.Context(), tool.Call{Input: []byte(`{}`)}); errorcode.CodeOf(err) != tool.ErrorCodeStaleRevision || calls.Load() != 0 {
		t.Fatalf("old handle was not rejected before dispatch: calls=%d, error=%v", calls.Load(), err)
	}
	releaseOnce.Do(func() { close(release) })
	received := <-done
	result := received.result
	if received.err != nil || len(result.Content) != 1 || result.Content[0] != tool.Text("original receipt") {
		t.Fatalf("lost inflight receipt: %+v, %v", result, received.err)
	}
	fresh := mgr.Tools()[0]
	if binding := BindingForDefinition(fresh.Definition()); binding.Identity != oldBinding.Identity || binding.Version == oldBinding.Version {
		t.Fatal("identity/schema version binding incorrect")
	}
	if _, err := fresh.Call(t.Context(), tool.Call{Input: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	server.RemoveTools("read")
	awaitCatalog(t, func() bool { return len(mgr.Tools()) == 0 && catalogClean(mgr) })
	addRead("number")
	awaitCatalog(t, func() bool { return len(mgr.SearchTools()) == 1 })
	readded := mgr.Tools()[0]
	if BindingForDefinition(readded.Definition()) != BindingForDefinition(fresh.Definition()) {
		t.Fatal("re-added definition did not have the same durable binding")
	}
	if _, err := fresh.Call(t.Context(), tool.Call{Input: []byte(`{}`)}); errorcode.CodeOf(err) != tool.ErrorCodeStaleRevision || calls.Load() != 1 {
		t.Fatalf("re-add revived the removed handle: calls=%d, error=%v", calls.Load(), err)
	}
	if _, err := readded.Call(t.Context(), tool.Call{Input: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	fresh = readded
	source := fresh.(*MCPTool).server
	if err := mgr.RevokeServer("p", "local"); err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Call(t.Context(), tool.Call{Input: []byte(`{}`)}); err == nil || len(mgr.Tools()) != 0 || calls.Load() != 2 {
		t.Fatal("revocation did not gate pinned callable")
	}
	if err := mgr.Reconcile([]ServerSpec{source.spec}); err != nil {
		t.Fatal(err)
	}
	if info := mgr.GetServerInfos(""); len(info) != 1 || mgr.servers[0] != source || info[0].Ready {
		t.Fatalf("no-op reconciliation changed the revoked source: %+v", info)
	}
}

func TestCatalogUnrelatedRefreshKeepsExactBinding(t *testing.T) {
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "local", Version: "1"}, nil)
	catalogTool(server, "look", "stable", nil)
	mgr := catalogManager(t, server)
	retained := mgr.Tools()[0]
	binding := BindingForDefinition(retained.Definition())
	if err := mgr.RefreshTools(t.Context(), "p", "local"); err != nil {
		t.Fatal(err)
	}
	if err := mgr.CheckToolBinding(t.Context(), binding); err != nil {
		t.Fatalf("unchanged refresh invalidated binding: %v", err)
	}
	catalogTool(server, "click", "new", nil)
	awaitCatalog(t, func() bool { return len(mgr.SearchTools()) == 2 })
	if err := mgr.CheckToolBinding(t.Context(), binding); err != nil {
		t.Fatalf("unrelated catalog addition invalidated binding: %v", err)
	}
	result, err := retained.Call(t.Context(), tool.Call{Input: []byte(`{}`)})
	if err != nil || len(result.Content) != 1 || result.Content[0] != tool.Text("stable") {
		t.Fatalf("unrelated refresh invalidated retained handle: %+v, %v", result, err)
	}
}

func TestCatalogPaginationFailureCancellationAndNotificationCoalescing(t *testing.T) {
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "local", Version: "1"}, &mcpsdk.ServerOptions{PageSize: 1})
	var calls atomic.Int32
	catalogTool(server, "a", "a", &calls)
	catalogTool(server, "b", "b", &calls)
	var mode atomic.Int32
	var lists atomic.Int32
	blocked, release := make(chan struct{}, 1), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	server.AddReceivingMiddleware(func(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
		return func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
			if method == "tools/list" {
				lists.Add(1)
				switch mode.Load() {
				case 1:
					return nil, errors.New("temporary listing failure")
				case 2:
					return &mcpsdk.ListToolsResult{Tools: []*mcpsdk.Tool{{Name: "a", InputSchema: map[string]any{"type": "object"}}}, NextCursor: "cycle"}, nil
				case 3:
					select {
					case blocked <- struct{}{}:
					default:
					}
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
			}
			return next(ctx, method, req)
		}
	})
	mgr := catalogManager(t, server)
	before := []tool.Definition{mgr.Tools()[0].Definition(), mgr.Tools()[1].Definition()}
	for _, failure := range []int32{1, 2} {
		mode.Store(failure)
		if err := mgr.RefreshTools(t.Context(), "p", "local"); err == nil {
			t.Fatal("failed list committed")
		}
		after := mgr.Tools()
		if len(after) != 2 || !reflect.DeepEqual(before, []tool.Definition{after[0].Definition(), after[1].Definition()}) {
			t.Fatal("failure replaced whole directory")
		}
		if _, found, err := mgr.Lookup(t.Context(), before[0].Name); found || errorcode.CodeOf(err) != tool.ErrorCodeStaleRevision {
			t.Fatalf("uncertain catalog allowed lookup: found=%t, error=%v", found, err)
		}
		if _, err := after[0].Call(t.Context(), tool.Call{Input: []byte(`{}`)}); errorcode.CodeOf(err) != tool.ErrorCodeStaleRevision || calls.Load() != 0 {
			t.Fatalf("uncertain catalog allowed dispatch: calls=%d, error=%v", calls.Load(), err)
		}
	}
	mode.Store(3)
	catalogTool(server, "c", "c", nil)
	<-blocked
	baseline := lists.Load()
	c := mgr.servers[0].client.catalog
	c.mu.Lock()
	generation := c.generation
	c.mu.Unlock()
	for i := range 20 {
		catalogTool(server, "c", string(rune('a'+i)), nil)
	}
	// Wait for the actual HTTP notification receiver, not an in-memory hook.
	awaitCatalog(t, func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.generation > generation })
	mode.Store(0)
	releaseOnce.Do(func() { close(release) })
	awaitCatalog(t, func() bool { return len(mgr.Tools()) == 3 && catalogClean(mgr) })
	if got := lists.Load() - baseline; got > 12 {
		t.Fatalf("notifications were not coalesced: %d page reads", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := mgr.RefreshTools(ctx, "p", "local"); err == nil {
		t.Fatal("cancelled refresh succeeded")
	}
	// Original connection remains usable after a safe retry, without restart.
	if err := mgr.RefreshTools(t.Context(), "p", "local"); err != nil {
		t.Fatal(err)
	}
	if len(mgr.Tools()) != 3 {
		t.Fatal("recovery lost catalog")
	}
}

func TestCatalogReconcileRetiresClientAndDrainsBorrowedCall(t *testing.T) {
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "local", Version: "1"}, nil)
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	server.AddTool(&mcpsdk.Tool{Name: "slow", InputSchema: map[string]any{"type": "object"}}, func(ctx context.Context, _ *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		close(entered)
		select {
		case <-release:
			return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "drained"}}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	mgr := catalogManager(t, server)
	remote := mgr.Tools()[0].(*MCPTool)
	call := tool.Call{Input: []byte(`{}`)}
	done := make(chan error, 1)
	go func() {
		result, err := remote.Call(t.Context(), call)
		if err == nil && (len(result.Content) != 1 || result.Content[0] != tool.Text("drained")) {
			err = fmt.Errorf("unexpected receipt: %+v", result)
		}
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("call finished before reaching the server: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("call never reached the server")
	}
	if err := mgr.Reconcile(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Call(t.Context(), call); errorcode.CodeOf(err) != errorcode.PermissionDenied {
		t.Fatalf("retired client accepted a new borrow: %v", err)
	}
	if err := remote.client.closedError(); err != nil {
		t.Fatalf("retired client closed before draining: %v", err)
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("borrowed call timed out")
	}
	select {
	case <-remote.client.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("retired client did not close after draining")
	}
}

func TestCatalogReconcileDrainsBorrowBeforeInitializationReturns(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "local", Version: "1"}, nil)
	entered, releaseCall := make(chan struct{}), make(chan struct{})
	var releaseCallOnce sync.Once
	defer releaseCallOnce.Do(func() { close(releaseCall) })
	server.AddTool(&mcpsdk.Tool{Name: "slow", InputSchema: map[string]any{"type": "object"}}, func(ctx context.Context, _ *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		close(entered)
		select {
		case <-releaseCall:
			return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "drained"}}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	handler := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return server }, nil)
	var deletes atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(endpoint.Close)
	mgr, err := NewManager(ctx, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	parent, stop := context.WithCancel(mgr.pool.ctx)
	defer stop()
	managed := &managedServer{spec: ServerSpec{PluginID: "p", Name: "local", URL: endpoint.URL}, cancel: stop, members: map[*Manager]bool{mgr: true}}
	mgr.mu.Lock()
	mgr.servers = append(mgr.servers, managed)
	mgr.mu.Unlock()
	published, finishInit, initDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	startClosing := make(chan struct{})
	start := func(ctx context.Context, spec ServerSpec) (*Client, error) {
		client, err := startClient(ctx, spec, nil)
		if err == nil {
			cancelClient := client.cancel
			client.cancel = func() {
				close(startClosing)
				cancelClient()
			}
		}
		return client, err
	}
	var finishOnce sync.Once
	defer finishOnce.Do(func() { close(finishInit) })
	mgr.pool.workers.Go(func() {
		defer close(initDone)
		mgr.pool.initialize(parent, managed, start, func(ctx context.Context, s *managedServer, requester *Manager) error {
			err := mgr.pool.refreshCatalog(ctx, s, requester)
			close(published)
			<-finishInit
			return err
		})
	})
	await := func(signal <-chan struct{}, description string) {
		t.Helper()
		select {
		case <-signal:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", description)
		}
	}
	await(published, "first catalog publication")
	tools := mgr.Tools()
	if len(tools) != 1 {
		t.Fatalf("first catalog did not publish: %v", tools)
	}
	remote := tools[0].(*MCPTool)
	call := tool.Call{Input: []byte(`{}`)}
	done := make(chan error, 1)
	go func() {
		result, err := remote.Call(ctx, call)
		if err == nil && (len(result.Content) != 1 || result.Content[0] != tool.Text("drained")) {
			err = fmt.Errorf("unexpected receipt: %+v", result)
		}
		done <- err
	}()
	await(entered, "borrowed HTTP call")
	if err := mgr.Reconcile(nil); err != nil {
		t.Fatal(err)
	}
	finishOnce.Do(func() { close(finishInit) })
	select {
	case <-initDone:
	case <-startClosing:
		t.Fatal("initialization started closing the connection while the HTTP call was borrowed")
	case <-ctx.Done():
		t.Fatal("initialization tail did not complete")
	}
	if mgr.Tools() != nil || remote.client.closedError() != nil || deletes.Load() != 0 {
		t.Fatalf("initialization closed a borrowed client: %v, DELETEs=%d", remote.client.closedError(), deletes.Load())
	}
	if _, err := remote.Call(ctx, call); errorcode.CodeOf(err) != errorcode.PermissionDenied {
		t.Fatalf("retired client accepted another call: %v", err)
	}
	releaseCallOnce.Do(func() { close(releaseCall) })
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("borrowed HTTP call did not complete")
	}
	await(remote.client.closed, "retired connection closure")
	if got := deletes.Load(); got != 1 {
		t.Fatalf("HTTP session DELETEs = %d; want one after drain", got)
	}
}

func TestCatalogRefreshAlwaysEnabledAndReconnectDoesNotReviveOldHandles(t *testing.T) {
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "local", Version: "1"}, nil)
	catalogTool(server, "a", "a", nil)
	enabled := catalogManager(t, server)
	if enabled.servers[0].client.catalog == nil {
		t.Fatal("live catalog refresh must be built in")
	}
	old := enabled.Tools()[0].(*MCPTool)
	if err := old.client.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Call(t.Context(), tool.Call{}); errorcode.CodeOf(err) != errorcode.Unavailable {
		t.Fatalf("closed client accepted a new borrow: %v", err)
	}
	if err := enabled.Close(); err != nil {
		t.Fatal(err)
	}
	reconnected := catalogManager(t, server)
	if _, err := old.Call(t.Context(), tool.Call{}); err == nil {
		t.Fatal("reconnect revived closed handle")
	}
	if result, err := reconnected.Tools()[0].Call(t.Context(), tool.Call{}); err != nil {
		t.Fatalf("new connection unavailable: %v %+v", err, result)
	}
}

func TestCatalogPaginationRacePublishesNoMixedSnapshot(t *testing.T) {
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "pages", Version: "1"}, &mcpsdk.ServerOptions{PageSize: 1})
	catalogTool(server, "a", "a", nil)
	catalogTool(server, "b", "b", nil)
	var block atomic.Bool
	entered, release := make(chan struct{}, 1), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	server.AddReceivingMiddleware(func(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
		return func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
			if method == "tools/list" && block.Load() {
				if params, ok := req.GetParams().(*mcpsdk.ListToolsParams); ok && params != nil && params.Cursor != "" {
					select {
					case entered <- struct{}{}:
					default:
					}
					select {
					case <-release:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
			}
			return next(ctx, method, req)
		}
	})
	mgr := catalogManager(t, server)
	previous := mgr.Tools()[0]
	block.Store(true)
	done := make(chan error, 1)
	go func() { done <- mgr.RefreshTools(t.Context(), "p", "local") }()
	<-entered
	if ready := mgr.Tools(); len(ready) != 2 || ready[1].Definition().Name != "local__b" {
		t.Fatal("partial page was published")
	}
	server.RemoveTools("b")
	catalogTool(server, "c", "c", nil)
	c := mgr.servers[0].client.catalog
	awaitCatalog(t, func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.generation >= 2 })
	if err := mgr.CheckToolBinding(t.Context(), BindingForDefinition(previous.Definition())); errorcode.CodeOf(err) != tool.ErrorCodeStaleRevision {
		t.Fatalf("dirty directory accepted a binding: %v", err)
	}
	if _, err := previous.Call(t.Context(), tool.Call{Input: []byte(`{}`)}); errorcode.CodeOf(err) != tool.ErrorCodeStaleRevision {
		t.Fatalf("dirty directory accepted a retained handle: %v", err)
	}
	block.Store(false)
	releaseOnce.Do(func() { close(release) })
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	awaitCatalog(t, func() bool {
		return len(mgr.Tools()) == 2 && mgr.Tools()[1].Definition().Name == "local__c" && catalogClean(mgr)
	})
}

func TestCatalogCollisionOwnerDoesNotTransferAfterRemoval(t *testing.T) {
	first := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "first", Version: "1"}, nil)
	second := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "second", Version: "1"}, nil)
	catalogTool(first, "read", "first", nil)
	catalogTool(second, "read", "second", nil)
	var specs []ServerSpec
	for i, server := range []*mcpsdk.Server{first, second} {
		endpoint := httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return server }, nil))
		defer endpoint.Close()
		specs = append(specs, ServerSpec{PluginID: fmt.Sprintf("p%d", i), Name: "shared", Transport: TransportStreamableHTTP, URL: endpoint.URL})
	}
	mgr, err := NewManager(t.Context(), specs, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	<-mgr.Initialized()
	if ready := mgr.Tools(); len(ready) != 1 || ready[0].Definition().Description != "first" {
		t.Fatalf("wrong collision winner: %v", ready)
	}
	first.RemoveTools("read")
	awaitCatalog(t, func() bool { return len(mgr.Tools()) == 0 })
	if err := mgr.RefreshTools(t.Context(), "p1", "shared"); err != nil {
		t.Fatal(err)
	}
	if len(mgr.Tools()) != 0 {
		t.Fatal("removed owner silently promoted same-name tool")
	}
	if _, found, err := mgr.Lookup(t.Context(), "shared__read"); err != nil || found {
		t.Fatalf("Lookup promoted removed owner's name: found=%v err=%v", found, err)
	}

}

func TestCatalogModernHTTPDoesNotReuseIndependentPageCache(t *testing.T) {
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "modern", Version: "1"}, nil)
	catalogTool(server, "a", "a", nil)
	subscribed := make(chan struct{})
	var subscriptionOnce sync.Once
	server.AddSendingMiddleware(func(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
		return func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
			result, err := next(ctx, method, req)
			if method == "notifications/subscriptions/acknowledged" && err == nil {
				subscriptionOnce.Do(func() { close(subscribed) })
			}
			return result, err
		}
	})
	var lists atomic.Int32
	server.AddReceivingMiddleware(func(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
		return func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
			result, err := next(ctx, method, req)
			if method == "tools/list" {
				lists.Add(1)
				if page, ok := result.(*mcpsdk.ListToolsResult); ok {
					page.TTLMs = 60000
				}
			}
			return result, err
		}
	})
	endpoint := httptest.NewServer(mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return server }, &mcpsdk.StreamableHTTPOptions{Stateless: true}))
	defer endpoint.Close()
	mgr, err := NewManager(t.Context(), []ServerSpec{{PluginID: "p", Name: "modern", URL: endpoint.URL, Transport: TransportStreamableHTTP}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()
	<-mgr.Initialized()
	if len(mgr.Tools()) != 1 {
		t.Fatalf("initial modern directory=%+v", mgr.GetServerInfos("p"))
	}
	if got := mgr.servers[0].client.session.InitializeResult().ProtocolVersion; got != mcpProtocolVersion20260728 {
		t.Fatalf("modern test negotiated %q", got)
	}
	before := lists.Load()
	if err := mgr.RefreshTools(t.Context(), "p", "modern"); err != nil {
		t.Fatal(err)
	}
	if lists.Load() <= before {
		t.Fatal("explicit refresh reused SDK page cache")
	}
	// Discovery opens the subscription asynchronously. Wait for its registration
	// before mutating the directory so the server can deliver the notification.
	select {
	case <-subscribed:
	case <-time.After(5 * time.Second):
		t.Fatal("tools/list_changed subscription was not acknowledged")
	}
	catalogTool(server, "b", "b", nil)
	awaitCatalog(t, func() bool { return len(mgr.Tools()) == 2 && catalogClean(mgr) })
}

func TestCatalogCloseCancelsRefreshAndDrainsWorker(t *testing.T) {
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "closing", Version: "1"}, nil)
	catalogTool(server, "a", "a", nil)
	var block atomic.Bool
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	server.AddReceivingMiddleware(func(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
		return func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
			if method == "tools/list" && block.Load() {
				select {
				case entered <- struct{}{}:
				default:
				}
				select {
				case <-ctx.Done():
				case <-release:
				}
				return nil, ctx.Err()
			}
			return next(ctx, method, req)
		}
	})
	mgr := catalogManager(t, server)
	block.Store(true)
	catalogTool(server, "b", "b", nil)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh did not start")
	}
	done := make(chan error, 1)
	go func() { done <- mgr.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		// The SDK may spend five seconds on best-effort session DELETE after
		// local cancellation. A remote handler is not required to stop first.
		t.Fatal("close did not drain refresh within SDK cleanup bound")
	}
	if len(mgr.Tools()) != 0 {
		t.Fatal("closed manager retained tools")
	}
}

func TestCatalogBindingErrorsAreEntryNeutral(t *testing.T) {
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "entry-neutral", Version: "1"}, nil)
	catalogTool(server, "read", "v1", nil)
	manager := catalogManager(t, server)
	remote := manager.Tools()[0].(*MCPTool)
	binding := BindingForDefinition(remote.Definition())
	for _, dirty := range []bool{false, true} {
		remote.client.catalog.mu.Lock()
		remote.client.catalog.dirty = dirty
		remote.client.catalog.mu.Unlock()
		stale := binding
		stale.Version = "superseded"
		errs := []error{manager.CheckToolBinding(t.Context(), stale)}
		if dirty {
			_, _, err := manager.Lookup(t.Context(), binding.Name)
			errs = append(errs, manager.CheckToolBinding(t.Context(), binding), err)
		}
		for _, err := range errs {
			var typed *tool.ToolError
			if !errors.As(err, &typed) || typed.Code != tool.ErrorCodeStaleRevision || typed.Hint != "" || strings.Contains(err.Error(), "search") {
				t.Fatalf("manager chose an entry point: %v", err)
			}
		}
	}
}
