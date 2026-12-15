package ui

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
	"github.com/diamondburned/gotk4/pkg/glib/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
	"github.com/diamondburned/gotk4/pkg/pango"

	"github.com/screwys/git-gui/internal/client"
	"github.com/screwys/git-gui/internal/config"
	"github.com/screwys/git-gui/internal/daemon"
	"github.com/screwys/git-gui/internal/git"
	"github.com/screwys/git-gui/internal/publish"
)

const pendingKey = "rufin_publish_pending"

var (
	prURL         = regexp.MustCompile(`https://github\.com/[^/\s]+/[^/\s]+/pull/(\d+)`)
	publishedLine = regexp.MustCompile(`^Published PR #\d+: (\S+)$`)
)

// publishForm is the part of a saved publish the form shows; Resume needs the form unchanged.
type publishForm struct {
	Branch       string `json:"branch"`
	Base         string `json:"base"`
	Title        string `json:"title"`
	Body         string `json:"body"`
	BodyModified bool   `json:"body_modified"`
	AutoMerge    bool   `json:"auto_merge"`
	Full         bool   `json:"full"`
	Instant      bool   `json:"instant"`
}

// pendingPublish is state.json's rufin_publish_pending: a publish until it completes or its PR
// ends, so a failed or interrupted one can resume after a restart.
type pendingPublish struct {
	RepoPath string `json:"repo_path"`
	publishForm
	Args       []string          `json:"args"`
	RetryArgs  []string          `json:"retry_args"` // without the title and paths: the commit exists
	Env        map[string]string `json:"env"`
	Paths      []string          `json:"paths"`
	HeadBefore string            `json:"head_before"`
	JobID      string            `json:"job_id,omitempty"`
}

// PublishTab publishes a branch of the shared checkout as a pull request with git-gui publish,
// shows the branch's PR and its checks, lists the checkout's open branches and the publishes
// queued behind other work, and runs the app from the checkout or a session workspace.
type PublishTab struct {
	Root   *gtk.Paned
	repo   string
	files  *FileList
	diff   *DiffView
	term   *Terminal
	checks *ChecksView
	bottom *gtk.Notebook
	action *gtk.Button

	// The Branches page lists the checkout's open, queued and parked branches.
	branchRows  *gtk.Box
	branchTab   *gtk.Label
	branchShown string
	open        []publish.Branch
	parked      []publish.Branch
	waiting     []*daemon.Schedule
	checkouts   [][2]string         // where the app can run from: title and path
	runs        map[string]*jobPage // the Run pages by checkout path

	branch, base, title  *gtk.Entry
	body                 *gtk.TextView
	prLabel, branchError *gtk.Label
	autoMerge            *gtk.CheckButton
	checkMode            *gtk.DropDown // Focused, Full or None
	banner               *gtk.Box
	bannerText           *gtk.Label

	// The session whose hunks a publish takes, picked from those that wrote uncommitted edits.
	sessionList *gtk.StringList
	sessionPick *gtk.DropDown
	owners      publish.Edits
	chosen      string // the picked session's ID
	filling     bool   // the session list is being refilled
	claimRow    *gtk.Box
	claimLabel  *gtk.Label
	claimButton *gtk.Button
	claimText   *gtk.Label

	working    []git.File // uncommitted changes, the selectable rows
	shown      []git.File // every row: the branch's changes since its base, then the rest
	left       string     // the comparison's base commit; "" when the branch comparison failed
	context    string     // the branch the banner, checks and body describe
	found      int        // the branch's PR discovery found; the checks show another one picked
	draftTitle string
	lookups    int // drops PR lookups that a newer one replaced
	stage      string
	published  int    // the PR the running job published
	partial    string // output after the last newline
	lastBranch string
	lastBase   string
	submitted  publishForm

	reads, diffs loader // the working tree's reads and the diff's
}

