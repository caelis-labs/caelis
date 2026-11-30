package mcp

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func asyncTestClient(ctx context.Context, spec ServerSpec, listGate <-chan struct{}) (*Client, error) {
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: spec.PluginID, Version: "1"}, nil)
	mcpsdk.AddTool(server, &mcpsdk.Tool{Name: "echo", Description: spec.PluginID}, func(context.Context, *mcpsdk.CallToolRequest, map[string]any) (*mcpsdk.CallToolResult, any, error) {
		return &mcpsdk.CallToolResult{}, nil, nil
	})
	if listGate != nil {
		server.AddReceivingMiddleware(func(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
			return func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
				if method == "tools/list" {
					select {
					case <-listGate:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
				return next(ctx, method, req)
			}
		})
	}
	lifetime, cancel := context.WithCancel(context.Background())
	st, ct := mcpsdk.NewInMemoryTransports()
	if _, err := server.Connect(lifetime, st, nil); err != nil {
		cancel()
		return nil, err
	}
	sdk := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test", Version: "1"}, nil)
	session, err := connectWithTimeout(ctx, sdk, lifetime, cancel, ct, DefaultStartupTimeout)
	if err != nil {
		cancel()
		return nil, err
	}
	return &Client{spec: spec, session: session, cancel: cancel, closed: make(chan struct{}), catalog: newClientCatalog()}, nil
}

func TestManagerInitializesServersIndependentlyAndPublishesWholeLists(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		failures := make(chan ServerFailure, 3)
		specs := []ServerSpec{{PluginID: "p", Name: "slow"}, {PluginID: "p", Name: "fast"}, {PluginID: "p", Name: "broken"}}
		mgr, err := newManager(t.Context(), specs, func(ctx context.Context, spec ServerSpec) (*Client, error) {
			if spec.Name == "broken" {
				return nil, errors.New("private startup detail")
			}
			if spec.Name == "slow" {
				return asyncTestClient(ctx, spec, gate)
			}
			return asyncTestClient(ctx, spec, nil)
		}, func(f ServerFailure) { failures <- f })
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()
		synctest.Wait()
		if tools := mgr.Tools(); len(tools) != 1 || tools[0].Definition().Name != "fast__echo" {
			t.Fatalf("ready tools = %#v", tools)
		}
		if len(failures) != 1 {
			t.Fatalf("failures = %d", len(failures))
		}
		infos := mgr.GetServerInfos("p")
		for _, info := range infos {
			switch info.Name {
			case "fast":
				if info.Status != "running" || !slices.Equal(info.Tools, []string{"echo"}) || len(info.ToolDetails) != 1 || info.ToolDetails[0].Description != mgr.Tools()[0].Definition().Description {
					t.Fatalf("ready status differs from callable catalog: %#v", info)
				}
			case "slow", "broken":
				if len(info.Tools) != 0 || len(info.ToolDetails) != 0 {
					t.Fatalf("unready status published tool data: %#v", info)
				}
			}
		}
		close(gate)
		<-mgr.Initialized()
		if tools := mgr.Tools(); len(tools) != 2 {
			t.Fatalf("tools after full listing = %d", len(tools))
		}
	})
}

func TestPrefixInitializationSharesPendingConnectionAndLeavesDeferredIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		directGate, deferredGate := make(chan struct{}), make(chan struct{})
		var starts atomic.Int32
		pool := NewConnectionPool(t.Context())
		defer pool.Close()
		pool.start = func(ctx context.Context, spec ServerSpec) (*Client, error) {
			if spec.Name == "direct" {
				starts.Add(1)
				return asyncTestClient(ctx, spec, directGate)
			}
			return asyncTestClient(ctx, spec, deferredGate)
		}
		specs := []ServerSpec{
			{PluginID: "extension", Name: "direct", PrefixTools: []string{"echo"}},
			{PluginID: "extension", Name: "deferred"},
		}
		first, err := pool.NewManager(specs, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer first.Close()
		second, err := pool.NewManager(specs, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer second.Close()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		firstReady, secondReady := make(chan error, 1), make(chan error, 1)
		go func() { firstReady <- first.WaitForPrefixInitialization(ctx) }()
		go func() { secondReady <- second.WaitForPrefixInitialization(t.Context()) }()
		synctest.Wait()
		if len(firstReady) != 0 || len(secondReady) != 0 || starts.Load() != 1 {
			t.Fatal("both views must wait on the same direct source's initial catalog")
		}

		cancel()
		if err := <-firstReady; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled wait = %v", err)
		}
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		close(directGate)
		synctest.Wait()
		select {
		case err := <-secondReady:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("the remaining view is still waiting after the direct catalog settled")
		}
		direct := second.PrefixTools()
		if len(direct) != 1 || direct[0].Definition().Name != "direct__echo" || len(second.Tools()) != 1 {
			t.Fatalf("expected only the direct catalog at assembly: %v", direct)
		}
		close(deferredGate)
		<-second.Initialized()
		if len(second.Tools()) != 2 || len(second.PrefixTools()) != 1 {
			t.Fatal("deferred catalog did not become independently discoverable")
		}
	})
}

