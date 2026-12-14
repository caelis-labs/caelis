# Code Mode

The fixed `js_exec` entry runs JavaScript orchestration in a continuous Goja environment for the active host Session.
Actual tools, policy,
approval, Guardian, invocation identity, tool facts and Task lifecycle remain owned
by Runtime.

## Model tools and discovery

The model uses one fixed `js_exec` entry with exactly one of `code`, `file` and `reset:true`,
plus the foreground wait option. Runtime supplies general usage preferences and
an optional bounded hint snapshot through model instructions; the `js_exec`
description owns the JavaScript API contract. Hints contain partial name and
description summaries. Search finds tools not shown in the hints, and discovery
does not rewrite existing prompt slices or tool definitions.

Supply an async JavaScript function body, use `await`, and explicitly `return`
the desired result. `console.log`, `console.warn`, and `console.error` discard
their arguments after normal JavaScript evaluation and produce no output.
Top-level state remains available in the active environment. `file` paths resolve
relative to the working directory. Use tools for filesystem and network I/O, and
RunCommand remains available both as a native function call and inside JavaScript.
Both routes use the same command producer, policy, approval, tool facts and Task controls.

Call an available tool directly when you know its name and arguments from
Skills or prior context. No search is needed on the first call, on later calls
or in a new JS VM. Session availability and permission checks still apply.

```javascript
return await Read({path: "input.json"});
```

Method calls follow the same contract:

```javascript
await dtw.apps(args);
await context7['query-docs'](args);
```

`await tools.search()` returns a directory page `{tools,next}` of eligible
registered and ready deferred tools. Summaries include the name, a short
description, applicable MCP service and method metadata, and `call_path`, but
not schemas. A `query` matches all its terms, case-insensitively, and ranks
exact name, service and method matches ahead of weaker matches. Without a
query, entries are in name order. Pass a non-null `next` as `after` with the
same query. Search ignores extra options, including `max_results`. The directory
controls page size. Known fields must have the documented types. Exact selectors
`name` and `names` each exclude the other known fields. An empty page does not
establish that a connecting service has no tools.

`await tools.search({name})` returns one plain object with the complete input
schema, optional `output_schema`, original service metadata and `call_path`.
For MCP, exact lookup sets or refreshes the identity and version binding. The entry's `output_format: "body"`
describes calls to that tool, not the search result. When declared,
`output_schema` describes the tool call's `.data`. Unknown names fail without
falling back to a keyword query. `tools.search({names})` performs up to 16 exact
lookups and returns `{tools:[{name,entry} or {name,error_code}]}` in input order,
within the call and reply budgets. `call_path` qualifies installed shortcuts
with `globalThis` so a local variable with the tool or service name cannot
shadow them. Otherwise it uses `tools.call(name, args)`.

If you know the name but need the arguments, inspect the exact entry first.

```javascript
return await tools.search({name: "docs__read"});
```

For a known MCP method, handle `stale_revision` by returning the refreshed
entry for review. Pass other results through unchanged.

```javascript
const r = await docs.read({value: 1});
if (r.ok === false && r.code === "stale_revision") {
  return await tools.search({name: "docs__read"});
}
return r;
```

Check the new `input_schema` and rebuild the arguments before deciding whether
to make a new call. Never replay the original call automatically.

Successful tool calls return a Body, through direct functions and `tools.call`
alike:

- `result.data` comes from the result's single structured content block and is
  validated against the tool's declared output schema when one exists. A missing
  block yields `undefined`. A block containing JSON `null` yields `null`. For
  Read file text, use `result.data.content`.
- `result.text` is a string property that joins only text blocks in content order
  with newlines. It is empty when there are no text blocks.
- `result.media` contains the original images and resource handles in content
  order. Copying their handle fields grants no media authority.

