package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os/exec"
	"regexp"
	"slices"
	"strings"

	"github.com/screwys/git-gui/internal/config"
	"github.com/screwys/git-gui/internal/git"
	"github.com/screwys/git-gui/internal/publish"
)

// The user's own open PRs; watchPRs adds the PRs of others that were published onto from a checkout.
const searchQuery = `mine: search(query: "is:pr is:open author:@me archived:false", type: ISSUE, first: 50) { nodes { ...pr } }`

const adoptedQuery = `a%d: repository(owner: %q, name: %q) { pullRequest(number: %d) { ...pr } }`

const prFragment = `fragment pr on PullRequest {
  number title url state isDraft isCrossRepository headRefName headRefOid mergeStateStatus
  autoMergeRequest { enabledAt }
  mergeQueueEntry { headCommit { ...checks } }
  timelineItems(itemTypes: [REMOVED_FROM_MERGE_QUEUE_EVENT], last: 1) { nodes {
    ... on RemovedFromMergeQueueEvent { createdAt reason beforeCommit { oid } }
  } }
  repository { nameWithOwner ` + retryField + ` }
  commits(last: 1) { nodes { commit { ...checks } } }
}`

const checksFragment = `fragment checks on Commit { statusCheckRollup { contexts(first: 100) { nodes {
  __typename
  ... on CheckRun { id name status conclusion detailsUrl startedAt completedAt }
  ... on StatusContext { context state targetUrl startedAt: createdAt }
} } } }`

const stateQuery = `query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) { pullRequest(number: $number) { state } }
}`

// A repository with this workflow runs again each job cancelled before its first step, which never
// got a runner (Rufin's reruns the run, or puts a merge queue entry back in the queue).
const retryWorkflow = ".github/workflows/retry.yml"

const retryField = `retry: object(expression: "HEAD:` + retryWorkflow + `") { oid }`

var failedOutcomes = []string{"FAILURE", "ERROR", "TIMED_OUT", "STARTUP_FAILURE", "ACTION_REQUIRED"}

var githubRemote = regexp.MustCompile(`github\.com[:/]([^/]+/[^/]+?)(\.git)?$`)

// PR is one open pull request as written to the state file.
type PR struct {
	Repo   string   `json:"repo"`
	Number int      `json:"number"`
	Title  string   `json:"title"`
	URL    string   `json:"url"`
	Branch string   `json:"branch"`
	Head   string   `json:"head"`   // the head commit the status describes
	Status string   `json:"status"` // running, passing, merging (in the merge queue), failing or conflict
	Failed []string `json:"failed"`
	Checks []Check  `json:"checks"` // the head commit's checks, for git-gui's checks view
}

// Check is one check run or commit status of a PR's head commit.
type Check struct {
	Name string `json:"name"`
	// Status is a check run's (QUEUED, IN_PROGRESS, COMPLETED, ...); a commit status is
	// COMPLETED once it succeeded or failed and PENDING before.
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"` // SUCCESS, FAILURE, SKIPPED, ...; a commit status's state
	URL        string `json:"url,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`  // RFC 3339
	FinishedAt string `json:"finished_at,omitempty"` // RFC 3339
}

// CheckNode is a check as GitHub lists it, in GraphQL and in `gh pr view --json statusCheckRollup`.
type CheckNode struct {
	Typename    string                    `json:"__typename"`
	ID          string                    `json:"id"`
	Name        string                    `json:"name"`
	Status      string                    `json:"status"`
	Conclusion  string                    `json:"conclusion"`
	DetailsURL  string                    `json:"detailsUrl"`
	StartedAt   string                    `json:"startedAt"`
	CompletedAt string                    `json:"completedAt"`
	Context     string                    `json:"context"`
	State       string                    `json:"state"`
	TargetURL   string                    `json:"targetUrl"`
	Steps       *struct{ TotalCount int } `json:"steps"`
}

// Check gives check runs and commit statuses one shape.
func (n CheckNode) Check() Check {
	if n.Typename != "StatusContext" {
		return Check{n.Name, n.Status, n.Conclusion, n.DetailsURL, n.StartedAt, n.CompletedAt}
	}
	c := Check{Name: n.Context, Status: "PENDING", URL: n.TargetURL, StartedAt: n.StartedAt}
	if n.State != "PENDING" && n.State != "EXPECTED" {
		c.Status, c.Conclusion = "COMPLETED", n.State
	}
	return c
}

// stepsQuery counts the steps of check runs. Asked in the polled queries, steps costs a point for
// every check run of every PR, which spends the hourly rate limit in minutes.
const stepsQuery = `query($ids: [ID!]!) { nodes(ids: $ids) { ... on CheckRun { id steps(first: 1) { totalCount } } } }`

