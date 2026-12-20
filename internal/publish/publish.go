// Package publish publishes work from a jj checkout as pull requests without switching it. The
// chosen files' edits move from the working copy into the branch's own change, which stays a
// parent of the working copy until it merges; the project's generate and check commands run on
// exactly that change in a separate publish workspace.
package publish

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/screwys/git-gui/internal/git"
)

// Options is one publish. Generate, Check and FullCheck are shell commands run in the publish
// workspace; Check gets the base ref as its last argument. Generate always runs, since a stale
// generated file fails CI; Instant skips only the checks.
type Options struct {
	Base, Branch, Title string
	PR                  int      // publish onto this open PR's branch, a contributor's fork included
	Paths               []string // the uncommitted edits to commit; nothing else here is published
	Session             string   // the Claude Code session publishing: only its hunks of Paths go out
	Body                string
	BodySet             bool
	Run                 string // a command whose changes in the publish workspace are published
	Generate, Check     string
	FullCheck           string // run instead of Check with Full
	Full, Instant       bool
	AutoMerge           bool
	KeepCommits         bool // publish an own branch's commits as they are instead of folding them
	Rebase              bool // rebase an own branch onto the base branch; named paths that conflict get its own lines placed
}

// Result is what a publish made. Queued names what a queued publish waits for.
type Result struct {
	Branch   string
	Worktree string
	Number   int
	URL      string
	Queued   []string
}

// pullRefs hold the heads of PRs someone else opened that were published onto from here; jj reads
// one as the branch "N@pull". A fork's PR is the bookmark "pr/N" here.
const pullRefs = "refs/remotes/pull/"

var (
	nonSlug    = regexp.MustCompile(`[^a-z0-9]+`)
	forkBranch = regexp.MustCompile(`^pr/([1-9][0-9]*)$`)
)

// ForkBranch names the branch that stands here for a contributor's fork PR.
func ForkBranch(number int) string { return fmt.Sprintf("pr/%d", number) }

func forkNumber(branch string) int {
	match := forkBranch.FindStringSubmatch(branch)
	if match == nil {
		return 0
	}
	n, _ := strconv.Atoi(match[1])
	return n
}

// Adopted lists the PRs someone else opened that were published onto from the checkout.
func Adopted(root string) []int {
	var numbers []int
	listed, _ := gitOut(root, nil, "for-each-ref", "--format=%(refname)", pullRefs)
	for _, ref := range strings.Fields(listed) {
		if n, _ := strconv.Atoi(strings.TrimPrefix(ref, pullRefs)); n > 0 {
			numbers = append(numbers, n)
		}
	}
	return numbers
}

// pull is a PR as "gh pr view" describes it.
type pull struct {
	State, HeadRefName, BaseRefName        string
	IsCrossRepository, MaintainerCanModify bool
	HeadRepository                         struct{ Name string }
	HeadRepositoryOwner                    struct{ Login string }
	AutoMergeRequest                       *struct{}
}

// Checkout is one jj workspace of the repository: the shared checkout or a session's own.
type Checkout struct {
	Root   string // this workspace's root
	Common string // the Git directory every workspace shares: the lock and the publish workspace
	Main   string // the shared checkout's root
}

// Open finds the checkout containing dir.
func Open(dir string) (Checkout, error) {
	root, err := jjOut(dir, "workspace", "root")
	if err != nil {
		return Checkout{}, fmt.Errorf("not a jj checkout: %w", err)
	}
	common, err := gitOut(root, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	return Checkout{root, common, filepath.Dir(common)}, err
}

// Lock holds the repository's publish lock until the returned function runs. Without wait it
// reports false when another publish holds it.
func (c Checkout) Lock(wait bool) (func(), bool) {
	return lockFile(filepath.Join(c.Common, "git-gui-publish.lock"), wait,
		"Waiting for another git-gui command to finish changing this checkout...")
}

// workLock holds the publish workspace, one folder every publish builds and checks in, for as
// long as a publish uses it. The checkout itself is free meanwhile: Lock guards that.
func (c Checkout) workLock() func() {
	unlock, _ := lockFile(filepath.Join(c.Common, "git-gui-publish-workspace.lock"), true,
		"Waiting for another publish to finish its checks...")
	return unlock
}

// lockFile takes the lock at path; with wait it waits, saying why when it has to.
func lockFile(path string, wait bool, waiting string) (func(), bool) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}, false
	}
	if syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		return func() { file.Close() }, true
	}
	if !wait {
		file.Close()
		return func() {}, false
	}
	fmt.Println(waiting)
	if syscall.Flock(int(file.Fd()), syscall.LOCK_EX) != nil {
		file.Close()
		return func() {}, false
	}
	return func() { file.Close() }, true
}

