package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The most items GitHub's search API returns in one page.
const searchPageSize = 100

// GitHub's Search API has its own, much tighter limit than the core API - 30
// requests/minute for an authenticated user, enforced separately from the
// 5000/hour budget everything else here shares. Three searches per repo
// (merged, opened, open) across ~20 repos blows through that in under 20
// seconds without this, and every repo after that 403s for the rest of the poll.
const minSearchInterval = 2200 * time.Millisecond

// A throttled search clears on its own, so retrying beats losing the repo's
// counts until the next poll. Four attempts covers ~15s of backoff.
const (
	searchAttempts  = 4
	searchRetryBase = 2 * time.Second
)

type githubClient struct {
	token      string
	org        string
	httpClient *http.Client

	factsMu sync.RWMutex
	facts   map[string]mergeFacts

	searchMu   sync.Mutex
	lastSearch time.Time
}

type searchResult struct {
	Items []prItem `json:"items"`
}

type prItem struct {
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"created_at"`
	User      struct {
		Login string `json:"login"`
	} `json:"user"`
	PullRequest struct {
		MergedAt *time.Time `json:"merged_at"`
	} `json:"pull_request"`
}

type repoItem struct {
	Name     string `json:"name"`
	Archived bool   `json:"archived"`
	Fork     bool   `json:"fork"`
}

// listRepos returns the account's own active repo names. Called on every poll, so
// a new repo starts reporting without anyone editing config.
func (c *githubClient) listRepos() ([]string, error) {
	var names []string
	for page := 1; ; page++ {
		endpoint := fmt.Sprintf("https://api.github.com/users/%s/repos?type=owner&per_page=100&page=%d", c.org, page)
		req, err := http.NewRequest(http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("Authorization", "Bearer "+c.token)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		var batch []repoItem
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close() //nolint:errcheck
			return nil, fmt.Errorf("github repo list returned %d for %s", resp.StatusCode, c.org)
		}
		err = json.NewDecoder(resp.Body).Decode(&batch)
		resp.Body.Close() //nolint:errcheck
		if err != nil {
			return nil, err
		}
		for _, r := range batch {
			if !r.Archived && !r.Fork {
				names = append(names, r.Name)
			}
		}
		if len(batch) < 100 {
			return names, nil
		}
	}
}

// mergeFacts is how a merged PR actually reached main. Cached forever by repo and
// number, because none of it can change once the PR is merged - without the cache
// this would be two API calls per PR on every poll.
type mergeFacts struct {
	mergedBy  string
	autoMerge bool
	branch    string
	labels    []string
}

func (c *githubClient) mergeFactsFor(repo string, number int) (mergeFacts, error) {
	key := fmt.Sprintf("%s#%d", repo, number)
	c.factsMu.RLock()
	f, ok := c.facts[key]
	c.factsMu.RUnlock()
	if ok {
		return f, nil
	}

	var pr struct {
		MergedBy struct {
			Login string `json:"login"`
		} `json:"merged_by"`
		Head struct {
			Ref string `json:"ref"`
		} `json:"head"`
		AutoMerge *struct{} `json:"auto_merge"`
		Labels    []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := c.getJSON(fmt.Sprintf("https://api.github.com/repos/%s/%s/pulls/%d", c.org, repo, number), &pr); err != nil {
		return mergeFacts{}, err
	}
	// GitHub keeps auto_merge populated after the merge and names whoever armed
	// it as the merger, so merged_by alone cannot tell an armed merge from a
	// clicked one. Renovate arms its own PRs, so this is the only signal that
	// separates them from a workflow merging with its own token.
	f = mergeFacts{
		mergedBy:  pr.MergedBy.Login,
		branch:    pr.Head.Ref,
		autoMerge: pr.AutoMerge != nil,
		labels:    labelNames(pr.Labels),
	}

	c.factsMu.Lock()
	c.facts[key] = f
	c.factsMu.Unlock()
	return f, nil
}

// openFacts is what an open PR looks like right now. Deliberately not cached:
// caching an open PR would freeze its state as "not merged, not blocked"
// forever, even after that stops being true.
type openFacts struct {
	branch    string
	autoMerge bool
	blocked   bool
	labels    []string
}

// openFactsFor reads the head branch so a PR can be scope-classified, plus
// whether auto-merge is armed and GitHub is refusing to merge it anyway.
// mergeable_state is "blocked" when a required check has failed or is missing,
// which is the one state where automation is armed and still costing a person
// their attention.
func (c *githubClient) openFactsFor(repo string, number int) (openFacts, error) {
	var pr struct {
		Head struct {
			Ref string `json:"ref"`
		} `json:"head"`
		AutoMerge      *struct{} `json:"auto_merge"`
		MergeableState string    `json:"mergeable_state"`
		Labels         []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := c.getJSON(fmt.Sprintf("https://api.github.com/repos/%s/%s/pulls/%d", c.org, repo, number), &pr); err != nil {
		return openFacts{}, err
	}
	return openFacts{
		branch:    pr.Head.Ref,
		autoMerge: pr.AutoMerge != nil,
		blocked:   pr.MergeableState == "blocked",
		labels:    labelNames(pr.Labels),
	}, nil
}

// repoSettings decides whether GitHub can merge a bot's PR the moment its
// checks pass. A nil field means the token could not see that setting.
type repoSettings struct {
	allowAutoMerge      *bool
	deleteBranchOnMerge *bool
	requiredChecks      *int
	vulnerabilityAlerts *bool
}

type branchResponse struct {
	Protected  bool `json:"protected"`
	Protection *struct {
		RequiredStatusChecks *struct {
			Contexts []string `json:"contexts"`
		} `json:"required_status_checks"`
	} `json:"protection"`
}

func (c *githubClient) settingsFor(repo string) (repoSettings, error) {
	var r struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := c.getJSON(fmt.Sprintf("https://api.github.com/repos/%s/%s", c.org, repo), &r); err != nil {
		return repoSettings{}, err
	}
	var b branchResponse
	if err := c.getJSON(fmt.Sprintf("https://api.github.com/repos/%s/%s/branches/%s", c.org, repo, url.PathEscape(r.DefaultBranch)), &b); err != nil {
		return repoSettings{}, err
	}
	autoMerge, deleteBranch, err := c.mergeToggles(repo)
	if err != nil {
		return repoSettings{}, err
	}
	alerts, err := c.vulnerabilityAlerts(repo)
	if err != nil {
		return repoSettings{}, err
	}
	return repoSettings{allowAutoMerge: autoMerge, deleteBranchOnMerge: deleteBranch, requiredChecks: requiredChecks(b), vulnerabilityAlerts: alerts}, nil
}

// mergeToggles reads "Allow auto-merge" and "Automatically delete head branches" from GraphQL.
// REST leaves both out for a fine-grained token, even one with Administration read.
func (c *githubClient) mergeToggles(repo string) (autoMerge, deleteBranch *bool, err error) {
	body, err := json.Marshal(map[string]any{
		"query":     "query($owner: String!, $name: String!) { repository(owner: $owner, name: $name) { autoMergeAllowed deleteBranchOnMerge } }",
		"variables": map[string]string{"owner": c.org, "name": repo},
	})
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequest(http.MethodPost, "https://api.github.com/graphql", bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("github returned %d for graphql merge toggles", resp.StatusCode)
	}

	var out struct {
		Data struct {
			Repository *struct {
				AutoMergeAllowed    bool `json:"autoMergeAllowed"`
				DeleteBranchOnMerge bool `json:"deleteBranchOnMerge"`
			} `json:"repository"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, nil, err
	}
	if out.Data.Repository == nil {
		return nil, nil, nil
	}
	r := out.Data.Repository
	return &r.AutoMergeAllowed, &r.DeleteBranchOnMerge, nil
}

