package main

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestParseAddress(t *testing.T) {
	good := "Account X\nutest1" + "abcdefghijklmnopqrstuvwxyz0123456789abcdefghijklmnop" + "\n▄▄ qr ▄▄"
	inv, err := parseAddress(good)
	if err != nil || inv.Address != inv.Orchard || inv.Address[:6] != "utest1" {
		t.Fatalf("got %+v %v", inv, err)
	}
	if _, err := parseAddress("no address here"); err == nil {
		t.Fatal("expected error")
	}
}

func TestMakeNoteConfirmations(t *testing.T) {
	n := func(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }
	if c := makeNote("ironwood", "AA", 0, 5, "x", n(100), n(100), false).Confirmations; c != 1 {
		t.Fatalf("tip==mined should be 1, got %d", c)
	}
	if c := makeNote("orchard", "AA", 0, 5, "x", n(100), n(104), false).Confirmations; c != 5 {
		t.Fatalf("got %d", c)
	}
	if c := makeNote("orchard", "AA", 0, 5, "x", sql.NullInt64{}, n(104), false).Confirmations; c != 0 {
		t.Fatalf("unmined should be 0, got %d", c)
	}
}

func TestDevtoolNotesAcrossPools(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "data.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
		CREATE TABLE blocks(height INTEGER, time INTEGER);
		CREATE TABLE transactions(id_tx INTEGER, txid BLOB, mined_height INTEGER);
		CREATE TABLE addresses(id INTEGER, address TEXT);
		CREATE TABLE orchard_received_notes(transaction_id INTEGER, action_index INTEGER, value INTEGER, address_id INTEGER, is_change INTEGER);
		INSERT INTO blocks VALUES (100, 1700000000);
		INSERT INTO transactions VALUES (1, zeroblob(32), 100);
		INSERT INTO addresses VALUES (1, 'invoice'), (2, 'different');
		INSERT INTO orchard_received_notes VALUES (1, 0, 1000000, 1, 0);
	`); err != nil {
		t.Fatal(err)
	}
	wallet := devtoolWallet{dir: dir, lastSync: time.Now(), every: time.Hour}
	inv := invoice{Address: "invoice"}
	notes, err := wallet.Notes(t.Context(), inv)
	if err != nil || len(notes) != 1 || notes[0].Pool != "orchard" {
		t.Fatalf("orchard: %+v, %v", notes, err)
	}
	if _, err := db.Exec(`
		CREATE TABLE ironwood_received_notes AS SELECT * FROM orchard_received_notes;
		INSERT INTO ironwood_received_notes VALUES (1, 1, 2000000, 2, 0), (1, 2, 5000000, 1, 1);
	`); err != nil {
		t.Fatal(err)
	}
	notes, err = wallet.Notes(t.Context(), inv)
	if err != nil || len(notes) != 3 || notes[1].Pool != "ironwood" {
		t.Fatalf("ironwood: %+v, %v", notes, err)
	}
	for _, tc := range []struct {
		expiry int64
		status string
	}{{1700000001, "confirmed"}, {1700000000, "late_payment"}} {
		order := orderData{Invoice: &inv, AmountZat: 2000000, ExpiresAt: time.Unix(tc.expiry, 0)}
		if err := order.observe(notes, 1, order.ExpiresAt.Add(time.Minute)); err != nil || order.Status != tc.status || order.ReceivedZat != 2000000 {
			t.Fatalf("unexpected payment: %+v, %v", order, err)
		}
	}
}
