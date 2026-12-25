#!/usr/bin/env bash
set -euo pipefail

if [[ "$(go env GOOS)" != windows || "$(go env GOHOSTOS)" != windows ]]; then
  echo "windows-check requires native Windows execution" >&2
  exit 1
fi

# Keep small platform owners complete; Linux CI covers the general suite.
# Leave implicit vet enabled for Windows-only source files.
go test -count=1 -p=2 -timeout "${GO_TEST_TIMEOUT:-5m}" \
  ./platform/winproc ./platform/atomicfile \
  ./platform/filelock ./internal/productpaths ./internal/workspaceidentity ./internal/servicelifecycle ./internal/updater \
  ./control/appserver/httpclient ./control/sessionprofile \
  ./agent-sdk/policy/presets \
  ./agent-sdk/sandbox/internal/consoleoutput ./agent-sdk/sandbox/internal/winproc \
  ./agent-sdk/sandbox/internal/winps ./agent-sdk/sandbox/internal/executil \
  ./agent-sdk/sandbox ./agent-sdk/sandbox/host ./agent-sdk/sandbox/backend/cmdsession \
  ./agent-sdk/sandbox/backend/fsboundary ./agent-sdk/sandbox/backend/policyfs \
  ./agent-sdk/sandbox/mxc ./agent-sdk/sandbox/windows/... \
  ./control/workspacetrust ./control/modelconfig/credentialstore \
  ./app/gatewayapp/internal/configstore ./app/gatewayapp/internal/adapterhost

# Exercise execution settings through real restricted-token processes, including
# ConPTY and the Python 3.13+ site customization. Do not enable unrelated E2Es.
CAELIS_WINDOWS_SANDBOX_E2E=1 bash ./scripts/go_test_nonempty.sh \
  ./agent-sdk/sandbox/windows '^(TestRestrictedTokenExecutionConfigE2E|TestRestrictedTokenPowerShellSelectionE2E|TestRestrictedTokenPythonEnvironmentE2E|TestRuntimeStartRestrictedConPTYE2E|TestNonTTYTimeoutTerminatesContainedDescendant)$' windows-execution-config -count=1

CAELIS_WINDOWS_SANDBOX_E2E=1 bash ./scripts/go_test_nonempty.sh \
  ./agent-sdk/sandbox/mxc '^TestWindowsWorkspaceRename$' windows-workspace-rename -count=1 -v

CAELIS_TEST_APPLICATION_NATIVE=1 bash ./scripts/go_test_nonempty.sh ./app/gatewayapp \
  '^Test(Application(Native|DirectoryBindings|ProfileBotToolSetsReachProviderAndCodeModeHTTP|ReviewerNative|ExecutionEnvironmentAfterHostApproval)|SessionRuntimeClosurePreventsDelayedNativeEffects|SessionRecoveryNextModelRequestUsesCanonicalToolResultsWithoutSpool|ExternalExecutionClientHTTP|SharedWorker(NativeHTTP|HTTP))' windows-application-native -count=1

# Verify the target's embedded package and cache/parser contracts; no GUI evidence.
go test -count=1 -timeout "${GO_TEST_TIMEOUT:-5m}" ./control/plugin -run '^TestProduct'

# Stdio peers must not allocate a console below a detached Host. Verify pipes,
# diagnostics and process teardown through actual Windows child processes.
bash ./scripts/go_test_nonempty.sh ./agent-sdk/tool/mcp \
  '^TestMCPStdioWindows' windows-mcp-stdio -count=1

# Large packages run only native process, storage, path, and clipboard contracts.
# Selectors must match tests, so renames cannot silently remove this coverage.
bash ./scripts/go_test_nonempty.sh ./agent-sdk/session/file \
  '^Test(Windows|StoreListCWD|SessionRecovery)' windows-session-storage -count=1
bash ./scripts/go_test_nonempty.sh ./agent-sdk/runtime \
  '^Test(Runtime(CommandTTYDefaultTaskWriteSubmitsWindowsLine|SpawnToolIsParallelSafeAndConcurrentAttachmentsConverge)|HostCommandTask|CommandApproval|CommandExecutionSpec|TaskContinuation)' windows-runtime -count=1
