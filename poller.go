package main

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Every combination is written on every poll, so one that drops to zero reports
// zero instead of leaving a stale series behind.
var authors = []string{"human", "bot"}
var merges = []string{"clicked", "auto", "bot"}

// scope is what tells the auto-merge candidate pile apart from the pile that
// never had a chance: a human PR is never in scope for any bot's auto-merge
// workflow, and a bot PR outside the grouped branches (a major bump) isn't
// either.
var scopes = []string{"human", "auto-candidate", "excluded"}

// Written on every poll for the same reason as categories - a conclusion that
// stops happening reports zero instead of holding its last value forever.
var conclusions = []string{"success", "failure", "cancelled", "skipped"}

// The windows the dashboard graphs. Each poll fetches once out to the widest
// and buckets locally, so it's one search call per repo, not one per window.
// Nothing wider than 30d belongs here: the widest window sets how many per-PR
// lookups the first poll after a restart costs.
var windows = []time.Duration{24 * time.Hour, 7 * 24 * time.Hour, 30 * 24 * time.Hour}

var prMerged = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_pr_merged",
		Help: "Pull requests merged within a window, by who opened it, how it reached main, and whether it was ever eligible for the auto-merge workflow. The window label is a rolling duration, except \"today\", which is the calendar day so far.",
	},
	[]string{"repo", "author", "merge", "scope", "window"},
)

var prOpened = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_pr_opened",
		Help: "Pull requests opened within a window, regardless of current state, by who opened it.",
	},
	[]string{"repo", "author", "window"},
)

// Point-in-time, not windowed - "how many PRs are open right now".
var prOpen = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_pr_open",
		Help: "Pull requests currently open, by who opened it and whether it's eligible for auto-merge.",
	},
	[]string{"repo", "author", "scope"},
)

// Workflow runs on the default branch, so a pass rate reads as "did main stay
// green" rather than counting every push to every feature branch.
var workflowRuns = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_workflow_runs",
		Help: "Workflow runs on the default branch within the lookback window, by repo and conclusion.",
	},
	[]string{"repo", "conclusion"},
)

// One series per workflow seen on the first page of runs, so a scheduled check that
// keeps failing on main shows up even while the repo's overall pass rate looks fine.
var workflowLatestFailed = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_workflow_latest_failed",
		Help: "1 if the most recent finished default-branch run of this workflow failed, otherwise 0.",
	},
	[]string{"repo", "workflow"},
)

// Each workflow's newest push to main, so a dashboard can follow one from CI to running pods.
var pushRunState = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_push_run_state",
		Help: "State of each workflow's newest run from a push to main: 0 waiting, 1 running, 2 passed, 3 failed, 4 stopped.",
	},
	[]string{"repo", "workflow", "sha"},
)

var pushRunCreated = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_push_run_created_timestamp_seconds",
		Help: "When each workflow's newest run from a push to main was created, in Unix seconds.",
	},
	[]string{"repo", "workflow", "sha"},
)

// A failed poll and a quiet week both leave prMerged flat, so an expired token
// is invisible without this.
var prOpenBlocked = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_pr_open_blocked",
		Help: "Pull requests with auto-merge armed that GitHub is refusing to merge, almost always a failed required check. Automation is on and a person is still needed.",
	},
	[]string{"repo"},
)

// Off means an armed auto-merge never fires, so Renovate falls back to merging
// on its own next visit, hours later. Nothing fails, so only this shows it.
var repoAllowAutoMerge = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_repo_allow_auto_merge",
		Help: "1 when the repo lets GitHub merge a PR as soon as its required checks pass.",
	},
	[]string{"repo"},
)

// Off leaves every merged PR's branch behind, so stale branches pile up.
var repoDeleteBranchOnMerge = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_repo_delete_branch_on_merge",
		Help: "1 when GitHub deletes a PR's branch once it merges.",
	},
	[]string{"repo"},
)

var repoRequiredChecks = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_repo_required_checks",
		Help: "Status checks the default branch requires before a merge. Zero means auto-merge has nothing to wait on.",
	},
	[]string{"repo"},
)

// Off means Renovate never hears about a vulnerable dependency, so security
// fixes wait out the normal release age like any other update.
var repoVulnerabilityAlerts = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_repo_vulnerability_alerts",
		Help: "1 when Dependabot alerts are on for the repo.",
	},
	[]string{"repo"},
)

