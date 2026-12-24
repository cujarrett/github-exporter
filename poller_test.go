package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestErroredUpdates(t *testing.T) {
	body := "## Errored\n\n" +
		" - [ ] <!-- retry-branch=renovate/pin-dependencies -->chore(deps): pin dependencies\n\n" +
		"## Pending Status Checks\n\n" +
		" - [ ] <!-- unpend-branch=renovate/argo-cd-10.x -->chore(deps): update helm release argo-cd\n\n" +
		"## Open\n\n" +
		" - [ ] <!-- rebase-branch=renovate/mariadb-13.x -->chore(deps): update mariadb\n"
	if got := erroredUpdates(body); got != 1 {
		t.Errorf("erroredUpdates() = %d, want 1", got)
	}
}

func TestPendingUpdates(t *testing.T) {
	body := "## Pending Status Checks\n\n" +
		" - [ ] <!-- unpend-branch=renovate/loki-7.x -->chore(deps): update helm release loki to v7.5.0\n" +
		" - [ ] <!-- unpend-branch=renovate/redis-8.x -->chore(deps): update redis docker tag to v8\n\n" +
		"## Open\n\n" +
		" - [ ] <!-- rebase-branch=renovate/mariadb-13.x -->chore(deps): update mariadb\n"
	got := pendingUpdates(body)
	want := []string{"update helm release loki to v7.5.0", "update redis docker tag to v8"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("pendingUpdates() = %q, want %q", got, want)
	}
}

func TestBaseImagePins(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	body := "<details><summary>Dockerfile (2)</summary>\n\n" +
		" - `node 26-alpine@sha256:" + strings.Repeat("b", 64) + "`\n" +
		" - `ghcr.io/cujarrett/base-nginx 1.31-alpine@" + digest + "`\n"
	got := baseImagePins(body)
	want := []basePin{{image: "base-nginx", tag: "1.31-alpine", digest: digest}}
	if len(got) != 1 || got[0] != want[0] {
		t.Errorf("baseImagePins() = %v, want %v", got, want)
	}
}

func TestAuthor(t *testing.T) {
	cases := []struct {
		name  string
		login string
		want  string
	}{
		{name: "person", login: "cujarrett", want: "human"},
		{name: "dependabot", login: "dependabot[bot]", want: "bot"},
		{name: "renovate is a bot too", login: "renovate[bot]", want: "bot"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			item := prItem{User: struct {
				Login string `json:"login"`
			}{Login: c.login}}
			if got := author(item); got != c.want {
				t.Errorf("author() = %q, want %q", got, c.want)
			}
		})
	}
}

func TestMergeKind(t *testing.T) {
	cases := []struct {
		name  string
		facts mergeFacts
		want  string
	}{
		// auto wins over the merger, because GitHub records whoever armed
		// auto-merge as the merger rather than a bot.
		{name: "armed auto-merge", facts: mergeFacts{mergedBy: "cujarrett", autoMerge: true}, want: "auto"},
		{name: "person clicked merge", facts: mergeFacts{mergedBy: "cujarrett"}, want: "clicked"},
		{name: "workflow merged", facts: mergeFacts{mergedBy: "github-actions[bot]"}, want: "bot"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := mergeKind(c.facts); got != c.want {
				t.Errorf("mergeKind() = %q, want %q", got, c.want)
			}
		})
	}
}