// vulnerabilityAlerts reads whether Dependabot alerts are on, which Renovate's
// security fast path depends on.
// 204: on. 404: off. 403: the token cannot see the setting, so nil.
func (c *githubClient) vulnerabilityAlerts(repo string) (*bool, error) {
	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/vulnerability-alerts", c.org, repo)
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	on := resp.StatusCode == http.StatusNoContent
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusNotFound:
		return &on, nil
	case http.StatusForbidden:
		return nil, nil
	default:
		return nil, fmt.Errorf("github returned %d for %s", resp.StatusCode, endpoint)
	}
}

// dependencyAlert is one open Dependabot alert.
type dependencyAlert struct {
	id           string
	pkg          string
	ecosystem    string
	severity     string
	scope        string
	relationship string
	installed    string
	fixed        string
}

type alertItem struct {
	Dependency struct {
		Package struct {
			Ecosystem string `json:"ecosystem"`
			Name      string `json:"name"`
		} `json:"package"`
		Scope        string `json:"scope"`
		Relationship string `json:"relationship"`
		Requirement  string `json:"version_requirement"`
	} `json:"dependency"`
	Advisory struct {
		GHSA     string `json:"ghsa_id"`
		CVE      string `json:"cve_id"`
		Severity string `json:"severity"`
	} `json:"security_advisory"`
	Vulnerability struct {
		FirstPatched *struct {
			Identifier string `json:"identifier"`
		} `json:"first_patched_version"`
	} `json:"security_vulnerability"`
}