// NewPublishTab builds the tab for the Rufin checkout at repo.
func NewPublishTab(repo string) *PublishTab {
	t := &PublishTab{repo: repo, files: NewFileList(true), diff: NewDiffView(repo),
		term: NewTerminal(repo, "publish", "publish"), checks: NewChecksView(repo), runs: map[string]*jobPage{}}
	// The session and its files take the free height; the composer below keeps one height.
	top := gtk.NewBox(gtk.OrientationVertical, 8)
	margins(top, 8)
	top.SetVExpand(true)
	t.sessionList = gtk.NewStringList(nil)
	t.sessionPick = gtk.NewDropDown(t.sessionList, nil)
	// A long session title is shortened on the button, so it never widens the left side; the
	// list shows it whole.
	t.sessionPick.SetFactory(labelFactory(func(item *gtk.ListItem, label *gtk.Label) {
		label.SetText(t.sessionList.String(item.Position()))
		label.SetEllipsize(pango.EllipsizeEnd)
	}))
	t.sessionPick.SetListFactory(labelFactory(func(item *gtk.ListItem, label *gtk.Label) {
		label.SetText(t.sessionList.String(item.Position()))
	}))
	t.sessionPick.SetHExpand(true)
	t.sessionPick.SetTooltipText("The Claude Code session whose edits this publish takes; other sessions' hunks stay here")
	t.sessionPick.NotifyProperty("selected", func() {
		if !t.filling {
			t.chooseSession()
		}
	})
	top.Append(row("Session", t.sessionPick))
	t.claimLabel = gtk.NewLabel("")
	t.claimLabel.AddCSSClass("modified")
	t.claimLabel.SetXAlign(0)
	t.claimLabel.SetWrap(true)
	t.claimLabel.SetWrapMode(pango.WrapWordChar)
	t.claimLabel.SetHExpand(true)
	t.claimButton = gtk.NewButton()
	t.claimText = gtk.NewLabel("Take Edits…")
	t.claimText.SetEllipsize(pango.EllipsizeEnd)
	t.claimButton.SetChild(t.claimText)
	t.claimButton.SetTooltipText("Give the picked session edits other sessions or none wrote, so its publish takes them")
	t.claimButton.SetHAlign(gtk.AlignStart)
	t.claimButton.ConnectClicked(t.claim)
	t.claimRow = gtk.NewBox(gtk.OrientationVertical, 4)
	t.claimRow.Append(t.claimLabel)
	t.claimRow.Append(t.claimButton)
	t.claimRow.SetVisible(false)
	top.Append(t.claimRow)
	top.Append(t.files.Root)
	t.branchError = gtk.NewLabel("Branch diff unavailable")
	t.branchError.AddCSSClass("deleted")
	t.branchError.SetXAlign(0)
	t.branchError.SetVisible(false)
	top.Append(t.branchError)

	form := composer()
	t.prLabel = gtk.NewLabel("")
	t.prLabel.AddCSSClass("dim")
	t.prLabel.SetXAlign(0)
	t.prLabel.SetEllipsize(pango.EllipsizeEnd)
	t.prLabel.SetVisible(false)
	t.title = gtk.NewEntry()
	t.title.SetPlaceholderText("e.g. ui/player: add a sleep timer")
	t.title.SetTooltipText("The first commit names the PR. Follow-up commits keep the PR title. Leave empty to retry existing commits.")
	var body gtk.Widgetter
	t.body, body = textArea("Description (optional markdown)…")
	t.branch = gtk.NewEntry()
	t.branch.SetHExpand(true)
	t.base = gtk.NewEntry()
	t.base.SetText(git.DefaultBranch(repo))
	t.base.SetWidthChars(8)
	branchRow := gtk.NewBox(gtk.OrientationHorizontal, 8)
	branchRow.Append(gtk.NewLabel("Branch"))
	branchRow.Append(t.branch)
	branchRow.Append(gtk.NewLabel("onto"))
	branchRow.Append(t.base)
	t.checkMode = gtk.NewDropDownFromStrings([]string{"Focused", "Full", "None"})
	t.checkMode.SetTooltipText("Focused runs the checks for what changed, Full the full check command (--full), None publishes without local checks; formatting and generated files are still refreshed (--instant)")
	t.autoMerge = gtk.NewCheckButtonWithLabel("Auto-merge")
	t.autoMerge.SetActive(appConfig.DefaultAutoMerge)
	t.action = actionButton("Publish PR", "Resume PR", "Publishing…")
	actionRow := gtk.NewBox(gtk.OrientationHorizontal, 8)
	actionRow.Append(gtk.NewLabel("Checks"))
	actionRow.Append(t.checkMode)
	actionRow.Append(t.autoMerge)
	actionRow.Append(spacer())
	actionRow.Append(t.action)
	form.Append(t.prLabel)
	form.Append(t.title)
	form.Append(body)
	form.Append(branchRow)
	form.Append(actionRow)

	left := gtk.NewBox(gtk.OrientationVertical, 0)
	left.Append(top)
	left.Append(form)

	right := gtk.NewBox(gtk.OrientationVertical, 6)
	right.SetMarginStart(8)
	right.SetMarginTop(8)
	right.SetMarginEnd(8)
	t.banner = gtk.NewBox(gtk.OrientationHorizontal, 6)
	t.banner.AddCSSClass("card")
	t.banner.SetVisible(false)
	t.bannerText = gtk.NewLabel("")
	t.bannerText.AddCSSClass("accent")
	t.bannerText.SetXAlign(0)
	t.bannerText.SetHExpand(true)
	t.bannerText.SetEllipsize(3)
	t.bannerText.SetMarginStart(8)
	viewChecks := gtk.NewButtonWithLabel("View Checks")
	viewChecks.AddCSSClass("flat")
	viewChecks.ConnectClicked(func() { t.bottom.SetCurrentPage(0) })
	openPR := gtk.NewButtonWithLabel("Open PR on GitHub")
	openPR.AddCSSClass("flat")
	openPR.ConnectClicked(func() { openURL(t.checks.URL) })
	t.banner.Append(t.bannerText)
	t.banner.Append(viewChecks)
	t.banner.Append(openPR)
	right.Append(t.banner)
	t.bottom = gtk.NewNotebook()
	t.bottom.AppendPage(t.checks.Root, gtk.NewLabel("PR Checks"))
	t.branchTab = gtk.NewLabel("Branches")
	t.bottom.AppendPage(t.branchPage(), t.branchTab)
	t.bottom.AppendPage(t.term.Root, gtk.NewLabel("Terminal Log"))
	t.term.OnShow = t.showLog
	rightSplit := gtk.NewPaned(gtk.OrientationVertical)
	rightSplit.SetStartChild(t.diff.Root)
	rightSplit.SetEndChild(t.bottom)
	rightSplit.SetPosition(340)
	rightSplit.SetVExpand(true)
	right.Append(rightSplit)
	t.Root = split(left, right)

	t.files.OnActivate = func(path string) { t.showFiles([]string{path}) }
	t.files.OnView = func(chosen []string) {
		if selectable := t.files.Selectable(); t.left != "" && len(chosen) == len(selectable) &&
			!slices.ContainsFunc(chosen, func(p string) bool { return !slices.Contains(selectable, p) }) {
			// Every uncommitted file checked previews the whole branch.
			chosen = paths(t.shown)
		}
		t.showFiles(chosen)
	}
	t.files.OnChecked = t.updateButton
	t.action.ConnectClicked(t.clicked)
	// Enter in the title presses the action, whose confirmation a second Enter accepts; the
	// button is insensitive while a publish runs, and so is this.
	t.title.ConnectActivate(func() { t.action.Activate() })
	t.diff.OnSaved = func(path string) { t.RefreshFiles(); t.showFiles([]string{path}) }
	whenEdited(t.branch, &t.lastBranch, t.Refresh)
	whenEdited(t.base, &t.lastBase, t.RefreshFiles)
	t.lastBase = strings.TrimSpace(t.base.Text())
	for _, entry := range []*gtk.Entry{t.branch, t.base, t.title} {
		entry.ConnectChanged(t.updateButton)
	}
	t.body.Buffer().ConnectChanged(t.updateButton)
	t.autoMerge.ConnectToggled(t.updateButton)
	t.checkMode.NotifyProperty("selected", t.updateButton)
	t.checks.OnChecks = func(number int, checks []daemon.Check) {
		if len(checks) > 0 && t.stage != "failed" && (!t.term.Runner.Running() || number == t.published) {
			t.showStage("remote", false)
		}
	}
	t.term.OnStarted = t.started
	t.term.OnRestored = t.restored
	t.term.OnFinished = t.finished
	t.term.OnOutput = t.output
	t.term.OnError = func(string) { t.showStage("failed", false) }
	t.term.OnCancel = t.term.Runner.Stop

	t.restoreForm()
	var saved trackedPR
	if config.Get("rufin_tracked_pr", &saved) {
		if number, err := strconv.Atoi(saved.Number); err == nil && number > 0 {
			t.showBanner(bannerTitle(number, saved.State, saved.Title), "")
			t.checks.SetPR(number, saved.Title, saved.URL, saved.State)
			t.found = number
		}
	}
	// The saved PR stays until discovery for this branch replaces it.
	t.context = t.currentBranch()
	t.term.Attach()
	onDaemonState(t.showQueue)
	t.showQueue(client.State())
	t.Refresh()
	return t
}