// Worktree is the publish workspace's path.
func (c Checkout) Worktree() string { return filepath.Join(c.Common, "git-gui", "publish") }

// BranchFor names the topic branch from the title before its first colon.
// For example, "ui/library: ..." becomes "ui-library".
func BranchFor(title string) string {
	name, _, scoped := strings.Cut(title, ":")
	slug := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if len(slug) > 48 {
		slug = strings.TrimRight(slug[:48], "-")
	}
	if slug == "" {
		slug = "update"
	}
	if !scoped {
		return "chore/" + slug
	}
	return slug
}

// ResolveBranch is the branch a publish targets: the given one, or one named after the title.
func ResolveBranch(root string, o Options) (string, error) {
	if o.Branch != "" {
		return o.Branch, checkRefName(o.Branch)
	}
	if o.Title == "" {
		return "", errors.New("a title or --branch is needed to publish")
	}
	branch := BranchFor(o.Title)
	return branch, checkRefName(branch)
}

func checkRefName(branch string) error {
	if _, err := gitOut(".", nil, "check-ref-format", "refs/heads/"+branch); err != nil {
		return fmt.Errorf("branch name is invalid: %s", branch)
	}
	return nil
}

// Publish commits and pushes the work, opens or updates its PR and enables auto-merge.
func Publish(dir string, o Options) (Result, error) {
	c, err := Open(dir)
	if err != nil {
		return Result{}, err
	}
	// Publishes take turns in the publish workspace; the checkout is held only while this one
	// changes it, so sync, park and other sessions' work wait seconds, not its checks.
	defer c.workLock()()
	unlock, _ := c.Lock(true)
	held := true
	release := func() {
		if held {
			held = false
			unlock()
		}
	}
	defer release()
	root := c.Root
	if err := c.fetch(); err != nil {
		return Result{}, err
	}
	if err := c.sync(o.Base); err != nil {
		fmt.Println(err)
	}
	slug := git.RemoteSlug(root)
	if slug == "" {
		return Result{}, errors.New("origin is not a GitHub repository")
	}

	// A PR number, or the branch standing for a fork's PR, publishes onto that PR's branch.
	var pr pull
	fork, pushed := false, false
	head := "" // the branch's last known head on GitHub
	if o.PR == 0 {
		o.PR = forkNumber(o.Branch)
	}
	if o.Rebase && o.PR != 0 {
		return Result{}, errors.New("--rebase is for own branches, not --pr")
	}
	if o.PR != 0 {
		if err := ghJSON(root, &pr, "pr", "view", strconv.Itoa(o.PR), "--repo", slug, "--json",
			"state,headRefName,baseRefName,isCrossRepository,maintainerCanModify,headRepository,headRepositoryOwner,autoMergeRequest"); err != nil {
			return Result{}, err
		}
		if pr.State != "OPEN" {
			return Result{}, fmt.Errorf("#%d is not open", o.PR)
		}
		o.Base, o.Branch = pr.BaseRefName, pr.HeadRefName
		if pr.IsCrossRepository {
			if !pr.MaintainerCanModify {
				return Result{}, fmt.Errorf("#%d does not allow edits by maintainers", o.PR)
			}
			o.Branch = ForkBranch(o.PR)
			// The ref the head is fetched into marks an adopted PR, which only a push makes it.
			ref := pullRefs + strconv.Itoa(o.PR)
			if !hasRef(root, ref) {
				defer func() {
					if !pushed {
						_ = gitRun(root, nil, "update-ref", "-d", ref)
					}
				}()
			}
			if err := gitRun(root, nil, "fetch", "-q", "origin", fmt.Sprintf("+refs/pull/%d/head:%s", o.PR, ref)); err != nil {
				return Result{}, err
			}
			head = remote(strconv.Itoa(o.PR), "pull")
			fork = true
		}
	}
	trunk := trunkOf(o.Base)

	branch, err := ResolveBranch(root, o)
	if err != nil {
		return Result{}, err
	}
	fmt.Println("Publishing branch:", branch)
	if head == "" && exists(root, remote(branch, "origin")) {
		head = remote(branch, "origin")
		if !exists(root, bookmark(branch)) {
			if err := jjRun(root, "bookmark", "track", branch, "--remote", "origin"); err != nil {
				return Result{}, err
			}
		}
	}
	// A bookmark is this branch only when a publish recorded it; another one of the same name, such
	// as an old local branch, is replaced.
	local := exists(root, bookmark(branch)) && (hasRef(root, publishedRefs+branch) || head != "")
	// The checkout holds someone else's PR as it should merge: its files go out as they are here.
	if o.PR != 0 && head != "" && o.Title != "" {
		// From the fork point, as GitHub shows it: a PR that merged the base has commits jj cannot
		// diff as one revset.
		out, err := jjOut(root, "diff", "--name-only", "--from", fmt.Sprintf("fork_point(%s | %s)", head, trunk), "--to", head)
		if err != nil {
			return Result{}, err
		}
		for _, f := range strings.Fields(out) {
			if !slices.Contains(o.Paths, f) {
				o.Paths = append(o.Paths, f)
			}
		}
	}

	// The PR title is the first title given; it survives failed pushes in branch config.
	prTitle, _ := gitOut(root, nil, "config", "--local", "--get", "branch."+branch+".rufin-pr-title")
	if prTitle == "" {
		prTitle, _ = ghOut(root, "pr", "list", "--repo", slug, "--head", branch, "--state", "open", "--json", "title", "--jq", ".[0].title // empty")
	}
	if prTitle == "" {
		prTitle = o.Title
	}
	if prTitle == "" && local {
		prTitle, _ = jjOut(root, "log", "--no-graph", "-r", "roots(::"+bookmark(branch)+" ~ ::"+trunk+")", "-T", `description.first_line() ++ "\n"`)
		prTitle, _, _ = strings.Cut(prTitle, "\n")
	}
	if o.PR == 0 {
		_ = gitRun(root, nil, "config", "--local", "branch."+branch+".rufin-pr-title", prTitle)
	}
	if o.BodySet {
		_ = gitRun(root, nil, "config", "--local", "branch."+branch+".rufin-pr-body", o.Body)
	} else if body, err := gitOut(root, nil, "config", "--local", "--get", "branch."+branch+".rufin-pr-body"); err == nil {
		o.Body, o.BodySet = body, true
	}

	// The paths as the branch gets them: their base plus the session's own hunks.
	var picks []picked
	if len(o.Paths) > 0 {
		if picks, err = c.pick(o.Session, o.Paths, o.PR != 0); err != nil {
			return Result{}, err
		}
	}

	// The change to publish: a new one holding the paths' edits, or the branch as it stands.
	base, err := c.base()
	if err != nil {
		return Result{}, err
	}
	var change string
	created := len(o.Paths) > 0 || o.Run != ""
	switch {
	case created:
		if o.Title == "" {
			return Result{}, errors.New("a title is needed to commit the requested changes")
		}
		parents := []string{base}
		switch {
		case o.PR != 0:
			parents = []string{head}
			// A publish that stopped before its push goes on from the commit it left on the branch,
			// which is already a parent of the working copy; a new one beside it would be another.
			if local && exists(root, fmt.Sprintf("%s & %s::", bookmark(branch), head)) {
				parents = []string{bookmark(branch)}
			}
			if !exists(root, trunk+" & ::"+parents[0]) {
				parents = append(parents, trunk)
			}
		case local:
			parents = []string{bookmark(branch)}
		case head != "":
			parents = []string{head}
		}
		// Paths whose edits build on another of this checkout's changes go on top of it: an open
		// one, or a merged one an unsynced checkout still holds.
		if o.PR == 0 && len(o.Paths) > 0 {
			below, err := ids(root, fmt.Sprintf("heads(((%s..@) ~ @ ~ ::(%s)) & files(%s))", base,
				strings.Join(parents, " | "), strings.Join(fileset(o.Paths), " | ")))
			if err != nil {
				return Result{}, err
			}
			if len(below) > 0 && parents[0] == base {
				parents = below
			} else {
				parents = append(parents, below...)
			}
		}
		if change, err = newChange(root, o.Title, parents...); err != nil {
			return Result{}, err
		}
	case local:
		change, err = jjOut(root, "log", "--no-graph", "-r", bookmark(branch), "-T", "change_id")
	case head != "" && o.PR != 0:
		// Someone else's PR as it is: merge the base into it when it lacks the base's commits.
		change = head
		if !exists(root, trunk+" & ::"+head) {
			change, err = newChange(root, fmt.Sprintf("Merge branch '%s' into %s", o.Base, pr.HeadRefName), head, trunk)
			if err == nil && exists(root, change+" & conflicts()") {
				_ = jjRun(root, "abandon", change)
				return Result{}, fmt.Errorf("could not merge origin/%s into %s; merge it by hand and publish again", o.Base, branch)
			}
		}
	default:
		return Result{}, fmt.Errorf("branch %s does not exist; give paths to create it", branch)
	}
	if err != nil {
		return Result{}, err
	}

	// The picked edits move into the change, which becomes a parent of the working copy, so the
	// files here stay as they are and other sessions' hunks stay uncommitted in them.
	before, _ := commitID(root, "@")
	inCheckout := false
	if created && len(o.Paths) > 0 {
		var tool []string
		var moved []string
		cleanup := func() {}
		if len(picks) > 0 {
			if tool, cleanup, err = c.stage(picks); err != nil {
				_ = jjRun(root, "abandon", change)
				return Result{}, err
			}
			for _, p := range picks {
				moved = append(moved, p.path)
			}
		}
		if o.PR != 0 {
			// Someone else's PR goes out with its files as they are here, less other sessions' hunks.
			if err = jjRun(root, append(append([]string{"restore", "--from", "@", "--into", change}, tool...), fileset(o.Paths)...)...); err != nil {
				cleanup()
				_ = jjRun(root, "abandon", change)
				return Result{}, err
			}
			err = c.addParent(change)
		} else if err = c.addParent(change); err == nil && len(moved) > 0 {
			_, err = jjOut(root, append(append([]string{"squash", "--from", "@", "--into", change}, tool...), fileset(moved)...)...)
		}
		cleanup()
		if err == nil && exists(root, change+" & conflicts()") {
			err = fmt.Errorf("the requested paths do not apply onto %s; sync them and retry", branch)
		}
		if err != nil {
			_, _ = jjOut(root, "abandon", "--restore-descendants", change)
		}
		if err != nil {
			return Result{}, err
		}
		if len(moved) > 0 {
			_ = c.published(branch, o.Session)
		}
		inCheckout = true
		if exists(root, change+" & empty()") && o.Run == "" {
			_ = jjRun(root, "abandon", change)
			if !local {
				return Result{}, errors.New("no changes found for the requested paths")
			}
			// A publish that stopped after moving these edits: the branch already holds them.
			created = false
			if change, err = jjOut(root, "log", "--no-graph", "-r", bookmark(branch), "-T", "change_id"); err != nil {
				return Result{}, err
			}
		}
	}
	if !created {
		inCheckout = exists(root, change+" & ::@")
	}
	// The branch names the change from here on, so a publish that stops is resumed by running it
	// again.
	if err := jjRun(root, "bookmark", "set", branch, "-r", change, "--allow-backwards"); err != nil {
		return Result{}, err
	}
	// The merge queue lands a PR as a merge commit over the branch's commits, so an own branch goes
	// out as one commit and every publish amends it.
	folds := o.PR == 0 && !o.KeepCommits
	if folds {
		if change, err = fold(root, branch, trunk); err != nil {
			return Result{}, err
		}
	}
	if o.Rebase && !exists(root, trunk+" & ::"+change) {
		if err := c.rebaseOnto(branch, change, o.Base, trunk, o.Paths); err != nil {
			return Result{}, err
		}
		if inCheckout {
			c.keepEdits(before)
		}
		if err := c.sync(o.Base); err != nil {
			fmt.Println(err)
		}
	}
	c.record(branch)
	work, err := c.enterPublish(change)
	if err != nil {
		return Result{}, err
	}
	if o.Run != "" {
		if err := shell(work, nil, o.Run); err != nil {
			return Result{}, err
		}
	}
	if o.Generate != "" {
		if err := shell(work, nil, o.Generate); err != nil {
			return Result{}, err
		}
	}
	// What the commands changed joins the change; someone else's PR gets a commit of its own.
	if _, err := jjOut(work, "util", "snapshot"); err != nil {
		return Result{}, err
	}
	if !exists(work, "@ & empty()") {
		if created || folds {
			if err = jjRun(root, "squash", "--from", "publish@", "--into", change); err == nil {
				_, err = c.enterPublish(change)
			}
		} else if err = jjRun(work, "describe", "-m", "generated: refresh formatting and generated files"); err == nil {
			// The publish workspace moves off the new commit before the checkout builds on it.
			if change, err = jjOut(work, "log", "--no-graph", "-r", "@", "-T", "change_id"); err == nil {
				if _, err = c.enterPublish(change); err == nil && inCheckout {
					err = c.addParent(change)
				}
			}
		}
		if err != nil {
			return Result{}, err
		}
		if inCheckout {
			c.keepEdits(before)
		}
	}
	if !exists(root, fmt.Sprintf("::%s ~ ::%s", change, trunk)) {
		return Result{}, fmt.Errorf("no commits to publish on %s", branch)
	}
	if err := jjRun(root, "bookmark", "set", branch, "-r", change, "--allow-backwards"); err != nil {
		return Result{}, err
	}
	c.record(branch)
	result := Result{Branch: branch, Worktree: work}
	// From here on the publish builds, checks and pushes; it changes nothing of the checkout.
	release()

	// Work on top of other open branches waits for them to merge; the checks run now.
	if behind := below(root, branch, trunk); len(behind) > 0 {
		checkBase := "origin/" + o.Base
		if heads, _ := commitID(root, fmt.Sprintf("heads(::%s & bookmarks() ~ %s)", change, change)); !strings.Contains(heads, "\n") && heads != "" {
			checkBase = heads
		}
		if err := runChecks(work, checkBase, o); err != nil {
			return result, err
		}
		return queued(branch, behind), nil
	}

	// Commits only GitHub has are someone else's, unless jj here rewrote or abandoned them, as sync
	// does to a branch built on one that merged, or they are the base's, as GitHub's Update branch
	// merges them in.
	if head != "" && exists(root, fmt.Sprintf("(::%s ~ ::%s ~ ::%s) & ::visible_heads()", head, change, trunk)) {
		return result, fmt.Errorf("%s has commits this branch lacks; merge them and publish again", branch)
	}
	if err := runChecks(work, "origin/"+o.Base, o); err != nil {
		return result, err
	}
	if !fork {
		err = jjRun(root, "git", "push", "--remote", "origin", "-b", "exact:"+branch)
	} else {
		// The fork is reached the way origin is, under its own owner and name.
		// The branch's new commits are signed, not the base's that a merge with it brings in.
		if err = jjRun(root, "sign", "-r", fmt.Sprintf("::%s ~ ::%s ~ ::%s", change, head, trunk)); err == nil {
			var sha string
			sha, err = commitID(root, change)
			url, _ := gitOut(root, nil, "remote", "get-url", "--push", "origin")
			url = strings.Replace(url, slug, pr.HeadRepositoryOwner.Login+"/"+pr.HeadRepository.Name, 1)
			if err == nil {
				err = gitRun(root, nil, "push", "--no-verify", url, sha+":refs/heads/"+pr.HeadRefName)
			}
		}
	}
	if err != nil {
		return result, err
	}
	// The push signed the commits here; a crash before they reach the disk breaks the checkout.
	flush()
	pushed = true
	c.record(branch)
	if o.PR != 0 {
		sha, _ := commitID(root, change)
		_ = gitRun(root, nil, "update-ref", pullRefs+strconv.Itoa(o.PR), sha)
	}

	number, opened := o.PR, false
	if number == 0 {
		number = openPR(root, slug, branch)
	}
	if number == 0 {
		// gh prints the new PR's URL; GitHub's PR list may not show the PR yet.
		url, err := ghOut(root, "pr", "create", "--repo", slug, "--base", o.Base, "--head", branch, "--title", prTitle, "--body", o.Body)
		if err != nil {
			return result, fmt.Errorf("gh pr create: %w", err)
		}
		fmt.Println(url)
		number, _ = strconv.Atoi(filepath.Base(url))
		opened = true
	} else if o.BodySet && o.PR == 0 {
		_ = ghRun(root, "pr", "edit", strconv.Itoa(number), "--repo", slug, "--body", o.Body)
	}
	if number == 0 {
		return result, fmt.Errorf("could not find the PR for %s", branch)
	}
	_ = gitRun(root, nil, "config", "--local", "--unset-all", "branch."+branch+".rufin-pr-title")
	_ = gitRun(root, nil, "config", "--local", "--unset-all", "branch."+branch+".rufin-pr-body")
	result.Number = number
	result.URL, _ = ghOut(root, "pr", "view", strconv.Itoa(number), "--repo", slug, "--json", "url", "--jq", ".url")
	// The base's merge queue takes the PR once its checks pass; the queue decides how it merges.
	if o.AutoMerge && (o.PR == 0 || pr.AutoMergeRequest == nil) {
		if err := ghRun(root, "pr", "merge", strconv.Itoa(number), "--repo", slug, "--auto"); err != nil {
			fmt.Println("Auto-merge not enabled:", err)
		}
	}
	// git-gui-daemon notifies about the PR's checks, conflicts and merge, so GitHub's own
	// notifications to its author are dropped; a mention still notifies. Enabling auto-merge
	// subscribes, so this comes after it.
	if opened {
		if err := unsubscribe(root, slug, number); err != nil {
			fmt.Println("Still subscribed to the PR:", err)
		}
	}
	fmt.Printf("Published PR #%d: %s\n", number, result.URL)
	return result, nil
}

