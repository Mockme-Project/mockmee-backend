package main

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

type ledgerEntry struct {
	PublicAddress string `json:"public_address,omitempty"`
	PublicTx      string `json:"public_txid,omitempty"`
	PublicBlock   int64  `json:"public_block,omitempty"`
	Seq           int64  `json:"seq"`
	ReceiptHash   string `json:"receipt_hash"`
	PrevHash      string `json:"prev_hash"`
	WrittenAt     string `json:"written_at"`
	Txid          string `json:"txid"`
	Block         int64  `json:"block"`
}

func (a *app) ledgerHead(w http.ResponseWriter, r *http.Request) {
	var head, entries, lastBlock int64
	if err := a.db.QueryRow(r.Context(), `SELECT coalesce(max(seq),0), count(*), coalesce(max(block),0) FROM mm_receipts`).Scan(&head, &entries, &lastBlock); err != nil {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The ledger is temporarily unavailable. Retry this request.")
		return
	}
	var broken int64
	err := a.db.QueryRow(r.Context(), `SELECT count(*) FROM (
		SELECT seq, prev_hash, lag(hash) OVER (ORDER BY seq) AS prev_actual, lag(seq) OVER (ORDER BY seq) AS prev_seq FROM mm_receipts) t
		WHERE (prev_seq IS NULL AND (seq <> 1 OR prev_hash <> $1)) OR (prev_seq IS NOT NULL AND (prev_hash <> prev_actual OR seq <> prev_seq + 1))`, zeroHash).Scan(&broken)
	if err != nil {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "Could not check ledger continuity.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"head_seq": head, "entries": entries, "chain_intact": broken == 0, "viewing_key": "", "last_block": lastBlock,
	})
}

