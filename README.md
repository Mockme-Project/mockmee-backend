# Mockmee Backend

Mockmee turns a completed ZEC/USD market call into a signed receipt. The Go API fetches hourly CoinGecko samples, creates a shielded Zcash testnet invoice, tracks confirmation depth through a private Zallet wallet, and signs the resulting receipt. PostgreSQL stores price previews, payment state, and receipts.

The checkout charges **0.02 TAZ**. A fresh Orchard-only testnet address is assigned to every order. An order is ready after the configured number of on-chain confirmations, which defaults to three.

The repository is maintained by [Al-User12](https://github.com/Al-User12).

## Requirements

- Go 1.24 or later and PostgreSQL 16
- A CoinGecko Demo key for the historical ZEC/USD endpoint
- A synced Zallet testnet wallet with a dedicated Unified Account and an authenticated private RPC endpoint

Zallet's Zebra backend runs on Linux with an indexer-enabled Zebra node on the same host. From a workstation, forward the wallet's loopback RPC port over SSH. Keep the wallet and its mnemonic on the Linux host. [Zallet setup](https://zcash.github.io/zallet/guide/setup.html) · [Zallet platform support](https://zcash.github.io/zallet/guide/platform-support.html) · [CoinGecko Demo authentication](https://docs.coingecko.com/demo/reference/authentication)

## Set up and run

1. Create a PostgreSQL database and give the application role permission to create tables in its schema. Use the same database and wallet account on restart so assigned diversifiers remain reserved.
2. Copy `.env.example` to `.env`. Fill in the database URL, CoinGecko credential, and private Zallet RPC details. Generate a signing seed with `openssl rand -hex 32` and keep it across restarts. Protect `.env` with `chmod 600 .env`.
3. If Zallet is on a separate host, run the tunnel in a dedicated terminal with `sh scripts/zallet-testnet-tunnel.sh wallet-host`. Replace `wallet-host` with your SSH alias or `user@host`.
4. Run the provider check, load the environment, and start the API.

```sh
python3 scripts/check-testnet.py
set -a
. ./.env
set +a
go run .
```

The service listens at `http://127.0.0.1:8080` by default. Run `python3 scripts/check-testnet.py --coingecko-only` to check the Demo key while Zallet is syncing. The preflight is read-only and creates no invoices.

## Deploy to Linux

The [systemd and Caddy templates](deploy/) support a staged deployment. Install the Go binary as `/opt/mockmee/bin/mockmee-api`, give the `mockmee` system user access to its PostgreSQL database, and put the database URL, signing seed, and `MOCKMEE_CHECKOUT_ENABLED=false` in the root-owned `/etc/mockmee/backend.env` with mode `0600`. Keep a protected backup of the deployment signing seed to preserve receipt verification across rebuilds.

Install Caddy as `/opt/mockmee/bin/caddy`, copy `deploy/Caddyfile` to `/etc/mockmee/Caddyfile`, and set `MOCKMEE_PUBLIC_IP` in `/etc/mockmee/edge.env`. Allow inbound TCP 80 and 443 for HTTPS and certificate issuance. Install and enable the API and edge units from `deploy/`. Go, PostgreSQL, and the wallet RPC can stay on loopback or use local sockets. Caddy serves `/v1/*` over HTTPS. Check `/v1/health` and `/v1/signing-key` against the public origin before connecting the frontend.

For the existing Vercel project, set `MOCKMEE_API_ORIGIN` in the Production environment to the HTTPS backend origin with no path, then redeploy. Check `/api/mockmee/v1/health` on the frontend domain. Keep CoinGecko and Zallet credentials on the backend host.

The Zebra and Zallet templates target a shared Linux host. Build an [indexer-enabled Zebra](https://zebra.zfnd.org/user/indexers.html) that matches the [Zallet state format](https://zcash.github.io/zallet/guide/setup.html). Install `zebrad`, `zallet`, and its `zallet-zebra` companion in `/opt/mockmee/bin`. Create the `mockmee-chain` system account, install the testnet TOML files under `/etc/mockmee`, and install the chain units. Start Zebra and let it sync. Initialize and back up the testnet wallet, configure the authenticated loopback RPC, and start Zallet. Run the provider preflight with the backend environment, then set `MOCKMEE_CHECKOUT_ENABLED=true` and restart the API when both CoinGecko and Zallet pass.

Install the Rust CLI using the [Mockmee SDK instructions](https://github.com/Al-User12/mockmee-sdk). Cargo builds the Rust packages as dependencies of that CLI.

## API overview

| Route | Use |
| --- | --- |
| `GET /v1/health` | Service, testnet, pricing configuration, and checkout state |
| `GET /v1/signing-key` | Issuer Ed25519 public key and key ID |
| `POST /v1/reads` | Validate a completed call and capture an hourly price snapshot |
| `POST /v1/orders` | Create or resume the testnet invoice for a preview |
| `GET /v1/orders/{id}` | Read the invoice, confirmed amount, and status |
| `GET /v1/receipts/{id}` | Download the order's signed receipt JSON |
| `POST /v1/verify` | Verify a signed receipt file with the configured issuer key |

Order endpoints use `Authorization: Bearer <token>`, with a client-generated random 32-byte value encoded in hex. The frontend uses one token per order. Only the token hash is stored in PostgreSQL. The signed export contains the call, price samples, and result, without the payment address or bearer credential. The signature attests to Mockmee's receipt data. The wallet supplies payment confirmations.

## Tests

```sh
go test ./...
go vet ./...
```

Set `MOCKMEE_TEST_DATABASE_URL` to a development PostgreSQL connection and rerun `go test -v ./...` for the integration test. It uses an isolated schema and fixture providers to exercise checkout, underpayment, confirmation depth, authenticated receipt retrieval, and tamper rejection. The keyless public CoinGecko ZEC/USD data path has also been checked independently. Completing the live payment test requires an initialized Zallet testnet host and working provider credentials.

## Related repositories

- [Mockmee Frontend](https://github.com/Al-User12/mockmee-frontend)
- [Mockmee Packages](https://github.com/Al-User12/mockmee-packages)
- [Mockmee SDK](https://github.com/Al-User12/mockmee-sdk)

This is a testnet prototype. Overpay inference, automatic refunds, and on-chain receipt anchoring are planned milestones.
