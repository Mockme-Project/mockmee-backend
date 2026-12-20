package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

type confirmed struct {
	Direction   string `json:"direction"`
	TargetLabel string `json:"target_label"`
	TargetMult  string `json:"target_mult"`
	Deadline    string `json:"deadline"`
}

type orderReceipt struct {
	Seq           int64  `json:"seq"`
	AccessKey     string `json:"access_key"`
	OwnerToken    string `json:"owner_token"`
	PendingNotary bool   `json:"pending_notary"`
}

type failedLink struct {
	Link   string `json:"link"`
	Reason string `json:"reason"`
}

type orderData struct {
	Kind          string              `json:"kind"` // check | report
	Status        string              `json:"status"`
	Stage         string              `json:"stage,omitempty"`
	Err           string              `json:"err,omitempty"`
	Tries         int                 `json:"tries"`
	Delayed       bool                `json:"delayed,omitempty"`
	Read          *readRecord         `json:"read,omitempty"`
	Confirmed     *confirmed          `json:"confirmed,omitempty"`
	Edited        []string            `json:"edited"`
	Publish       bool                `json:"publish"`
	ReturnAddress string              `json:"return_address,omitempty"`
	AmountZat     int64               `json:"amount_zat"`
	ReceivedZat   int64               `json:"received_zat"`
	Confirmations int64               `json:"confirmations"`
	Invoice       *invoice            `json:"invoice,omitempty"`
	ExpiresAt     time.Time           `json:"expires_at"`
	FirstSeen     map[string]struct{} `json:"first_seen,omitempty"`
	Prices        *snapshot           `json:"prices,omitempty"`
	Receipt       *orderReceipt       `json:"receipt,omitempty"`
	Links         []string            `json:"links,omitempty"`
	Handle        string              `json:"handle,omitempty"`
	Done          int                 `json:"done,omitempty"`
	Rows          []orderReceipt      `json:"rows,omitempty"`
	Failed        []failedLink        `json:"failed,omitempty"`
}

func (a *app) paymentOn() bool { return a.cfg.payMode != "off" }

func orderSession(r *http.Request) (string, bool) {
	token, ok := bearer(r)
	if !ok || len(token) < 16 || len(token) > 128 {
		return "", false
	}
	return sha256Hex(token), true
}

func (a *app) loadOrder(ctx context.Context, id, tokenHash string) (orderData, error) {
	var raw []byte
	if err := a.db.QueryRow(ctx, `SELECT data FROM mm_orders WHERE id = $1 AND token_hash = $2`, id, tokenHash).Scan(&raw); err != nil {
		return orderData{}, err
	}
	var o orderData
	return o, json.Unmarshal(raw, &o)
}

func (a *app) authOrder(w http.ResponseWriter, r *http.Request) (string, string, orderData, bool) {
	hash, ok := orderSession(r)
	if !ok {
		apiErr(w, http.StatusUnauthorized, "invalid_input", "A valid order token is required.")
		return "", "", orderData{}, false
	}
	id := r.PathValue("id")
	o, err := a.loadOrder(r.Context(), id, hash)
	if errors.Is(err, pgx.ErrNoRows) {
		apiErr(w, http.StatusNotFound, "not_found", "Order not found.")
		return "", "", orderData{}, false
	}
	if err != nil {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The order service is temporarily unavailable. Retry this request.")
		return "", "", orderData{}, false
	}
	return id, hash, o, true
}

func (a *app) payInfo(ctx context.Context, o orderData) map[string]any {
	remaining := max(o.AmountZat-o.ReceivedZat, 0)
	usd := "0.00"
	if spot, err := a.market.Spot(ctx); err == nil {
		usd = spot.Mul(decimal.NewFromInt(remaining)).Div(decimal.NewFromInt(100_000_000)).StringFixed(2)
	}
	address, uri := "", ""
	if o.Invoice != nil {
		address, uri = o.Invoice.Address, paymentURI(o.Invoice.Address, remaining)
	}
	return map[string]any{
		"address": address, "amount_zec": zec(remaining), "usd": usd, "zip321_uri": uri,
		"expires_at": o.ExpiresAt, "confirmations_required": a.confirmations,
	}
}

