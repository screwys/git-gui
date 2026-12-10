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
	queue  *listGroup

	branches, workspaces *listGroup
	runs                 map[string]*jobPage // the Run pages by checkout path

	branch, base, title  *gtk.Entry
	body                 *gtk.TextView
	prLabel, branchError *gtk.Label
	autoMerge, full      *gtk.CheckButton
	instant              *gtk.CheckButton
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
	t := &PublishTab{repo: repo, files: NewFileList("Publish PR", true), diff: NewDiffView(repo),
		term: NewTerminal(repo, "publish", "publish"), checks: NewChecksView(repo), queue: newListGroup("Queue"),
		branches: newListGroup("Open Branches"), workspaces: newListGroup("Run the App"), runs: map[string]*jobPage{}}
	// The session and its files fill the top of the left side; the forms below scroll in a pane
	// of their own, so a group appearing or growing there never moves the file list.
	top := gtk.NewBox(gtk.OrientationVertical, 8)
	forms := gtk.NewBox(gtk.OrientationVertical, 8)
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
	top.Append(row("Session:", t.sessionPick))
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

	branchGroup := group("Branch Options")
	t.branch = gtk.NewEntry()
	t.base = gtk.NewEntry()
	t.base.SetText(git.DefaultBranch(repo))
	t.base.SetWidthChars(8)
	branchRow := row("Branch:", t.branch)
	branchRow.Append(gtk.NewLabel("Base:"))
	branchRow.Append(t.base)
	branchGroup.Append(branchRow)
	forms.Append(branchGroup)

	details := group("Pull Request Details")
	t.prLabel = gtk.NewLabel("")
	t.prLabel.SetXAlign(0)
	t.prLabel.SetWrap(true)
	t.prLabel.SetVisible(false)
	t.title = gtk.NewEntry()
	t.title.SetPlaceholderText("e.g. ui/player: add a sleep timer")
	t.title.SetTooltipText("The first commit names the PR. Follow-up commits keep the PR title. Leave empty to retry existing commits.")
	titleRow := row("Commit:", t.title)
	t.body = gtk.NewTextView()
	t.body.SetWrapMode(gtk.WrapWordChar)
	t.body.SetTopMargin(6)
	t.body.SetLeftMargin(6)
	bodyScroll := gtk.NewScrolledWindow()
	bodyScroll.SetChild(t.body)
	bodyScroll.SetMinContentHeight(50)
	bodyScroll.AddCSSClass("card")
	// GtkTextView has no placeholder; a label shows through while the body is empty.
	placeholder := gtk.NewLabel("Description (optional markdown)...")
	placeholder.AddCSSClass("dim")
	placeholder.SetHAlign(gtk.AlignStart)
	placeholder.SetVAlign(gtk.AlignStart)
	placeholder.SetMarginStart(8)
	placeholder.SetMarginTop(6)
	placeholder.SetCanTarget(false)
	bodyBox := gtk.NewOverlay()
	bodyBox.SetChild(bodyScroll)
	bodyBox.AddOverlay(placeholder)
	details.Append(t.prLabel)
	details.Append(titleRow)
	details.Append(bodyBox)
	forms.Append(details)

	options := group("Options")
	t.autoMerge = gtk.NewCheckButtonWithLabel("Auto-merge")
	t.autoMerge.SetActive(appConfig.DefaultAutoMerge)
	t.full = gtk.NewCheckButtonWithLabel("Full checks (--full)")
	t.full.SetTooltipText("Run the full check command instead of the focused checks")
	options.Append(t.autoMerge)
	t.instant = gtk.NewCheckButtonWithLabel("No checks (--instant)")
	t.instant.SetTooltipText("Commit and publish without formatting, generation or local checks")
	// A publish takes one check mode.
	for _, pair := range [][2]*gtk.CheckButton{{t.full, t.instant}, {t.instant, t.full}} {
		pair[0].ConnectToggled(func() {
			if pair[0].Active() {
				pair[1].SetActive(false)
			}
		})
	}
	options.Append(t.full)
	options.Append(t.instant)
	forms.Append(options)
	forms.Append(t.queue.Root)
	forms.Append(t.branches.Root)
	forms.Append(t.workspaces.Root)

	formsScroll := gtk.NewScrolledWindow()
	formsScroll.SetChild(forms)
	formsScroll.SetPolicy(gtk.PolicyNever, gtk.PolicyAutomatic)
	formsScroll.SetMinContentHeight(200)
	left := gtk.NewPaned(gtk.OrientationVertical)
	margins(left, 8)
	left.SetStartChild(top)
	left.SetEndChild(formsScroll)
	left.SetShrinkStartChild(false)
	left.SetShrinkEndChild(false)
	left.SetResizeEndChild(false)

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
	t.bottom.AppendPage(t.term.Root, gtk.NewLabel("Terminal Log"))
	t.term.OnShow = func() { t.bottom.SetCurrentPage(1) }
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
	t.files.Button.ConnectClicked(t.clicked)
	t.diff.OnSaved = func(path string) { t.RefreshFiles(); t.showFiles([]string{path}) }
	whenEdited(t.branch, &t.lastBranch, t.Refresh)
	whenEdited(t.base, &t.lastBase, t.RefreshFiles)
	t.lastBase = strings.TrimSpace(t.base.Text())
	for _, entry := range []*gtk.Entry{t.branch, t.base, t.title} {
		entry.ConnectChanged(t.updateButton)
	}
	t.body.Buffer().ConnectChanged(func() {
		placeholder.SetVisible(t.body.Buffer().CharCount() == 0)
		t.updateButton()
	})
	for _, check := range []*gtk.CheckButton{t.autoMerge, t.full, t.instant} {
		check.ConnectToggled(t.updateButton)
	}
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

