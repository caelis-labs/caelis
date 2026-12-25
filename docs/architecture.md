# Caelis Architecture

Caelis follows one dependency direction:

```text
Presentation Surfaces -> Control -> Agent Runtime / SDK
```

Physical package movement is not an architecture goal. Ownership follows
semantics, and each capability has one authoritative data path.

## Session assembly

The TUI adapter and Control HTTP submit to the same Host. An ordinary Session
(including a native Bot Worker) derives its defaults from the Host. A Session
created with a profile (including a Bot resident) supplies explicit selections,
an immutable execution boundary and a revision owner. Both become
`effectiveSessionConfig` in `app/gatewayapp/reconfigure.go`. One builder installs
the sandbox, policy, Skill catalog, MCP source, prompt, tool selection, ACP
control plane, Runtime, Guardian, kernel AssemblyResolver and Gateway.

The resolver consumes an admitted revision for each unsent request when one
is present. This keeps updates, revocation and request receipts at the
authority boundary. AgentSpec construction and provider request composition are
shared. Only a grant on the originating Session authorizes private extensions.
Child targets and approval queries stay inside their own creation authority.

`TestSessionAssemblyParityHTTP` compares serialized first and continuation
requests after a real workspace read through the TUI adapter and both HTTP
creation forms. The [Session contract](session-profiles.md) describes the
configuration defaults and lifecycle.

## Layers

| Layer | Owns | Must not own |
| --- | --- | --- |
| Surfaces | TUI, headless, and ACP presentation; input collection | Model, tool, sandbox, policy, persistence, replay, permission, or lifecycle decisions |
| Control | Product configuration, Agent assembly, placement, Session and endpoint lifecycle, permissions, replay, orchestration, controller selection, and handoff | Presentation layout or reusable provider/runtime mechanics |
| Agent Runtime / SDK | Reusable model, tool, Session, sandbox, policy, task, participant, and Runtime contracts and implementations | Caelis product configuration, Host composition, product wire transport, or presentation |
| Host-private composition | Process startup, concrete services, transports, credentials, stores, Runtime activation, and shutdown | A second product semantics API |

ACP is the interoperability language shared by built-in and external Agents.
`acp-go-sdk` owns standard wire contracts and connections. Reusable normalized
semantics belong in the SDK; Caelis projection, compatibility, and permission
translation stay with the focused Control, Host-private, or Surface owner that
uses them.

## Documentation owners

- This file owns the layer, repository, Host, and current-state map.
- [Agent SDK Boundary](agent-sdk-boundary.md) owns reusable Runtime, durability,
  concurrency, tool, and instruction-authority contracts.
- [Control Client Compatibility](control-client-schema.md) owns shared wire field evolution and peer capability boundaries.
- [ACP Projection Contract](acp-projection-architecture.md) owns Envelope,
  live/replay, Task, and Surface projection rules.
- [Participants](participants.md) owns user-facing collaboration setup and workspace controls.
- [Session profiles](session-profiles.md) owns explicit Session profiles, revisioned configuration, background grants, historical callback
  receipts, resources, and the legacy Bot Mode removal.
- [Experimental features](experimental-features.md) owns the opt-in catalog, Host defaults, activation readback and TUI/API configuration.
- [Execution Configuration](execution-configuration.md) owns native process
  environment and shell assembly, creation-bound scope, and restart defaults.
- [Shared Workers](shared-workers.md) owns ordinary native Session creation,
  concurrent TUI attach, steering receipts and Bot subscription integration.
- [Model Connections](model-connections.md) owns Host settings clients and
  interactive provider authentication over HTTP.
- [External ACP Agents](external-acp-agents.md) owns onboarding, authentication,
  model selection, endpoint compatibility, and disconnect behavior.
- [Testing](testing.md) and [Release](release.md) own their procedures.

Implementation details belong in package comments and tests. Completed migrations
and acceptance history belong in Git and CI, not in this map.

## Repository map