// The endpoint pages by cursor. Ten pages of 100 covers any repo here.
const alertPages = 10

// dependencyAlerts lists the repo's open Dependabot alerts.
// GitHub builds them from the lockfile, so child packages are included.
// 403 or 404: alerts are off, or the token lacks Dependabot alerts read, so the bool is false.
func (c *githubClient) dependencyAlerts(repo string) ([]dependencyAlert, bool, error) {
	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/dependabot/alerts?state=open&per_page=100", c.org, repo)
	var alerts []dependencyAlert
	for range alertPages {
		req, err := http.NewRequest(http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, false, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("Authorization", "Bearer "+c.token)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, false, err
		}
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
			resp.Body.Close() //nolint:errcheck
			return nil, false, nil
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close() //nolint:errcheck
			return nil, false, fmt.Errorf("github returned %d for %s", resp.StatusCode, endpoint)
		}
		var batch []alertItem
		err = json.NewDecoder(resp.Body).Decode(&batch)
		resp.Body.Close() //nolint:errcheck
		if err != nil {
			return nil, false, err
		}
		for _, item := range batch {
			alerts = append(alerts, alertFrom(item))
		}
		endpoint = nextPage(resp.Header.Get("Link"))
		if endpoint == "" {
			break
		}
	}
	return alerts, true, nil
}

// alertFrom flattens one API alert into label values.
// Severity is title case so it matches the labels Trivy writes.
func alertFrom(item alertItem) dependencyAlert {
	a := dependencyAlert{
		id:           item.Advisory.CVE,
		pkg:          item.Dependency.Package.Name,
		ecosystem:    item.Dependency.Package.Ecosystem,
		scope:        item.Dependency.Scope,
		relationship: item.Dependency.Relationship,
		installed:    item.Dependency.Requirement,
	}
	if a.id == "" {
		a.id = item.Advisory.GHSA
	}
	if sev := item.Advisory.Severity; sev != "" {
		a.severity = strings.ToUpper(sev[:1]) + sev[1:]
	}
	if item.Vulnerability.FirstPatched != nil {
		a.fixed = item.Vulnerability.FirstPatched.Identifier
	}
	return a
}

