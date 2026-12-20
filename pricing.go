package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
)

const maxGap = 2 * time.Hour

var errCoverage = errors.New("CoinGecko has no usable price samples for this window")

type point struct {
	At  string `json:"at"`
	USD string `json:"usd"`
}

type snapshot struct {
	Source    string  `json:"source"`
	Interval  string  `json:"interval"`
	FetchedAt string  `json:"fetched_at"`
	Points    []point `json:"points"`
}

type market interface {
	History(context.Context, time.Time, time.Time) (snapshot, error)
	Spot(context.Context) (decimal.Decimal, error)
}

type coinGecko struct {
	client       *http.Client
	base         string
	key          string
	mu           sync.Mutex
	cache        map[string]snapshot
	backoffUntil time.Time
	spot         decimal.Decimal
	spotAt       time.Time
	db           *pgxpool.Pool
	chunks       map[int64]priceChunk
}

func (cg *coinGecko) get(ctx context.Context, path string, query url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cg.base+path+"?"+query.Encode(), nil)
	if err != nil {
		return err
	}
	if cg.key != "" {
		req.Header.Set("x-cg-demo-api-key", cg.key)
	}
	res, err := cg.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests {
		delay := 30 * time.Second
		if seconds, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && seconds > 0 && seconds <= 600 {
			delay = time.Duration(seconds) * time.Second
		}
		cg.backoffUntil = time.Now().Add(delay)
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("CoinGecko returned HTTP %d", res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out)
}

func (cg *coinGecko) Spot(ctx context.Context) (decimal.Decimal, error) {
	cg.mu.Lock()
	defer cg.mu.Unlock()
	if cg.spot.IsPositive() && time.Since(cg.spotAt) < 90*time.Second {
		return cg.spot, nil
	}
	if time.Now().Before(cg.backoffUntil) {
		if cg.spot.IsPositive() {
			return cg.spot, nil
		}
		return decimal.Zero, errors.New("CoinGecko is rate limited")
	}
	var payload map[string]map[string]json.Number
	if err := cg.get(ctx, "/simple/price", url.Values{"ids": {"zcash"}, "vs_currencies": {"usd"}}, &payload); err != nil {
		return decimal.Zero, err
	}
	value, err := decimal.NewFromString(payload["zcash"]["usd"].String())
	if err != nil || !value.IsPositive() {
		return decimal.Zero, errCoverage
	}
	cg.spot, cg.spotAt = value, time.Now()
	return value, nil
}

const chunkSpan = 30 * 24 * time.Hour

type priceChunk struct {
	Points    []point   `json:"points"`
	FetchedAt time.Time `json:"fetched_at"`
}

// fresh reports whether a stored chunk can still be trusted: a chunk that was
// fetched well after it ended never changes, and the current one is reused for 20 minutes.
func (c priceChunk) fresh(end, now time.Time) bool {
	return len(c.Points) > 1 && (c.FetchedAt.Sub(end) >= time.Hour || now.Sub(c.FetchedAt) < 20*time.Minute)
}

// History returns samples covering [from, to]. Prices are fetched in fixed 30 day
// chunks, kept in memory and in PostgreSQL, so many checks cost few CoinGecko calls.
func (cg *coinGecko) History(ctx context.Context, from, to time.Time) (snapshot, error) {
	from, to = from.Add(-time.Hour), to.Add(time.Hour)
	span := int64(chunkSpan / time.Second)
	cg.mu.Lock()
	defer cg.mu.Unlock()
	if cg.chunks == nil {
		cg.chunks = make(map[int64]priceChunk)
	}
	now := time.Now()
	seen := make(map[string]struct{})
	prices := snapshot{Source: "coingecko:zcash/usd:market_chart/range", Interval: "1h", FetchedAt: utc(now)}
	for c := from.Unix() / span; c <= to.Unix()/span; c++ {
		start := time.Unix(c*span, 0).UTC()
		if start.After(now) {
			break
		}
		end := start.Add(chunkSpan)
		chunk, err := cg.chunk(ctx, c, start, end, now)
		if err != nil {
			return snapshot{}, err
		}
		for _, p := range chunk.Points {
			if _, dup := seen[p.At]; !dup {
				seen[p.At] = struct{}{}
				prices.Points = append(prices.Points, p)
			}
		}
	}
	sort.Slice(prices.Points, func(i, j int) bool { return prices.Points[i].At < prices.Points[j].At })
	return prices, nil
}

func (cg *coinGecko) chunk(ctx context.Context, id int64, start, end, now time.Time) (priceChunk, error) {
	if c, ok := cg.chunks[id]; ok && c.fresh(end, now) {
		return c, nil
	}
	if cg.db != nil {
		var raw []byte
		if err := cg.db.QueryRow(ctx, `SELECT data FROM mm_price_chunks WHERE chunk = $1`, id).Scan(&raw); err == nil {
			var c priceChunk
			if json.Unmarshal(raw, &c) == nil && c.fresh(end, now) {
				cg.chunks[id] = c
				return c, nil
			}
		}
	}
	if now.Before(cg.backoffUntil) {
		return priceChunk{}, errors.New("CoinGecko is rate limited")
	}
	query := url.Values{
		"vs_currency": {"usd"},
		"from":        {strconv.FormatInt(start.Unix(), 10)},
		"to":          {strconv.FormatInt(min(end.Unix(), now.Unix()), 10)},
	}
	var payload struct {
		Prices [][]json.Number `json:"prices"`
	}
	if err := cg.get(ctx, "/coins/zcash/market_chart/range", query, &payload); err != nil {
		return priceChunk{}, err
	}
	chunk := priceChunk{FetchedAt: now.UTC()}
	for _, row := range payload.Prices {
		if len(row) != 2 || len(row[1]) > 64 {
			return priceChunk{}, errCoverage
		}
		ms, msErr := row[0].Int64()
		value, priceErr := decimal.NewFromString(row[1].String())
		if msErr != nil || priceErr != nil || !value.IsPositive() || value.GreaterThan(decimal.NewFromInt(1_000_000_000)) {
			return priceChunk{}, errCoverage
		}
		chunk.Points = append(chunk.Points, point{At: time.UnixMilli(ms).UTC().Format(time.RFC3339Nano), USD: value.String()})
	}
	cg.chunks[id] = chunk
	if cg.db != nil {
		data, _ := json.Marshal(chunk)
		_, _ = cg.db.Exec(ctx, `INSERT INTO mm_price_chunks(chunk, data) VALUES($1, $2) ON CONFLICT (chunk) DO UPDATE SET data = $2`, id, data)
	}
	return chunk, nil
}
