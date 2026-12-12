# HTTP API

Use a trusted backend. Each service handles one pool and one asset. The app credential covers **all customers in the pool**. The calling backend must authenticate the user and choose the owner ID. Keep both credentials out of mobile apps and browser code.

Send `Authorization: Bearer <key>`. Use the app key for customer requests and the ops key for reviews, rotation and signing. The service returns `X-Wallet-Mode` and disables HTTP caching. Send JSON objects with `Content-Type: application/json`. Request bodies are limited to 8 KiB. Amounts and balances are decimal strings in the token's smallest unit. Fractions, zero transfers and negative transfers are invalid.

[OpenAPI specification](openapi.json) | [Runnable Python example](../scripts/demo.py)

## Open a wallet and simulate a deposit

Start the [local sandbox](../README.md#try-it-locally). Run these commands in the repository directory. Use a new customer and new idempotency keys when starting a separate example.

```sh
BASE="http://127.0.0.1:${LOOM_PORT:-18083}"
APP=$(docker compose exec -T api /bin/loomd app-key)
OPS=$(docker compose exec -T api /bin/loomd ops-key)
curl -fsS -X PUT -H "Authorization: Bearer $APP" "$BASE/v1/wallets/example"
curl -fsS "$BASE/v1/demo/deposits" -H "Authorization: Bearer $OPS" \
  -H 'Idempotency-Key: demo-in-1' -H 'Content-Type: application/json' \
  -d '{"Owner":"example","Amount":"1000"}'
```

Copy the returned `ID` into the shell variable `ID`. The next request records a manual screening decision. In a connected deployment, the evidence value must identify a real review in your case system.

```sh
curl -fsS "$BASE/v1/operations/$ID/review" -H "Authorization: Bearer $OPS" \
  -H 'Content-Type: application/json' -d '{"Decision":"approve","Evidence":"demo-case"}'
curl -fsS -H "Authorization: Bearer $APP" "$BASE/v1/wallets/example"
```

The result should contain `"Available":"998"` and `"Reserved":"0"`. A second identical approval leaves both values unchanged.

## Routes

| Method and path | Key | Purpose |
| --- | --- | --- |
| `GET /health` | None | Check the HTTP process and database connection. |
| `GET /ready` | None | Return 503 on pause, missing or failed worker checks, stale finalized blocks or inadequate asset coverage. |
| `GET /v1/status` | Ops | Read the last indexed block, pause status, remaining inventory and pending counts. |
| `PUT /v1/wallets/{owner}` | App | Get the current address or assign one. |
| `GET /v1/wallets/{owner}` | App | Read the current address and balances. |
| `POST /v1/wallets/{owner}/rotate` | Ops | Require `Expected`, `Actor` and `Reason`. Optional `Target` selects a free address. |
| `GET /v1/events?after=0` | App | Read up to 100 state changes in ascending sequence order. |
| `GET /v1/operations/{id}` | App | Read the operation, fees, state, evidence reference and transaction ID. |
| `POST /v1/demo/deposits` | Ops | Submit `Owner` and `Amount` in demo mode only. |
| `POST /v1/withdrawals` | App | Submit `Owner`, `Destination` and `Amount`. Funds are reserved before review. |
| `POST /v1/operations/{id}/review` | Ops | Choose `approve` or `reject` with `Evidence`. Disabled with an external screening provider. |
| `POST /v1/treasury` | Ops | Send `Kind` and `Amount`. Use `cold` for hot to cold, `refill` for cold to hot. |
| `GET /v1/operations/{id}/plan` | Ops | Read a live transfer awaiting a signature. |
| `POST /v1/operations/{id}/signature` | Ops | Supply a recoverable `Signature` as 65 bytes of hexadecimal R, S and recovery ID. |
| `POST /v1/operations/{id}/renew` | Ops | Supply the old transaction ID in `Expected` and an independent reconciliation reference in `Evidence`. |
| `POST /v1/operations/{id}/retry` | Ops | Live only. Retry a failed sweep using its previous txid in `Expected` and case ID in `Evidence`. Identical retries return 200. |

Include a single `Idempotency-Key` for deposit simulation, withdrawal, treasury and rotation. Use opaque IDs of 1 to 96 ASCII letters, digits, dots, underscores or hyphens, beginning with a letter or digit. Keys are unique per operation kind across a pool. A replay returns the same operation with its current state. Changed parameters return 409. Never generate a fresh key after a timeout.

## Polling and recovery

Persist the last processed `Seq` after handling each event. Use that decimal string as `after`. Gaps are normal. Fetch `GET /v1/operations/{id}` for details. Deduplicate by sequence if your consumer restarts. An operation's `TxID` can exist before broadcast. Only `confirmed` means the outgoing transfer settled.

| State | Meaning |
| --- | --- |
| `held` | Receipt failed a boundary, owner, internal source or minimum check. Investigate separately. |
| `review` | Waiting for screening. The customer cannot spend an unapproved deposit. |
| `credited` | Net deposit and fee posted. The sweep has its own ID and links back through `Reference`. |
| `rejected` | Deposit stays uncredited or the withdrawal reserve has been released. |
| `ready` | Approved for transfer. |
| `resources` | Waiting for source availability, token balance, account permissions, Energy or Bandwidth. |
| `signing` | A specific transaction is ready for the offline signer. |
| `submitted` | Signature persisted. Broadcast may be pending or its outcome unknown. |
| `confirmed` | A matching finalized transfer was found. Demo mode simulates this state. |
| `failed` | A finalized failed transaction released any withdrawal reserve. |

Invalid input returns 400. Missing or incorrect credentials return 401. A missing resource or disabled route returns 404. Conflict or insufficient funds returns 409. Back off on 429. On 503 inspect service status and retry the original request with the same key. While paused, wallet reads may return 404 and writes return 503. Keep the existing binding.

Wallet GET, PUT and current rotations recheck custody in connected modes. Suppress the address on any error. A permanent permission quarantine returns 409. Stop displaying cached addresses immediately.

Status includes `workers` keyed by scan, work and reconcile where applicable. Each entry has the last success time, current failure time and error code, and latest successful report. Alert on stale success, `quarantined`, unresolved `oversize`, `unmatched_outflows`, `failed_sweeps`, the total `unswept` base units and `oldest_pending_seconds`. Failed sweeps count toward age and unswept value. See [recovery](operations.md#recovery) for settlement and reconciliation limits.

`coverage` is the current permit state. In connected modes only `healthy` permits deposit credit, plan preparation and broadcast. `deficit`, `unknown` and `stale` block all three even when an older diagnostic report was healthy. `reconcile_started` is the start of the latest attempt. The demo bypasses coverage. Inspect `oldest_withdrawal_seconds`, `unknown_broadcasts` and `work_errors` independently of worker heartbeat. An idle poll cannot resolve a failed operation. See [monitoring and approval](controls.md).