// showQueue follows the daemon's queued publishes of this checkout on the Branches page.
func (t *PublishTab) showQueue(state daemon.State) {
	cwd := t.repo
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = real
	}
	t.waiting = nil
	for _, s := range state.Schedules {
		if s.Branch != "" && s.Job.Cwd == cwd && s.Status == "waiting" {
			t.waiting = append(t.waiting, s)
		}
	}
	t.showBranchList()
}

// branchPage builds the Branches page; showBranchList fills it.
func (t *PublishTab) branchPage() gtk.Widgetter {
	t.branchRows = gtk.NewBox(gtk.OrientationVertical, 4)
	margins(t.branchRows, 8)
	scroll := gtk.NewScrolledWindow()
	scroll.SetChild(t.branchRows)
	scroll.SetPolicy(gtk.PolicyNever, gtk.PolicyAutomatic)
	scroll.SetVExpand(true)
	return scroll
}

// branchRow is one row of the Branches page: the name, a state pill, details and its button.
type branchRow struct {
	name, state, pill, detail, tooltip string
	action                             string
	run                                func()
}

// showBranchList lists the open branches with their state, the queued publishes and the parked
// changes, each with what can be done to it, and rebuilds the rows only when they changed.
func (t *PublishTab) showBranchList() {
	var rows []branchRow
	listed := map[string]bool{}
	cancel := func(id string) func() {
		return func() {
			if _, err := client.Request(daemon.Request{Op: "cancel", ID: id}); err != nil {
				alert(t.Root, "Cancel Queued Publish", err.Error())
			}
		}
	}
	use := func(name string) func() {
		return func() {
			t.branch.SetText(name)
			t.Refresh()
		}
	}
	for _, b := range t.open {
		listed[b.Name] = true
		r := branchRow{name: b.Name, detail: fileCount(b.Files), tooltip: strings.Join(b.Files, "\n"), action: "Use", run: use(b.Name)}
		i := slices.IndexFunc(t.waiting, func(s *daemon.Schedule) bool { return s.Branch == b.Name })
		switch {
		case i >= 0:
			r.state, r.pill, r.detail, r.action, r.run = "Queued", "waiting", t.waiting[i].Message, "Cancel", cancel(t.waiting[i].ID)
		case b.Queued():
			r.state, r.pill, r.detail = "Queued", "waiting", "behind "+strings.Join(b.Behind, ", ")+" · "+r.detail
		case b.Pushed:
			r.state, r.pill = "Published", "success"
		default:
			r.state, r.pill = "Not pushed", "idle"
		}
		rows = append(rows, r)
	}
	for _, s := range t.waiting {
		if !listed[s.Branch] {
			rows = append(rows, branchRow{name: s.Branch, state: "Queued", pill: "waiting", detail: s.Message, action: "Cancel", run: cancel(s.ID)})
		}
	}
	for _, b := range t.parked {
		name := b.Name
		rows = append(rows, branchRow{name: name, state: "Parked", pill: "parked", detail: fileCount(b.Files),
			tooltip: strings.Join(b.Files, "\n"), action: "Unpark", run: func() {
				go func() {
					err := publish.Unpark(t.repo, name)
					glib.IdleAdd(func() {
						if err != nil {
							alert(t.Root, "Unpark Failed", err.Error())
						}
						t.Refresh()
					})
				}()
			}})
	}
	if len(rows) > 0 {
		t.branchTab.SetText(fmt.Sprintf("Branches (%d)", len(rows)))
	} else {
		t.branchTab.SetText("Branches")
	}
	var shown strings.Builder
	for _, r := range rows {
		fmt.Fprintln(&shown, r.name, r.state, r.detail, r.tooltip, r.action)
	}
	if shown.String() == t.branchShown && t.branchRows.FirstChild() != nil {
		return
	}
	t.branchShown = shown.String()
	for child := t.branchRows.FirstChild(); child != nil; child = t.branchRows.FirstChild() {
		t.branchRows.Remove(child)
	}
	if len(rows) == 0 {
		empty := gtk.NewLabel("No open, queued or parked branches")
		empty.AddCSSClass("dim")
		empty.SetXAlign(0)
		t.branchRows.Append(empty)
		return
	}
	for _, r := range rows {
		line := gtk.NewBox(gtk.OrientationHorizontal, 10)
		line.SetTooltipText(r.tooltip)
		name := gtk.NewLabel(r.name)
		name.AddCSSClass("monospace")
		name.SetEllipsize(pango.EllipsizeMiddle)
		name.SetMaxWidthChars(40)
		pill := newPill()
		setPill(pill, r.state, r.pill)
		detail := gtk.NewLabel(r.detail)
		detail.AddCSSClass("dim")
		detail.SetXAlign(0)
		detail.SetHExpand(true)
		detail.SetEllipsize(pango.EllipsizeEnd)
		button := gtk.NewButtonWithLabel(r.action)
		button.AddCSSClass("flat")
		run := r.run
		button.ConnectClicked(func() {
			button.SetSensitive(false)
			run()
		})
		line.Append(name)
		line.Append(pill)
		line.Append(detail)
		line.Append(button)
		t.branchRows.Append(line)
	}
}

// sharedCheckout names the shared checkout among the places the app runs from.
const sharedCheckout = "Shared checkout"

// showCheckouts records the checkouts the app can run from, this one and each session
// workspace, and closes the Run page of a workspace that was removed.
func (t *PublishTab) showCheckouts(workspaces []string) {
	t.checkouts = [][2]string{{sharedCheckout, t.repo}}
	live := map[string]bool{t.repo: true}
	for _, name := range workspaces {
		path := publish.WorkspacePath(t.repo, name)
		t.checkouts = append(t.checkouts, [2]string{"Workspace " + name, path})
		live[path] = true
	}
	for path := range t.runs {
		if !live[path] {
			t.closeRun(path) // its workspace was removed
		}
	}
}