Desktop World's default view and app inventory can be indented text, with PNGs
in `result.media`; in a mixed result `result.data` is undefined. Use that default
when forwarding a reply. If the script needs typed fields, request JSON on the
original call, for example `await dtw.apps(args, {output: "json"})` or
`await tools.call("dtw__exec", args, {output: "json"})`. Do not rerun an input
action to change its output format. The option is available only on the selected
Desktop World `apps` and `exec` bindings, not arbitrary tools. A DTW action
summary belongs to the host's receipt and is not a Body property.

Return the Body itself to deliver all original blocks and preserve raw JSON
tokens. To return a subset, select data or text and any original media references
you want to deliver. JavaScript numbers may round. Encode BigInt as a string and
omit undefined fields or use null. An omitted return is null.

Recoverable validation errors and explicit tool failures fulfill with
`{ok:false, code, message, outcome, call_id?}`. Check `result.ok === false`
before reading the successful Body or search shape. The `call_id` identifies
the original Host invocation when one was recorded. The optional `result.result`
contains diagnostic `text` and original `media` references. Its text includes
any raw diagnostic JSON. Select that Body or its original media explicitly to
deliver it. Returning the failure value itself sends the compact fields.

```javascript
const [file, directory] = await Promise.all([
  Read({path: "input.json"}),
  tools.search({query: "Read"}),
]);
return {
  file: file.ok === false ? file : file.data.content,
  directory: directory.ok === false ? directory : directory.tools,
};
```

An ordinary failure leaves the other calls in a batch running. A genuinely
failed script or Host can still reject or stop the execution. When an unknown
outcome can be delivered as a rejection, its code is `unknown_outcome` and
`error.call_id` identifies the original invocation. The Goja adapter retains
`error.result` and its `reply` alias for these exceptional Host replies.
Its diagnostic readers `text()` and `json()` remain available while those
replies use the exception path.

## Continuous environment

An active host Session has one disposable JavaScript environment. Execute scripts
in sequence. Later scripts can read, assign or redeclare top-level names,
regardless of their original declaration kind. Within one script, normal
JavaScript rules still apply: a local `const` cannot be assigned, duplicate
lexical names are errors, and block and function locals keep their scope.

A successful redeclaration publishes a new binding without changing the
one captured by an older closure. Assigning to an earlier mutable name
updates that binding; assigning to an earlier `const` replaces only the
Session-visible value. If a redeclaration's initializer fails, the previous
binding stays available. This does not roll back other successful bindings or
side effects. Top-level `await` waits for tools, and `return` selects this
script's output without clearing published names.

```javascript
// First js_exec
let response = await Read({path: "input.json"});
let file = response.data;
return file.content;

// Later js_exec in the same active Session
return {content: file.content, images: response.media};
```

`runtime.state()` returns this environment's generation and the current execution
identity on demand. `runtime.sha256(input)` returns a lowercase hexadecimal hash
of a UTF-8 string, `Uint8Array`, `Uint8ClampedArray`, or array of integer
bytes up to 1 MiB. Reuse a byte view when hashing many candidates.
`js_exec({reset:true})`, mutually exclusive with `code` and
`file`, replaces the environment and cancels its old script. It works independently
of the occupied VM. A new environment does not wait for the old environment's
cleanup. Old responses stay bound to their old execution and generation; no tool
effect is replayed. Original Task records and tool facts retain their disposition,
including uncertain effects. A returned Body or media object carries an
authenticated locator for its original Session receipt. The Runtime keeps no
cross-script result index or cumulative charge for persisted text and JSON.
Reset and environment release discard the generation key and its JavaScript
bindings.

The SDK Runtime owns the environment under its existing Session execution
activation. The product releases it through `sessionRuntimeRegistry` only after
Session uses, producer work, observers and running Tasks permit the ordinary
resource-release path. There is no additional VM idle timer or Task dependency
lease. Session reactivation/resume creates a new environment. No reset notification
is injected into model instructions; scripts may inspect `runtime.state()` when
needed.

