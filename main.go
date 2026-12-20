package main

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type config struct {
	notaryFrom int64
	publicFrom int64
	priceZat   int64
	minCalls   int
	freeHour   int
	payMode    string // wallet | free | off
	aiBase     string
	aiKey      string
	aiModel    string
	xBearer    string
}

type app struct {
	cfg           config
	db            *pgxpool.Pool
	market        market
	wallet        wallet
	signer        signer
	x             xReader
	ai            extractor
	confirmations int64
	now           func() time.Time
	reads         limiter
	free          limiter
}

func (a *app) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", func(w http.ResponseWriter, _ *http.Request) {
		xMode := "oembed"
		if a.cfg.xBearer != "" {
			xMode = "api_with_oembed_fallback"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"network": "zcash:testnet", "status": "running", "checkout_enabled": a.paymentOn(), "pricing_configured": a.market != nil,
			"payment_mode": a.cfg.payMode, "ai_configured": a.ai != nil, "x_reader": xMode, "notary": a.cfg.notaryFrom > 0,
		})
	})
	mux.HandleFunc("GET /v1/signing-key", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"public_key": hex.EncodeToString(a.signer.publicKey()), "key_id": a.signer.keyID()})
	})
	mux.HandleFunc("GET /v1/quote", a.quote)
	mux.HandleFunc("POST /v1/reads", a.read)

	mux.HandleFunc("POST /v1/orders", a.createOrder)
	mux.HandleFunc("GET /v1/orders/{id}", a.orderStatus)
	mux.HandleFunc("DELETE /v1/orders/{id}", a.cancelOrder)
	mux.HandleFunc("POST /v1/orders/{id}/renew", a.renewOrder)
	mux.HandleFunc("POST /v1/orders/{id}/return-address", a.returnAddress)
	mux.HandleFunc("POST /v1/reports", a.createReport)
	mux.HandleFunc("GET /v1/reports/{id}", a.reportResult)

	mux.HandleFunc("GET /v1/receipts", a.listReceipts)
	mux.HandleFunc("GET /v1/receipts/{seq}", a.getReceipt)
	mux.HandleFunc("GET /v1/receipts/{seq}/signed", a.getSigned)
	mux.HandleFunc("GET /v1/receipts/{seq}/series", a.series)
	mux.HandleFunc("POST /v1/receipts/{seq}/publish", a.publish)
	mux.HandleFunc("GET /v1/explore/top-callers", a.topCallers)
	mux.HandleFunc("GET /v1/search", a.search)

	mux.HandleFunc("GET /v1/ledger", a.ledgerList)
	mux.HandleFunc("GET /v1/ledger/head", a.ledgerHead)
	mux.HandleFunc("GET /v1/ledger/stats", a.ledgerStats)
	mux.HandleFunc("GET /v1/ledger/{seq}", a.ledgerEntry)
	mux.HandleFunc("POST /v1/verify", a.verify)
	mux.HandleFunc("POST /v1/restore", a.restore)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		mux.ServeHTTP(w, r)
	})
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error(err.Error())
		os.Exit(1)
	}
}

