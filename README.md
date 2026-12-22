# MockMe Backend

The Go service behind [MockMe](https://github.com/Mockme-Project/mockmee-frontend), an entry in the CoinGecko Long Tail Bonus Bounty. It reads a price call from a post, scores it with CoinGecko history, and signs a receipt that anyone can check.

## Where CoinGecko is used

| Purpose | Endpoint | Code |
| --- | --- | --- |
| Score a call | `/coins/zcash/market_chart/range` | [`pricing.go`](pricing.go), [`compute.go`](compute.go) |
| Quote the checkout price in USD | `/simple/price` | [`pricing.go`](pricing.go) |

History is fetched in 30 day chunks and cached in PostgreSQL, so many checks need few API calls. A window with a gap longer than two hours is refused.

## What this repository covers

This code scores ZEC calls. Posts about other coins return `out_of_scope`.

The API at `api.mockmee.eaco1.xyz` runs a newer build that also scores other assets, including Solana tokens by mint address. That code is not in this repository yet. To see the Solana pricing rules in public code, read [mockmee-packages](https://github.com/Mockme-Project/mockmee-packages).

MockMe is a testnet prototype. Checkout and the onchain commitment use Zcash testnet.

## How a check works

1. `POST /v1/reads` takes an X link (or pasted text with a post time). The post time of a link comes from its snowflake ID. The text comes from the X API when `X_BEARER_TOKEN` is set, otherwise from the public oEmbed endpoint. The AI extracts coin, direction, target and deadline; if it fails the rules in `ai.go` take over, and the receipt records which one read the call.
2. The call price is the first CoinGecko sample at or after the post. A call whose window has not ended yet (deadline later than one hour ago) is rejected with `call_still_open`.
3. `POST /v1/orders` re-validates what the payer confirmed (direction against target, deadline window) and records which fields differ from the read in `edited_fields`.
4. When payment is confirmed the worker advances `pricing`, `computing`, `notarizing`, `memo`, `done`. The receipt is signed (Ed25519 over the SHA-256 of its RFC 8785 form) and chained to the previous entry through `prev_hash`.

Rules: a long call is `called` when the peak reaches `call price x target multiple`, a short call when the low falls to it. The result is `now / call` for long and `call / now` for short.

## Payment modes

Set `MOCKMEE_PAYMENT_MODE` in `/etc/mockmee/backend.env`:

| Mode | Behaviour |
| --- | --- |
| `wallet` | A fresh testnet address per order. With `DEVTOOL_WALLET_DIR`, the reader syncs through lightwalletd and checks Orchard and Ironwood notes. Zallet is the alternative adapter. |
| `free` | Orders are confirmed immediately and nothing is charged (`paid_zat` is 0). For testing before the wallet is ready. Throttled to `MOCKMEE_FREE_PER_HOUR` orders per client. |
| `off` | Checkout answers 503. This is the default when `MOCKMEE_CHECKOUT_ENABLED` is not true. |

### Testnet evidence

Set `MOCKMEE_NOTARY_FROM` to the first eligible receipt number to opt in with the devtool wallet. The wallet must have a readable `identity.txt`, spendable test funds and a working sync. Only paid receipts qualify. Each self-payment returns 1,000 zatoshis to a fresh wallet address and incurs a network fee. The shielded memo contains `mockmee:v1:<seq>:<sha256>`. A durable claim precedes the send. If submission is interrupted, reconcile the wallet and claim manually before retrying. Unresolved submissions pause further sends to avoid duplicate fees.

The worker matches the outgoing memo with the mined incoming output before setting the transaction ID and block. It rechecks recent claims for 24 hours. The transaction ID is public. Confirmation of the encrypted memo contents relies on the issuing wallet. A payment alone does not confirm the memo.

For a live example, open [entry 30](https://api.mockmee.eaco1.xyz/v1/ledger/30). Its shielded transaction is `8d2531ed59fe4586230851a1031f183b354cef312914ce19a9c3b15725ed687c` at height 4766658. The post remains private. Verify the signature and chain link without revealing the post by sending `{"kind":"id","value":"30"}` to `POST /v1/verify`.

### Independent testnet check

An optional second transaction creates a publicly checkable output. Set `MOCKMEE_PUBLIC_ANCHOR_FROM` to a sequence at or above `MOCKMEE_NOTARY_FROM` to enable this for paid receipts. The worker waits for ten confirmations of the shielded memo before submitting the public output. Budget 1,000 unrecoverable test zatoshis plus fees per receipt. An unresolved submission blocks the public queue until an operator reconciles it. Never delete a claim to retry an uncertain send.

The P2PKH payload is the first 20 bytes of SHA-256 of UTF-8 `mockmee:testnet:v1:<decimal seq>:<lowercase receipt hash>`, with testnet Base58Check prefix `1d25`. No private text or access key goes into the output. Entry 30 was confirmed at height 4766728.

Download [the standalone verifier](https://mockmee.eaco1.xyz/verify-zcash.mjs) and run it with Node.js 22 or newer. The first command verifies a signed file against the pinned issuer key and checks the derived address. The second checks only the supplied digest and public transaction.

```sh
node verify-zcash.mjs signed-receipt.json
node verify-zcash.mjs 30 18babe22f5a299d364dc654378754149f3faf53f137fe5aeba7a1a8a1139707c 94166a3bef06f240f4aed5c78e42bd97dcb61e7497818bf9c1c122048b45c568
```

The verifier uses GetAddressUtxos on testnet.zec.rocks. Set LIGHTWALLETD to a trusted HTTPS endpoint backed by your own synced testnet node for independent validation. A public output establishes a commitment to the digest by that block. Anyone can create an output. Only the signature authenticates the issuer.

Unscored reads can return a signed `mockmee.post.v1` record. It preserves the text source and optional first and last CoinGecko samples within a week after posting. It has no score, payment, or ledger sequence. For either kind of signed file, verify the Ed25519 signature over the SHA-256 digest of the RFC 8785 canonical body using a trusted public key. A signature authenticates the service record. It does not establish authorship of manually supplied text.

## Environment

| Variable | Use |
| --- | --- |
| `DATABASE_URL`, `MOCKMEE_SIGNING_SEED_HEX` | Required. Keep the seed across restarts or old receipts stop verifying. |
| `MOCKMEE_PAYMENT_MODE` | `wallet`, `free` or `off`. |
| `COINGECKO_DEMO_API_KEY` | Optional. Without it the public CoinGecko API is used. Prices are fetched in 30 day chunks and cached in PostgreSQL. |
| `AI_BASE_URL`, `AI_API_KEY`, `AI_MODEL` | OpenAI-compatible chat completions endpoint. All three enable the AI reader. |
| `X_BEARER_TOKEN` | Optional X API v2 bearer token. oEmbed is the fallback. |
| `ZALLET_RPC_URL`, `ZALLET_RPC_USER`, `ZALLET_RPC_PASSWORD`, `ZALLET_ACCOUNT_UUID` | Wallet mode only. |
| `MOCKMEE_PRICE_ZAT`, `MOCKMEE_CONFIRMATIONS`, `MOCKMEE_MIN_CALLS`, `MOCKMEE_FREE_PER_HOUR`, `MOCKMEE_HTTP_ADDR` | Defaults: 2000000, 3, 3, 10, `127.0.0.1:8080`. |

## API

Order and owner endpoints use `Authorization: Bearer <token>`. The order token is returned once by `POST /v1/orders` and `POST /v1/reports`. The owner token is returned once when the receipt is done.

| Route | Use |
| --- | --- |
| `GET /v1/health`, `GET /v1/quote`, `GET /v1/signing-key` | Status, price in ZEC and USD, issuer key |
| `POST /v1/reads` | Read a post and return the parsed call |
| `POST /v1/orders`, `GET/DELETE /v1/orders/{id}`, `POST /v1/orders/{id}/renew`, `POST /v1/orders/{id}/return-address` | Checkout |
| `POST /v1/reports`, `GET /v1/reports/{id}` | Report card for 1 to 10 posts from one account |
| `GET /v1/receipts`, `GET /v1/receipts/{seq}`, `.../series`, `.../signed`, `POST .../publish` | Explore, one receipt (private ones need `?key=`), price series, SDK file, publish |
| `GET /v1/explore/top-callers`, `GET /v1/search` | Public receipts only |
| `GET /v1/ledger`, `/head`, `/stats`, `/{seq}` | Ledger entries, chain status, statistics |
| `POST /v1/verify`, `POST /v1/restore` | Check an ID, link or file against the ledger; restore receipts |

## Run and deploy

```sh
set -a; . ./.env; set +a
go run .
```

Install the binary as `/opt/mockmee/bin/mockmee-api` and use the units and Caddyfile in [deploy/](deploy/). Point an A record for the API hostname at the server before starting Caddy so it can get a certificate. Set `MOCKMEE_API_ORIGIN` in the frontend to `https://<api hostname>` with no path.

## Tests

```sh
go vet ./...
go test ./...
MOCKMEE_LIVE=1 go test -run Live -v ./...   # real X oEmbed and CoinGecko
```

## Related repositories

- [mockmee-frontend](https://github.com/Mockme-Project/mockmee-frontend): the web app
- [mockmee-sdk](https://github.com/Mockme-Project/mockmee-sdk): checks receipts against CoinGecko from the command line
- [mockmee-packages](https://github.com/Mockme-Project/mockmee-packages): CoinGecko pricing and receipt crates in Rust
