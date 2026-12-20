package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const schema = `
CREATE TABLE IF NOT EXISTS mockmee_orders (
    id text PRIMARY KEY,
    token_hash text NOT NULL UNIQUE,
    diversifier bigint GENERATED ALWAYS AS IDENTITY (START WITH 1000000) UNIQUE,
    payment_address text UNIQUE,
    active boolean NOT NULL DEFAULT false,
    next_poll timestamptz NOT NULL DEFAULT now(),
    created_at timestamptz NOT NULL DEFAULT now(),
    data jsonb NOT NULL
);
CREATE INDEX IF NOT EXISTS mockmee_due_orders ON mockmee_orders(next_poll) WHERE active;
`

type orderRecord struct {
	ID            string              `json:"id"`
	Assessment    assessment          `json:"assessment"`
	QuoteExpires  time.Time           `json:"quote_expires"`
	Invoice       *invoice            `json:"invoice,omitempty"`
	ExpiresAt     time.Time           `json:"expires_at"`
	AmountZat     int64               `json:"amount_zat"`
	ReceivedZat   int64               `json:"received_zat"`
	Confirmations int64               `json:"confirmations"`
	FirstSeen     map[string]struct{} `json:"first_seen,omitempty"`
	Status        string              `json:"status"`
	Receipt       *signedReceipt      `json:"receipt,omitempty"`
}

type orders struct{ db *pgxpool.Pool }

func (s orders) putQuote(ctx context.Context, tokenHash string, record orderRecord) (orderRecord, error) {
	data, err := json.Marshal(record)
	if err != nil {
		return orderRecord{}, err
	}
	_, err = s.db.Exec(ctx, `INSERT INTO mockmee_orders(id, token_hash, data) VALUES($1, $2, $3) ON CONFLICT (token_hash) DO NOTHING`, record.ID, tokenHash, data)
	if err != nil {
		return orderRecord{}, err
	}
	return s.get(ctx, record.ID, tokenHash)
}

func (s orders) get(ctx context.Context, id, tokenHash string) (orderRecord, error) {
	return scanRecord(s.db.QueryRow(ctx, `SELECT data FROM mockmee_orders WHERE id = $1 AND token_hash = $2`, id, tokenHash))
}

func scanRecord(row pgx.Row) (orderRecord, error) {
	var record orderRecord
	var raw []byte
	if err := row.Scan(&raw); err != nil {
		return record, err
	}
	err := json.Unmarshal(raw, &record)
	return record, err
}

func (s orders) start(ctx context.Context, id, tokenHash string, wallet wallet, now func() time.Time) (orderRecord, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return orderRecord{}, err
	}
	defer tx.Rollback(context.Background())
	var diversifier int64
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT diversifier, data FROM mockmee_orders WHERE id = $1 AND token_hash = $2 FOR UPDATE`, id, tokenHash).Scan(&diversifier, &raw); err != nil {
		return orderRecord{}, err
	}
	var record orderRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return record, err
	}
	if record.Invoice != nil {
		return record, nil
	}
	if !now().Before(record.QuoteExpires) {
		return record, errQuoteExpired
	}
	inv, err := wallet.CreateInvoice(ctx, diversifier)
	if err != nil {
		return record, fmt.Errorf("wallet invoice: %w", err)
	}
	record.Invoice, record.ExpiresAt, record.Status = &inv, now().UTC().Add(15*time.Minute), "waiting"
	data, err := json.Marshal(record)
	if err != nil {
		return record, err
	}
	if _, err := tx.Exec(ctx, `UPDATE mockmee_orders SET payment_address = $2, active = true, next_poll = now(), data = $3 WHERE id = $1`, id, inv.Address, data); err != nil {
		return record, err
	}
	return record, tx.Commit(ctx)
}

var errQuoteExpired = errors.New("the price preview expired")

func (o *orderRecord) observe(notes []walletNote, required int64, now time.Time, signer signer) error {
	if o.FirstSeen == nil {
		o.FirstSeen = make(map[string]struct{})
	}
	seen := make(map[string]struct{})
	var received, timely int64
	depthAmounts := make([]int64, required+1)
	for _, note := range notes {
		if note.Address != o.Invoice.Address && note.Address != o.Invoice.Orchard {
			continue
		}
		if (note.Pool != "orchard" && note.Pool != "ironwood") || note.WalletInternal || note.Change || note.Confirmations < 0 {
			continue
		}
		id, err := note.identity()
		if err != nil {
			return err
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		amount, err := note.zatoshi()
		if err != nil || amount < 0 || amount > 21_000_000*100_000_000 {
			return errors.New("Zallet returned an invalid payment amount")
		}
		if amount == 0 {
			continue
		}
		received += amount
		if now.Before(o.ExpiresAt) {
			o.FirstSeen[id] = struct{}{}
		}
		if _, withinWindow := o.FirstSeen[id]; withinWindow {
			timely += amount
			for depth := int64(1); depth <= min(required, note.Confirmations); depth++ {
				depthAmounts[depth] += amount
			}
		}
	}
	o.ReceivedZat, o.Confirmations = received, 0
	switch {
	case depthAmounts[required] >= o.AmountZat:
		receipt, err := signer.issue(*o, required, now)
		if err != nil {
			return err
		}
		o.Receipt, o.Confirmations, o.Status = &receipt, required, "issued"
	case timely >= o.AmountZat:
		o.Status = "confirming"
		for depth := int64(1); depth < required && depthAmounts[depth] >= o.AmountZat; depth++ {
			o.Confirmations = depth
		}
	case !now.Before(o.ExpiresAt) && received > timely:
		o.Status = "late_payment"
	case !now.Before(o.ExpiresAt):
		o.Status = "expired"
	case received > 0:
		o.Status = "underpaid"
	default:
		o.Status = "waiting"
	}
	return nil
}

func (s orders) watchOne(ctx context.Context, wallet wallet, signer signer, required int64, now func() time.Time) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	record, err := scanRecord(tx.QueryRow(ctx, `SELECT data FROM mockmee_orders WHERE active AND next_poll <= now() ORDER BY next_poll LIMIT 1 FOR UPDATE SKIP LOCKED`))
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE mockmee_orders SET next_poll = now() + interval '5 seconds' WHERE id = $1`, record.ID); err != nil {
		return err
	}
	if record.Invoice == nil {
		return errors.New("active order has no invoice")
	}
	notes, scanErr := wallet.Notes(ctx, *record.Invoice)
	if scanErr == nil {
		scanErr = record.observe(notes, required, now(), signer)
	}
	if scanErr != nil {
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		return scanErr
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	active := record.Receipt == nil && now().Before(record.ExpiresAt.Add(24*time.Hour))
	nextPoll := 5.0
	if record.Status == "expired" || record.Status == "late_payment" {
		nextPoll = 60
	}
	if _, err := tx.Exec(ctx, `UPDATE mockmee_orders SET active = $2, data = $3, next_poll = now() + make_interval(secs => $4) WHERE id = $1`, record.ID, active, data, nextPoll); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s orders) watch(ctx context.Context, wallet wallet, signer signer, required int64) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for range 20 {
				job, cancel := context.WithTimeout(ctx, 10*time.Second)
				err := s.watchOne(job, wallet, signer, required, time.Now)
				cancel()
				if errors.Is(err, pgx.ErrNoRows) || ctx.Err() != nil {
					break
				}
				if err != nil {
					slog.Warn("Wallet reconciliation will retry", "error", err)
					break
				}
			}
		}
	}
}