| Path | Responsibility |
| --- | --- |
| `cmd/caelis`, `internal/cli` | Process entry, mode selection, local Host discovery/start, explicit remote attach, and embedded fallback |
| `surfaces/tui`, `surfaces/headless`, `surfaces/acp` | Concrete presentation and transport-facing Surface behavior |
| `surfaces/internal/*` | Private shared presentation components, not product APIs |
| `control/appserver` | Principal-bound aggregate product-client contract, Session feed/replay, lifecycle write gate, commands, approval recovery, and operation ledger |
| `control/appserver/eventstream`, `projection`, `wirev1` | Typed Envelope vocabulary, canonical projection, and versioned HTTP/SSE schema |
| `control/taskstream`, `control/appserver/taskstream` | Session-authorized Task directory, observation, and Task-to-Envelope projection |
| `control/streamspool`, `control/streamspool/memory` | Product-neutral Control cache records and the bounded in-memory window implementation |
| `control/modelcatalog`, `modelconfig`, `modelprofile`, `placement`, `agentbinding` | Provider and model discovery, credentials/configuration, selectable profiles, placement, and fixed Agent bindings |
| `control/agents` | External ACP Agent identity, preparation, connection, and configuration |
| `control/sessionprofile` | Explicit Session execution profiles, revisioned desired configuration, MCP/Skill selection, background activation grants, historical callback receipts and read-only resource content; common command admission/receipts remain with `control/appserver` |
| `control/collaboration` | Session-scoped participant discovery, public-result observation, shared messages and reader positions, mailboxes, collaborator prompt slices, and expiring external grants |
| `control/mcpconfig`, `control/plugin`, `control/status` | MCP assembly inputs, plugin lifecycle, and product status read models |
| `app/controlserver` | Authenticated HTTP/SSE Host listener, policy, readiness, and drain |
| `app/gatewayapp` | Product Host composition, Session Runtime registry, concrete Control services, and shutdown |
| `app/gatewayapp/controladapter` | Host-private server assembly; `local.NewAppServer` is the sole production root that receives a concrete `gatewayapp.Stack` |
| `internal/kernel` | Product Session/Turn coordination and main Runtime integration |
| `internal/controlprompt`, `internal/controlprompt/appserveradapter` | Private prompt parsing and adaptation over focused AppServer clients |
| `internal/controlassembly`, `internal/controlplane`, `internal/acpagentbridge` | Private Agent assembly, endpoint/handoff coordination, and external ACP integration |
| `agent-sdk/*` | Reusable SDK package tree in the root Go module |
| `platform/*` | Platform-specific product support |

Stable product capabilities belong in coherent `control/*` packages. Concrete
composition remains private under `app/*` and `internal/*`; those paths are not
a second supported product API.

## Product Host and clients

There is one live Control Host per Store. A normal TUI, headless, or product ACP
launch discovers or starts the managed local Host and binds authenticated
AppServer clients. `-control-url` selects an explicit Host. `-embedded` is the
single-process exception; automatic embedded fallback is allowed only after
proving that no Host owns the Store and managed startup failed.

