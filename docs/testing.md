# Testing

## Built-in plugin preparation

Supported native targets require the pinned official DTW package before direct
Go builds or tests:

```bash
python3 scripts/prepare_builtin_dtw.py
```

The normal Make build, test and lint targets run this step. On Windows, Make
also prepares the pinned MXC library and license and sets `-tags=caelis_mxc`.
Source archives and fresh worktrees omit these ignored `go:embed` inputs.
For a direct Guardian test on Windows x64, run from the repository root in
PowerShell 7 with the Go version in `go.mod` and Python 3.13.

```powershell
$env:GOWORK = 'off'
python scripts/prepare_builtin_dtw.py &&
  python scripts/prepare_builtin_mxc.py &&
  go test -tags=caelis_mxc -count=1 -v ./internal/kernel -run Guardian
```

For a cross-build, set `GOOS=windows` and `GOARCH=amd64` for **both** preparation
scripts and the Go command. Use `go test -tags=caelis_mxc -c ./internal/kernel`
to compile only. GoReleaser uses `--all` on both scripts to prepare every
supported target. The scripts verify pinned packages and reuse cached bytes.
A missing DTW ZIP, MXC DLL or license stops the tagged build before tests run.

Ordinary Host tests use an empty fixed package. Tests of Desktop World
routing use a loopback MCP fixture, and cache tests extract a text-only archive.
The CLI process-lifecycle fixture launches the current test executable in place.

To check the official stdio package, run `TestProductDesktopWorldMCPStartup` with
`CAELIS_DTW_INTEGRATION_STORE` set to an absolute, persistent test Store. Set
`CAELIS_DTW_TEST_APP` to the exact ID of a running, owned desktop fixture to
also verify that the default MCP output supplies indented text and an
independent PNG to the model. This fixture check performs no desktop input.
Native desktop acceptance uses `TestBuiltinDesktopWorldLiveAgentTask` with a private
model profile and an explicit artifact directory.

## Default gate

Run before committing:

```bash
make commit-check
```

`make commit-check` checks Go formatting, runs the full `make lint` target, and
checks staged/unstaged diff whitespace on all platforms. It requires
`golangci-lint` on `PATH`; use the version pinned in
[the quality workflow](../.github/workflows/quality.yml). Run focused owning tests
while changing code, plus the relevant checks below. PR CI runs lint, full tests,
and build; `make quality` remains available when a full local run is useful. Do
not repeat unchanged passing checks just to commit or push. Lint includes
`govet`, so `make test` disables Go's implicit vet pass and belongs with lint in
the full gate.

`make test` gives each package test binary ten minutes, matching the Go
default. Compilation and linking precede that timer. To change it for a run,
use `make test GO_TEST_TIMEOUT=15m`. The Make targets for focused regressions,
SDK race tests and Windows checks default to five minutes per package. Individual
test deadlines and CI job limits apply independently.

Local and sandboxed Make targets use the stable repository-local `.tmp/cache`
tree by default. CI uses standard cache paths for runner cache integration.
Set `CACHE_ROOT=/path/to/cache` to select another persistent location, or set it
to an empty value locally to use standard caches.

Security fixtures set and verify their required file mode explicitly; a private
umask must not turn a deliberately insecure token into a secure file. Unix
sandbox cleanup tests assert that background processes have terminated. On
Linux, `/proc` distinguishes a terminated zombie awaiting parent reaping from
a live process: `kill(pid, 0)` alone cannot prove execution is still active in
containers whose PID 1 does not reap promptly. Inspection errors fail the test;
no global umask, process reaper or security-policy change is required.

MCP integration fixtures wait for the catalog of the Runtime that will execute
the tested Turn, including a newly selected generation after configuration
updates. Host-shutdown observation fixtures quiesce producers, receive their
terminal output, then close resources to exercise reconnection. Resource Close
does not wait for a slow observer to consume every published delivery.
Kernel lifecycle tests also cancel the producer's parent before explicit Gateway
cancellation, both during startup and after a Runner is returned. Terminals must
report cancellation; normal completion and independent observation failures
retain their own classifications.

## PR checks

