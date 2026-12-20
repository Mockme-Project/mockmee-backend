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
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"
)

const interval = time.Hour

var errCoverage = errors.New("CoinGecko has insufficient hourly samples for this window")

type call struct {
	Text      string `json:"text"`
	PostedAt  string `json:"posted_at"`
	Deadline  string `json:"deadline"`
	Direction string `json:"direction"`
	TargetUSD string `json:"target_usd"`
}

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

type outcome struct {
	Start    point  `json:"start"`
	High     point  `json:"high"`
	Low      point  `json:"low"`
	End      point  `json:"end"`
	HitAt    string `json:"hit_at,omitempty"`
	Verdict  string `json:"verdict"`
	Multiple string `json:"multiple"`
	USD100   string `json:"usd_100"`
}

type assessment struct {
	Call   call     `json:"call"`
	Prices snapshot `json:"prices"`
	Result outcome  `json:"result"`
}

func utc(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func normalizeCall(input *call, now time.Time) (time.Time, time.Time, error) {
	input.Text = strings.TrimSpace(input.Text)
	if len(input.Text) == 0 || len(input.Text) > 4000 {
		return time.Time{}, time.Time{}, errors.New("post text must contain 1 to 4000 bytes")
	}
	posted, postErr := time.Parse(time.RFC3339, input.PostedAt)
	end, endErr := time.Parse(time.RFC3339, input.Deadline)
	if postErr != nil || endErr != nil || posted.Nanosecond() != 0 || end.Nanosecond() != 0 ||
		posted.Before(now.Add(-364*24*time.Hour)) || end.After(now) || end.Sub(posted) < 2*interval || end.Sub(posted) > 30*24*time.Hour {
		return time.Time{}, time.Time{}, errors.New("use a completed window of 2 hours to 30 days within the past 364 days")
	}
	if input.Direction != "long" && input.Direction != "short" {
		return time.Time{}, time.Time{}, errors.New("direction must be long or short")
	}
	if len(input.TargetUSD) == 0 || len(input.TargetUSD) > 20 || strings.ContainsAny(input.TargetUSD, "eE+") {
		return time.Time{}, time.Time{}, errors.New("enter a positive decimal USD target")
	}
	target, err := decimal.NewFromString(input.TargetUSD)
	if err != nil || !target.IsPositive() || !target.Equal(target.Round(8)) || target.GreaterThan(decimal.NewFromInt(1_000_000_000)) {
		return time.Time{}, time.Time{}, errors.New("enter a positive USD target up to 1 billion with at most 8 decimal places")
	}
	input.TargetUSD, input.PostedAt, input.Deadline = target.String(), utc(posted), utc(end)
	return posted, end, nil
}

func calculate(input call, prices snapshot, posted, end time.Time) (assessment, error) {
	points := make([]point, 0, len(prices.Points))
	var previous time.Time
	for _, p := range prices.Points {
		at, err := time.Parse(time.RFC3339Nano, p.At)
		if err != nil {
			return assessment{}, errCoverage
		}
		if at.Before(posted) || at.After(end) {
			continue
		}
		if (previous.IsZero() && at.Sub(posted) > 90*time.Minute) ||
			(!previous.IsZero() && (at.Sub(previous) > 90*time.Minute || !at.After(previous))) {
			return assessment{}, errCoverage
		}
		previous = at
		points = append(points, p)
	}
	if len(points) < 2 || end.Sub(previous) > 90*time.Minute {
		return assessment{}, errCoverage
	}
	result := outcome{Start: points[0], High: points[0], Low: points[0], End: points[len(points)-1], Verdict: "missed"}
	target := decimal.RequireFromString(input.TargetUSD)
	start := decimal.RequireFromString(result.Start.USD)
	high, low := start, start
	for _, p := range points {
		value := decimal.RequireFromString(p.USD)
		if value.GreaterThan(high) {
			result.High, high = p, value
		}
		if value.LessThan(low) {
			result.Low, low = p, value
		}
		if result.HitAt == "" && ((input.Direction == "long" && value.GreaterThanOrEqual(target)) || (input.Direction == "short" && value.LessThanOrEqual(target))) {
			result.HitAt, result.Verdict = p.At, "called"
		}
	}
	numerator, denominator := decimal.RequireFromString(result.End.USD), start
	if input.Direction == "short" {
		numerator, denominator = denominator, numerator
	}
	result.Multiple = numerator.DivRound(denominator, 8).StringFixed(8)
	result.USD100 = numerator.Mul(decimal.NewFromInt(100)).DivRound(denominator, 2).StringFixed(2)
	prices.Points = points
	return assessment{Call: input, Prices: prices, Result: result}, nil
}

type market interface {
	History(context.Context, time.Time, time.Time) (snapshot, error)
}

type coinGecko struct {
	client       *http.Client
	base         string
	key          string
	mu           sync.Mutex
	cache        map[string]snapshot
	backoffUntil time.Time
}

func (cg *coinGecko) History(ctx context.Context, from, to time.Time) (snapshot, error) {
	query := url.Values{
		"vs_currency": {"usd"}, "interval": {"hourly"},
		"from": {strconv.FormatInt(from.Truncate(interval).Unix(), 10)},
		"to":   {strconv.FormatInt(to.Truncate(interval).Add(interval).Unix(), 10)},
	}
	key := query.Encode()
	cg.mu.Lock()
	defer cg.mu.Unlock()
	now := time.Now()
	if err := ctx.Err(); err != nil {
		return snapshot{}, err
	}
	if item, ok := cg.cache[key]; ok {
		at, _ := time.Parse(time.RFC3339, item.FetchedAt)
		if now.Sub(at) <= 5*time.Minute {
			return item, nil
		}
	}
	if now.Before(cg.backoffUntil) {
		return snapshot{}, errors.New("CoinGecko is rate limited")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cg.base+"/coins/zcash/market_chart/range?"+key, nil)
	if err != nil {
		return snapshot{}, err
	}
	req.Header.Set("x-cg-demo-api-key", cg.key)
	res, err := cg.client.Do(req)
	if err != nil {
		return snapshot{}, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusTooManyRequests {
		delay := 30 * time.Second
		if seconds, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && seconds > 0 && seconds <= 600 {
			delay = time.Duration(seconds) * time.Second
		}
		cg.backoffUntil = now.Add(delay)
	}
	if res.StatusCode != http.StatusOK {
		return snapshot{}, fmt.Errorf("CoinGecko returned HTTP %d", res.StatusCode)
	}
	var payload struct {
		Prices [][]json.Number `json:"prices"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&payload); err != nil {
		return snapshot{}, err
	}
	prices := snapshot{Source: "coingecko:zcash/usd:market_chart/range", Interval: "1h", FetchedAt: utc(now)}
	for _, row := range payload.Prices {
		if len(row) != 2 || len(row[1]) > 64 {
			return snapshot{}, errCoverage
		}
		ms, msErr := row[0].Int64()
		value, priceErr := decimal.NewFromString(row[1].String())
		if msErr != nil || priceErr != nil || !value.IsPositive() || value.Exponent() < -24 || value.Exponent() > 8 || value.GreaterThan(decimal.NewFromInt(1_000_000_000)) {
			return snapshot{}, errCoverage
		}
		prices.Points = append(prices.Points, point{At: time.UnixMilli(ms).UTC().Format(time.RFC3339Nano), USD: value.String()})
	}
	sort.Slice(prices.Points, func(i, j int) bool {
		left, _ := time.Parse(time.RFC3339Nano, prices.Points[i].At)
		right, _ := time.Parse(time.RFC3339Nano, prices.Points[j].At)
		return left.Before(right)
	})
	if len(cg.cache) >= 128 {
		clear(cg.cache)
	}
	cg.cache[key] = prices
	return prices, nil
}