// The token silently losing a permission would otherwise leave the settings
// gauges missing, and an alert on a missing series never fires.
var repoSettingsVisible = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_repo_settings_visible",
		Help: "1 when the token can read every repo setting this exporter reports.",
	},
	[]string{"repo"},
)

// An errored update has no PR, so nothing else shows it.
var renovateErrored = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_renovate_errored",
		Help: "Updates on the repo's Renovate Dependency Dashboard that failed to build a branch.",
	},
	[]string{"repo"},
)

// Updates Renovate has found but holds back until they are minimumReleaseAge
// old. Each is a PR that opens on its own, so they are the fixes already on
// the way.
var renovatePending = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_renovate_pending",
		Help: "1 for each update on the repo's Renovate Dependency Dashboard waiting out its release age.",
	},
	[]string{"repo", "update"},
)

// A repo still on an old base image digest has not taken the latest OS fixes.
// It catches a Renovate that stopped visiting the repo, which sends no other signal.
var baseImageDrift = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_base_image_drift",
		Help: "1 when the repo pins a platform base image digest that its tag no longer serves.",
	},
	[]string{"repo", "image", "tag"},
)

// One series per open Dependabot alert, so a dashboard can list them.
// relationship: direct or transitive. Transitive is a child package.
var dependencyAlertOpen = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_dependency_alert",
		Help: "1 for each open Dependabot alert on the repo's dependencies, child packages included.",
	},
	[]string{"repo", "id", "package", "ecosystem", "severity", "scope", "relationship", "installed_version", "fixed_version"},
)

// Zero means an empty alert list for the repo is unknown, not clean.
var dependencyAlertsVisible = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_dependency_alerts_visible",
		Help: "1 when the token can read the repo's Dependabot alerts.",
	},
	[]string{"repo"},
)

// token value comes from the Token-Value, Model and Time-Spent trailers that
// Claude Code sessions add to commits. Token value is the tokens at API list prices, not what a subscription bills. Months are calendar months in the process timezone.
// Only this month and last are exported, and the archive Prometheus keeps the history.
var tokenValueUSD = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_token_value_usd",
		Help: "Claude token use priced at API list prices, in US dollars, from Token-Value commit trailers on the default branch, by commit type, model and month. A subscription bills a flat fee instead.",
	},
	[]string{"repo", "type", "model", "month"},
)

var timeSpentMinutes = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_time_spent_minutes",
		Help: "Minutes from Time-Spent commit trailers on the default branch, by commit type, model and month.",
	},
	[]string{"repo", "type", "model", "month"},
)

// One series per commit, so a table can rank changes.
// Not archived: the archive keeps the monthly totals, and commits only matter while recent.
var commitTokenValueUSD = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_commit_token_value_usd",
		Help: "Token value of one default-branch commit from its Token-Value trailer, priced at API list prices.",
	},
	[]string{"repo", "sha", "type", "model", "title", "month"},
)

var commitTimeSpentMinutes = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_commit_time_spent_minutes",
		Help: "Minutes from one default-branch commit's Time-Spent trailer.",
	},
	[]string{"repo", "sha", "type", "model", "title", "month"},
)

var tokenValueCommits = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "github_exporter_token_value_commits",
		Help: "Default-branch commits carrying a Token-Value trailer, by commit type, model and month.",
	},
	[]string{"repo", "type", "model", "month"},
)

// Repo settings change by hand a few times a year, so hourly is plenty and
// keeps two extra calls per repo off every five-minute poll.
const settingsInterval = time.Hour

var pollErrorsTotal = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "github_exporter_poll_errors_total",
		Help: "Failed GitHub polls, by repo.",
	},
	[]string{"repo"},
)

func init() {
	prometheus.MustRegister(prMerged, prOpened, prOpen, prOpenBlocked, pollErrorsTotal, workflowRuns, workflowLatestFailed, pushRunState, pushRunCreated, repoAllowAutoMerge, repoDeleteBranchOnMerge, repoRequiredChecks,
		repoVulnerabilityAlerts, repoSettingsVisible, renovateErrored, renovatePending, baseImageDrift, dependencyAlertOpen, dependencyAlertsVisible,
		tokenValueUSD, timeSpentMinutes, tokenValueCommits, commitTokenValueUSD, commitTimeSpentMinutes)
}

