# Using the address allocator on its own

For the complete service, follow [the deployment guide](operations.md). This page covers the Go library and the inventory commands.

## 1. Build and install

Run [the test suite](../README.md#try-it-locally) first. From the project root, build both executables. Transfer only `loomkeys` and a verified installation of `age` to a trusted offline machine. Keep `loom` on the operator host.

```sh
go build -trimpath -o loomkeys ./cmd/loomkeys
go build -trimpath -o loom ./cmd/loom
```

To add the library, run this command from your Go module.

```sh
go get github.com/teotells/AddrLoom-wallet-engine@main
```

Import `"github.com/teotells/AddrLoom-wallet-engine"` as `addrloom` and `"github.com/jackc/pgx/v5/pgxpool"`, then run `go mod tidy`. Supply a `*pgxpool.Pool` connected to the primary database. Run `go doc github.com/teotells/AddrLoom-wallet-engine` for the API.

Use a dedicated database and a migration role. Configure `PGHOST`, `PGDATABASE`, `PGUSER` and protected `PGPASSFILE` on the operator machine. Use a private socket or `PGSSLMODE=verify-full` with a trusted root certificate for TCP. Check the target before applying the initial migration once.

```sh
psql -X -c '\conninfo'
psql -X -1 -v ON_ERROR_STOP=1 -f schema.sql
```

The same migration is embedded in `addrloom.Schema`. Pick one installation method. Use [separate database roles](../SECURITY.md) for normal operation.

## 2. Prepare a batch offline

Choose a unique, permanent pool ID for each environment, network, token and tenant. Never reuse an address, including across databases. Examples use `shop-test`. The ID is case-sensitive and covered by the proof.

On a secure recovery machine create an age identity once, store it separately and send only its public recipient to the offline generator. Use protected storage outside this checkout. The following commands assume the binaries are on `PATH`.

```sh
umask 077
age-keygen -o recovery.identity
age-keygen -y recovery.identity > recipient.txt
```

On the generator, verify the recipient independently. Each batch needs a new directory. The command accepts 1 through 10,000 keys and prints the public list digest to stderr.

```sh
loomkeys generate shop-test 20 "$(cat recipient.txt)" batch-01
```

The output contains `keys.age` (encrypted private keys in list order) and `public.list` (addresses and ownership proofs). Never send the encrypted keys or identity to the allocator. On the recovery machine, verify the backup **before importing**. Compare the digest against the one on the generator.

```sh
set -euo pipefail
umask 077
age -d -i recovery.identity batch-01/keys.age | loomkeys prove shop-test > recovered.list
cmp batch-01/public.list recovered.list
```

If a command fails, reject the batch. Keep a second protected backup and test restoration. Loss of the identity or encrypted archive can make the funds inaccessible.

### Bring your own keys

Use only unused, independently controlled secp256k1 keys. Feed one 64-digit hexadecimal scalar per line to `loomkeys prove` through a private pipe, without `0x`, whitespace or seed phrases. For an existing age-encrypted input file use

```sh
set -euo pipefail
umask 077
age -d -i recovery.identity existing.age | loomkeys prove shop-test > public.list
```

Reject output if either pipeline stage fails. Compare the address count and addresses with the external signer. Do not export non-exportable hardware keys. An external signer can produce each line as `address SPACE compactSignatureHex LF`. The signature is a recoverable secp256k1 ECDSA signature over the single SHA-256 digest of UTF-8 `addrloom/v1/tron/POOL/ADDRESS` with exact substitutions and no newline. Use the compressed-key compact format with one recovery byte (31 to 34), followed by 32-byte R and S, in big-endian order. The proof demonstrates access at signing time. It does not attest to current custody.

## 3. Import on the operator host

Transfer `public.list` over an authenticated channel. Obtain `PIN` separately from the verified offline SHA-256 output, using only the 64 lowercase hex characters. Computing the trusted value from the incoming file would defeat substitution detection.

```sh
loom import shop-test public.list "$PIN"
loom stats shop-test
```

A new pool starts paused. Subsequent imports append free addresses and retain all prior states. Importing the same list is safe. Adding inventory to a running pool makes it available immediately. Pause first for a staged rollout.

## 4. Configure read-only RPC

Set `LOOM_NETWORK_FILE` to the path of a protected JSON file outside the repository. Replace every placeholder. Both endpoints must be HTTPS, on different hosts and independently operated. Use base URLs without the `/wallet` suffix. Provider header values are arrays of strings. Keep credentials out of URLs, shell history and logs.

```json
{
  "Pool": "shop-test",
  "Genesis": "<trusted lowercase block ID at height zero>",
  "Token": "<TRC-20 contract in Base58Check>",
  "Caller": "<activated public address for read-only calls>",
  "Nodes": [
    {"URL": "https://first.invalid", "Headers": {}},
    {"URL": "https://second.invalid", "Headers": {}}
  ]
}
```

Pin the genesis ID and token contract out of band. Check that the selected token implements standard `balanceOf(address)`. Never change a pool to a different network or token. The host owns the configuration and access policy. Both nodes must support `/wallet/getblockbynum`, `/wallet/getnowblock`, `/walletsolidity/getnowblock`, `/walletsolidity/getaccount` and `/walletsolidity/triggerconstantcontract`.

The inspector checks the chain, requires an empty account object and an all-zero 32-byte token balance, and repeats a moving finalized snapshot once. Both finalized tips and produced tips must agree or be adjacent with matching parent IDs. The newest produced tip sets the lower bound for receipts. The database refuses a regressing height or a different hash at the same height. A checkpoint may still be reorganized. Verify the canonical branch when processing receipts.

Reference material includes [TRON address derivation](https://developers.tron.network/docs/account), [finalized account state](https://developers.tron.network/reference/walletsolidity-getaccount) and [produced blocks](https://developers.tron.network/reference/wallet-getnowblock).

## 5. Assign, retry and rotate

After verifying the backup, configuration, watchers and signing access, enable issuance for your test pool. Use opaque IDs of 1 to 96 ASCII characters starting with a letter or digit, then letters, digits, dot, underscore or hyphen. Reserve `open-` request IDs for `GetOrCreate`.

```sh
loom resume shop-test
loom issue shop-test client-7 request-1 operator-2 onboarding
loom current shop-test client-7
loom rotate shop-test client-7 request-2 operator-2 renewal "$EXPECTED"
loom stats shop-test
```

Set `EXPECTED` to the address returned before rotation. Append an optional free address as the final argument to either write command to select it explicitly. Otherwise allocation follows import order. Restrict explicit selection, rotations and pool controls to authenticated operators. The CLI trusts the database role. It does not authenticate the actor string.

An identical request ID and payload replay the original successful assignment. A later rotation can make `Current` false on that result. Always use `Current` or `GetOrCreate` for the customer screen. Node calls run outside transactions with a 15-second timeout. The allocator rechecks the candidate and pool under lock before assignment. Apply a caller deadline and rate limit. A slow or unusable first address blocks automatic selection. Investigate before placing a free address on permanent hold with `loom hold shop-test "$ADDRESS"`.

| Result | Handling |
| --- | --- |
| `ErrInput` or `ErrProof` | Correct the input or check the signer, pool and trusted digest. |
| `ErrPaused` | Stop displaying payment instructions. |
| `ErrUnknown` | Check the pool and owner. Keep unmatched receipts for review. |
| `ErrEmpty` | Replenish the pool or check the requested address. |
| `ErrConflict` | Check the request ID and payload. Never overwrite the original result. |
| `ErrStale` | Fetch the current binding and reconsider the operator action. |
| `ErrUnsafe` | Inspect node health, network, time, account and balance. Keep checks enabled. |
| `ErrBoundary` | Hold the receipt for investigation. |
| Transport or commit failure | Outcome may be unknown. Retry with exactly the original ID and payload. |

## 6. Observe incoming transfers

Watch both `current` and `former` addresses for the lifetime of the service. Start watching before enabling display, or backfill from each recorded checkpoint. Verify a successful finalized token transfer for the configured network, contract, recipient, amount and event index. Feed the block timestamp and height from that verified event to `Resolve`.

```go
binding, err := addrloom.Resolve(ctx, db, pool, recipient, blockHeight, blockTime, canonicalID)
if err != nil {
    return err
}
// binding.Owner is the historical owner, even if binding.Current is false.
```

`canonicalID(ctx context.Context, height int64) (string, error)` must look up the block ID on the same finalized branch as the event. Never return the stored hash unconditionally. The event must be strictly later than both the recorded height and issuance timestamp. Preserve uncertain events for review. Resolution does not change balances. Deduplicate events with a unique network, transaction ID and log index in the same transaction as your own accounting. Handle pauses, compliance and finality in the host.

To reconcile history, query `addrloom.slots` by `pool` and `owner_id`. Follow `previous` from the current row. It points to the exact predecessor even if wall clocks move. Never recycle former addresses. Read [recovery procedures](../SECURITY.md) before restoring a database.