func (a *app) ledgerList(w http.ResponseWriter, r *http.Request) {
	before, _ := strconv.ParseInt(r.URL.Query().Get("before_seq"), 10, 64)
	limit := 5
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 {
		limit = min(n, 50)
	}
	if before <= 0 {
		before = 1 << 62
	}
	rows, err := a.db.Query(r.Context(), ledgerSQL+" WHERE r.seq <= $1 ORDER BY r.seq DESC LIMIT $2", before, limit)
	if err != nil {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The ledger is temporarily unavailable. Retry this request.")
		return
	}
	defer rows.Close()
	items := []ledgerEntry{}
	for rows.Next() {
		var e ledgerEntry
		var at time.Time
		if err := rows.Scan(&e.Seq, &e.ReceiptHash, &e.PrevHash, &at, &e.Txid, &e.Block, &e.PublicAddress, &e.PublicTx, &e.PublicBlock); err != nil {
			apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The ledger is temporarily unavailable. Retry this request.")
			return
		}
		e.WrittenAt = utc(at)
		items = append(items, e)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

const ledgerSQL = `SELECT r.seq,r.hash,r.prev_hash,r.written_at,r.txid,r.block,coalesce(p.address,''),coalesce(p.txid,''),coalesce(p.height,0)
FROM mm_receipts r LEFT JOIN mm_public_anchors p ON p.seq=r.seq`

func (a *app) ledgerEntry(w http.ResponseWriter, r *http.Request) {
	seq, err := strconv.ParseInt(r.PathValue("seq"), 10, 64)
	var e ledgerEntry
	var at time.Time
	if err == nil {
		err = a.db.QueryRow(r.Context(), ledgerSQL+" WHERE r.seq = $1", seq).Scan(&e.Seq, &e.ReceiptHash, &e.PrevHash, &at, &e.Txid, &e.Block, &e.PublicAddress, &e.PublicTx, &e.PublicBlock)
	}
	if err != nil {
		apiErr(w, http.StatusNotFound, "not_found", "There is no ledger entry with that number.")
		return
	}
	e.WrittenAt = utc(at)
	writeJSON(w, http.StatusOK, e)
}

func (a *app) ledgerStats(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rng := r.URL.Query().Get("range")
	var span time.Duration
	var bucket string
	var buckets int
	switch rng {
	case "24h":
		span, bucket, buckets = 24*time.Hour, "hour", 24
	case "all":
		span, bucket, buckets = 0, "day", 30
	default:
		rng, span, bucket, buckets = "30d", 30*24*time.Hour, "day", 30
	}
	now := a.now()
	since := time.Unix(0, 0)
	prevSince := time.Unix(0, 0)
	if span > 0 {
		since, prevSince = now.Add(-span), now.Add(-2*span)
	}
	type window struct {
		receipts, callers, called, paid int64
	}
	read := func(from, to time.Time) (window, error) {
		var w window
		err := a.db.QueryRow(ctx, `SELECT count(*), count(DISTINCT lower(caller)), count(*) FILTER (WHERE verdict = 'called'), coalesce(sum(paid_zat),0)
			FROM mm_receipts WHERE written_at >= $1 AND written_at < $2`, from, to).Scan(&w.receipts, &w.callers, &w.called, &w.paid)
		return w, err
	}
	cur, err := read(since, now.Add(time.Minute))
	if err != nil {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The ledger is temporarily unavailable. Retry this request.")
		return
	}
	prev := window{}
	if span > 0 {
		prev, _ = read(prevSince, since)
	}
	pct := func(c, p int64) any {
		if span == 0 || p == 0 {
			return nil
		}
		return float64(c-p) / float64(p) * 100
	}
	rate := func(w window) float64 {
		if w.receipts == 0 {
			return 0
		}
		return float64(w.called) / float64(w.receipts) * 100
	}
	tile := func(v any, delta any) map[string]any {
		m := map[string]any{"value": v}
		if delta != nil {
			m["delta_pct"] = delta
		}
		return m
	}
	hitDelta := any(nil)
	if span > 0 && prev.receipts > 0 {
		hitDelta = rate(cur) - rate(prev)
	}
	series := map[string][]float64{"receipts": make([]float64, buckets), "callers": make([]float64, buckets), "zec_paid": make([]float64, buckets)}
	step := time.Hour
	if bucket == "day" {
		step = 24 * time.Hour
	}
	start := now.Truncate(step).Add(-step * time.Duration(buckets-1))
	rows, err := a.db.Query(ctx, `SELECT date_trunc('`+bucket+`', written_at), count(*), count(DISTINCT lower(caller)), coalesce(sum(paid_zat),0)
		FROM mm_receipts WHERE written_at >= $1 GROUP BY 1`, start)
	if err == nil {
		for rows.Next() {
			var at time.Time
			var n, c, paid int64
			if rows.Scan(&at, &n, &c, &paid) == nil {
				if i := int(at.Sub(start) / step); i >= 0 && i < buckets {
					series["receipts"][i], series["callers"][i], series["zec_paid"][i] = float64(n), float64(c), float64(paid)/1e8
				}
			}
		}
		rows.Close()
	}
	top := []map[string]any{}
	trows, err := a.db.Query(ctx, `SELECT min(caller), count(*), count(*) FILTER (WHERE verdict = 'called') * 100.0 / count(*), avg(result_f)
		FROM mm_receipts WHERE published AND written_at >= $1 GROUP BY lower(caller) ORDER BY count(*) DESC, avg(result_f) DESC LIMIT 5`, since)
	if err == nil {
		for trows.Next() {
			var caller string
			var calls int64
			var hit, avg float64
			if trows.Scan(&caller, &calls, &hit, &avg) == nil {
				top = append(top, map[string]any{"caller": caller, "calls": calls, "hit_rate_pct": hit, "avg_result": strconv.FormatFloat(avg, 'f', 4, 64)})
			}
		}
		trows.Close()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tiles": map[string]any{
			"receipts": tile(cur.receipts, pct(cur.receipts, prev.receipts)),
			"callers":  tile(cur.callers, pct(cur.callers, prev.callers)),
			"hit_rate": tile(rate(cur), hitDelta),
			"zec_paid": map[string]any{"value": zec(cur.paid)},
		},
		"per_day":     series,
		"top_callers": top,
	})
}

/* ---------- verify and restore ---------- */

var linkRef = regexp.MustCompile(`(?:/r/|/receipts?/)(\d+)(?:-([a-z0-9]{6,32}))?`)

// parseRef accepts "4127", "4127-key" or a share link and returns the number and key.
func parseRef(value string) (int64, string, bool) {
	value = strings.TrimSpace(value)
	if m := linkRef.FindStringSubmatch(value); m != nil {
		seq, _ := strconv.ParseInt(m[1], 10, 64)
		return seq, m[2], seq > 0
	}
	num, key, _ := strings.Cut(strings.TrimPrefix(value, "#"), "-")
	seq, err := strconv.ParseInt(num, 10, 64)
	return seq, key, err == nil && seq > 0
}

type check struct {
	Label string `json:"label"`
	OK    bool   `json:"ok"`
	Value string `json:"value"`
}

func short(hash string) string {
	if len(hash) < 12 {
		return hash
	}
	return hash[:6] + "…" + hash[len(hash)-4:]
}