// unsubscribe stops GitHub's notifications about the PR for the user.
func unsubscribe(root, slug string, number int) error {
	id, err := ghOut(root, "pr", "view", strconv.Itoa(number), "--repo", slug, "--json", "id", "--jq", ".id")
	if err != nil {
		return err
	}
	return ghRun(root, "api", "graphql", "--silent", "-f", "id="+strings.TrimSpace(id), "-f",
		"query=mutation($id: ID!) { updateSubscription(input: {subscribableId: $id, state: UNSUBSCRIBED}) { clientMutationId } }")
}

// fold squashes the branch's own commits into its first one, which keeps its description (the PR
// title and any trailers), and returns the branch's change. A branch whose own commits have
// several roots stays as it is.
func fold(root, branch, trunk string) (string, error) {
	commits := own(branch, below(root, branch, trunk), trunk)
	first, err := jjOut(root, "log", "--no-graph", "-r", "roots("+commits+")", "-T", `change_id ++ "\n"`)
	if err != nil {
		return "", err
	}
	if first = strings.TrimSpace(first); first != "" && !strings.Contains(first, "\n") {
		rest := fmt.Sprintf("(%s) ~ %s", commits, first)
		if exists(root, rest) {
			if _, err := jjOut(root, "squash", "--from", rest, "--into", first, "-u"); err != nil {
				return "", err
			}
			if err := jjRun(root, "bookmark", "set", branch, "-r", first, "--allow-backwards"); err != nil {
				return "", err
			}
		}
	}
	return jjOut(root, "log", "--no-graph", "-r", bookmark(branch), "-T", "change_id")
}