One script occupies the environment until its execution terminates. Foreground
yield is not termination: observe the original Task to completion before sending
the next script, or use `reset:true` to interrupt the occupied environment. A busy
error is a fallback for overlapping submissions, not a scheduling mechanism. Task wait/cancel remains outside the VM. Within one
script, await dependent operations. Independent operations can execute
concurrently, even when they call the same tool.
Current Run cancellation, approvals, Guardian, tool facts and Task ownership remain
authoritative; retained variables do not keep an old Run alive or grant new tool
authority. Execution cancellation interrupts and, if necessary, kills the original
worker. Cleanup is bounded at the process boundary; pending tool producers keep
their existing Runtime receipt and quiescence obligations.

Exact misses report `not_found` and ambiguous matches report `too_many_matches`.
For unknown outcomes, inspect the original call ID without replaying the input.

## Runtime-owned execution contracts

Canonical search receipts and typed nested ToolCall facts preserve MCP identity/version bindings across environment replacement,
compaction and file-Store resume. A first direct MCP call without a prior binding
pins the current real Tool identity/version. Its arguments and execution still
pass normal Runtime schema and policy admission. Later calls enforce that binding.
If the bound MCP source or schema changes, the direct call fails stale before
executing old arguments. Resetting the VM preserves this check.
Each VM snapshots current Session names; a later VM sees newly ready tools, and a
search result's `call_path` can resolve a name that became ready during the current
execution. Explicit search can refresh a tool already declared to the model by
reading the current directory of the same request's MCP source. It does not
rewrite existing prompt slices or model tool arrays.

Tool-specific codes and effect details remain in the original reply. An ordinary
failure retains its own audit receipt. The script and its Task can complete
successfully, delivering the script's selected output. A fatal error reports
the original actionable cause and summarizes affected calls by outcome and
original call ID. If another call has an unknown outcome, the outer settlement
retains that status alongside the cause. Observe the original receipt and avoid
replaying the effect. JavaScript objects cannot change an execution receipt or
grant attachment identity. Private Host causes stay internal. Runtime-owned
permission refusals can supply a public diagnostic.

Arguments follow each tool's schema, including required exact strings. Direct
calls, generated call paths, and tool search retain the Runtime-owned source,
schema, policy, approval, Guardian, cancellation, tool facts, media and budget
checks. A stale schema requires a fresh search before a later call.

Sources may implement `tool.NamedSource` for exact name lookup.
Lookup grants no authority; both admission boundaries and the final dispatch check
remain in the original wrapper chain. Sources without Lookup retain the linear
fallback; fuzzy search retains its existing selector budgets. No source or
discovery lock crosses approval or Tool I/O. Snapshot hints remain fixed within this API version; a
software API change creates its own presentation snapshot, not a new grant cache.

Independent tool calls can run concurrently, including calls to the same
registered tool. Each call has its own budget, cancellation, and receipt.

## Authority and invalidation

The parent process owns Host, Session, credentials and Tool wrappers. The child
receives fixed source bytes/hash and bounded JSON replies; no Go object,
credential, environment, module, filesystem, network or shell API is exposed.
Goja has one VM goroutine; Host completions resolve promises on that owner.
Tool arguments have no Code Mode byte budget; JSON type, cycle and depth checks
and each tool's schema still apply. The process protocol uses a uint32 payload
length per frame. Source, reply, output, retention, call and CPU budgets remain
independent of argument size. The Goja worker has three seconds of CPU time per
execution. If the worker exceeds it, the next script starts with a fresh
environment. A reply exceeding the transfer budget keeps its full receipt.
Request a smaller page for read tools that support pagination.

Calls pass through Tool Policy, Guardian/approval, generation admission, and
lifecycle checks. The Manager refreshes the directory independently of prompt
assembly. If lookup detects a stale binding, `tools.search({name})` can reload
the schema for a later invocation. Offline and revoked access have distinct
errors.

The model receives only explicitly selected summaries and original media.
Actual child names, exact arguments, results, failures, unknown outcomes and
receipts remain in the existing audit/event chain. Filtering must not convert
failed or unknown child execution to success. A durably settled ordinary tool
failure leaves the script in control of its output. Cancellation, authority,
persistence and transport failures can still stop the script. An unresolved
child effect remains unknown even if the script returned a value.