func (a *app) orderState(ctx context.Context, id string, o orderData) map[string]any {
	status := o.Status
	if (status == "waiting" || status == "underpaid") && !a.now().Before(o.ExpiresAt) {
		status = "expired"
	}
	m := map[string]any{
		"order_id": id, "status": status, "received_zec": zec(o.ReceivedZat), "confirmations": o.Confirmations,
		"confirmations_required": a.confirmations, "expires_at": o.ExpiresAt,
	}
	if status == "underpaid" {
		m["remaining_zec"] = zec(o.AmountZat - o.ReceivedZat)
	}
	if status == "waiting" || status == "underpaid" {
		m["pay"] = a.payInfo(ctx, o)
	}
	if status == "failed" {
		m["error"] = o.Err
	}
	if status == "confirmed" {
		m["stage"] = cmpOr(o.Stage, "pricing")
		if o.Delayed {
			m["notarize_delayed"] = true
		}
		if o.Kind == "report" {
			m["progress"] = map[string]int{"done": o.Done, "total": len(o.Links)}
		}
		if o.Receipt != nil {
			receipt := *o.Receipt
			if row, err := a.receiptBySeq(ctx, receipt.Seq); err == nil {
				receipt.PendingNotary = row.Pending
			}
			m["receipt"] = receipt
		}
	}
	return m
}

func cmpOr(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

type orderRequest struct {
	ReadID    string `json:"read_id"`
	Confirmed struct {
		Coin        struct{ Symbol, Pair string } `json:"coin"`
		Direction   string                        `json:"direction"`
		TargetLabel string                        `json:"target_label"`
		TargetMult  string                        `json:"target_mult"`
		Deadline    string                        `json:"deadline"`
	} `json:"confirmed"`
	EditedFields  []string `json:"edited_fields"`
	Publish       bool     `json:"publish"`
	ReturnAddress *string  `json:"return_address"`
}

func validReturnAddress(s string) bool {
	return strings.HasPrefix(s, "utest1") && len(s) > 30 && len(s) < 512 &&
		strings.IndexFunc(s, func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') }) == -1
}

func (a *app) createOrder(w http.ResponseWriter, r *http.Request) {
	if !a.paymentOn() {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "Checkout is awaiting wallet setup. Nothing was charged.")
		return
	}
	if !a.freeAllowed(w, r) {
		return
	}
	var req orderRequest
	if !decodeBody(w, r, &req, 32<<10) {
		return
	}
	rec, err := a.loadRead(r.Context(), req.ReadID)
	if errors.Is(err, errReadExpired) {
		apiErr(w, http.StatusGone, "read_expired", "This read expired. Read the post again.")
		return
	}
	if err != nil {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", errUnavailable.Message)
		return
	}
	c := confirmed{Direction: req.Confirmed.Direction, TargetLabel: strings.TrimSpace(req.Confirmed.TargetLabel), TargetMult: req.Confirmed.TargetMult, Deadline: req.Confirmed.Deadline}
	edited, verr := a.validateConfirmed(rec, req.Confirmed.Coin.Symbol, &c)
	if verr != nil {
		apiErr(w, verr.Status, verr.Code, verr.Message)
		return
	}
	o := orderData{Kind: "check", Status: "waiting", Read: rec, Confirmed: &c, Edited: edited, Publish: req.Publish, AmountZat: a.cfg.priceZat}
	if req.ReturnAddress != nil && *req.ReturnAddress != "" {
		if !validReturnAddress(*req.ReturnAddress) {
			apiErr(w, http.StatusUnprocessableEntity, "invalid_input", "Enter a Zcash testnet unified address (utest1…).")
			return
		}
		o.ReturnAddress = *req.ReturnAddress
	}
	id, token, err := a.newOrder(r.Context(), &o)
	if err != nil {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The order service is temporarily unavailable. Retry this request.")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"order_id": id, "order_token": token, "status": o.Status, "pay": a.payInfo(r.Context(), o),
	})
}