// author says who opened the PR. Any GitHub App account - Dependabot, Renovate,
// or otherwise - uses the "[bot]" suffix, so this isn't tied to one tool's name.
// Everything about how it merged comes from mergeFacts instead, because a
// title cannot tell you that.
func author(item prItem) string {
	if strings.HasSuffix(item.User.Login, "[bot]") {
		return "bot"
	}
	return "human"
}

// mergeKind reads GitHub's own record rather than inferring from a title.
// "auto" is a merge GitHub performed once checks passed, "clicked" is a person
// pressing the button, "bot" is a workflow or app merging with its own token.
func mergeKind(f mergeFacts) string {
	switch {
	case f.autoMerge:
		return "auto"
	case strings.HasSuffix(f.mergedBy, "[bot]"):
		return "bot"
	default:
		return "clicked"
	}
}

// The label Renovate puts on every update it is configured to merge on its own.
const autoMergeLabel = "automerge"

// candidateScope classifies whether a PR could ever have been auto-merged, merged
// or not. The label is the bot stating its own intent, which is the only signal
// that survives a repo turning grouping off - an ungrouped minor and a major
// both get a per-package branch name.
//
// The branch match below covers PRs merged before the label existed. The widest
// window is 30 days, so nothing on the dashboard predates the label after
// 2026-10-07 and the branch match can be deleted then.
func candidateScope(isBot bool, branch string, labels []string) string {
	if !isBot {
		return "human"
	}
	if slices.Contains(labels, autoMergeLabel) {
		return "auto-candidate"
	}
	if strings.Contains(branch, "/non-breaking") || strings.Contains(branch, "/actions-") {
		return "auto-candidate"
	}
	return "excluded"
}

func scope(item prItem, f mergeFacts) string {
	return candidateScope(author(item) == "bot", f.branch, f.labels)
}

type poller struct {
	client     *githubClient
	repos      []string
	logger     *slog.Logger
	settingsAt time.Time

	// Live base image digests, keyed image:tag. Cleared each settings poll.
	liveDigests map[string][]string

	// The last good answer for GET /merges. Nil until the first count finishes.
	merges atomic.Pointer[mergeStats]
}

func newPoller(client *githubClient, repos []string, logger *slog.Logger) *poller {
	return &poller{client: client, repos: repos, logger: logger}
}

func (p *poller) run(ctx context.Context, interval time.Duration) {
	p.pollAll()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.pollAll()
		}
	}
}

// A CI run takes two or three minutes, so a one-minute poll sees it running.
// One call per repo per minute fits GitHub's 5,000 an hour.
const pushInterval = time.Minute

// runPushes has its own loop because one full poll takes minutes.
func (p *poller) runPushes(ctx context.Context) {
	p.pollPushes()
	ticker := time.NewTicker(pushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.pollPushes()
		}
	}
}

func (p *poller) pollPushes() {
	repos, err := p.repoNames()
	if err != nil {
		p.logger.Error("repo discovery failed, skipping this push poll", "err", err)
		return
	}
	for _, repo := range repos {
		runs, err := p.client.recentPushRuns(repo)
		if err != nil {
			pollErrorsTotal.WithLabelValues(repo).Inc()
			p.logger.Error("push run poll failed", "repo", repo, "err", err)
			continue
		}
		// The commit is a label, so the previous push's series must go.
		pushRunState.DeletePartialMatch(prometheus.Labels{"repo": repo})
		pushRunCreated.DeletePartialMatch(prometheus.Labels{"repo": repo})
		for _, r := range newestPerWorkflow(runs) {
			sha := r.SHA[:min(7, len(r.SHA))]
			pushRunState.WithLabelValues(repo, r.Name, sha).Set(runState(r))
			pushRunCreated.WithLabelValues(repo, r.Name, sha).Set(float64(r.CreatedAt.Unix()))
		}
	}
}

// newestPerWorkflow relies on GitHub listing runs newest first.
func newestPerWorkflow(runs []pushRun) []pushRun {
	var newest []pushRun
	seen := map[string]bool{}
	for _, r := range runs {
		if !seen[r.Name] {
			seen[r.Name] = true
			newest = append(newest, r)
		}
	}
	return newest
}

// runState returns the number that github_exporter_push_run_state documents.
func runState(r pushRun) float64 {
	switch r.Status {
	case "completed":
	case "in_progress":
		return 1
	default:
		return 0
	}
	switch r.Conclusion {
	case "success":
		return 2
	case "failure", "timed_out", "startup_failure":
		return 3
	default:
		return 4
	}
}

