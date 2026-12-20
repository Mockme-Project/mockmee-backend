package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

type apiCoin struct {
	Symbol    string `json:"symbol"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Pair      string `json:"pair"`
	Unit      string `json:"unit"`
	Venue     string `json:"venue,omitempty"`
	Contract  string `json:"contract,omitempty"`
	Curve     string `json:"curve,omitempty"`
	MarketCap string `json:"market_cap,omitempty"`
}

var zecCoin = apiCoin{Symbol: "ZEC", Name: "Zcash", Kind: "native", Pair: "ZEC/USD", Unit: "usd"}

type parsedCall struct {
	Caller      string  `json:"caller"`
	Text        string  `json:"text"`
	PostedAt    string  `json:"posted_at"`
	Coin        apiCoin `json:"coin"`
	Direction   string  `json:"direction"`
	TargetLabel string  `json:"target_label"`
	TargetMult  string  `json:"target_mult"`
	CallPrice   string  `json:"call_price"`
	Deadline    string  `json:"deadline"`
}

type readRecord struct {
	ID             string     `json:"id"`
	Parsed         parsedCall `json:"parsed"`
	PostURL        string     `json:"post_url"`
	PostKey        string     `json:"post_key"`
	TextSource     string     `json:"text_source"`
	PostedAtSource string     `json:"posted_at_source"`
	ExtractedBy    string     `json:"extracted_by"`
	XVerified      bool       `json:"x_verified"`
	DeadlineAsked  string     `json:"deadline_requested,omitempty"`
	ExpiresAt      time.Time  `json:"expires_at"`
}

type readInput struct {
	Kind     string `json:"kind"`
	Value    string `json:"value"`
	PostedAt string `json:"posted_at"`
	Caller   string `json:"caller"`
}

type analysis struct {
	Status  string // found | none | invalid | unreadable
	Read    *readRecord
	Caller  string
	Text    string
	Prices  snapshot
	Details *unscoredPost
	Record  *postRecord
}

// This domain is separate from scored, paid ledger receipts. The signature
// attests to the source and observation, never to a prediction or authorship.
type postRecord struct {
	Kind       string       `json:"kind"`
	ObservedAt string       `json:"observed_at"`
	PostedAt   string       `json:"posted_at"`
	PostURL    string       `json:"post_url,omitempty"`
	Caller     string       `json:"caller"`
	Text       string       `json:"text"`
	TextSource string       `json:"text_source"`
	Symbols    []string     `json:"symbols,omitempty"`
	Contracts  []string     `json:"contracts,omitempty"`
	ZEC        *observation `json:"zec_usd,omitempty"`
}

type observation struct {
	Source string `json:"source"`
	First  point  `json:"first"`
	Last   point  `json:"last"`
}

type unscoredPost struct {
	Message   string   `json:"message"`
	Symbols   []string `json:"symbols,omitempty"`
	Contracts []string `json:"contracts,omitempty"`
}

var contractMention = regexp.MustCompile(`\b(0[xX][a-fA-F0-9]{40}|[1-9A-HJ-NP-Za-km-z]{32,44})\b`)
var postTicker = regexp.MustCompile(`[$#]([a-zA-Z][a-zA-Z0-9]{0,14})\b`)
var postLink = regexp.MustCompile(`(?i)https?://\S+`)
var evmContract = regexp.MustCompile(`(?i)^0x[0-9a-f]{40}$`)

func mentions(text string) (symbols, contracts []string) {
	text = postLink.ReplaceAllString(text, " ")
	seenSymbols := map[string]bool{}
	for _, m := range postTicker.FindAllStringSubmatch(text, -1) {
		symbol := strings.ToUpper(m[1])
		if !seenSymbols[symbol] {
			symbols = append(symbols, symbol)
			seenSymbols[symbol] = true
		}
	}
	if !seenSymbols["ZEC"] && zecWord.MatchString(text) {
		symbols = append(symbols, "ZEC")
	}
	seenContracts := map[string]bool{}
	for _, m := range contractMention.FindAllStringSubmatch(text, -1) {
		address := m[1]
		key := address
		if evmContract.MatchString(address) {
			key = strings.ToLower(address)
		} else if !solanaAddress(address) {
			continue
		}
		if !seenContracts[key] {
			contracts = append(contracts, address)
			seenContracts[key] = true
		}
	}
	return symbols, contracts
}

func solanaAddress(address string) bool {
	if len(address) < 32 || len(address) > 44 {
		return false
	}
	const alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
	var decoded, digit big.Int
	base := big.NewInt(58)
	for _, ch := range address {
		i := strings.IndexRune(alphabet, ch)
		if i < 0 {
			return false
		}
		decoded.Mul(&decoded, base).Add(&decoded, digit.SetInt64(int64(i)))
	}
	leadingZeros := len(address) - len(strings.TrimLeft(address, "1"))
	return leadingZeros+len(decoded.Bytes()) == 32
}

func noCall(caller, text, message string) analysis {
	symbols, contracts := mentions(text)
	if message == "" {
		switch {
		case zecWord.MatchString(text):
			message = "ZEC was mentioned without a measurable price target. No score was assigned."
		case len(symbols) > 0 || len(contracts) > 0:
			message = "You can check current prices for these tokens. Prediction scoring covers ZEC."
		default:
			message = "A check needs a ZEC price target, such as $ZEC to $500."
		}
	}
	return analysis{Status: "none", Caller: caller, Text: text, Details: &unscoredPost{Message: message, Symbols: symbols, Contracts: contracts}}
}

type readError struct {
	Status  int
	Code    string
	Message string
}

func (e *readError) Error() string { return e.Message }

var errUnavailable = &readError{http.StatusServiceUnavailable, "service_unavailable", "Checks are paused for a moment. Nothing was charged."}

// analyze reads a post, extracts the call and looks up the price at the post time.
// It is shared by the pre-payment read and the report card pipeline.
func (a *app) analyze(ctx context.Context, in readInput) (analysis, error) {
	var caller, text, postedSource, textSource, postURL, postKey string
	var posted time.Time
	var verified bool
	switch in.Kind {
	case "x_url":
		handle, id, ok := parseXURL(in.Value)
		if !ok {
			return analysis{Status: "invalid"}, nil
		}
		fetch, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		post, err := a.x.Fetch(fetch, handle, id)
		if errors.Is(err, errUnreadable) {
			return analysis{Status: "unreadable"}, nil
		}
		if err != nil {
			return analysis{}, errUnavailable
		}
		caller, text, posted, verified = post.Handle, post.Text, post.PostedAt, post.Verified
		postedSource, textSource, postURL, postKey = "x_snowflake", post.Source, "https://x.com/"+handle+"/status/"+id, "x:"+id
	case "text", "ocr_text":
		text = strings.TrimSpace(in.Value)
		if text == "" || len(text) > 4000 {
			return analysis{Status: "invalid"}, nil
		}
		t, err := time.Parse(time.RFC3339, in.PostedAt)
		if err != nil {
			return analysis{}, &readError{http.StatusUnprocessableEntity, "invalid_input", "Enter when the post was published."}
		}
		caller, posted, postedSource, textSource, postKey = callerOr(in.Caller), t.UTC().Truncate(time.Second), "user_input", "user_"+in.Kind, "t:"+sha256Hex(text)[:32]
	default:
		return analysis{Status: "invalid"}, nil
	}

	now := a.now()
	if posted.After(now) {
		return analysis{}, &readError{http.StatusUnprocessableEntity, "invalid_input", "The post date is in the future."}
	}
	record := func(reason string) (analysis, error) {
		res := noCall(caller, text, reason)
		res.Record = &postRecord{Kind: "mockmee.post.v1", ObservedAt: utc(now), PostedAt: utc(posted), PostURL: postURL,
			Caller: caller, Text: text, TextSource: textSource, Symbols: res.Details.Symbols, Contracts: res.Details.Contracts}
		return res, nil
	}
	if posted.Before(now.Add(-364 * 24 * time.Hour)) {
		return record("This post is outside the 364-day price history. Current token prices are still available.")
	}
	ext, by := a.extract(ctx, text)
	if ext.Found && ext.Symbol != "" && ext.Symbol != "ZEC" {
		return record("The target refers to another token. Prediction scoring covers ZEC.")
	}
	if !ext.Found || ext.Symbol != "ZEC" || !zecWord.MatchString(text) || ext.Direction != "long" && ext.Direction != "short" || ext.TargetValue <= 0 {
		return record("")
	}

	days := 7.0
	if ext.DeadlineDays != nil && *ext.DeadlineDays > 0 {
		days = min(max(*ext.DeadlineDays, 0.1), 30)
	}
	deadline := posted.Add(time.Duration(days * float64(24*time.Hour))).UTC().Truncate(time.Second)
	asked := ""
	if latest := now.Add(-time.Hour).Truncate(time.Hour); deadline.After(latest) {
		// The caller's window is still running. Check up to the latest complete hour and keep their deadline on the receipt.
		if latest.Sub(posted) >= 2*time.Hour {
			asked, deadline = utc(deadline), latest
		}
	}
	if err := checkWindow(posted, deadline, now); err != nil {
		return record(err.Error())
	}
	prices, err := a.market.History(ctx, posted, deadline)
	if err != nil {
		return analysis{}, errUnavailable
	}
	call, err := callPriceOf(prices, posted, deadline)
	if err != nil {
		return analysis{}, &readError{http.StatusUnprocessableEntity, "price_unavailable", "There is no price data for ZEC around the time of this post."}
	}
	mult, label, err := targetMultiple(ext, call)
	if err != nil {
		return record("The target needs to match the direction of the ZEC call.")
	}
	rec := &readRecord{
		ID: "rd_" + randHex(10), PostURL: postURL, PostKey: postKey, TextSource: textSource,
		PostedAtSource: postedSource, ExtractedBy: by, XVerified: verified, DeadlineAsked: asked, ExpiresAt: now.Add(30 * time.Minute).UTC(),
		Parsed: parsedCall{
			Caller: caller, Text: text, PostedAt: utc(posted), Coin: zecCoin, Direction: ext.Direction,
			TargetLabel: label, TargetMult: mult.StringFixed(4), CallPrice: call.String(), Deadline: utc(deadline),
		},
	}
	return analysis{Status: "found", Read: rec, Caller: caller, Text: text, Prices: prices}, nil
}

func checkWindow(posted, deadline, now time.Time) error {
	if deadline.Sub(posted) < 2*time.Hour || deadline.Sub(posted) > 30*24*time.Hour {
		return &readError{http.StatusUnprocessableEntity, "invalid_input", "Use a window of 2 hours to 30 days after the post."}
	}
	if deadline.After(now.Add(-time.Hour)) {
		return &readError{http.StatusUnprocessableEntity, "call_still_open", "This post is too new to check. Prices are checked up to one hour ago, and a check needs at least 2 hours after the post."}
	}
	return nil
}

// targetMultiple turns the caller's target into a multiple of the call price.
func targetMultiple(e extraction, call decimal.Decimal) (decimal.Decimal, string, error) {
	v := decimal.NewFromFloat(e.TargetValue)
	var mult decimal.Decimal
	switch e.TargetType {
	case "usd":
		mult = v.Div(call)
	case "multiple":
		mult = v
		if e.Direction == "short" {
			mult = decimal.NewFromInt(1).Div(v)
		}
	case "percent":
		pct := v.Div(decimal.NewFromInt(100))
		if e.Direction == "short" {
			mult = decimal.NewFromInt(1).Sub(pct)
		} else {
			mult = decimal.NewFromInt(1).Add(pct)
		}
	default:
		return decimal.Zero, "", errors.New("unknown target type")
	}
	one := decimal.NewFromInt(1)
	if !mult.IsPositive() || mult.GreaterThan(decimal.NewFromInt(1000)) ||
		e.Direction == "long" && !mult.GreaterThan(one) || e.Direction == "short" && !mult.LessThan(one) {
		return decimal.Zero, "", errors.New("target does not match the direction")
	}
	label := strings.TrimSpace(e.TargetLabel)
	if label == "" || len(label) > 40 {
		label = fmt.Sprintf("%sx", mult.StringFixed(2))
	}
	return mult, label, nil
}

func (a *app) read(w http.ResponseWriter, r *http.Request) {
	if !a.reads.allow(clientKey(r), 20, time.Minute, a.now()) {
		w.Header().Set("Retry-After", "60")
		apiErr(w, http.StatusTooManyRequests, "rate_limited", "Too many checks from this connection. Try again in a minute.")
		return
	}
	var body struct {
		Input readInput `json:"input"`
	}
	if !decodeBody(w, r, &body, 32<<10) {
		return
	}
	res, err := a.analyze(r.Context(), body.Input)
	defer func() { slog.Info("read", "kind", body.Input.Kind, "status", res.Status, "ok", err == nil) }()
	if err != nil {
		var re *readError
		if errors.As(err, &re) {
			apiErr(w, re.Status, re.Code, re.Message)
		} else {
			apiErr(w, http.StatusServiceUnavailable, "service_unavailable", errUnavailable.Message)
		}
		return
	}
	switch res.Status {
	case "found":
		if err := a.saveRead(r.Context(), res.Read); err != nil {
			apiErr(w, http.StatusServiceUnavailable, "service_unavailable", errUnavailable.Message)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "found", "read_id": res.Read.ID, "expires_at": res.Read.ExpiresAt, "parsed": res.Read.Parsed,
			"caller_meta": map[string]any{"x_verified": res.Read.XVerified, "text_source": res.Read.TextSource, "extracted_by": res.Read.ExtractedBy},
		})
	case "none":
		response := map[string]any{"status": "none", "caller": res.Caller, "text": res.Text, "details": res.Details}
		if rec := res.Record; rec != nil && len(a.signer.key) > 0 {
			posted, _ := time.Parse(time.RFC3339, rec.PostedAt)
			end := a.now().Add(-time.Hour).Truncate(time.Hour)
			if week := posted.Add(7 * 24 * time.Hour); week.Before(end) {
				end = week
			}
			if a.market != nil && slices.Contains(rec.Symbols, "ZEC") && end.Sub(posted) >= 2*time.Hour && !posted.Before(a.now().Add(-364*24*time.Hour)) {
				ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
				defer cancel()
				if history, err := a.market.History(ctx, posted, end); err == nil {
					if pts, _, err := window(history, posted, end); err == nil {
						rec.ZEC = &observation{Source: history.Source, First: pts[0], Last: pts[len(pts)-1]}
					}
				}
			}
			if body, digest, err := canonical(rec); err == nil {
				response["record"] = a.signer.envelope(body, digest)
			}
		}
		writeJSON(w, http.StatusOK, response)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"status": res.Status})
	}
}

func (a *app) saveRead(ctx context.Context, rec *readRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = a.db.Exec(ctx, `INSERT INTO mm_reads(id, data, expires_at) VALUES($1, $2, $3)`, rec.ID, data, rec.ExpiresAt)
	if err == nil {
		_, _ = a.db.Exec(ctx, `DELETE FROM mm_reads WHERE expires_at < now() - interval '1 hour'`)
	}
	return err
}

func (a *app) loadRead(ctx context.Context, id string) (*readRecord, error) {
	var raw []byte
	err := a.db.QueryRow(ctx, `SELECT data FROM mm_reads WHERE id = $1 AND expires_at > now()`, id).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errReadExpired
	}
	if err != nil {
		return nil, err
	}
	var rec readRecord
	return &rec, json.Unmarshal(raw, &rec)
}

var errReadExpired = errors.New("the read expired")

var handlePattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,15}$`)

// callerOr returns the handle typed next to a pasted post, or "unknown". It is
// unverified: the receipt records the text as user input, not as read from X.
func callerOr(handle string) string {
	handle = strings.TrimPrefix(strings.TrimSpace(handle), "@")
	if handlePattern.MatchString(handle) {
		return handle
	}
	return "unknown"
}