// validateConfirmed re-checks what the payer confirmed against the stored read
// and returns the fields that differ from what the reader found.
func (a *app) validateConfirmed(rec *readRecord, symbol string, c *confirmed) ([]string, *readError) {
	bad := func(msg string) *readError { return &readError{http.StatusUnprocessableEntity, "invalid_input", msg} }
	if symbol != "ZEC" {
		return nil, &readError{http.StatusUnprocessableEntity, "out_of_scope", "mockme checks ZEC calls only for now."}
	}
	if c.Direction != "long" && c.Direction != "short" {
		return nil, bad("Direction must be long or short.")
	}
	mult, err := decimal.NewFromString(c.TargetMult)
	one := decimal.NewFromInt(1)
	if err != nil || !mult.IsPositive() || mult.GreaterThan(decimal.NewFromInt(1000)) ||
		c.Direction == "long" && !mult.GreaterThan(one) || c.Direction == "short" && !mult.LessThan(one) {
		return nil, bad("The target must be above the call price for a long call, or below it for a short call.")
	}
	if c.TargetLabel == "" || len(c.TargetLabel) > 40 {
		return nil, bad("Enter the target as the caller wrote it.")
	}
	deadline, err := time.Parse(time.RFC3339, c.Deadline)
	posted, perr := time.Parse(time.RFC3339, rec.Parsed.PostedAt)
	if err != nil || perr != nil {
		return nil, bad("The deadline is not a valid date.")
	}
	deadline = deadline.UTC().Truncate(time.Second)
	c.Deadline = utc(deadline)
	if err := checkWindow(posted, deadline, a.now()); err != nil {
		return nil, err.(*readError)
	}
	var edited []string
	if c.Direction != rec.Parsed.Direction {
		edited = append(edited, "direction")
	}
	if c.TargetLabel != rec.Parsed.TargetLabel || !mult.Equal(decimal.RequireFromString(rec.Parsed.TargetMult)) {
		edited = append(edited, "target")
	}
	if c.Deadline != rec.Parsed.Deadline {
		edited = append(edited, "deadline")
	}
	return edited, nil
}

// newOrder stores the order and, in wallet mode, derives a fresh payment address for it.
func (a *app) newOrder(ctx context.Context, o *orderData) (string, string, error) {
	id, token := "ord_"+randHex(8), randHex(32)
	o.ExpiresAt = a.now().UTC().Add(15 * time.Minute)
	address := (*string)(nil)
	switch a.cfg.payMode {
	case "wallet":
		inv, err := a.freshInvoice(ctx)
		if err != nil {
			return "", "", err
		}
		o.Invoice, address = &inv, &inv.Address
	case "free":
		o.Status, o.Stage = "confirmed", "pricing"
		o.Confirmations = a.confirmations
		o.ReceivedZat = o.AmountZat
	}
	data, err := json.Marshal(o)
	if err != nil {
		return "", "", err
	}
	_, err = a.db.Exec(ctx, `INSERT INTO mm_orders(id, token_hash, pay_address, active, data) VALUES($1,$2,$3,true,$4)`,
		id, sha256Hex(token), address, data)
	return id, token, err
}

func (a *app) freshInvoice(ctx context.Context) (invoice, error) {
	var index int64
	if err := a.db.QueryRow(ctx, `SELECT nextval('mm_div_seq')`).Scan(&index); err != nil {
		return invoice{}, err
	}
	return a.wallet.CreateInvoice(ctx, index)
}

func (a *app) orderStatus(w http.ResponseWriter, r *http.Request) {
	if id, _, o, ok := a.authOrder(w, r); ok {
		writeJSON(w, http.StatusOK, a.orderState(r.Context(), id, o))
	}
}