// fillRunMenu lists the checkouts in the header's Run menu, marking where the app runs.
func (t *PublishTab) fillRunMenu(box *gtk.Box, popover *gtk.Popover) {
	for child := box.FirstChild(); child != nil; child = box.FirstChild() {
		box.Remove(child)
	}
	heading := gtk.NewLabel("Run the devel app from")
	heading.AddCSSClass("dim")
	heading.SetXAlign(0)
	heading.SetMarginStart(8)
	heading.SetMarginBottom(4)
	box.Append(heading)
	for _, checkout := range t.checkouts {
		title, path := checkout[0], checkout[1]
		content := gtk.NewBox(gtk.OrientationHorizontal, 8)
		content.Append(gtk.NewImageFromIconName("media-playback-start-symbolic"))
		label := gtk.NewLabel(title)
		label.SetXAlign(0)
		label.SetHExpand(true)
		content.Append(label)
		if page, ok := t.runs[path]; ok && page.Runner.Running() {
			running := gtk.NewLabel("running")
			running.AddCSSClass("added")
			content.Append(running)
		}
		item := gtk.NewButton()
		item.AddCSSClass("flat")
		item.SetChild(content)
		item.SetTooltipText("Build the devel app from " + path + " and replace the running one once it builds, as the r command does")
		item.ConnectClicked(func() {
			popover.Popdown()
			t.run(title, path)
		})
		box.Append(item)
	}
}

func fileCount(files []string) string {
	if len(files) == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", len(files))
}

// runKeys are the two slots a checkout's Run alternates between: r builds while the running
// app's job holds the other slot, and replaces that app once the build succeeds.
var runKeys = [2]string{"run", "run-next"}

// run starts the devel app from a checkout on a Run page of its own.
func (t *PublishTab) run(title, path string) {
	page, ok := t.runs[path]
	if !ok {
		key, other := runKeys[0], runKeys[1]
		if slotRunning(path, other) {
			key, other = other, key
		}
		page = newJobPage(path, key, "", "Run from "+strings.ToLower(title[:1])+title[1:], other)
		page.show = func() { t.term.Root.SetCurrentPage(t.term.Root.PageNum(page.Root)) }
		tab := gtk.NewBox(gtk.OrientationHorizontal, 4)
		tab.Append(gtk.NewLabel("Run " + title))
		closeTab := gtk.NewButtonFromIconName("window-close-symbolic")
		closeTab.AddCSSClass("flat")
		closeTab.SetTooltipText("Close this tab; a running app keeps running")
		closeTab.ConnectClicked(func() { t.closeRun(path) })
		tab.Append(closeTab)
		t.term.Root.AppendPage(page.Root, tab)
		t.runs[path] = page
		page.Runner.Attach()
	}
	t.showLog()
	page.show()
	if page.Runner.Running() {
		next := runKeys[0]
		if page.Runner.Key == next {
			next = runKeys[1]
		}
		if slotRunning(path, next) {
			return // a restart is already building
		}
		page.Runner.Switch(next)
	}
	page.Runner.Start([]string{"fish", "-c", "r"}, nil)
}

// closeRun removes a checkout's Run page.
func (t *PublishTab) closeRun(path string) {
	page, ok := t.runs[path]
	if !ok {
		return
	}
	page.Runner.Detach()
	t.term.Root.RemovePage(t.term.Root.PageNum(page.Root))
	delete(t.runs, path)
}

func slotRunning(path, key string) bool {
	for _, e := range slotJobs(path, key) {
		if client.Running(e.Record) {
			return true
		}
	}
	return false
}

// whenEdited calls done when the user finishes editing entry, by Enter or by leaving it, with
// text that differs from last.
func whenEdited(entry *gtk.Entry, last *string, done func()) {
	finish := func() {
		if text := strings.TrimSpace(entry.Text()); text != *last {
			*last = text
			done()
		}
	}
	entry.ConnectActivate(finish)
	focus := gtk.NewEventControllerFocus()
	focus.ConnectLeave(finish)
	entry.AddController(focus)
}

// Refresh reloads the files, the branch's draft, its PR and the open PR list.
func (t *PublishTab) Refresh() {
	t.RefreshFiles()
	branch := t.currentBranch()
	t.lastBranch = strings.TrimSpace(t.branch.Text())
	if branch != t.context {
		t.context = branch
		t.checks.Clear()
		t.clearPR()
		if !t.body.Buffer().Modified() {
			t.setBody("", false)
		}
	}
	title, body, hasBody := git.Draft(t.repo, branch)
	t.draftTitle = title
	t.setPRLabel(title)
	if hasBody && !t.body.Buffer().Modified() {
		t.setBody(body, false)
	}
	t.discover(branch)
	t.updateButton()
	t.term.Attach()
}

// RefreshFiles lists the branch's changes since its base, committed or not, and the uncommitted
// ones that can be checked.
func (t *PublishTab) RefreshFiles() {
	t.reads.run(func() func() func() {
		repo, base := t.repo, strings.TrimSpace(t.base.Text())
		return func() func() {
			r := readPublish(repo, base)
			return func() { t.showRead(r) }
		}
	})
}

// publishRead is what RefreshFiles reads off the GTK thread.
type publishRead struct {
	err            error // the working tree could not be compared
	working, shown []git.File
	left           string // "" when the branch comparison failed
	branchErr      error
	owners         publish.Edits
	ownersErr      error
	open, parked   []publish.Branch
	workspaces     []string
}

func readPublish(repo, base string) publishRead {
	var r publishRead
	head := "HEAD"
	if git.Head(repo) == "" {
		head = git.EmptyTree
	}
	if r.working, r.err = git.Compare(repo, head, git.WorkingTree, true); r.err != nil {
		return r
	}
	r.shown = r.working
	if base == "" {
		base = git.DefaultBranch(repo)
	}
	compareBase := base
	if git.HasRef(repo, "origin/"+base) {
		compareBase = "origin/" + base
	}
	left, err := git.MergeBase(repo, compareBase, "HEAD")
	var branchFiles []git.File
	if err == nil {
		branchFiles, err = git.Compare(repo, left, git.WorkingTree, true)
	}
	if err == nil {
		// A file the branch changed and the working tree put back still counts as uncommitted.
		r.left, r.shown = left, branchFiles
		for _, f := range r.working {
			if !slices.ContainsFunc(branchFiles, func(b git.File) bool { return b.Path == f.Path }) {
				r.shown = append(r.shown, f)
			}
		}
	}
	r.branchErr = err
	r.owners, r.ownersErr = publish.Owners(repo)
	r.open = publish.Branches(repo, base)
	r.parked = publish.Parked(repo)
	r.workspaces = publish.Workspaces(repo)
	return r
}