// rebaseOnto moves an own branch onto trunk. A path named for this publish that conflicts gets the
// branch's own hunks put on the base's version of it (place); a hunk that cannot be placed, or a
// conflict in any other path, reverts the rebase.
func (c Checkout) rebaseOnto(branch, change, base, trunk string, paths []string) error {
	root := c.Root
	if behind := below(root, branch, trunk); len(behind) > 0 {
		return fmt.Errorf("cannot rebase %s onto origin/%s while it builds on %s", branch, base, strings.Join(behind, ", "))
	}
	preRebase, err := commitID(root, change)
	if err != nil {
		return err
	}
	forkPoint, err := commitID(root, fmt.Sprintf("fork_point(%s | %s)", preRebase, trunk))
	if err != nil {
		return err
	}
	commits := own(branch, nil, trunk)
	roots, err := ids(root, "roots("+commits+")")
	if err != nil {
		return err
	}
	if len(roots) == 0 {
		return nil
	}
	allowed := make(map[string]bool, len(paths))
	for _, p := range paths {
		allowed[filepath.ToSlash(filepath.Clean(p))] = true
	}
	if _, err := jjOut(root, "util", "snapshot"); err != nil {
		return err
	}
	start, err := jjOut(root, "op", "log", "--no-graph", "--limit", "1", "-T", "id")
	if err != nil {
		return err
	}
	tag := fmt.Sprintf("git-gui-rebase-%d-%d", os.Getpid(), time.Now().UnixNano())
	args := []string{"rebase"}
	for _, r := range roots {
		args = append(args, "-s", r)
	}
	args = append(args, "-o", trunk)
	err = c.mutate(tag, args...)
	if err == nil && exists(root, change+" & conflicts()") {
		var placed []picked
		var take, unresolved, unplaced []string
		for _, p := range conflictPaths(root, change) {
			if !allowed[p] {
				unresolved = append(unresolved, p)
				continue
			}
			got, refused, perr := place(root, forkPoint, preRebase, trunk, p)
			if err = perr; err != nil {
				break
			}
			placed, take, unplaced = append(placed, got), append(take, p), append(unplaced, refused...)
		}
		switch {
		case err != nil:
		case len(unresolved) > 0:
			err = fmt.Errorf("cannot rebase %s onto origin/%s; conflicts in %s (name them to put this branch's hunks on the base's version)",
				branch, base, strings.Join(unresolved, ", "))
		case len(unplaced) > 0:
			err = fmt.Errorf("cannot rebase %s onto origin/%s; the base also changed the lines these hunks of the branch change:\n  %s\n"+
				"Edit them here to keep origin/%s's version of those lines with yours, and publish them again with --rebase",
				branch, base, strings.Join(unplaced, "\n  "), base)
		case len(take) > 0:
			tool, cleanup, serr := c.stage(placed)
			if err = serr; err == nil {
				err = c.mutate(tag, append(append([]string{"restore", "--from", preRebase, "--into", change}, tool...), fileset(take)...)...)
				cleanup()
			}
		}
	}
	if err == nil {
		if conflicted, _ := ids(root, fmt.Sprintf("((%s) | (%s:: ~ @)) & conflicts()", commits, change)); len(conflicted) > 0 {
			err = fmt.Errorf("cannot rebase %s onto origin/%s; conflicts in %s",
				branch, base, strings.Join(conflictPaths(root, conflicted[len(conflicted)-1]), ", "))
		}
	}
	if err != nil {
		c.revert(start, tag)
		return err
	}
	return nil
}

