package tasks

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/screwys/git-gui/internal/client"
	"github.com/screwys/git-gui/internal/config"
	"github.com/screwys/git-gui/internal/daemon"
	"github.com/screwys/git-gui/internal/git"
	"github.com/screwys/git-gui/internal/publish"
)

const publishUsage = `Usage: git-gui publish [OPTIONS] [TITLE [PATH...]]

Publishes work in this jj checkout as a pull request without switching it. The publishing
session's hunks of PATHs move into a new commit with TITLE on the topic branch; other sessions'
hunks and edits not named stay out, uncommitted. The branch stays a parent of the working copy
until it merges, so the files here stay as they are. The first TITLE names the PR, later ones only
their commits. Without PATH the branch's existing commits are published. Later paths for an open
PR go out as their new edits, the same way.

The session is $CLAUDE_CODE_SESSION_ID, which Claude Code sets for its commands, or --session.
"git-gui record", run by Claude Code's hooks around Edit, Write, NotebookEdit and Bash, notes who
wrote each line. A hunk this session wrote beside another session's edit gives only this
session's lines, and keeps the base's lines the other took out. A path is refused, with its hunks
named, when one of them is unowned (written while no session's tool call ran, such as by a
background command or by hand) or ambiguous (written while tool calls of several sessions ran),
or when the record cannot tell whose the lines a shared hunk takes out are; "git-gui claim
PATH[:LINES]" takes unowned and ambiguous hunks, and "git-gui claim --all PATH[:LINES]" shared
ones and other sessions' too. The window publishes the session picked in it.
Without a session, PATHs go out whole.

--pr publishes onto an open PR someone else opened, a fork's included when it allows edits by
maintainers. The checkout must already hold that PR's changes ("gh pr diff NUMBER | git apply"):
every file the PR changes goes out as it is here, less other sessions' hunks, besides PATHs, so
a file put back to the base leaves the PR. The PR keeps its title and its commits; TITLE names the
new commit. Without TITLE the PR is merged with the base, checked and set
to auto-merge as it is. A fork's PR is the branch "pr/NUMBER" here, which --branch also takes; "git-gui wait-pr
NUMBER" follows it like one of your own.

Paths whose edits build on edits another open branch of this checkout made in the same files are
queued instead: their commit goes on top of that branch, the checks run now, and git-gui-daemon
publishes the branch once the branches below merge. Follow a queued branch with "git-gui wait-pr
BRANCH".

The base's merge queue lands a PR as a merge commit over its branch, so a branch of your own goes
out as one commit: every publish to it folds its commits into the first, which keeps its
description, and force-pushes it. --keep-commits publishes a branch's commits as they are, for a long branch of
finished commits.

The project's generate command runs before committing and its check command before pushing, both
in the publish workspace on exactly the published commits.

Options, anywhere on the line ("--" ends them):
  --base BRANCH     Base branch (default: the repository's default branch)
  --branch BRANCH   Topic branch (default: named after TITLE)
  --pr NUMBER       Publish onto this open PR's branch instead of a topic branch of your own
  --body TEXT       PR body
  --body-file PATH  PR body read from PATH
  --run COMMAND     Run COMMAND in the publish workspace and publish what it changes
  --full            Run the full check command instead of the check command
  --instant         No local checks (formatting and generated files are still refreshed)
  --no-auto-merge   Leave auto-merge off
  --keep-commits    Publish the branch's commits as they are instead of folding them into one
  --rebase          Rebase an own branch onto the base branch. A named path that conflicts
                    gets the branch's own lines on the base's version; it is refused where the
                    base changed the same lines
  --session ID      The Claude Code session publishing (default: $CLAUDE_CODE_SESSION_ID)
  --print-branch    Print the branch it would publish and stop
`