func TestScope(t *testing.T) {
	dependabot := prItem{User: struct {
		Login string `json:"login"`
	}{Login: "dependabot[bot]"}}
	human := prItem{User: struct {
		Login string `json:"login"`
	}{Login: "cujarrett"}}

	cases := []struct {
		name  string
		item  prItem
		facts mergeFacts
		want  string
	}{
		{name: "human PR is never in scope", item: human, facts: mergeFacts{branch: "some-feature"}, want: "human"},
		{name: "grouped minor/patch bump", item: dependabot, facts: mergeFacts{branch: "dependabot/go_modules/api/non-breaking-abc123"}, want: "auto-candidate"},
		{name: "grouped actions bump", item: dependabot, facts: mergeFacts{branch: "dependabot/github_actions/actions-abc123"}, want: "auto-candidate"},
		{name: "ungrouped major bump", item: dependabot, facts: mergeFacts{branch: "dependabot/go_modules/api/go-1.27.0"}, want: "excluded"},
		{name: "renovate grouped bump", item: dependabot, facts: mergeFacts{branch: "renovate/non-breaking"}, want: "auto-candidate"},
		{name: "renovate major bump", item: dependabot, facts: mergeFacts{branch: "renovate/typescript-7.x"}, want: "excluded"},
		{name: "ungrouped bump the bot labelled for automerge", item: dependabot, facts: mergeFacts{branch: "renovate/argo-cd-10.x", labels: []string{"automerge"}}, want: "auto-candidate"},
		{name: "labelled human PR stays human", item: human, facts: mergeFacts{branch: "some-feature", labels: []string{"automerge"}}, want: "human"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := scope(c.item, c.facts); got != c.want {
				t.Errorf("scope() = %q, want %q", got, c.want)
			}
		})
	}
}

func TestRequiredChecks(t *testing.T) {
	protected := func(contexts []string) branchResponse {
		var b branchResponse
		if err := json.Unmarshal([]byte(`{"protected":true,"protection":{"required_status_checks":{"contexts":[]}}}`), &b); err != nil {
			t.Fatal(err)
		}
		b.Protection.RequiredStatusChecks.Contexts = contexts
		return b
	}
	cases := []struct {
		name string
		b    branchResponse
		want *int
	}{
		{name: "unprotected gates nothing", b: branchResponse{}, want: ptr(0)},
		{name: "protection hidden from the token", b: branchResponse{Protected: true}, want: nil},
		{name: "protected with no checks", b: protected(nil), want: ptr(0)},
		{name: "protected with one check", b: protected([]string{"test"}), want: ptr(1)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := requiredChecks(c.b)
			if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
				t.Errorf("requiredChecks() = %v, want %v", got, c.want)
			}
		})
	}
}

func ptr(n int) *int { return &n }

func TestLatestConclusions(t *testing.T) {
	// Newest first, as GitHub returns them.
	runs := []workflowRun{
		{Name: "pin-check", Conclusion: "failure"},
		{Name: "ci", Conclusion: "success"},
		{Name: "pin-check", Conclusion: "success"},
		{Name: "ci", Conclusion: "failure"},
	}
	got := latestConclusions(runs)
	if got["pin-check"] != "failure" || got["ci"] != "success" || len(got) != 2 {
		t.Errorf("latestConclusions() = %v, want pin-check=failure ci=success", got)
	}
}

func TestNewestPerWorkflow(t *testing.T) {
	got := newestPerWorkflow([]pushRun{
		{Name: "api", SHA: "new"},
		{Name: "spa", SHA: "old"},
		{Name: "api", SHA: "old"},
	})
	if len(got) != 2 || got[0].SHA != "new" || got[1].Name != "spa" {
		t.Errorf("newestPerWorkflow() = %v, want api=new spa=old", got)
	}
}

func TestRunState(t *testing.T) {
	cases := []struct {
		status, conclusion string
		want               float64
	}{
		{"queued", "", 0},
		{"in_progress", "", 1},
		{"completed", "success", 2},
		{"completed", "failure", 3},
		{"completed", "timed_out", 3},
		{"completed", "cancelled", 4},
	}
	for _, c := range cases {
		if got := runState(pushRun{Status: c.status, Conclusion: c.conclusion}); got != c.want {
			t.Errorf("runState(%s, %s) = %v, want %v", c.status, c.conclusion, got, c.want)
		}
	}
}

