package main

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func graphqlClient(bodies ...string) *githubClient {
	calls := 0
	return &githubClient{org: "o", httpClient: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		body := bodies[min(calls, len(bodies)-1)]
		calls++
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
}

func TestSummarizeMerges(t *testing.T) {
	chicago, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Fatal(err)
	}
	old := time.Local
	time.Local = chicago
	defer func() { time.Local = old }()

	pr := func(merged string, open time.Duration, automatic bool) mergedPR {
		at, err := time.Parse(time.RFC3339, merged)
		if err != nil {
			t.Fatal(err)
		}
		return mergedPR{createdAt: at.Add(-open), mergedAt: at, automatic: automatic}
	}
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, chicago)
	got := summarizeMerges([]mergedPR{
		pr("2026-11-02T05:30:00Z", 42*time.Second, true), // 23:30 on the 1st, the day the clocks change
		pr("2026-09-06T05:00:00Z", time.Minute, false),   // the first second of go-live
		pr("2026-09-06T04:59:59Z", time.Hour, false),     // a second before it
	}, now)

	if got.Since != "2026-09-06" || got.Automatic != 1 || got.ByHand != 1 || got.Updated != "2026-11-02T05:30:00Z" {
		t.Errorf("totals = %+v", got)
	}
	days := map[string]mergeDay{}
	for _, d := range got.Days {
		days[d.Date] = d
	}
	if len(days) != len(got.Days) || len(days) != 89 {
		t.Errorf("got %d days, %d unique, want 89 of each", len(got.Days), len(days))
	}
	if got.Days[0].Date != "2026-08-07" || got.Days[88].Date != "2026-11-03" {
		t.Errorf("days run %s to %s", got.Days[0].Date, got.Days[88].Date)
	}
	if days["2026-11-01"].Automatic != 1 || days["2026-09-05"].ByHand != 1 || days["2026-09-06"].ByHand != 1 {
		t.Errorf("merges landed on the wrong days: %+v", got.Days)
	}
	if len(got.Merges) != 3 || got.Merges[0][1] != 3600 || got.Merges[2] != [3]int64{1793597400, 42, 1} {
		t.Errorf("merges = %v", got.Merges)
	}
}

func TestMergedBetweenReadsEveryPage(t *testing.T) {
	page := func(next bool, autoMerge string) string {
		return fmt.Sprintf(`{"data":{"search":{"pageInfo":{"hasNextPage":%t,"endCursor":"x"},"nodes":[
			{"createdAt":"2026-09-07T00:00:00Z","mergedAt":"2026-09-07T01:00:00Z","autoMergeRequest":%s,"mergedBy":{"__typename":"User"}}]}}}`, next, autoMerge)
	}
	first, last := page(true, `{"enabledAt":"2026-09-07T00:00:00Z"}`), page(false, "null")
	prs, err := graphqlClient(first, last).mergedBetween("app/renovate", automergeSince, automergeSince.Add(mergeWindow))
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 2 || !prs[0].automatic || prs[1].automatic {
		t.Errorf("prs = %+v, want one automatic then one by hand", prs)
	}
}

func TestPollMergesKeepsLastGoodAnswer(t *testing.T) {
	p := newPoller(graphqlClient(`{"data":{"search":null},"errors":[{"message":"rate limited"}]}`), nil, slog.New(slog.DiscardHandler))

	rec := httptest.NewRecorder()
	p.pollMerges()
	p.mergesHandler(rec, nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d before the first count, want 503", rec.Code)
	}

	p.merges.Store(&mergeStats{Automatic: 7})
	p.pollMerges()
	if got := p.merges.Load().Automatic; got != 7 {
		t.Errorf("automatic = %d after a failed poll, want the last good 7", got)
	}
}
