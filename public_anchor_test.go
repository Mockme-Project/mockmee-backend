package main

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

func TestPublicAnchor(t *testing.T) {
	const digest = "18babe22f5a299d364dc654378754149f3faf53f137fe5aeba7a1a8a1139707c"
	addr := publicAddress(30, digest)
	if addr != "tmJG7RJfRGAk2nezoLRMpva7TN6jcHbFa5S" || addr == publicAddress(31, digest) || addr == publicAddress(30, zeroHash) {
		t.Fatal("address mismatch")
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE transactions(id_tx INTEGER,txid BLOB,mined_height INTEGER);
 CREATE TABLE blocks(height INTEGER);
 CREATE TABLE sent_notes(transaction_id INTEGER,value INTEGER,to_address TEXT);
 INSERT INTO transactions VALUES(1,zeroblob(31)||x'55',451);
 INSERT INTO sent_notes VALUES(1,1000,'test');`)
	if err != nil {
		t.Fatal(err)
	}
	check := func(addr string, height int64) {
		t.Helper()
		id, h, err := publicOutput(context.Background(), db, addr)
		if err != nil || h != height || (height > 0 && id != "55"+strings.Repeat("0", 62)) {
			t.Fatalf("%s %d %v", id, h, err)
		}
	}
	check("test", 0)
	if _, err = db.Exec("INSERT INTO blocks VALUES(451)"); err != nil {
		t.Fatal(err)
	}
	check("other", 0)
	check("test", 451)
	if _, err = db.Exec("UPDATE sent_notes SET value=999"); err != nil {
		t.Fatal(err)
	}
	check("test", 0)
}