// ledgerChecks recomputes the hash and signature and checks the link to the previous entry.
func (a *app) ledgerChecks(r *http.Request, row receiptRow) []check {
	checks := []check{{Label: "Signature and hash of entry #" + strconv.FormatInt(row.Seq, 10), OK: row.Seq == row.Body.Seq && row.PrevHash == row.Body.PrevHash && a.signer.verifySigned(row.RawBody, row.Hash, row.Signature), Value: short(row.Hash)}}
	chained := row.PrevHash == zeroHash && row.Seq == 1
	if row.Seq > 1 {
		var prev string
		err := a.db.QueryRow(r.Context(), `SELECT hash FROM mm_receipts WHERE seq = $1`, row.Seq-1).Scan(&prev)
		chained = err == nil && prev == row.PrevHash
	}
	label := "Chained to entry #" + strconv.FormatInt(row.Seq-1, 10)
	if row.Seq == 1 {
		label = "First entry in the ledger"
	}
	checks = append(checks, check{Label: label, OK: chained, Value: short(row.PrevHash)})
	if row.Pending {
		return checks
	}
	return append(checks, check{Label: "Zcash testnet memo (wallet confirmed)", OK: row.Block > 0 && validTxID(row.Txid), Value: "block " + strconv.FormatInt(row.Block, 10)})
}

func allOK(checks []check) bool {
	for _, c := range checks {
		if !c.OK {
			return false
		}
	}
	return true
}

func (a *app) headSeq(r *http.Request) int64 {
	var head int64
	_ = a.db.QueryRow(r.Context(), `SELECT coalesce(max(seq),0) FROM mm_receipts`).Scan(&head)
	return head
}

// fileReceipt is a receipt as the app exports it. Either casing of the keys is accepted.
type fileReceipt map[string]any

func (f fileReceipt) str(keys ...string) string {
	for _, k := range keys {
		switch v := f[k].(type) {
		case string:
			return v
		case float64:
			return strconv.FormatFloat(v, 'f', -1, 64)
		}
	}
	return ""
}

func (f fileReceipt) seq() int64 {
	n, _ := strconv.ParseInt(f.str("id", "seq"), 10, 64)
	return n
}

// matches compares a file against the ledger copy. Numbers compare by value so
// 512.4 and "512.40" are the same, but any changed figure is caught.
func (f fileReceipt) matches(row receiptRow) bool {
	b := row.Body
	coin, ok := f["coin"].(map[string]any)
	if !ok || coin["symbol"] != b.Coin.Symbol || coin["name"] != b.Coin.Name || coin["pair"] != b.Coin.Pair || coin["kind"] != b.Coin.Kind || coin["unit"] != b.Coin.Unit || fileReceipt(coin).str("contract") != b.Coin.Contract {
		return false
	}
	if f.str("targetLabel", "target_label") != b.TargetLabel || f.seq() != b.Seq || f.str("hitAt", "hit_at") != b.HitAt {
		return false
	}
	if f.str("tx", "txid") != "" && (f.str("tx", "txid") != row.Txid || f.str("block") != strconv.FormatInt(row.Block, 10)) {
		return false
	}
	num := func(have, want string) bool {
		x, err1 := decimal.NewFromString(have)
		y, err2 := decimal.NewFromString(want)
		return err1 == nil && err2 == nil && x.Equal(y)
	}
	same := func(have, want string) bool { return have == want }
	return same(f.str("hash"), row.Hash) && same(f.str("prevHash", "prev_hash"), row.PrevHash) &&
		strings.EqualFold(f.str("caller"), b.Caller) && same(f.str("verdict"), b.Verdict) && same(f.str("direction"), b.Direction) &&
		same(f.str("text"), b.Text) && num(f.str("callPrice", "call_price"), b.CallPrice) && num(f.str("peak"), b.Peak) &&
		num(f.str("low"), b.Low) && num(f.str("now"), b.Now) && num(f.str("result"), b.Result) &&
		num(f.str("targetMult", "target_mult"), b.TargetMult) && sameTime(f.str("deadline"), b.Deadline) && sameTime(f.str("postedAt", "posted_at"), b.PostedAt)
}

func sameTime(a, b string) bool {
	x, err1 := time.Parse(time.RFC3339, a)
	y, err2 := time.Parse(time.RFC3339, b)
	return err1 == nil && err2 == nil && x.Equal(y)
}

