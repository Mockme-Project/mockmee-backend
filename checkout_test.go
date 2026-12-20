package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// A published testnet Orchard-only address used as inert ZIP-321 test data.
const fixtureAddress = "utest1lhvr0dy8ddd624zect09atyc88nvxl0n6ucmfd5t9ehclwqvvf2qp8n9du545x4dzdqvj6678s5rlktnu2udjsm60u5hd8ka655qkufu"

func TestCheckoutAndReceipt(t *testing.T) {
	dsn := os.Getenv("MOCKMEE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set MOCKMEE_TEST_DATABASE_URL to run the PostgreSQL checkout test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schemaName := fmt.Sprintf("mockmee_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, `CREATE SCHEMA `+schemaName); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(context.Background(), `DROP SCHEMA `+schemaName+` CASCADE`)
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schemaName
	db, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(ctx, schema); err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)
	now := from.Add(72 * time.Hour)
	var noteRows []map[string]any
	var derives int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/coins/zcash/market_chart/range" {
			if r.Header.Get("x-cg-demo-api-key") != "fixture" || r.URL.Query().Get("interval") != "hourly" || r.URL.Query().Get("vs_currency") != "usd" {
				t.Error("unexpected CoinGecko request")
			}
			prices := make([][2]int64, 0, 4)
			for i, value := range []int64{100, 120, 80, 110} {
				prices = append(prices, [2]int64{from.Add(time.Duration(i) * time.Hour).UnixMilli(), value})
			}
			writeJSON(w, http.StatusOK, map[string]any{"prices": prices})
			return
		}
		user, password, _ := r.BasicAuth()
		var request struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || user != "fixture" || password != "wallet" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var result any
		switch request.Method {
		case "getblockchaininfo":
			result = map[string]string{"chain": "test"}
		case "z_getaddressforaccount":
			derives++
			if len(request.Params) != 3 || string(request.Params[1]) != `["orchard"]` {
				t.Error("expected an explicit Orchard-only address")
			}
			result = map[string]string{"address": fixtureAddress}
		case "z_listunifiedreceivers":
			result = map[string]string{"orchard": fixtureAddress}
		case "z_listunspent":
			result = noteRows
		default:
			t.Errorf("unknown wallet method %s", request.Method)
		}
		writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": "mockmee", "result": result})
	}))
	defer upstream.Close()

	a := app{
		market: &coinGecko{client: upstream.Client(), base: upstream.URL, key: "fixture", cache: make(map[string]snapshot)},
		wallet: zallet{client: upstream.Client(), endpoint: upstream.URL, user: "fixture", password: "wallet", account: "fixture"},
		orders: orders{db: db}, signer: signer{ed25519.NewKeyFromSeed(make([]byte, 32))},
		confirmations: 3, now: func() time.Time { return now },
	}
	handler := a.handler()
	token := strings.Repeat("34", 32)
	callData, err := json.Marshal(call{
		Text: "ZEC to $115 — hourly samples", Direction: "long", TargetUSD: "115",
		PostedAt: utc(from), Deadline: utc(from.Add(3 * time.Hour)),
	})
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, auth string, body []byte, status int) []byte {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(body))
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != status {
			t.Fatalf("%s %s returned %d, expected %d: %s", method, path, out.Code, status, out.Body)
		}
		return out.Body.Bytes()
	}
	request("POST", "/v1/reads", token, callData, http.StatusOK)
	var invoice checkout
	if err := json.Unmarshal(request("POST", "/v1/orders", token, nil, http.StatusOK), &invoice); err != nil {
		t.Fatal(err)
	}
	request("POST", "/v1/orders", token, nil, http.StatusOK)
	if derives != 1 || invoice.Address != fixtureAddress || !strings.HasPrefix(invoice.URI, "zcash:"+fixtureAddress+"?amount=0.02") || !bytes.HasPrefix(invoice.QR, []byte("\x89PNG")) {
		t.Fatalf("expected one idempotent Orchard invoice with a ZIP-321 QR, got %+v", invoice)
	}
	orderPath, receiptPath := "/v1/orders/"+invoice.ID, "/v1/receipts/"+invoice.ID
	request("GET", receiptPath, "", nil, http.StatusUnauthorized)
	request("GET", receiptPath, strings.Repeat("bc", 32), nil, http.StatusNotFound)
	request("GET", receiptPath, token, nil, http.StatusConflict)

	apply := func(expected string, received int64) {
		t.Helper()
		if _, err := db.Exec(ctx, `UPDATE mockmee_orders SET next_poll = now()`); err != nil {
			t.Fatal(err)
		}
		if err := a.orders.watchOne(ctx, a.wallet, a.signer, a.confirmations, a.now); err != nil {
			t.Fatal(err)
		}
		var current checkout
		if err := json.Unmarshal(request("GET", orderPath, token, nil, http.StatusOK), &current); err != nil {
			t.Fatal(err)
		}
		if current.Status != expected || current.ReceivedZat != received {
			t.Fatalf("expected %s with %d zatoshi, got %s with %d", expected, received, current.Status, current.ReceivedZat)
		}
	}
	note := func(tx, address string, amount, depth int64) map[string]any {
		return map[string]any{"txid": strings.Repeat(tx, 32), "address": address, "valueZat": amount, "outindex": 0, "pool": "ironwood", "confirmations": depth}
	}
	partial := note("01", fixtureAddress, 1_000_000, 3)
	unrelated := note("02", "utest1unrelated", 2_000_000, 12)
	second := note("03", fixtureAddress, 1_000_000, 0)
	noteRows = []map[string]any{unrelated, partial, partial}
	apply("underpaid", 1_000_000)
	noteRows = append(noteRows, second)
	apply("confirming", 2_000_000)
	request("GET", receiptPath, token, nil, http.StatusConflict)
	now = now.Add(20 * time.Minute)
	second["confirmations"] = int64(3)
	apply("issued", 2_000_000)
	file := request("GET", receiptPath, token, nil, http.StatusOK)
	if !bytes.Contains(file, []byte(`"usd_100":"110.00"`)) || !bytes.Contains(file, []byte(`"verdict":"called"`)) {
		t.Fatalf("unexpected calculation: %s", file)
	}
	request("POST", "/v1/verify", "", file, http.StatusOK)
	changed := bytes.Replace(file, []byte(`"usd_100":"110.00"`), []byte(`"usd_100":"111.00"`), 1)
	request("POST", "/v1/verify", "", changed, http.StatusUnprocessableEntity)
	duplicate := bytes.Replace(file, []byte(`"usd_100":"110.00"`), []byte(`"usd_100":"111.00","usd_100":"110.00"`), 1)
	request("POST", "/v1/verify", "", duplicate, http.StatusUnprocessableEntity)

	// Outputs are optional so offline Rust compatibility can be exercised from the same fixture.
	if dir := os.Getenv("MOCKMEE_TEST_ARTIFACTS"); dir != "" {
		for name, data := range map[string][]byte{
			"receipt.json": file, "edited.json": changed, "public-key": []byte(hex.EncodeToString(a.signer.publicKey())), "uri": []byte(invoice.URI),
		} {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestLateOutputCannotCompleteExpiredOrder(t *testing.T) {
	now := time.Now()
	idx, value := int64(0), int64(invoiceZat)
	order := orderRecord{Invoice: &invoice{Address: fixtureAddress}, AmountZat: invoiceZat, ExpiresAt: now.Add(-time.Minute)}
	note := walletNote{TxID: strings.Repeat("ab", 32), Address: fixtureAddress, Pool: "ironwood", OutputIndex: &idx, ValueZat: &value, Confirmations: 3}
	if err := order.observe([]walletNote{note}, 3, now, signer{}); err != nil {
		t.Fatal(err)
	}
	if order.Status != "late_payment" || order.Receipt != nil {
		t.Fatalf("late note was incorrectly credited: %s", order.Status)
	}
}

func TestDisabledCheckoutDoesNotRequireProviders(t *testing.T) {
	a := app{}
	handler := a.handler()
	health := httptest.NewRecorder()
	handler.ServeHTTP(health, httptest.NewRequest("GET", "/v1/health", nil))
	if health.Code != http.StatusOK || !strings.Contains(health.Body.String(), `"checkout_enabled":false`) {
		t.Fatalf("unexpected staged health response: %d %s", health.Code, health.Body.String())
	}
	for _, route := range []string{"/v1/orders", "/v1/reads"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest("POST", route, nil))
		if response.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s should stay unavailable while providers are disabled, got %d", route, response.Code)
		}
	}
}

func TestShortAssessmentAndMissingHourlySample(t *testing.T) {
	from := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)
	end := from.Add(3 * time.Hour)
	input := call{Direction: "short", TargetUSD: "85"}
	prices := snapshot{Points: []point{
		{At: utc(from), USD: "100"},
		{At: utc(from.Add(time.Hour)), USD: "125"},
		{At: utc(from.Add(2 * time.Hour)), USD: "80"},
		{At: utc(end), USD: "90"},
	}}
	value, err := calculate(input, prices, from, end)
	if err != nil {
		t.Fatal(err)
	}
	if value.Result.USD100 != "111.11" || value.Result.Verdict != "called" || value.Result.HitAt != prices.Points[2].At {
		t.Fatalf("unexpected short result %+v", value.Result)
	}
	prices.Points = append(prices.Points[:1], prices.Points[2:]...)
	if _, err := calculate(input, prices, from, end); err != errCoverage {
		t.Fatalf("expected the missing hourly sample to block checkout, got %v", err)
	}
}