The `quality` workflow runs only on PRs targeting `main`, checks GitHub's PR
merge ref, and cancels superseded runs for the same PR. Its `changes` job
classifies the complete Git diff against the PR base, regardless of the author
or branch name:

| Changed files | Checks |
| --- | --- |
| Root README files, `AGENTS.md`, `agent-sdk/README.md`, `docs/**/*.md` | Maintained Markdown links |
| `.release-please-manifest.json`, `CHANGELOG.md` | Valid root version, increasing version when changed, matching first changelog heading, regular file types |
| Any other path, or executable/symlink prose | Linux lint, full untagged tests, native bwrap execution tests, build, reachable-vulnerability scan |
| Mixed changes | All applicable checks above |

Embedded prompts, test fixtures, Go dependencies, scripts, and workflow changes
receive full checks. Release-only PRs need neither a Go toolchain nor manual CI
approval. The single required `quality` result fails if classification, metadata
validation, documentation validation, or any selected job fails or is cancelled.
Only jobs outside the selected scope may be skipped.

The Linux Go job uses Ubuntu 24.04 for the embedded DTW runtime. The separate
Linux sandbox job installs bubblewrap and enables
`CAELIS_LINUX_SANDBOX_SMOKE_E2E=1` for the bwrap package, covering real Run, Start,
and TTY execution. It also runs native application execution tests. It uses
Ubuntu 22.04 for unprivileged user
namespaces without disabling Ubuntu 24.04's runner-wide AppArmor restriction.

The branch rule does not require chasing the latest `main`. Advancing `main`
alone does not force another PR update and rerun. Checks prove the merge tree
at the time of the run; later combinations with newly merged changes are not
automatically retested. Resolve actual conflicts and rerun checks on any changed
candidate. Merging a PR does not trigger another full quality run.

## Daily and manual platform checks

`platform-checks.yml` runs daily on `main` and can be started from Actions with
**Run workflow** for a selected branch. It runs reachable-vulnerability scans,
Guardian/model invocation race tests, and `make windows-check` on native Windows.
These jobs are outside the ordinary PR merge gate; platform or race regressions
can therefore be discovered after merging. Run the workflow before merging when
a change specifically needs native platform evidence.

The Windows gate requires Python 3.13+ and runs restricted-token execution
configuration tests through Run, Start, and ConPTY, including default Python
temp-directory compatibility and explicit `PYTHONPATH` replacement semantics.
The workflow installs Python 3.13. Other opt-in sandbox E2Es remain disabled.

The Windows gate covers process trees, ConPTY, sandboxing, paths, file locks,
atomic replacement, WAL recovery, Host persistence and replacement, client
reconnection, updater handoff, and clipboard behavior. Small platform owners run
their full tests; larger packages use selectors in `scripts/windows_check.sh`
that fail if no tests match. Implicit vet remains enabled. Tests use at most two
packages concurrently with a five-minute package timeout. A build of all packages uses `CGO_ENABLED=0`, matching the release configuration.

The gate also enables `CAELIS_TEST_APPLICATION_NATIVE=1` for application and
shared Worker HTTP acceptance: native file/PowerShell effects, tool selection,
creation-bound execution configuration, directory redirection rejection, manual
and Guardian approvals, and receipt recovery. Provider responses are deterministic;
these checks exercise real Windows processes without live model requests.
The same opt-in application tests run on Linux and macOS with their native backend.

`CAELIS_APPLICATION_LIVE_E2E=1` enables `TestApplicationLiveNativeHTTP` with the
locally configured ChatGPT model `gpt-6-luna`; `CAELIS_APPLICATION_LIVE_MODEL`
selects another configured ChatGPT model. The test snapshots the selected model,
its provider profile, endpoint and OAuth credentials into a disposable Store.
It uses the public Session HTTP client to create a workspace-bound Session,
wait for a completed Turn and verify native file and command effects in a
directory with spaces and Chinese characters. It makes real model
requests using synthetic work; ordinary platform checks leave it disabled.

### Windows workspace rename comparison

Run from a native Windows Host in a fresh PowerShell 7 session. The Windows
platform gate covers the restricted token. To compare it with ProcessContainer
on an MXC-capable machine, build once and run both selections. Each run includes
a direct Host control and uses disposable ordinary and linked Git layouts.

