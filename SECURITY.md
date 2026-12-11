# Security and recovery

## Trust boundaries

- Run `loomkeys` on a trusted offline host. Fix the binary search path, verify `age` and the recipient, disable shell tracing, and protect process memory, crash dumps and backups. Key material exists in RAM during generation. The tool does not guarantee memory erasure.
- Keep private keys, recovery identities, backups, inventory, database dumps and RPC configuration outside Git. Treat the public list and owner mappings as sensitive metadata. Never publish them.
- Use one pool per immutable network, token, tenant and environment. A pool name binds the offline proof. The operator must independently protect the configuration, digest and chain references. An attacker able to change both the list and its pin can substitute their own keys.
- Trust only your own backend for authentication, request IDs, operator permissions and audit. Opaque IDs must be stable and never reassigned. Avoid personal details in arguments or logs. Do not expose the database or CLI to end users.
- The built-in inspector targets fresh addresses. It rejects every activated account. A custom `Inspector` is trusted code and must verify chain identity, current control, supported permissions, empty token balance and a fresh consistent checkpoint. Never deploy a test inspector. Monitor custody after issuance. Recheck it before presenting an existing address.
- Keep database time synchronized. Stop issuance on uncertain node state, lost keys, invalid backups or a suspected compromise. In live mode the worker broadcasts signed payments. Protect the offline signer and require independent transaction approval. Anyone holding an API key can act across its entire pool.

## Database roles

Use a separate schema owner. After provisioning a restricted login named `loom_app`, a starting grant for the backend is [available in grants.sql](grants.sql).

An inventory operator also needs `INSERT` on the two tables, `UPDATE (paused)` on the pool and sequence usage. Use dedicated credentials. Do not grant the service DDL, ownership, trigger control, `TRUNCATE` or `DELETE`. The backend can still read all pools and change assignment state. Use isolated databases for mutually untrusted parties. The trigger protects transitions during normal operation. It cannot protect against a malicious database administrator.

## Restore without reissuing addresses

1. Stop all writers, displays and automatic credits. Restore to an isolated instance. Protect the current state and event history before any cutover.
2. Pause **every** pool. In the isolated instance import the full historical inventory from independently verified lists, including batches created after the backup. A batch that is absent from both sources is unresolved. Keep its addresses out of circulation.
3. Run `loom quarantine-free POOL` for each affected pool. This pauses it and permanently marks all apparently free entries as held. An address shown after the backup may still look unused. There is no unhold operation.
4. Reconcile all assignments and rotations with an independent durable journal, custody inventory and finalized chain history. Backfill observations from before the backup. An older copy may incorrectly show a former address as current. Held or uncertain receipts require manual review. `Resolve` remains available while paused.
5. Verify signing access offline, verify watchers and balances independently, import a freshly generated batch, then resume only after reconciliation. If history cannot be proven, keep the old pool paused and provision a new pool with fresh keys. Never restore by erasing assignments or resetting sequence numbers.

Run `scripts/verify.sh` for a local restore rehearsal. It tests a consistent dump, not the completeness of your own disaster recovery records.

## Recover the ledger

Stop the API, worker and any external signer before restoring. A pool pause stops new financial changes, but reads and already authorized external actions can still occur. Restore both schemas from one consistent snapshot. Verify the block cursor, ledger totals and transaction IDs against independent records. Restore missing decisions and submissions only after reconciliation. Never reuse an earlier snapshot to send a second payment. The sandbox database is for disposable data only.

## Reporting

Send a minimal, redacted reproduction to the maintainer privately. Never post credentials, actual addresses, customer data or unredacted logs in a public issue.
