# Release

All Go packages share the root `vX.Y.Z` tag. A release publishes six CLI
archives plus checksums to GitHub Releases. The workflow also publishes six
platform npm packages, the main
`@caelis/caelis` package, and mirrors the latest archives to the public R2 bucket
used by the raw installers.

The tag workflow builds all six archives without publishing them. A macOS
runner imports the organization Developer ID Application certificate into an
ephemeral keychain, signs both Darwin CLI binaries with hardened runtime and
timestamp, and submits a ZIP containing those exact binaries to Apple. Only an
Accepted notarization result and matching Apple log allow final Darwin archives
and six-archive checksums to be assembled. GitHub assets, npm packages, and R2
all use these final archives. Signing or notarization failure blocks formal
Darwin publication; Linux and Windows retain the GoReleaser build path.

Apple cannot staple a ticket to a ZIP or standalone Mach-O CLI. The ZIP is a
notarization submission container, not a separately distributed product. Apple
publishes the accepted ticket online for Gatekeeper to find by code hash. The
distributed format remains the `tar.gz` CLI archive, with the same signed
binary in the Darwin npm package. Offline stapled-ticket verification is not
available for this CLI format. See [Apple's notarization workflow](https://developer.apple.com/documentation/security/customizing-the-notarization-workflow).

Raw installations check `https://releases.caelis.dev/latest.txt`. The official
`https://caelis.dev/install.sh` and `https://caelis.dev/install.ps1` scripts own
archive download, SHA256 verification, extraction, and executable replacement.
Raw self-update runs the same scripts against the current installation directory,
using Bash on macOS/Linux and PowerShell on Windows, then verifies the installed
binary's release identity. `CAELIS_RELEASES_BASE_URL` overrides the archive base
URL for both installation and self-update. The raw installer selects the latest
release and does not fall back to GitHub; R2 and GitHub Releases retain historical
versions for manual installs. Global npm installations update through npm.

`caelis update` and TUI `Ctrl+U` install artifacts without stopping or starting a
Host. The next managed application launch owns Host version selection and
activation through idle-only replacement; explicit restart may interrupt active
Sessions. See
[Product Host and clients](architecture.md#product-host-and-clients). Installation
success does not mean an already-running client or Host has changed version.

Release builds stamp the distribution version, commit, build time, BuildID, and
`build_kind=release`. Local or unstamped builds remain development builds and use
their isolated default Store.

## Unified Control and Store upgrades

The unified Session protocol removes Application enrollment, connection leases,
credentials and routes. Bot and TUI use the same Host principal and permissions.
Old clients must upgrade; there is no permanent forwarding protocol. Applications
retain identity, Notebook, business tools and scheduling through explicit profiles,
MCP and Skills. See [Session profiles](session-profiles.md).

Opening the Store upgrades its format to schema 6, which permits pinned MCP
source consent in explicit profiles. Upgrades from schemas 3 through 5 update only the
format marker. See [persistence compatibility](session-profiles.md#persistence-compatibility)
for earlier Store formats.

Older Hosts refuse schema 6. To return to an older Host, restore a protected,
complete pre-upgrade Store backup. Stop the Host and prevent client
restarts while taking the backup; include database WAL/SHM files, configuration
and credentials, and verify restoration in isolation. Reconcile post-upgrade
writes before restoring a backup.

Managed launch upgrades early Hosts automatically through the bounded
pre-v0.72.2 transition. Running Session turns temporarily preserve the old Host;
idle Sessions, detached Tasks and resident Bot/TUI subscriptions do not. New
Hosts retain atomic admission fencing; the early-version transition uses a live
activity read followed by shutdown. See [replacement](control-client-schema.md#managed-host-replacement). Installation alone does not
prove that the selected Host has changed.

CWD, execution and permissions remain bound at Session creation.
Model, reasoning effort, supported service tier and tools can change at the next
unissued native model request, including within a Turn. External ACP applies
model and effort before prompt dispatch. A provider's
support for priority is not a promise that every model supports Fast. Synthetic
provider checks cannot establish real-model or Fast service behavior. Release
notes must distinguish actual model requests from deterministic recovery tests
and limit live acceptance to the exercised models, adapter, and request paths;
a successful priority request does not establish latency, billing, or GUI and
distribution acceptance.

### Upgrading to 0.97.0

Version 0.96.1 was the last release that wrote Session resources through the
upload route or `PublishArtifact`. Starting with 0.97.0, remove `artifacts` from
new profiles and patches. Stage inputs within the Session's permitted paths
and deliver output files through native file tools. Existing owners can still
read their unexpired resources and original receipts. Keep those readers until
the supported upgrade floor excludes the last writer.

Clients that depend on explicit tool selection should check for
`session-assembly-v1` and `session-profile-tool-sets-v1` before sending changes.
TUI, ordinary API Sessions and explicit profiles now share native assembly and
resolution. Select tools, MCP servers and Skills for the intended Session.
Do not copy private resident grants to Workers.

## Gate model

Do not download release artifacts to verify hashes. Use existing caches, CI
results and native publication records for release validation.

The `main` branch ruleset requires the aggregate `quality` check from GitHub
Actions. It does not require PR branches to be up to date. The workflow selects
checks from actual changed files: code runs the Linux quality gate; maintained
prose and release metadata use their specific validators. A failed classifier
or selected check blocks merging. See [Testing](testing.md#pr-checks) for the
scope rules and the integration tradeoff of allowing main to advance.

Native Windows and targeted race checks run daily or manually, outside the
ordinary PR gate. Before publishing platform-sensitive changes, obtain the
relevant native evidence through `platform-checks.yml`. Merging does not trigger
a second full quality run.

The tag workflow verifies that the tagged commit belongs to `main`, then builds,
signs, notarizes, and publishes artifacts. It relies on the protected branch
rather than querying historical CI runs or repeating ordinary tests.
Maintainers must tag a reviewed commit on `main` without bypassing its required checks. Release workflows are
serialized and do not cancel a publication already in progress.

## Release bot setup

The `release-please` workflow maintains one Release PR targeting `main`. It
updates the root version in `.release-please-manifest.json` and generates
`CHANGELOG.md`. All Go and npm packages continue to share that version; npm
manifests are stamped from the tag during publication. The bot updates its PR
when release contents change, without forcing updates solely to catch up with
`main`.

Create a dedicated fine-grained PAT scoped to `caelis-labs/caelis`, with
**Contents**, **Issues**, and **Pull requests** set to **Read and write**.
The token owner must have repository write access; complete any organization
approval required for the token. Store it as `RELEASE_PLEASE_TOKEN` in repository
Actions secrets or in an organization Actions secret shared with this repository,
and renew it before expiration. Do not grant the bot a branch-protection bypass
or enable automatic merging.

The dedicated token lets bot-created PRs and tags trigger the existing quality
and release workflows. The default `GITHUB_TOKEN` suppresses those downstream
runs; see [release-please authentication](https://github.com/googleapis/release-please-action#other-actions-on-release-please-prs).
A missing secret fails with a setup diagnostic. After adding or rotating it,
run the `release-please` workflow manually on `main` if a retry is needed.

Use Conventional Commit PR titles and squash merge so the resulting commits
retain their release meaning: `fix:` produces a patch, `feat:` produces a
minor release, and `feat!:` or `BREAKING CHANGE:` records an incompatible change.
While the version is below `1.0.0`, incompatible changes also bump the minor
version. `chore:` and `docs:` alone do not open a Release PR. For an intentional
version override, use a `Release-As: X.Y.Z` footer in a merged commit, following
[release-please version overrides](https://github.com/googleapis/release-please#how-do-i-change-the-version-number).

## Preflight

1. Confirm the worktree contains only intended changes and `main` is current
   with `origin/main`.
2. Confirm README installer URLs still point to `https://caelis.dev/install.sh`
   and `https://caelis.dev/install.ps1`.
3. Confirm every `@caelis/*` trusted publisher targets this repository,
   `release.yml`, and the `default` environment.
4. Confirm `RELEASE_PLEASE_TOKEN`, `R2_ACCESS_KEY_ID`, `R2_SECRET_ACCESS_KEY`, and
   `R2_ENDPOINT` are available and the public release domain is active. Confirm
   the `default` environment can use the organization
   `APPLE_DEVELOPER_ID_P12_BASE64`, `APPLE_DEVELOPER_ID_P12_PASSWORD`,
   `APPLE_NOTARY_APPLE_ID`, and `APPLE_NOTARY_PASSWORD` secrets plus the
   `APPLE_TEAM_ID` variable, without same-named repository or environment
   overrides. Keep certificate and password material out of this repository.
5. Submit the intended changes through PRs and wait for their selected checks.
   Review the resulting Release PR's version and changelog, and wait for its
   metadata validation. Merging this PR is the decision to publish; there is no
   separate CI approval step. Do not rerun unchanged local gates just for a tag.
6. Ensure the release notes are concise and user-visible. When retiring a durable writer,
   record the last writer and first no-write version; retain its compatibility
   reader until the supported upgrade floor reaches that version.

Run optional architecture, SDK, protocol, race, regression, proxy, documentation,
or dry-run checks only when the release changes those boundaries. See
[Testing](testing.md).

## Publish

Merge the reviewed Release PR after `quality` passes when ready to publish. The
bot creates the root `vX.Y.Z` tag at that merge commit and a GitHub Release containing the
changelog. That tag triggers `release.yml`: GoReleaser builds unpublished archives;
the macOS job signs and notarizes Darwin; the publication job uploads final
archives and checksums while preserving the bot's release notes. The GitHub
Release may be visible before all distribution steps have finished; complete
the acceptance checks below before announcing availability.

The publication jobs run in order. Each requires its predecessor to succeed.

1. `release` checks the six archives, checksums and embedded packages, then
   uploads missing GitHub assets. It checks every existing asset before upload
   and verifies all seven final SHA256 digests and upload states. Conflicting
   assets stop publication without replacement.
2. `publish-r2` mirrors GitHub's latest release under `releases/vX.Y.Z/`. It
   verifies the GitHub downloads and compares every R2 object byte for byte
   before updating and reading back `latest.txt`. If GitHub latest differs
   from the tag, R2 stays unchanged. A stable tag then fails `publish-r2`
   and blocks npm. A prerelease can skip R2 and proceed to npm under
   `bootstrap`.
3. `publish-npm` owns Node setup and OIDC trusted publishing. It verifies the
   original archives again and stages packages at the tag version. All six
   concurrent platform uploads must settle and pass registry verification
   before the main package runs. A failed platform blocks the main package
   and leaves its siblings running to completion. An npm failure or timeout
   fails the run while GitHub and R2 remain published.

Versioned R2 objects are retained. Existing objects are skipped only when
their bytes match the verified archive. Only an explicit missing-key response
permits a conditional create-only upload. A failed or uncertain object upload
stops publication before updating `latest.txt` and can be reconciled by the
same byte comparison on retry. Removing historical objects requires separate
approval.

### npm verification

Each npm package is packed once per attempt. An existing version is skipped
only when the registry version and SHA512 integrity match the staged package.
A conflict stops publication. Readback lasts up to 20 minutes per package
with exponential backoff (5 to 30 seconds, with jitter). Preflight reads
retry transient failures for up to two minutes. Only an explicit 404 for
the target version permits an upload. Incomplete metadata, timeouts, network
errors, HTTP 429 and 5xx are retried. Authentication and read-policy errors
stop publication. Each read is bounded
by 20 seconds and the remaining deadline, with npm's nested fetch retries off.

A failed or timed-out upload can still have reached npm. Except for explicit
authentication/usage failures, the publisher reconciles the original package
against its packed SHA512 without issuing another upload. Expired readback
leaves publication unconfirmed and blocks downstream steps; inspect the npm
registry (and staged publishing settings if relevant) before recovery. The
65-minute job budget accommodates concurrent platform verification followed by
main-package verification.

This separates immutable upload from eventually visible metadata, following
[npm's immutable version and integrity contract](https://docs.npmjs.com/cli/v11/commands/npm-publish/)
and [idempotent read retry guidance](https://docs.npmjs.com/cli/v11/using-npm/config/#fetch-retries).
Community workflows such as
[Jodit's registry-readiness gate](https://github.com/xdan/jodit/blob/main/.github/workflows/release.yml)
also wait after `npm publish`. Caelis requires matching integrity before
continuing, including when that wait expires. OIDC/provenance and the original
signed archive gates remain unchanged.

### Retry R2 before npm

If GitHub latest has not caught up to the stable tag, wait until it matches.
Rerun **publish-r2** in the original tag run to resume R2 and its dependent
npm job. A later match in npm's own latest check cannot replace successful
R2 publication and readback. If a newer release has superseded the tag,
leave both latest pointers unchanged.

### Retry npm only

If only `publish-npm` failed, inspect the registry for any unconfirmed uploads.
Open the original tag run in Actions and rerun **publish-npm** alone. With the
GitHub CLI, identify the job's `databaseId` in that run and use it as `JOB_ID`.

```bash
gh run view "$RUN_ID" --json jobs --jq '.jobs[] | {name, databaseId, conclusion}'
gh run rerun "$RUN_ID" --job "$JOB_ID"
```

The npm job checks out the original event SHA and downloads that run's
`verified-release-archives` from successful notarization (retained for seven
days). It repeats archive and npm checks without rebuilding, signing, or
publishing GitHub or R2 assets. Missing, expired, wrong-version or corrupt
artifacts stop the retry. Do not rerun the whole workflow, move the tag,
replace assets or re-sign Darwin binaries to recover a partial release.

Stable publication requires the tag to still be GitHub's latest release. Before
uploading a missing package, the publisher also requires its npm `latest` to
be an earlier stable version. A newer or unreadable pointer blocks the upload.
If `latest` already names the target but its version is unreadable, wait for
registry propagation and reconcile the original upload. Prereleases keep the
`bootstrap` tag.

A failed tag run keeps using the script from that immutable tag. A publishing
or signing fix merged later to `main` cannot take effect through **Rerun failed
jobs** on the old run. There is no general manual dispatch for recovering an
older release.
If the immutable tag's workflow needs a fix, design and review a version-specific
recovery from the saved receipt and exact signed bytes, or publish a new version.
Never change an existing tag or replace published assets to resume publication.

### Manual fallback

If the bot is unavailable, first merge a reviewed PR updating the root manifest
version and changelog to the intended release. Close any superseded Release PR.
Create and push an annotated tag for that quality-approved SHA on `main`:

```bash
git tag -a vX.Y.Z -m vX.Y.Z
git push origin vX.Y.Z
```

The same artifact workflow handles manual tags. Keep the manifest aligned with
the released tag so the bot resumes from that version; never move a published tag.

## Acceptance

Before declaring the release complete:

1. Verify GitHub Releases contains six platform archives and `checksums.txt`.
   Extract both Darwin CLIs and check their Developer ID team, hardened runtime,
   timestamp, and signature. Compare their hashes with the corresponding npm
   runtime binaries. The notarization job must have an Accepted Apple result and
   matching submission ZIP digest in its log.
2. Verify the same version exists for all six platform npm packages and
   `@caelis/caelis`.
3. Verify `https://releases.caelis.dev/latest.txt`, download the archives and
   checksum file from its versioned R2 prefix, and validate the checksums against
   the GitHub assets. The workflow reads every R2 object back before updating
   `latest.txt`.
4. Verify the root module version is available through the public Go proxy.

## Embedded computer-use package

Core pins the official DTW release independently of its source repository. The
GoReleaser preparation hook verifies the complete platform archive and embeds it
only in supported Core targets. The final archive gate checks the final
Core executable for that complete pinned archive, including its original Skill and
provenance; source CI alone is insufficient. User receipt/recovery and Store
rollback rules above still apply. No runtime download or DTW source build is
part of Core startup. See [plugin integration](plugins.md#built-in-computer-use).
