package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// devtoolWallet pays through a real Zcash testnet wallet kept by zcash-devtool.
// Addresses come from the CLI; payments are read from the wallet's own database
// after a sync against lightwalletd, so every note is a real on-chain output.
type devtoolWallet struct {
	bin, dir, server, account string
	mu                        sync.Mutex
	lastSync                  time.Time
	every                     time.Duration
}

var unifiedTestnet = regexp.MustCompile(`utest1[a-z0-9]{30,500}`)

func (d *devtoolWallet) run(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	full := append([]string{"wallet", "-w", d.dir}, args...)
	out, err := exec.CommandContext(ctx, d.bin, full...).CombinedOutput()
	return string(out), err
}

func (d *devtoolWallet) CreateInvoice(ctx context.Context, _ int64) (invoice, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out, err := d.run(ctx, "generate-address", d.account, "-p", "orchard")
	if err != nil {
		return invoice{}, fmt.Errorf("generate-address failed: %w", err)
	}
	return parseAddress(out)
}

func parseAddress(out string) (invoice, error) {
	addr := unifiedTestnet.FindString(out)
	if !testnetUnifiedAddress(addr) {
		return invoice{}, errors.New("wallet did not return a testnet unified address")
	}
	return invoice{Address: addr, Orchard: addr}, nil
}

// syncIfStale refreshes the wallet from the chain, at most once per interval.
func (d *devtoolWallet) syncIfStale(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if time.Since(d.lastSync) < d.every {
		return nil
	}
	args := []string{"sync"}
	if d.server != "" {
		args = append(args, "--server", d.server)
	}
	if _, err := d.run(ctx, args...); err != nil {
		return fmt.Errorf("wallet sync failed: %w", err)
	}
	d.lastSync = time.Now()
	return nil
}

// Pool names are fixed here. Older devtool databases only have Orchard.
const notesSQL = `
SELECT '%[1]s', lower(hex(t.txid)), n.action_index, n.value, a.address, t.mined_height, n.is_change, b.time
FROM %[1]s_received_notes n
JOIN transactions t ON t.id_tx = n.transaction_id
JOIN addresses a ON a.id = n.address_id
LEFT JOIN blocks b ON b.height = t.mined_height
WHERE a.address = ?1`

func (d *devtoolWallet) Notes(ctx context.Context, inv invoice) ([]walletNote, error) {
	if err := d.syncIfStale(ctx); err != nil {
		return nil, err
	}
	db, err := d.openWallet()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return readNotes(ctx, db, inv)
}

func (d *devtoolWallet) openWallet() (*sql.DB, error) {
	path, err := filepath.Abs(filepath.Join(d.dir, "data.sqlite"))
	if err != nil {
		return nil, err
	}
	path = filepath.ToSlash(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	file := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
	return sql.Open("sqlite", file.String())
}

func readNotes(ctx context.Context, db *sql.DB, inv invoice) ([]walletNote, error) {
	var tip sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT max(height) FROM blocks`).Scan(&tip); err != nil {
		return nil, err
	}
	var ironwood bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'ironwood_received_notes')`).Scan(&ironwood); err != nil {
		return nil, err
	}
	query := fmt.Sprintf(notesSQL, "orchard")
	if ironwood {
		query += " UNION ALL " + fmt.Sprintf(notesSQL, "ironwood")
	}
	rows, err := db.QueryContext(ctx, query, inv.Address)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var notes []walletNote
	for rows.Next() {
		var pool, txid, addr string
		var idx, value int64
		var mined, minedAt sql.NullInt64
		var change bool
		if err := rows.Scan(&pool, &txid, &idx, &value, &addr, &mined, &change, &minedAt); err != nil {
			return nil, err
		}
		note := makeNote(pool, txid, idx, value, addr, mined, tip, change)
		if minedAt.Valid && minedAt.Int64 > 0 && note.Confirmations > 0 {
			note.MinedAt = time.Unix(minedAt.Int64, 0).UTC()
		}
		notes = append(notes, note)
	}
	return notes, rows.Err()
}

// makeNote turns a wallet row into a note. An unmined note has 0 confirmations.
func makeNote(pool, txid string, idx, value int64, addr string, mined, tip sql.NullInt64, change bool) walletNote {
	var conf int64
	if mined.Valid && tip.Valid && tip.Int64 >= mined.Int64 {
		conf = tip.Int64 - mined.Int64 + 1
	}
	i, v := idx, value
	return walletNote{TxID: strings.ToLower(txid), Pool: pool, OutputIndex: &i, ValueZat: &v, Address: addr, Confirmations: conf, Change: change}
}