// repoNames returns the configured repos, or every active repo the account owns.
func (p *poller) repoNames() ([]string, error) {
	if len(p.repos) > 0 {
		return p.repos, nil
	}
	return p.client.listRepos()
}

func (p *poller) pollAll() {
	repos, err := p.repoNames()
	if err != nil {
		p.logger.Error("repo discovery failed, skipping this poll", "err", err)
		return
	}
	settingsDue := time.Since(p.settingsAt) >= settingsInterval
	if settingsDue {
		p.settingsAt = time.Now()
		p.liveDigests = map[string][]string{}
	}
	for _, repo := range repos {
		p.pollRepo(repo)
		if settingsDue {
			p.pollSettings(repo)
			p.pollDependencyAlerts(repo)
			p.pollTokenValue(repo)
		}
	}
}

func (p *poller) pollSettings(repo string) {
	s, err := p.client.settingsFor(repo)
	if err != nil {
		pollErrorsTotal.WithLabelValues(repo).Inc()
		p.logger.Error("settings poll failed", "repo", repo, "err", err)
		return
	}
	visible := 1.0
	if s.allowAutoMerge == nil || s.deleteBranchOnMerge == nil || s.requiredChecks == nil || s.vulnerabilityAlerts == nil {
		visible = 0
		p.logger.Warn("token cannot see repo merge settings", "repo", repo)
	}
	repoSettingsVisible.WithLabelValues(repo).Set(visible)
	if s.vulnerabilityAlerts != nil {
		v := 0.0
		if *s.vulnerabilityAlerts {
			v = 1
		}
		repoVulnerabilityAlerts.WithLabelValues(repo).Set(v)
	}

	dashboard, err := p.client.renovateDashboard(repo)
	if err != nil {
		pollErrorsTotal.WithLabelValues(repo).Inc()
		p.logger.Error("renovate dashboard poll failed", "repo", repo, "err", err)
	} else if dashboard != nil {
		renovateErrored.WithLabelValues(repo).Set(float64(erroredUpdates(*dashboard)))
		// An update that opened its PR leaves the list, so its series must go too.
		renovatePending.DeletePartialMatch(prometheus.Labels{"repo": repo})
		for _, update := range pendingUpdates(*dashboard) {
			renovatePending.WithLabelValues(repo, update).Set(1)
		}
		p.setBaseImageDrift(repo, baseImagePins(*dashboard))
	}
	if s.allowAutoMerge != nil {
		v := 0.0
		if *s.allowAutoMerge {
			v = 1
		}
		repoAllowAutoMerge.WithLabelValues(repo).Set(v)
	}
	if s.deleteBranchOnMerge != nil {
		v := 0.0
		if *s.deleteBranchOnMerge {
			v = 1
		}
		repoDeleteBranchOnMerge.WithLabelValues(repo).Set(v)
	}
	if s.requiredChecks != nil {
		repoRequiredChecks.WithLabelValues(repo).Set(float64(*s.requiredChecks))
	}
}

func (p *poller) setBaseImageDrift(repo string, pins []basePin) {
	baseImageDrift.DeletePartialMatch(prometheus.Labels{"repo": repo})
	drift := map[[2]string]float64{}
	for _, pin := range pins {
		key := pin.image + ":" + pin.tag
		live, ok := p.liveDigests[key]
		if !ok {
			var err error
			live, err = p.client.liveDigests(pin.image, pin.tag)
			if err != nil {
				pollErrorsTotal.WithLabelValues(repo).Inc()
				p.logger.Error("base image digest lookup failed", "repo", repo, "image", key, "err", err)
				continue
			}
			p.liveDigests[key] = live
		}
		// A repo can pin the same image in several files. Any stale pin counts.
		k := [2]string{pin.image, pin.tag}
		if !slices.Contains(live, pin.digest) {
			drift[k] = 1
		} else if _, seen := drift[k]; !seen {
			drift[k] = 0
		}
	}
	for k, v := range drift {
		baseImageDrift.WithLabelValues(repo, k[0], k[1]).Set(v)
	}
}

