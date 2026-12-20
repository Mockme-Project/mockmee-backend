package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

const schema = `
CREATE SEQUENCE IF NOT EXISTS mm_div_seq START 2000000;
CREATE TABLE IF NOT EXISTS mm_reads (
    id text PRIMARY KEY,
    data jsonb NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE TABLE IF NOT EXISTS mm_orders (
    id text PRIMARY KEY,
    token_hash text NOT NULL UNIQUE,
    pay_address text UNIQUE,
    active boolean NOT NULL DEFAULT false,
    next_poll timestamptz NOT NULL DEFAULT now(),
    created_at timestamptz NOT NULL DEFAULT now(),
    data jsonb NOT NULL
);
CREATE INDEX IF NOT EXISTS mm_orders_due ON mm_orders(next_poll) WHERE active;
CREATE TABLE IF NOT EXISTS mm_receipts (
    seq bigint PRIMARY KEY,
    hash text NOT NULL UNIQUE,
    prev_hash text NOT NULL,
    signature text NOT NULL,
    body jsonb NOT NULL,
    caller text NOT NULL,
    symbol text NOT NULL,
    kind text NOT NULL,
    verdict text NOT NULL,
    result_f double precision NOT NULL,
    posted_at timestamptz NOT NULL,
    written_at timestamptz NOT NULL DEFAULT now(),
    published boolean NOT NULL DEFAULT false,
    x_verified boolean NOT NULL DEFAULT false,
    post_key text NOT NULL,
    access_key_hash text NOT NULL,
    owner_hash text NOT NULL,
    txid text NOT NULL DEFAULT '',
    block bigint NOT NULL DEFAULT 0,
    pending_notary boolean NOT NULL DEFAULT true,
    spark jsonb NOT NULL DEFAULT '[]',
    series jsonb NOT NULL DEFAULT '[]',
    paid_zat bigint NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS mm_receipts_pub ON mm_receipts(posted_at DESC) WHERE published;
CREATE INDEX IF NOT EXISTS mm_receipts_caller ON mm_receipts(lower(caller));
CREATE INDEX IF NOT EXISTS mm_receipts_post ON mm_receipts(post_key);
CREATE TABLE IF NOT EXISTS mm_public_anchors (
    seq bigint PRIMARY KEY REFERENCES mm_receipts(seq),
    address text NOT NULL UNIQUE,
    txid text NOT NULL DEFAULT '',
    height bigint NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now(),
    checked_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS mm_notary (
    seq bigint PRIMARY KEY REFERENCES mm_receipts(seq),
    address text NOT NULL UNIQUE,
    memo text NOT NULL UNIQUE,
    claimed_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS mm_price_chunks (chunk bigint PRIMARY KEY, data jsonb NOT NULL);
`

type receiptRow struct {
	Seq                       int64
	Hash, PrevHash, Signature string
	Body                      receiptBody
	RawBody                   json.RawMessage
	Caller, Symbol, Kind      string
	Verdict                   string
	ResultF                   float64
	PostedAt, WrittenAt       time.Time
	Published, XVerified      bool
	PostKey                   string
	AccessHash, OwnerHash     string
	Txid                      string
	Block                     int64
	Pending                   bool
	Spark                     []float64
	Series                    []point
	PaidZat                   int64
	Checks                    int64
}

const receiptCols = `r.seq, r.hash, r.prev_hash, r.signature, r.body, r.caller, r.symbol, r.kind, r.verdict, r.result_f,
	r.posted_at, r.written_at, r.published, r.x_verified, r.post_key, r.access_key_hash, r.owner_hash, r.txid, r.block,
	r.pending_notary, r.spark, r.series, r.paid_zat,
	(SELECT count(*) FROM mm_receipts c WHERE c.post_key = r.post_key)`

func scanReceipt(row pgx.Row) (receiptRow, error) {
	var r receiptRow
	var body, spark, series []byte
	err := row.Scan(&r.Seq, &r.Hash, &r.PrevHash, &r.Signature, &body, &r.Caller, &r.Symbol, &r.Kind, &r.Verdict, &r.ResultF,
		&r.PostedAt, &r.WrittenAt, &r.Published, &r.XVerified, &r.PostKey, &r.AccessHash, &r.OwnerHash, &r.Txid, &r.Block,
		&r.Pending, &spark, &series, &r.PaidZat, &r.Checks)
	if err != nil {
		return r, err
	}
	r.RawBody = body
	if err := json.Unmarshal(body, &r.Body); err != nil {
		return r, err
	}
	_ = json.Unmarshal(spark, &r.Spark)
	_ = json.Unmarshal(series, &r.Series)
	return r, nil
}