// showRead puts what RefreshFiles read on screen.
func (t *PublishTab) showRead(r publishRead) {
	if r.err != nil {
		t.diff.ShowMessage("Status unavailable", r.err.Error())
		return
	}
	t.working, t.shown, t.left = r.working, r.shown, r.left
	if r.branchErr != nil {
		t.branchError.SetTooltipText(r.branchErr.Error())
	}
	t.branchError.SetVisible(r.branchErr != nil)
	t.owners = r.owners
	t.showSessions(r.ownersErr)
	t.files.SetFiles(t.shown, t.sessionFiles())
	t.open, t.parked = r.open, r.parked
	t.showBranchList()
	t.showCheckouts(r.workspaces)
	if t.left == "" {
		t.files.Title.SetText(fmt.Sprintf("Uncommitted (%d)", len(t.shown)))
	}
	switch current := t.diff.CurrentPath(); {
	case current != "" && slices.Contains(paths(t.shown), current):
		t.showFiles([]string{current})
	case len(t.shown) > 0:
		t.showFiles(paths(t.shown))
	case t.left != "":
		t.diff.ShowMessage("No branch changes", "No branch changes")
	default:
		t.diff.ShowMessage("Clean working tree", "Clean working tree")
	}
	t.updateButton()
}

// showSessions lists the sessions that wrote uncommitted edits, keeping the picked one, notes
// each row with who wrote it and offers the picked one the edits it did not write.
func (t *PublishTab) showSessions(err error) {
	labels := []string{}
	index := 0
	for i, s := range t.owners.Sessions {
		labels = append(labels, fmt.Sprintf("%s (%s)", s.Title, fileCount(s.Paths)))
		if s.ID == t.chosen {
			index = i
		}
	}
	t.chosen = ""
	if len(labels) == 0 {
		labels = []string{"No session has uncommitted edits"}
	} else {
		t.chosen = t.owners.Sessions[index].ID
	}
	t.filling = true
	setStrings(t.sessionList, labels)
	t.sessionPick.SetSelected(uint(index))
	t.filling = false
	t.sessionPick.SetSensitive(t.chosen != "")
	if err != nil {
		t.sessionPick.SetTooltipText("Who wrote the edits is unknown: " + err.Error())
	}

	notes := map[string][]string{}
	for _, s := range t.owners.Sessions {
		for _, p := range s.Paths {
			notes[p] = append(notes[p], s.Title)
		}
	}
	var unattributed []string
	for p := range t.owners.Unattributed {
		notes[p] = append(notes[p], "unattributed")
		unattributed = append(unattributed, p)
	}
	t.files.Notes = map[string]string{}
	for p, who := range notes {
		t.files.Notes[p] = strings.Join(who, ", ")
	}
	slices.Sort(unattributed)
	// The file list marks each of these files; the label only counts them, so it stays one line.
	t.claimLabel.SetText(fmt.Sprintf("Unattributed edits in %d files, held back until a session takes them", len(unattributed)))
	t.claimLabel.SetTooltipText(strings.Join(unattributed, "\n"))
	t.claimLabel.SetVisible(len(unattributed) > 0)
	t.showClaim()
}

// takeable lists, by path, who besides the picked session wrote edits there: the other
// sessions' titles and "unattributed".
func (t *PublishTab) takeable() map[string][]string {
	out := map[string][]string{}
	for _, s := range t.owners.Sessions {
		if s.ID == t.chosen {
			continue
		}
		for _, p := range s.Paths {
			out[p] = append(out[p], s.Title)
		}
	}
	for p := range t.owners.Unattributed {
		out[p] = append(out[p], "unattributed")
	}
	return out
}

// showClaim offers the edits the picked session can take.
func (t *PublishTab) showClaim() {
	s := t.session()
	t.claimRow.SetVisible(s != nil && len(t.takeable()) > 0)
	if s != nil {
		t.claimText.SetText("Take Edits into " + s.Title + "…")
	}
}

// session is the picked session, or nil.
func (t *PublishTab) session() *publish.SessionEdits {
	for i, s := range t.owners.Sessions {
		if s.ID == t.chosen {
			return &t.owners.Sessions[i]
		}
	}
	return nil
}

// sessionFiles lists the uncommitted files the picked session wrote in: the rows that can be
// checked.
func (t *PublishTab) sessionFiles() []string {
	out := []string{}
	if s := t.session(); s != nil {
		for _, f := range t.working {
			if slices.Contains(s.Paths, f.Path) {
				out = append(out, f.Path)
			}
		}
	}
	return out
}

func (t *PublishTab) chooseSession() {
	if i := int(t.sessionPick.Selected()); i < len(t.owners.Sessions) {
		t.chosen = t.owners.Sessions[i].ID
	}
	t.showClaim()
	t.files.SetFiles(t.shown, t.sessionFiles())
	t.updateButton()
}

// claim asks which files' edits by other sessions or none go to the picked session, the
// unattributed-only ones checked, and gives it every edit of those.
func (t *PublishTab) claim() {
	s := t.session()
	if s == nil {
		return
	}
	takeable := t.takeable()
	box := gtk.NewBox(gtk.OrientationVertical, 2)
	checks := map[string]*gtk.CheckButton{}
	for _, f := range t.working {
		who, ok := takeable[f.Path]
		if !ok {
			continue
		}
		check := gtk.NewCheckButtonWithLabel(f.Path + " — " + strings.Join(who, ", "))
		check.SetActive(slices.Equal(who, []string{"unattributed"}))
		checks[f.Path] = check
		box.Append(check)
	}
	scroll := gtk.NewScrolledWindow()
	scroll.SetChild(box)
	scroll.SetPolicy(gtk.PolicyNever, gtk.PolicyAutomatic)
	scroll.SetMaxContentHeight(300)
	scroll.SetPropagateNaturalHeight(true)
	dialog := adw.NewAlertDialog("Take Edits into "+s.Title,
		"Every edit of the checked files becomes "+s.Title+"'s, so its publish takes them and the other sessions' publishes no longer do.")
	dialog.SetExtraChild(scroll)
	dialog.AddResponse("cancel", "Cancel")
	dialog.AddResponse("take", "Take Edits")
	dialog.SetResponseAppearance("take", adw.ResponseSuggested)
	dialog.SetDefaultResponse("take")
	dialog.SetCloseResponse("cancel")
	dialog.ConnectResponse(func(response string) {
		if response != "take" {
			return
		}
		var failed []string
		for path, check := range checks {
			if !check.Active() {
				continue
			}
			if _, err := publish.Claim(t.repo, s.ID, path, 0, 0, true); err != nil {
				failed = append(failed, path+": "+err.Error())
			}
		}
		if len(failed) > 0 {
			slices.Sort(failed)
			alert(t.Root, "Take Edits into "+s.Title, strings.Join(failed, "\n"))
		}
		t.RefreshFiles()
	})
	dialog.Present(t.Root)
}

