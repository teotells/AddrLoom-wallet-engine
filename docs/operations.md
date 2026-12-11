# Connecting AddrLoom to TRON

Use a test network first. The default Compose stack is disposable. Its addresses have no recoverable keys and its database role owns the schema. Keep it separate from any connected deployment.

## Install

Build the service and operator tools from the same revision. Keep the signer and private material on an isolated machine.

```sh
go build -trimpath -o loomd ./cmd/loomd
go build -trimpath -o loom ./cmd/loom
go build -trimpath -o loomkeys ./cmd/loomkeys
go build -trimpath -o loomsign ./cmd/loomsign
```

Use one database per environment, network, token and tenant. Create a restricted login called `loom_app` and separate migration and inventory roles. As the migration owner, run the following once on an empty database. Check `\conninfo` first. Skip the first two files if you already installed the allocator and grants.

```sh
psql -X -c '\conninfo'
psql -X -1 -v ON_ERROR_STOP=1 -f schema.sql -f grants.sql -f engine/schema.sql -f engine/grants.sql
```

[Prepare and import inventory](guide.md#2-prepare-a-batch-offline) with the operator role. Leave the pool paused during setup. Use dedicated hot and cold accounts outside the inventory. Verify independent backups, control of the keys and the ability to activate accounts. The service assumes single-key custody. It does not activate accounts, manage multisig or buy TRX.

## Configure the service

Read `LOOM_CONFIG` from a protected file path. Set file permissions to `0600` and keep it outside the checkout. The following example illustrates the format. Replace the placeholders and choose your own fees. Generate two independent 32-byte random credentials, each encoded as 64 lowercase hex characters. Keep one in the calling backend and one in the operator service.

```json
{
  "Mode": "observe",
  "AppKey": "<application credential>",
  "OpsKey": "<operator credential>",
  "Network": {
    "Pool": "shop-test",
    "Genesis": "<trusted lowercase genesis block ID>",
    "Token": "<TRC-20 token address>",
    "Caller": "<activated public address>",
    "Nodes": [
      {"URL": "https://first.invalid", "Headers": {}},
      {"URL": "https://second.invalid", "Headers": {}}
    ]
  },
  "Hot": "<hot address>",
  "Cold": "<cold address>",
  "Anchor": {
    "Height": 1,
    "Hash": "<trusted finalized checkpoint ID>",
    "Time": "<UTC timestamp in RFC 3339>"
  },
  "Minimum": 10,
  "DepositFee": 2,
  "WithdrawalFee": 3,
  "MaxWithdrawal": 50000,
  "Energy": 100000,
  "Bandwidth": 500,
  "FeeLimit": 10000000
}
```

The first four monetary settings use integer token base units. `Minimum` must exceed `DepositFee`. The withdrawal amount excludes the fee. Check token decimals yourself. `FeeLimit` uses SUN and caps the smart-contract execution budget. Resource thresholds are minimum checks per transfer. They do not predict actual execution cost.

Pick a recent independently verified finalized anchor at or before the earliest assignment height. Scanning starts at the next block. The example height is a placeholder. An anchor after issuance leaves earlier receipts unproven. Both providers must return the same ordered receipts for each finalized block. A mismatch stops the cursor. An assignment also requires the recorded block hash and strict time and height boundaries for credit.

`observe` indexes receipts and permits address operations without financial approval or broadcast. `live` enables the financial routes, including broadcast after signature. Use `live` with a separate test network and test-only keys for a full rehearsal. The mode, pool, network, contract, hot and cold accounts and anchor identity are pinned in PostgreSQL. Switching mode in place is intentionally rejected. Never point a demo at a connected database.

Start one worker instance per database using `PGHOST`, `PGDATABASE`, `PGUSER=loom_app` and a protected `PGPASSFILE`. Require `PGSSLMODE=verify-full` for TCP. Set `LOOM_CONFIG` to the absolute path and start `./loomd`. It binds to loopback on port 8080 by default. Terminate TLS on a trusted private proxy, restrict source addresses, rate-limit requests and strip authorization headers from logs. Use `loom resume shop-test` with operator credentials when ready.

## Screening and resources

By default, the operator records a screening decision with an evidence reference. For automatic checks, set `RiskURL` and `RiskKey`. The worker POSTs the [operation](api.md) as JSON to your HTTPS adapter. The credential goes in the Bearer header and `Idempotency-Key` equals the operation ID. A successful response must echo that ID with `Decision` set to `approve` or `reject` plus an opaque `Evidence` ID. Use `review` while a case is open. Timeouts and invalid responses keep the funds pending. Manual approval is disabled when the adapter is configured. The adapter owns the screening rules and must protect customer metadata.

Approved deposits create a sweep to the hot account. Withdrawals originate there. An operator can send excess funds to the configured cold account or request a refill in the opposite direction. These movements never debit customer balances. Reconcile treasury balances and liabilities separately.

The worker checks source permissions, token balance, Energy and Bandwidth on both nodes. If necessary, configure `ResourceURL` and `ResourceKey` for an HTTPS delegation adapter. It receives `ID`, `Source`, `Energy` and `Bandwidth` with the same header conventions. It must return the same `ID`, cap spending and deduplicate requests by ID. The worker checks actual resources again before signing and broadcast. Without an adapter, provision resources independently. An unactivated source needs activation before these checks can pass.

## Offline signing

1. Poll events for `signing`. Download `GET /v1/operations/{id}/plan` with the ops key. Retrieve the operation with the app key.
2. Independently verify the source, recipient, amount, fee limit, contract and reference block against the approved instruction. Confirm network identity separately. The genesis field is metadata and does not form part of the TRON transaction. Independently reconstruct the transaction ID. Never trust a digest supplied alongside an unverified plan.
3. On the offline machine feed the appropriate encrypted key batch to the signer. Each plan expires ten minutes after creation. Reject output if any pipeline stage fails.

```sh
set -euo pipefail
umask 077
age -d -i recovery.identity keys.age | loomsign plan.json "$APPROVED_TXID" > signature.json
```

4. Transfer only the signature response through a protected channel. POST it to `/v1/operations/{id}/signature`. A valid signature enables a real broadcast in `live`. Poll until the finalized receipt matches. The signer supports the default owner permission and standard TRC-20 `transfer(address,uint256)`. Tokens with transfer taxes or multiple transfer logs need a different receipt policy.

## Before accepting funds

- Verify the anchor, contract, token decimals, node history, time synchronization, signer and backup restoration. Rehearse a deposit, a late transfer to a former address, an AML rejection, a failed withdrawal and an interrupted broadcast on a test network.
- Monitor `GET /v1/status` for block lag, unexpected pending counts and low inventory. `/health` checks database access only. Alert on repeated worker errors. Keep independent records of external decisions and signatures.
- Check every customer's available and reserved balances against the ledger. The sum of `loom.balances.units` must equal zero. Separately reconcile actual assets, liabilities, uncredited receipts, fees and in-flight transfers. A balanced journal alone cannot prove solvency.
- Stop writers and signers before recovery. Read [the restore procedure](../SECURITY.md). After a timeout, look up the original transaction ID. Retry only the stored signed transaction. Never release a reservation based on a network timeout.
- A missed signing window or unresolved submission can block its source. Verify absence on the finalized chain independently. Only then call `renew` with the exact previous transaction ID and case reference. The scanned block time and database clock must both be over twelve minutes past plan creation. Renewal archives the old ID and keeps the original reserve. An unexpected late match halts indexing.

See also [TRON integration](https://developers.tron.network/docs/exchangewallet-integrate-with-the-tron-network), [resource reporting](https://developers.tron.network/reference/getaccountresource), [receipt format](https://developers.tron.network/reference/gettransactioninfobyblocknum), [transaction protocol](https://github.com/tronprotocol/protocol/blob/master/core/Tron.proto).