// showQueue lists the checkout's queued publishes, each with what it waits for and a Cancel
// button that takes it out of the queue; its edits stay here.
func (t *PublishTab) showQueue(state daemon.State) {
	cwd := t.repo
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = real
	}
	var waiting []*daemon.Schedule
	for _, s := range state.Schedules {
		if s.Branch != "" && s.Job.Cwd == cwd && s.Status == "waiting" {
			waiting = append(waiting, s)
		}
	}
	var shown strings.Builder
	for _, s := range waiting {
		fmt.Fprintf(&shown, "%s %s %s\n", s.ID, s.Branch, s.Message)
	}
	t.queue.set(shown.String(), func() {
		for _, s := range waiting {
			label := gtk.NewLabel(s.Branch + ": " + s.Message)
			label.SetXAlign(0)
			label.SetHExpand(true)
			label.SetWrap(true)
			label.SetWrapMode(pango.WrapWordChar)
			label.AddCSSClass("modified")
			cancel := gtk.NewButtonWithLabel("Cancel")
			cancel.AddCSSClass("flat")
			id := s.ID
			cancel.ConnectClicked(func() {
				if _, err := client.Request(daemon.Request{Op: "cancel", ID: id}); err != nil {
					alert(t.Root, "Cancel Queued Publish", err.Error())
				}
			})
			line := gtk.NewBox(gtk.OrientationHorizontal, 6)
			line.Append(label)
			line.Append(cancel)
			t.queue.rows.Append(line)
		}
	})
	t.queue.Root.SetVisible(len(waiting) > 0)
}

// listGroup is a titled section whose rows are replaced as a whole when what they show changes.
type listGroup struct {
	Root, rows *gtk.Box
	shown      string
}

func newListGroup(title string) *listGroup {
	g := &listGroup{Root: group(title), rows: gtk.NewBox(gtk.OrientationVertical, 4)}
	g.Root.Append(g.rows)
	return g
}

// set rebuilds the rows with build unless shown, which sums them up, is what they show already.
func (g *listGroup) set(shown string, build func()) {
	if shown == g.shown {
		return
	}
	g.shown = shown
	for child := g.rows.FirstChild(); child != nil; child = g.rows.FirstChild() {
		g.rows.Remove(child)
	}
	build()
}