// countSteps reads the steps of the cancelled check runs in rollups: one cancelled before its
// first step never got a runner.
func (d *daemon) countSteps(ctx context.Context, rollups []*checkRollup) error {
	cancelled := map[string][]*CheckNode{}
	var ids []string
	for _, r := range rollups {
		if r == nil {
			continue
		}
		for i := range r.Contexts.Nodes {
			if n := &r.Contexts.Nodes[i]; n.Typename == "CheckRun" && n.Conclusion == "CANCELLED" {
				if cancelled[n.ID] == nil {
					ids = append(ids, n.ID)
				}
				cancelled[n.ID] = append(cancelled[n.ID], n)
			}
		}
	}
	for len(ids) > 0 {
		batch := ids[:min(len(ids), 100)]
		ids = ids[len(batch):]
		var result struct {
			Nodes []struct {
				ID    string
				Steps *struct{ TotalCount int }
			}
		}
		if err := d.graphql(ctx, stepsQuery, map[string]any{"ids": batch}, &result); err != nil {
			return err
		}
		for _, run := range result.Nodes {
			for _, n := range cancelled[run.ID] {
				n.Steps = run.Steps
			}
		}
	}
	return nil
}

// checkRollup is a commit's checks as the checks fragment reads them.
type checkRollup struct {
	Contexts struct{ Nodes []CheckNode }
}

// read lists the checks, the names of the failed ones and whether any still runs. With retried (the
// repository has retryWorkflow), checks that failed beside a job that never got a runner still run.
func (r *checkRollup) read(retried bool) (checks []Check, failed []string, running bool) {
	checks, failed = []Check{}, []string{}
	if r == nil {
		return checks, failed, false
	}
	unstarted := false
	for _, raw := range r.Contexts.Nodes {
		check := raw.Check()
		checks = append(checks, check)
		unstarted = unstarted || check.Conclusion == "CANCELLED" && raw.Steps != nil && raw.Steps.TotalCount == 0
		switch {
		case check.Status != "COMPLETED":
			running = true
		case slices.Contains(failedOutcomes, check.Conclusion) && !slices.Contains(failed, check.Name):
			failed = append(failed, check.Name)
		}
	}
	if retried && unstarted && len(failed) > 0 {
		return checks, []string{}, true
	}
	return checks, failed, running
}

func (p PR) key() string { return fmt.Sprintf("%s#%d", p.Repo, p.Number) }

type prNode struct {
	Number            int
	Title             string
	URL               string
	State             string
	IsDraft           bool
	IsCrossRepository bool
	HeadRefName       string
	HeadRefOid        string
	MergeStateStatus  string
	AutoMergeRequest  *struct{ EnabledAt string }
	MergeQueueEntry   *struct {
		HeadCommit *struct{ StatusCheckRollup *checkRollup }
	}
	TimelineItems struct {
		Nodes []struct {
			CreatedAt    string
			Reason       string
			BeforeCommit *struct{ Oid string }
		}
	}
	Repository struct {
		NameWithOwner string
		Retry         *struct{ Oid string }
	}
	Commits struct {
		Nodes []struct {
			Commit struct{ StatusCheckRollup *checkRollup }
		}
	}
}