Presentation exit and executable installation do not stop the managed Host.
Each managed application launch serializes Host selection for its Store. A newer
release stages its executable separately and asks the observed Host to close
admission atomically while idle, then starts the new one. Active mutation dispatch,
running Session turns reject implicit replacement. Idle Sessions, detached Tasks,
child execution references and Bot/TUI subscriptions do not. A busy Host remains usable: the new CLI attaches and a short-lived lifecycle
waiter retries replacement after actual work completes. The waiter owns no
Store writer and retires if the observed instance stops or changes. The isolated
pre-v0.72.2 transition permits the older public shutdown after a work-state read;
see [compatibility](control-client-schema.md#managed-host-replacement). Explicit stop/restart still cancel active work. The replacement must report the expected build identity and readiness
before the application attaches. An older client never replaces a newer running
release. Explicit lifecycle commands remain available through
`caelis service start|stop|restart|status`. Shared files are durable truth, never a
substitute for live Host authority.

Managed clients follow replacement discovery only after authenticating and
checking the new instance's identity, protocol, and capabilities. Reconnection
never starts a Host from the observing client's executable and never retries a
dispatched mutation. The TUI makes bounded attempts to restore a lost Session
observation through the existing reconnect bootstrap and atomic history view.
It preserves local input, refreshes approvals from current Control state, and does
not resubmit interrupted work. Session closure and incompatible or unauthorized
Hosts end automatic recovery.

Managed startup retains and reaps the exact launched process until its identity
is ready. A child exit ends readiness polling immediately; phase durations and
the complete cause stay in the owner-only service log. Startup failures expose
a stable `CAELIS_STARTUP_*` code and bounded public description. Recognized
compatibility repair belongs to `caelis doctor`. It stops the local Host, holds
exclusive Host ownership while the persistence owner applies the resumable
repair, then starts the Host and validates current status. Sessions with pending
workspace repairs cannot activate until the repair completes.

`caelis doctor --session ID --prune-attachments-before RFC3339` previews removal
of one Session's attachment instances created before the cutoff. Add
`--apply-attachment-prune` to acquire exclusive Host ownership and remove those
instances, including images still referenced by history. The next local launch
starts the Host again. Events and Tasks keep
their receipts and show an unavailable image on subsequent delivery. This
operates on the selected Session's attachment directory. A queued child prompt
whose image was pruned records a failed admission before sending.

`control/appserver.AppServerClients` is the aggregate capability boundary used by
product clients. Focused Control packages remain the semantic owners behind it.

Host status owns a bounded, disposable usage read model shared by its requests.
It builds from durable Events once, then reads only after the recorded sequence
through an immutable Session/event checkpoint. Canonical invocation receipts and
the existing legacy-state accounting retain authority; the read model performs
no writes. It retains usage metadata and Runtime token estimates rather than
transcript payloads, and uses the existing receipt deduplication and context
estimator. A changed accounting cut reprojects those compact facts, including
late receipts that supersede older measurements. Child membership and each
child's durable cut are observed anew; these are per-Session cuts, not a global
transaction across independent Sessions. Restart or eviction rebuilds on the
first query. Execution and model-context replay never read this status cache.
Full status returns an accounting read error rather than presenting a partial
total. Remote ACP children without a local Session still use the existing Task
gauge fallback.

Task observation is independently delivered and never joins the Session feed, so
a slow Task observer cannot delay or reclassify the parent Turn. Visible child
Tasks keep a healthy subscription across activities. Running Tasks retry transient
observation failures with bounded fast retries and a cooldown between recovery
windows. For a finished activity, the TUI bounds retries and distinguishes an
empty history from an unavailable one. Reopening the pane or starting another
activity can resume observation. Hiding the pane or losing access stops retries.
Observation failures retain the mounted transcript and committed cursor and
never resubmit execution. Unknown execution outcomes and reconnecting output
are displayed separately from execution failure.

Host-private adapters depend on focused services. They must not retain a concrete
`gatewayapp.Stack`, a Runtime lease, the root Runtime composition, or bound Stack
methods. `Stack` is the process composition root, not a reusable service locator.

## Session Runtime lifecycle

The Host owns process-lifetime authorities and a Session Runtime registry keyed by
durable Session ID. Creating, inspecting, listing, or reconnecting a Session does
not by itself assemble execution state.

The first work-bearing activation samples one complete AppConfig and workspace
snapshot and builds an independent Runtime composition. Session main-model and
workspace assembly stay activation-bound except for their explicit update paths.
Agent Team placement uses the canonical AppConfig configuration revision on each
new call, including calls from already activated Sessions. Accepted work and durable running Tasks keep it
resident; observation may retain it after activation, but never grants execution
authority. Once work is idle and the last observation closes, Control releases
the Runtime. The next activation samples current configuration.

Ordinary default-model, plugin registration and sandbox changes affect later
activations. During an activation, the `Skill` tool discovers current Skills in
the Session's selected directories and bundles on each call. The main-model
instructions pin their list of Skill names and descriptions in durable Session
state. The first main request assembled with a newly adopted compaction summary
refreshes that list. Async compaction generation keeps the instructions of its
source request. Team bind/reset changes affect the next role invocation; an ongoing
model request or review retains its resolved model, effort and speed. The optional
approval classifier and its deferred Guardian share one captured Team revision.
This capture does not dispatch or retry the original tool action. Explicit provider or ACP-Agent removal is the narrow
revocation exception: Control removes the profile from live placement and repairs
affected Session bindings so later work cannot resolve a deleted endpoint.

Synchronous compaction asks for a summary that lets the same conversation
continue. Manual compaction rebuilds its input from the Session and current
model assembly. Async compaction summarizes a frozen conversation prefix using
only the information in that prefix. Both instructions request summary text.
Runtime rejects proposed client tool calls. Background compaction keeps the
source request's tool declarations and verifies coverage at commit. Overflow recovery
covers the largest complete prefix that fits the compaction budget. Each new
checkpoint is followed by its uncovered history, including the current Turn's
input and settled tool results, when assembling the next request. Session
events and task stores retain their existing ownership. Collaboration tools
discover and observe child threads.

Core Memory is retired. Host startup and Session activation do not open its
database, provision credentials, select bindings, register `Remember`/`Recall`,
or schedule Memory jobs. The [compatibility boundary](control-client-schema.md#retired-core-memory)
preserves legacy inputs and historical Session records without executing them.

Shutdown closes admission, cancels and drains producers, waits for routed
mutations and Runtime cleanup, then closes stores and process resources.

## State, streams, and effects

`agent-sdk/session.Event` and guarded Session state are durable truth. Canonical
messages, tool calls/results, plans and protocol facts determine model context.
When a native Chat response has finished publishing text and new input continues
the same Turn, Runtime commits the assistant message and admitted input together
in conversation order. Replay and the next model request include both. The
intermediate assistant message has the same identity as its live text. Only the
eventual final reply advances the Session result.
Approval, model accounting and compaction receipts retain their own owners. UI, overlay, notice, and raw observation output are transient unless a
typed contract explicitly says otherwise.

Control records normalized Session and Task output in one in-memory,
append-only spool model. Each partition has one writer and independent
cursor-based readers; a missing or slow Surface parks only its reader. The
spool uses rolling retention and capacity-pressure reclamation,
is discarded at restart, and never
participates in execution recovery or model-context reconstruction. Session
events, Task results, and ACP child Sessions remain authoritative.

Feed initialization reads Session state and opens the writer outside the
registry lock. Only lookups and cleanup for the same Session wait for that
initialization. The workbench records a Turn's starting sequence without
looking up a replay cursor. A main Turn's observer fills durable gaps before
producer events and the terminal, so prompt and steering receipts can return
without a second synchronous replay. After sync, a slow reader can group
already committed conversation text into bounded pages. Live targets,
approval events, terminal events and attachments retain individual delivery.

Writer registrations count simultaneous live producers, not process-lifetime
history. Command terminal state closes its writer. A child writer stays open
across completed activities while its participant remains addressable, then
closes on proven producer loss, Task release, permanent participant detach,
Session close, or Host close. Session close first tries to catch the feed up
from canonical truth and seals it; attached readers drain accepted records to
EOF. If the canonical checkpoint contains a tail missed by final catch-up,
Control delivers an atomic canonical replacement in bounded transport pages,
with no fixed valid-history limit: a complete message may overlap transient
fragments already delivered from the spool. A later read of a closed Session
uses finite canonical replay and allocates no new spool writer or registry
entry. Logical admission closure and successful physical sealing are distinct:
canceled callers cannot skip local cleanup, and a failed physical seal retains
its Control registry entry for retry.

A participant mutation that returns the exact committed Session with
`session.CommittedError` has already removed its product address. Control uses
the pre-mutation Session/Task identity to release the matching writer, continues
reconciliation from the committed projection, and still reports the
post-commit warning. A reporting fault cannot turn a permanent detach into a
process-lifetime spool lease.

Both Session and Task clients receive explicit append or transactional
replacement deliveries. Replacement pages remain non-visible until their
matching end marker. A valid cursor prefers exact spool bytes, but missing,
expired, or corrupt cache state selects a complete display transaction from
canonical Session replay, the command final result, or bounded child history.

For command previews the TUI requests cursorless five-line replacements.
Control coalesces changes for 32 ms and wakes readers immediately at termination.
Exact clients, Runtime reads, Code Mode typed completion and directory status
retain their separate contracts.

For settled model children Control checks the local Session identity, parent,
Task, workspace and applicable profile relation before paging committed events.
External agent Tasks can use a partial assistant-text cache on their owning
Host. The cache omits tool and protocol payloads, user input and suspected
secrets. Screening groups assistant fragments by Turn. The Host derives a
separate cache key from its persistent cursor secret. Authentication covers
the timestamp, recorded target and activity. Cached text and trimmed replay
windows carry a partial-history notice on the first replacement page. Earlier
pages omit the repeated notice. The TUI keeps richer details for the same
Turn and commits a compacted new Turn with its cursor at replacement end.
Finite restores seal their own writer. An explicit Host follower of a still
attached local participant keeps the timeline open across idle Turns until
the last follower leaves or a live producer takes over. A live ACP connection keeps its
producer binding for subsequent output.
The private directory retains up to 64 entries of 512 KiB each for 24 hours.
Activity completion and compaction enqueue best-effort checkpoints. Detach
and Session release discard them. The provider owns full history. Only a
settled Task with a frozen target can fall back to provider history loading.
An unavailable history never authorizes execution or an execution retry.
Child display replay is written and atomically published by the same recorder that
accepts live updates from the loaded connection. Child history errors remain
errors; a final answer never replaces a missing transcript. Replace-capable Surfaces swap only after
the matching end marker; an irreversible ACP callback rejects a replacement
after it has already emitted an exact prefix.

`Envelope.Cursor` and `Envelope.Position` are optional in the shared wire
schema because the enclosing typed delivery owns resumability. Control validates
the source-specific shape: every exact append carries a valid cursor and
position and ends at `NextCursor`; a `result` carries neither; replacement
pages never carry a cursor. Session canonical replacements may retain their
durable position as provenance, while Task replacements remove record-local
position because they have no Session-feed resume meaning.

Consumers commit a delivery's `NextCursor` only after successfully applying its
events. Subscriptions expose no separately advancing resume cursor.

If a Session spool fails after an append has crossed the consumer boundary,
Control replaces that prefix with canonical Session truth before following new
durable projections. One latest
cursorless Turn terminal result per Session and one coalesced slot per
subscription provide bounded completion fallback when the transient trace is
unavailable. This delivery is explicitly classified as `result`, not `exact`;
it contains no chunk history or cursor and is not replay authority. When
canonical recovery is available, replacement commits before this terminal is
delivered, so consumers cannot finish with an unrepaired prefix.

Typed Envelope fields own identity, relation, scope, position, and approval.
Opaque cursors bind a reader to a physical spool incarnation without exposing
paths. `_meta` is display or diagnostics data and cannot grant authority or
repair identity.

A canonical Turn holds the Session execution fence for its complete asynchronous
producer lifetime. Observation and authorized mid-Turn input do not take that
fence. Only a Host admitted by the process-lifetime ownership guard may replace
an abandoned prior-Host fence. Fence conflicts never retry through an unfenced
path.

With a scoped Session store, a first Turn joins startup approval recovery
for its own Session. The sweep and incoming Turns share the same result so
a delayed scan cannot settle a new approval. A cancelled caller stops waiting
while the Host still owns fence cleanup. Explicit Host readiness checks and
stores with only a global pending-approval reader wait for the full sweep.

External effects either use stable identity and explicit recovery or are made
safe to retry as a fresh operation. Managed plugin materialization uses private
staging, immutable content-addressed publication, revision-CAS configuration,
and later cache reclamation. It has no operation-specific recovery receipt: a
failed install or marketplace update is retried with a new operation and the
current configuration revision.

### Store layout

The user Store separates durable semantics from runtime coordination and
content assets:

```text
config.json                 canonical product configuration
control/control.sqlite      Control operations, ACP preparation, pending Agent mail
control/cursor.key          private cursor-signing secret
control/models-dev-cache.json  cached public models.dev metadata (on-demand sync)
sessions/                   Session documents, event JSONL, Session index and durable Tasks
providers/                  private provider credential material
bots/<Bot ID>/files/         retained legacy Bot data; not imported or executed
bots/<Bot ID>/work/<Work ID>/files/  retained legacy managed work data
memory/credentials/         retained legacy Memory credentials; no active writer
memory/appliance/           retained legacy Memory data; no active writer
plugins/                    installed and marketplace content caches
runtime/service/            live Host discovery, authentication, and ownership files
logs/, updates/, skills/    diagnostics, update state, and prompt assets
```

`control/control.sqlite` is one physical database with separate domain tables.
`control/collaboration` owns pending Session-scoped Agent mail, the retained log of
explicit peer messages, immutable-member reading positions, and the Control
instruction that tells each collaborator its handle, reserved parent address,
and role. Native tools and the MCP stdio Surface share its AppServer entry;
neither adapter owns a mailbox or a second execution path. Taking or dispatching
mail removes it without retries. Reading the shared log does not consume mail or
start execution. Native and external controllers create collaborators through the
same live Runtime Turn, policy and Task lifecycle owner.
Thread tools observe participant conversations; Task addresses individual async
Jobs. External collaboration grants are process-local and expire independently
from durable participant history.
`control/appserver` owns the operation ledger, while Host-private Gateway
composition owns ACP preparation state. Indexed SQLite columns are checked
against the complete stored record before cleanup.

The local Gateway assembles a file Session store and a Task store over the
same SQLite file. An SDK host can supply its own Session backend.
[Session storage for embedders](agent-sdk-boundary.md#session-storage-for-embedders)
defines the Run contract.

Client replay can populate the file adapter's in-memory append index while
reading a contiguous log prefix. Further writes and model requests validate
the stored file identity and anchor before extending that prefix. A gap or
invalidated prefix requires reading the missing facts from the canonical log.
The same index can identify consecutive internal records invisible to both
canonical and client readers. Filtered pages can seek across these runs
within their requested cut. All-durable reads still visit every record.
If the full log no longer fits, a validated index can retain recent source
records needed to build model requests. These records share the decoded log
byte budget. An active index can borrow free space up to half of that
budget. Dropping these records keeps the index usable for prompt admission.
The Store copies events before returning them to a caller.

| Local storage | Contents and recovery owner | Database-backed host |
| --- | --- | --- |
| `rollout-*.json` | Session identity and namespace, revision, timestamps, execution configuration, title, metadata, controller and participant bindings, and mutable state. Enabled features also persist transaction identities and digests, fence ownership, and historical v2 compaction receipt recovery state. Pending approvals are indexed from events. | Store header and state at a consistent revision. Add coordination records for each capability the host enables. |
| `*.events.jsonl` | Session owns ordered messages, tool calls, full tool results and their model views, context edits, checkpoints and journal facts. | Store ordered events with stable identity and lossless payloads. Rebuild model context from these facts. |
| `.sessions.index.sqlite` · `sessions` | The file adapter uses a derived summary and document path for lookup and listing. | Query and index the Session rows directly. |
| `.sessions.index.sqlite` · `tasks` | The Task store owns durable Task identity, specification, state, lease, cursors and terminal result. Task access initializes this table. | Configure `runtime.Config.TaskStore` for durable Jobs. Ordinary native tool turns need only the Session backend. |
| `*.txn.json`, `.sessions.transactions.pending`, `.sessions.*.lock` | The file adapter recovers compound writes by Session. Point operations share the namespace lock and serialize only matching addresses. Listing and administrative changes require exclusive access. | Use database transactions and locking. Turn ownership has its own Session fence contract. |
| `*.events.jsonl.metadata` | File reads can persist a sparse provenance index. The adapter can rebuild it from the log. | Use storage-native indexing when needed. |
| Temporary tool-result files | The local chat factory can save a large result and return a temporary reference alongside the bounded model view. Session already retains the complete returned result. | Install a result artifact store only if callers need to dereference the full result separately. |
| `control/control.sqlite` | Control owns operation, mail and preparation records. | Assemble equivalent services when hosting those product capabilities. |
| `config.json` | The Gateway reads and updates user-wide policy rules through its configuration owner. Session events retain the approval decision for that call. | Supply `runtime.Config.PersistPolicyConsent` when users can save consent across Sessions. |

Executable updates replace the installed program. Durable format migrations
belong to each persistence owner and run under exclusive Store ownership.
Component-local migrations use their owner's transaction or atomic replacement
mechanism; updating the executable does not provide automatic Store rollback.

An upgrade starts a new Control operation epoch. Retired `control-operations`,
`acp-preparations`, and plugin operation-receipt directories are not read,
imported, or allowed to participate in Host startup. They are disposable legacy
state, while current Session history and product configuration remain intact.
The former root-level cursor key is different: it authenticates live replay
cursors and is atomically moved to `control/cursor.key`.

## Configuration and trust

AppConfig is the canonical product configuration document. Credential bytes stay
in the credential store and AppConfig retains opaque references. Configuration
writes go through [the configuration store](../app/gatewayapp/internal/configstore).
A command checks its expected revision before preparing external effects. The
store checks the loaded document's revision again under the writer lock before
atomic replacement. A directory sync error after replacement carries the
committed revision. Check the original operation before retrying.

Provider speed choices come from the configured model and endpoint. The v2
file omits the derived provider profile `speed` object on save and rebuilds it
on load, including for older files that contain it. Explicit speed selections,
Host defaults and ACP speed choices with their wire values remain persisted.

Native MCP configuration is assembled from AppConfig plus supported user
overlays. Project `.agents/mcp.json` or `.mcp.json` files are sampled only after
the exact canonical workspace is trusted. The Host watches inherited MCP
configuration and publishes changes to all affected resident Sessions together.
Application Sessions use the same inherited sources, with their explicit Server
definitions taking precedence by namespace.
During assembly and reload, a malformed overlay file or server
entry is omitted; an invalid persisted native server is omitted individually.
An invalid higher-priority entry cannot shadow a healthy lower-priority entry;
ambiguous names within one overlay file are all omitted. A valid explicit
disable still overrides lower-priority entries.
Explicit configuration writes still validate the changed MCP catalog. AppConfig
identity collisions, workspace trust errors, and Store decoding errors remain
fatal. MCP servers initialize independently in the background with a
30-second budget per server for connection and tool listing. Runtime startup
and other servers do not wait for that work. Only complete, validated ready
lists enter the Code Mode directory. An initialization failure emits one transient Session
Notice; it does not fail the Turn or enter canonical history or model context.
The TUI's Session presence subscription displays these notices during active
and idle periods; Turn and reconnect views omit duplicate presentation.
Overlapping tool namespaces wait for higher-priority initialization to settle
before publication, preserving configured collision precedence.
The Host shares equal effective MCP connections across ordinary and Application
Sessions. Connection identity includes the launch or HTTP parameters, package
identity and private scope. Each Session retains its own selected directory and
invocation policy. The latest configuration replaces membership in those directories
together. A superseded connection serves only calls already dispatched, then
closes when no current directory uses it. Session release drops its connection
references. The Host joins process cleanup on shutdown.

Automatic Skill discovery omits malformed individual `SKILL.md` files from
live catalogs and refreshed prompt metadata without a startup notice. An explicit
read of the Skill file still returns its parse error. A missing YAML closing marker is
invalid frontmatter, not plain Skill content.

Fixed product plugin contributions are assembled separately from optional user
plugin configuration through the same Control/plugin parser and Runtime inputs.
They add no configuration or execution authority; see [built-in computer use](plugins.md#built-in-computer-use).

Plugin configuration is also canonical AppConfig state. Managed plugin content
is immutable and pinned while an active Runtime uses it; configuration mutation
and installation effects remain on the principal-bound Control command path.
Agent Plugins 1.0 root `plugin.json`/`mcp.json` and Claude plugin root
`.mcp.json`/inline `mcpServers` normalize into the same Skill and MCP assembly.
The standard manifest wins if both formats exist in one package. A standard
plugin's `PLUGIN_DATA` lives under the Host Store by plugin identity, persists
across package updates, and is created only when its stdio server starts. Its
process receives a small platform environment plus explicit package and Host
values. Failed clients leave the callable catalog. An unavailable namespace
owner retains its priority, and existing effects are never replayed. See
[Plugin integration](plugins.md) for supported content and authentication limits.

## Compatibility and current limits

After an upgrade, the Host can start and run new Sessions with the current
configuration even when individual Sessions are unreadable. An unrecognized
saved sandbox backend selects the platform default and drops its helper path.
The configured network and filesystem rules still apply. An explicit backend
selection must name a supported backend. The Host adopts usable pre-v2 AppConfig
settings, discards ambiguous legacy credentials, and keeps readable restrictions.
When no settings can be adopted, the original file stays in place until the next
configuration save, which keeps a backup.

Supported older Sessions can resume with readable history. Their model context
may omit obsolete tool batches. Runtime uses current policy and never dispatches
a historical tool call. The [Agent SDK Boundary](agent-sdk-boundary.md#session-storage-for-embedders)
describes the file Store's format and recovery errors.

- The root `protocol/acp/*` and product-host `ports/*` trees are retired and
  guarded against recreation.
- Workspace pickers match the stored key and canonical directory. Resume by
  Session ID uses the stored address. The current directory can claim its
  derived key from a conflicting historical binding. Affected old Sessions
  elsewhere can be repaired with `caelis doctor`.
- `UserID` remains a deprecated persistence compatibility field. It is not a
  Runtime partition key and must not enter new SDK contracts.
- External ACP compatibility readers and their removal conditions are listed in
  [External ACP Agents](external-acp-agents.md).

The current product does not provide a live multi-Session activity catalog,
GUI presentation, a system Bar, or a Pet. Those absences are limitations, not
parallel architecture plans.

## Change rules

- Prefer a focused ownership improvement over a broad rewrite.
- Remove superseded paths and documentation when a replacement lands.
- Give every compatibility path an owner, enabled condition, and removal event.
- Do not create Surface-private replay, permission, persistence, or Runtime paths.
- Do not add a deterministic SDK workflow graph or an Agent-authorized handoff.
- Enforce deterministic dependency rules in architecture checks and prove
  lifecycle, persistence, and replay semantics through owning tests.