func paths(files []git.File) []string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.Path
	}
	return out
}

// showFiles previews files against the branch's base, or against HEAD without a comparison.
func (t *PublishTab) showFiles(chosenPaths []string) {
	t.diffs.run(func() func() func() {
		chosen := pick(t.shown, chosenPaths)
		title := ""
		switch {
		case len(chosen) == 1:
			title = chosen[0].Path
		case t.left != "":
			title = fmt.Sprintf("Branch Changes (%d files)", len(chosen))
		case len(chosen) == 0:
			t.diff.ShowMessage("No changes selected", "")
			return nil
		case len(chosen) == len(t.shown):
			title = fmt.Sprintf("All Changes (%d files)", len(chosen))
		default:
			title = fmt.Sprintf("%d files selected", len(chosen))
		}
		repo, branchBase := t.repo, t.left
		return func() func() {
			left := branchBase
			if left == "" {
				left = "HEAD"
				if git.Head(repo) == "" {
					left = git.EmptyTree
				}
			}
			text, err := git.Diff(repo, left, git.WorkingTree, chosen)
			return func() {
				switch {
				case err != nil:
					t.branchError.SetTooltipText(err.Error())
					t.branchError.SetVisible(branchBase != "")
					t.diff.ShowMessage(title, err.Error())
				case text == "" && branchBase != "":
					t.diff.ShowMessage(title, "No net branch changes")
				default:
					adds, dels := totals(chosen)
					path := ""
					if len(chosen) == 1 {
						path = chosen[0].Path
					}
					t.diff.ShowDiff(title, text, adds, dels, path)
				}
			}
		}
	})
}

// discover looks up the branch's PR; on the base branch, the user's latest PR.
func (t *PublishTab) discover(branch string) {
	onBase := branch == t.baseBranch()
	if onBase {
		t.branch.SetPlaceholderText("Derived from title (on main)")
	} else {
		t.branch.SetPlaceholderText("Current: " + branch)
	}
	t.lookups++
	lookup, repo := t.lookups, t.repo
	go func() {
		var prs []struct {
			Number int    `json:"number"`
			Title  string `json:"title"`
			Body   string `json:"body"`
			URL    string `json:"url"`
			State  string `json:"state"`
		}
		var err error
		if onBase {
			err = ghJSON(repo, 10*time.Second, &prs, "pr", "list", "--state", "all", "--author", "@me", "--limit", "1", "--json", "number,title,url,state")
			if err == nil && len(prs) == 0 {
				err = ghJSON(repo, 10*time.Second, &prs, "pr", "list", "--state", "all", "--limit", "1", "--json", "number,title,url,state")
			}
		} else {
			err = ghJSON(repo, 10*time.Second, &prs, "pr", "list", "--head", branch, "--state", "all", "--limit", "1", "--json", "number,title,body,url,state")
		}
		glib.IdleAdd(func() {
			if lookup != t.lookups || branch != t.context {
				return
			}
			switch {
			case err != nil:
				t.clearPR()
				t.showBanner("PR status unavailable", err.Error())
			case len(prs) == 0:
				t.clearPR()
			default:
				pr := prs[0]
				if p, ok := t.pending(); ok && (pr.State == "MERGED" || pr.State == "CLOSED") && p.Branch == branch &&
					!t.term.Runner.Running() {
					// The saved publish ended with its PR; the form returns to new work.
					t.completePending(p)
					t.Refresh()
					return
				}
				// The base branch's latest PR is shown for its checks; it is not this branch's PR, so
				// it does not name the PR or fill the body. GitHub's search lists a new PR seconds
				// late, so a PR the publish just opened stays over an older one found.
				if onBase && pr.Number < t.checks.Number {
					return
				}
				if !onBase {
					t.setPRLabel(pr.Title)
					if _, _, hasBody := git.Draft(t.repo, branch); !hasBody && !t.body.Buffer().Modified() {
						t.setBody(pr.Body, false)
					}
				}
				t.showBanner(bannerTitle(pr.Number, pr.State, pr.Title), "")
				// A PR picked on the checks page stays shown.
				if t.checks.Number == 0 || t.checks.Number == t.found {
					t.checks.SetPR(pr.Number, pr.Title, pr.URL, pr.State)
				}
				t.found = pr.Number
			}
		})
	}()
}

func bannerTitle(number int, state, title string) string {
	text := fmt.Sprintf("Pull Request #%d", number)
	if state != "" {
		text += " (" + capitalize(state) + ")"
	}
	if title != "" {
		text += ": " + title
	}
	return text
}

func (t *PublishTab) showBanner(text, tooltip string) {
	if tooltip == "" {
		tooltip = text
	}
	t.bannerText.SetText(text)
	t.bannerText.SetTooltipText(tooltip)
	t.banner.SetVisible(true)
}

// clearPR forgets the branch's PR, and the checks forget it too unless another PR was picked; a
// saved draft still names it.
func (t *PublishTab) clearPR() {
	t.banner.SetVisible(false)
	if t.checks.Number == t.found {
		t.checks.Clear()
	}
	t.found = 0
	t.setPRLabel(t.draftTitle)
}

func (t *PublishTab) setPRLabel(title string) {
	t.prLabel.SetText("PR: " + title)
	t.prLabel.SetTooltipText(title)
	t.prLabel.SetVisible(title != "")
}

// showLog shows the Terminal Log page.
func (t *PublishTab) showLog() { t.bottom.SetCurrentPage(t.bottom.PageNum(t.term.Root)) }

// prTitle is the PR's known title, or "".
func (t *PublishTab) prTitle() string {
	if !t.prLabel.Visible() {
		return ""
	}
	return strings.TrimPrefix(t.prLabel.Text(), "PR: ")
}

