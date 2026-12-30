package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"
)

// Midnight 2026-09-06 in Chicago, when automerge went live.
var automergeSince = time.Date(2026, 9, 6, 5, 0, 0, 0, time.UTC)

// The chart starts this many days earlier, to show merging by hand.
const daysBefore = 30

// GitHub returns at most 1,000 results per search, so each search covers one week.
const mergeWindow = 7 * 24 * time.Hour

const mergesInterval = 10 * time.Minute

// mergeStats is the body of GET /merges. homelab-stats passes it on to the public site.
type mergeStats struct {
	Since     string     `json:"since"`
	Automatic int        `json:"automatic"`
	ByHand    int        `json:"byHand"`
	Updated   string     `json:"updated"`
	Days      []mergeDay `json:"days"`
	// One row per PR: when it merged, seconds it was open, and 1 when it merged on its own.
	Merges [][3]int64 `json:"merges"`
}

type mergeDay struct {
	Date      string `json:"date"`
	Automatic int    `json:"automatic"`
	ByHand    int    `json:"byHand"`
}

type mergedPR struct {
	createdAt time.Time
	mergedAt  time.Time
	automatic bool
}

// runMerges has its own loop because one full poll takes minutes.
func (p *poller) runMerges(ctx context.Context) {
	p.pollMerges()
	ticker := time.NewTicker(mergesInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.pollMerges()
		}
	}
}

// pollMerges keeps the last good answer when any search fails, so a count never drops.
func (p *poller) pollMerges() {
	now := time.Now()
	prs, err := p.client.dependencyMerges(now)
	if err != nil {
		pollErrorsTotal.WithLabelValues("all").Inc()
		p.logger.Error("merges poll failed", "err", err)
		return
	}
	stats := summarizeMerges(prs, now)
	p.merges.Store(&stats)
}

func (p *poller) mergesHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	stats := p.merges.Load()
	if stats == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"error":"merges are not counted yet"}`) //nolint:errcheck
		return
	}
	json.NewEncoder(w).Encode(stats) //nolint:errcheck
}

// dependencyMerges returns every merged dependency PR since daysBefore go-live.
// Dependabot still opened most of them before go-live, and Renovate opens them all since.
func (c *githubClient) dependencyMerges(now time.Time) ([]mergedPR, error) {
	start := automergeSince.AddDate(0, 0, -daysBefore)
	prs, err := c.mergedBetween("app/dependabot", start, automergeSince)
	if err != nil {
		return nil, err
	}
	for from := start; from.Before(now); from = from.Add(mergeWindow) {
		batch, err := c.mergedBetween("app/renovate", from, from.Add(mergeWindow))
		if err != nil {
			return nil, err
		}
		prs = append(prs, batch...)
	}
	return prs, nil
}

// is:public keeps private repos out, because the site publishes these rows.
const mergesQuery = `query($q: String!, $after: String) {
  search(query: $q, type: ISSUE, first: 100, after: $after) {
    pageInfo { hasNextPage endCursor }
    nodes { ... on PullRequest { createdAt mergedAt autoMergeRequest { enabledAt } mergedBy { __typename } } }
  }
}`

// mergedBetween returns one author's merged PRs from from up to, but not including, to.
func (c *githubClient) mergedBetween(author string, from, to time.Time) ([]mergedPR, error) {
	// GitHub includes both ends of a range, so this one ends a second early.
	q := fmt.Sprintf("user:%s is:pr is:merged is:public author:%s merged:%s..%s", c.org, author,
		from.UTC().Format(time.RFC3339), to.Add(-time.Second).UTC().Format(time.RFC3339))

	var prs []mergedPR
	var after *string
	for {
		page, err := c.mergesPage(q, after)
		if err != nil {
			return nil, err
		}
		for _, n := range page.Nodes {
			prs = append(prs, mergedPR{
				createdAt: n.CreatedAt,
				mergedAt:  n.MergedAt,
				// GitHub names whoever armed auto-merge as the merger, so that field decides first.
				automatic: n.AutoMergeRequest != nil || n.MergedBy.Typename == "Bot",
			})
		}
		if !page.PageInfo.HasNextPage {
			return prs, nil
		}
		after = &page.PageInfo.EndCursor
	}
}

type mergesPage struct {
	PageInfo struct {
		HasNextPage bool   `json:"hasNextPage"`
		EndCursor   string `json:"endCursor"`
	} `json:"pageInfo"`
	Nodes []struct {
		CreatedAt        time.Time `json:"createdAt"`
		MergedAt         time.Time `json:"mergedAt"`
		AutoMergeRequest *struct{} `json:"autoMergeRequest"`
		MergedBy         struct {
			Typename string `json:"__typename"`
		} `json:"mergedBy"`
	} `json:"nodes"`
}

func (c *githubClient) mergesPage(q string, after *string) (mergesPage, error) {
	body, err := json.Marshal(map[string]any{
		"query":     mergesQuery,
		"variables": map[string]any{"q": q, "after": after},
	})
	if err != nil {
		return mergesPage{}, err
	}
	req, err := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", bytes.NewReader(body))
	if err != nil {
		return mergesPage{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return mergesPage{}, err
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		return mergesPage{}, fmt.Errorf("github returned %d for graphql merges", resp.StatusCode)
	}

	var out struct {
		Data struct {
			Search *mergesPage `json:"search"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return mergesPage{}, err
	}
	// GraphQL reports a failed or partial search with status 200.
	if len(out.Errors) > 0 {
		return mergesPage{}, fmt.Errorf("graphql merges: %s", out.Errors[0].Message)
	}
	if out.Data.Search == nil {
		return mergesPage{}, errors.New("graphql merges: no search in the answer")
	}
	return *out.Data.Search, nil
}

// summarizeMerges counts days in the process timezone, which the cluster sets to Chicago.
func summarizeMerges(prs []mergedPR, now time.Time) mergeStats {
	stats := mergeStats{Since: automergeSince.Local().Format(time.DateOnly), Merges: [][3]int64{}}

	index := map[string]int{}
	first := automergeSince.Local().AddDate(0, 0, -daysBefore)
	for day := first; !day.After(now); day = day.AddDate(0, 0, 1) {
		date := day.Format(time.DateOnly)
		index[date] = len(stats.Days)
		stats.Days = append(stats.Days, mergeDay{Date: date})
	}

	var newest time.Time
	for _, pr := range prs {
		row := [3]int64{pr.mergedAt.Unix(), int64(pr.mergedAt.Sub(pr.createdAt).Seconds()), 0}
		if pr.automatic {
			row[2] = 1
		}
		stats.Merges = append(stats.Merges, row)

		if i, ok := index[pr.mergedAt.Local().Format(time.DateOnly)]; ok {
			if pr.automatic {
				stats.Days[i].Automatic++
			} else {
				stats.Days[i].ByHand++
			}
		}

		// The headline counts start at go-live.
		if pr.mergedAt.Before(automergeSince) {
			continue
		}
		if pr.automatic {
			stats.Automatic++
		} else {
			stats.ByHand++
		}
		if pr.mergedAt.After(newest) {
			newest = pr.mergedAt
		}
	}
	slices.SortFunc(stats.Merges, func(a, b [3]int64) int { return slices.Compare(a[:], b[:]) })
	stats.Updated = newest.UTC().Format(time.RFC3339)
	return stats
}