// nextPage reads the rel="next" URL from a Link header. Empty means last page.
// A URL on any other host is dropped, so the token only ever goes to GitHub.
func nextPage(link string) string {
	for _, part := range strings.Split(link, ",") {
		target, rel, found := strings.Cut(part, ";")
		if !found || strings.TrimSpace(rel) != `rel="next"` {
			continue
		}
		next := strings.Trim(strings.TrimSpace(target), "<>")
		if strings.HasPrefix(next, "https://api.github.com/") {
			return next
		}
	}
	return ""
}

// renovateDashboard returns the body of the repo's Renovate Dependency
// Dashboard. Nil means the repo has no dashboard.
func (c *githubClient) renovateDashboard(repo string) (*string, error) {
	var issues []struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/issues?state=open&per_page=100&creator=%s",
		c.org, repo, url.QueryEscape("renovate[bot]"))
	if err := c.getJSON(endpoint, &issues); err != nil {
		return nil, err
	}
	for _, issue := range issues {
		if issue.Title == "Dependency Dashboard" {
			return &issue.Body, nil
		}
	}
	return nil, nil
}

// Renovate gives each errored update a retry checkbox carrying this marker.
// Nothing else on the dashboard uses it.
func erroredUpdates(body string) int {
	return strings.Count(body, "<!-- retry-branch=")
}

// pendingUpdates lists the updates waiting out minimumReleaseAge, which get
// an unpend checkbox. The commit prefix ("chore(deps): ") is dropped.
func pendingUpdates(body string) []string {
	var updates []string
	for _, line := range strings.Split(body, "\n") {
		_, after, found := strings.Cut(line, "<!-- unpend-branch=")
		if !found {
			continue
		}
		_, title, _ := strings.Cut(after, "-->")
		if _, rest, ok := strings.Cut(title, ": "); ok {
			title = rest
		}
		updates = append(updates, strings.TrimSpace(title))
	}
	return updates
}

// basePin is a platform base image as a repo pins it: image name, tag and digest.
type basePin struct{ image, tag, digest string }

// Renovate lists each pin under Detected Dependencies as
// `ghcr.io/cujarrett/base-nginx 1.31-alpine@sha256:...`.
var basePinPattern = regexp.MustCompile("ghcr\\.io/cujarrett/(base-[a-z0-9-]+) ([^@\\s`]+)@(sha256:[0-9a-f]{64})")

// baseImagePins reads base image pins from the dashboard.
// A stalled Renovate leaves the old pin listed, which still reads as drift.
func baseImagePins(body string) []basePin {
	var pins []basePin
	for _, m := range basePinPattern.FindAllStringSubmatch(body, -1) {
		pins = append(pins, basePin{image: m[1], tag: m[2], digest: m[3]})
	}
	return pins
}