func (t *PublishTab) currentBranch() string {
	if branch := strings.TrimSpace(t.branch.Text()); branch != "" {
		return branch
	}
	return git.CurrentBranch(t.repo)
}

func (t *PublishTab) baseBranch() string {
	if base := strings.TrimSpace(t.base.Text()); base != "" {
		return base
	}
	return git.DefaultBranch(t.repo)
}

func (t *PublishTab) bodyText() string {
	buffer := t.body.Buffer()
	return buffer.Text(buffer.StartIter(), buffer.EndIter(), false)
}

// setBody fills the body; text the app loads counts as unedited, so it is not sent.
func (t *PublishTab) setBody(text string, modified bool) {
	t.body.Buffer().SetText(text)
	t.body.Buffer().SetModified(modified)
}

func (t *PublishTab) form() publishForm {
	return publishForm{
		Branch: strings.TrimSpace(t.branch.Text()), Base: strings.TrimSpace(t.base.Text()),
		Title: strings.TrimSpace(t.title.Text()), Body: t.bodyText(), BodyModified: t.body.Buffer().Modified(),
		AutoMerge: t.autoMerge.Active(), Full: t.checkMode.Selected() == 1, Instant: t.checkMode.Selected() == 2,
	}
}

func (t *PublishTab) restoreForm() {
	p, ok := t.pending()
	if !ok {
		return
	}
	t.branch.SetText(p.Branch)
	if p.Base != "" {
		t.base.SetText(p.Base)
		t.lastBase = p.Base
	}
	t.title.SetText(p.Title)
	t.setBody(p.Body, p.BodyModified)
	t.autoMerge.SetActive(p.AutoMerge)
	switch {
	case p.Full:
		t.checkMode.SetSelected(1)
	case p.Instant:
		t.checkMode.SetSelected(2)
	default:
		t.checkMode.SetSelected(0)
	}
}

func (t *PublishTab) pending() (pendingPublish, bool) {
	var p pendingPublish
	return p, config.Get(pendingKey, &p) && p.RepoPath == t.repo
}

// jobID names the slot's shown job the way rufin_publish_pending records it.
func (t *PublishTab) jobID() string {
	if t.term.Runner.Path == "" {
		return ""
	}
	return filepath.Base(filepath.Dir(t.term.Runner.Path))
}

// resumable reports a saved publish for the shown job that the form still describes.
func (t *PublishTab) resumable() (pendingPublish, bool) {
	p, ok := t.pending()
	return p, ok && p.JobID == t.jobID() && p.publishForm == t.form()
}

func (t *PublishTab) completePending(p pendingPublish) {
	config.Set(pendingKey, nil)
	if strings.TrimSpace(t.branch.Text()) == p.Branch {
		t.branch.SetText("")
	}
	if strings.TrimSpace(t.title.Text()) == p.Title {
		t.title.SetText("")
	}
	if t.bodyText() == p.Body {
		t.setBody("", false)
	}
}

func (t *PublishTab) updateButton() {
	b := t.action
	b.SetSensitive(true)
	_, resumable := t.resumable()
	switch {
	case t.term.Runner.Running():
		b.SetLabel("Publishing…")
		b.SetSensitive(false)
	case resumable:
		b.SetLabel("Resume PR")
	default:
		b.SetLabel("Publish PR")
	}
}

// showStage picks the output page once per stage: the terminal for local work and failures, the
// checks for remote progress. A page the user picked stays until the stage changes.
func (t *PublishTab) showStage(stage string, force bool) {
	if force || stage != t.stage {
		t.stage = stage
		if stage == "remote" {
			t.bottom.SetCurrentPage(0)
		} else {
			t.showLog()
		}
	}
}

func (t *PublishTab) clicked() {
	switch p, resumable := t.resumable(); {
	case resumable:
		t.resume(p)
	default:
		t.publish()
	}
}

// helper is the publish command without its options: this program's publish.
func (t *PublishTab) helper() ([]string, bool) {
	self, err := os.Executable()
	if err != nil {
		alert(t.Root, "Publish", err.Error())
		return nil, false
	}
	return []string{self, "publish"}, true
}

func (t *PublishTab) publish() {
	helper, ok := t.helper()
	if !ok {
		return
	}
	f := t.form()
	f.Base = t.baseBranch()
	checked := t.files.Checked()
	session, mine := t.session(), t.sessionFiles()
	partial := len(checked) > 0 && len(checked) < len(mine)
	// Nothing checked publishes every file the picked session wrote in; only its hunks go.
	selected := checked
	if len(selected) == 0 {
		selected = mine
	}
	if len(t.working) > 0 && len(selected) == 0 {
		alert(t.Root, "Publish", "No session's edits are picked. Pick the session whose edits to publish; take other edits into it first.")
		return
	}
	if len(t.working) > 0 && f.Title == "" {
		alert(t.Root, "Commit Subject", "Enter a subject for the changes being committed.")
		return
	}
	if f.Branch == "" {
		cmd := exec.Command(helper[0], helper[1], "--base", f.Base, "--print-branch", f.Title)
		cmd.Dir = t.repo
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			alert(t.Root, "Publish Branch", strings.TrimSpace(stderr.String()))
			return
		}
		f.Branch = strings.TrimSpace(string(out))
	}

	args := []string{"--base", f.Base}
	if f.Branch != "" {
		args = append(args, "--branch", f.Branch)
	}
	env := map[string]string{}
	if f.BodyModified {
		args = append(args, "--body", f.Body)
	}
	if f.Full {
		args = append(args, "--full")
	}
	if f.Instant {
		args = append(args, "--instant")
	}
	if !f.AutoMerge {
		args = append(args, "--no-auto-merge")
	}
	retry := slices.Clone(args)
	if len(selected) > 0 {
		args = append(args, "--session", session.ID)
	}
	prTitle := t.prTitle()
	if f.Title != "" && (len(t.working) > 0 || prTitle == "") {
		args = append(args, f.Title)
	}
	args = append(args, selected...)

	shownTitle, commit := f.Title, "Retry existing commits"
	if prTitle != "" {
		shownTitle = prTitle
	} else if shownTitle == "" {
		shownTitle = "(saved draft or existing PR)"
	}
	if len(t.working) > 0 {
		commit = f.Title
	}
	files := fmt.Sprintf("All %d files", len(selected))
	if partial {
		files = fmt.Sprintf("%d of %d files", len(checked), len(mine))
	}
	details := []detail{{"Branch Target", f.Branch + " → " + f.Base}, {"PR Title", shownTitle}, {"Commit", commit}}
	if session != nil && len(selected) > 0 {
		details = append(details, detail{"Session", session.Title + ", its hunks only"})
	}
	details = append(details, detail{"Files Included", files})
	localChecks := "Focused"
	if f.Full {
		localChecks = "Full"
	} else if f.Instant {
		localChecks = "None"
	}
	autoMerge := "Disabled"
	if f.AutoMerge {
		autoMerge = "Merge Queue"
	}
	details = append(details, detail{"Auto-merge", autoMerge}, detail{"Local Checks", localChecks})
	confirm(t.Root, "Publish Pull Request", details, "PR Description Preview:", f.Body, "Publish PR", func() {
		t.branch.SetText(f.Branch)
		head, _ := git.Run(t.repo, "rev-parse", "HEAD")
		p := pendingPublish{RepoPath: t.repo, publishForm: f, Args: args, RetryArgs: retry, Env: env, Paths: selected, HeadBefore: head}
		t.start(helper, p.Args, p)
	})
}

