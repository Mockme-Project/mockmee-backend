package main

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func TestSnowflakeTime(t *testing.T) {
	got, err := snowflakeTime("1869422301554876416")
	if err != nil || got.Year() != 2024 || got.Month() != time.December {
		t.Fatalf("unexpected time %v %v", got, err)
	}
}

func TestParseXURL(t *testing.T) {
	h, id, ok := parseXURL("https://x.com/zcash_fan/status/1869422301554876416?s=20")
	if !ok || h != "zcash_fan" || id != "1869422301554876416" {
		t.Fatalf("got %q %q %v", h, id, ok)
	}
	if h, id, ok := parseXURL("mobile.twitter.com/Yahto_113/status/2133997783200014732?s=20"); !ok || h != "Yahto_113" || id != "2133997783200014732" {
		t.Fatalf("mobile post: got %q %q %v", h, id, ok)
	}
	for _, bad := range []string{"https://x.com/zcash_fan", "https://example.com/a/status/123456", "https://x.com/a/status/123456more", "not a url"} {
		if _, _, ok := parseXURL(bad); ok {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestOEmbedText(t *testing.T) {
	html := `<blockquote><p lang="en">$ZEC to $1,000 &amp; beyond<br>by next week <a href="https://t.co/x">pic.twitter.com/x</a></p>&mdash; A (@a)</blockquote>`
	if got := oembedText(html); got != "$ZEC to $1,000 & beyond\nby next week pic.twitter.com/x" {
		t.Fatalf("got %q", got)
	}
}

func TestRulesExtract(t *testing.T) {
	cases := []struct {
		text      string
		found     bool
		symbol    string
		direction string
		kind      string
		value     float64
	}{
		{"$ZEC breaks $1,000 this week. Loaded my bag.", true, "ZEC", "long", "usd", 1000},
		{"Zcash going 3x from here", true, "ZEC", "long", "multiple", 3},
		{"shorting ZEC, it falls below $20", true, "ZEC", "short", "usd", 20},
		{"$BTC to $200k", true, "BTC", "", "", 0},
		{"$ZEC leads privacy. $ZOGE to $1", false, "", "", "", 0},
		{"$ZEC to $600. $ZOGE to $1", true, "ZEC", "long", "usd", 600},
		{"good morning everyone", false, "", "", "", 0},
	}
	for _, c := range cases {
		got := rulesExtract(c.text)
		if got.Found != c.found || got.Symbol != c.symbol || got.Direction != c.direction || got.TargetType != c.kind || got.TargetValue != c.value {
			t.Errorf("%q: got %+v", c.text, got)
		}
	}
}

func TestReadPostWithContractButNoPriceTarget(t *testing.T) {
	const address = "61ZExsqwkQdbSBDjkPYya4UFHGvCtDCTAzz34iYuf4A"
	const text = "Narratives rotate, but privacy is getting serious attention right now. $ZEC is leading that conversation, and $ZOGE gives Solana meme traders a way to connect with the same movement.$ZOGE $ZEC\nCA: " + address + " https://t.co/tHZi6Pp8Ux"
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	a := &app{now: func() time.Time { return now }, signer: signer{ed25519.NewKeyFromSeed(make([]byte, 32))}}
	payload, err := json.Marshal(map[string]readInput{"input": {Kind: "text", Value: text, PostedAt: utc(now.Add(-48 * time.Hour)), Caller: "Yahto_113"}})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	a.read(w, httptest.NewRequest(http.MethodPost, "/v1/reads", strings.NewReader(string(payload))))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var got struct {
		Status  string
		Caller  string
		Text    string
		ReadID  string `json:"read_id"`
		Details *unscoredPost
		Record  signedReceipt
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !a.signer.verifySigned(got.Record.Body, got.Record.SHA256, got.Record.Signature) {
		t.Fatal("invalid post signature")
	}
	var body postRecord
	if json.Unmarshal(got.Record.Body, &body) != nil || body.Kind != "mockmee.post.v1" || body.TextSource != "user_text" || body.PostURL != "" || body.Text != text || body.ZEC != nil {
		t.Fatal("unexpected signed post")
	}
	for _, field := range []string{"caller", "text", "posted_at", "observed_at", "kind", "text_source", "symbols", "contracts", "zec_usd"} {
		var changed map[string]any
		if err := json.Unmarshal(got.Record.Body, &changed); err != nil {
			t.Fatal(err)
		}
		changed[field] = "changed"
		raw, _ := json.Marshal(changed)
		if a.signer.verifySigned(raw, got.Record.SHA256, got.Record.Signature) {
			t.Errorf("accepted changed %s", field)
		}
	}
	if got.Status != "none" || got.Caller != "Yahto_113" || got.Text != text || got.ReadID != "" || got.Details == nil {
		t.Fatalf("unexpected read result: %s", w.Body)
	}
	if !slices.Equal(got.Details.Symbols, []string{"ZEC", "ZOGE"}) || !slices.Equal(got.Details.Contracts, []string{address}) || !strings.Contains(got.Details.Message, "price target") {
		t.Fatalf("unexpected detection: %+v", got.Details)
	}
}

func TestTargetMultiple(t *testing.T) {
	call := decimal.NewFromInt(500)
	mult, _, err := targetMultiple(extraction{Direction: "long", TargetType: "usd", TargetValue: 1000, TargetLabel: "$1,000"}, call)
	if err != nil || !mult.Equal(decimal.NewFromInt(2)) {
		t.Fatalf("got %v %v", mult, err)
	}
	if _, _, err := targetMultiple(extraction{Direction: "long", TargetType: "usd", TargetValue: 100}, call); err == nil {
		t.Fatal("a long target below the call price must be rejected")
	}
	if _, _, err := targetMultiple(extraction{Direction: "short", TargetType: "usd", TargetValue: 250}, call); err != nil {
		t.Fatal(err)
	}
}

func series(start time.Time, prices ...string) snapshot {
	s := snapshot{Source: "test"}
	for i, p := range prices {
		s.Points = append(s.Points, point{At: start.Add(time.Duration(i) * time.Hour).Format(time.RFC3339Nano), USD: p})
	}
	return s
}

func TestComputeLongHit(t *testing.T) {
	posted := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	prices := series(posted, "100", "120", "180", "210", "150")
	got, err := compute(prices, posted, posted.Add(4*time.Hour), "long", decimal.RequireFromString("2"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Verdict != "called" || got.HitAt != utc(posted.Add(3*time.Hour)) || got.Peak.String() != "210" || got.Low.String() != "100" {
		t.Fatalf("got %+v", got)
	}
	if got.Multiple != "1.50000000" || got.USD100 != "150.00" {
		t.Fatalf("result %s %s", got.Multiple, got.USD100)
	}
}

func TestComputeShortMiss(t *testing.T) {
	posted := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	prices := series(posted, "100", "110", "120")
	got, err := compute(prices, posted, posted.Add(2*time.Hour), "short", decimal.RequireFromString("0.5"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Verdict != "missed" || got.Multiple != "0.83333333" {
		t.Fatalf("got %+v", got)
	}
}

func TestComputeRejectsGap(t *testing.T) {
	posted := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	prices := series(posted, "100", "110")
	prices.Points[1].At = posted.Add(5 * time.Hour).Format(time.RFC3339Nano)
	if _, err := compute(prices, posted, posted.Add(6*time.Hour), "long", decimal.RequireFromString("2")); err == nil {
		t.Fatal("a five hour gap must be rejected")
	}
}

func TestParseRef(t *testing.T) {
	cases := map[string][2]any{
		"4127":                         {int64(4127), ""},
		"4127-k3f9a2bd7q":              {int64(4127), "k3f9a2bd7q"},
		"mockme.app/r/4127-k3f9a2bd7q": {int64(4127), "k3f9a2bd7q"},
		"https://x.test/receipts/9":    {int64(9), ""},
	}
	for in, want := range cases {
		seq, key, ok := parseRef(in)
		if !ok || seq != want[0].(int64) || key != want[1].(string) {
			t.Errorf("%q: got %d %q %v", in, seq, key, ok)
		}
	}
	if _, _, ok := parseRef("hello"); ok {
		t.Error("accepted a word")
	}
}

func TestReceiptHashIsStable(t *testing.T) {
	body := receiptBody{Version: 1, Seq: 1, Market: "ZEC/USD", Coin: zecCoin, EditedFields: []string{}, PrevHash: zeroHash}
	a, da, err := canonical(body)
	if err != nil {
		t.Fatal(err)
	}
	b, db, _ := canonical(body)
	if string(a) != string(b) || da != db {
		t.Fatal("canonical form is not deterministic")
	}
}

func mustDecimal(s string) decimal.Decimal { return decimal.RequireFromString(s) }

func TestRulesBareTargets(t *testing.T) {
	cases := map[string]float64{"ZEC to 1000 soon": 1000, "Zcash will hit 800": 800, "ZEC breaks 1,500 next week": 1500, "zec targeting 2k": 2000}
	for text, want := range cases {
		got := rulesExtract(text)
		if !got.Found || got.TargetType != "usd" || got.TargetValue != want {
			t.Errorf("%q: got %+v", text, got)
		}
	}
	if got := rulesExtract("ZEC looks strong today"); got.TargetValue != 0 {
		t.Errorf("a post without a target must not produce one: %+v", got)
	}
}

func notes(address string, confirmations int64, zat ...int64) []walletNote {
	var out []walletNote
	for i, v := range zat {
		idx, value := int64(i), v
		out = append(out, walletNote{TxID: strings.Repeat("ab", 31) + fmt.Sprintf("%02x", i), Pool: "orchard", OutputIndex: &idx, ValueZat: &value, Address: address, Confirmations: confirmations})
	}
	return out
}

func TestPaymentStateMachine(t *testing.T) {
	start := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	newOrder := func() *orderData {
		return &orderData{Status: "waiting", AmountZat: 2_000_000, ExpiresAt: start.Add(15 * time.Minute), Invoice: &invoice{Address: "utest1abc", Orchard: "utest1abc"}}
	}
	steps := []struct {
		name  string
		now   time.Duration
		notes []walletNote
		want  string
		conf  int64
	}{
		{"nothing yet", time.Minute, nil, "waiting", 0},
		{"partial payment", 2 * time.Minute, notes("utest1abc", 1, 500_000), "underpaid", 0},
		{"full amount, unconfirmed", 3 * time.Minute, notes("utest1abc", 0, 2_000_000), "confirming", 0},
		{"one confirmation", 4 * time.Minute, notes("utest1abc", 1, 2_000_000), "confirming", 1},
		{"two confirmations", 5 * time.Minute, notes("utest1abc", 2, 2_000_000), "confirming", 2},
		{"three confirmations", 6 * time.Minute, notes("utest1abc", 3, 2_000_000), "confirmed", 3},
		{"two notes add up", 6 * time.Minute, notes("utest1abc", 3, 1_000_000, 1_000_000), "confirmed", 3},
		{"other address ignored", 6 * time.Minute, notes("utest1zzz", 3, 2_000_000), "waiting", 0},
		{"overpayment confirms", 6 * time.Minute, notes("utest1abc", 3, 5_000_000), "confirmed", 3},
	}
	for _, s := range steps {
		o := newOrder()
		if err := o.observe(s.notes, 3, start.Add(s.now)); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		if o.Status != s.want || o.Confirmations != s.conf {
			t.Errorf("%s: got %s/%d, want %s/%d", s.name, o.Status, o.Confirmations, s.want, s.conf)
		}
	}
}

func TestPaymentAfterExpiry(t *testing.T) {
	start := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	o := &orderData{Status: "waiting", AmountZat: 2_000_000, ExpiresAt: start.Add(15 * time.Minute), Invoice: &invoice{Address: "utest1abc", Orchard: "utest1abc"}}
	if err := o.observe(nil, 3, start.Add(16*time.Minute)); err != nil || o.Status != "expired" {
		t.Fatalf("got %s %v", o.Status, err)
	}
	// Seen for the first time after the window: never confirms the order.
	if err := o.observe(notes("utest1abc", 5, 2_000_000), 3, start.Add(20*time.Minute)); err != nil || o.Status != "late_payment" {
		t.Fatalf("got %s %v", o.Status, err)
	}
	// Seen inside the window, confirmed after it: still counts.
	o = &orderData{Status: "waiting", AmountZat: 2_000_000, ExpiresAt: start.Add(15 * time.Minute), Invoice: &invoice{Address: "utest1abc", Orchard: "utest1abc"}}
	_ = o.observe(notes("utest1abc", 0, 2_000_000), 3, start.Add(10*time.Minute))
	if err := o.observe(notes("utest1abc", 3, 2_000_000), 3, start.Add(25*time.Minute)); err != nil || o.Status != "confirmed" {
		t.Fatalf("got %s %v", o.Status, err)
	}
}
