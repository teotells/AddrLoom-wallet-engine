# AddrLoom

AddrLoom is a self-hosted wallet service for a single TRC-20 token on TRON. Your backend asks for a customer's deposit address, reads the balance and requests withdrawals over HTTP. PostgreSQL holds the address history, transaction log and accounting entries. Signing keys stay off the API server.

[Инструкция на русском](docs/ru.md) | [HTTP API](docs/api.md) | [Run a node-connected service](docs/operations.md) | [Key management](docs/guide.md) | [Security](SECURITY.md)

## Try it locally

You need Docker Compose and Python 3. The sandbox creates its own database and credentials. It runs without a blockchain account or provider subscription.

```sh
git clone https://github.com/teotells/AddrLoom-wallet-engine.git
cd AddrLoom-wallet-engine
docker compose up --build -d
python3 scripts/demo.py
```

The script deposits 1,000 test units, approves the same deposit twice and checks that the customer receives 998 units once. It then rejects one withdrawal, completes another for 200 units plus a fee of 3, and checks that the balance is **795**. Moving funds between treasury accounts leaves that balance unchanged.

> Never send tokens to a demo address. The sandbox discards the private keys and simulates settlement.

To try a request yourself, read the application credential from the running container. The API listens on loopback. Set `LOOM_PORT` before starting Compose to change the port.

```sh
APP=$(docker compose exec -T api /bin/loomd app-key)
BASE="http://127.0.0.1:${LOOM_PORT:-18083}"
curl -fsS -X PUT -H "Authorization: Bearer $APP" "$BASE/v1/wallets/customer-42"
curl -fsS -H "Authorization: Bearer $APP" "$BASE/v1/wallets/customer-42"
```

Repeat the PUT to get the same address. Run `docker compose down` to stop the sandbox and keep its volumes.

## How a payment moves

| Step | What the service records |
| --- | --- |
| Assign | A signed inventory entry becomes the customer's current address. A replacement keeps the old address tied to that customer. |
| Detect | Two nodes must agree on finalized blocks and receipts. The transaction ID and log index identify each transfer. |
| Review | A manual decision or an external screening service approves or rejects the payment. An unavailable provider leaves it pending. |
| Credit | Approval posts the net deposit and fee in one transaction. A separate sweep moves the gross amount to the hot wallet. |
| Withdraw | A request reserves the amount and fee. A rejected request releases both. A successful transfer settles only after a matching receipt. |

[Read the migration and provider requirements](docs/controls.md) before upgrading. The offline signer requires both an independent transaction ID and genesis ID. The signer rebuilds the transfer from its fields. If the node times out, the worker can resend the same signed bytes. A new transfer requires reconciliation after expiry.

## Choose a starting point

- **Run the service.** Follow the [deployment guide](docs/operations.md) for node configuration, fee settings, signing and recovery. The supplied Compose file runs the demo only.
- **Use just the address allocator.** Run `go get github.com/teotells/AddrLoom-wallet-engine@main` and follow the [Go guide](docs/guide.md). The root package works independently of the HTTP service.
- **Run the tests.** Use `./scripts/verify.sh` with Go 1.27.5 or later, a C compiler, Bash, Python 3, sha256sum, PostgreSQL 17 or 18 server tools, and [age](https://age-encryption.org/). The script creates temporary databases and uses synthetic node responses.

The connected path has been exercised against simulated RPC, screening and resource providers. Test your own providers, contracts and signing process on a test network before handling funds. See the [release checklist](docs/operations.md#before-accepting-funds).

[MIT license](LICENSE)