bash ./scripts/go_test_nonempty.sh ./app/gatewayapp \
  '^Test(WindowsCustomReconnectPreservesReasoningLevels|HostModelConnectUsesCanonicalDocumentAndDoesNotPersistSecretInLedger|ACPPrepareCommandRecoversIntentOnlyReceiptWithoutRepeatingProcess|NewLocalStackProductionBootstrapDoesNotPersistSandboxNetworkDefault|SessionListIncludesRecentCWDSpellings)$' windows-host-persistence -count=1
bash ./scripts/go_test_nonempty.sh ./internal/kernel 'Guardian' windows-kernel-guardian -count=1
CAELIS_TEST_GUARDIAN_NATIVE=1 bash ./scripts/go_test_nonempty.sh ./app/gatewayapp \
  '^TestGuardian(Native|Environment|Harness|ActiveOverflow|BoundedResult)' windows-guardian -count=1
bash ./scripts/go_test_nonempty.sh ./internal/cli \
  '^TestRunDoctorStartupRepairsWorkspaceIdentityConflict$' windows-workspace-paths -count=1
bash ./scripts/go_test_nonempty.sh ./internal/cli \
  '^(TestTUIRenderFPS|TestWindowsViewportConPTY)$' windows-tui-terminal -count=1
bash ./scripts/go_test_nonempty.sh ./surfaces/tui/tuikit \
  '^(TestPaintSurfacePoolChangingDimensions|TestBackgroundFramePainterMatchesPaintLineBackground)$' windows-tui-background -count=1
bash ./scripts/go_test_nonempty.sh ./internal/cli \
  '^TestManaged(LocalHostUpgrade|LocalHostConcurrentLaunch|LocalHostDoesNotDowngrade|Transport|ConnectionError)' windows-host-upgrade -count=1
bash ./scripts/go_test_nonempty.sh ./internal/acpagentbridge/subagent \
  '^Test(IdlePromptDispatchOrdersInputBeforePeerOutput|RestoredChildFollowsRealACPConnectionThroughOneSpool)$' windows-child-input-order -count=1
bash ./scripts/go_test_nonempty.sh ./surfaces/tui/app \
  '^Test.*(Clipboard|NativeWrite|OSC52)' windows-clipboard -count=1
bash ./scripts/go_test_nonempty.sh ./surfaces/tui/app \
  '^(TestViewportLiveToolAcrossResizeAndThemeChange|TestHighFreqToolOutputAndScrollAvoidFullHistorySetContent|TestProductionStreamingMarkdownBatchedMatchesFullPrefixView|TestTerminalResponseGuardDoesNotBlockNormalInput)$' windows-tui-rendering -count=1
bash ./scripts/go_test_nonempty.sh ./surfaces/tui/app \
  '^Test(SessionObservationRecovery|SessionObservationRetry|ProductSessionObservationAutomaticallyRecoversAfterHostReplacement|InputPreview|ViewportUserEcho)' windows-host-reconnect -count=1

# Discovery readers and mutation share the original cross-process lock.
# Includes a deterministic legacy held-handle failure control, no random reruns.
bash ./scripts/go_test_nonempty.sh ./app/controlserver \
  '^TestWindowsDiscovery' windows-discovery-reader -count=1 -v

# Code Mode is enabled in product assembly on Windows. Exercise native worker
# handshake, cancellation and Wait/reaping through the installed CLI entry.
mkdir -p .tmp/bin
code_mode_cli_binary="$(cygpath -am .tmp/bin/caelis-code-mode-smoke.exe)"
CGO_ENABLED=0 go build -o "$code_mode_cli_binary" ./cmd/caelis
CAELIS_TEST_CLI_BINARY="$code_mode_cli_binary" go test -count=1 -timeout "${GO_TEST_TIMEOUT:-5m}" \
  ./cmd/caelis ./agent-sdk/tool/codemode/...

# Match the release configuration for all production packages.
CGO_ENABLED=0 go build ./...
