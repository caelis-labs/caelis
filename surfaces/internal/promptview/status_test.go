package promptview

import (
	"slices"
	"strings"
	"testing"

	controlstatus "github.com/caelis-labs/caelis/control/status"
)

func TestSharedCompactStatusProjection(t *testing.T) {
	t.Parallel()

	model := ModelDisplayFromStatus(controlstatus.StatusModel{
		Display:         "grouped/model",
		Provider:        "grouped-provider",
		ReasoningEffort: "high",
	})
	if got := model.Text(""); got != "grouped-provider/grouped/model [high]" {
		t.Fatalf("ModelDisplay.Text() = %q", got)
	}
	if got := FormatContextUsage(12600, 88000); got != "13k / 88k · 14%" {
		t.Fatalf("FormatContextUsage() = %q", got)
	}
	if got := FormatContextUsage(0, 500000); got != "" {
		t.Fatalf("FormatContextUsage(0, window) = %q, want empty until observed usage", got)
	}
	if got := FormatContextUsage(1600, 0); got != "1.6k" {
		t.Fatalf("FormatContextUsage(total, 0) = %q, want compact total", got)
	}
}

func TestModelDisplayPrefixesFastMode(t *testing.T) {
	t.Parallel()

	model := ModelDisplayFromStatus(controlstatus.StatusModel{
		Display:         "chatgpt/gpt-5.6-sol [xhigh]",
		ReasoningEffort: "xhigh",
		FastMode:        true,
	})
	if got := model.Text(""); got != "⚡chatgpt/gpt-5.6-sol [xhigh]" {
		t.Fatalf("ModelDisplay.Text() = %q", got)
	}
}

func TestStatusDisplayKeepsToleratedSandboxFallbackOutOfRepairContext(t *testing.T) {
	t.Parallel()

	view := StatusDisplayFromSnapshot(controlstatus.StatusSnapshot{
		SandboxStatus: controlstatus.StatusSandbox{
			RequestedBackend: "auto",
			ResolvedBackend:  "windows",
			Route:            "sandbox",
			FallbackReason:   "windows-mxc: probe MXC ProcessContainer",
			InstallHint:      "Windows sandboxing uses a current-user restricted token and workspace ACLs",
		},
	})
	for _, field := range view.Fields {
		if field.Label == "Repair" || field.Label == "Install" || field.Label == "Fallback" {
			t.Fatalf("Fields = %#v, degraded but isolated backend must not present repair context", view.Fields)
		}
	}
	wantWarning := "Required sandbox backend is unavailable; repair is required and no implicit Host fallback is active"
	if slices.Contains(view.Warnings, wantWarning) {
		t.Fatalf("Warnings = %#v, degraded but isolated backend must not warn about a lost sandbox", view.Warnings)
	}
}

func TestStatusDisplayReportsSandboxRepairWhenIsolationIsLost(t *testing.T) {
	t.Parallel()

	view := StatusDisplayFromSnapshot(controlstatus.StatusSnapshot{
		SandboxStatus: controlstatus.StatusSandbox{
			ResolvedBackend: "host",
			Route:           "host",
			HostExecution:   true,
			FallbackReason:  "bwrap is unavailable",
		},
	})
	if !slices.Contains(view.Fields, DisplayField{Label: "Repair", Value: "bwrap is unavailable"}) {
		t.Fatalf("Fields = %#v, want sandbox repair context", view.Fields)
	}
	wantWarning := "Required sandbox backend is unavailable; repair is required and no implicit Host fallback is active"
	if !slices.Contains(view.Warnings, wantWarning) {
		t.Fatalf("Warnings = %#v, want %q", view.Warnings, wantWarning)
	}
	for _, field := range view.Fields {
		if field.Label == "Fallback" {
			t.Fatalf("Fields = %#v, legacy fallback label must not be displayed", view.Fields)
		}
	}
}

func TestFormatDoctorSnapshotKeepsToleratedFallbackQuiet(t *testing.T) {
	t.Parallel()

	got := FormatDoctorReport(controlstatus.StatusSnapshot{
		ModelStatus: controlstatus.StatusModel{Provider: "openai", Name: "gpt-5.6"},
		SandboxStatus: controlstatus.StatusSandbox{
			RequestedBackend: "auto",
			ResolvedBackend:  "windows",
			Route:            "sandbox",
			FallbackReason:   "windows-mxc: probe MXC ProcessContainer: native PSEC ProcessContainer is unavailable: MXC SDK reported hyperlight",
			InstallHint:      "Windows sandboxing uses a current-user restricted token and workspace ACLs",
		},
	}, nil)
	if !strings.Contains(got, "Sandbox   windows") || strings.Contains(got, "windows-mxc") || strings.Contains(got, "blocked sandbox:") {
		t.Fatal(got)
	}
}

func TestFormatDoctorSnapshotUnprobedSandbox(t *testing.T) {
	for _, resolved := range []string{"", "auto"} {
		got := FormatDoctorReport(controlstatus.StatusSnapshot{SandboxStatus: controlstatus.StatusSandbox{RequestedBackend: "windows", ResolvedBackend: resolved, Route: "sandbox"}}, nil)
		if !strings.Contains(got, "Sandbox   Not probed") || strings.Contains(got, "ok sandbox:") {
			t.Fatal(got)
		}
	}
}