func (a *app) renewOrder(w http.ResponseWriter, r *http.Request) {
	id, hash, o, ok := a.authOrder(w, r)
	if !ok {
		return
	}
	if a.cfg.payMode != "wallet" || o.Kind != "check" && o.Kind != "report" {
		apiErr(w, http.StatusConflict, "invalid_input", "This order cannot be renewed.")
		return
	}
	if o.Status == "confirmed" || o.Status == "failed" || o.ReceivedZat > 0 || a.now().Before(o.ExpiresAt) {
		apiErr(w, http.StatusConflict, "invalid_input", "This order can only be renewed after it expires without a payment.")
		return
	}
	inv, err := a.freshInvoice(r.Context())
	if err != nil {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The wallet is not ready. Try again shortly.")
		return
	}
	o.Invoice, o.Status, o.FirstSeen = &inv, "waiting", nil
	o.ExpiresAt = a.now().UTC().Add(15 * time.Minute)
	data, _ := json.Marshal(o)
	if _, err := a.db.Exec(r.Context(), `UPDATE mm_orders SET data = $3, pay_address = $4, active = true, next_poll = now() WHERE id = $1 AND token_hash = $2`,
		id, hash, data, inv.Address); err != nil {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The order service is temporarily unavailable. Retry this request.")
		return
	}
	writeJSON(w, http.StatusOK, a.orderState(r.Context(), id, o))
}

func (a *app) cancelOrder(w http.ResponseWriter, r *http.Request) {
	id, hash, o, ok := a.authOrder(w, r)
	if !ok {
		return
	}
	if o.ReceivedZat > 0 || o.Status == "confirmed" || o.Status == "confirming" {
		apiErr(w, http.StatusConflict, "invalid_input", "A payment is already visible, so this order can't be cancelled.")
		return
	}
	_, _ = a.db.Exec(r.Context(), `DELETE FROM mm_orders WHERE id = $1 AND token_hash = $2`, id, hash)
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (a *app) returnAddress(w http.ResponseWriter, r *http.Request) {
	id, hash, o, ok := a.authOrder(w, r)
	if !ok {
		return
	}
	var body struct {
		Address string `json:"address"`
	}
	if !decodeBody(w, r, &body, 4<<10) {
		return
	}
	if !validReturnAddress(body.Address) {
		apiErr(w, http.StatusUnprocessableEntity, "invalid_input", "Enter a Zcash testnet unified address (utest1…).")
		return
	}
	o.ReturnAddress = body.Address
	data, _ := json.Marshal(o)
	_, _ = a.db.Exec(r.Context(), `UPDATE mm_orders SET data = $3 WHERE id = $1 AND token_hash = $2`, id, hash, data)
	writeJSON(w, http.StatusOK, map[string]any{})
}

/* ---------- background worker ---------- */

func (a *app) work(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for range 20 {
				job, cancel := context.WithTimeout(ctx, 90*time.Second)
				err := a.workOne(job)
				cancel()
				if errors.Is(err, pgx.ErrNoRows) || ctx.Err() != nil {
					break
				}
				if err != nil {
					slog.Warn("Order worker will retry", "error", err)
					break
				}
			}
		}
	}
}

