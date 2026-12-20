package main

import (
	"time"

	"github.com/shopspring/decimal"
)

type computed struct {
	CallPrice, Peak, Low, Now decimal.Decimal
	PeakAt, LowAt, HitAt      string
	Verdict                   string
	Multiple, USD100          string
	Spark                     []float64
	Series                    []point
}

// window keeps the samples between the post and the deadline and rejects gaps.
func window(prices snapshot, posted, deadline time.Time) ([]point, []time.Time, error) {
	var pts []point
	var times []time.Time
	for _, p := range prices.Points {
		at, err := time.Parse(time.RFC3339Nano, p.At)
		if err != nil {
			return nil, nil, errCoverage
		}
		if at.Before(posted) || at.After(deadline) {
			continue
		}
		if n := len(times); n > 0 && (!at.After(times[n-1]) || at.Sub(times[n-1]) > maxGap) {
			return nil, nil, errCoverage
		}
		pts, times = append(pts, p), append(times, at)
	}
	if len(pts) < 2 || times[0].Sub(posted) > maxGap || deadline.Sub(times[len(times)-1]) > maxGap {
		return nil, nil, errCoverage
	}
	return pts, times, nil
}

func callPriceOf(prices snapshot, posted, deadline time.Time) (decimal.Decimal, error) {
	pts, _, err := window(prices, posted, deadline)
	if err != nil {
		return decimal.Zero, err
	}
	return decimal.NewFromString(pts[0].USD)
}

// compute applies the PRD rules: the call price is the first sample at or after
// the post, a long call hits when the peak reaches call x mult, a short call when
// the low falls to it, and the result is now/call (long) or call/now (short).
func compute(prices snapshot, posted, deadline time.Time, direction string, mult decimal.Decimal) (computed, error) {
	pts, times, err := window(prices, posted, deadline)
	if err != nil {
		return computed{}, err
	}
	call, err := decimal.NewFromString(pts[0].USD)
	if err != nil {
		return computed{}, errCoverage
	}
	out := computed{CallPrice: call, Peak: call, Low: call, PeakAt: utc(times[0]), LowAt: utc(times[0]), Verdict: "missed"}
	target := call.Mul(mult)
	for i, p := range pts {
		v, err := decimal.NewFromString(p.USD)
		if err != nil {
			return computed{}, errCoverage
		}
		if v.GreaterThan(out.Peak) {
			out.Peak, out.PeakAt = v, utc(times[i])
		}
		if v.LessThan(out.Low) {
			out.Low, out.LowAt = v, utc(times[i])
		}
		if out.HitAt == "" && ((direction == "long" && v.GreaterThanOrEqual(target)) || (direction == "short" && v.LessThanOrEqual(target))) {
			out.HitAt, out.Verdict = utc(times[i]), "called"
		}
		out.Now = v
	}
	num, den := out.Now, call
	if direction == "short" {
		num, den = call, out.Now
	}
	out.Multiple = num.DivRound(den, 8).StringFixed(8)
	out.USD100 = num.Mul(decimal.NewFromInt(100)).DivRound(den, 2).StringFixed(2)
	step := max(1, (len(pts)+29)/30)
	for i := 0; i < len(pts); i += step {
		f, _ := decimal.RequireFromString(pts[i].USD).Float64()
		out.Spark = append(out.Spark, f)
	}
	out.Series = pts
	return out, nil
}
