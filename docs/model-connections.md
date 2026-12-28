# Model connections over HTTP

User-facing settings can use the same Host configuration commands as `/connect`,
`/disconnect`, `/model` and `/team`. They require the user's Host credential.
An enrolled application's credential cannot change Host models, credentials or
Agent bindings. All paths below are relative to `/api/control/v1`.

Use the current catalog and configuration revision. Model connection uses
`POST /configuration/connect-model`; selection uses `/configuration/use-model`,
and removal uses `/configuration/delete-model`. Agent bindings and named sets
use the `/agents/*` endpoints in the [OpenAPI contract](../api/control/v1/openapi.json).
These operations update the ordinary Host configuration shared with the TUI.
They do not select a private team for each Worker.

Hosts advertising `delete-models-v1` accept a `profile_ids` array at
`POST /configuration/delete-models`. Use stable ModelProfile IDs and the observed
Host revision. The command removes the whole selection in one configuration
commit. An unknown profile rejects the selection. A committed receipt confirms
all requested removals and may include a reconciliation warning in `detail`.
ACP connections remain available for re-adding models. The `delete-model` route
continues to accept a single provider selector, and `POST /agents/disconnect-acp`
removes a whole ACP Agent connection dependency chain.

`POST /agents/binding-status?include=eligible_profile_ids` returns the current
profile catalog in `Targets` and each handle's allowed choices in
`eligible_profile_ids`. Resolve those IDs against `Targets`; an empty array
means no eligible model. Without that query selection, the Host omits the new
field so strict v1 clients can keep reading their original response shape.
The Go HTTP client's `AgentBindingStatus` method requests the expanded shape.
An older Host may ignore the query and omit eligibility; do not infer candidates
locally when the field is absent. Refresh the projection after configuration
changes and submit an explicit supported effort with a binding. For the Guardian
Agent alone, omitting effort selects the lowest ranked choice declared by the
profile, or its default if no choice is ranked. The Host revalidates eligibility
and the configuration revision on writes.

## Connection presets and model discovery

The native presets are `chatgpt`, `grok`, `deepseek` and `xiaomi` (MiMo).
`magpie` and `ollama` discover models from the selected local gateway.
`custom` supports Responses, Chat Completions, Anthropic Messages, System One
and Decisions. External ACP Agent onboarding remains separate.

The TUI `/connect` menu lists these connections directly. The endpoint picker
preselects the default and offers other presets when available. Choose
`+ Custom endpoint` to enter a URL. When a key is needed, enter it in the next
step. The Magpie model menu includes chat and judgment models. Connect directly
from the model picker after selecting models with complete metadata. The Host
uses the selected protocol to determine each profile’s type. The `judgment`
Profile field and role eligibility define where a judgment model can be used.

`control/modelconfig` owns connection policy, discovery and assembly. The TUI
and HTTP commands use the same `AssembleConnect` path. Accepted model settings
become the ordinary provider configuration and ModelProfile catalog; Runtime
uses that complete configuration without fetching another model directory.
A failed gateway discovery fails the connection instead of publishing a guessed
catalog. An existing configuration remains readable while its gateway is offline.

### ChatGPT subscription

Run `/connect chatgpt` and authorize Caelis in a browser on the Host. The
callback uses a temporary IPv4 loopback listener. Each Store keeps one account,
a stable host ID and a registered client ID in private `providers/chatgpt/auth.json`.
Caelis saves a UUIDv4 URN before opening the browser and reuses it after
cancellation. Retrying `/connect chatgpt` automatically replaces a legacy
Base64URL host ID if registration stopped before a client ID, identity or
credentials were saved. Keep the credential file in place.
Renewal checks the same identity. Removing the last ChatGPT model through
`/disconnect` takes the grant out of use before saving the deletion, retains the
registration and attempts remote revocation. After an interruption the Host
checks the saved endpoint before restoring or clearing the pending grant.
A sign-in awaiting model selection remains valid. If revocation cannot be confirmed, disconnect Caelis in
ChatGPT settings.