// Publish is "git-gui publish": one publish of the checkout in the current directory.
func Publish(args []string) int {
	cfg := config.Load()
	o := publish.Options{Base: git.DefaultBranch("."), AutoMerge: true, Generate: cfg.PublishGenerate, Check: cfg.PublishCheck, FullCheck: cfg.PublishFullCheck,
		Session: os.Getenv(publish.SessionEnv)}
	printBranch := false
	// Options may come before, between or after TITLE and the paths; "--" ends them.
	var positional []string
	for len(args) > 0 {
		flag := args[0]
		args = args[1:]
		if flag == "--" {
			positional = append(positional, args...)
			break
		}
		if !strings.HasPrefix(flag, "-") || flag == "-" {
			positional = append(positional, flag)
			continue
		}
		value := func() string {
			if len(args) == 0 {
				fmt.Println(flag, "needs a value")
				os.Exit(2)
			}
			v := args[0]
			args = args[1:]
			return v
		}
		switch flag {
		case "--base":
			o.Base = value()
		case "--branch":
			o.Branch = value()
		case "--pr":
			number, err := strconv.Atoi(strings.TrimPrefix(value(), "#"))
			if err != nil || number <= 0 {
				fmt.Println("--pr needs a PR number")
				return 2
			}
			o.PR = number
		case "--body":
			o.Body, o.BodySet = value(), true
		case "--body-file":
			data, err := os.ReadFile(value())
			if err != nil {
				fmt.Println(err)
				return 2
			}
			o.Body, o.BodySet = string(data), true
		case "--run":
			o.Run = value()
		case "--full":
			o.Full = true
		case "--instant":
			o.Instant = true
		case "--no-auto-merge":
			o.AutoMerge = false
		case "--keep-commits":
			o.KeepCommits = true
		case "--rebase":
			o.Rebase = true
		case "--session":
			o.Session = value()
		case "--print-branch":
			printBranch = true
		case "-h", "--help":
			fmt.Print(publishUsage)
			return 0
		default:
			fmt.Println("unknown option:", flag)
			fmt.Print(publishUsage)
			return 2
		}
	}
	if o.Full && o.Instant {
		fmt.Println("choose either --full or --instant")
		return 2
	}
	if len(positional) > 0 {
		o.Title, positional = positional[0], positional[1:]
	}
	if len(positional) > 0 {
		o.Paths = positional
	}
	if printBranch {
		if o.PR != 0 {
			fmt.Fprintln(os.Stderr, "--print-branch names topic branches, not a PR's")
			return 2
		}
		c, err := publish.Open(".")
		if err == nil {
			var branch string
			if branch, err = publish.ResolveBranch(c.Root, o); err == nil {
				fmt.Println(branch)
				return 0
			}
		}
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	result, err := publish.Publish(".", o)
	if err != nil {
		fmt.Println("Publish stopped:", err)
		return 1
	}
	if len(result.Queued) > 0 {
		return enqueue(o, result.Branch)
	}
	return 0
}

// enqueue asks git-gui-daemon to publish the queued branch once what it waits for merged.
func enqueue(o publish.Options, branch string) int {
	c, err := publish.Open(".")
	self, _ := os.Executable()
	command := []string{self, "publish", "--base", o.Base, "--branch", branch}
	if o.Instant {
		command = append(command, "--instant")
	}
	if !o.AutoMerge {
		command = append(command, "--no-auto-merge")
	}
	if o.KeepCommits {
		command = append(command, "--keep-commits")
	}
	if err == nil {
		_, err = client.Request(daemon.Request{Op: "schedule", Schedule: &daemon.Schedule{
			Branch: branch, Job: client.Job(c.Root, "publish", command, nil)}})
	}
	if err != nil {
		fmt.Printf("Queued, but git-gui-daemon did not take it (%v); run git-gui publish --branch %s once it runs.\n", err, branch)
		return 1
	}
	fmt.Println("Follow it with: git-gui wait-pr", branch)
	return 0
}

// Sync is "git-gui sync": bring the checkout onto the remote base branch, carrying its edits.
func Sync([]string) int {
	base := git.DefaultBranch(".")
	if _, err := publish.Sync(".", base, true); err != nil {
		fmt.Println(err)
		return 1
	}
	fmt.Println("Synced onto origin/" + base + ".")
	return 0
}

const parkUsage = `Usage: git-gui park [--session ID] NAME [PATH...]

Takes this Claude Code session's uncommitted hunks of the paths, or all of them without PATH, out
of this checkout and keeps them as NAME until "git-gui unpark NAME" puts them back as the
session's again. Other sessions' hunks stay; a path is refused as by git-gui publish. The session
is $CLAUDE_CODE_SESSION_ID unless --session names it; without one, the paths' edits, or every
uncommitted edit, are parked whole.
`

// Park is "git-gui park NAME [PATH...]": uncommitted edits set aside, like a stash.
func Park(args []string) int {
	session := os.Getenv(publish.SessionEnv)
	if len(args) > 1 && args[0] == "--session" {
		session, args = args[1], args[2:]
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Print(parkUsage)
		return 2
	}
	if err := publish.Park(".", args[0], session, args[1:]); err != nil {
		fmt.Println(err)
		return 1
	}
	fmt.Printf("Parked %s: its edits left this checkout until \"git-gui unpark %s\".\n", args[0], args[0])
	return 0
}

// Unpark is "git-gui unpark NAME": parked edits come back, uncommitted.
func Unpark(args []string) int {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		fmt.Println("Usage: git-gui unpark NAME\n\nPuts the edits parked as NAME back into this checkout, uncommitted.")
		return 2
	}
	if err := publish.Unpark(".", args[0]); err != nil {
		fmt.Println(err)
		return 1
	}
	fmt.Println("Unparked", args[0]+": its edits are back in this checkout, uncommitted.")
	return 0
}