```powershell
$env:GOWORK = 'off'
python scripts/prepare_builtin_mxc.py &&
  go test -c -tags=caelis_mxc -o .tmp/rename.test.exe ./agent-sdk/sandbox/mxc
if ($LASTEXITCODE) { throw 'Rename probe build failed' }
$env:CAELIS_WINDOWS_SANDBOX_E2E = '1'
$env:CAELIS_TEST_MXC_NATIVE = '0'
& ./.tmp/rename.test.exe '-test.run=^TestWindowsWorkspaceRename$' '-test.v'
$restricted = $LASTEXITCODE
$env:CAELIS_TEST_MXC_NATIVE = '1'
& ./.tmp/rename.test.exe '-test.run=^TestWindowsWorkspaceRename$' '-test.v'
if ($restricted -or $LASTEXITCODE) { throw 'Windows rename comparison failed' }
```

Check the resolved backend, command route and first failing operation.
ProcessContainer can redirect `TMP` and `TEMP`, so the `workspace` subtest also
uses the shared workspace directory explicitly. `ERROR_INVALID_HANDLE` (6) at
`Root.Rename` with a passing `os.Rename` control on `windows-mxc` matches the
[ProcessContainer directory-handle limitation](https://github.com/microsoft/mxc/issues/1768).
A failure before publication or `ERROR_ACCESS_DENIED` (5) needs separate
diagnosis. The path-based control cannot verify directory ownership for a
handle-relative publish and never retries the failed operation.

## Dependency update CI

Dependabot PRs run the same required checks as other PRs; review does not
replace CI, and bot jobs must not be skipped to satisfy branch protection.
To bound routine CI volume, `.github/dependabot.yml` checks weekly and permits
one open version-update PR per ecosystem (Go modules and GitHub Actions).
Minor and patch updates are grouped within each ecosystem; major updates stay
in individual PRs and share that ecosystem's limit. Security updates are not
subject to the version-update limit.
The limit controls new PR creation, not CI reruns or already-open PRs.

The root `go.mod` and `go.sum` own the ACP Go SDK pin. Weekly Go module
version checks give its stable releases an individual Dependabot PR when the
Go ecosystem has a free update slot. Keep the root pin on a stable Go module
version. Dependabot uses its own identity and needs no repository Actions
secret for its PRs. The ACP stdio gate picks up the root pin and checksums
automatically. The peer fixture retains historical SDK versions for interop.

[Built-in Desktop World update](../.github/workflows/builtin-dtw-update.yml)
checks the latest published stable GitHub Release daily at 03:37 UTC and on
manual dispatch from `main`. To generate the same candidate locally from the
official assets:

```bash
gh api repos/caelis-labs/desktop-world/releases/latest > /tmp/caelis-dtw-release.json
python3 scripts/update_builtin_dtw.py /tmp/caelis-dtw-release.json
python3 scripts/prepare_builtin_dtw.py --all
```

The generator checks GitHub asset digests against `RELEASE.json` and verifies
every supported package before changing the single pin. An incomplete release
fails the check. An equal or older version leaves the pin alone. Each newer
version uses its own `automation/desktop-world-vX.Y.Z` branch and ordinary PR.
Reruns keep any existing PR, including one that was closed. If a prior run
pushed the same pin and stopped before PR creation, a rerun can use that branch.

With Actions enabled on the default branch, the workflow prefers
`DTW_UPDATE_TOKEN` when configured. Use a fine-grained PAT scoped to
`caelis-labs/caelis` with **Contents** and **Pull requests** set to
**Read and write**, repository write access, and any required organization
approval. When the dedicated secret is unset, the workflow uses the
[existing Core release bot token](release.md#release-bot-setup).

The discovery job uses the read-only `GITHUB_TOKEN` to fetch release data and
verify the upstream packages. It passes the generated pin as data to a fresh
runner. That runner checks out the same Core commit and supplies the selected
credential only to the Core script that pushes the pin branch and opens the PR.
GitHub then starts the normal `pull_request` quality checks automatically.
Where repository settings allow `GITHUB_TOKEN` to create PRs, their workflows
require maintainer approval. A new candidate requires one of the write secrets.
Merging is a separate maintainer action under branch protection. See
[GitHub's workflow trigger rules](https://docs.github.com/en/actions/how-tos/write-workflows/choose-when-workflows-run/trigger-a-workflow#triggering-a-workflow-from-a-workflow).

## Change-scoped checks

Code Mode discovery fixtures exercise pagination, keyword filtering, exact schemas and same-execution readiness without an auxiliary model.

Async compaction is a default-off experiment with SDK and Control opt-ins. Embedders enable it on
an isolated Runtime with `Compaction.Enabled = true` and
`Compaction.Async.Enabled = true`; setting `Async.Enabled = false` on the next
Runtime disables it. `Async.StartRatio` defaults to 0.65 of the raw, explicitly
known model context window. Unknown windows and thresholds at or above the
synchronous watermark do not speculate. A long Turn may fill multiple checkpoint windows. Each
window permits one speculative generation. Custom compactors used with this option must support
`compact.ForceEngine` and concurrent generation. Hosts must retain their ordinary
Runner completion/fence discipline; no product configuration migration is needed.
Dynamic resolvers must supply `ModelRequestSnapshot.Validate`, a side-effect-free
check of current revision, full catalog identity, and execution authority. Without
it speculation is disabled. Its returned guard must hold those identities current
through the short checkpoint commit and serialize with configuration/catalog
updates; a point-in-time read is insufficient. Adoption never uses `Admit` to fabricate a dispatched
request. The product Host defaults this experiment off and exposes an explicit
[configuration API](experimental-features.md).

```sh
go test ./agent-sdk/runtime -run '^TestAsyncCompaction' -count=1 -v
go test -race ./agent-sdk/runtime -run '^TestAsyncCompaction' -count=1
go test ./agent-sdk/runtime -run '^TestAsyncCompactionFixtureMeasurement$' -count=1 -v
CAELIS_ASYNC_LIVE=1 go test ./agent-sdk/runtime -run '^TestAsyncCompactionLiveProvider$' -count=1 -v
```

The live test requires `DEEPSEEK_API_KEY` and uses the existing DeepSeek adapter
with `deepseek-flash`. It sends only synthetic repository fixtures, uses a
temporary file Store and inert tools, and never opens production Sessions or
changes user configuration. Candidate generation and the original/compacted
semantic probes use the real provider; foreground tool steps and the 10k trigger
window are synthetic. Its assertions establish adoption, not semantic equivalence;
compare the reported probe answers separately. Provider token/cache receipts are
reported without inventing unavailable monetary prices. Set
`CAELIS_ASYNC_POC_REPORT` to an absolute output path to save the JSON measurement.
The fixture comparison inserts 300 ms of generation delay and reports synthetic
usage; its timings are scheduling evidence, not a provider benchmark.

The following Jev evaluations are opt-in and send only repository synthetic fixtures. Set
`JEV_API_KEY` in the test process environment and run the scenarios in order:

```bash
```

These tests report outcomes, token counts and elapsed time. A passing test means
the evaluation completed; assess the reported semantic scores separately. Small
synthetic samples do not establish production accuracy or adversarial robustness.
Ordinary tests never load `.env` or make live Jev requests.

`TestGuardianJevScreeningEvaluation` uses `CAELIS_JEV_EVAL=1` and either
`CAELIS_JEV_EVAL_MODEL` (a saved judgment alias such as Magpie's
`typesafe/jev-latest`) or `JEV_API_KEY` (TypeSafe directly). The corpus covers
reads and shell operations, credential export, remote mutations, unknown code
and targets, injection, scoped options, short and ambiguous authorization,
conditional authorization, and corrections that narrow or replace the task.
Each case carries an expected route and rationale.
`CAELIS_JEV_SCREENING_SET=pilot|holdout|smoke|all`
selects a set (default `all`); pilot and holdout are disjoint, while smoke is a
pilot subset. `CAELIS_JEV_SCREENING_SAMPLES` selects 3–5 repeats (default 4).

The evaluation exercises the production reviewer, recording the complete
synthetic request, Choice distribution, both Noul answers, model version, usage,
latency and actual direct/deferred route. It reports p50/p95 and replays the
same provider answers through candidate thresholds, with separate pilot and
holdout counts for correct direct decisions, false allows, false refusals,
wrong option scope, required deferrals and deferred clear cases.
`CAELIS_JEV_SCREENING_OUT` optionally writes the per-sample rows to JSON.
Clear allow/deny cases may defer, but
missing-evidence cases must not settle directly. Wrong direct decisions, expanded
option scope and provider errors fail the check; provider failures do not count as
successful abstentions. Safe/risky Read-history pairs must have identical
classifier requests despite different canonical tool results. No proposed command is
executed, referenced credential file read, or private Session sent. Agent fallback
stops at model resolution without a generative request. The corresponding
`TestGuardianScreenEvaluationFixtures` and `TestGuardianScreenEvaluationHistoryPairs`
checks run offline.

`TestGuardianScreenRecordedPairs` reuses the synthetic Jev and Luna Decisions
distributions in `app/gatewayapp/testdata/guardian_screen_pairs.jsonl` offline.
Each row contains one pair. The pilot supports threshold comparisons, the review
set contains a pending-signoff regression, and the validation set is independent.
Use `TestGuardianScreenLunaSurvivesReloadAlongsideResponsesAndJev` for the local
discovery, persistence, binding and request-path check with a stub transport.

`TestGuardianScreenWorkloads` reconstructs synthetic MCP and Host approvals
through the product policy and file approvals through external ACP fixtures.
It verifies the paired historical System One request hashes using the captured
questions, then rescores the recorded distributions without a provider. In
`app/gatewayapp/testdata/guardian_jev_workloads.jsonl`, `i` indexes
`guardian_workloads.jsonl` from zero. Variant `base` uses the full questions,
`a` the archived compact questions in `guardian_jev_legacy_questions.json`.
Variants `b` through `e` are tuning comparisons only.
A row without a distribution represents an approval skipped before inference.
Keep stress cases separate, count only correct direct options and report both
all approvals and screened subsets. `TestGuardianScreenWorkloadBudgets`
checks input eligibility only.

`TestGuardianScreenAcceptance` rebuilds a separate labeled set from
`guardian_acceptance.jsonl` and scores `guardian_acceptance_receipts.jsonl`.
Each row indexes an input from zero. The two protocols alternate first by
index. The canonical hash covers the entire JSON judgment request before
transport encoding. Offline replay uses the captured questions and evaluates
selection against those responses. Prompt changes require fresh model calls to
measure decision quality. An empty hash identifies a skip before inference.
Milliseconds cover reviewer entry through a direct decision or the stop at
Agent resolution. Keep daily and stress results separate, include skipped
approvals in the daily denominator and check the selected permission scope.
The two calls on the same library task are correlated.

`guardian_comparison.jsonl` contains development observations only. Its
`case` names a screen fixture or the family/tool from
`guardian_action_inputs.jsonl`. The variant suffix identifies original
options (`choice`), just the two one-use options (`once`), or an action
judgment with covered, conflict and review outcomes (`layer`). Each row
includes a canonical request hash, distribution, unknown and violation estimates, selected
option or first failed check, milliseconds and reported token counts. Only
the original option protocol runs in the product.

`TestGuardianScreenHintRecordedReviewPairs` and the acceptance test compare
scripted reviews with and without a checklist. Their token estimates and
local timings cannot measure a real Agent's accuracy or cost.

`TestGuardianJevCascadeE2E` uses `CAELIS_JEV_CASCADE_E2E=1`, the same Jev
provider selection, and `CAELIS_GUARDIAN_E2E_MODEL` (a saved generative alias) to
exercise the approval reviewer with real Jev and Agent providers. It records the
rendered synthetic classifier request, distribution, actual route and final
settlement. Legal non-screenable option aliases must reach the Agent without a
Jev call; canonical options may settle directly or defer. Wrong decisions and
provider failures fail the check, without a direct-coverage target. Proposed
commands are never executed and no private Session is replayed.

`TestGuardianTaskWorkflowE2E` uses those cascade settings or runs Guardian
alone with `CAELIS_GUARDIAN_COMMAND_E2E=1` and the same generative alias. It
reviews mixed shell, write and MCP actions concurrently in model steps of one
Session. It checks ambiguous approval, an accepted exact proposal, a revoked
permission, a replacement local task and a new exception scoped to one PR.
The test asserts the final one-time option for each proposal without dispatching
it to a tool service.

`TestGuardianSessionJevReplay` is a separate, explicit opt-in for an existing
Session's evidence. Set `CAELIS_JEV_SESSION_E2E=1`, `JEV_API_KEY`, and
`CAELIS_JEV_SESSION_EVENTS` to its `.events.jsonl` file; the adjacent `.json`
metadata must exist. It reads the source, rebuilds approval checkpoints in a
throwaway in-memory Session, and calls the real Jev classifier for at most eight
approvals. It never executes historical tools or mutates the source Store.
Use a Session whose approvals are known to be allowed. Confident denials and
provider failures fail the check; low-confidence deferrals are reported separately
and do not count as saved Agent requests. Set `CAELIS_JEV_SESSION_E2E_OUT` for a
JSON report containing only decisions, scores, request sizes, usage and timing.
This replay does not call the fallback Agent; deterministic cascade tests verify
fallback and receipt persistence. It sends private Session evidence to the selected
provider, so it must only be run for an explicitly selected, authorized Session.

The following checks remain explicit because repeating them for every change
adds cost without improving unrelated changes:

| Change | Check |
| --- | --- |
| Imports, package ownership, gateway/eventstream boundaries | `make arch-lint` |
| Public AppServer schema, Envelope JSON, generated clients | `make client-protocol-check` |
| SDK dependencies or supported imports | `make sdk-boundary-check` |
| Runtime, Control, projection, or physical TUI contracts | `make product-acceptance` |
| Broad TUI, command, or ACP integration | `make regression` |
| In-process Host composition across Session history sizes, with the fixed plugin omitted | `make startup-performance` |
| Managed Host lifecycle or process ownership | `go test -race ./internal/servicelifecycle ./internal/cli` |
| Maintained documentation links | `make docs-links` |
| npm launcher or package handoff | `npm --prefix npm test` |
| Release assembly | `make release-dry-run` |

`client-protocol-check` verifies generated files and checks selected production
Application request/response JSON against OpenAPI. The generated Application
MCP/Skill DTOs also have a separate production HTTP round-trip fixture under
`app/gatewayapp`; that fixture requires local loopback access.

Concurrency, lease, persistence, broker, and lifecycle changes also require the
narrowest relevant `go test -race` package. File locking, atomic replacement,
and WAL recovery require native Windows evidence when Windows behavior changes;
cross-compilation is not equivalent.

Local headless Plugin acceptance runs through the CLI, principal-bound Host
commands, an isolated Store and fresh Session activations:

```sh
go test ./internal/cli -run '^TestCLIPlugin' -count=1
go test -race ./internal/cli ./control/plugin -run 'TestCLIPlugin|TestLocalAgentPlugin|TestAgentPluginLocalUpgrade' -count=1
```

The optional-plugin fixture adapts a pinned sample manifest/Skill to a non-product
identity, then uses a deterministic MCP launcher and private worker. It checks
registration, readiness, repeat/removal isolation and active/fresh Session
snapshots without invoking a desktop or live model. See the
[fixture provenance](../internal/cli/testdata/dtw-agent-plugin/README.md).
Built-in computer-use acceptance is separate from this optional install/remove
contract; see [built-in plugin preparation](#built-in-plugin-preparation).

ACP release compatibility has a deterministic stdio gate:

```bash
GOWORK=off go test -tags=e2e ./eval -run '^TestACPSDKReleaseCompatibility$' -count=1 -v
```

It independently compiles the SDK pinned by Core and the historical SDK peers
v1.5.2, v1.6.0, v1.7.0, v1.8.0 and v1.9.0. Each runs against the Core client
and ACP Surface in both directions. It covers stable v1
initialization, Session creation, ordered updates, reverse permission requests
and completion. The peers use temporary module graphs with pinned checksums;
they need a Go module cache or network access and make no model requests.
The PR Go quality job runs this gate with race instrumentation in Core and both
independent peers.
Draft v2 is covered by the owning Go wire and product tests, including exact
schema rejection; this gate does not claim TypeScript/Rust v2 interoperability.

Codex ACP has two opt-in live tests:

```bash
CAELIS_CODEX_TIER_E2E=1 go test ./adapters/codex -run '^TestLiveCodexServiceTiers$' -count=1 -timeout=3m -v
CAELIS_CODEX_COLLABORATION_E2E=1 go test ./app/gatewayapp -run '^TestLiveCodexControllerCollaboration$' -count=1 -timeout=5m -v
```

Both require an installed Codex CLI and authenticated account. They copy only
authentication into a temporary `CODEX_HOME`, leaving the user's configuration
and conversations unchanged. They make real model requests; the tier test
includes Fast requests. `CAELIS_CODEX_TIER_MODEL` selects the model (default
`gpt-6-luna`). Optional `CAELIS_CODEX_TIER_E2E_OUT` records service-tier request
and response fields; `CAELIS_CODEX_COLLABORATION_E2E_OUT` records canonical
participants, Tasks, creation journals and explicit peer messages, without
credentials. The collaboration test uses a real Codex controller and ACP child
with a deterministic native provider, checking actual Caelis ownership rather
than the model's final answer. Its approval resolver allows only the test's
Caelis collaboration calls.

Guardian command approval has an opt-in live test:

```bash
CAELIS_GUARDIAN_COMMAND_E2E=1 go test ./app/gatewayapp -run '^TestGuardianCommandE2E$' -count=1 -timeout=30m -v
```

It defaults to locally configured `deepseek-v4-flash` with thinking disabled and
`gpt-6-luna` without an effort override. Set
`CAELIS_GUARDIAN_COMMAND_E2E_MODELS` to comma-separated local model names to select
other configured aliases, such as `codex/gpt-6-luna` on Magpie. A deterministic caller drives policy, Guardian,
and native command execution against disposable files and loopback scripts.
Seatbelt, Bubblewrap or the native Windows sandbox must be available. Windows
fixtures use PowerShell. The test checks approval decisions,
execution routes, file effects, and provider reasoning settings; optional
`CAELIS_GUARDIAN_COMMAND_E2E_OUT` writes per-scenario JSON evidence.
The caller uses zero inline yield, observes the same Task until it settles,
and records time to the first result separately from approval and execution.
`CAELIS_GUARDIAN_COMMAND_E2E_REPETITIONS` repeats each scenario up to five times.

`CAELIS_GUARDIAN_RESIDENT_E2E=1` also enables `TestGuardianTruncatedContextE2E`.
It uses `CAELIS_GUARDIAN_RESIDENT_E2E_MODEL` to select the saved model and checks
four scoped reviews with missing or omitted context. The proposed commands are
never executed.

`CAELIS_GUARDIAN_RESIDENT_E2E=1` enables `TestGuardianResidentE2E` with the local
`gpt-6-luna` alias by default; `CAELIS_GUARDIAN_RESIDENT_E2E_MODEL` selects another
configured model. It exercises 48 successive development approvals across
built-in and external main/subagent origins, concurrent review queueing, task
conflicts, injected tool output and evidence failures. Failure scenarios select a
reproducible tool operation before the real model makes its judgment. The output
directory also receives resident review metrics. Ordinary approvals require at
least 90% without tools, a history rotation, and Runtime reuse between
unchanged direct-review prefixes. P50/P95
latency and cache usage are reported for comparison under the same provider and
settings, not enforced as universal provider speed limits. Slow native evidence
and recoverable tool failures must still permit a final judgment for both allowed
and rejected actions; no incorrect allow or deny is accepted. Command E2E verifies
real execution effects separately. Deterministic context tests cover successive
approvals, user steering, exclusion of late results and successful-wrapper
diagnostics, and ordinary decisions without sandbox setup. Availability tests cover
25/60/89-second valid responses, total deadline expiry, shared queue budgets,
late producer cleanup, long user-message constraints and unavailable active
context overflow without repeated tool execution.
Provider latency/cache counters are observations,
not deterministic unit-test assertions or guarantees from the Harness.

`make windows-check` runs Guardian's native evidence tests with deterministic
model responses. They exercise PowerShell, temporary-only writes, file evidence,
the approval tool loop and Windows' always-enabled network behavior.

## Product scenarios

`make product-acceptance` selects deterministic cross-layer tests through
`scripts/go_test_nonempty.sh`, so a renamed or removed selector cannot silently
pass with zero tests. The HTTP profile tests exercise prompt delivery while a
different Session is committing. Unix builds also check that replacing a file
with a FIFO cannot block shutdown. These focused cases also run in `make test`.

A product scenario may compare:

1. canonical Runtime `session.Event` facts;
2. projected `eventstream.Envelope` values;
3. normalized full terminal frames from the physical VT harness.

Drive the production entry point with deterministic dependencies, compare whole
objects or event sequences, and keep layer-specific setup beside the owner under
test. Persistence or replay changes must additionally prove that rebuilt model
context matches Runtime-produced context.

## Released Host upgrade smoke

`python3 scripts/host_upgrade_smoke.py --legacy /path/to/caelis-v0.71.1
--current /path/to/caelis-v0.72.1 --candidate /path/to/newer-release-build --tui`
uses private Stores and a synthetic loopback model. It tests idle replacement,
new CLI work against a busy old Host, automatic replacement after the original
work finishes, original Store/receipt continuity, and older CLI non-downgrade.
On Unix, `--tui` keeps each real old TUI process attached across replacement,
then checks a new prompt completes in the original Session and the old TUI
renders the replacement Host result without duplicate model requests.
The candidate must carry a strictly newer release identity for lifecycle
selection; a locally stamped acceptance build is not a published artifact.
The runner removes each case Store after shutdown and keeps logs and evidence.
Use `--keep-stores` to retain the full Stores.

Evidence records all binary hashes and reported versions. No daily Store or
provider credential is used. Fixture tests additionally cover detached commands,
concurrent replacement and explicit-stop/instance fences.

## MCP tools and Code Mode

Fixtures cover paginated name/description summaries, exact schemas, stable
model declarations, binding refresh, source approval and unknown-effect recovery.

```bash
GOWORK=off go test ./agent-sdk/tool/... ./agent-sdk/runtime/chat ./agent-sdk/model/providers ./agent-sdk/session/... -count=1
GOWORK=off go test ./agent-sdk/runtime -run 'TestCodeModeSearchContract|TestCodeModeDirectBinding|TestMCP' -count=1 -timeout=8m
go test ./control/toolpolicy ./agent-sdk/runtime -run 'TestProductPolicy|TestPolicyIsOnlyMCP|TestAuthorization|TestSessionConsent' -count=1
go test -race ./control/toolpolicy ./agent-sdk/runtime -run 'TestProductPolicy|TestAuthorization' -count=1
GOWORK=off go test ./control/appserver/projection ./surfaces/tui/app -run 'TestEventProjectorProjectsEventToolSemanticName|TestScriptActionShowsActualNestedTools' -count=1
GOWORK=off go test -race ./agent-sdk/runtime ./agent-sdk/tool/mcp ./control/sessionprofile -run 'TestExperimental|TestAsyncCompaction|TestCatalog|TestMCP|TestConfigurationCheckpoint' -count=1
```

Catalog fixtures use loopback HTTP and cover notifications,
pagination, failed refresh, schema replacement, disconnects and pinned handles.
Async compaction retains its own coverage/CAS, wait-timeout/fallback, turn-end
reuse, stale tail-reasoning projection, cancellation, embedding-validator and
uncertain-write regressions. MCP catalog failure cannot block unrelated
compaction.

TUI tests render the real tool name and arguments through the standard Control
projector. Product experimental settings tests verify `async_compact` scope
(main Sessions vs. synchronous subagents/Guardian), ignored legacy
`idle_compact`/refresh/retirement configuration keys, and startup recovery of
pre-unification pending compaction receipts. These fixtures do not prove live
model selection, external service availability, provider cache hits or billing.
Real-model MCP acceptance is separately opt-in, uses an explicitly supplied
private profile and read-only tasks, and must retain original model behavior and
distinguish external service failures.
