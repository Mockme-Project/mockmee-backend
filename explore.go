package main

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

func (a *app) quote(w http.ResponseWriter, r *http.Request) {
	spot, err := a.market.Spot(r.Context())
	if err != nil {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "Checks are paused for a moment. Nothing was charged.")
		return
	}
	usd := spot.Mul(decimal.NewFromInt(a.cfg.priceZat)).Div(decimal.NewFromInt(100_000_000))
	writeJSON(w, http.StatusOK, map[string]string{"amount_zec": zec(a.cfg.priceZat), "usd": usd.StringFixed(2), "zec_usd": spot.StringFixed(2)})
}

// openReceipt loads a receipt and enforces the public/private rule.
func (a *app) openReceipt(w http.ResponseWriter, r *http.Request) (receiptRow, bool) {
	seq, err := strconv.ParseInt(r.PathValue("seq"), 10, 64)
	if err != nil || seq < 1 {
		apiErr(w, http.StatusNotFound, "not_found", "There is no ledger entry with that number.")
		return receiptRow{}, false
	}
	row, err := a.receiptBySeq(r.Context(), seq)
	if errors.Is(err, pgx.ErrNoRows) {
		apiErr(w, http.StatusNotFound, "not_found", "There is no ledger entry with that number.")
		return receiptRow{}, false
	}
	if err != nil {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The ledger is temporarily unavailable. Retry this request.")
		return receiptRow{}, false
	}
	if !row.readable(r.URL.Query().Get("key")) {
		apiErr(w, http.StatusForbidden, "receipt_private", "This receipt is private. Open it with its full link.")
		return receiptRow{}, false
	}
	return row, true
}

func (a *app) getReceipt(w http.ResponseWriter, r *http.Request) {
	if row, ok := a.openReceipt(w, r); ok {
		writeJSON(w, http.StatusOK, row.api())
	}
}

// signedReceipt is the file the SDK verifies offline: body, digest, key ID and signature.
func (a *app) getSigned(w http.ResponseWriter, r *http.Request) {
	if row, ok := a.openReceipt(w, r); ok {
		canon, digest, err := canonical(row.RawBody)
		if err != nil {
			apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The receipt could not be encoded.")
			return
		}
		env := a.signer.envelope(canon, digest)
		env.Signature = row.Signature
		writeJSON(w, http.StatusOK, env)
	}
}

func (a *app) series(w http.ResponseWriter, r *http.Request) {
	row, ok := a.openReceipt(w, r)
	if !ok {
		return
	}
	pts := make([]map[string]string, 0, len(row.Series))
	for _, p := range row.Series {
		pts = append(pts, map[string]string{"t": p.At, "p": p.USD})
	}
	writeJSON(w, http.StatusOK, map[string]any{"points": pts})
}

func (a *app) publish(w http.ResponseWriter, r *http.Request) {
	token, ok := bearer(r)
	if !ok {
		apiErr(w, http.StatusUnauthorized, "invalid_input", "Your owner token is required to publish a receipt.")
		return
	}
	seq, err := strconv.ParseInt(r.PathValue("seq"), 10, 64)
	if err != nil {
		apiErr(w, http.StatusNotFound, "not_found", "There is no ledger entry with that number.")
		return
	}
	tag, err := a.db.Exec(r.Context(), `UPDATE mm_receipts SET published = true WHERE seq = $1 AND owner_hash = $2`, seq, sha256Hex(token))
	if err != nil {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The ledger is temporarily unavailable. Retry this request.")
		return
	}
	if tag.RowsAffected() == 0 {
		apiErr(w, http.StatusForbidden, "receipt_private", "Only the owner of this receipt can publish it.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (a *app) listReceipts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	where, args := []string{"r.published"}, []any{}
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args))))
	}
	if k := q.Get("kind"); k == "native" || k == "meme" {
		add("r.kind = ?", k)
	}
	if v := q.Get("verdict"); v == "called" || v == "missed" {
		add("r.verdict = ?", v)
	}
	if c := strings.TrimSpace(q.Get("caller")); c != "" {
		add("lower(r.caller) = lower(?)", c)
	}
	order := "r.posted_at DESC, r.seq DESC"
	switch q.Get("sort") {
	case "gain":
		order = "r.result_f DESC, r.seq DESC"
	case "checked":
		order = "(SELECT count(*) FROM mm_receipts c WHERE c.post_key = r.post_key) DESC, r.seq DESC"
	}
	limit := 30
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
		limit = min(n, 50)
	}
	rows, err := a.queryReceipts(r.Context(), `SELECT `+receiptCols+` FROM mm_receipts r WHERE `+strings.Join(where, " AND ")+` ORDER BY `+order+` LIMIT `+strconv.Itoa(limit), args...)
	if err != nil {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The ledger is temporarily unavailable. Retry this request.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": apiList(rows)})
}

func apiList(rows []receiptRow) []map[string]any {
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.api())
	}
	return out
}

func (a *app) search(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(strings.TrimPrefix(r.URL.Query().Get("q"), "@"))
	if q == "" || len(q) > 60 {
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{}})
		return
	}
	seq, _ := strconv.ParseInt(strings.TrimPrefix(q, "#"), 10, 64)
	rows, err := a.queryReceipts(r.Context(), `SELECT `+receiptCols+` FROM mm_receipts r
		WHERE r.published AND (r.seq = $2 OR r.caller ILIKE $1 OR r.symbol ILIKE $1)
		ORDER BY r.posted_at DESC LIMIT 20`, "%"+escapeLike(q)+"%", seq)
	if err != nil {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The ledger is temporarily unavailable. Retry this request.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": apiList(rows)})
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func (a *app) topCallers(w http.ResponseWriter, r *http.Request) {
	min := a.cfg.minCalls
	if n, err := strconv.Atoi(r.URL.Query().Get("min_calls")); err == nil && n > 0 && n < 1000 {
		min = n
	}
	ctx := r.Context()
	rows, err := a.db.Query(ctx, `SELECT lower(caller), count(*), avg(result_f), bool_or(x_verified)
		FROM mm_receipts WHERE published GROUP BY lower(caller) HAVING count(*) >= $1
		ORDER BY avg(result_f) DESC, count(*) DESC LIMIT 10`, min)
	if err != nil {
		apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The ledger is temporarily unavailable. Retry this request.")
		return
	}
	type agg struct {
		caller   string
		calls    int64
		avg      float64
		verified bool
	}
	var list []agg
	for rows.Next() {
		var g agg
		if err := rows.Scan(&g.caller, &g.calls, &g.avg, &g.verified); err != nil {
			rows.Close()
			apiErr(w, http.StatusServiceUnavailable, "service_unavailable", "The ledger is temporarily unavailable. Retry this request.")
			return
		}
		list = append(list, g)
	}
	rows.Close()
	items := make([]map[string]any, 0, len(list))
	for _, g := range list {
		best, err := a.queryReceipts(ctx, `SELECT `+receiptCols+` FROM mm_receipts r WHERE r.published AND lower(r.caller) = $1 ORDER BY r.result_f DESC LIMIT 1`, g.caller)
		if err != nil || len(best) == 0 {
			continue
		}
		items = append(items, map[string]any{
			"caller": best[0].Caller, "calls": g.calls, "avg_result": strconv.FormatFloat(g.avg, 'f', 4, 64),
			"best_receipt": best[0].api(), "x_verified": g.verified,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