The picker first signs in or reuses a valid grant. Hosts advertising
`chatgpt-sign-in-v1` accept `authenticate_only: true` on the interactive
`connect-model` command with `provider: "chatgpt"` and an empty `model`.
This command prepares credentials without changing the Host model revision.
Use the [authentication stream](#interactive-provider-authentication) to
display the link on a headless Host. In the TUI, press `Ctrl+Y` to copy the full
link while waiting for the callback. Wait for a committed receipt before
querying the catalog. Catalog reads never start browser authorization.

If authentication expires, run `/connect chatgpt`. Caelis refreshes renewable
grants silently and reuses the saved registration when possible. It removes
an unreadable JSON record only after confirming corruption under the Store
lock. Sign-in then continues automatically. Inference and catalog requests
never open a browser. Upgrade the Host for newer credential versions or
check file permissions for access failures.

Caelis reads `GET /v1/models`
without a shared cache. Only entries with `visibility: list` appear, in server
order, excluding models already connected on the endpoint. Labels use
`display_name` and requests use `slug`. Connecting checks availability again.
The model picker, switch confirmation and status bar show the vendor label
`openai/<slug>`. The default ChatGPT route remains `chatgpt/<slug>` so it can
coexist with other connections to the same model.
After cancellation, an empty list or a failed request, go back and select
ChatGPT again to retry. Shared canonical catalog metadata (`openai/<slug>`)
from `models.dev` and the lightweight built-in catalog fills gaps only for
visible models. Account-reported limits, input modalities and reasoning levels
override catalog defaults. Unknown variants inherit no optional or sensitive
capabilities by prefix. Valid `-YYYY-MM-DD` dated snapshots inherit only
non-sensitive defaults (audio input and speed modes are stripped).

Inference uses streaming `/v1/responses` with `store: false`. Each turn sends
history, encrypted reasoning when available, and tool results by call ID.
Local and MCP functions share the `caelis` namespace. Hosted web search reads
streamed output items and citations even when the final output array is empty.
ChatGPT subscription sharing currently accepts text and image inputs on
`/v1/responses` and rejects inline audio input even when the account catalog
lists `audio` in `input_modalities`; inline audio requires an API-key Responses
endpoint whose model declares audio input support.

Old direct `codex` and `openai-codex` connections are invalid. Caelis drops
their configuration on load and leaves old credentials untouched. Sign in
again and use `/model` to select a replacement in an affected Session. The
Codex CLI ACP adapter and gateway model IDs such as `codex/gpt-6-luna` remain
independent.

### Unified model catalog and `models.dev` sync

`control/modelcatalog` provides one shared canonical capability directory keyed
by vendor and model ID (such as `openai/gpt-6.3-astra`, `xai/grok-4.7`,
`deepseek/deepseek-v4-pro`, `xiaomi/mimo-v2.6-pro`). ChatGPT login, direct
vendor presets, Magpie gateways, custom endpoints and hidden channels share the
same canonical keys without changing any connection's authentication, endpoint
routing, protocol, or upstream `model` ID.

Canonical mapping is trusted and exact-only:

- Local `ollama` connections and typed judgment protocols (`typesafe-system-one`,
  `openai-decisions`) never map into the shared chat catalog.
- Direct vendor channels map bare or vendor-prefixed IDs into their own vendor
  namespace (`chatgpt` and `openai` both map to `openai`).
- Proxy, gateway, custom and hidden channels map explicit trusted vendor
  prefixes (`openai/`, `chatgpt/`, `codex/`, `anthropic/`, `google/`, `gemini/`,
  `xai/`, `grok/`, `deepseek/`, `xiaomi/`, `mimo/`, `minimax/`, `volcengine/`,
  `moonshotai/`, `zhipuai/`, `zai/`, `alibaba/`, `mistral/`, `cohere/`) and
  unambiguous bare model families compatible with the selected wire dialect.
  Arbitrary route prefixes (such as `auto/`, `group/`, `vendor/`, `acme/`) never
  map.
- Catalog lookups require an exact canonical match. Unknown variants never
  prefix-inherit capabilities; valid `-YYYY-MM-DD` dated snapshots fall back
  only for non-sensitive metadata and strip `audio` input and speed modes.

Model lists use local capability data only. The Host still asks the account
or gateway which models are available. A cache miss falls back immediately to
the built-in catalog and then to conservative defaults.

When neither catalog has the exact selected canonical key, the
Host can refresh `https://models.dev/api.json` in the background for later
reads. The request contains no model name, account data or credentials.
A dated snapshot can use its base model immediately while waiting for an
exact match. Exact hits never trigger a refresh based on age. Inference
and configuration reads stay offline.

Concurrent misses share one request. The Host limits automatic refreshes to
one per 15 minutes and backs off after failures from one minute to one hour.
Explicit `ModelService.RefreshModelCatalog` calls bypass those limits and wait
for the shared result. Both paths use conditional GET and atomically persist
`<storeDir>/control/models-dev-cache.json` with owner-only permissions.

[The built-in catalog](../control/modelcatalog/catalog.json) keeps only
lightweight offline recommendations, verified limits and official channel
overrides (`recommended_channels` and `channel_overrides` for ChatGPT reasoning
tiers such as `ultra`/`persistent` and official OpenAI/ChatGPT `fast` speed
modes). Edit this JSON directly when maintaining offline presets; run
`go test ./control/modelcatalog ./control/modelconfig` after edits.

Capability and limit resolution follows one strict precedence chain:

1. Explicit user field settings (`ModelSelection` or persisted overrides)
2. Live connection declarations (such as ChatGPT or Magpie `/v1/models`)
3. Locally cached `models.dev` metadata
4. Lightweight built-in catalog recommendations and official channel overrides
5. Safe conservative defaults

Limits distinguish context window, separate input ceiling (`max_input_tokens`),
default per-request output budget (`max_output_tokens`), and hard output ceiling
(`max_output_limit`):

- Partitioned models such as `openai/gpt-6.3-astra` declare `1,050,000` context,
  `922,000` input, and `128,000` output. Runtime compaction and request-budget
  gates enforce `max_input_tokens` (subtracting the safety margin) rather than
  only the total context window, and the dedicated `128,000` output limit is not
  clamped to `32,768`.
- Shared-window models whose hard output ceiling equals or spans much of the
  context window (such as `xai/grok-4.7` at `500,000`/`500,000`) retain a
  conservative default output budget (`32,768`) while keeping the full
  `max_output_limit` separately.

Channel and transport boundaries are enforced after lookup:

- Inline audio input (Listen) requires both declared model support and a wire
  transport where `providers.SupportsAudioInput(api)` is true (`openai` and
  `openai_responses`). ChatGPT subscription sharing (`chatgpt` API) and other
  transports keep execution audio disabled even if the model lists `audio`.
- Proxy, gateway, hidden and third-party custom endpoints never auto-enable
  audio input from catalog names alone; they require an explicit user setting or
  a live connection modality declaration. Direct vendor endpoints (and
  `custom-responses` targeting the official `https://api.openai.com/v1` base
  URL) may populate audio metadata from exact catalog entries.
- ChatGPT-only reasoning tiers (`ultra`/`persistent`) and `fast` speed modes
  apply only to verified official ChatGPT / OpenAI endpoints.

#### Working window and saved profiles

Each record in `models.configs` holds the accepted model limits. The working
window drives main and child requests, usage projection and compaction.
For example, ChatGPT may advertise a maximum of 1,050,000 tokens and recommend
272,000 at 95%. Caelis records 258,400 as `recommended_window_tokens` once.
Without a separate recommendation the accepted `context_window_tokens` applies,
including previously saved windows. No percentage is applied when loading.

To override the recommendation, set `"working_window_tokens": 180000` in
that model's record in `config.json`. The preference is capped at the accepted
context window. Remove the key to return to the channel default. An explicit
Host context override takes precedence. Input and output limits remain separate.

Provider profiles retain stable IDs, backend references and explicit differences.
The Host reconstructs matching display names, reasoning choices and speed choices
from the saved model and endpoint before validating bindings. ACP profiles keep
their negotiated selectors and wire values.

#### Existing connections policy

- Explicit non-zero/non-empty fields already persisted in `config.json` (such as
  historical saved windows, output budgets, modalities, or user overrides) stay
  pinned across restarts and `models.dev` refreshes and are never silently
  overwritten.
- Explicit false values, empty capability lists and reasoning mode `none`
  remain distinct from missing capabilities. Older snapshots with a saved
  window or reasoning mode and no request budget retain 4,096 output tokens.
  A bare model reference still uses offline catalog defaults.
- New connections store `capabilities_pinned: true` to freeze the running
  snapshot. On an exact miss, `catalog_fallback` marks only inferred fields.
  When the Host reopens the configuration store, an exact local entry can
  complete those fields. The next save persists the result and removes the
  marker. Account declarations and explicit selections take precedence.
  Refresh alone cannot change a frozen child placement or add tools between
  requests. Existing pins without provenance remain unchanged.
- Older records without the marker hydrate omitted capabilities from the
  already-loaded local catalog without network I/O, subject to the same channel
  and transport constraints (omitted `audio_input` on proxy connections never
  auto-enables Listen; omitted `max_input_tokens` is filled only when the saved
  context window matches the catalog entry; missing official endpoint speed
  modes are derived on load).
- To adopt refreshed catalog defaults on an existing connection (for example,
  upgrading a saved legacy limit to current `models.dev` defaults), reconnect
  the model with `/connect` or apply an explicit override; endpoint credentials
  and stable configuration IDs are preserved. Already activated Session Runtimes
  keep their activation snapshot until released or switched with `/model`.

Use these first-party sources alongside `https://models.dev/api.json` when
maintaining the lightweight built-in directory:

| Provider | Capability sources |
| --- | --- |
| OpenAI / ChatGPT | [Sign-in](https://developers.openai.com/siwc/token-sharing-open-source/sign-in), [Models and inference](https://developers.openai.com/siwc/token-sharing-open-source/models-and-inference), [Preview limitations](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations) |
| xAI | [Grok models](https://docs.x.ai/developers/models), [release notes](https://docs.x.ai/developers/release-notes) |
| DeepSeek | [Model details](https://api-docs.deepseek.com/quick_start/pricing/), [reasoning controls](https://api-docs.deepseek.com/guides/thinking_mode/), [output ceiling](https://api-docs.deepseek.com/api/create-chat-completion/) |
| Xiaomi | [Models and availability](https://mimo.mi.com/docs/en-US/quick-start/summary/model), [API parameters](https://mimo.mi.com/docs/en-US/api/chat/openai-api) |

MiMo V2.6 Pro and Flash are the general API recommendations. Ultraspeed requires
custom service access and is not a general recommendation. The V2.5 entries
retain capability lookup for saved connections; upstream deprecated those models
on October 21, 2026, so use V2.6 for new connections.

### Magpie

The default Host-side address is `http://127.0.0.1:3425/v1`. The local preset
requires no user-entered API key; a non-default authenticated gateway requires its
own gateway key. The address is resolved on the Caelis Host, which must be able
to reach the running Magpie instance.

Chat models are discovered through `GET /v1/models` and use the existing
Responses adapter. Preserve the full returned ID, such as `xiaomi/mimo-v2.5` or
`group/daily`, in the request. Magpie owns upstream providers, credentials and
routing. Caelis stores its own endpoint/profile identity separately.

Unified discovery adds `X-Magpie-Deciders: 1`. A single connection can select
chat and judgment models. Each protocol has a separate endpoint identity.
The `magpie-judgment` command and HTTP `provider: "magpie"` with
`endpoint_id: "judgment"` limit selection to classifiers.

| Selection in the Magpie model menu | Request path | Role |
| --- | --- | --- |
| `openai/gpt-6-luna` | `/v1/responses` | Conversation |
| `openai/gpt-6-luna:decisions` | `/v1/decisions` | Guardian classifier |
| `typesafe/jev-latest` and other System One deciders | `/v1/systemone` | Guardian classifier |

Magpie 0.3.5 can list `openai/gpt-6-luna` once with only chat endpoints even
when Decisions is available. Caelis offers the additional selection for that
exact ID. The suffix identifies the connection choice only. Both Luna profiles
send `openai/gpt-6-luna`. The menu cannot verify upstream permission or route
availability. Codex models and groups receive no inferred Decisions route.

After connecting the classifier, select it under `/team › Guardian › Classifier`.
Connecting alone leaves screening disabled or preserves the existing binding.
The classifier never becomes a chat default. A failed Decisions request falls
through to ordinary Guardian review without retrying a different classifier
protocol.

Model labels use the upstream ID, such as `codex/gpt-6-luna`, without a Magpie
prefix. Selection menus show concise route notes to distinguish direct and
gateway connections. Labels never replace public selectors, durable model IDs,
Profile IDs or credential references. Saved connections use the same labels
without contacting the gateway. The original `connect-model:` completion keeps
its chat-only menu for existing clients; `connect-models:` is the unified TUI
menu. Both use the same discovery and assembly owner.

Discovery imports declared context/input/output limits, image and audio
modalities, and reasoning levels first. Undeclared non-sensitive fields for
trusted canonical model IDs (such as `openai/gpt-6.3-astra` or
`codex/gpt-6.3-astra`) can be filled from `models.dev` and the lightweight
built-in catalog while preserving the exact upstream ID and without
auto-enabling undeclared audio input. Unmapped gateway routes (such as
`group/daily`) remain unknown and the wizard collects advanced settings. A
reasoning model with no declared effort levels exposes no invented selector and
leaves the gateway's reasoning default unchanged. Output defaults distinguish
partitioned input/output ceilings from shared-window ceilings. Chat and judgment
endpoints have separate protocol identities.

### Custom and retained configuration

A custom connection selects `custom-responses`, `custom-chat`, `custom-messages`,
`custom-judgment` (System One) or `custom-decisions`. For direct OpenAI Decisions,
use the API base URL ending in `/v1`, a credential with Decisions access and
the upstream model ID `gpt-6-luna`. A gateway connection establishes no direct
account entitlement. Protocol and address participate in endpoint identity,
so the same model ID on two endpoints or protocols remains two distinct profiles.
The endpoint stores its explicit protocol and authentication; model records
store accepted capabilities. Credentials remain in the existing credential store.

Other retired providers remain usable and removable through `/disconnect` and the Host
delete command, but cannot create new connections. Control reads their saved
protocol, address, credentials and model settings using a small configuration
adapter. Omitted fields use protocol defaults or current native metadata; exact
historical model limits and recommendations are not maintained. Gemini's native
protocol retains image input without depending on a vendor namespace lookup.
Loading preserves IDs, credential references and bindings; the next ordinary
save persists the resolved fields. Remove this adapter when the minimum supported
upgrade source persists explicit endpoint and capability fields. SDK wire
adapters remain usable by saved configurations and independent SDK consumers.

## Interactive provider authentication

Hosts advertising `model-auth-stream-v1` accept `Accept: text/event-stream` on
`POST /configuration/connect-model`. The JSON body, `Idempotency-Key` and
`If-Match` remain identical to the ordinary command. Without that Accept value,
the response remains the synchronous JSON command result.

The stream emits `event: model_authentication` with a complete
`ModelAuthenticationSnapshot` as JSON in `data`. `operation_id` identifies the
original command; `sequence` is a decimal uint64 string that increases within
this connection. Snapshots
coalesce progress, so gaps in sequence are normal. There is no replay cursor.
This stream presents one interactive request; it does not subscribe to or replace
any Session or Worker observation connection.

`phase` reports `starting`, provider progress such as `opening_browser`,
`waiting_for_browser`, `requesting_device_code`, `waiting_for_device` or
`authenticated`, and finally `finished`. Treat provider authentication and
configuration commit separately: only the terminal `result.outcome` describes
the configuration command's outcome. HTTP 200 alone does not imply success.
`result.revision`, like every Control uint64 revision, is a decimal JSON string.

`verification_url` and `user_code` are for the initiating user. The normal
provider flow still owns browser launch, loopback callbacks, device login and
token validation. If `challenge_id` and `prompt` appear, collect the requested
value without storing it in history and submit:

```http
POST /api/control/v1/configuration/operations/CONNECT_OPERATION_ID/auth-input
Authorization: Bearer HOST_TOKEN
Content-Type: application/json

{"challenge_id":"CURRENT_CHALLENGE_ID","input":"USER_SUPPLIED_RESPONSE"}
```

This endpoint consumes one live challenge rather than creating a command. It
does not take a new operation ID, revision or idempotency header. The principal
must match the original command. Exactly one competing response can succeed;
an expired, canceled, already consumed or foreign challenge returns 409.
An application principal is rejected with 403. Input is limited to 16 KiB of
UTF-8 bytes, is never echoed, and does not enter the command ledger, Session
history or diagnostics. A 200 response acknowledges delivery, not authentication
success. Loopback completion can invalidate a manual input challenge first.

Closing the HTTP response cancels the interactive request. A missing terminal
snapshot leaves the caller's outcome unknown: credentials or configuration may
already have changed. Keep the exact original request and operation ID. An
identical submission uses the normal command ledger to recover a retained result
or return unknown; it does not resume the old stream or its challenge. Never
automatically retry with a new ID, changed request or updated revision. Concurrent
streams for the same principal and operation receive 409 until the current
interactive request closes. After the ledger's retention window, an old ID is
not a recovery mechanism; reconcile current Host configuration instead of
submitting an uncertain operation again.

## External Agents

Use the catalog's launcher choices: `hosted` for a Caelis-managed built-in
adapter, `installed` for a provider's local runtime, and `command` for a custom
ACP command. The catalog and preparation response supply provider-specific setup,
authentication methods, model choices and configuration options. Legacy launcher
values remain readable but should not be offered as new choices.

The ACP prepare, authenticate and connect commands remain separate from model
provider OAuth. Clients must use the advertised methods to determine whether
an Agent supports browser or terminal authentication. See
[External ACP Agents](external-acp-agents.md) for preparation, authentication,
terminal login and disconnect.