// Drop is "git-gui drop": a prepared branch that is not pushed gives its edits back to the
// checkout, uncommitted, to the sessions it took them from.
func Drop(args []string) int {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		fmt.Println("Usage: git-gui drop BRANCH\n\nPuts the edits of BRANCH, prepared and not pushed, back into this checkout, uncommitted.")
		return 2
	}
	base := git.DefaultBranch(".")
	for _, b := range publish.Branches(".", base) {
		if b.Name != args[0] {
			continue
		}
		if b.Pushed {
			fmt.Println(b.Name, "is pushed: close its pull request instead.")
			return 1
		}
		if err := publish.Dequeue(".", base, b.Name); err != nil {
			fmt.Println(err)
			return 1
		}
		fmt.Println("Dropped", b.Name+": its edits are back in this checkout, uncommitted.")
		return 0
	}
	fmt.Println("No open branch", args[0], "in this checkout.")
	return 1
}

// Record is "git-gui record", run by Claude Code's PreToolUse, PostToolUse, PostToolUseFailure and
// PermissionDenied hooks of the tools that write: it notes in the workspace's ledger which session
// wrote what. A call auto mode denies ends with PermissionDenied alone. A hook must not stop the
// tool, so it always succeeds.
func Record([]string) int {
	var event struct {
		SessionID      string `json:"session_id"`
		TranscriptPath string `json:"transcript_path"`
		Cwd            string `json:"cwd"`
		HookEventName  string `json:"hook_event_name"`
		ToolUseID      string `json:"tool_use_id"`
		ToolInput      struct {
			FilePath     string `json:"file_path"`
			NotebookPath string `json:"notebook_path"`
			Command      string `json:"command"`
		} `json:"tool_input"`
	}
	if err := json.NewDecoder(os.Stdin).Decode(&event); err != nil {
		fmt.Fprintln(os.Stderr, "git-gui record: reading the event:", err)
		return 0
	}
	dir, file := event.Cwd, event.ToolInput.FilePath
	if file == "" {
		file = event.ToolInput.NotebookPath
	}
	if file != "" {
		if !filepath.IsAbs(file) {
			file = filepath.Join(event.Cwd, file)
		}
		dir = filepath.Dir(file)
	}
	e := publish.Event{Session: event.SessionID, Call: event.ToolUseID, Transcript: event.TranscriptPath,
		Command: event.ToolInput.Command,
		Start:   event.HookEventName == "PreToolUse", End: strings.HasPrefix(event.HookEventName, "PostToolUse") || event.HookEventName == "PermissionDenied"}
	if root := publish.WorkspaceRoot(dir); file != "" && root != "" {
		rel, _ := filepath.Rel(root, file)
		e.Path = filepath.ToSlash(rel)
	}
	if err := publish.Hook(dir, e); err != nil {
		fmt.Fprintln(os.Stderr, "git-gui record:", err)
	}
	return 0
}

const claimUsage = `Usage: git-gui claim [--session ID] [--all] PATH[:LINE[-LINE]]...

Gives this Claude Code session the unowned and ambiguous edits of each PATH, or of the hunks
touching those lines of the working copy, so git-gui publish takes them. Unowned edits were made
while no session's tool call ran (a background command, a hand edit); ambiguous ones while tool
calls of several sessions ran. --all takes other sessions' edits too, those they wrote alone and
those shared with this session; they leave the other session's publishes. The session is
$CLAUDE_CODE_SESSION_ID unless --session names it.
`

