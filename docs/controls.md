# Deployment and acceptance controls

The repository includes local fixtures. Site-specific capacity, recovery targets and network acceptance must be established on the selected deployment. Never commit credentials, private keys, signed payments or customer evidence.

## Upgrade from 1f39419

Stop ingress, signer and writers. Pause the pool. Rehearse on an isolated restore first. Save a matching backup and read-only inventory of pending signatures. As the migration owner run once:

```sh
psql -X -1 -v ON_ERROR_STOP=1 -f engine/coverage.sql -f engine/grants.sql
```

For earlier releases follow [the migration order](operations.md#upgrade-and-rollback). Compare operation fields, moves, attempts and expiry records before resuming. Verify the origin backfill against the historical key register. Inventory takes precedence over current and former treasury. These categories require exclusive control and no reuse of previously external addresses. Any ambiguity requires a paused manual investigation. Update daemon and signer together. The signer now requires an independently approved genesis in addition to the txid.

## Choosing an asset source

Set exactly one mode after verifying the provider contract.

* For direct TRON nodes set `MonotonicFinalized` to true only when every solidity call on a given endpoint reads the same monotonically advancing backend. Disable caches and load balancing across replicas. Both providers must return the database cursor height and hash before and after the entire pass. Any advancement during the pass causes a failed comparison. A large inventory may never fit between blocks. Leave this option false for unverified providers.
* For pinned historical reads set `SnapshotPath` to `/addrloom/v1/snapshot`. Both HTTPS providers must implement this additional interface. An adapter must read balances **and** permissions at the specified finalized block, verify the canonical hash and fail if historical state is unavailable. Echoing a block ID over live data violates the contract. Verify this by comparing historical reads across an independently known balance and permission change. Never fall back to latest state.

POST requests carry `Genesis`, `Token`, `Height`, `Hash` and an ordered `Addresses` array of at most 64 Base58 addresses. Replies echo the first four fields and contain `Accounts` in the same order. Each entry contains `Address`, a 64-digit lowercase hex `Balance` and the visible TRON `Account` object including permissions, or an empty object for a genuinely unactivated address. Both sources must agree. Each pass uses at most eight concurrent batches. Confirm provider independence, TLS, per-source quotas, freshness and genesis separately. With neither mode selected, coverage stays unknown.

The database reads liabilities, cursor and inventory in one snapshot. A transactionally updated counter detects ledger changes during the pass. The daemon checks it again under the writer lock before publication. Empty chain advancement after a pinned read need not discard that report. Relevant receipts or changes to custody invalidate it. Operator commands must run with writers stopped. See [coverage states](operations.md#monitoring-and-asset-coverage).

## Measurements and capacity decisions

These are disposable PostgreSQL 17 results with two simulated providers, 100 ms delay per request and 20 samples per size. The full-pass test includes PostgreSQL inventory, state publication and permission checks. The first three measurements isolate the RPC phase. With 20 samples p99 is the slowest observed run.

| Scope | Inventory addresses | Calls per pass | p95 ms | p99 ms |
| --- | ---: | ---: | ---: | ---: |
| Batch RPC | 32 | 6 | 628 | 629 |
| Batch RPC | 512 | 22 | 824 | 826 |
| Batch RPC | 2048 | 70 | 1436 | 1441 |
| Full batch pass | 1024 current and 1024 former | 70 | 1460 | 1464 |

Reproduce with `LOOM_TIMING=1 go test -count=1 -run '^TestSnapshotTiming$' -v ./engine` and `LOOM_TIMING=1 bash scripts/verify.sh`. A separate test checks HTTP 429 and a wrong block hash. Both leave authorization unknown. Direct mode performs four calls per address plus six shared checks. The batch figures only apply to the simulated adapter.

The one-Hot fixture queues 20 withdrawals. Three idle polls while the first signature is outstanding leave 19 waiting. One local run measured 46 ms p95 and 48 ms p99 from preparation through matched synthetic receipt, including 11 ms p95 and 13 ms p99 for the actual signer subprocess. This excludes real finality, human approval, scheduler sleeps and the separate coverage pass between payments. Keep the unique in-flight constraint. Measure from enqueue to final scan on testnet, including timeouts and a missed signing window. Compare sustained confirmed withdrawals per hour and p99 queue age with written product targets. Until those targets and real measurements exist, no production throughput limit is certified.

For capacity sign-off, the service owner records current and former counts, growth horizon, provider quotas, peak burst, acceptable queue age and required withdrawals/hour. Test that inventory plus projected growth, including 429 responses. Use 180 seconds as an initial warning within the 240-second pass deadline. Track the proportion of time a valid permit is available. If one Hot misses the measured target, allocate a durable source per operation, reserve per-source liquidity transactionally and maintain one in-flight payment per source. Never switch source on an ambiguous payment.

## Monitoring

Every 30 seconds, have the private monitoring agent read status with a protected curl configuration containing the Ops bearer header. Use a distinct protected host and allowlist only GET /v1/status at the proxy. Use exit status and stderr as the alert input. Check transport errors as well.

```sh
set -o pipefail
curl --fail --silent --show-error --max-time 10 --config /run/secrets/status.curl https://wallet.internal/v1/status |
  QUEUE_SECONDS=300 UNSWEPT_UNITS=0 python3 scripts/alerts.py
```

The example thresholds are starting points. Adjust to the signed queue SLO and treasury policy. Route repeated warnings and immediately page for deficit, unknown sends, loss of control and unexplained outflows. A short unknown interval is expected during collection. Retain the last successful report and alert on persistent unknown, failure, stale or prolonged collection. A green /ready does not clear operation-level failures.

| Owner | Signal | Immediate action |
| --- | --- | --- |
| Payments | queue_age, work_errors, unknown_broadcasts | Inspect loom.work_results, signed txid, loom.broadcasts and both receipts. Hold reserve until finality or verified expiry. |
| Treasury | failed_sweeps, unswept | Verify permissions, resources and liquidity. Reconcile failure before retrying the original sweep. |
| Platform | scan, rpc, work, paused, invalid_status, reconciliation_duration | Verify cursor age, safe logs, rate limits, credentials and clock. Stop ingress on persistent failure and compare both providers. |
| Finance | coverage, reconciliation | Suspend signing. Compare controlled assets and all claims at the report height, document any gap and require fresh coverage. |
| Custody | quarantined, former_treasury, unmatched_outflows | Freeze affected paths, rotate intake, audit the offline key register and investigate every txid. |
| Compliance | oversize | Preserve exact uint256 and ownership evidence, hold funds until independent disposition. |

## Independent authorization and signing

A payments approver retrieves the original customer instruction, independent screening evidence and approved limits from a system outside loomd. Treasury separately approves internal movements. Verify chain genesis, contract, block, source, destination, amount, fee limit, ID and timestamps. Rebuild the digest independently. Record case ID, approved genesis, digest, plan fields, expiry, approver, time and one-use status in a signed offline register. Deliver that authorization to a different key custodian over an authenticated channel independent of the plan download. Never source both CLI arguments from the wallet API.

The key custodian checks the register signature, ownership and unused status. Compare all fields again before running [loomsign](operations.md#offline-signing). Reject stale instructions and allow a safety margin for transfer and broadcast within the ten-minute lifetime. Preserve signature delivery evidence and mark the authorization consumed. Every renewal needs a fresh decision. Stop automated plan retrieval on a discrepancy. Keep encrypted key backups in separate sites, split recovery access across custodians and rehearse isolated restore with `loomkeys prove` against the pinned inventory. No private material enters the online evidence store.

## Returns and exceptional cases

Use a unique case per receipt and retain its txid, log index, height, address history, independent approval and verified settlement. Maintain a separate case register for unsupported outcomes, with remaining amount, linked payments and two signatures. Keep unresolved value in coverage. Never remove a liability by editing the ledger. A manual disposition outside record-return stays conservatively outstanding in the engine until a reviewed migration supports it.

| Case | Accountable owner and procedure |
| --- | --- |
| Partial refund | Finance verifies gross amount, prior settled portions and remaining cap. Reconcile each independently approved portion against both providers and the case register. |
| Alternate beneficiary | Compliance verifies identity, signed change request and destination ownership through a second channel. Treasury requires fresh screening and dual authorization. |
| Exchange or contract | Compliance obtains authenticated recovery instructions, destination and memo requirements. Hold indefinitely if the receiving system cannot accept a safe return. |
| Legacy receipt without deposit_blocks | Chain operations recovers both archived receipts and the assignment boundary. Finance validates chronological order before approving any manual settlement. |
| Oversized | Finance uses exact decimal units from loom.oversize. No truncation or arbitrary splitting. Only an observed exact approved reversal can use record-return. |
| Quarantined funds | Custody rotates presentation, revokes signing and investigates permissions and recoverability. Never count the compromised key as controlled. Record losses and replace any shortfall before reopening. |
| Previous treasury | Treasury checks FormerTreasury and independent address watchers after rotation, investigates nonzero balances and archives approved recovery txids. Retired balances stay outside usable assets. |

## Target-site rehearsal and evidence

Use private ingress with client authentication, TLS verification, rate limits and /ready routing. Keep /health for liveness. Separate migration, inventory and loom_app credentials, use verify-full for database TLS and store secrets outside the checkout. Define per-provider quotas, database connection limits, encrypted backup cadence, WAL retention, offsite recovery and a tested emergency signer cutoff. The service owner must approve RPO and RTO before release.

1. Disable ingress, automated approvals and signing. Stop writers and record UTC, anchor, cursor, identities, pending attempts and independent authorizations. Take a consistent backup and run `bash scripts/restore-fingerprint.sh` against the quiescent source. Secure the resulting manifest separately.
2. Restore onto an isolated system without broadcast access. Run the same script before schema changes and compare every digest with the backup-time manifest. Rehearse the upgrade and preserve before/after balances, moves, receipts, pending plans and signatures. The script covers financial state and inventory, excluding transient health and worker telemetry.
3. Reconcile post-backup changes from retained WAL, independent decisions, signer records, provider receipts and assignment history. Quarantine free inventory before reissue. Measure unavailable time and any unaccounted interval. Stop on any unmatched operation. Require sign-off from finance, custody and platform before enabling traffic.
4. For each [testnet scenario](operations.md#test-network-acceptance), keep a private evidence bundle containing commit, timestamps, both provider identities, genesis, token, test addresses, txids, block heights and hashes, ordered receipts from both nodes, review evidence, before/after ledger and asset report. Include former-address deposit, rejected screening, failed sweep and retry, failed withdrawal release, dropped response and restart, expiry and renewal, exact return, treasury change and restore. Verify a single credit and identical signed bytes on replay. Record expected and observed outcomes and reviewers. Keep funding and keys test-only.

## CI enforcement and updates

The verify workflow runs on pushes, pull requests, manual runs and Mondays at 03:17 UTC. It includes govulncheck, the populated upgrade, daemon shutdown/restart, TronWeb vectors and Compose restart. To enforce it, a repository administrator with ruleset write access can apply the reviewed payload once with `gh api -X POST repos/teotells/AddrLoom-wallet-engine/rulesets --input scripts/require-verify.json`. Inspect existing rules first, then verify the effective main rules include the GitHub Actions verify check.

Platform reviews PostgreSQL, age, Go builder, base images, GitHub actions, govulncheck and TronWeb releases and security notices weekly and on emergency disclosure. Record versions and image digests, assess changes, test each update in isolation, rerun verify and restore rehearsal, then stage rollout with a rollback snapshot. Go scanning alone does not cover these dependencies.