func TestAlertFrom(t *testing.T) {
	body := `{
		"dependency": {"package": {"ecosystem": "npm", "name": "minimatch"}, "scope": "development", "relationship": "transitive", "version_requirement": "9.0.9"},
		"security_advisory": {"ghsa_id": "GHSA-g3hv-75wg-m249", "cve_id": "CVE-2026-118764", "severity": "medium"},
		"security_vulnerability": {"first_patched_version": {"identifier": "11.0.1"}}
	}`
	var item alertItem
	if err := json.Unmarshal([]byte(body), &item); err != nil {
		t.Fatal(err)
	}
	want := dependencyAlert{id: "CVE-2026-118764", pkg: "minimatch", ecosystem: "npm", severity: "Medium", scope: "development", relationship: "transitive", installed: "9.0.9", fixed: "11.0.1"}
	if got := alertFrom(item); got != want {
		t.Errorf("alertFrom() = %+v, want %+v", got, want)
	}

	// No CVE yet and no fix yet: the GHSA stands in and fixed stays empty.
	item.Advisory.CVE = ""
	item.Vulnerability.FirstPatched = nil
	got := alertFrom(item)
	if got.id != "GHSA-g3hv-75wg-m249" || got.fixed != "" {
		t.Errorf("alertFrom() id = %q fixed = %q, want the GHSA and no fix", got.id, got.fixed)
	}
}

func TestNextPage(t *testing.T) {
	cases := []struct {
		name string
		link string
		want string
	}{
		{name: "next", link: `<https://api.github.com/repositories/1/dependabot/alerts?after=abc>; rel="next"`, want: "https://api.github.com/repositories/1/dependabot/alerts?after=abc"},
		{name: "prev then next", link: `<https://api.github.com/a?before=x>; rel="prev", <https://api.github.com/a?after=y>; rel="next"`, want: "https://api.github.com/a?after=y"},
		{name: "last page", link: `<https://api.github.com/a?before=x>; rel="prev"`, want: ""},
		{name: "no header", link: "", want: ""},
		{name: "other host", link: `<https://example.com/a>; rel="next"`, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := nextPage(tc.link); got != tc.want {
				t.Errorf("nextPage() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSpendFrom(t *testing.T) {
	cases := []struct {
		name    string
		message string
		want    spend
		ok      bool
	}{
		{
			name:    "one commit",
			message: "feat(claude): back up config\n\nToken-Value: $0.88\nModel: Opus 5.5\nTime-Spent: 11m",
			want:    spend{kind: "feat", model: "Opus 5.5", usd: 0.88, minutes: 11},
			ok:      true,
		},
		{
			name:    "squash of two commits sums them",
			message: "fix: retry search (#12)\n\n* fix: retry\n\nToken-Value: $1.00\nModel: Sonnet 5.5\nTime-Spent: 1h5m\n\n* test: cover retry\n\nToken-Value: $0.50\nModel: Opus 5.5\nTime-Spent: 5m",
			want:    spend{kind: "fix", model: "Sonnet 5.5", usd: 1.50, minutes: 70},
			ok:      true,
		},
		{
			name:    "untyped squash takes the type with the most value",
			message: "Big move (#271)\n\n* fix: a\n\nToken-Value: $1.00\n\n* feat: b\n\nToken-Value: $2.00\n\n* grafana: c\n\nToken-Value: $5.00",
			want:    spend{kind: "feat", model: "unknown", usd: 8},
			ok:      true,
		},
		{
			name:    "untyped commit counts as chore",
			message: "Move the blog\n\nToken-Value: $1",
			want:    spend{kind: "chore", model: "unknown", usd: 1},
			ok:      true,
		},
		{
			name:    "no trailer",
			message: "chore(deps): update golang",
			want:    spend{kind: "chore", model: "unknown"},
			ok:      false,
		},
		{
			name:    "breaking change marker and no scope",
			message: "feat!: drop v1\n\nToken-Value: $2",
			want:    spend{kind: "feat", model: "unknown", usd: 2},
			ok:      true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := spendFrom(c.message)
			if ok != c.ok || got != c.want {
				t.Errorf("spendFrom() = %+v, %v, want %+v, %v", got, ok, c.want, c.ok)
			}
		})
	}
}

func TestCommitType(t *testing.T) {
	cases := map[string]string{
		"feat(api): add route":  "feat",
		"fix: typo":             "fix",
		"Merge pull request #4": "",
		"WIP: thing":            "",
		"grafana: colors":       "",
		"docs!: rewrite":        "docs",
	}
	for title, want := range cases {
		if got := commitType(title); got != want {
			t.Errorf("commitType(%q) = %q, want %q", title, got, want)
		}
	}
}