func (a *app) receiptBySeq(ctx context.Context, seq int64) (receiptRow, error) {
	return scanReceipt(a.db.QueryRow(ctx, `SELECT `+receiptCols+` FROM mm_receipts r WHERE r.seq = $1`, seq))
}

func (a *app) queryReceipts(ctx context.Context, sql string, args ...any) ([]receiptRow, error) {
	rows, err := a.db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []receiptRow
	for rows.Next() {
		r, err := scanReceipt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// api renders the row the way lib/app/api.ts expects. Keys are never included.
func (r receiptRow) api() map[string]any {
	b := r.Body
	m := map[string]any{
		"seq": r.Seq, "caller": b.Caller, "posted_at": b.PostedAt, "text": b.Text, "coin": b.Coin,
		"direction": b.Direction, "target_label": b.TargetLabel, "target_mult": b.TargetMult, "deadline": b.Deadline,
		"call_price": b.CallPrice, "peak": b.Peak, "low": b.Low, "now": b.Now, "result": b.Result,
		"verdict": b.Verdict, "hash": r.Hash, "prev_hash": r.PrevHash, "txid": r.Txid, "block": r.Block,
		"written_at": utc(r.WrittenAt), "pending_notary": r.Pending, "published": r.Published,
		"x_verified": r.XVerified, "checks": r.Checks, "spark": r.Spark, "edited_fields": b.EditedFields,
	}
	if b.HitAt != "" {
		m["hit_at"] = b.HitAt
	}
	return m
}

func sameSecret(hash, secret string) bool {
	return secret != "" && subtle.ConstantTimeCompare([]byte(hash), []byte(sha256Hex(secret))) == 1
}

func (r receiptRow) readable(key string) bool { return r.Published || sameSecret(r.AccessHash, key) }

type issueInput struct {
	Body      receiptBody
	Published bool
	Spark     []float64
	Series    []point
	PostKey   string
	PaidZat   int64
}

type issued struct {
	Seq        int64
	Hash       string
	AccessKey  string
	OwnerToken string
}

// issue allocates the next ledger number, chains the hash to the previous entry and signs it.
func (a *app) issue(ctx context.Context, in issueInput) (issued, error) {
	tx, err := a.db.Begin(ctx)
	if err != nil {
		return issued{}, err
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(424242)`); err != nil {
		return issued{}, err
	}
	var lastSeq int64
	prev := zeroHash
	err = tx.QueryRow(ctx, `SELECT seq, hash FROM mm_receipts ORDER BY seq DESC LIMIT 1`).Scan(&lastSeq, &prev)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return issued{}, err
	}
	body := in.Body
	body.Version, body.Market = 1, "ZEC/USD"
	body.Seq, body.PrevHash, body.IssuedAt = lastSeq+1, prev, utc(a.now())
	if body.EditedFields == nil {
		body.EditedFields = []string{}
	}
	canon, digest, err := canonical(body)
	if err != nil {
		return issued{}, err
	}
	hash := hexOf(digest)
	accessKey, ownerToken := randKey(10), randHex(16)
	posted, err := time.Parse(time.RFC3339, body.PostedAt)
	if err != nil {
		return issued{}, err
	}
	result, _ := parseFloat(body.Result)
	spark, _ := json.Marshal(in.Spark)
	series, _ := json.Marshal(in.Series)
	_, err = tx.Exec(ctx, `INSERT INTO mm_receipts(seq, hash, prev_hash, signature, body, caller, symbol, kind, verdict, result_f,
		posted_at, published, x_verified, post_key, access_key_hash, owner_hash, spark, series, paid_zat)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)`,
		body.Seq, hash, prev, a.signer.sign(digest), canon, body.Caller, body.Coin.Symbol, body.Coin.Kind, body.Verdict, result,
		posted, in.Published, body.XVerified, in.PostKey, sha256Hex(accessKey), sha256Hex(ownerToken), spark, series, in.PaidZat)
	if err != nil {
		return issued{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return issued{}, err
	}
	return issued{Seq: body.Seq, Hash: hash, AccessKey: accessKey, OwnerToken: ownerToken}, nil
}