func TestFormatDoctorSnapshotSurfacesSandboxBlocker(t *testing.T) {
	t.Parallel()

	got := FormatDoctorReport(controlstatus.StatusSnapshot{
		ModelStatus: controlstatus.StatusModel{Provider: "openai", Name: "gpt-5.6"},
		SandboxStatus: controlstatus.StatusSandbox{
			FallbackReason: "bwrap cannot start: permission denied",
			InstallHint:    "install bubblewrap or repair sandbox setup",
			HostExecution:  true,
		},
	}, nil)
	for _, want := range []string{
		"Sandbox · bwrap cannot start: permission denied",
		"install bubblewrap or repair sandbox setup",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("FormatDoctorSnapshot() = %q, want %q", got, want)
		}
	}
	if strings.Contains(got, "info fix: /doctor") {
		t.Fatalf("FormatDoctorSnapshot() = %q, must not tell the user to run /doctor from /doctor", got)
	}
}

func TestStatusDisplayOmitsHabitualYOLOWarningCopy(t *testing.T) {
	t.Parallel()

	view := StatusDisplayFromSnapshot(controlstatus.StatusSnapshot{
		SandboxStatus: controlstatus.StatusSandbox{
			Type:            "host",
			Route:           "host",
			HostExecution:   true,
			FullAccessMode:  true,
			SecuritySummary: "YOLO: unrestricted host access; approval review disabled",
		},
	})
	warnings := strings.Join(view.Warnings, "\n")
	if strings.Contains(warnings, "YOLO mode is active") || strings.Contains(warnings, "Human and Guardian") {
		t.Fatalf("Warnings = %#v, want no repeated YOLO essay", view.Warnings)
	}
	if strings.Contains(warnings, "Auto-Review remains enabled") {
		t.Fatalf("Warnings = %#v, must not claim approval review remains active", view.Warnings)
	}
}

func TestCacheMeasurementPresenceAndWriteBreakdown(t *testing.T) {
	view := tokenUsageView([]tokenUsageStatusRow{{scope: "reported", usage: controlstatus.UsageSnapshot{CachedInputTokensReported: true, CacheWriteTokensReported: true}}, {scope: "missing", usage: controlstatus.UsageSnapshot{PromptTokens: 100, TotalTokens: 100}}})
	if !view.ShowCacheWrite || view.Rows[0].Cached != "0" || view.Rows[0].CacheWrite != "0" || view.Rows[1].Cached != "-" || view.Rows[1].CacheWrite != "-" {
		t.Fatalf("presence lost: %+v", view)
	}
	if usageSnapshotZero(controlstatus.UsageSnapshot{CacheWriteTokensReported: true}) {
		t.Fatal("explicit zero cache write discarded")
	}
}

func TestWindowsSandboxRecoveryWarning(t *testing.T) {
	for _, tc := range []struct {
		elevation bool
		message   string
	}{
		{false, "Automatic repair pending for current workspace ACLs"},
		{true, "Run /doctor to repair current workspace ACLs"},
	} {
		view := controlstatus.SandboxSetupView{IsWindows: true, RecoveryRequiresElevation: tc.elevation}
		if got := sandboxSetupWarning(view, "current workspace ACLs"); got != tc.message {
			t.Errorf("elevation %t: warning = %q, want %q", tc.elevation, got, tc.message)
		}
	}
}

func TestChatGPTStatusUsesVendorOnce(t *testing.T) {
	for _, provider := range []string{"", "chatgpt"} {
		display := ModelDisplayFromStatus(controlstatus.StatusModel{Display: "openai/gpt-6.3-astra [medium]", Provider: provider, ReasoningEffort: "medium"})
		if got := display.Text(""); got != "openai/gpt-6.3-astra [medium]" {
			t.Errorf("provider %q: %q", provider, got)
		}
	}
}

func TestStatusQualifiedModelPrefixes(t *testing.T) {
	for _, tc := range []struct{ provider, name, want string }{
		{"chatgpt", "team/gpt", "chatgpt/team/gpt"},
		{"chatgpt", "team/chatgpt/gpt", "chatgpt/team/chatgpt/gpt"},
		{"chatgpt", "openai/gpt", "openai/gpt"},
		{"chatgpt", "openai/", "chatgpt/openai/"},
		{"chatgpt", "deepseek/flash", "chatgpt/deepseek/flash"},
		{"magpie", "deepseek/flash", "deepseek/flash"},
		{"magpie", "team/flash", "magpie/team/flash"},
		{"magpie", "codex/gpt", "codex/gpt"},
		{"gemini", "google/gemini-pro", "google/gemini-pro"},
		{"custom", "team/custom/model", "custom/team/custom/model"},
		{"anthropic", "anthropic/claude", "anthropic/claude"},
	} {
		if got := (ModelDisplay{Provider: tc.provider, Model: tc.name}).Text(""); got != tc.want {
			t.Errorf("%s %s: %q", tc.provider, tc.name, got)
		}
	}
}