// repoSlug returns "owner/name" for a checkout's GitHub origin.
func repoSlug(checkout string) string {
	out, err := exec.Command("git", "-C", checkout, "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	match := githubRemote.FindStringSubmatch(strings.TrimSpace(string(out)))
	if match == nil {
		return ""
	}
	return match[1]
}

// loadCheckouts reads which checkout publishes through git-gui: the daemon syncs it after merges.
func (d *daemon) loadCheckouts() {
	d.checkouts = map[string]string{}
	cfg := config.Load()
	d.base = git.DefaultBranch(cfg.RufinRepoPath)
	if slug := repoSlug(cfg.RufinRepoPath); slug != "" {
		d.checkouts[slug] = cfg.RufinRepoPath
	}
}

func (d *daemon) watchPRs(ctx context.Context) error {
	query, adopted := searchQuery, 0
	for repo, checkout := range d.checkouts {
		owner, name, _ := strings.Cut(repo, "/")
		for _, number := range publish.Adopted(checkout) {
			query += "\n" + fmt.Sprintf(adoptedQuery, adopted, owner, name, number)
			adopted++
		}
	}
	var result map[string]json.RawMessage
	if err := d.graphql(ctx, "query {\n"+query+"\n}\n"+prFragment+"\n"+checksFragment, nil, &result); err != nil {
		return err
	}
	var mine struct{ Nodes []prNode }
	if err := json.Unmarshal(result["mine"], &mine); err != nil {
		return err
	}
	nodes := mine.Nodes
	for i := range adopted {
		var other struct{ PullRequest prNode }
		_ = json.Unmarshal(result[fmt.Sprintf("a%d", i)], &other)
		listed := slices.ContainsFunc(nodes, func(n prNode) bool { return n.URL == other.PullRequest.URL })
		if other.PullRequest.State == "OPEN" && !listed {
			nodes = append(nodes, other.PullRequest)
		}
	}
	var rollups []*checkRollup
	for _, node := range nodes {
		if node.Repository.Retry == nil {
			continue
		}
		for _, commit := range node.Commits.Nodes {
			rollups = append(rollups, commit.Commit.StatusCheckRollup)
		}
		if entry := node.MergeQueueEntry; entry != nil && entry.HeadCommit != nil {
			rollups = append(rollups, entry.HeadCommit.StatusCheckRollup)
		}
	}
	if err := d.countSteps(ctx, rollups); err != nil {
		return err
	}
	d.mu.Lock()
	previous := append(append([]PR{}, d.state.PRs...), d.state.Leaving...)
	d.mu.Unlock()

	before := map[string]string{}
	for _, pr := range previous {
		before[pr.key()] = pr.Status
	}
	open := map[string]bool{}
	prs := []PR{}
	var notices [][3]string
	for _, node := range nodes {
		if node.Number == 0 {
			continue
		}
		pr := PR{Repo: node.Repository.NameWithOwner, Number: node.Number, Title: node.Title, URL: node.URL, Branch: node.HeadRefName, Head: node.HeadRefOid,
			Failed: []string{}, Checks: []Check{}}
		// A fork's branch is not one of this repository's: it goes by the name publish gives it.
		if node.IsCrossRepository {
			pr.Branch = publish.ForkBranch(node.Number)
		}
		open[pr.key()] = true
		running := false
		for _, commit := range node.Commits.Nodes {
			pr.Checks, pr.Failed, running = commit.Commit.StatusCheckRollup.read(node.Repository.Retry != nil)
		}
		// The merge queue tests the PR on top of the base and the PRs ahead of it, and drops it when
		// that fails; it is failing until a push or a new auto-merge request puts it back. Taking it
		// out by hand (reason "manual") is no failure.
		var queueFailed []string
		if entry := node.MergeQueueEntry; entry != nil && entry.HeadCommit != nil {
			_, queueFailed, _ = entry.HeadCommit.StatusCheckRollup.read(node.Repository.Retry != nil)
		}
		for _, removed := range node.TimelineItems.Nodes {
			if node.MergeQueueEntry == nil && removed.Reason != "manual" && removed.BeforeCommit != nil && removed.BeforeCommit.Oid == node.HeadRefOid &&
				(node.AutoMergeRequest == nil || node.AutoMergeRequest.EnabledAt < removed.CreatedAt) {
				queueFailed = append(queueFailed, "removed from the merge queue: "+removed.Reason)
			}
		}
		switch {
		case node.MergeStateStatus == "DIRTY":
			pr.Status = "conflict"
		case len(pr.Failed) > 0:
			pr.Status = "failing"
		case len(queueFailed) > 0:
			pr.Status, pr.Failed = "failing", queueFailed
		case node.MergeQueueEntry != nil:
			pr.Status = "merging"
		case running:
			pr.Status = "running"
		default:
			pr.Status = "passing"
		}
		if pr.Status == "failing" || pr.Status == "conflict" {
			key := fmt.Sprintf("%s:%s:%s", pr.key(), node.HeadRefOid, pr.Status)
			detail := strings.Join(pr.Failed, ", ")
			if pr.Status == "conflict" {
				detail = "Merge conflict with its base branch"
			}
			d.mu.Lock()
			fresh := !d.notified[key]
			d.notified[key] = true
			d.mu.Unlock()
			if fresh {
				notices = append(notices, [3]string{"critical", fmt.Sprintf("#%d %s: %s", pr.Number, pr.Status, pr.Title), detail})
			}
		}
		// Checks that were running or failing have all passed.
		if was := before[pr.key()]; (was == "failing" || was == "running") && !running && slices.Contains([]string{"passing", "merging"}, pr.Status) {
			notices = append(notices, [3]string{"normal", fmt.Sprintf("#%d: checks passed", pr.Number), pr.Title})
		}
		prs = append(prs, pr)
	}
	for _, notice := range notices {
		notify(notice[0], notice[1], notice[2])
	}

	leaving := []PR{}
	merged := map[string]bool{}
	for _, gone := range previous {
		if open[gone.key()] {
			continue
		}
		state, err := d.prState(ctx, gone.Repo, gone.Number)
		switch {
		case err != nil:
			log.Printf("%s: read state: %v", gone.key(), err)
			leaving = append(leaving, gone)
		case state == "MERGED" || state == "CLOSED":
			if state == "MERGED" && !d.scheduledAfter(gone.Repo, gone.Number) {
				notify("normal", fmt.Sprintf("#%d merged", gone.Number), gone.Title)
			}
			// The branch leaves the checkout: a merged one's edits are on the base, a closed
			// one's stay there uncommitted.
			if checkout := d.checkouts[gone.Repo]; checkout != "" {
				publish.Forget(checkout, gone.Branch, gone.Number)
				merged[gone.Repo] = true
			}
		default:
			leaving = append(leaving, gone)
		}
	}

	d.mu.Lock()
	for _, repo := range d.state.SyncPending {
		merged[repo] = true
	}
	for key := range d.notified {
		if prKey, _, _ := strings.Cut(key, ":"); !open[prKey] {
			delete(d.notified, key)
		}
	}
	d.state.PRs, d.state.Leaving = prs, leaving
	d.state.Notified = sortedKeys(d.notified)
	d.mu.Unlock()

	pending := []string{}
	for repo := range merged {
		if !d.sync(repo) {
			pending = append(pending, repo)
		}
	}
	d.mu.Lock()
	d.state.SyncPending = pending
	d.mu.Unlock()
	return nil
}

// scheduledAfter reports a schedule waiting on the PR; its own notice announces the merge.
func (d *daemon) scheduledAfter(repo string, number int) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, s := range d.state.Schedules {
		if !s.done() && s.Repo == repo && s.Number == number {
			return true
		}
	}
	return false
}