// resume continues a saved publish, reusing its commit when the branch already has it.
func (t *PublishTab) resume(p pendingPublish) {
	if t.term.Runner.Running() {
		return
	}
	helper, ok := t.helper()
	if !ok {
		return
	}
	ref := "refs/heads/" + p.Branch
	head, _ := git.Run(t.repo, "rev-parse", "--verify", ref)
	committed := false
	if head != "" && p.Title != "" && head != p.HeadBefore {
		if _, err := git.Run(t.repo, "merge-base", "--is-ancestor", p.HeadBefore, head); err == nil {
			subjects, _ := git.Run(t.repo, "log", "--format=%s", p.HeadBefore+".."+head)
			committed = slices.Contains(strings.Split(subjects, "\n"), p.Title)
		} else {
			subject, _ := git.Run(t.repo, "log", "-1", "--format=%s", ref)
			committed = subject == p.Title
		}
	}
	args := p.Args
	if committed {
		args = p.RetryArgs
	}
	commit := p.Title
	switch {
	case slices.Equal(args, p.RetryArgs):
		commit = "Use the commit already on this branch"
	case commit == "":
		commit = "Saved changes"
	}
	branch := p.Branch
	if branch == "" {
		branch = git.CurrentBranch(t.repo)
	}
	preview := ""
	if p.BodyModified {
		preview = p.Body
	}
	details := []detail{{"Branch", branch}, {"Commit", commit}, {"Action", "Continue publishing this branch and run its checks again"}}
	confirm(t.Root, "Resume Pull Request", details, "PR Description Preview:", preview, "Resume PR", func() {
		t.start(helper, args, p)
	})
}

// start publishes now and saves the publish, so it can resume.
func (t *PublishTab) start(helper, args []string, p pendingPublish) {
	t.banner.SetVisible(false)
	t.term.Clear()
	t.term.SetLabel("Publishing PR")
	t.submitted = p.publishForm
	p.JobID = ""
	config.Set(pendingKey, p)
	t.term.Runner.Start(append(slices.Clone(helper), args...), p.Env)
}

func (t *PublishTab) started() {
	t.published, t.partial = 0, ""
	t.showStage("local", true)
	if p, ok := t.pending(); ok {
		p.JobID = t.jobID()
		config.Set(pendingKey, p)
	}
	t.updateButton()
}

func (t *PublishTab) restored(record daemon.Record, running, _ bool) {
	if p, ok := t.pending(); ok && p.JobID == t.jobID() && !running && record.ExitCode != nil && *record.ExitCode == 0 {
		// The publish completed while the window was closed.
		t.completePending(p)
		t.Refresh()
	}
	if running {
		t.showStage("local", false)
	}
	t.updateButton()
}

func (t *PublishTab) finished(code int, record daemon.Record) {
	p, ok := t.pending()
	if code != 0 || record.Stopped {
		t.showStage("failed", false)
	} else {
		t.checks.Refresh()
	}
	body := t.bodyText()
	_, draftBody, hasDraftBody := git.Draft(t.repo, t.currentBranch())
	if (code == 0 && body == t.submitted.Body) || (hasDraftBody && draftBody == body) {
		t.body.Buffer().SetModified(false)
	}
	if code == 0 {
		if t.submitted.Title == strings.TrimSpace(t.title.Text()) {
			t.title.SetText("")
		}
		if ok {
			t.completePending(p)
		}
		if body == t.submitted.Body {
			t.setBody("", false)
		}
	}
	t.Refresh()
}

// output follows the publish's live output: the branch it publishes and the PR it opens.
func (t *PublishTab) output(text string, replaying bool) {
	if replaying && !t.term.Runner.Running() {
		return
	}
	t.partial += text
	end := strings.LastIndexByte(t.partial, '\n')
	if end < 0 {
		return
	}
	lines := strings.Split(t.partial[:end], "\n")
	t.partial = t.partial[end+1:]
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if branch, ok := strings.CutPrefix(line, "Publishing branch: "); ok {
			t.publishingBranch(branch)
		}
		m := prURL.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		number, _ := strconv.Atoi(m[1])
		if published := publishedLine.FindStringSubmatch(line); line == m[0] || published != nil && published[1] == m[0] {
			t.published = number
		}
		t.showBanner(fmt.Sprintf("Pull Request #%d", number), "")
		title := t.prTitle()
		if title == "" {
			title = strings.TrimSpace(t.title.Text())
		}
		t.checks.SetPR(number, title, m[0], "OPEN")
	}
}

// publishingBranch records the branch the publish chose, so a resume targets it.
func (t *PublishTab) publishingBranch(branch string) {
	p, ok := t.pending()
	if !ok || p.JobID != t.jobID() {
		return
	}
	previous := p.Branch
	p.Branch = branch
	for _, args := range []*[]string{&p.Args, &p.RetryArgs} {
		if i := slices.Index(*args, "--branch"); i >= 0 && i+1 < len(*args) {
			(*args)[i+1] = branch
		} else {
			*args = append([]string{"--branch", branch}, *args...)
		}
	}
	config.Set(pendingKey, p)
	if strings.TrimSpace(t.branch.Text()) == previous {
		t.branch.SetText(branch)
	}
}
