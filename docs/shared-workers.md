# Shared native Worker Sessions

A Worker is an ordinary native Session in the existing Control Host. Bot and TUI
use the same authenticated Host principal and Session permissions. The local user
can attach concurrently through the TUI. Neither observer owns execution or
displaces another observer; there is no control handoff or separate Worker grant.

Negotiate `turn-steering-receipts-v1` and `session-feed-v2` through
`GET /api/control/v1/initialize`. See [Session profiles](session-profiles.md) for
explicit client assembly, common operation receipts and authentication.

## Create, attach and work

All HTTP paths below are relative to `/api/control/v1`. Writes require matching
`operation_id` and `Idempotency-Key`. Persist the exact request before dispatch.

| Operation | Endpoint and request |
| --- | --- |
| Create Worker | `POST /sessions` with `{operation_id, cwd, title?}`; `cwd` is an absolute directory on the Host |
| Start a Turn | `POST /sessions/{session_id}/prompt` with `{operation_id, input, content_parts?}` |
| Append to a running Turn | `POST /sessions/{session_id}/steer` with `{operation_id, target, input, content_parts?}` |
| Inspect state | `GET /sessions/{session_id}/state` |
| Observe and recover | `GET /sessions/{session_id}/reconnect?after={cursor}`; SSE remains open across Turns |
| Discover asynchronous Tasks | `GET /sessions/{session_id}/tasks` and `/tasks/watch`; watch pushes directory changes |
| Observe Task output | `GET /sessions/{session_id}/tasks/{task_id}/events` or `/subscribe`; uses the existing independent Task stream |
| Interrupt | `POST /sessions/{session_id}/cancel` with `{operation_id, target}` |
| Decide approval | `POST /sessions/{session_id}/approvals/{request_id}/resolve` with `{operation_id, target, approval_request_id, outcome, option_id, approved}` |
| Reconcile create/prompt/steer | `GET /operations/{operation_id}` |

Creation may optionally select `model`, `reasoning_effort` and `fast_mode` using
the Host's configured model catalog. Without a selection the ordinary Host
default applies. Effort and fast mode require a model. These options affect only
the new Session. Workers use their own credentials, instructions and tools. A model configuration failure after creation retains the Session address
with an unknown operation outcome; it must not trigger another creation.

If a response is lost, query the shared operation ID. Recovery uses the original
retained command receipt or exact canonical completion evidence, without
redispatch. An existing Session alone cannot prove the complete create-and-model
selection command. Missing/expired evidence stays unknown and does not authorize
another creation.

Use the returned Session ID unchanged:

```sh
caelis attach --control-url http://127.0.0.1:7777 \
  --session WORKER_SESSION_ID --control-token-file /absolute/path/to/host.token
```

`attach` inspects and resumes exactly that Session using its Host workspace. It
does not create a Session or read stdin as a prompt. Missing IDs fail. It rejects
`-p`, `--embedded` and permission overrides. Quit or close the terminal to detach;
the Worker continues. Use the TUI's explicit interrupt action or the cancel
endpoint to stop work. Host shutdown or replacement can interrupt execution.