// liveDigests returns every digest a GHCR tag serves today: the index and each platform manifest in it.
// Renovate keeps a platform pin on that platform's manifest, so a pin of either is current.
// The base images are public, so an anonymous pull token is enough.
func (c *githubClient) liveDigests(image, tag string) ([]string, error) {
	var auth struct {
		Token string `json:"token"`
	}
	tokenURL := fmt.Sprintf("https://ghcr.io/token?scope=repository:%s/%s:pull", c.org, image)
	resp, err := c.httpClient.Get(tokenURL)
	if err != nil {
		return nil, err
	}
	err = json.NewDecoder(resp.Body).Decode(&auth)
	resp.Body.Close() //nolint:errcheck
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("https://ghcr.io/v2/%s/%s/manifests/%s", c.org, image, tag), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+auth.Token)
	req.Header.Set("Accept", "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json")
	resp, err = c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck
	digest := resp.Header.Get("Docker-Content-Digest")
	if resp.StatusCode != http.StatusOK || digest == "" {
		return nil, fmt.Errorf("ghcr returned %d for %s:%s", resp.StatusCode, image, tag)
	}
	var index struct {
		Manifests []struct {
			Digest string `json:"digest"`
		} `json:"manifests"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&index); err != nil {
		return nil, err
	}
	digests := []string{digest}
	for _, m := range index.Manifests {
		digests = append(digests, m.Digest)
	}
	return digests, nil
}

// requiredChecks counts the status checks branch protection requires.
// Unprotected: zero, since nothing gates the merge.
// Protected with no protection detail: nil, because the token cannot see it.
func requiredChecks(b branchResponse) *int {
	n := 0
	switch {
	case !b.Protected:
		return &n
	case b.Protection == nil:
		return nil
	case b.Protection.RequiredStatusChecks != nil:
		n = len(b.Protection.RequiredStatusChecks.Contexts)
	}
	return &n
}

func labelNames(labels []struct {
	Name string `json:"name"`
}) []string {
	out := make([]string, 0, len(labels))
	for _, l := range labels {
		out = append(out, l.Name)
	}
	return out
}

func (c *githubClient) getJSON(endpoint string, out any) error {
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("github returned %d for %s", resp.StatusCode, endpoint)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

type workflowRun struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
}

type workflowRunsResult struct {
	Runs []workflowRun `json:"workflow_runs"`
}

// workflowRunsSince returns default-branch workflow runs created after cutoff.
// Runs still in flight carry an empty conclusion and are dropped, so a poll
// mid-build does not report a phantom outcome.
func (c *githubClient) workflowRunsSince(repo string, cutoff time.Time) ([]workflowRun, error) {
	endpoint := fmt.Sprintf(
		"https://api.github.com/repos/%s/%s/actions/runs?branch=main&created=%s&per_page=%d",
		c.org, repo, url.QueryEscape(">"+cutoff.UTC().Format("2006-01-02")), searchPageSize)

	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github workflow runs returned %d for repo %s", resp.StatusCode, repo)
	}

	var result workflowRunsResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}

	out := make([]workflowRun, 0, len(result.Runs))
	for _, r := range result.Runs {
		if r.Conclusion != "" {
			out = append(out, r)
		}
	}
	return out, nil
}

type pushRun struct {
	Name       string    `json:"name"`
	SHA        string    `json:"head_sha"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	CreatedAt  time.Time `json:"created_at"`
}

// recentPushRuns returns the newest runs that a push to main started, including unfinished ones.
func (c *githubClient) recentPushRuns(repo string) ([]pushRun, error) {
	var result struct {
		Runs []pushRun `json:"workflow_runs"`
	}
	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/actions/runs?branch=main&event=push&per_page=20", c.org, repo)
	if err := c.getJSON(endpoint, &result); err != nil {
		return nil, err
	}
	return result.Runs, nil
}

// throttleSearch blocks until minSearchInterval has passed since the last
// search call, serializing every caller so the whole poll - not just one
// goroutine - stays under GitHub's per-minute Search API limit.
func (c *githubClient) throttleSearch() {
	c.searchMu.Lock()
	defer c.searchMu.Unlock()
	if wait := minSearchInterval - time.Since(c.lastSearch); wait > 0 {
		time.Sleep(wait)
	}
	c.lastSearch = time.Now()
}

// searchPRs runs a GitHub search/issues query and returns every matching item.
// mergedSince, openedSince and openNow all share this - only the query string
// differs between them. GitHub serves at most 1000 results, which is 10 pages.
func (c *githubClient) searchPRs(q string) ([]prItem, error) {
	var items []prItem
	for page := 1; page <= 10; page++ {
		batch, err := c.searchPage(q, page)
		if err != nil {
			return nil, err
		}
		items = append(items, batch...)
		if len(batch) < searchPageSize {
			break
		}
	}
	return items, nil
}