// place builds a path as the base has it at trunk with the branch's own hunks, from its fork
// point to head, on top: each goes where the lines it replaces stand in the base's version, so the
// base's changes next to it stay. Where the base changed lines a hunk changes, or added lines in
// the same gap, the branch's version of those lines is taken only when it holds all of the base's
// version, in order, and none of the lines the base took out, as a branch resolved by hand does;
// otherwise the hunk is refused, named by its lines in head.
func place(root, forkPoint, head, trunk, path string) (picked, []string, error) {
	p := picked{path: path, exists: true}
	own, err := diffOf(root, head, "--from", forkPoint, "--to", head, fileset([]string{path})[0])
	if err != nil {
		return p, nil, err
	}
	theirs, err := diffOf(root, trunk, "--from", forkPoint, "--to", trunk, fileset([]string{path})[0])
	if err != nil {
		return p, nil, err
	}
	whole := func(d []fileDiff) bool { return len(d) == 1 && (d[0].Binary || d[0].Added || d[0].Deleted) }
	if len(own) != 1 || len(theirs) != 1 || whole(own) || whole(theirs) {
		return p, []string{path + " (added, deleted or binary on one side)"}, nil
	}
	var lines [3][]string // the fork point's, the branch's and the base's
	for i, commit := range []string{forkPoint, head, trunk} {
		content, err := fileAt(root, commit, path)
		if err != nil {
			return p, nil, err
		}
		lines[i] = splitLines(content)
	}
	forkLines, headLines, baseLines := lines[0], lines[1], lines[2]
	if exec, _ := jjOut(root, "--ignore-working-copy", "file", "list", "-r", head, "-T", "executable", fileset([]string{path})[0]); exec == "true" {
		p.mode = 0o755
	}
	hunks := own[0].Hunks
	var out, refused []string
	at := 0 // the next line of the base's version to copy
	for i, h := range hunks {
		// The fork point's lines the hunk and the base's hunks it overlaps change.
		region := hunk{OldStart: h.OldStart, OldLen: h.OldLen}
		shift, grow, overlaps := 0, 0, false
		for _, b := range theirs[0].Hunks {
			switch {
			case precedes(b, h):
				shift += b.NewLen - b.OldLen
			case precedes(h, b):
			default:
				end := max(region.OldStart+region.OldLen, b.OldStart+b.OldLen)
				region.OldStart = min(region.OldStart, b.OldStart)
				region.OldLen = end - region.OldStart
				grow += b.NewLen - b.OldLen
				overlaps = true
			}
		}
		start, span := region.OldStart+shift, region.OldLen+grow // in the base's version
		from := h.NewStart - (h.OldStart - region.OldStart)      // in the branch's
		mine := headLines[from : from+region.OldLen+h.NewLen-h.OldLen]
		if overlaps && (i > 0 && !precedes(hunks[i-1], region) || i+1 < len(hunks) && !precedes(region, hunks[i+1]) ||
			!holds(mine, baseLines[start:start+span], forkLines[region.OldStart:region.OldStart+region.OldLen])) {
			refused = append(refused, h.name(path))
			continue
		}
		out = append(append(out, baseLines[at:start]...), mine...)
		at = start + span
	}
	p.content = []byte(strings.Join(append(out, baseLines[at:]...), ""))
	return p, refused, nil
}

