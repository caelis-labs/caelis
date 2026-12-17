# Terminal UI

`/model` opens a picker above the fixed composer. Type in the composer to search
configured model names and selectors, use Up/Down to select a row, and Left/Right
to adjust its reasoning effort. Models that share the same display name across
multiple providers disambiguate with their provider name. Enter or a row click
applies the selection directly, or advances to a priority step (`Standard` /
`Fast`) when the chosen model supports Fast mode; Esc returns to the previous step
or discards all unconfirmed changes. Model capabilities and the effective
selection come from Control. Unknown capabilities are not inferred from model
names. Explicit commands such as `/model <model> <effort> [fast]` remain available.

`/team` opens the participant and system-agent configuration drawer above the
composer. Up/Down selects a role; Enter or a row click opens its model picker.
Left/Right adjusts reasoning effort without saving, and Enter applies changes.
When a judgment classifier is connected, confirming Guardian's model advances to
`/team › Guardian › Classifier`, listing `Disabled` followed by connected
classifier models; Esc returns to Guardian's model list with the draft intact,
and Enter applies both changes together. Esc cancels drafts and closes the
drawer. See [Participants](../../docs/participants.md) for role and system-agent
semantics.

`/connect` uses a multi-step overlay above the fixed composer. Search stays
inside the overlay; Esc returns to the previous step with its draft intact, and
Esc at the first step or the close button dismisses the flow. Endpoint and key
share a form, keys are masked, and changing an endpoint clears the entered key.
Tab moves between fields; Left/Right changes a choice. Known models support
Space or click to select several, then Enter connects the selection. Custom
models collect the required capabilities in one form. A sole ACP launch method
is selected automatically. Authentication and model discovery remain owned by
Control. Cancelled discovery cannot reopen the overlay; uncertain save outcomes
require checking `/model` before reconnecting. Success closes the overlay and
preserves the composer draft. Credentials never enter composer history.