// Claim is "git-gui claim": unowned and ambiguous hunks, or with --all every hunk, become the
// session's.
func Claim(args []string) int {
	session, all := os.Getenv(publish.SessionEnv), false
	for len(args) > 0 {
		if args[0] == "--all" {
			all, args = true, args[1:]
		} else if len(args) > 1 && args[0] == "--session" {
			session, args = args[1], args[2:]
		} else {
			break
		}
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Print(claimUsage)
		return 2
	}
	for _, arg := range args {
		path, lines, _ := strings.Cut(arg, ":")
		from, to := 0, 0
		if lines != "" {
			a, b, ranged := strings.Cut(lines, "-")
			var err error
			from, err = strconv.Atoi(a)
			to = from
			if ranged && err == nil {
				to, err = strconv.Atoi(b)
			}
			if err != nil || from <= 0 || to < from {
				fmt.Println("lines are LINE or LINE-LINE:", arg)
				return 2
			}
		}
		taken, err := publish.Claim(".", session, filepath.ToSlash(path), from, to, all)
		if err != nil {
			fmt.Println(err)
			return 1
		}
		fmt.Printf("%s: took %d hunks.\n", arg, taken)
	}
	return 0
}

// Status is "git-gui status", the start of an agent session in a checkout: it syncs it, names
// PRs that need their session and what the checkout's open branches already carry.
func Status([]string) int {
	c, err := publish.Open(".")
	if err != nil {
		fmt.Println(err)
		return 0
	}
	root, base := c.Root, git.DefaultBranch(c.Root)
	shared := root == c.Main
	if shared {
		fmt.Println("\n# " + filepath.Base(root) + " checkout")
	} else {
		fmt.Printf("\n# %s workspace %s\n", filepath.Base(c.Main), filepath.Base(root))
		fmt.Println("This session has a workspace of its own: its files, build directory and devel profile are separate from the shared checkout's. Run the app from here.")
	}
	done := make(chan error, 1)
	var synced bool
	go func() {
		var err error
		synced, err = publish.Sync(root, base, false)
		done <- err
	}()
	select {
	case err := <-done:
		switch {
		case err != nil:
			fmt.Println("git-gui sync failed; the checkout stays on an older "+base+":", err)
		case !synced:
			fmt.Println("A publish is running, so the checkout was not synced; run git-gui sync before reading git status.")
		}
	case <-time.After(60 * time.Second):
		fmt.Println("git-gui sync is still running; run it again before reading git status.")
	}
	fmt.Println("jj snapshots this checkout every 30 seconds: `jj op log` finds a lost edit, `jj --at-op <op> file show -r @ <path> > <path>` writes it back.")

	state := client.State()
	slug := git.RemoteSlug(root)
	switch age := time.Since(time.Unix(state.Updated, 0)); {
	case state.Updated == 0:
		fmt.Println("No PR state from git-gui-daemon; check systemctl --user status git-gui-daemon.")
	case age > 5*time.Minute:
		fmt.Printf("git-gui-daemon's PR state is %d minutes old; check systemctl --user status git-gui-daemon.\n", int(age.Minutes()))
	}
	for _, pr := range state.PRs {
		if pr.Repo == slug && (pr.Status == "failing" || pr.Status == "conflict") {
			detail := strings.Join(pr.Failed, ", ")
			if detail == "" {
				detail = "merge conflict with " + base
			}
			fmt.Printf("PR #%d %s: %s (%s)\n", pr.Number, pr.Status, detail, pr.URL)
		}
	}

	for _, b := range publish.Branches(root, base) {
		files := strings.Join(b.Files, ", ")
		switch {
		case b.Queued():
			fmt.Printf("Queued as %s behind %s, published by git-gui-daemon (not foreign work): %s\n", b.Name, strings.Join(b.Behind, ", "), files)
		case b.Pushed:
			number := ""
			for _, pr := range state.PRs {
				if pr.Repo == slug && pr.Branch == b.Name {
					number = fmt.Sprintf(" #%d", pr.Number)
				}
			}
			fmt.Printf("Published as %s%s, awaiting merge (not foreign work): %s\n", b.Name, number, files)
		default:
			fmt.Printf("Prepared as %s, not pushed (git-gui publish --branch %s pushes it): %s\n", b.Name, b.Name, files)
		}
	}
	for _, b := range publish.Parked(root) {
		fmt.Printf("Parked as %s (git-gui unpark %s puts it back): %s\n", b.Name, b.Name, strings.Join(b.Files, ", "))
	}
	dirty := strings.Fields(gitLine(root, "diff", "--name-only"))
	switch {
	case len(dirty) == 0:
		fmt.Println("No uncommitted edits.")
	case shared:
		fmt.Printf("Uncommitted edits in %d files%s\n", len(dirty), writers(root))
	default:
		fmt.Printf("Uncommitted edits in this workspace: %d files.\n", len(dirty))
	}
	return 0
}