func (d *daemon) prState(ctx context.Context, repo string, number int) (string, error) {
	owner, name, _ := strings.Cut(repo, "/")
	var result struct {
		Repository struct{ PullRequest struct{ State string } }
	}
	vars := map[string]any{"owner": owner, "name": name, "number": number}
	err := d.graphql(ctx, stateQuery, vars, &result)
	return result.Repository.PullRequest.State, err
}

// sync brings the shared checkout and every session workspace onto the remote base once no
// publish holds them.
func (d *daemon) sync(repo string) bool {
	checkout := d.checkouts[repo]
	synced, err := publish.Sync(checkout, d.base, false)
	if err == nil && !synced {
		return false
	}
	for _, name := range publish.Workspaces(checkout) {
		if _, werr := publish.Sync(publish.WorkspacePath(checkout, name), d.base, true); werr != nil && err == nil {
			err = fmt.Errorf("workspace %s: %w", name, werr)
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err == nil {
		delete(d.syncError, repo)
		log.Printf("%s: synced %s", repo, checkout)
		return true
	}
	message := err.Error()
	if d.syncError[repo] != message {
		d.syncError[repo] = message
		go notify("critical", repo+" not synced", message)
	}
	return false
}

func (d *daemon) graphql(ctx context.Context, query string, variables map[string]any, out any) error {
	body, _ := json.Marshal(map[string]any{"query": query, "variables": variables})
	data, err := d.request(ctx, http.MethodPost, "https://api.github.com/graphql", body)
	if err != nil {
		return err
	}
	var envelope struct {
		Data   json.RawMessage
		Errors []struct{ Message string }
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return err
	}
	if len(envelope.Errors) > 0 {
		return errors.New(envelope.Errors[0].Message)
	}
	return json.Unmarshal(envelope.Data, out)
}

// request sends an authenticated GitHub API request, fetching the gh token again after a 401.
func (d *daemon) request(ctx context.Context, method, url string, body []byte) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		if d.token == "" {
			out, err := exec.Command("gh", "auth", "token").Output()
			if err != nil {
				return nil, fmt.Errorf("gh auth token: %w", err)
			}
			d.token = strings.TrimSpace(string(out))
		}
		req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+d.token)
		req.Header.Set("Accept", "application/vnd.github.merge-info-preview+json")
		resp, err := d.client.Do(req)
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			d.token = ""
			continue
		}
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 300 {
			return nil, fmt.Errorf("%s %s: %s %s", method, url, resp.Status, bytes.TrimSpace(data))
		}
		return data, nil
	}
}

// notify sends a desktop notification; urgency is low, normal or critical.
func notify(urgency, summary, body string) {
	if err := exec.Command("notify-send", "--app-name=Git GUI", "--urgency="+urgency, summary, body).Run(); err != nil {
		log.Printf("notify-send: %v", err)
	}
}

func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