func (p *poller) pollDependencyAlerts(repo string) {
	alerts, visible, err := p.client.dependencyAlerts(repo)
	if err != nil {
		pollErrorsTotal.WithLabelValues(repo).Inc()
		p.logger.Error("dependency alerts poll failed", "repo", repo, "err", err)
		return
	}
	// A fixed alert leaves the list, so its series must go too.
	dependencyAlertOpen.DeletePartialMatch(prometheus.Labels{"repo": repo})
	if !visible {
		dependencyAlertsVisible.WithLabelValues(repo).Set(0)
		return
	}
	dependencyAlertsVisible.WithLabelValues(repo).Set(1)
	for _, a := range alerts {
		dependencyAlertOpen.WithLabelValues(repo, a.id, a.pkg, a.ecosystem, a.severity, a.scope, a.relationship, a.installed, a.fixed).Set(1)
	}
}

// pollRepo recounts every window from scratch rather than tracking a cursor, so
// a restart reports the same numbers the previous process did.
func (p *poller) pollRepo(repo string) {
	now := time.Now()
	widest := windows[len(windows)-1]

	p.pollMerged(repo, now, widest)
	p.pollOpened(repo, now, widest)
	p.pollOpenNow(repo)
	p.pollWorkflows(repo, now.Add(-widest)) // 30d, the one figure the CI panel headlines
}

type mergedKey struct{ author, merge, scope string }

func (p *poller) pollMerged(repo string, now time.Time, widest time.Duration) {
	items, err := p.client.mergedSince(repo, now.Add(-widest))
	if err != nil {
		pollErrorsTotal.WithLabelValues(repo).Inc()
		p.logger.Error("poll failed", "repo", repo, "err", err)
		return
	}

	// Every window is a subset of the widest one, so one search feeds all of them.
	cutoffs := mergedCutoffs(now)
	counts := make(map[string]map[mergedKey]float64, len(cutoffs))
	for label := range cutoffs {
		counts[label] = map[mergedKey]float64{}
	}
	for _, item := range items {
		if item.PullRequest.MergedAt == nil {
			continue
		}
		facts, err := p.client.mergeFactsFor(repo, item.Number)
		if err != nil {
			pollErrorsTotal.WithLabelValues(repo).Inc()
			p.logger.Error("merge facts failed", "repo", repo, "pr", item.Number, "err", err)
			return
		}
		k := mergedKey{author(item), mergeKind(facts), scope(item, facts)}
		for label, cutoff := range cutoffs {
			if item.PullRequest.MergedAt.After(cutoff) {
				counts[label][k]++
			}
		}
	}

	for label := range cutoffs {
		for _, a := range authors {
			for _, m := range merges {
				for _, s := range scopes {
					prMerged.WithLabelValues(repo, a, m, s, label).Set(counts[label][mergedKey{a, m, s}])
				}
			}
		}
	}
}

// mergedCutoffs pairs every window label with the moment it starts. "today" is
// a calendar day in the process timezone rather than a rolling window, so a
// per-day chart can draw a bar that grows through the day instead of one that
// only appears once the day is over.
func mergedCutoffs(now time.Time) map[string]time.Time {
	cutoffs := make(map[string]time.Time, len(windows)+1)
	for _, w := range windows {
		cutoffs[windowLabel(w)] = now.Add(-w)
	}
	cutoffs["today"] = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	return cutoffs
}

func (p *poller) pollOpened(repo string, now time.Time, widest time.Duration) {
	items, err := p.client.openedSince(repo, now.Add(-widest))
	if err != nil {
		pollErrorsTotal.WithLabelValues(repo).Inc()
		p.logger.Error("opened poll failed", "repo", repo, "err", err)
		return
	}

	counts := make(map[time.Duration]map[string]float64, len(windows))
	for _, w := range windows {
		counts[w] = map[string]float64{}
	}
	for _, item := range items {
		a := author(item)
		for _, w := range windows {
			if item.CreatedAt.After(now.Add(-w)) {
				counts[w][a]++
			}
		}
	}

	for _, w := range windows {
		label := windowLabel(w)
		for _, a := range authors {
			prOpened.WithLabelValues(repo, a, label).Set(counts[w][a])
		}
	}
}