func (c *githubClient) searchPage(q string, page int) ([]prItem, error) {
	endpoint := fmt.Sprintf("https://api.github.com/search/issues?q=%s&sort=created&order=asc&per_page=%d&page=%d",
		url.QueryEscape(q), searchPageSize, page)

	var lastStatus int
	for attempt := range searchAttempts {
		c.throttleSearch()

		req, err := http.NewRequest(http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("Authorization", "Bearer "+c.token)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, err
		}

		if resp.StatusCode == http.StatusOK {
			var result searchResult
			err := json.NewDecoder(resp.Body).Decode(&result)
			resp.Body.Close() //nolint:errcheck
			if err != nil {
				return nil, err
			}
			return result.Items, nil
		}

		lastStatus = resp.StatusCode
		wait := retryAfter(resp, attempt)
		resp.Body.Close() //nolint:errcheck

		// A 403 here is the search rate limit, not a permission problem, and it
		// clears on its own. Anything else is not going to improve by waiting.
		if lastStatus != http.StatusForbidden && lastStatus != http.StatusTooManyRequests {
			break
		}
		time.Sleep(wait)
	}

	return nil, fmt.Errorf("github search returned %d for query %q", lastStatus, q)
}

// retryAfter honours GitHub's own backoff headers when it sends them and falls
// back to doubling, so a throttled poll waits seconds rather than losing the
// window until the next tick.
func retryAfter(resp *http.Response, attempt int) time.Duration {
	if v := resp.Header.Get("Retry-After"); v != "" {
		if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	if v := resp.Header.Get("X-RateLimit-Reset"); v != "" {
		if unix, err := strconv.ParseInt(v, 10, 64); err == nil {
			if d := time.Until(time.Unix(unix, 0)); d > 0 && d < time.Minute {
				return d
			}
		}
	}
	return time.Duration(1<<attempt) * searchRetryBase
}

// mergedSince returns PRs merged in repo after cutoff, oldest first is not
// guaranteed by the API - callers must sort if order matters.
func (c *githubClient) mergedSince(repo string, cutoff time.Time) ([]prItem, error) {
	q := fmt.Sprintf("repo:%s/%s is:pr is:merged merged:>%s", c.org, repo, cutoff.UTC().Format(time.RFC3339))
	return c.searchPRs(q)
}

// openedSince returns PRs opened in repo after cutoff, regardless of current state.
func (c *githubClient) openedSince(repo string, cutoff time.Time) ([]prItem, error) {
	q := fmt.Sprintf("repo:%s/%s is:pr created:>%s", c.org, repo, cutoff.UTC().Format(time.RFC3339))
	return c.searchPRs(q)
}

// openNow returns PRs currently open in repo - a point-in-time snapshot, not a window.
func (c *githubClient) openNow(repo string) ([]prItem, error) {
	q := fmt.Sprintf("repo:%s/%s is:pr is:open", c.org, repo)
	return c.searchPRs(q)
}

type commitItem struct {
	SHA    string `json:"sha"`
	Commit struct {
		Message   string `json:"message"`
		Committer struct {
			Date time.Time `json:"date"`
		} `json:"committer"`
	} `json:"commit"`
}

// commitsSince lists default-branch commits that landed after cutoff.
// 409: the repo is empty. 403 or 404: the token cannot read its contents. Both return nothing.
func (c *githubClient) commitsSince(repo string, cutoff time.Time) ([]commitItem, error) {
	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/commits?since=%s&per_page=100",
		c.org, repo, url.QueryEscape(cutoff.UTC().Format(time.RFC3339)))
	var commits []commitItem
	for endpoint != "" {
		req, err := http.NewRequest(http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("Authorization", "Bearer "+c.token)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		switch resp.StatusCode {
		case http.StatusOK:
		case http.StatusConflict, http.StatusForbidden, http.StatusNotFound:
			resp.Body.Close() //nolint:errcheck
			return nil, nil
		default:
			resp.Body.Close() //nolint:errcheck
			return nil, fmt.Errorf("github returned %d for %s", resp.StatusCode, endpoint)
		}
		var batch []commitItem
		err = json.NewDecoder(resp.Body).Decode(&batch)
		resp.Body.Close() //nolint:errcheck
		if err != nil {
			return nil, err
		}
		commits = append(commits, batch...)
		endpoint = nextPage(resp.Header.Get("Link"))
	}
	return commits, nil
}