func (a *app) workOne(ctx context.Context) error {
	tx, err := a.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	var id string
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT id, data FROM mm_orders WHERE active AND next_poll <= now() ORDER BY next_poll LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&id, &raw); err != nil {
		return err
	}
	var o orderData
	if err := json.Unmarshal(raw, &o); err != nil {
		return err
	}
	delay, active := 5*time.Second, true
	now := a.now()
	switch o.Status {
	case "confirmed":
		if o.Stage == "done" {
			active = false
		} else {
			delay = a.advance(ctx, &o)
		}
	case "waiting", "underpaid", "confirming", "expired", "late_payment":
		if a.wallet != nil && o.Invoice != nil {
			notes, err := a.wallet.Notes(ctx, *o.Invoice)
			if err == nil {
				err = o.observe(notes, a.confirmations, now)
			}
			if err != nil {
				slog.Warn("Wallet scan failed", "type", fmt.Sprintf("%T", err))
			}
		}
		if o.Status == "expired" || o.Status == "late_payment" {
			delay = time.Minute
			active = now.Before(o.ExpiresAt.Add(24 * time.Hour))
		}
	default:
		active = false
	}
	data, err := json.Marshal(o)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE mm_orders SET active = $2, data = $3, next_poll = now() + make_interval(secs => $4) WHERE id = $1`,
		id, active, data, delay.Seconds()); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// observe reconciles wallet notes with the order. Late payments never confirm it.
func (o *orderData) observe(notes []walletNote, required int64, now time.Time) error {
	if o.Invoice == nil {
		return nil
	}
	if o.FirstSeen == nil {
		o.FirstSeen = make(map[string]struct{})
	}
	seen := make(map[string]struct{})
	var received, timely int64
	depth := make([]int64, required+1)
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
		if _, dup := seen[id]; dup {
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
		// A delayed wallet scan can find a payment already mined before expiry.
		if now.Before(o.ExpiresAt) || (!note.MinedAt.IsZero() && note.MinedAt.Before(o.ExpiresAt)) {
			o.FirstSeen[id] = struct{}{}
		}
		if _, ok := o.FirstSeen[id]; ok {
			timely += amount
			for d := int64(1); d <= min(required, note.Confirmations); d++ {
				depth[d] += amount
			}
		}
	}
	o.ReceivedZat, o.Confirmations = received, 0
	switch {
	case depth[required] >= o.AmountZat:
		o.Status, o.Stage, o.Confirmations = "confirmed", "pricing", required
	case timely >= o.AmountZat:
		o.Status = "confirming"
		for d := int64(1); d < required && depth[d] >= o.AmountZat; d++ {
			o.Confirmations = d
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

// advance moves a paid order one stage forward and returns how long to wait before the next tick.
func (a *app) advance(ctx context.Context, o *orderData) time.Duration {
	var err error
	if o.Kind == "report" {
		err = a.advanceReport(ctx, o)
	} else {
		err = a.advanceCheck(ctx, o)
	}
	if err != nil {
		o.Tries++
		slog.Warn("Order stage failed", "stage", o.Stage, "try", o.Tries, "error", err)
		if o.Tries >= 6 {
			o.Status, o.Err = "failed", "We could not finish this receipt. If you paid, the order is kept so it can be refunded."
		}
		return 15 * time.Second
	}
	return 2 * time.Second
}

func (a *app) advanceCheck(ctx context.Context, o *orderData) error {
	rec, c := o.Read, o.Confirmed
	posted, _ := time.Parse(time.RFC3339, rec.Parsed.PostedAt)
	deadline, err := time.Parse(time.RFC3339, c.Deadline)
	if err != nil {
		return err
	}
	switch cmpOr(o.Stage, "pricing") {
	case "pricing":
		prices, err := a.market.History(ctx, posted, deadline)
		if err != nil {
			return err
		}
		o.Prices, o.Stage = &prices, "computing"
	case "computing":
		mult := decimal.RequireFromString(c.TargetMult)
		if _, err := compute(*o.Prices, posted, deadline, c.Direction, mult); err != nil {
			return err
		}
		o.Stage = "notarizing"
	case "notarizing":
		rcpt, err := a.issueFor(ctx, o.Prices, callSpec{
			PostURL: rec.PostURL, PostKey: rec.PostKey, Caller: rec.Parsed.Caller, Text: rec.Parsed.Text, PostedAt: posted,
			PostedAtSource: rec.PostedAtSource, TextSource: rec.TextSource, ExtractedBy: rec.ExtractedBy, XVerified: rec.XVerified, DeadlineAsked: askedFor(rec, c.Deadline),
			Direction: c.Direction, TargetLabel: c.TargetLabel, TargetMult: c.TargetMult, Deadline: deadline,
			Edited: o.Edited, Publish: o.Publish, Paid: paidFor(a, o.AmountZat),
		})
		if err != nil {
			return err
		}
		o.Receipt, o.Prices, o.Stage = &rcpt, nil, "memo"
	case "memo":
		o.Stage = "done"
	}
	return nil
}

func paidFor(a *app, zat int64) int64 {
	if a.cfg.payMode == "free" {
		return 0
	}
	return zat
}

type callSpec struct {
	PostURL, PostKey, Caller, Text          string
	PostedAt, Deadline                      time.Time
	PostedAtSource, TextSource, ExtractedBy string
	XVerified                               bool
	Direction, TargetLabel, TargetMult      string
	DeadlineAsked                           string
	Edited                                  []string
	Publish                                 bool
	Paid                                    int64
}

// issueFor computes the result from the price snapshot and writes the receipt to the ledger.
func (a *app) issueFor(ctx context.Context, prices *snapshot, s callSpec) (orderReceipt, error) {
	res, err := compute(*prices, s.PostedAt, s.Deadline, s.Direction, decimal.RequireFromString(s.TargetMult))
	if err != nil {
		return orderReceipt{}, err
	}
	in, err := a.issue(ctx, issueInput{
		Body: receiptBody{
			PostURL: s.PostURL, Caller: s.Caller, XVerified: s.XVerified, PostedAt: utc(s.PostedAt), PostedAtSource: s.PostedAtSource,
			Text: s.Text, TextSource: s.TextSource, Coin: zecCoin, Direction: s.Direction, TargetLabel: s.TargetLabel,
			TargetMult: s.TargetMult, Deadline: utc(s.Deadline), DeadlineAsked: s.DeadlineAsked, ExtractedBy: s.ExtractedBy, EditedFields: s.Edited,
			PriceSource: prices.Source, CallPrice: res.CallPrice.String(), Peak: res.Peak.String(), PeakAt: res.PeakAt,
			Low: res.Low.String(), LowAt: res.LowAt, Now: res.Now.String(), HitAt: res.HitAt, Result: res.Multiple,
			USD100: res.USD100, Verdict: res.Verdict,
		},
		Published: s.Publish, Spark: res.Spark, Series: res.Series, PostKey: s.PostKey, PaidZat: s.Paid,
	})
	if err != nil {
		return orderReceipt{}, err
	}
	// Writing the hash to Zcash needs a synced wallet. Until then the receipt stays pending.
	return orderReceipt{Seq: in.Seq, AccessKey: in.AccessKey, OwnerToken: in.OwnerToken, PendingNotary: true}, nil
}

/* ---------- report card ---------- */

func (a *app) createReport(w http.ResponseWriter, r *http.Request) {
	if !a.paymentOn() {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "Checkout is awaiting wallet setup. Nothing was charged.")
		return
	}
	if !a.freeAllowed(w, r) {
		return
	}
	var req struct {
		Links         []string `json:"links"`
		Publish       bool     `json:"publish"`
		ReturnAddress *string  `json:"return_address"`
	}
	if !decodeBody(w, r, &req, 32<<10) {
		return
	}
	if len(req.Links) < 1 || len(req.Links) > 10 {
		apiErr(w, http.StatusUnprocessableEntity, "invalid_input", "Add 1 to 10 post links.")
		return
	}
	var handle string
	links := make([]string, 0, len(req.Links))
	for _, l := range req.Links {
		h, _, ok := parseXURL(l)
		if !ok {
			apiErr(w, http.StatusUnprocessableEntity, "invalid_input", "Every link must point to a single post on X.")
			return
		}
		if handle != "" && !strings.EqualFold(handle, h) {
			apiErr(w, http.StatusUnprocessableEntity, "invalid_input", "All posts must be from the same account.")
			return
		}
		handle = h
		links = append(links, strings.TrimSpace(l))
	}
	o := orderData{Kind: "report", Status: "waiting", Links: links, Handle: handle, Publish: req.Publish, AmountZat: a.cfg.priceZat * int64(len(links))}
	if req.ReturnAddress != nil && *req.ReturnAddress != "" {
		if !validReturnAddress(*req.ReturnAddress) {
			apiErr(w, http.StatusUnprocessableEntity, "invalid_input", "Enter a Zcash testnet unified address (utest1…).")
			return
		}
		o.ReturnAddress = *req.ReturnAddress
	}
	id, token, err := a.newOrder(r.Context(), &o)
	if err != nil {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The order service is temporarily unavailable. Retry this request.")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"order_id": id, "order_token": token, "handle": handle, "count": len(links), "pay": a.payInfo(r.Context(), o),
	})
}

// advanceReport reads one post per tick so the frontend can show progress.
func (a *app) advanceReport(ctx context.Context, o *orderData) error {
	if o.Done >= len(o.Links) {
		o.Stage = "done"
		return nil
	}
	o.Stage = "pricing"
	link := o.Links[o.Done]
	res, err := a.analyze(ctx, readInput{Kind: "x_url", Value: link})
	var re *readError
	switch {
	case errors.As(err, &re):
		o.Failed = append(o.Failed, failedLink{Link: link, Reason: re.Message})
	case err != nil:
		return err
	case res.Status == "unreadable":
		o.Failed = append(o.Failed, failedLink{Link: link, Reason: "The post is deleted or private."})
	case res.Status == "none":
		o.Failed = append(o.Failed, failedLink{Link: link, Reason: res.Details.Message})
	case res.Status != "found":
		o.Failed = append(o.Failed, failedLink{Link: link, Reason: "No price call found in this post."})
	default:
		p, rec := res.Read.Parsed, res.Read
		posted, _ := time.Parse(time.RFC3339, p.PostedAt)
		deadline, _ := time.Parse(time.RFC3339, p.Deadline)
		rcpt, err := a.issueFor(ctx, &res.Prices, callSpec{
			PostURL: rec.PostURL, PostKey: rec.PostKey, Caller: p.Caller, Text: p.Text, PostedAt: posted,
			PostedAtSource: rec.PostedAtSource, TextSource: rec.TextSource, ExtractedBy: rec.ExtractedBy, XVerified: rec.XVerified, DeadlineAsked: rec.DeadlineAsked,
			Direction: p.Direction, TargetLabel: p.TargetLabel, TargetMult: p.TargetMult, Deadline: deadline,
			Publish: o.Publish, Paid: paidFor(a, a.cfg.priceZat),
		})
		if err != nil {
			return err
		}
		o.Rows = append(o.Rows, rcpt)
	}
	o.Done++
	if o.Done >= len(o.Links) {
		o.Stage = "done"
	}
	return nil
}

func (a *app) reportResult(w http.ResponseWriter, r *http.Request) {
	_, _, o, ok := a.authOrder(w, r)
	if !ok {
		return
	}
	if o.Kind != "report" || o.Status != "confirmed" || o.Stage != "done" {
		apiErr(w, http.StatusConflict, "invalid_input", "The report is not ready yet.")
		return
	}
	rows := make([]map[string]any, 0, len(o.Rows))
	for _, rc := range o.Rows {
		row, err := a.receiptBySeq(r.Context(), rc.Seq)
		if err != nil {
			continue
		}
		m := row.api()
		m["access_key"], m["owner_token"] = rc.AccessKey, rc.OwnerToken
		rows = append(rows, m)
	}
	failed := o.Failed
	if failed == nil {
		failed = []failedLink{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows, "failed": failed})
}

// freeAllowed throttles checks that skip payment, so a public testnet server cannot be flooded.
func (a *app) freeAllowed(w http.ResponseWriter, r *http.Request) bool {
	if a.cfg.payMode != "free" || a.free.allow(clientKey(r), a.cfg.freeHour, time.Hour, a.now()) {
		return true
	}
	w.Header().Set("Retry-After", "3600")
	apiErr(w, http.StatusTooManyRequests, "rate_limited", "Too many free test checks from this connection. Try again later.")
	return false
}

// askedFor keeps the caller's own deadline on the receipt only when the payer did not change ours.
func askedFor(rec *readRecord, deadline string) string {
	if deadline == rec.Parsed.Deadline {
		return rec.DeadlineAsked
	}
	return ""
}
