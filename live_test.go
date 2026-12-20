package main

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"
)

// Run with MOCKMEE_LIVE=1 to hit the real X oEmbed endpoint and CoinGecko.
func TestLiveXReader(t *testing.T) {
	if os.Getenv("MOCKMEE_LIVE") == "" {
		t.Skip("set MOCKMEE_LIVE=1 to run")
	}
	x := xReader{client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	post, err := x.Fetch(context.Background(), "Interior", "463440424141459456")
	if err != nil {
		t.Fatal(err)
	}
	if post.Handle != "Interior" || post.Source != "x_oembed" || post.PostedAt.Year() != 2014 || len(post.Text) < 20 {
		t.Fatalf("unexpected post %+v", post)
	}
	t.Logf("read @%s at %s: %q", post.Handle, post.PostedAt.Format(time.RFC3339), post.Text)
	if _, err := x.Fetch(context.Background(), "jack", "1999999999999999999"); err == nil {
		t.Fatal("a post that does not exist must not be readable")
	}
}

func TestLiveCoinGecko(t *testing.T) {
	if os.Getenv("MOCKMEE_LIVE") == "" {
		t.Skip("set MOCKMEE_LIVE=1 to run")
	}
	cg := &coinGecko{client: &http.Client{Timeout: 15 * time.Second}, base: "https://api.coingecko.com/api/v3", }
	posted := time.Now().UTC().Add(-10 * 24 * time.Hour).Truncate(time.Hour)
	prices, err := cg.History(context.Background(), posted, posted.Add(7*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := compute(prices, posted, posted.Add(7*24*time.Hour), "long", mustDecimal("1.2")); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d samples from %s", len(prices.Points), prices.Source)
}
