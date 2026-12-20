package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"path/filepath"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// Commitment v1 uses the first 20 bytes of the domain-separated digest as
// the testnet P2PKH identifier. No wallet controls these outputs.
func publicAddress(seq int64, digest string) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("mockmee:testnet:v1:%d:%s", seq, digest)))
	payload := append([]byte{0x1d, 0x25}, h[:20]...)
	first := sha256.Sum256(payload)
	check := sha256.Sum256(first[:])
	n := new(big.Int).SetBytes(append(payload, check[:4]...))
	base, rem := big.NewInt(58), new(big.Int)
	var chars []byte
	for n.Sign() > 0 {
		n.QuoRem(n, base, rem)
		chars = append(chars, "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"[rem.Int64()])
	}
	slices.Reverse(chars)
	return string(chars)
}

func publicOutput(ctx context.Context, db *sql.DB, addr string) (string, int64, error) {
	var raw []byte
	var block int64
	err := db.QueryRowContext(ctx, `SELECT t.txid,b.height FROM sent_notes s
 JOIN transactions t ON t.id_tx=s.transaction_id JOIN blocks b ON b.height=t.mined_height
 WHERE s.to_address=? AND s.value=1000 AND b.height>0 ORDER BY b.height LIMIT 1`, addr).Scan(&raw, &block)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	slices.Reverse(raw)
	id := hex.EncodeToString(raw)
	if !validTxID(id) {
		return "", 0, errors.New("invalid public transaction id")
	}
	return id, block, nil
}

// Claim exactly once, even if the process stops between broadcast and sync.
// Wait for the shielded memo first so two wallet sends cannot race for change.
func (a *app) publicAnchor(ctx context.Context, d *devtoolWallet) error {
	var seq, oldHeight int64
	var digest, addr, oldID string
	err := a.db.QueryRow(ctx, `SELECT r.seq,r.hash,coalesce(p.address,''),coalesce(p.txid,''),coalesce(p.height,0)
 FROM mm_receipts r LEFT JOIN mm_public_anchors p ON p.seq=r.seq
 WHERE r.seq >= $1 AND r.paid_zat>0 AND NOT r.pending_notary AND r.block>0
 AND (p.seq IS NULL OR p.height=0 OR (p.created_at>now()-interval '24 hours' AND p.checked_at<now()-interval '5 minutes'))
 ORDER BY (p.height=0) DESC NULLS LAST, r.seq LIMIT 1`, a.cfg.publicFrom).Scan(&seq, &digest, &addr, &oldID, &oldHeight)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = d.syncIfStale(ctx); err != nil {
		return err
	}
	db, err := d.openWallet()
	if err != nil {
		return err
	}
	defer db.Close()
	expected := publicAddress(seq, digest)
	if addr != "" {
		if addr != expected {
			return errors.New("public commitment differs from receipt")
		}
		id, height, err := publicOutput(ctx, db, addr)
		if err != nil {
			return err
		}
		_, err = a.db.Exec(ctx, "UPDATE mm_public_anchors SET txid=$2,height=$3,checked_at=now() WHERE seq=$1", seq, id, height)
		return err
	}
	row, err := a.receiptBySeq(ctx, seq)
	if err != nil {
		return err
	}
	if row.Hash != digest || row.Body.Seq != seq || row.PaidZat <= 0 || row.Pending || !a.signer.verifySigned(row.RawBody, digest, row.Signature) {
		return errors.New("receipt integrity check failed")
	}
	var tip int64
	if err = db.QueryRowContext(ctx, "SELECT max(height) FROM blocks").Scan(&tip); err != nil {
		return err
	}
	if tip-row.Block < 9 {
		return nil
	}
	claim, err := a.db.Exec(ctx, "INSERT INTO mm_public_anchors(seq,address) VALUES($1,$2) ON CONFLICT DO NOTHING", seq, expected)
	if err != nil || claim.RowsAffected() != 1 {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	args := []string{"send", "--identity", filepath.Join(d.dir, "identity.txt"), "--address", expected, "--value", "1000"}
	if d.server != "" {
		args = append(args, "--server", d.server)
	}
	_, err = d.run(ctx, append(args, d.account)...)
	d.lastSync = time.Time{}
	if err != nil {
		return fmt.Errorf("reconcile public anchor %d before retry: %w", seq, err)
	}
	return nil
}