In the TUI [Sessions list](control-client-schema.md#sessions-workbench),
`Active` means the Host has a live Turn, a pending approval or a live background
Task. A yielded command can keep a Worker active after its Turn completes.
Once execution settles, keeping the Runtime loaded or retaining command output
for a later Task read does not count as activity. The next list refresh shows
`Ready` for an unread result and `Inactive` for a read result.

The [compilable Bot example](../control/appserver/httpclient/worker_example_test.go)
uses supported public packages. The OpenAPI source and generated TypeScript/Go
wire clients include the same requests and receipts.

## Input receipts

For native conversations, the initial user prompt and subsequent steering
inputs retain the caller’s operation ID on their canonical user events.
Both live delivery and replay expose `input_operation_id` and
`input_status: applied`. Earlier history may lack correlation. Never infer identity from matching text or image markers.
An applied event proves a durable input. It does not establish that a model
request consumed it.

The TUI adds each local prompt or steering message to the transcript at
submission. Click a message longer than five display lines to expand or
collapse it. The collapsed view shows the first two lines, the number of
omitted lines and the last two lines.

A successful receipt or an applied event releases the input’s queue slot
and byte budget, whichever arrives first. The TUI uses the operation and
Turn IDs on the transcript entry to match late echoes without moving the
submitted text. When rebuilding the same Session, the TUI keeps local inputs
that still await an echo and reconciles them with incoming history.

An unknown outcome keeps the original operation in the queue for receipt
lookup. A visible message alone proves neither delivery nor permission to retry.

Input kept in the local queue has not been sent. The TUI can dispatch it as
ordinary idle input after a successful Turn or when explicitly reattaching to
an idle Session. If a Session change prevents a scheduled send, the input
returns to its original Session's queue. A late confirmation that the send
was skipped leaves the input queued until one of those dispatch points. Drafts
and unsent input belong to the current terminal process.

## Steering receipts

`target` contains the exact observed `handle_id`, `run_id` and `turn_id` from the
prompt receipt or live state. Steering admission rechecks that identity. It never
silently starts a Turn, stops and restarts work, or queues input for a later Turn.
The reconnected TUI sends the observed controller epoch with that target.
Explicit clients can also supply `expected_revision` to guard against all
Session changes, including events from the same Turn.

For the native conversation runner, a successful command has
`outcome: committed` and `input_status: accepted`: the current Turn owns that
input, but an already-issued model request or in-flight tool batch may finish
first. At the next safe point, the canonical user-input envelope carries
`input_operation_id` and `input_status: applied`. It is persisted before the next
model request and survives canonical replay. Previously completed tool calls and
results remain in context and are not dispatched again. Inputs admitted while a
final response is in flight cause another model step in the same Turn.

A stale target returns a conflict. The same operation and identical request
return the original receipt; changing either payload or target under that ID
conflicts. A duplicate accepted receipt is not a second application event.
External ACP controllers can reject steering as unsupported; their remote
admission does not promise a native canonical applied receipt.

An accepted input that has no applied event before cancellation, failure or Host
loss must not be reported as applied. An unknown receipt or disconnected stream
does not authorize another operation ID. Reconcile the saved ID and restore the
feed. A new user instruction for a later Turn is a new operation, not a retry.
Explicit-profile Sessions support the same `/steer` endpoint for actual collected
user input; summaries and background triggers must retain their ordinary
source/grant path and must not be relabeled as user steering.

## Observation, state and permissions

Each subscription has its own cursor and backpressure. The reconnect bootstrap
couples current state with the history/feed boundary. Apply `append_page`
deliveries, or stage `replace_begin`/`replace_page` until `replace_end` before
replacing visible history. Commit `next_cursor` only after applying the delivery.
Never replay a prompt to recover observation. Missing or expired spool cursors
select canonical replacement, including applied steering inputs and tool results.
See [ACP Projection Contract](acp-projection-architecture.md) for delivery rules.

Use `run.active`, `run.status` and `approval.active` together. Running work can
wait for approval; `completed`, `failed`, `interrupted`/`cancelled` and `unknown`
are distinct. An unknown prior-Host outcome is not success. `caelis/notice` is a
nonblocking notice and does not fail a Turn. A terminal lifecycle belongs to its
exact Turn; the Session subscription stays open to observe later user or Bot
Turns without status polling.

For an admitted main Turn, the Host can persist a producer-confirmed failure
as a content-free lifecycle mirror in client replay. Match the original
operation’s Session and target Turn before accepting that result. The mirror
adds no model input. Older records, a changed head or a denied write can leave
the terminal absent. In that case keep the outcome unresolved, even if the
operation committed and the Session is idle.

The Worker samples normal Host configuration at activation: native tools,
trusted-workspace instructions, MCP, plugins, environment and the native
permission/approval policy. Bot-private capabilities are scoped to their configured Session. Any application-provided private memory capability remains owned
by that application; Core does not provide built-in Memory inheritance. A workspace path grants
no extra tool privileges; normal workspace trust and approvals still apply.

With `native-session-plugin-configuration-v1`, a managed Worker may choose native
packages through the existing `/configuration` CAS without becoming a Profile
Session. `native.plugins` absent means Host inheritance; a present empty array
suppresses package fallback and survives reconnect. Updates accept only
`patch.plugins` and require idle native execution. MCP and namespaced Skills come
from the same immutable package, with independent app consent for each Session.
See [native plugin selection](session-profiles.md#native-plugin-selection).

The same authenticated owner can use native Session compaction, model and
approval/controller/presentation selection, handoff, closure, status, completion,
participants and exact child input through the ordinary `/sessions/{id}` APIs.
Each action retains its native revision/controller fences and shared receipt.
Host-global configuration changes use the corresponding explicit Host action;
Session model selection does not implicitly change the Host default.

Trusted embedded adapters bind the same principal through `BindAppServerClients`.
Task, child-input and focused services preserve canonical native Session ownership.
A different principal cannot acquire a Session by knowing its ID. Closing the
Session seals mutations while retaining history and original receipts. UI detach
leaves execution running.

Explicit-profile Sessions use the [Session configuration](session-profiles.md)
owner for dynamic assembly and reject ignored native model selectors. Their
children use the native participant/Task owners and preserve the root source,
profile and native Task identity. There are no Application/Connection grants.

Require `session-terminal-wait-v1` for producer-exit observation and
`session-terminal-control-v1` for native kill/release. Terminal IDs must resolve
through the Session Task directory. Reads/waits do not consume the model's Task
output cursor or invent an exit for unknown work. Cancelling a waiter ends only
that observation.

Both clients resolve the current approval FIFO head with its request ID and exact
target. Only the first valid decision wins; stale or competing decisions cannot
change the settled result. Observers dismiss the matching approval on its
settlement event, regardless of which client answered.

Command failures use structured outcome/code fields. Command and later Turn
failures have Host diagnostics with Session, Turn and operation correlation.
`logs/runtime.jsonl` is owner-readable,
rolls at 2 MiB and retains one bounded backup. Command diagnostics record fixed
classifications and identities, not credentials, prompt bodies or full errors.
The stream spool has its own bounded rolling retention and is never execution
authority. Scheduling, task bubbles and proactive behavior remain Bot-host work.
