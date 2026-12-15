/*
Package applicationv3 owns startup upgrades from Store schemas 1 through 5.

The caller must hold the Store's exclusive Host ownership and stop all producers
before Run. A successful transaction advances app_schema to the current version.
Older Hosts refuse to open the upgraded Store.

Original native Session, child, callback, provider-call, resource, grant and
source identities survive. The old credential/connection and Worker-grant owners
are discarded. Immutable original records remain in retired_application_archive
for offline audit only; runtime code must never consult it for admission,
configuration, ownership, recovery or results. Resource bytes have one live owner
and are not duplicated in the archive.

Old operation IDs were connection-local, and uploads had another namespace.
OperationID and ResourceOperationID are the exact deterministic address mapping
used by the Bot state importer. Imported operations have the retired.application
action, so no current dispatcher/reconciler can interpret a missing result as
permission to retry. Where a historical command ledger supplies a result, it is
merged only after checking the original wrapped request digest and exact receipt.
Permanent receipts remain permanent in the common ledger.

The upgrades from schemas 3 through 5 change only the format marker. Session profiles,
desired configurations, and operation receipts retain their original bytes.

Remove the historical import when the minimum supported Store format reaches
schema 3. Keep the app_schema format check while older binaries can open the same
Store path. Archive disposal requires a separate retention decision.
*/
package applicationv3