// writers ends the line counting the shared checkout's uncommitted edits with whose they are.
func writers(root string) string {
	edits, _ := publish.Owners(root)
	session := os.Getenv(publish.SessionEnv)
	var parts []string
	for _, s := range edits.Sessions {
		if s.ID == session {
			parts = append([]string{fmt.Sprintf("this session's in %d", len(s.Paths))}, parts...)
		} else {
			parts = append(parts, fmt.Sprintf("session %q's in %d", s.Title, len(s.Paths)))
		}
	}
	if n := len(edits.Unattributed); n > 0 {
		parts = append(parts, fmt.Sprintf("unowned in %d (git-gui claim PATH takes them)", n))
	}
	switch {
	case len(parts) == 0:
		return "."
	case len(parts) == 1 && len(edits.Sessions) == 1 && edits.Sessions[0].ID == session:
		return ", all this session's."
	}
	return ": " + strings.Join(parts, ", ") + ". git-gui publish takes only this session's hunks of the paths it names."
}

func gitLine(root string, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	out, _ := cmd.Output()
	return strings.TrimSuffix(string(out), "\n")
}

const workspaceUsage = `Usage: git-gui workspace add NAME | remove NAME | list | hook

Session workspaces of the jj checkout here, under .claude/worktrees: each has its own files, a
copy-on-write copy of the build directory and of the devel profile, and its own working-copy
change on the base branch. "add" prints the workspace's path last. "remove" keeps its unpublished
changes in the repository. "hook" answers Claude Code's WorktreeCreate and WorktreeRemove hooks
from the event on standard input.
`

// Workspace is "git-gui workspace".
func Workspace(args []string) int {
	if len(args) == 0 {
		fmt.Print(workspaceUsage)
		return 2
	}
	// A hook's event names the checkout it runs for.
	var event struct {
		HookEventName string `json:"hook_event_name"`
		Name          string `json:"name"`
		Cwd           string `json:"cwd"`
		WorktreePath  string `json:"worktree_path"`
	}
	if args[0] == "hook" {
		if err := json.NewDecoder(os.Stdin).Decode(&event); err != nil {
			fmt.Fprintln(os.Stderr, "workspace hook: reading the event:", err)
			return 1
		}
		if event.Cwd != "" {
			_ = os.Chdir(event.Cwd)
		}
	}
	c, err := publish.Open(".")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	base := git.DefaultBranch(c.Main)
	add := func(name string) int {
		if !workspaceName.MatchString(name) || name == "default" || name == "publish" {
			fmt.Fprintln(os.Stderr, "workspace names are letters, digits, '.', '_' and '-':", name)
			return 2
		}
		path := publish.WorkspacePath(c.Main, name)
		// Messages go to standard error: the hook reads the path from standard output.
		stdout := os.Stdout
		os.Stdout = os.Stderr
		err := publish.AddWorkspace(c.Main, name, path, "remote_bookmarks(exact:"+strconv.Quote(base)+", remote=exact:\"origin\")", true)
		os.Stdout = stdout
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println(path)
		return 0
	}
	remove := func(name string) int {
		if err := publish.RemoveWorkspace(c.Main, name); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	switch {
	case args[0] == "add" && len(args) == 2:
		return add(args[1])
	case args[0] == "remove" && len(args) == 2:
		return remove(filepath.Base(args[1]))
	case args[0] == "list":
		for _, name := range publish.Workspaces(c.Main) {
			fmt.Println(name, publish.WorkspacePath(c.Main, name))
		}
		return 0
	case args[0] == "hook":
		switch event.HookEventName {
		case "WorktreeCreate":
			return add(nonName.ReplaceAllString(event.Name, "-"))
		case "WorktreeRemove":
			return remove(filepath.Base(event.WorktreePath))
		}
		fmt.Fprintln(os.Stderr, "workspace hook: unexpected event", event.HookEventName)
		return 1
	}
	fmt.Print(workspaceUsage)
	return 2
}

var (
	workspaceName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	nonName       = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
)