// precedes reports whether a's lines of the fork point come before b's. Lines added in one gap are
// in no order.
func precedes(a, b hunk) bool {
	return a.OldStart+a.OldLen <= b.OldStart && (a.OldLen > 0 || b.OldLen > 0 || a.OldStart < b.OldStart)
}

// holds reports whether the branch's lines keep the base's, in order, and none of the fork point's
// lines the base took out.
func holds(mine, theirs, fork []string) bool {
	kept := map[string]bool{}
	for _, line := range theirs {
		kept[line] = true
	}
	matched := 0
	for _, line := range mine {
		if matched < len(theirs) && line == theirs[matched] {
			matched++
		} else if !kept[line] && slices.Contains(fork, line) {
			return false
		}
	}
	return matched == len(theirs)
}

func queued(branch string, behind []string) Result {
	fmt.Printf("Queued %s behind %s: git-gui-daemon publishes it once they merge.\n", branch, strings.Join(behind, ", "))
	return Result{Branch: branch, Queued: behind}
}

// fetch brings the remote branches up to date. A branch deleted on GitHub, as a merge deletes its
// head, loses its bookmark here too.
func (c Checkout) fetch() error {
	_, err := jjOut(c.Root, "git", "fetch", "--remote", "origin")
	return err
}

// base is the base commit the working copy stands on: its first parent.
func (c Checkout) base() (string, error) {
	parents, err := jjOut(c.Root, "log", "--no-graph", "-r", "@", "-T", `parents.map(|p| p.change_id()).join(" ")`)
	if err != nil {
		return "", err
	}
	first, _, _ := strings.Cut(parents, " ")
	return first, nil
}