func envInt(name string, fallback, lo, hi int64) (int64, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("%s must be between %d and %d", name, lo, hi)
	}
	return n, nil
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
	confirmations, err := envInt("MOCKMEE_CONFIRMATIONS", 3, 1, 12)
	if err != nil {
		return err
	}
	priceZat, err := envInt("MOCKMEE_PRICE_ZAT", 2_000_000, 1000, 100_000_000)
	if err != nil {
		return err
	}
	minCalls, err := envInt("MOCKMEE_MIN_CALLS", 3, 1, 100)
	if err != nil {
		return err
	}
	freeHour, err := envInt("MOCKMEE_FREE_PER_HOUR", 10, 1, 5000)
	if err != nil {
		return err
	}
	cfg := config{
		priceZat: priceZat, minCalls: int(minCalls), freeHour: int(freeHour), payMode: os.Getenv("MOCKMEE_PAYMENT_MODE"),
		aiBase: os.Getenv("AI_BASE_URL"), aiKey: os.Getenv("AI_API_KEY"), aiModel: os.Getenv("AI_MODEL"), xBearer: os.Getenv("X_BEARER_TOKEN"),
	}
	if cfg.payMode == "" {
		cfg.payMode = "off"
		if enabled, _ := strconv.ParseBool(os.Getenv("MOCKMEE_CHECKOUT_ENABLED")); enabled {
			cfg.payMode = "wallet"
		}
	}
	if cfg.payMode != "wallet" && cfg.payMode != "free" && cfg.payMode != "off" {
		return errors.New("MOCKMEE_PAYMENT_MODE must be wallet, free or off")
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
	client := &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	a := &app{
		cfg: cfg, db: db, now: time.Now, confirmations: confirmations, signer: signer{ed25519.NewKeyFromSeed(seed)},
		market: &coinGecko{client: client, base: "https://api.coingecko.com/api/v3", key: os.Getenv("COINGECKO_DEMO_API_KEY"), db: db},
		x:      xReader{client: client, bearer: cfg.xBearer},
	}
	if cfg.aiBase != "" && cfg.aiKey != "" && cfg.aiModel != "" {
		a.ai = aiExtractor{client: &http.Client{Timeout: 45 * time.Second}, base: cfg.aiBase, key: cfg.aiKey, model: cfg.aiModel}
	}
	if cfg.payMode == "wallet" {
		a.wallet, err = configuredWallet(startup, client)
		if err != nil {
			return err
		}
	}
	slog.Info("Payment mode", "mode", cfg.payMode, "ai", a.ai != nil, "x_api", cfg.xBearer != "")

	workerDone := make(chan struct{})
	worker, stopWorker := context.WithCancel(ctx)
	defer func() { stopWorker(); <-workerDone }()
	go func() {
		defer close(workerDone)
		a.work(worker)
	}()
	if start := os.Getenv("MOCKMEE_NOTARY_FROM"); start != "" {
		from, err := strconv.ParseInt(start, 10, 64)
		wallet, ok := a.wallet.(*devtoolWallet)
		if err != nil || from < 1 || !ok || cfg.payMode != "wallet" {
			return errors.New("notary requires a positive first sequence and devtool testnet wallet")
		}
		a.cfg.notaryFrom = from
		if val := os.Getenv("MOCKMEE_PUBLIC_ANCHOR_FROM"); val != "" {
			start, err := strconv.ParseInt(val, 10, 64)
			if err != nil || start < from {
				return errors.New("invalid first public anchor sequence")
			}
			a.cfg.publicFrom = start
		}
		done := make(chan struct{})
		defer func() { stopWorker(); <-done }()
		go func() {
			defer close(done)
			a.runNotary(worker, wallet)
		}()
	}

	address := os.Getenv("MOCKMEE_HTTP_ADDR")
	if address == "" {
		address = "127.0.0.1:8080"
	}
	server := &http.Server{Addr: address, Handler: a.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 90 * time.Second, IdleTimeout: 60 * time.Second}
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
	if dir := os.Getenv("DEVTOOL_WALLET_DIR"); dir != "" {
		bin := os.Getenv("DEVTOOL_BIN")
		if bin == "" {
			bin = "/opt/mockmee/bin/zcash-devtool"
		}
		if os.Getenv("DEVTOOL_ACCOUNT_UUID") == "" {
			return nil, errors.New("DEVTOOL_ACCOUNT_UUID is required with DEVTOOL_WALLET_DIR")
		}
		return &devtoolWallet{bin: bin, dir: dir, account: os.Getenv("DEVTOOL_ACCOUNT_UUID"), server: os.Getenv("DEVTOOL_SERVER"), every: 10 * time.Second}, nil
	}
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
