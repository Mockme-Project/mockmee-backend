package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skip2/go-qrcode"
)

type app struct {
	market        market
	wallet        wallet
	orders        orders
	signer        signer
	confirmations int64
	now           func() time.Time
	quotes        quoteLimit
}

type quoteLimit struct {
	mu    sync.Mutex
	since time.Time
	used  int
}

func (q *quoteLimit) allow(now time.Time) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if now.Sub(q.since) >= time.Minute {
		q.since, q.used = now, 0
	}
	if q.used >= 30 {
		return false
	}
	q.used++
	return true
}

func (a *app) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"network": "zcash:testnet", "status": "running",
			"checkout_enabled": a.wallet != nil, "pricing_configured": a.market != nil,
		})
	})
	mux.HandleFunc("GET /v1/signing-key", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"public_key": hex.EncodeToString(a.signer.publicKey()), "key_id": a.signer.keyID()})
	})
	mux.HandleFunc("POST /v1/reads", a.read)
	mux.HandleFunc("POST /v1/orders", a.start)
	mux.HandleFunc("GET /v1/orders/{id}", a.status)
	mux.HandleFunc("GET /v1/receipts/{id}", a.receipt)
	mux.HandleFunc("POST /v1/verify", a.verify)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		mux.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func fail(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func session(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || len(token) != 64 {
		fail(w, http.StatusUnauthorized, "A valid order token is required.")
		return "", "", false
	}
	secret, err := hex.DecodeString(token)
	if err != nil {
		fail(w, http.StatusUnauthorized, "A valid order token is required.")
		return "", "", false
	}
	digest := sha256.Sum256(secret)
	return hex.EncodeToString(digest[:16]), hex.EncodeToString(digest[:]), true
}

func (a *app) read(w http.ResponseWriter, r *http.Request) {
	if a.market == nil {
		fail(w, http.StatusServiceUnavailable, "CoinGecko pricing is awaiting configuration.")
		return
	}
	id, tokenHash, ok := session(w, r)
	if !ok {
		return
	}
	var input call
	if err := strictJSON(http.MaxBytesReader(w, r.Body, 16<<10), &input); err != nil {
		fail(w, http.StatusBadRequest, "Invalid post or call fields.")
		return
	}
	posted, deadline, err := normalizeCall(&input, a.now())
	if err != nil {
		fail(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	record, err := a.orders.get(r.Context(), id, tokenHash)
	if errors.Is(err, pgx.ErrNoRows) {
		if !a.quotes.allow(a.now()) {
			w.Header().Set("Retry-After", "60")
			fail(w, http.StatusTooManyRequests, "Please retry the price preview in a minute.")
			return
		}
		prices, priceErr := a.market.History(r.Context(), posted, deadline)
		if priceErr != nil {
			fail(w, http.StatusServiceUnavailable, "CoinGecko price history is temporarily unavailable.")
			return
		}
		value, calcErr := calculate(input, prices, posted, deadline)
		if calcErr != nil {
			fail(w, http.StatusUnprocessableEntity, calcErr.Error())
			return
		}
		record, err = a.orders.putQuote(r.Context(), tokenHash, orderRecord{
			ID: id, Assessment: value, Status: "quoted", AmountZat: invoiceZat,
			QuoteExpires: a.now().UTC().Add(15 * time.Minute),
		})
	}
	if err != nil {
		backendError(w, err)
		return
	}
	if record.Assessment.Call != input {
		fail(w, http.StatusConflict, "Start a new preview after editing the call.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": id, "call": record.Assessment.Call, "interval": record.Assessment.Prices.Interval,
		"expires_at": record.QuoteExpires, "amount_zat": record.AmountZat,
	})
}

type checkout struct {
	ID            string    `json:"id"`
	Network       string    `json:"network"`
	Status        string    `json:"status"`
	AmountZat     int64     `json:"amount_zat"`
	ReceivedZat   int64     `json:"received_zat"`
	Confirmations int64     `json:"confirmations"`
	Required      int64     `json:"required_confirmations"`
	ExpiresAt     time.Time `json:"expires_at"`
	Address       string    `json:"address,omitempty"`
	URI           string    `json:"uri,omitempty"`
	QR            []byte    `json:"qr_png,omitempty"`
}

func (a *app) checkout(w http.ResponseWriter, record orderRecord) {
	if record.Invoice == nil {
		fail(w, http.StatusConflict, "Create a payment request first.")
		return
	}
	result := checkout{
		ID: record.ID, Network: "zcash:testnet", Status: record.Status, AmountZat: record.AmountZat,
		ReceivedZat: record.ReceivedZat, Confirmations: record.Confirmations,
		Required: a.confirmations, ExpiresAt: record.ExpiresAt,
	}
	if a.now().Before(record.ExpiresAt) && (record.Status == "waiting" || record.Status == "underpaid") {
		result.Address = record.Invoice.Address
		result.URI = paymentURI(result.Address, record.AmountZat-record.ReceivedZat)
		var err error
		result.QR, err = qrcode.Encode(result.URI, qrcode.Medium, 360)
		if err != nil {
			backendError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func (a *app) start(w http.ResponseWriter, r *http.Request) {
	if a.wallet == nil {
		fail(w, http.StatusServiceUnavailable, "Testnet checkout is awaiting wallet setup.")
		return
	}
	id, tokenHash, ok := session(w, r)
	if !ok {
		return
	}
	record, err := a.orders.start(r.Context(), id, tokenHash, a.wallet, a.now)
	if errors.Is(err, errQuoteExpired) {
		fail(w, http.StatusConflict, "The preview expired. Request a new price preview.")
		return
	}
	if err != nil {
		backendError(w, err)
		return
	}
	a.checkout(w, record)
}

func (a *app) privateRecord(w http.ResponseWriter, r *http.Request) (orderRecord, bool) {
	id, tokenHash, ok := session(w, r)
	if !ok {
		return orderRecord{}, false
	}
	if id != r.PathValue("id") {
		fail(w, http.StatusNotFound, "Order not found.")
		return orderRecord{}, false
	}
	record, err := a.orders.get(r.Context(), id, tokenHash)
	if err != nil {
		backendError(w, err)
	}
	return record, err == nil
}

func (a *app) status(w http.ResponseWriter, r *http.Request) {
	if record, ok := a.privateRecord(w, r); ok {
		a.checkout(w, record)
	}
}

func (a *app) receipt(w http.ResponseWriter, r *http.Request) {
	record, ok := a.privateRecord(w, r)
	if !ok {
		return
	}
	if record.Receipt == nil {
		fail(w, http.StatusConflict, "The receipt is waiting for payment confirmation.")
		return
	}
	writeJSON(w, http.StatusOK, record.Receipt)
}

func (a *app) verify(w http.ResponseWriter, r *http.Request) {
	var record signedReceipt
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
	if err != nil || !a.signer.verifyFile(data, &record) {
		fail(w, http.StatusUnprocessableEntity, "The file is altered, unsupported, or signed by an untrusted key.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"valid": true, "sha256": record.SHA256, "key_id": record.KeyID, "verification": "issuer_signature"})
}

func backendError(w http.ResponseWriter, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		fail(w, http.StatusNotFound, "Order not found.")
		return
	}
	// Keep request content, connection strings and credentials out of application logs.
	slog.Warn("Order operation failed", "type", fmt.Sprintf("%T", err))
	fail(w, http.StatusServiceUnavailable, "The order service is temporarily unavailable. Retry this request.")
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	for _, name := range []string{"DATABASE_URL", "MOCKMEE_SIGNING_SEED_HEX"} {
		if os.Getenv(name) == "" {
			return fmt.Errorf("%s is required", name)
		}
	}
	seed, err := hex.DecodeString(os.Getenv("MOCKMEE_SIGNING_SEED_HEX"))
	if err != nil || len(seed) != ed25519.SeedSize {
		return errors.New("MOCKMEE_SIGNING_SEED_HEX must contain a 32-byte hex seed")
	}
	checkoutEnabled := true
	if value := os.Getenv("MOCKMEE_CHECKOUT_ENABLED"); value != "" {
		checkoutEnabled, err = strconv.ParseBool(value)
		if err != nil {
			return errors.New("MOCKMEE_CHECKOUT_ENABLED must be true or false")
		}
	}
	confirmations := int64(3)
	if value := os.Getenv("MOCKMEE_CONFIRMATIONS"); value != "" {
		confirmations, err = strconv.ParseInt(value, 10, 64)
		if err != nil || confirmations < 1 || confirmations > 12 {
			return errors.New("MOCKMEE_CONFIRMATIONS must be between 1 and 12")
		}
	}
	startup, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	db, err := pgxpool.New(startup, os.Getenv("DATABASE_URL"))
	if err != nil {
		return errors.New("could not configure PostgreSQL")
	}
	defer db.Close()
	if _, err := db.Exec(startup, schema); err != nil {
		return errors.New("could not initialize PostgreSQL schema")
	}
	client := &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	a := &app{
		orders: orders{db}, now: time.Now,
		signer: signer{ed25519.NewKeyFromSeed(seed)}, confirmations: confirmations,
	}
	if key := os.Getenv("COINGECKO_DEMO_API_KEY"); key != "" {
		a.market = &coinGecko{client: client, base: "https://api.coingecko.com/api/v3", key: key, cache: make(map[string]snapshot)}
	}
	if checkoutEnabled {
		if a.market == nil {
			return errors.New("COINGECKO_DEMO_API_KEY is required when checkout is enabled")
		}
		a.wallet, err = configuredWallet(startup, client)
		if err != nil {
			return err
		}
	}
	workerDone := make(chan struct{})
	worker, stopWorker := context.WithCancel(ctx)
	defer func() { stopWorker(); <-workerDone }()
	if a.wallet != nil {
		go func() {
			defer close(workerDone)
			a.orders.watch(worker, a.wallet, a.signer, a.confirmations)
		}()
	} else {
		close(workerDone)
	}
	address := os.Getenv("MOCKMEE_HTTP_ADDR")
	if address == "" {
		address = "127.0.0.1:8080"
	}
	server := &http.Server{Addr: address, Handler: a.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 60 * time.Second}
	go func() {
		<-worker.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	slog.Info("Mockmee testnet API listening", "address", address, "receipt_key_id", a.signer.keyID())
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func configuredWallet(ctx context.Context, client *http.Client) (wallet, error) {
	for _, key := range []string{"ZALLET_RPC_URL", "ZALLET_RPC_USER", "ZALLET_RPC_PASSWORD", "ZALLET_ACCOUNT_UUID"} {
		if os.Getenv(key) == "" {
			return nil, fmt.Errorf("%s is required when checkout is enabled", key)
		}
	}
	endpoint, err := url.Parse(os.Getenv("ZALLET_RPC_URL"))
	if err != nil || endpoint.User != nil || endpoint.Host == "" || endpoint.RawQuery != "" || endpoint.Fragment != "" ||
		(endpoint.Scheme != "https" && (endpoint.Scheme != "http" || !loopback(endpoint.Hostname()))) {
		return nil, errors.New("ZALLET_RPC_URL must use HTTPS or loopback HTTP, with credentials set separately")
	}
	z := zallet{client: client, endpoint: endpoint.String(), user: os.Getenv("ZALLET_RPC_USER"), password: os.Getenv("ZALLET_RPC_PASSWORD"), account: os.Getenv("ZALLET_ACCOUNT_UUID")}
	if err := z.checkTestnet(ctx); err != nil {
		return nil, fmt.Errorf("could not verify the Zallet testnet wallet: %T", err)
	}
	return z, nil
}

func loopback(host string) bool {
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}