// addParent makes change a parent of the working copy, after its base and in place of any parent
// it builds on. An empty change, or one holding the working copy's files as they are, leaves the
// files here alone.
func (c Checkout) addParent(change string) error {
	base, err := c.base()
	if err != nil {
		return err
	}
	others, err := ids(c.Root, fmt.Sprintf("heads((parents(@) ~ %s) | %s)", base, change))
	if err != nil {
		return err
	}
	args := []string{"rebase", "-r", "@", "-o", base}
	for _, other := range others {
		args = append(args, "-o", other)
	}
	_, err = jjOut(c.Root, args...)
	return err
}

// keepEdits gives back the working copy's own version of every file that formatting or
// generation changed underneath an edit made here: that edit stays, and the next publish of the
// file carries it.
func (c Checkout) keepEdits(before string) {
	if !exists(c.Root, "@ & conflicts()") {
		return
	}
	if paths := conflictPaths(c.Root, "@"); len(paths) > 0 {
		_ = jjRun(c.Root, append([]string{"restore", "--from", before, "--into", "@"}, fileset(paths)...)...)
	}
}

// enterPublish puts the publish workspace on an empty change on top of change.
func (c Checkout) enterPublish(change string) (string, error) {
	path := c.Worktree()
	if _, err := os.Stat(filepath.Join(path, ".jj")); err != nil {
		return path, AddWorkspace(c.Main, "publish", path, change, false)
	}
	// Rewriting the change from the checkout leaves this workspace stale; it holds no edits.
	_, _ = jjOut(path, "workspace", "update-stale")
	return path, jjRun(path, "new", change)
}

