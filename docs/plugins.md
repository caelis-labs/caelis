# Plugin integration

Caelis accepts [Agent Plugins 1.0](https://agent-plugins.org/specification)
packages with root `plugin.json`, optional root `mcp.json`, and `skills/`.
It also accepts Claude plugins with `.claude-plugin/plugin.json`, root
`.mcp.json`, and an inline `mcpServers` map. Both formats use the existing
Plugin manager, MCP client, Skill catalog, and Code Mode discovery. A root standard
manifest takes precedence over legacy manifests in the same package; there is
only one copy of each declared server. For a Claude package, an inline server
entry overrides the root `.mcp.json` entry with the same name. An existing
native Caelis manifest takes precedence on a duplicate server name.

## Built-in computer use

Desktop World is a fixed Core capability on macOS arm64, Linux x86_64 and
arm64, and Windows x64. The complete official plugin is embedded in the
platform's Core executable and follows the Core version. Core materializes the
verified package in its private Store cache. Sessions that select the same
Host default share its standard stdio process and product Store data.
Explicit package selections use their own launch configuration and private data.
Unsupported platforms keep
Core usable and report computer use as unavailable; OS permissions still apply.
Runtime validation checks the packaged executable, manifests and Skill inputs.
Unrelated files, including caches created by platform APIs, do not prevent
activation. Release provenance is verified against the embedded archive.

On Linux, the embedded DTW requires glibc 2.39 or newer and a local X11 session
with an EWMH window manager, XRes 1.2, XInput 2, and XTest. Wayland and XWayland
are unsupported. The bundled service receives the Host's desktop session
environment through its clean MCP launch. Start the Host from the desktop
session it should use.

For a TTY Host with a bundled DTW that supports explicit X11 selection,
set `DTW_X11_SESSION` to the chosen local logind session ID **when starting
the Host**. Only the embedded Linux service receives this variable. DTW
validates the same user's active, unlocked X11 login and obtains the matching
authorization environment. See [Linux X11 setup](https://github.com/caelis-labs/desktop-world/blob/main/docs/linux-x11-validation.md).
DTW 0.7.2 ignores the selector and still requires a graphical launch.
Restart the owning Host and start a new Session after changing the selection.
Attaching another client to a running Host keeps the original environment.

The existing parser supplies MCP and the Skill from the same package. Main
Sessions, native Workers, and profiles that omit `tool_sets` retain the
default selection. An application profile with explicit `tool_sets` must
include `computer_use` to assemble the Desktop World package, its Skill,
and its MCP directory and lease. Optional plugins remain independently
selected. Each Session keeps its own state, app approvals and lifecycle. Built-in status grants no blanket approval.

One whole `desktop-world` package supplies both MCP and its namespaced Skill.
Core accepts a `dtw` service paired with `skills/dtw` (`desktop-world:dtw`), or
an older package's `desktop-world` service paired with `skills/desktop-world`
(`desktop-world:desktop-world`). The selected package must supply one coherent
pair from the same root; mixed names and duplicate identities are errors. The
plugin ID remains `desktop-world` for either pair. An explicit Session package
wins, including its Host launch override. Otherwise,
Core validates the enabled global DTW package's manifest identity and complete
MCP/Skill pair, then selects the newer semantic version of that package and the
supported embedded release. Equal versions, including build metadata differences,
retain the global package; a non-semver or incomplete version also retains the
global package without guessing an order. Versions come from the parsed package,
not the saved registration or directory name. This default selection also applies
to application profiles and ordinary managed Workers; it does not inherit other optional global
plugins into explicit selections. Configured aliases of the actual manifest
identity select the same canonical capability. Duplicate enabled DTW overrides
are rejected. An invalid selected override is unavailable for that activation
and reports its concrete error without silently using another source. Host and
Session execution remain available. Removing a Session override restores version
selection
between the enabled global package and embedded release. Disabling or removing the global override restores
the embedded default for Sessions that select it. These changes do not delete
or overwrite user packages. The embedded fallback has no Host-level uninstall. Status identifies the
selected source. Other plugins and ordinary MCP services cannot shadow either
the `dtw__` or historical `desktop_world__` projected namespace.

Core's single release pin is
[`control/plugin/builtin/desktop-world.json`](../control/plugin/builtin/desktop-world.json).
CI and local builds run the same preparation script to fetch and verify the
complete official target package, including BUILD provenance, binary, Skill,
manifest and licenses. Generated archives are ignored by Git. Core does not
build DTW's runtime or download it during execution. Release verification checks
the final Core archives for the complete pinned plugin bytes.

## Install optional plugins

Verify the publisher and package checksum, extract the package outside your
workspace, then enter this in Caelis's TUI:

```text
/plugin install /absolute/path/to/extracted-plugin
```

The plugin is enabled when installed. Use `/plugin manage` to enable or disable
it later. Start a new Session or task to pick up changes to Host plugin selection.
The `Skill` tool reads current Skills from bundles selected for the active Session.
No plugin files or credentials are copied into the project workspace.

Trusted external installers can use the local headless entry:

```sh
caelis plugin install /absolute/path/to/extracted-plugin --json
caelis plugin status example-plugin --json
caelis plugin remove example-plugin --json
```

Flags may precede or follow the directory/ID. `--store-dir <directory>` (or
`CAELIS_STORE_DIR`) selects an isolated Store. By default these commands discover
or start the same managed local Host as the TUI. `--embedded` requests an
exclusive in-process Host and fails if another Host owns the Store. These are
local commands: unset `CAELIS_CONTROL_URL`; no remote install, marketplace,
download, shell script or desktop permission flow is exposed by this entry.
No model configuration or Session creation is required. Exiting the command
leaves the managed Host running.

`install` requires an absolute existing directory and registers it in place;
the installer owns the package files and must keep them available. A first
installation enables the plugin; standard local packages retain the user's
enabled/disabled choice on repeat installs and upgrades. For both Agent Plugins
and Claude packages, the manifest name is the stable installed ID; version,
platform, spaces, or non-English characters in the extraction directory do not
change it.
Repeat installs and upgrades preserve unrelated plugins, marketplaces, Host
settings, explicit executable paths and private `PLUGIN_DATA`. Standard local
updates stay bound to the registered canonical directory, resolved at install
time. Another directory, manifest format or managed registration with the same
ID is an error, even if its manifest claims the same publisher. To switch source
directories, explicitly remove the registration before installing the new root.
Older standard registrations that saved a directory alias instead of a canonical
root require explicit removal and reinstallation. Their saved manifest cannot
prove the original package boundary, including when it resolves to a nested file.
Missing or contradictory saved source evidence also requires reinstallation.
This new registration starts enabled; private data survives by ID, while any
plugin-specific Host executable settings must be configured again. Verify
package provenance before invoking installation.

Older local Claude packages may be registered under their extraction directory
name. Remove that old ID before installing the same package under its manifest
name; Caelis rejects duplicate registrations of one source. Keep the package
directory available and configure any plugin-specific Host executable settings
again after reinstalling.

`remove` unregisters the ID for later activations; repeating it when absent
succeeds. It leaves externally owned files and private data available. `status`
reads the Host registration snapshot and returns `installed:false`
for an absent ID without activating a Session or starting MCP. An enabled
registration and its Host-scoped MCP fields do not prove the tool catalog or
worker readiness of an activated Session. Start a fresh Session to apply changes
to the selected Host packages. Changes to files in place can change bytes read by
an active process; finish active work before replacing an installer's package files.

JSON stdout contains one object with `schema_version:"1"`, `action`, `id`,
`installed`, and, when registered, `plugin`. The `plugin` snapshot includes
`id`, `root`, `version`, `enabled`, Skills and Host-scoped MCP fields. For example:

```json
{"schema_version":"1","action":"status","id":"desktop-world","installed":false}
```

Success exits zero. Explicit installation and configuration reject malformed
manifests with an actionable error. A previously registered optional plugin whose
manifest later becomes malformed is omitted from future Runtime assembly;
`status` reports its error state and warning while the Host remains available.
The same isolation applies to embedded packages and selected DTW overrides:
the unavailable package contributes no MCP, Skill, hook or Agent, and its paired
MCP and Skill never fall back independently. A Session notice names the disabled
plugin and the concrete failure; the private runtime log retains the full cause.
Native Session and application plugin status report `status: "failed"` with
the cause in `warning` for their activation. Persisted enable selections are
unchanged, so a later activation can use a repaired package. Explicit
configuration still rejects invalid selections with an actionable error for that
request.
Invalid arguments, ownership conflicts, and unavailable Stores/Hosts exit
nonzero and include `error` in JSON output.
Mutation failures also include the Host `receipt` when available. Check its
`outcome`: `committed` means the mutation took effect even if subsequent
observation or cleanup failed; do not blindly replay an uncertain mutation.
Without `--json`, the command prints a brief text result and errors on stderr.

On embedded targets, Core selects standard MCP mode for the paired package.
The embedded `dtw` service publishes `dtw__apps` and `dtw__exec` with Skill
`desktop-world:dtw`. Both tools appear directly in the model request when ready
and support the same arguments through `js_exec`. Core selects these methods
from that package's actual connection. Session Runtime assembly waits for the
bounded initial directory of each source selected for direct exposure. A startup
failure leaves its tools absent and is reported through MCP status. Deferred MCP
sources initialize independently and become discoverable through Code Mode.
Unsupported targets keep the atomic launch mode for an explicitly installed
Desktop World package.

`apps` discovers application identities. `exec` takes an exact `app` and
the DTW script's `source`. Reads can start or activate the application, so
Desktop World scripts require approval for their app even when read-only.
The approval covers the exact app, Session incarnation, configured plugin and
server names, and Policy revision. Native and Code Mode calls share this
Session approval. The script approval has its own capability revision.
Per-call Policy restrictions still apply.
See [Policy admission](agent-sdk-boundary.md) for the common contract.

The TUI limits MCP output previews by rendered rows, including long single-line
JSON. Disclosure shows the original output and complete invocation parameters.
DTW calls show compact action summaries both directly and inside a `js_exec`
group. The summaries use DTW's dispatch counts and available acknowledgements.
A failed action uses the error color. Expand its row to read the diagnostic.
Disclosure retains the original invocation, including script source.

Control applies the app policy to the configured plugin ID `desktop-world`
with either server name `dtw` or `desktop-world`. `apps` uses the ordinary
per-call Policy decision. Other calls to an allowlisted server must use an
atomic operation and supply an exact application ID. Other MCP integrations
use ordinary MCP approval. DTW receives standard MCP arguments and OS
permissions still apply.

Source/schema changes retain the discovery and authorization rules in
[MCP tools](mcp-tool-lifecycle.md#discovery-and-invocation). A service or Skill
rename does not create an execution alias: old Session history remains readable,
and old bindings and app approvals do not transfer to the renamed source.
Accepted calls retain their original identity and result. Existing operation
IDs, receipts and unknown outcomes are retained; an upgrade or reconnect does
not replay desktop work. Package roots are not overwritten in place.

Application-managed Sessions can also select optional native packages through
[Session profiles](session-profiles.md#native-plugin-selection), including a DTW
override under the same whole-package selection rule.

## Paths, ownership, and results

For standard packages, `command` is a bare executable name or a `./` path
inside the plugin root. `args`, `env`, and `cwd` expand only `${PLUGIN_ROOT}`
and `${PLUGIN_DATA}` once. `PLUGIN_DATA` is private to the plugin identity under
the Caelis Store, remains across package updates, and is created at MCP startup.
It is not the workspace. The standard stdio process receives essential platform
variables plus package values and explicitly configured Host executable paths;
it does not inherit arbitrary Bot tokens or process environment variables.
Standard Skill metadata is parsed as YAML; the fixed `skills/` location may
link to files elsewhere inside the same plugin package, but never outside it.
Automatic discovery omits a malformed Skill without listing it or emitting a
startup notice; valid Skills in the same package remain available. Explicit
Skill reads still report the parse error. A malformed native Caelis MCP entry
disables that package for the activation and reports its cause; other packages
remain available. A failed connection is reported through its MCP status and
does not delay Host readiness.
On Windows, environment names are matched without case: an explicit Host
executable path replaces any package value with the same name in another case.
The platform environment retains `SystemRoot`, `SystemDrive` and `ProgramData`
so Windows Shell APIs can resolve their system cache paths.
On Unix, differently cased names remain distinct.
Claude values expand `${CLAUDE_PLUGIN_ROOT}`; `${CLAUDE_PROJECT_DIR}` resolves
to the exact Session workspace only when that value is used. Relative Claude
`command` paths, including paths written with backslashes, stay within the
plugin root after symlinks are resolved. An explicit absolute command retains
its declared path. Claude stdio servers receive `CLAUDE_PLUGIN_ROOT` in their
minimal process environment. A malformed Claude server entry is skipped while
other entries remain available. Plugin files do not replace the separately trusted
workspace `.mcp.json` overlay.
Project overlays require trust of that exact canonical workspace and use the
ordinary MCP priority and [Session reload](session-profiles.md#mcp-discovery-and-upgrades)
rules.

MCP tool results keep ordered text, validated PNG/JPEG image bytes as inline
base64 media, bounded resource-link metadata, bounded embedded text, and
bounded `structuredContent` (including native action receipts). `isError` and
the original tool call ID are retained through canonical history and model
replay. Images over 8 MiB, over 20 million pixels, malformed, or of another
MIME type are omitted with an explicit error. Audio and embedded binary blobs
are unsupported and reported as such. Resource links are metadata only;
Caelis does not fetch them as an unapproved side effect. Image delivery to a
model depends on that provider's declared image-input capability.

The MCP client remains alive for the Runtime lifetime. A process exit removes
its tools from the ready catalog and reports failed health. Caelis does not
restart the process or retry the last tool call automatically; a new Runtime
may establish a new connection with a new plugin state. Disabling a plugin
affects future Session assembly, not an already running Turn.

## Authentication and scope

Static remote headers remain an explicit Host configuration. The official Go
MCP SDK provides OAuth client helpers, but Core currently lacks a user consent
callback and protected token store at this Host boundary. OAuth client login,
PKCE/discovery, and refresh are therefore deferred; server bearer-token
middleware is not a client login implementation. Bot-owned credentials and
connections remain in Bot and are not inherited by Workers. Claude hooks,
commands, and agents do not gain new execution authority from this format
support. The implementation intentionally adds no Plugin hook runner, separate
tool registry, media-fetch framework, or Desktop World-specific bridge.
