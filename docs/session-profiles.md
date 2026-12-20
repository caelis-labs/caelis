# Session profiles and client extensions

Bot, TUI, headless and ACP are Surfaces of the same Control Host. They use the
same authenticated principal, native Session owner, permission policy and
operation namespace. A Session can use ordinary Host configuration or an explicit
execution profile. That choice controls assembly; it does not create another
client identity or permission system.

The maintained HTTP contract is
[`api/control/v1/openapi.json`](../api/control/v1/openapi.json), with generated
[Go](../control/appserver/wirev1/generated/control_v1.gen.go) and
[TypeScript](../clients/typescript/control-v1.gen.ts) types and a supported
[HTTP client](../control/appserver/httpclient/session_configuration.go).
Surfaces must not import Host-private packages or read the Store directly.

## Protocol and authentication

`GET /api/control/v1/initialize` reports protocol, Envelope and API versions,
capabilities, persistent `store_id`, transient `instance_id`, and build identity.
Protocol acceptance follows consumed semantics and capabilities. Build identity
selects the executable lifecycle; it is not a protocol version allowlist.

Use the Host bearer token or the same trusted in-process principal through
`BindAppServerClients`. There is no application enrollment, connection credential,
Worker grant or client lease. Request bodies and model-generated text cannot
choose a principal. Native Session ownership remains enforced, including for
Task, terminal, participant and approval routes.