// record keeps the branch's head for sync: once the branch's bookmark is gone, sync takes its
// commits out of the checkout.
func (c Checkout) record(branch string) {
	if sha, err := commitID(c.Root, bookmark(branch)); err == nil {
		_ = gitRun(c.Root, nil, "update-ref", publishedRefs+branch, sha)
	}
}

// names lists the local bookmarks on a revset's commits.
func names(dir, revset string) ([]string, error) {
	out, err := jjOut(dir, "log", "--no-graph", "-r", revset, "-T", `local_bookmarks.map(|b| b.name()).join("\n") ++ "\n"`)
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}

// runChecks runs the check command on the commits since base, or with Full the full check command.
func runChecks(work, base string, o Options) error {
	command := o.Check
	if o.Full {
		command = o.FullCheck
	}
	if o.Instant || command == "" {
		return nil
	}
	if !o.Full {
		command += ` "$0"`
	}
	if err := Capped(exec.Command("sh", "-c", command, base), work, nil).Run(); err != nil {
		return fmt.Errorf("checks failed: %w", err)
	}
	return nil
}

func openPR(root, slug, branch string) int {
	out, _ := ghOut(root, "pr", "list", "--repo", slug, "--head", branch, "--state", "open", "--json", "number", "--jq", ".[0].number // empty")
	n, _ := strconv.Atoi(out)
	return n
}

// Capped runs cmd in dir inside a user scope with memory and CPU limits, so heavy checks slow
// down instead of freezing the desktop.
func Capped(cmd *exec.Cmd, dir string, env []string) *exec.Cmd {
	if path, err := exec.LookPath("systemd-run"); err == nil {
		args := append([]string{"--user", "--scope", "--quiet", "-p", "MemoryHigh=12G", "-p", "MemoryMax=16G",
			"-p", "MemorySwapMax=0", "-p", "CPUWeight=10", "-p", "IOWeight=10", "--"}, cmd.Args...)
		cmd = exec.Command(path, args...)
	}
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), env...)
	return cmd
}

func shell(dir string, env []string, command string) error {
	cmd := exec.Command("sh", "-c", command)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), env...)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", command, err)
	}
	return nil
}

func hasRef(root, ref string) bool {
	_, err := gitOut(root, nil, "rev-parse", "-q", "--verify", ref)
	return err == nil
}

func gitOut(dir string, env []string, args ...string) (string, error) {
	out, err := gitCmd(dir, env, args...).Output()
	return strings.TrimSuffix(string(out), "\n"), err
}

func gitRun(dir string, env []string, args ...string) error {
	cmd := gitCmd(dir, env, args...)
	cmd.Stdout = os.Stdout
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

func gitCmd(dir string, env []string, args ...string) *exec.Cmd {
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Stderr = dir, os.Stderr
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	return cmd
}

func ghOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("gh", args...)
	cmd.Dir, cmd.Stderr = dir, os.Stderr
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func ghJSON(dir string, out any, args ...string) error {
	text, err := ghOut(dir, args...)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(text), out)
}

func ghRun(dir string, args ...string) error {
	cmd := exec.Command("gh", args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("gh %s: %w", strings.Join(args[:min(2, len(args))], " "), err)
	}
	return nil
}