// listRow is a row of a list group: its text, with details dimmed after it, and a button.
func listRow(text, details, tooltip string, button *gtk.Button) *gtk.Box {
	label := gtk.NewLabel(text)
	label.SetXAlign(0)
	label.SetEllipsize(3)
	label.SetTooltipText(tooltip)
	line := gtk.NewBox(gtk.OrientationHorizontal, 6)
	line.Append(label)
	if details != "" {
		dim := gtk.NewLabel(details)
		dim.AddCSSClass("dim")
		dim.SetXAlign(0)
		dim.SetEllipsize(3)
		dim.SetTooltipText(tooltip)
		line.Append(dim)
	}
	spacer := gtk.NewBox(gtk.OrientationHorizontal, 0)
	spacer.SetHExpand(true)
	button.AddCSSClass("flat")
	line.Append(spacer)
	line.Append(button)
	return line
}

// showBranches lists the checkout's open branches, each with a button that targets it, and the
// checkouts the app can run from: this one and each session workspace.
func (t *PublishTab) showBranches(open, parked []publish.Branch, workspaces []string) {
	t.branches.set(fmt.Sprint(open, parked), func() {
		for _, b := range open {
			state := "prepared, not pushed"
			switch {
			case b.Queued():
				state = "queued behind " + strings.Join(b.Behind, ", ")
			case b.Pushed:
				state = "published"
			}
			use := gtk.NewButtonWithLabel("Use")
			use.SetTooltipText("Publish to this branch")
			name := b.Name
			use.ConnectClicked(func() {
				t.branch.SetText(name)
				t.Refresh()
			})
			t.branches.rows.Append(listRow(b.Name, state+" · "+fileCount(b.Files), strings.Join(b.Files, "\n"), use))
		}
		for _, b := range parked {
			unpark := gtk.NewButtonWithLabel("Unpark")
			unpark.SetTooltipText("Put its edits back into the shared checkout, uncommitted")
			name := b.Name
			unpark.ConnectClicked(func() {
				unpark.SetSensitive(false)
				go func() {
					err := publish.Unpark(t.repo, name)
					glib.IdleAdd(func() {
						if err != nil {
							alert(t.Root, "Unpark Failed", err.Error())
						}
						t.Refresh()
					})
				}()
			})
			t.branches.rows.Append(listRow(b.Name, "parked · "+fileCount(b.Files), strings.Join(b.Files, "\n"), unpark))
		}
	})
	t.branches.Root.SetVisible(len(open)+len(parked) > 0)

	checkouts := [][2]string{{"Shared checkout", t.repo}}
	live := map[string]bool{t.repo: true}
	for _, name := range workspaces {
		path := publish.WorkspacePath(t.repo, name)
		checkouts = append(checkouts, [2]string{"Workspace " + name, path})
		live[path] = true
	}
	for path := range t.runs {
		if !live[path] {
			t.closeRun(path) // its workspace was removed
		}
	}
	t.workspaces.set(fmt.Sprint(checkouts), func() {
		for _, checkout := range checkouts {
			run := gtk.NewButtonWithLabel("Run")
			run.SetTooltipText("Build the devel app from here and replace the running one once it builds, as the r command does")
			title, path := checkout[0], checkout[1]
			run.ConnectClicked(func() { t.run(title, path) })
			t.workspaces.rows.Append(listRow(title, "", path, run))
		}
	})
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
	t.bottom.SetCurrentPage(1)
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
	t.showBranches(r.open, r.parked, r.workspaces)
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
				t.checks.SetPR(pr.Number, pr.Title, pr.URL, pr.State)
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

// clearPR forgets the branch's PR; a saved draft still names it.
func (t *PublishTab) clearPR() {
	t.banner.SetVisible(false)
	t.checks.Clear()
	t.setPRLabel(t.draftTitle)
}

func (t *PublishTab) setPRLabel(title string) {
	t.prLabel.SetText("PR: " + title)
	t.prLabel.SetVisible(title != "")
}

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
		AutoMerge: t.autoMerge.Active(), Full: t.full.Active(), Instant: t.instant.Active(),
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
	t.full.SetActive(p.Full)
	t.instant.SetActive(p.Instant)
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
	b := t.files.Button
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
			t.bottom.SetCurrentPage(1)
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