func (a *app) verify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Kind    string      `json:"kind"`
		Value   string      `json:"value"`
		Receipt fileReceipt `json:"receipt"`
	}
	if !decodeBody(w, r, &req, 512<<10) {
		return
	}
	var seq int64
	var key string
	switch req.Kind {
	case "id", "link":
		var ok bool
		if seq, key, ok = parseRef(req.Value); !ok {
			msg := "Enter a ledger number like 4127."
			if req.Kind == "link" {
				msg = "This is not a mockme share link."
			}
			writeJSON(w, http.StatusOK, map[string]any{"outcome": "bad", "message": msg})
			return
		}
	case "file":
		if req.Receipt == nil || req.Receipt.seq() < 1 {
			writeJSON(w, http.StatusOK, map[string]any{"outcome": "bad", "message": "Use a .json receipt exported from mockme."})
			return
		}
		seq, key = req.Receipt.seq(), req.Receipt.str("accessKey", "access_key")
	default:
		writeJSON(w, http.StatusOK, map[string]any{"outcome": "bad", "message": "Choose a ledger number, a link, or a receipt file."})
		return
	}
	row, err := a.receiptBySeq(r.Context(), seq)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusOK, map[string]any{"outcome": "missing", "seq": seq, "head_seq": a.headSeq(r)})
		return
	}
	if err != nil {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The ledger is temporarily unavailable. Retry this request.")
		return
	}
	checks := a.ledgerChecks(r, row)
	var shown any
	if row.readable(key) {
		shown = row.api()
	}
	if req.Kind == "file" && !req.Receipt.matches(row) {
		writeJSON(w, http.StatusOK, map[string]any{
			"outcome": "tampered", "seq": seq, "checks": append([]check{{Label: "File matches ledger entry #" + strconv.FormatInt(seq, 10), OK: false, Value: "changed"}}, checks...),
			"claimed_hash": req.Receipt.str("hash"), "claimed_result": cmpOr(req.Receipt.str("result"), "0"), "receipt": shown,
		})
		return
	}
	outcome := "ok"
	if !allOK(checks) {
		outcome = "tampered"
	}
	resp := map[string]any{"outcome": outcome, "seq": seq, "checks": checks, "receipt": shown, "pending_notary": row.Pending}
	if outcome == "tampered" {
		resp["claimed_hash"], resp["claimed_result"] = row.Hash, row.Body.Result
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *app) restore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Kind  string `json:"kind"`
		Value string `json:"value"`
		File  struct {
			App      string        `json:"app"`
			Receipts []fileReceipt `json:"receipts"`
		} `json:"file"`
	}
	if !decodeBody(w, r, &req, 2<<20) {
		return
	}
	problem := func(kind, title, body string, tampered int64) {
		p := map[string]any{"kind": kind, "title": title, "body": body}
		if tampered > 0 {
			p["tampered"] = tampered
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": []any{}, "problem": p})
	}
	type ref struct {
		seq  int64
		key  string
		file fileReceipt
	}
	var refs []ref
	switch req.Kind {
	case "file":
		if req.File.App != "mockme" || len(req.File.Receipts) == 0 || len(req.File.Receipts) > 200 {
			problem("bad_file", "This is not a mockme receipt file", "Use the .json file you saved from mockme.", 0)
			return
		}
		for _, f := range req.File.Receipts {
			refs = append(refs, ref{f.seq(), f.str("accessKey", "access_key"), f})
		}
	case "id":
		seq, key, ok := parseRef(req.Value)
		if !ok {
			problem("bad_id", "That is not a receipt ID", "Enter a number like 4127, or 4127-k3f9a2bd7q for a private receipt.", 0)
			return
		}
		refs = append(refs, ref{seq: seq, key: key})
	case "memo":
		list, ok := strings.CutPrefix(strings.TrimSpace(strings.SplitN(req.Value, "\n", 2)[0]), "mockme:")
		if !ok {
			problem("bad_memo", "That is not a mockme memo", "A mockme memo starts with mockme: followed by receipt numbers.", 0)
			return
		}
		for _, part := range strings.Split(list, ",") {
			if seq, key, ok := parseRef(part); ok && len(refs) < 50 {
				refs = append(refs, ref{seq: seq, key: key})
			}
		}
		if len(refs) == 0 {
			problem("bad_memo", "That memo has no receipts", "Copy the first line of the memo, starting with mockme:.", 0)
			return
		}
	default:
		problem("bad_request", "Choose a file, an ID or a memo", "", 0)
		return
	}
	out := make([]map[string]any, 0, len(refs))
	for _, rf := range refs {
		row, err := a.receiptBySeq(r.Context(), rf.seq)
		if errors.Is(err, pgx.ErrNoRows) {
			problem("missing", "Receipt not found", "There is no ledger entry #"+strconv.FormatInt(rf.seq, 10)+".", 0)
			return
		}
		if err != nil {
			apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The ledger is temporarily unavailable. Retry this request.")
			return
		}
		if rf.file != nil && !rf.file.matches(row) {
			problem("tampered", "This receipt was changed", "Entry #"+strconv.FormatInt(rf.seq, 10)+" does not match the ledger, so nothing was imported.", rf.seq)
			return
		}
		if !row.readable(rf.key) {
			problem("private", "This receipt is private", "Entry #"+strconv.FormatInt(rf.seq, 10)+" needs its full link with the access key.", 0)
			return
		}
		m := row.api()
		if rf.key != "" {
			m["access_key"] = rf.key
		}
		out = append(out, m)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": out})
}
