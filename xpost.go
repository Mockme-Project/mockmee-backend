package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	xURL          = regexp.MustCompile(`(?i)^(?:https?://)?(?:www\.|mobile\.)?(?:x|twitter)\.com/([A-Za-z0-9_]{1,15})/status/([0-9]{5,20})(?:[/?#][^\s]*)?$`)
	oembedPara    = regexp.MustCompile(`(?s)<p[^>]*>(.*?)</p>`)
	htmlBreak     = regexp.MustCompile(`(?i)<br\s*/?>`)
	htmlTag       = regexp.MustCompile(`<[^>]+>`)
	errUnreadable = errors.New("the post is deleted, private, or not reachable")
)

const twitterEpochMS = 1288834974657

type xPost struct {
	Handle, Text, Source string
	PostedAt             time.Time
	Verified             bool
}

type xReader struct {
	client *http.Client
	bearer string
}

func parseXURL(s string) (handle, id string, ok bool) {
	m := xURL.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// snowflakeTime derives the post time from its ID, so users cannot choose it.
func snowflakeTime(id string) (time.Time, error) {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	return time.UnixMilli(int64(n>>22) + twitterEpochMS).UTC().Truncate(time.Second), nil
}

func (x xReader) Fetch(ctx context.Context, handle, id string) (xPost, error) {
	posted, err := snowflakeTime(id)
	if err != nil || posted.After(time.Now().Add(time.Hour)) {
		return xPost{}, errUnreadable
	}
	if x.bearer != "" {
		if post, err := x.viaAPI(ctx, handle, id, posted); err == nil || errors.Is(err, errUnreadable) {
			return post, err
		}
		// Credentials rejected or X unavailable: fall back to the public oEmbed endpoint.
	}
	return x.viaOEmbed(ctx, handle, id, posted)
}

func (x xReader) get(ctx context.Context, endpoint string, auth bool) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("User-Agent", "mockmee/1.0")
	if auth {
		req.Header.Set("Authorization", "Bearer "+x.bearer)
	}
	res, err := x.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return res.StatusCode, body, err
}

func (x xReader) viaAPI(ctx context.Context, handle, id string, posted time.Time) (xPost, error) {
	q := url.Values{"tweet.fields": {"created_at"}, "expansions": {"author_id"}, "user.fields": {"username,verified"}}
	status, body, err := x.get(ctx, "https://api.x.com/2/tweets/"+id+"?"+q.Encode(), true)
	if err != nil {
		return xPost{}, err
	}
	if status != http.StatusOK {
		return xPost{}, fmt.Errorf("x api status %d", status)
	}
	var payload struct {
		Data struct {
			Text      string `json:"text"`
			CreatedAt string `json:"created_at"`
		} `json:"data"`
		Includes struct {
			Users []struct {
				Username string `json:"username"`
				Verified bool   `json:"verified"`
			} `json:"users"`
		} `json:"includes"`
		Errors []json.RawMessage `json:"errors"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return xPost{}, err
	}
	if payload.Data.Text == "" {
		if len(payload.Errors) > 0 {
			return xPost{}, errUnreadable
		}
		return xPost{}, errors.New("x api returned no post")
	}
	post := xPost{Handle: handle, Text: strings.TrimSpace(payload.Data.Text), PostedAt: posted, Source: "x_api_v2"}
	if t, err := time.Parse(time.RFC3339, payload.Data.CreatedAt); err == nil {
		post.PostedAt = t.UTC().Truncate(time.Second)
	}
	if len(payload.Includes.Users) > 0 {
		post.Handle, post.Verified = payload.Includes.Users[0].Username, payload.Includes.Users[0].Verified
	}
	return post, nil
}

func (x xReader) viaOEmbed(ctx context.Context, handle, id string, posted time.Time) (xPost, error) {
	q := url.Values{"omit_script": {"true"}, "dnt": {"true"}, "url": {"https://x.com/" + handle + "/status/" + id}}
	status, body, err := x.get(ctx, "https://publish.x.com/oembed?"+q.Encode(), false)
	if err != nil {
		return xPost{}, err
	}
	if status == http.StatusNotFound || status == http.StatusForbidden || status == http.StatusBadRequest {
		return xPost{}, errUnreadable
	}
	if status != http.StatusOK {
		return xPost{}, fmt.Errorf("oembed status %d", status)
	}
	var payload struct {
		HTML      string `json:"html"`
		AuthorURL string `json:"author_url"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return xPost{}, err
	}
	text := oembedText(payload.HTML)
	if text == "" {
		return xPost{}, errUnreadable
	}
	if i := strings.LastIndex(payload.AuthorURL, "/"); i >= 0 && i+1 < len(payload.AuthorURL) {
		handle = payload.AuthorURL[i+1:]
	}
	return xPost{Handle: handle, Text: text, PostedAt: posted, Source: "x_oembed"}, nil
}

func oembedText(markup string) string {
	m := oembedPara.FindStringSubmatch(markup)
	if m == nil {
		return ""
	}
	text := htmlBreak.ReplaceAllString(m[1], "\n")
	text = htmlTag.ReplaceAllString(text, "")
	return strings.TrimSpace(html.UnescapeString(text))
}