Explicit profiles require `session-profiles-v1`. Optional functions advertise
`session-hot-configuration-v1`, `session-native-execution-v1`,
`session-workspace-binding-v1`, `session-background-activation-v1`,
`session-model-capabilities-v1`,
`session-guardian-review-v1`, `runtime-agent-team-v1`, and
`session-atomic-capabilities-v1`. Hosts that enforce
[pinned MCP source consent](#pinned-mcp-source-consent) also advertise
`session-mcp-source-consent-v1`.
`session-profile-control-v1` and `session-profile-children-v1` identify the
implemented profile-aware observation, native control and child paths.
`session-profile-tool-sets-v1` identifies support for the `tool_sets` selector.
`session-profile-computer-use-v1` identifies support for the `computer_use`
member and its Desktop World selection rule. It does not report OS or package
readiness. Require the corresponding capability before sending an explicit
selection that uses the new member.

Paths below are relative to `/api/control/v1`:

| Operation | Route |
| --- | --- |
| Create ordinary or explicit-profile Session | `POST /sessions` |
| Prompt, steer, cancel, close, approve | Existing `/sessions/{session_id}` commands |
| Immutable creation evidence | `GET /sessions/{session_id}/profile` |
| Desired configuration | `GET/POST /sessions/{session_id}/configuration` |
| Model, reviewer and extension health | `GET /sessions/{session_id}/model-capabilities`, `/reviewer-state`, `/mcp-status` |
| Original command result | `GET /operations/{operation_id}` |
| Background authorization | `GET/POST /sessions/{session_id}/background-grants`; `GET .../{grant_id}`; `POST .../{grant_id}/revoke` |
| Historical callback receipts | `GET /sessions/{session_id}/tool-calls` and `GET .../{call_id}` |
| Historical resource content | `GET /sessions/{session_id}/resources/{resource_id}/content` |

There are no `/application/*` routes. Old application credentials are not accepted.
Background revocation uses a stable operation ID.

## Operation ownership and recovery

Persist exact request bytes and a globally unique operation ID before dispatch.
Writes use matching `operation_id` and `Idempotency-Key`; native revision fences
also use `If-Match` where specified. IDs are shared across actions for one
principal. A different payload, target or action under a retained ID conflicts.

The common Control ledger records intent before dispatch and the original result
afterward. Configuration and background-grant mutations commit their
domain change and command receipt in one SQLite transaction. Their typed results
are `CommandResult.configuration` and `.background_grant`.
A no-op also returns a retained receipt. Creation, native execution and closure
retain their original Session/Turn identities and conservative unknown outcomes
when durable completion cannot be proven.

`GET /operations/{id}` observes the original result without dispatch or retention
refresh. It can reconcile incomplete native commands only from their original,
exact durable evidence. Current Session state is not a substitute for an original
receipt. Missing or expired evidence does not prove no effect occurred and never
authorizes replay or a fresh ID. Known rejection is a retained result too; reading
it does not report a committed configuration or refresh its retention.

New commands use the common ledger retention policy. Incomplete and unknown work
is retained conservatively. Imported historical permanent receipts remain
permanent, including after later proof resolves an unknown. Never turn admission
(`accepted` or `committed`) into a claim that the Turn or external effect finished.

## Runtime Agent Team and legacy reviewers

`runtime-agent-team-v1` makes Runtime AppConfig the single model authority for
breeze, orbit, zenith, guardian and guardian-screen, including their
effort and speed. TUI Team and Control agent binding commands edit that same
configuration. Main conversation/Worker model selection remains Session-local;
`self` uses that main selection. An unbound Guardian uses the
existing Session main-model fallback; resetting a delegation role removes it.

Native `self` resolves its profile, capabilities and provider from the same
Session main-model snapshot. Host capability edits do not invalidate an active
Session's independent effort. Named Team participants resolve current Runtime
configuration and materialize credentials into their existing process-local
child pin before preparation; they never refresh the parent's main-model lookup.
Explicit provider deletion and child pin admission checks remain in force.

New auto-review profiles omit `reviewer`. Existing valid `reviewer` values,
including Bot-generated MiMo overrides and explicitly supplied historical
Application overrides, no longer select execution models. They remain byte-for-
byte creation evidence for request digests and receipt recovery. This is a read-
time semantic migration: no database edits, new Session, Task recreation, Dream,
or background maintenance Turn is required. Manual approval mode and all sandbox,
permission, source and ownership boundaries remain unchanged.

`reviewer-state` reports the current Runtime Guardian (or current Session main
fallback), not the historical profile field. `ready` checks local assembly only.
Clients must negotiate `runtime-agent-team-v1` and must not compare the reported
model to a legacy creation reviewer. Older clients that enforce that equality
need a client upgrade; Core does not preserve a second fixed-reviewer mode.
New Bot clients refuse an older Host without `runtime-agent-team-v1`, including a
busy Host that cannot yet be replaced. Upgrade client and Runtime together;
preserve busy work and reconcile original Sessions and receipts after idle
replacement.
No history/receipt schema is removed, so legacy creation evidence has no scheduled
removal while those identities remain recoverable.

Team changes use the existing configuration revision and cache invalidation.
An already selected model request keeps its model/effort/speed; a review also
freezes the optional classifier and deferred Guardian before screening. Completed
approvals are never revisited and the underlying action is not replayed. Empty
Guardian assessment recovery is a separate concern, unchanged by this contract.

## Configuration and native execution

An ordinary Session samples ordinary Host configuration at Runtime activation;
Agent Team roles are resolved from the current Runtime configuration on each call.
An explicit profile pins its creation identity and execution boundaries, and
samples its desired configuration at each model request. These are two assembly
choices in one Session owner. Updating an ignored native model field on an
explicit-profile Session is rejected; use its configuration patch.

Ordinary requests specify the working directory with top-level `cwd`. Requests
with `profile` specify it with `profile.workspace.cwd`, for example the absolute
path to a Bot Notebook. Both use the Host's default workspace when their CWD is
omitted. The Host resolves the directory and records its canonical workspace
address in the Session. Inspect, list and reconnect use that recorded address.
The current model and approval mode appear in Session presentation. Profile
model changes use the configuration patch, and creation-bound approval settings
appear without an editable selector. The durable controller determines support
for native compaction and external ACP commands.

Existing Sessions retain their stored workspace and controller, including
profiles created under `<Store>/applications/<sessionID>`. Control recognizes
legacy managed markers when resolving child visibility and detecting incomplete
bindings. New explicit profiles use the creation digest and authorized profile
binding to recover their configuration and execution grants. Inspect, reconnect and listing omit legacy
activation markers for ordinary root Sessions.
Reopen and retries keep the original Session ID, creation digest and receipt.

Creation requires `version`, `model` and `execution`. It may
select MCP servers, Skill directories, workspace access, permissions and
process configuration. Core owns native request guidance. Clients can put
task-specific constraints in the ordinary user prompt, for example in a short
labeled section before the user's input. The section has user-message authority.
A Bot can provide private memory through an explicit MCP or Skill integration.
Control owns history, tools, approvals, sandbox policy and recovery.

With `session-assembly-v1` all native Sessions use one Runtime builder and
one AssemblyResolver. For explicit creation, `inherit.cwd_instructions` opts
into the configured user prompt and global and workspace AGENTS.md. It defaults
to false. Ordinary Sessions include those instructions and select all six
optional tool sets. Select those sets explicitly and match the model, effort,
speed, workspace, permissions and package selections to reproduce that input.
A set such as `planning` only selects a tool. It never selects a different
builder. Platform availability and execution authority still apply.

`execution: tools-only` exposes selected extensions and coordination tools without native
file/command tools. `workspace-write` uses the ordinary native sandbox and
approval owner. `permissions.mode: danger-full-access` selects the ordinary Host
execution route; MCP and external effects still pass the relevant approval checks. Workspace CWD/access, execution, process environment, permissions
are creation-bound. Canonical directories are checked at activation
and before effects; redirection cannot expand a bound directory.

`tool_sets` selects optional sets of model tools. Omission on creation
preserves the existing defaults. Both execution modes enable `collaboration`
and the Desktop World selection (`computer_use`) by default.
`workspace-write` also enables `fs` and `shell`.
An empty array clears the optional sets, and a nonempty array adds the named
sets. Core rejects unknown sets, duplicates, and null.

| Set | Model tools | Execution |
| --- | --- | --- |
| `fs` | `Read`, `ViewImage`, `Listen`, `Write`, `Patch`, `Glob`, `Grep`, and workspace file sources for `js_exec` | `workspace-write` |
| `shell` | `RunCommand` | `workspace-write` |
| `web` | `WebFetch` and `WebSearch` | Both |
| `planning` | `Plan` | Both |
| `collaboration` | Participant discovery, reading, messaging, waiting, and `StartThread` for the root Session | Both |
| `computer_use` | Core-selected Desktop World package, its Skill and its direct `apps` and `exec` tools on supported builds | Both |

`native_tools` retains its existing allowlist and filters the selected `fs`
and `shell` members. Omission retains all members, and `[]` filters all of
them out. Core retains the filter across changes to `tool_sets`. File-backed
`js_exec` requires `fs` and inclusion of `js_exec` in that filter. Inline
`js_exec`, `Task`, and `Skill` form the implicit minimal tools. `Task`
continues to control previously admitted work.

`Listen` is available to audio-capable models. It reads a local WAV, MP3,
or Ogg audio clip up to 4 MiB under the same path policy as `Read`. The clip
is sent inline to the selected model and retained in Session history. Use
short excerpts within the provider's duration and decoded audio limits.
For videos, an Agent with `shell` can use an installed FFmpeg through
`RunCommand` to extract a mono 16 kHz WAV and timestamped frames, then
inspect them with `Listen` and `ViewImage`. Sampling can miss events
between frames. This workflow needs no provider file storage.

`WebSearch` uses native search from the model selected for the Turn. A model
or endpoint without native search returns an unavailable result. `WebFetch`
uses the SDK public URL policy. Direct and scripted `Plan` calls update the
same Turn plan, which clears when the Turn finishes.

A client can select workspace files, web, shell and Desktop World
with this profile fragment:

```json
{"tool_sets":["fs","web","shell","computer_use"]}
```

This selection omits the Core collaboration tools and instructions.
Omitting `computer_use` from an explicit array excludes the selected Desktop
World package, its Skill and its MCP directory from that Session. Other MCP
and Skill sources keep their own selection and discovery rules. Code Mode
uses the same optional tools offered to the model, alongside its MCP catalog.
Collaboration guidance follows the assembled collaboration tools. Control
clients use their existing participant APIs independently of the
model tool sets. All tools use their existing approval and sandbox policy.

Native command/file execution uses the SDK Runtime lifecycle. Closing that
Runtime rejects delayed launches, filesystem effects and interactive input.
No independent client lease can revive it.
See [Execution Configuration](execution-configuration.md) for shell and
environment behavior.

`POST .../configuration` requires `expected_configuration_revision` and `patch`.
Model, effort, tier, tool sets, native tools, MCP servers and
Skill selections can change. Omitted fields preserve values and null is rejected.
A supplied `tool_sets` array replaces the stored selection. Use an empty array
to clear optional sets. The update attaches or releases the Session's Desktop
World connection when its selection changes. Other Sessions keep their own
leases. Live Skill loading follows the new selection. Previously pinned Skill
descriptions follow the normal compaction boundary. Workspace,
execution and permissions cannot be changed through a patch. The legacy reviewer
field is retained as immutable creation evidence and cannot be patched.

Omit `tools_version` and `tools` on new Sessions. Callback dispatch is retired.
Old catalog identities and receipts remain readable. A configuration CAS may
clear the inert catalog with `tools: []` alongside its MCP replacement.
Nonempty catalogs are rejected on writes.

Configuration revision is separate from native history revision. The immutable
creation profile/revision remains evidence; `configuration.profile` is the sole
current desired configuration. `last_request` records the revision and
request/Turn identity actually admitted. Rejected updates alter neither desired
configuration nor an already issued request. A successful update affects the next
model request, including a continuation in the same Turn, subject to the pinned
Skill metadata described below. Already admitted work keeps its original snapshot.

With a native driver, a profiled Session discovers Skills in Core's workspace and global directories.
They also load the Host MCP catalog and MCP files in a trusted workspace. Use
`skill_dirs` to add absolute directory paths. A directory containing `SKILL.md`
selects that Skill, and other directories are scanned for immediate child Skills.
`mcp_servers` adds Server definitions. Explicit names take priority over defaults.
Clearing an explicit list leaves default discovery available. The resident Runtime
watches MCP files and applies changes per server. If a committed configuration
cannot be applied, Core blocks new MCP calls until reconciliation succeeds and
reports a status warning. Calls already dispatched can finish. `plugins` selects
packages independently.

Core accepts old `inherit.skills` and `inherit.mcp` fields for wire compatibility.
Both values use default discovery. Existing `skill_roots` entries still select
exact roots. Use `skill_dirs` for new requests.

MCP and Skills use standard assembly and progressive disclosure. `tools.search()` inside `js_exec`
lists the current MCP catalog. `Skill` resolves known names against the current
explicit profile and selected directories at call time, including Skills added
after the Session started. The system prompt retains the advertised names and
descriptions through ordinary requests. The first admitted main provider request
that uses a new compaction summary pins its updated list. Standard MCP grant ownership
is shared across Surfaces using the same Host/workspace/server configuration.
Default MCP discovery in a `tools-only` Session uses the Host and workspace
trust rules. MCP servers use their configured transports and processes. The
product source policy still governs each tool call, including remembered grants
and the Desktop World application scope.
There is no Bot-specific MCP permission owner. Status reads do not activate
Runtime, start servers or scan new directories. Failed selected roots/servers
remain visible rather than being silently replaced by ambient capabilities.

## Pinned MCP source consent

A trusted application that controls an explicit service may satisfy the source
approval for specific calls in one native profile Session. Only the authenticated
Control owner can write the profile. All clients with that authority share the
same trust boundary. Core cannot establish ownership of an executable or a
remote endpoint from the declaration. Pin and protect the installation or
endpoint independently. The service must enforce caller and resource ownership,
including which jobs a caller may stop.

1. Require `session-mcp-source-consent-v1` before sending rules. Without it,
   omit the field and retain normal approval. Existing profiles have no rules.
2. Declare the service in `profile.mcp_servers`. For stdio use an absolute
   executable and working directory. To discover pins before the first prompt,
   subscribe to the Session and add the server with a configuration update.
   Status reads alone never start a connection.
3. Verify the server declaration against the application's own trusted source.
   Read `GET /sessions/{session_id}/mcp-status` at the desired configuration revision.
   Use a ready, non-stale explicit server without a plugin ID. Verify the remote
   tools and take their individual `tool_details[].source_fingerprint` values.
   Never auto-approve a newly observed fingerprint or infer trust from annotations.
4. Submit the complete `patch.mcp_servers` selection with the expected configuration
   revision and a fresh operation ID. Verify the committed configuration. A known
   pin may also be supplied at creation. The following example shows one service
   with illustrative fingerprints.

```json
{
  "name": "jobs",
  "transport": "streamable_http",
  "url": "https://service.example.invalid/mcp",
  "source_consents": [
    {
      "tool": "tasks",
      "source_fingerprint": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      "scope": "operations",
      "operation_path": "request.type",
      "operations": ["read", "stop"]
    },
    {
      "tool": "models",
      "source_fingerprint": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
      "scope": "tool"
    }
  ]
}
```

Use the exact remote tool name once per server. A `tool` rule covers every valid
call to that tool. Reserve it for tools whose entire contract the owner accepts.
For a multiplexed tool use `operations` with a nonempty list and one dot-separated
path through JSON objects. The final value must be an exact, case-sensitive
string. Missing, ambiguous, malformed or unlisted operations confer no consent.
No wildcard, type conversion, array traversal or default operation is available.
Delegation and scheduling writes retain normal approval unless explicitly covered.

The pin binds the original server name, transport, launch arguments or endpoint,
effective stdio launch identity, server implementation, negotiated protocol and
listed tool definition. A changed fingerprint requires fresh owner verification.
The fingerprint cannot detect an implementation swap that preserves all these
inputs. Replacing the server list without its rules clears consent, including
when an older client writes the list. Omitting the list preserves it. A rule-only
change retires old call handles, and already dispatched calls may finish.
No rules transfer to inherited servers, plugins, children or external ACP drivers.
Core rejects rules on plugin proxies and ACP declarations. Independent policy
checks, approval requests, remembered grants and dispatch guards still apply.
Matching calls create no reusable approval or configuration-wide policy rule.

## External ACP main models

Use the public Session profile capability and the Host's ModelProfile catalog
to select an external ACP driver. For example, set `profile.model` to the
catalog's Antigravity profile ID and choose one of its supported efforts.
Core resolves the driver and options, with the usual ACP readback, permission
requests and same-Session recovery. An unresolved explicit model or
unrepresentable service fails without falling back to a different driver.

A native driver connects the authorized `mcp_servers` entries in Core.
For a local external ACP driver, Session new, load or resume carries exactly
those explicit declarations through ACP `mcpServers`. The Agent owns the
connections, tool discovery and execution. Stdio requires the Session working
directory and a locally resolvable executable. HTTP and SSE require protocol
and Agent support. Core sends no profile-level headers, environment or project files.
Conflicting names are rejected. Children do not inherit the main driver's
declarations. An explicit profile requiring declared servers or Thread
collaboration must use a local executable launcher. The host's ambient MCP
directory, plugins, native tool sets and instruction assembly apply to the
native driver.

The Session's collaboration policy controls the separate `caelis` MCP server.
A profile that excludes collaboration receives neither the server nor a
Thread credential. Enabled Sessions use the ordinary ACP Thread tools and
current Session/epoch authorization. Agent permissions follow standard ACP,
including the configured Guardian for Auto Review. An Agent's project
configuration and native tools remain under that Agent's own control.
Bot-specific functions require an explicitly authorized integration; the
shared collaboration server provides Thread tools.

For an ACP main driver, `last_request` identifies one accepted ACP prompt by
its Core Turn ID and dispatched profile revision. It does not observe the
Agent's internal model calls. A rejected or unconfirmed prompt leaves the
previous entry intact. ACP v1 supplies positive evidence with a normal
terminal prompt response. ACP v2 records the insertion receipt while the Turn
is still running. Activity settlement does not write another admission.

## Native plugin selection

Ordinary native Sessions also support plugin selection when the Host advertises
`native-session-plugin-configuration-v1`. They are created without `profile` and
retain native models, Team, tools, sandbox and approval authority. Their existing
`/configuration` response contains `native` instead of `profile`:

```json
{"session_id":"worker-session","revision":"1","native":{}}
```

An absent `native.plugins` inherits optional Host plugins at activation. Submit the
existing configuration CAS with `patch.plugins` to choose package roots. A
present `native.plugins: []` disables optional package contributions with no Host fallback,
including after reconnect. Desktop World remains available through its
[whole-package defaults](plugins.md#built-in-computer-use): an enabled global
DTW override or Core's embedded fallback. This does not inherit other optional
global plugins. Changed DTW sources require fresh discovery and app approval;
grants do not move between sources or Sessions. This differs from the optional plugin catalog
of a Profile Session. Clients must retain this presence distinction, including
when comparing a desired empty selection with an inherited selection.

For ordinary Sessions only plugin selection is accepted through this endpoint;
native model and policy changes keep their existing APIs. A changed selection
requires quiescence: active Turns, Tasks, approvals or canonical execution fences
return conflict. Control retires the idle activation under its existing admission
gate before committing the shared configuration/operation transaction. Later
activation samples normal native configuration and the selected packages.
Status observes the selected Session without starting a dormant Runtime. An
external ACP controller does not support this native assembly override.

Hosts advertising `session-native-plugins-v1` accept `plugins` in creation
profiles and configuration patches. Each entry selects a canonical absolute
`root` of an externally owned native package. Core uses its existing Plugin
parser to derive package identity, version, MCP and namespaced Skills together.
A Session rejects duplicate package identities, overlapping MCP namespaces and
ordinary MCP/Skill selections that duplicate the selected package. It never
chooses a version by tool name or by the highest version number.

For example, an application can select its reviewed bundle without changing the
user's standalone Core registration:

```json
{"plugins":[{"root":"/absolute/immutable/desktop-world-0.3.3"}]}
```

Optional `mcp_servers` entries inside a plugin selection replace the launch of
named servers declared by that package with Host-owned stdio proxies. Each uses
the package's original server name, a command and arguments, and `work_dir` equal
to `root`. The authenticated Host caller owns verification of the package and
proxy; model output and remote MCP metadata cannot select them. Credentials,
plugin-ID overrides and trust flags are not profile fields. A Bot can retain its
existing per-message generation and owner fence in this proxy. Core retains the
package-derived policy and binds the actual proxy launch, package root/version,
remote implementation and schema in the MCP source identity.

Selection uses the existing configuration revision, CAS and admitted-request
snapshot. Omission preserves a patch's selection; `[]` clears it and `null` is
invalid. A changed selection applies to the next model request; already admitted
work retains its original snapshot and receipts. Package roots must remain
immutable while selected: use a new root for an upgrade. This profile extension
selects MCP and Skills, without activating package hooks or contributed Agents.
Native profile `PLUGIN_DATA` is private to its Session, separate from standalone
Host registrations. A launch proxy owns its own private package environment.

Application-managed Sessions can select an explicit package while ordinary
Core/TUI Sessions retain their Host registration. Neither choice overwrites or
uninstalls the other. Native children inherit the explicit package selection,
not another Session's app grants. Desktop World app approval remains bound to
its exact app, Session, owner, source and schema; no whole-plugin desktop grant
is created. Package assembly status is distinct from MCP connection readiness.

## MCP discovery and upgrades

Code Mode uses the same argument schema as each tool in the model request.
Call a declared tool by its original name in JavaScript where that name is
available as a direct binding. Use `tools.call(name, args)` for any available
Session tool whose schema is known. Returning the original Body preserves the
tool's content and media.

`tools.search()` lists lightweight entries for declared and deferred tools.
Queries match all words and rank exact service and method matches first. Pass
`next` as `after` with the same query. Entries recommend the available
JavaScript call syntax. `tools.search({name})` returns the complete schema and
refreshes a stale binding. `tools.search({names})` returns up to 16 individual
schema entries or error codes in the requested order, within the existing call
and reply budgets. Deferred tools stay behind Code Mode discovery and calls.
Supported embedded Desktop World builds declare the selected package's
`apps` and `exec` as model tools after the Session assembles their MCP directory. See
[built-in computer use](plugins.md#built-in-computer-use).

An explicit Session configuration commit applies MCP changes automatically.
A configuration write can prepare an observed Session before its first prompt.
The Host publishes inherited MCP configuration changes to resident ordinary and
Application Sessions. Explicit profile servers keep precedence by namespace.
See [MCP lifecycle](mcp-tool-lifecycle.md#directory-refresh-and-revocation) for
shared connections, directory readiness and binding replacement.
`POST /sessions/{session_id}/mcp/refresh` refreshes a named connected Server's
tool directory.

Use `GET /sessions/{session_id}/mcp-status` to observe the desired revision
and the target Server. A configuration receipt can precede tool readiness.
`ready: true` reports that the current connection has published
a dispatchable directory. Check the expected tool in that directory before
using it. Tool authorization still applies at invocation.

A Session containing a retired dual-name tool record cannot be resumed.
Code Mode may call a known original name directly, and its first call
without an existing binding pins the current real Tool identity/version. Canonical
search receipts and typed nested ToolCall bindings for Code Mode tool executions
remain reusable across fresh workers, compaction and resume. A change to the bound
Code Mode source/schema fails stale
until `tools.search({name})` explicitly refreshes the complete schema and binding.
Discovery grants no permission and never
authorizes replay of an unknown external effect.

## Sources, children and approvals

Prompt sources are `user`, `application_summary`, `external_material` and
`authorized_background`. Collected user input is user authority; summaries and
external material are not. Core records background authorization, while the
Surface owns its timer or scheduler. Create a grant with `source` and
`authorization_operation_id`, then supply `grant_id` only for an authorized
background prompt. Core derives the authorized source from the grant and checks
its Session/principal and revocation. A model cannot mint or widen a grant.

Native participants/Tasks create independent child Sessions inheriting the
explicit parent profile and pinned native model placement. Durable relations keep
root Session, parent Session, Task and original input source. Child preparation
uses the common configuration command. Child prompts cannot relabel background
work as a fresh user request. Provider and approval waits recheck root lifecycle
and authorization before collaboration effects. Nested delegation remains subject
to the native participant rules.

Approvals retain the exact native Session, handle, run, Turn, canonical item and
request IDs and original option IDs. A Boolean is not a substitute for native
choices. Reviewer readiness is observational and creation-bound. Only the first
valid decision for the current approval head settles it; other Surfaces observe
the same settlement. Provider call IDs may repeat and are not canonical item IDs.

## Historical callback receipts

When Core opens an existing Store, it settles unclaimed callbacks as
`cancelled` and claimed callbacks without a result as `unknown`. The original
call ID, arguments, source and configuration revision remain available to the
same owner through the read-only tool-call endpoints. Completed receipts retain
their original outcomes and content. The history records what the Store knows
about the original effect and grants no execution authority.

The Session codec retains historical callback result layout markers for replay,
including typed text, media and the original receipt. Keep profile and receipt
readers until the supported upgrade floor excludes callback-writing Hosts.

## Files and retained content

Use native file tools within the Session's permitted paths. A client can stage
an input file and provide its path or send supported images as typed prompt
content. For delivery, link the output file in the reply. Clients own file
access checks and any copies they retain.

Only stored bindings and configuration snapshots discard the retired
`artifacts` selection on read. An explicit empty list stays empty. New profiles
and patches reject the retired name. No Store rewrite is required.

While historical messages reference Session resources, the original owner
can retrieve unexpired content by ID, including after closure. Control checks
ownership, size, expiry and SHA-256. Clients verify the returned descriptor
and bytes. Original command receipts retain `session_resource` descriptors.
The opaque `application-resource:` links in old callback results convey no
access rights.

## Persistence compatibility

Store schema 6 holds Profiles, desired configurations, historical callback
receipts, resources, grants, and common operation receipts. The isolated importer
[`control/internal/storemigration/applicationv3`](../control/internal/storemigration/applicationv3/doc.go)
transactionally imports schema 1/2 data, validates identity/digests, then drops
retired `app_*` tables. It preserves original Session/child/resource/callback IDs,
bytes, provenance and known/unknown outcomes without replay. Schema-1 desired
configuration retains its original native tool selection. No current execution
path reads the retired schema.

Upgrades from schemas 3 through 5 advance only the format marker. Explicit Profiles
can persist `source_consents` in schema 6. Ordinary Session plugin selectors remain
under the same configuration owner, and never enable Profile background grants.

Historical connection-scoped operation IDs map deterministically into the common
principal namespace. The importer owns this mapping; clients migrating journals
must preserve original provenance and use the mapped receipt ID for observation.
The inert archive retains original records for audit, not execution authority.
Imported permanent receipts remain permanent. Conflicting or corrupt evidence
aborts the complete transaction rather than inventing completion.

The `app_schema` format marker prevents an older Host from opening a Store it
cannot read. See [Release](release.md#unified-control-and-store-upgrades) for the
backup and restore procedure.

## Verification

`make client-protocol-check` verifies generated outputs against the single schema.
Owning tests cover the Store importer, command transaction/recovery, public wire,
real HTTP Host with deterministic providers/MCP, and independent public clients.
The [process interoperability runner](../scripts/control_compatibility/README.md)
checks restart and optional compatible peers without a legacy release baseline.
Fixture/process evidence does not establish native Bot UI or live-account
acceptance. See [Testing](testing.md) and [Release](release.md).