TUI gives each script invocation its own `Running script` / `Ran script`
disclosure with the existing Explored indentation. Actual child calls appear as
they start. The group header expands adjacent same-name summaries into individual
calls. Each call preview occupies one physical line, using the existing middle
fold for long arguments; clicking it expands the original arguments and clicking
again folds them. Failed calls are red; running calls use the existing activity
style. Model narration and unrelated direct calls remain outside. MCP arguments
are not interpreted to invent domain summaries.

The group dot uses the recorded script completion, independently of cumulative
`IsError` and Task state. A child failure remains red on that call while a
normally completed script has a normal dot. An uncaught exception has a red dot.
Older records without this observation do not infer script failure from child
errors. Zero-child scripts still have their own running or terminal entry.

The title includes a folded one-line source summary, or the script filename.
Clicking the summary uses the existing command argument disclosure to show the
frozen bytes that actually executed, including when the file has since changed.
Children show only real tool names, arguments and call state. A script with no
children shows its actual final return or short error through the existing
folded output panel; it never manufactures a completed/Result placeholder.
Source and output disclosure uses the existing panel token, without a new drawer.
Canonical IsError, media, receipts and approval routing keep their original owners.
Replay uses the same direct parents and existing Task/scope routing.

A yielded script observes its original Task even while its source or child list
is folded. Original Task terminal updates settle the script without requiring a
Task observation. Returned business data, including a running inner command Task,
does not own the outer script's lifecycle. Commands and scripts have distinct
Task handles. An admitted `RunCommand` with `in_progress` advances independently
of the script. If the initial wait fails but the command producer confirms the
process is running, `RunCommand` returns `in_progress` with the original handle.
Do not rerun the command. Use `Task.wait` with that handle for the result.
Cancellation also uses the command handle.
Closing a script's Host or resetting the VM leaves an already submitted command
under its original Run and Task authority.

## Execution and Tasks

Each environment owns a Goja child process in the same executable. Embedders
install the early WorkerMain dispatch from the
[SDK quickstart](../agent-sdk/README.md#code-mode-executable-entry) and release
Session environments with their execution resources. File reads reuse source
policy and execute the frozen source bytes/hash. CPU accounting applies to each
execution; idle Host waits are separate. Process separation and JS capability
restrictions do not constitute a secure OS sandbox against engine exploits.

Scripts yield within the original Run. The Run owner remains
until the producer is quiescent; it does not extend generation or permission
authority. Stopping or cancelling the Run closes further Host admission.
Final safe points cancel script producers before joining them, including an
approval waiter. Cross-Turn background execution is not promised.

`yield_time_ms` bounds only the foreground wait, not execution. After yielding,
use Task wait/cancel on the original handle; do not resubmit the original
script. `reset:true` can interrupt it without waiting for completion.
Foreground yield transfers observation to the existing Task owner with one
original handle. Query, wait, cancellation and completion reuse Task control and output cursors.
Selected output is published at script completion; child progress uses the
original tool event stream. Waiting less does not shorten execution. A yielded
child keeps its original handle; scripts can query it through Host without
resubmitting the operation. Cancellation reaches owned work and reaps the worker;
completed/unknown effects retain their original receipts. Restart exposes the
record and interrupted/unknown state, without recreating the script or stack.
Task support does not grant shell access from JS.

Cursor checkpoints write only when the delivered model frontier advances.
Checkpoints and terminal commits share the existing Task mutation claim and
CAS revision. A terminal persistence failure preserves the last committed
snapshot and original child receipts; Run producer completion and Task
observations surface that failure. Producer closure is reported as unknown
outcome rather than publishing an uncommitted completed state. Scripts and
child effects are never replayed to repair durability.

## Acceptance

Owning checks cover native fs plus code-level shell denial (including aliases),
DTW domain exec, capability/exact-name search, Session reuse, schema replacement before effect claim,
Guardian parameters, async yield/handle/cancel/completion and unknown no-replay.
Model-context round trips and rendered TUI parent/child evidence cover durable
and visible behavior.