func TestManagerServerInitializationTimesOutAtThirtySeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failures := make(chan ServerFailure, 1)
		start := time.Now()
		mgr, err := newManager(t.Context(), []ServerSpec{{PluginID: "p", Name: "slow", PrefixTools: []string{"echo"}}}, func(ctx context.Context, _ ServerSpec) (*Client, error) { <-ctx.Done(); return nil, ctx.Err() }, func(f ServerFailure) { failures <- f })
		if err != nil {
			t.Fatal(err)
		}
		defer mgr.Close()
		synctest.Wait()
		if len(failures) != 0 {
			t.Fatal("server failed before timeout")
		}
		if err := mgr.WaitForPrefixInitialization(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := time.Since(start); got != 30*time.Second {
			t.Fatalf("timeout = %s", got)
		}
		if f := <-failures; !errors.Is(f.Err, context.DeadlineExceeded) {
			t.Fatalf("failure = %v", f.Err)
		}
		if len(mgr.Tools()) != 0 {
			t.Fatal("timed out server published tools")
		}
	})
}

func TestManagerCloseDrainsLateSuccessfulConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan *Client, 1)
		failures := make(chan ServerFailure, 1)
		mgr, err := newManager(t.Context(), []ServerSpec{{PluginID: "p", Name: "late"}}, func(ctx context.Context, spec ServerSpec) (*Client, error) {
			client, err := asyncTestClient(ctx, spec, nil)
			if err != nil {
				return nil, err
			}
			started <- client
			<-ctx.Done()
			return client, nil
		}, func(f ServerFailure) { failures <- f })
		if err != nil {
			t.Fatal(err)
		}
		client := <-started
		if err := mgr.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-client.closed:
		default:
			t.Fatal("late connection was not closed")
		}
		if len(mgr.Tools()) != 0 || len(failures) != 0 {
			t.Fatal("close published tools or cancellation notice")
		}
		if infos := mgr.GetServerInfos("p"); len(infos) != 1 || len(infos[0].Tools) != 0 || len(infos[0].ToolDetails) != 0 {
			t.Fatalf("closed manager retained public tool details: %#v", infos)
		}
		if err := mgr.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestManagerCollisionPriorityDoesNotFollowConnectionOrder(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(map[bool]string{false: "preferred_ready", true: "preferred_failed"}[fails], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := make(chan struct{})
				specs := []ServerSpec{{PluginID: "preferred", Name: "docs"}, {PluginID: "fallback", Name: "docs"}}
				mgr, err := newManager(t.Context(), specs, func(ctx context.Context, spec ServerSpec) (*Client, error) {
					if spec.PluginID == "preferred" {
						<-gate
						if fails {
							return nil, errors.New("failed")
						}
					}
					return asyncTestClient(ctx, spec, nil)
				}, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer mgr.Close()
				synctest.Wait()
				if len(mgr.Tools()) != 0 {
					t.Fatal("lower-priority tools published before collision ownership was known")
				}
				close(gate)
				<-mgr.Initialized()
				want := "preferred"
				if fails {
					want = "fallback"
				}
				ready := mgr.Tools()
				if len(ready) != 1 || ready[0].Definition().Metadata[MetadataPluginID] != want {
					t.Fatalf("winner=%#v want %s", ready, want)
				}
			})
		})
	}
}
