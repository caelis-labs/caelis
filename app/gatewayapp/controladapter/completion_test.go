package controladapter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/caelis-labs/caelis/agent-sdk/session"
	"github.com/caelis-labs/caelis/agent-sdk/skill"
	"github.com/caelis-labs/caelis/control/modelconfig"
	"github.com/caelis-labs/caelis/internal/kernel"
)

func TestWorkspaceFileCompletionContainsQuerySymlinks(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	for _, directory := range []string{filepath.Join(root, "nested"), filepath.Join(outside, "nested")} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{filepath.Join(root, "nested", "inside-sentinel.txt"), filepath.Join(outside, "nested", "outside-sentinel.txt")} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "external")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink("nested", filepath.Join(root, "internal")); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"external/nested/outside", "../nested/outside"} {
		got, err := completeWorkspaceFiles(t.Context(), root, query, 16)
		if err != nil || len(got) != 0 {
			t.Fatalf("query escaped workspace %q: %+v, %v", query, got, err)
		}
	}
	for _, query := range []string{"nested/inside", "internal/inside"} {
		got, err := completeWorkspaceFiles(t.Context(), root, query, 16)
		if err != nil || len(got) != 1 || filepath.Base(got[0].Path) != "inside-sentinel.txt" {
			t.Fatalf("owned query %q: %+v, %v", query, got, err)
		}
	}
	t.Run("directory exchange", func(t *testing.T) {
		selected, parked := filepath.Join(root, "selected"), filepath.Join(root, ".parked")
		if err := os.Mkdir(selected, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(selected, "inside-sentinel.txt"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(t.Context())
		done, failed := make(chan struct{}), make(chan error, 1)
		go func() {
			defer close(done)
			for ctx.Err() == nil {
				if err := os.Rename(selected, parked); err != nil {
					failed <- err
					return
				}
				if err := os.Symlink(filepath.Join(outside, "nested"), selected); err != nil {
					failed <- err
					return
				}
				runtime.Gosched()
				if err := os.Remove(selected); err != nil {
					failed <- err
					return
				}
				if err := os.Rename(parked, selected); err != nil {
					failed <- err
					return
				}
			}
		}()
		defer func() {
			stop()
			<-done
			select {
			case err := <-failed:
				t.Errorf("directory exchange fixture failed: %v", err)
			default:
			}
		}()
		for range 100 {
			got, err := completeWorkspaceFiles(t.Context(), root, "selected/sentinel", 16)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range got {
				if filepath.Base(item.Path) == "outside-sentinel.txt" {
					t.Fatalf("directory exchange escaped rooted observation: %+v", got)
				}
			}
		}
	})
}

func TestCompleteModelSpeedModesOffersFastOnlyForSupportedGPT(t *testing.T) {
	t.Parallel()

	configs := map[string]ModelConfig{
		"openai/gpt-6-sol":   {Provider: "openai", Model: "gpt-6-sol"},
		"openai/gpt-6-astra": {Provider: "openai", Model: "gpt-6-astra"},
		"openai/gpt-5.5-pro": {Provider: "openai", Model: "gpt-5.5-pro"},
	}
	driver := &assembler{deps: &runtimeDeps{Model: ModelRuntimeDeps{
		ConfigFn: func(alias string) (ModelConfig, bool) {
			config, ok := configs[alias]
			return config, ok
		},
		ListChoicesFn: func(context.Context, session.SessionRef) ([]ModelChoice, error) {
			return []ModelChoice{
				{ID: "openai/gpt-6-sol", Alias: "openai/gpt-6-sol", ReasoningLevels: []string{"xhigh"}},
				{ID: "openai/gpt-6-astra", Alias: "openai/gpt-6-astra", ReasoningLevels: []string{"xhigh"}},
				{ID: "openai/gpt-5.5-pro", Alias: "openai/gpt-5.5-pro", ReasoningLevels: []string{"xhigh"}},
			}, nil
		},
	}}}

	fast, err := driver.CompleteSlashArg(context.Background(), "model openai/gpt-6-sol xhigh", "", 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(fast) != 2 || fast[0].Value != "default" || fast[1].Value != "fast" || fast[1].Detail != "1.5x faster, more usage" {
		t.Fatalf("supported GPT speed candidates = %#v, want default and model-specific Fast hint", fast)
	}
	astra, err := driver.CompleteSlashArg(context.Background(), "model openai/gpt-6-astra xhigh", "", 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(astra) != 2 || astra[1].Value != "fast" || astra[1].Detail != "2x faster, more usage" {
		t.Fatalf("Astra speed candidates = %#v, want 2x Fast hint", astra)
	}
	standard, err := driver.CompleteSlashArg(context.Background(), "model openai/gpt-5.5-pro xhigh", "", 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(standard) != 0 {
		t.Fatalf("unsupported model speed candidates = %#v, want no speed picker", standard)
	}
}

func TestNormalizeCompletionLimitAllowsPagedCompletion(t *testing.T) {
	t.Parallel()

	if got := normalizeCompletionLimit(0); got != defaultCompletionLimit {
		t.Fatalf("normalizeCompletionLimit(0) = %d, want %d", got, defaultCompletionLimit)
	}
	if got := normalizeCompletionLimit(120); got != 120 {
		t.Fatalf("normalizeCompletionLimit(120) = %d, want 120", got)
	}
	if got := normalizeCompletionLimit(maxCompletionLimit + 1); got != maxCompletionLimit {
		t.Fatalf("normalizeCompletionLimit(max+1) = %d, want %d", got, maxCompletionLimit)
	}
}

type pagedResumeCompletionGateway struct {
	requests []kernel.ListSessionsRequest
	pages    map[string]session.SessionList
	errors   map[string]error
}

func (g *pagedResumeCompletionGateway) ResumeSession(context.Context, kernel.ResumeSessionRequest) (session.LoadedSession, error) {
	return session.LoadedSession{}, nil
}

func (g *pagedResumeCompletionGateway) ListSessions(_ context.Context, req kernel.ListSessionsRequest) (session.SessionList, error) {
	g.requests = append(g.requests, req)
	if err := g.errors[req.Cursor]; err != nil {
		return session.SessionList{}, err
	}
	return g.pages[req.Cursor], nil
}

func TestCompleteResumeSearchesBeyondFirstTwoHundredSessions(t *testing.T) {
	t.Parallel()

	first := make([]session.SessionSummary, 0, 200)
	for i := 0; i < 200; i++ {
		first = append(first, session.SessionSummary{
			SessionRef: session.SessionRef{SessionID: fmt.Sprintf("recent-%03d", i)},
			Title:      fmt.Sprintf("ordinary task %03d", i), UpdatedAt: time.Unix(int64(1000-i), 0),
		})
	}
	gw := &pagedResumeCompletionGateway{pages: map[string]session.SessionList{
		"": {Sessions: first, NextCursor: "page-2"},
		"page-2": {Sessions: []session.SessionSummary{{
			SessionRef: session.SessionRef{SessionID: "old-matching-session"},
			Title:      "needle target", UpdatedAt: time.Unix(1, 0),
		}}},
	}}
	driver := &assembler{deps: &runtimeDeps{
		Session: SessionRuntimeDeps{
			AppName: "caelis", UserID: "user-1", Workspace: session.WorkspaceRef{Key: "ws"}, ListSessionsFn: gw.ListSessions,
		},
	}}
	candidates, err := driver.CompleteResume(context.Background(), "needle", 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 || candidates[0].SessionID != "old-matching-session" {
		t.Fatalf("CompleteResume() = %#v, want old second-page match", candidates)
	}
	if len(gw.requests) != 2 || gw.requests[1].Cursor != "page-2" {
		t.Fatalf("ListSessions() requests = %#v, want exhaustive pagination", gw.requests)
	}
	if gw.requests[0].UserID != "" || gw.requests[1].UserID != "" {
		t.Fatalf("ListSessions() requests = %#v, want principal-bound calls without Runtime user partition", gw.requests)
	}
}

func TestCompleteResumeRequiresPrincipalBoundSessionList(t *testing.T) {
	t.Parallel()

	driver := &assembler{deps: &runtimeDeps{
		Session: SessionRuntimeDeps{
			AppName: "caelis", UserID: "legacy-user", Workspace: session.WorkspaceRef{Key: "ws"},
		},
	}}
	if _, err := driver.CompleteResume(context.Background(), "", 8); err == nil {
		t.Fatal("CompleteResume() error = nil, want missing principal-bound Session list capability")
	}
}

func TestCompleteResumeKeepsOrdinarySessionWithoutTitle(t *testing.T) {
	t.Parallel()

	gw := &pagedResumeCompletionGateway{pages: map[string]session.SessionList{
		"": {Sessions: []session.SessionSummary{{
			SessionRef: session.SessionRef{SessionID: "ordinary-untitled-session"},
			UpdatedAt:  time.Unix(1000, 0),
		}}},
	}}
	driver := &assembler{deps: &runtimeDeps{
		Session: SessionRuntimeDeps{
			AppName: "caelis", UserID: "user-1", Workspace: session.WorkspaceRef{Key: "ws"}, ListSessionsFn: gw.ListSessions,
		},
	}}

	for _, query := range []string{"", "ordinary"} {
		candidates, err := driver.CompleteResume(context.Background(), query, 8)
		if err != nil {
			t.Fatalf("CompleteResume(%q) error = %v", query, err)
		}
		if len(candidates) != 1 || candidates[0].SessionID != "ordinary-untitled-session" {
			t.Fatalf("CompleteResume(%q) = %#v, want ordinary untitled Session", query, candidates)
		}
	}
}

func TestCompleteResumeStopsWhenFirstPageSatisfiesLimit(t *testing.T) {
	t.Parallel()

	first := make([]session.SessionSummary, 0, 8)
	for i := 0; i < 8; i++ {
		first = append(first, session.SessionSummary{
			SessionRef: session.SessionRef{SessionID: fmt.Sprintf("matching-%03d", i)},
			Title:      fmt.Sprintf("needle task %03d", i),
			UpdatedAt:  time.Unix(int64(1000-i), 0),
		})
	}
	gw := &pagedResumeCompletionGateway{
		pages: map[string]session.SessionList{
			"": {Sessions: first, NextCursor: "page-2"},
		},
		errors: map[string]error{"page-2": errors.New("later page unavailable")},
	}
	driver := &assembler{deps: &runtimeDeps{
		Session: SessionRuntimeDeps{
			AppName: "caelis", UserID: "user-1", Workspace: session.WorkspaceRef{Key: "ws"}, ListSessionsFn: gw.ListSessions,
		},
	}}

	candidates, err := driver.CompleteResume(context.Background(), "needle", 8)
	if err != nil {
		t.Fatalf("CompleteResume() error = %v, want first-page candidates", err)
	}
	if len(candidates) != 8 {
		t.Fatalf("CompleteResume() returned %d candidates, want 8", len(candidates))
	}
	if len(gw.requests) != 1 {
		t.Fatalf("ListSessions() requests = %#v, want no access to failing later page", gw.requests)
	}
}

func TestResumeCandidateEnrichmentUsesIndexSummaryVerbatim(t *testing.T) {
	t.Parallel()

	tests := []session.SessionSummary{
		{
			SessionRef: session.SessionRef{
				AppName: "caelis", UserID: "user-1", WorkspaceKey: "workspace-1", SessionID: "healthy-session",
			},
			CWD:       "/tmp/workspace-1",
			Title:     "healthy title",
			UpdatedAt: time.Unix(1, 0),
		},
		{
			SessionRef: session.SessionRef{
				AppName: "caelis", UserID: "user-1", WorkspaceKey: "workspace-1", SessionID: "explicit-replacement-rune",
			},
			CWD:       "/tmp/workspace-1",
			Title:     "explicit title \uFFFD",
			UpdatedAt: time.Unix(2, 0),
		},
	}
	for _, summary := range tests {
		candidate := enrichResumeCandidate(summary)
		if candidate.SessionID != summary.SessionID || candidate.Title != summary.Title || candidate.Prompt != summary.Title || candidate.Workspace != summary.CWD {
			t.Fatalf("enrichResumeCandidate(%q) = %#v, want index summary fields", summary.SessionID, candidate)
		}
	}
}

func TestSkillCompletionCandidateUsesCanonicalValueAndPluginLabel(t *testing.T) {
	candidate := skillCompletionCandidate(skill.Meta{
		Name: "superpowers:brainstorm", Description: "Generate options.",
		Source: skill.SourcePlugin, Namespace: "superpowers",
		PluginID: "superpowers-plugin", LocalName: "brainstorm",
	})
	if candidate.Value != "superpowers:brainstorm" || candidate.Display != "brainstorm" ||
		candidate.Kind != "Plugin" || candidate.Detail != "superpowers-plugin · Generate options." {
		t.Fatalf("plugin completion = %+v", candidate)
	}
	plain := skillCompletionCandidate(skill.Meta{Name: "plain"})
	if plain.Value != "plain" || plain.Display != "plain" || plain.Kind != "Skill" || plain.Detail != "" {
		t.Fatalf("regular completion = %+v", plain)
	}
}

func TestChatGPTModelChoiceKeepsDistinctRoutes(t *testing.T) {
	var choices []ModelChoice
	for _, provider := range []string{"chatgpt", "openai"} {
		cfg := modelconfig.NormalizeConfig(modelconfig.Config{Provider: provider, Model: "gpt-6.3-astra"})
		choices = append(choices, modelconfig.ChoiceFromConfig(cfg))
	}
	rows, err := modelChoiceCandidates(choices, "", 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows %v: %v", rows, err)
	}
	if rows[0].Display != "openai/gpt-6.3-astra" || rows[1].Display != rows[0].Display || rows[0].Value != "chatgpt/gpt-6.3-astra" || rows[0].Value == rows[1].Value || rows[0].ModelConfigID == rows[1].ModelConfigID || rows[0].Detail == rows[1].Detail {
		t.Fatalf("lost display or route: %+v", rows)
	}
}
