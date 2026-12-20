package main

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

func TestConfirmedSelfMemo(t *testing.T) {
	for _, pool := range []string{"orchard", "ironwood"} {
		t.Run(pool, func(t *testing.T) {
			db, err := sql.Open("sqlite", ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			_, err = db.Exec(`CREATE TABLE transactions(id_tx INTEGER,txid BLOB,mined_height INTEGER);
 CREATE TABLE addresses(id INTEGER,address TEXT);
 CREATE TABLE blocks(height INTEGER);
 CREATE TABLE sent_notes(transaction_id INTEGER,output_index INTEGER,value INTEGER,from_account_id INTEGER,to_address TEXT,memo BLOB);
 CREATE TABLE orchard_received_notes(address_id INTEGER,transaction_id INTEGER,account_id INTEGER,value INTEGER,action_index INTEGER,memo BLOB);
 INSERT INTO addresses VALUES (1,'self');
 INSERT INTO transactions VALUES(2,zeroblob(31)||x'12',453);
 `)
			if err != nil {
				t.Fatal(err)
			}
			if pool == "ironwood" {
				if _, err = db.Exec("CREATE TABLE ironwood_received_notes AS SELECT * FROM orchard_received_notes"); err != nil {
					t.Fatal(err)
				}
			}
			memo := anchorMemo(30, strings.Repeat("a", 64))
			if _, err = db.Exec("INSERT INTO "+pool+"_received_notes VALUES(1,2,4,1000,3,?)", []byte(memo+"\x00\x00")); err != nil {
				t.Fatal(err)
			}
			assert := func(addr, m string, ok bool) {
				t.Helper()
				id, h, err := minedAnchor(context.Background(), db, addr, m)
				if err != nil || (ok && (h != 453 || id != "12"+strings.Repeat("0", 62))) || (!ok && (h != 0 || id != "")) {
					t.Fatalf("id=%s height=%d err=%v", id, h, err)
				}
			}
			assert("self", memo, false)
			if _, err = db.Exec("INSERT INTO blocks VALUES(453)"); err != nil {
				t.Fatal(err)
			}
			assert("self", memo, false)
			if _, err = db.Exec("INSERT INTO sent_notes VALUES(2,3,1000,4,'self',?)", []byte(memo)); err != nil {
				t.Fatal(err)
			}
			assert("other", memo, false)
			assert("self", memo+"!", false)
			assert("self", memo, true)
			if _, err = db.Exec("UPDATE " + pool + "_received_notes SET memo=NULL"); err != nil {
				t.Fatal(err)
			}
			assert("self", memo, true)
			assert("self", memo+"!", false)
			if _, err = db.Exec("DELETE FROM blocks"); err != nil {
				t.Fatal(err)
			}
			assert("self", memo, false)
		})
	}
}