`/disconnect` uses the overlay to search connected provider and ACP models in
one list. Select models with Space or click, then press Enter to disconnect
them. See [Disconnect](../../docs/external-acp-agents.md#disconnect) for Host
requirements.

`/plugin` uses the same navigation for installation, removal and marketplace
actions; installation sources are entered in a form. Enable/disable uses the
shared multi-select prompt. Completed commands leave the composer clear; full
commands with arguments remain available.

`/resume` and Ctrl+O open the full-screen Sessions workbench, including during
a running turn. Left Arrow also opens it from the main conversation when the
composer is empty. The left pane lists all workspaces, global pins, the launch
workspace and other visible workspaces in order of latest activity. The launch
workspace opens by default. Recent shows its pinned Sessions followed by up to
eight other Sessions in update order. Tab switches between Recent and the
complete history. Unread results keep their place in that order.

Use Left/Right to switch panes and Up/Down or the mouse wheel to select. Narrow
terminals show the focused pane. Enter on a workspace focuses its Sessions.
Enter on a Session or a click on its title opens it. Press `p` or click the star
to pin or unpin it. The Host saves [pins](../../docs/control-client-schema.md#sessions-workbench)
for the current user. The most recently pinned Session stays first even as
others receive updates.

Press `/` to search titles, workspace paths and Session IDs across all visible
workspaces. Down or Enter moves from the search box to results. Esc clears
search and restores the previous scope. Esc outside search closes the list.
Use `r` to refresh after a failed read. Press `n` to start a conversation in
the highlighted workspace or the selected Session's workspace. Switching
observation preserves drafts and leaves running work on the Host.

Active Sessions have a live Turn, approval wait, or running Task. Ready Sessions
have unread results. Failed identifies a confirmed failed main Turn. The unread
dot can also appear on Active or Failed rows. A result clears after it appears
in a focused conversation at the live end, and the Host shares that read
position across terminals for the same user.

`/theme` opens a centered local theme picker. Up/Down and clicks update the
selection immediately; after a short pause, the latest selection is previewed
without closing the picker. Mouse hover only highlights a row. Enter applies the
selected theme even if its preview is pending, and Esc restores the previous
choice. Pending previews cannot change the theme after the picker closes.
`/theme nord` applies a supported theme directly. The command is available during
a running turn and never becomes a Session message or an Agent command.

## Saved preferences

Theme and split-pane preferences share the connected Host's `config.json.ui`:

```json
{
  "ui": {
    "theme": "catppuccin",
    "subagent_layout": "right",
    "horizontal_ratio": 55,
    "vertical_ratio": 50
  }
}
```

Startup uses a nonempty `CAELIS_THEME` override, then saved `ui.theme`, then
`auto`. Interactive confirmation changes the current TUI and saves the canonical
selected name, not resolved colors or an automatic Catppuccin flavour. Enter and
`/theme <name>` save; navigation, mouse previews, Esc, and terminal capability
fallbacks do not. An unknown saved name uses `auto` without rewriting the value.
Interactive changes never rewrite environment variables, so an explicit override
still takes precedence on the next launch.

The TUI owns palette interpretation; the Host merges only confirmed fields and
atomically saves them alongside other product configuration. A save failure is
shown in the TUI; the local choice remains active but may not survive restart.
Preferences are scoped to the connected Host/Store, including remote attachment,
not a separate client-local file. Other TUIs load the saved defaults at startup;
already-running instances do not synchronize live. Other Surfaces may ignore
`ui`, and these preferences never enter Agent settings, Session history, or model
context.

## Palettes

The picker lists theme names and keyboard controls without displacing the
transcript or composer. Automatic choices follow the terminal background, not the
OS appearance setting directly.

| Picker label | Command / environment name | Behavior |
| --- | --- | --- |
| Terminal | `auto` / `terminal` | Keeps the terminal background and adapts Caelis colors to its brightness. |
| Catppuccin | `catppuccin` | Uses Mocha on dark terminals and Latte on light terminals. |
| Catppuccin Latte | `catppuccin-latte` / `latte` | Fixed light Catppuccin palette. |
| Catppuccin Mocha | `catppuccin-mocha` / `mocha` | Fixed dark Catppuccin palette. |
| Dracula | `dracula` | Fixed dark Dracula palette. |
| Nord | `nord` | Fixed dark Nord palette. |

Named community themes paint their background as well as their foregrounds,
including otherwise empty terminal cells. The composer has a distinct surface
from the page background. Named themes remain readable when selected on a
terminal with the opposite brightness. Terminals limited to 16 colors,
and `NO_COLOR`, offer only the terminal choice; RGB theme selection falls back
to terminal colors if capabilities change. Existing `dark`, `light`, and
`solarized` environment values remain supported at startup.

Community colors and roles come from the
[Catppuccin style guide](https://github.com/catppuccin/catppuccin/blob/main/docs/style-guide.md),
[Nord palette](https://www.nordtheme.com/docs/colors-and-palettes/), and
[Dracula specification](https://draculatheme.com/spec).
Syntax roles use the Chroma styles pinned in `go.mod`. Markdown code blocks,
shell command tokens, and rich diff code use the same immutable style per theme.
Colors below the readability threshold receive a brightness correction;
palette conversion is included in UI contrast checks. Diff backgrounds blend
the theme's insertion/deletion colors over its base, with separate strengths
for whole lines and changed text. Red and green strengths are tuned per palette
rather than using equal opacity. Diff syntax and line numbers are checked on
their final background; readable token colors remain unchanged.

In transcripts, rich diff panels start at the tool header's text column, after
the status bullet. They use two columns when the inset panel has at least 120
columns and each side has room for 48 source columns plus its gutter. Smaller
panels use one column. Each side wraps independently, related replacement lines stay aligned,
and changed graphemes receive stronger emphasis. Line numbers and `+`/`-`
markers remain visible in all color modes, and wrapped continuations retain
their syntax and changed-text styles. A single-file diff omits its body title
when the tool header already identifies it; multi-file diffs retain per-file
titles. Raw `diff / hunk` and `@@` markers are hidden; a blank row separates
nonadjacent hunks. The underlying diff data retains its source positions.
