# Control process interoperability

Run `python3 scripts/control_compatibility/run.py` with Go and Python 3 to build
the current Host and public client, execute controlled work, then restart the
Host against the same isolated Store. No production Store, credentials or model
service is used. `--output` selects a new private evidence directory.

The runner removes each case Store after shutdown and keeps logs and evidence.
Use `--keep-stores` to retain the full Stores.

An optional `--peer-ref` selects a local Git ref implementing the unified Session
protocol and a compatible Store format. This adds both client/Host directions
and a stopped-Store current/peer round trip. No pre-unification release is a
compatibility baseline; those Stores are covered by the one-time importer tests.
The peer source is extracted with `git archive` (tar is required).
Use `--legacy-profile-peer` with a peer that writes profiled Sessions under
`<Store>/applications/<sessionID>`. The peer creates the actual old records and
receipts. After stopping it, the runner removes only the Notebook create result
from the isolated ledger to reproduce an interrupted receipt write. A separate
rollback case lets the current Host create a tools-only Session, then activates
it with the stopped-Store peer. The provider verifies that the peer advertises
Code Mode without native command/filesystem tools and actually executes a fresh
script after recovery.

A loopback synthetic Responses provider drives real Host processes and SQLite
Stores. The public probe verifies initialization, common-owner ordinary and
explicit-profile Sessions, configuration CAS and original command receipts,
native Code Mode execution, immutable resource bytes, background grants and
SSE transcript recovery. Restarts use a different Host working directory and
verify the original Session workspace, controller, creation digest, and retry
result. A fresh Turn verifies that history and the completed tool result
reach the model after restart. Source file hashes include uncommitted and new
files, and binary hashes and per-phase evidence remain in the output directory.

This is isolated process evidence with a deterministic provider. It does not
replace native Bot UI, real provider-account or platform acceptance.