func (p *poller) pollOpenNow(repo string) {
	items, err := p.client.openNow(repo)
	if err != nil {
		pollErrorsTotal.WithLabelValues(repo).Inc()
		p.logger.Error("open poll failed", "repo", repo, "err", err)
		return
	}

	type authorScopeKey struct{ author, scope string }
	counts := map[authorScopeKey]float64{}
	blocked := 0.0
	for _, item := range items {
		a := author(item)
		branch := ""
		var labels []string
		if a == "bot" {
			facts, err := p.client.openFactsFor(repo, item.Number)
			if err != nil {
				pollErrorsTotal.WithLabelValues(repo).Inc()
				p.logger.Error("open PR lookup failed", "repo", repo, "pr", item.Number, "err", err)
				continue
			}
			branch = facts.branch
			labels = facts.labels
			if facts.autoMerge && facts.blocked {
				blocked++
			}
		}
		counts[authorScopeKey{a, candidateScope(a == "bot", branch, labels)}]++
	}
	prOpenBlocked.WithLabelValues(repo).Set(blocked)
	for _, a := range authors {
		for _, s := range scopes {
			prOpen.WithLabelValues(repo, a, s).Set(counts[authorScopeKey{a, s}])
		}
	}
}

// windowLabel renders a duration as whole days, which is the only granularity
// any window is ever set to.
func windowLabel(d time.Duration) string {
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func (p *poller) pollWorkflows(repo string, cutoff time.Time) {
	runs, err := p.client.workflowRunsSince(repo, cutoff)
	if err != nil {
		pollErrorsTotal.WithLabelValues(repo).Inc()
		p.logger.Error("workflow poll failed", "repo", repo, "err", err)
		return
	}

	counts := make(map[string]float64, len(conclusions))
	for _, r := range runs {
		counts[r.Conclusion]++
	}
	for _, c := range conclusions {
		workflowRuns.WithLabelValues(repo, c).Set(counts[c])
	}

	// Cleared first, so a renamed or deleted workflow drops out instead of alerting forever.
	workflowLatestFailed.DeletePartialMatch(prometheus.Labels{"repo": repo})
	for name, conclusion := range latestConclusions(runs) {
		failed := 0.0
		if conclusion == "failure" {
			failed = 1
		}
		workflowLatestFailed.WithLabelValues(repo, name).Set(failed)
	}
}

// latestConclusions keeps each workflow's newest result.
// GitHub lists runs newest first, so the first run seen per name wins.
func latestConclusions(runs []workflowRun) map[string]string {
	latest := make(map[string]string)
	for _, r := range runs {
		if _, seen := latest[r.Name]; !seen {
			latest[r.Name] = r.Conclusion
		}
	}
	return latest
}

// spend is what one commit's trailers say a Claude Code session used.
type spend struct {
	kind    string
	model   string
	usd     float64
	minutes float64
}

// spendFrom reads the trailers token-spend.py writes.
// Every matching line counts, so a squash merge of several commits sums them.
// ok is false when no Token-Value line parses.
func spendFrom(message string) (s spend, ok bool) {
	s = spend{kind: commitType(message), model: "unknown"}
	modelSeen := false
	// A squash body lists each commit as "* type: title" above its own trailers.
	bulletKind := ""
	usdByKind := map[string]float64{}
	for _, line := range strings.Split(message, "\n") {
		line = strings.TrimSpace(line)
		if bullet, isBullet := strings.CutPrefix(line, "* "); isBullet {
			bulletKind = commitType(bullet)
			continue
		}
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		value = strings.TrimSpace(value)
		switch key {
		case "Token-Value":
			usd, err := strconv.ParseFloat(strings.TrimPrefix(value, "$"), 64)
			if err == nil {
				s.usd += usd
				usdByKind[bulletKind] += usd
				ok = true
			}
		case "Time-Spent":
			d, err := time.ParseDuration(value)
			if err == nil {
				s.minutes += d.Minutes()
			}
		case "Model":
			// A squash holds one Model line per commit. The first one names the model.
			if !modelSeen && value != "" {
				s.model = value
				modelSeen = true
			}
		}
	}
	if s.kind == "" {
		s.kind = topKind(usdByKind)
	}
	return s, ok
}

// commitTypes are the only buckets the dashboard shows.
var commitTypes = map[string]bool{
	"feat": true, "fix": true, "docs": true, "perf": true, "refactor": true, "test": true,
	"chore": true, "ci": true, "build": true, "style": true, "revert": true,
}

// commitType reads the conventional commit type from the first line, such as "feat" or "fix".
// It returns "" when the title has none.
func commitType(message string) string {
	title, _, _ := strings.Cut(message, "\n")
	prefix, _, found := strings.Cut(title, ":")
	if !found {
		return ""
	}
	prefix, _, _ = strings.Cut(prefix, "(")
	prefix = strings.TrimSuffix(prefix, "!")
	if !commitTypes[prefix] {
		return ""
	}
	return prefix
}

// topKind is the type holding the most value in a squash.
// Untyped work with nothing to go on counts as chore.
func topKind(usdByKind map[string]float64) string {
	kind, best := "chore", 0.0
	for k, usd := range usdByKind {
		if k != "" && (usd > best || usd == best && k < kind) {
			kind, best = k, usd
		}
	}
	return kind
}

// spendFixes corrects commits whose trailers are wrong, by full SHA.
// Merged history stays as it is, so the exporter fixes the numbers instead.
//   - dropValue: the trailers copy another repo's commit from the same session.
//   - otherwise: Time-Spent counted idle hours, from before token-value.py skipped them.
var spendFixes = map[string]struct{ dropValue bool }{
	"0fc9aa35ec2c0a0dc436d853a7682cd5b5676c91": {dropValue: true}, // homelab, copy of github-exporter 542e4eb
	"932739fb92429126fa55d4a5a65604000cefe02b": {dropValue: true}, // homelab, copy of homelab a0adb38
	"072762360bfdc6b1ccfd08ef180e1f9dc07a763a": {dropValue: true}, // homelab-workspaces, copy of homelab f8db1f6
	"0aeac18ff0476069255d3fc3d361b699bf5c87a4": {dropValue: true}, // launchpad-api, copy of launchpad b9e6387
	"32cb1638e861a6a44c2b14730c3a5221dadee254": {dropValue: true}, // platform-connections-demo, copy of homelab d3acebd
	"5643df5b5736682e72ea3297edd98247b824dd7a": {},                // homelab, 20h20m
	"cdf51c2d6f2a853ae773ea5b57682fd24a699e44": {},                // homelab, 14h39m
	"6d2ca4ae957ef77cef7c77172343fb496cde5b14": {},                // homelab, 1h48m
	"ce77ecda7971e2fb1cc7e5db3d7d01020a66b62f": {},                // homelab, 1h35m for $0.11
}

// fixSpend zeroes the parts of s that spendFixes says are wrong.
func fixSpend(sha string, s spend) spend {
	fix, found := spendFixes[sha]
	if !found {
		return s
	}
	s.minutes = 0
	if fix.dropValue {
		s.usd = 0
	}
	return s
}

type spendKey struct{ kind, model, month string }

func (p *poller) pollTokenValue(repo string) {
	now := time.Now()
	thisMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	lastMonth := thisMonth.AddDate(0, -1, 0)

	// A month that rolls off the window drops out, and the archive keeps its totals.
	commits, err := p.client.commitsSince(repo, lastMonth)
	if err != nil {
		pollErrorsTotal.WithLabelValues(repo).Inc()
		p.logger.Error("token value poll failed", "repo", repo, "err", err)
		return
	}

	for _, g := range []*prometheus.GaugeVec{tokenValueUSD, timeSpentMinutes, tokenValueCommits, commitTokenValueUSD, commitTimeSpentMinutes} {
		g.DeletePartialMatch(prometheus.Labels{"repo": repo})
	}

	totals := map[spendKey]spend{}
	counts := map[spendKey]float64{}
	for _, c := range commits {
		s, ok := spendFrom(c.Commit.Message)
		if !ok {
			continue
		}
		s = fixSpend(c.SHA, s)
		month := c.Commit.Committer.Date.In(now.Location()).Format("2006-01")
		title, _, _ := strings.Cut(c.Commit.Message, "\n")
		sha := c.SHA
		if len(sha) > 7 {
			sha = sha[:7]
		}
		commitTokenValueUSD.WithLabelValues(repo, sha, s.kind, s.model, title, month).Set(s.usd)
		commitTimeSpentMinutes.WithLabelValues(repo, sha, s.kind, s.model, title, month).Set(s.minutes)
		k := spendKey{s.kind, s.model, month}
		t := totals[k]
		t.usd += s.usd
		t.minutes += s.minutes
		totals[k] = t
		counts[k]++
	}

	for k, t := range totals {
		tokenValueUSD.WithLabelValues(repo, k.kind, k.model, k.month).Set(t.usd)
		timeSpentMinutes.WithLabelValues(repo, k.kind, k.model, k.month).Set(t.minutes)
		tokenValueCommits.WithLabelValues(repo, k.kind, k.model, k.month).Set(counts[k])
	}
}
