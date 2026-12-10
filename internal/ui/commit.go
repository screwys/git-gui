package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/diamondburned/gotk4/pkg/gtk/v4"

	"github.com/screwys/git-gui/internal/daemon"
	"github.com/screwys/git-gui/internal/git"
)

// CommitTab commits checked files and pushes them, rebasing onto origin first.
type CommitTab struct {
	Root     *gtk.Paned
	repo     string
	files    *FileList
	diff     *DiffView
	term     *Terminal
	summary  *gtk.Entry
	body     *gtk.TextView
	action   *gtk.Button
	push     *gtk.CheckButton
	amend    *gtk.CheckButton
	skipHook *gtk.CheckButton
	working  []git.File
	subject  string // the last package-edit subject filled in

	reads, diffs loader // the working tree's reads and the diff's
}

// NewCommitTab builds the tab for repo.
func NewCommitTab(repo string) *CommitTab {
	t := &CommitTab{repo: repo, files: NewFileList(true), diff: NewDiffView(repo), term: NewTerminal(repo, "commit", "")}
	// The files take the free height; the composer below keeps one height.
	top := gtk.NewBox(gtk.OrientationVertical, 8)
	margins(top, 8)
	top.SetVExpand(true)
	top.Append(t.files.Root)
	form := composer()
	t.summary = gtk.NewEntry()
	t.summary.SetTooltipText("The commit's subject; empty uses the one shown")
	var body gtk.Widgetter
	t.body, body = textArea("Description (optional)…")
	t.push = gtk.NewCheckButtonWithLabel("Push")
	t.push.SetTooltipText("Push to origin upon commit, rebasing onto it first")
	t.push.SetActive(true)
	t.amend = gtk.NewCheckButtonWithLabel("Amend")
	t.amend.SetTooltipText("Amend the last commit (--amend)")
	t.skipHook = gtk.NewCheckButtonWithLabel("Skip pre-push")
	t.skipHook.SetTooltipText("Bypass git pre-push hook checks with --no-verify")
	t.action = actionButton("Commit & Push", "Commit", "Push")
	t.action.SetTooltipText("Commit selected changes and push to origin")
	actionRow := gtk.NewBox(gtk.OrientationHorizontal, 8)
	actionRow.Append(t.push)
	actionRow.Append(t.amend)
	actionRow.Append(t.skipHook)
	actionRow.Append(spacer())
	actionRow.Append(t.action)
	form.Append(t.summary)
	form.Append(body)
	form.Append(actionRow)
	left := gtk.NewBox(gtk.OrientationVertical, 0)
	left.Append(top)
	left.Append(form)

	right := gtk.NewPaned(gtk.OrientationVertical)
	margins(right, 8)
	right.SetStartChild(t.diff.Root)
	right.SetEndChild(t.term.Root)
	right.SetPosition(420)
	t.Root = split(left, right)

	t.files.OnActivate = func(path string) { t.showFiles([]string{path}) }
	t.files.OnView = func(paths []string) { t.showFiles(paths) }
	t.files.OnChecked = t.updateButton
	t.action.ConnectClicked(t.run)
	// Enter in Summary opens the confirmation, whose default response a second Enter picks.
	t.summary.ConnectActivate(t.run)
	t.push.ConnectToggled(t.updateButton)
	t.amend.ConnectToggled(func() {
		if t.amend.Active() && t.summary.Text() == "" {
			message, _ := git.Run(repo, "log", "-1", "--pretty=%B")
			title, rest, _ := strings.Cut(strings.TrimSpace(message), "\n")
			t.summary.SetText(title)
			t.body.Buffer().SetText(strings.TrimSpace(rest))
		}
		t.updateButton()
	})
	t.diff.OnSaved = func(path string) { t.Refresh(); t.showFiles([]string{path}) }
	t.term.OnStarted = t.updateButton
	t.term.OnRestored = func(daemon.Record, bool, bool) { t.updateButton() }
	t.term.OnFinished = func(code int, _ daemon.Record) {
		if code == 0 {
			t.summary.SetText("")
			t.body.Buffer().SetText("")
			t.amend.SetActive(false)
		}
		t.Refresh()
	}
	t.term.Attach()
	return t
}

// FillSubject puts a package edit's commit subject in Summary, unless the user wrote another.
func (t *CommitTab) FillSubject(subject string) {
	if text := t.summary.Text(); text == "" || text == t.subject {
		t.summary.SetText(subject)
	}
	t.subject = subject
	t.Refresh()
}

// Refresh reloads the working tree.
func (t *CommitTab) Refresh() {
	t.term.Attach()
	t.reads.run(func() func() func() {
		repo := t.repo
		return func() func() {
			files, err := git.Compare(repo, headOrEmpty(repo), git.WorkingTree, true)
			return func() { t.showRead(files, err) }
		}
	})
}

func (t *CommitTab) showRead(files []git.File, err error) {
	if err != nil {
		t.diff.ShowMessage("Status unavailable", err.Error())
		return
	}
	t.working = files
	t.files.SetFiles(files, nil)
	t.updateButton()
	switch current := t.diff.CurrentPath(); {
	case current != "" && t.listed(current):
		t.showFiles([]string{current})
	case len(t.files.Checked()) == 1:
		t.showFiles(t.files.Checked())
	case len(files) == 0:
		t.diff.ShowMessage("Clean working tree", "Clean working tree")
	default:
		t.showFiles(t.files.Checked())
	}
}

// headOrEmpty is HEAD, or the empty tree before the first commit.
func headOrEmpty(repo string) string {
	if git.Head(repo) == "" {
		return git.EmptyTree
	}
	return "HEAD"
}

func (t *CommitTab) listed(path string) bool {
	for _, f := range t.working {
		if f.Path == path {
			return true
		}
	}
	return false
}

func (t *CommitTab) showFiles(paths []string) {
	t.diffs.run(func() func() func() {
		chosen := pick(t.working, paths)
		all := len(chosen) == len(t.working)
		repo := t.repo
		return func() func() {
			text, err := git.Diff(repo, headOrEmpty(repo), git.WorkingTree, chosen)
			return func() {
				adds, dels := totals(chosen)
				switch {
				case err != nil:
					t.diff.ShowMessage("Diff unavailable", err.Error())
				case len(chosen) == 1:
					t.diff.ShowDiff(chosen[0].Path, text, adds, dels, chosen[0].Path)
				case len(chosen) == 0:
					t.diff.ShowMessage("No changes selected", "")
				case all:
					t.diff.ShowDiff(fmt.Sprintf("All Changes (%d files)", len(chosen)), text, adds, dels, "")
				default:
					t.diff.ShowDiff(fmt.Sprintf("%d files selected", len(chosen)), text, adds, dels, "")
				}
			}
		}
	})
}

func (t *CommitTab) updateButton() {
	t.skipHook.SetSensitive(t.push.Active())
	label := "Commit"
	if t.push.Active() {
		label = "Push"
		if len(t.working) > 0 || t.amend.Active() {
			label = "Commit & Push"
		}
	}
	t.action.SetLabel(label)
	t.action.SetSensitive(!t.term.Runner.Running())
	t.summary.SetPlaceholderText(defaultSummary(pick(t.working, t.files.Checked())))
}

// defaultSummary is the subject used when Summary is left empty, worded as GitHub words its
// own: "Update main.go", "Create a.go and b.go", "Update a.go, b.go and 3 more files".
func defaultSummary(files []git.File) string {
	if len(files) == 0 {
		return ""
	}
	verbs := map[string]string{"A": "Create", "U": "Create", "D": "Delete", "R": "Rename"}
	verb := verbs[files[0].Status]
	for _, f := range files {
		if verbs[f.Status] != verb {
			verb = ""
		}
	}
	if verb == "" {
		verb = "Update"
	}
	if len(files) == 1 && verb == "Rename" {
		return "Rename " + filepath.Base(files[0].OldPath) + " to " + filepath.Base(files[0].Path)
	}
	var names []string
	for _, f := range files {
		names = append(names, filepath.Base(f.Path))
	}
	switch {
	case len(names) == 1:
		return verb + " " + names[0]
	case len(names) <= 3:
		return verb + " " + strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
	default:
		return fmt.Sprintf("%s %s and %d more files", verb, strings.Join(names[:2], ", "), len(names)-2)
	}
}

func (t *CommitTab) run() {
	parent := t.Root
	if t.term.Runner.Running() {
		alert(parent, "Running", "A git operation is already in progress.")
		return
	}
	checked := t.files.Checked()
	summary := strings.TrimSpace(t.summary.Text())
	buffer := t.body.Buffer()
	description := strings.TrimSpace(buffer.Text(buffer.StartIter(), buffer.EndIter(), false))
	amend, push := t.amend.Active(), t.push.Active()
	if len(checked) > 0 && summary == "" && !amend {
		summary = defaultSummary(pick(t.working, checked))
	}
	if len(checked) == 0 && !amend && (len(t.working) > 0 || !push) {
		alert(parent, "No Files Selected", "Please select at least one file to commit.")
		return
	}
	branch := git.CurrentBranch(t.repo)
	var steps []string
	committing := len(checked) > 0 || amend
	if committing {
		if len(checked) > 0 {
			// A deletion git already staged is in neither the index nor the tree, so git add
			// rejects its path; git rm --cached stages a deletion either way.
			var deleted, rest []string
			for _, f := range pick(t.working, checked) {
				if f.Status == "D" {
					deleted = append(deleted, f.Path)
				} else {
					rest = append(rest, f.Path)
				}
			}
			if len(deleted) > 0 {
				steps = append(steps, shellJoin(append([]string{"git", "rm", "--cached", "--ignore-unmatch", "-q", "--"}, deleted...)))
			}
			if len(rest) > 0 {
				steps = append(steps, shellJoin(append([]string{"git", "add", "--"}, rest...)))
			}
		} else {
			steps = append(steps, "git add -A")
		}
		commit := []string{"git", "commit"}
		if amend {
			commit = append(commit, "--amend")
		}
		if summary != "" {
			message := summary
			if description != "" {
				message += "\n\n" + description
			}
			commit = append(commit, "-m", message)
		} else {
			commit = append(commit, "--no-edit")
		}
		steps = append(steps, shellJoin(commit))
	}
	if push {
		self, _ := os.Executable()
		command := []string{self, "push", branch}
		if t.skipHook.Active() {
			command = append(command, "--skip-hook")
		}
		steps = append(steps, shellJoin(command))
	}
	action := t.action.Label()
	title := summary
	switch {
	case title == "" && committing:
		title = "(keep existing)"
	case !committing:
		title = "Push existing commits"
	}
	files := fmt.Sprintf("%d of %d files", len(checked), len(t.working))
	if len(checked) == len(t.working) {
		files = fmt.Sprintf("All %d files", len(checked))
	}
	pushing := "No (local commit only)"
	if push {
		pushing = "Yes (origin/" + branch + ")"
	}
	details := []detail{{"Current Branch", branch}, {"Commit Title", title}, {"Files Included", files},
		{"Amend", yesNo(amend)}, {"Push to Origin", pushing}}
	if push {
		details = append(details, detail{"Skip Pre-push", yesNo(t.skipHook.Active())})
	}
	confirm(parent, filepath.Base(t.repo)+" "+action, details, "Extended Description:", description, action, func() {
		t.term.Clear()
		t.term.SetLabel("Executing " + action)
		t.term.Runner.Start([]string{"bash", "-c", strings.Join(steps, " && ")}, nil)
	})
}

func pick(files []git.File, paths []string) []git.File {
	want := map[string]bool{}
	for _, p := range paths {
		want[p] = true
	}
	var chosen []git.File
	for _, f := range files {
		if want[f.Path] {
			chosen = append(chosen, f)
		}
	}
	return chosen
}

func totals(files []git.File) (int, int) {
	adds, dels := 0, 0
	for _, f := range files {
		adds += f.Adds
		dels += f.Dels
	}
	return adds, dels
}

func yesNo(v bool) string {
	if v {
		return "Yes"
	}
	return "No"
}

// group is a titled section of a form.
func group(title string) *gtk.Box {
	box := gtk.NewBox(gtk.OrientationVertical, 6)
	label := gtk.NewLabel(title)
	label.AddCSSClass("heading")
	label.SetXAlign(0)
	box.Append(label)
	return box
}

// row puts a label before a field.
func row(label string, field gtk.Widgetter) *gtk.Box {
	box := gtk.NewBox(gtk.OrientationHorizontal, 6)
	l := gtk.NewLabel(label)
	l.SetXAlign(0)
	box.Append(l)
	if w, ok := field.(interface{ SetHExpand(bool) }); ok {
		w.SetHExpand(true)
	}
	box.Append(field)
	return box
}

// composer is the form under a tab's file list. It holds no lists, so it keeps one height and
// the files above take the rest.
func composer() *gtk.Box {
	box := gtk.NewBox(gtk.OrientationVertical, 8)
	box.AddCSSClass("composer")
	return box
}

// textArea is a text field a few lines tall with a placeholder that shows while it is empty;
// GtkTextView has none of its own.
func textArea(placeholder string) (*gtk.TextView, gtk.Widgetter) {
	view := gtk.NewTextView()
	view.SetWrapMode(gtk.WrapWordChar)
	view.SetTopMargin(6)
	view.SetLeftMargin(8)
	view.SetRightMargin(8)
	scroll := gtk.NewScrolledWindow()
	scroll.SetChild(view)
	scroll.SetPolicy(gtk.PolicyNever, gtk.PolicyAutomatic)
	scroll.SetSizeRequest(-1, 66)
	scroll.AddCSSClass("card")
	hint := gtk.NewLabel(placeholder)
	hint.AddCSSClass("dim")
	hint.SetHAlign(gtk.AlignStart)
	hint.SetVAlign(gtk.AlignStart)
	hint.SetMarginStart(8)
	hint.SetMarginTop(6)
	hint.SetCanTarget(false)
	view.Buffer().ConnectChanged(func() { hint.SetVisible(view.Buffer().CharCount() == 0) })
	overlay := gtk.NewOverlay()
	overlay.SetChild(scroll)
	overlay.AddOverlay(hint)
	return view, overlay
}

// actionButton is a tab's primary button, as wide as the longest of its labels, so changing the
// label never moves the row.
func actionButton(labels ...string) *gtk.Button {
	b := gtk.NewButton()
	b.AddCSSClass("suggested-action")
	width := 0
	for _, label := range labels {
		b.SetLabel(label)
		_, natural, _, _ := b.Measure(gtk.OrientationHorizontal, -1)
		width = max(width, natural)
	}
	b.SetSizeRequest(width, -1)
	b.SetLabel(labels[0])
	return b
}

// spacer takes the free width of a row.
func spacer() *gtk.Box {
	box := gtk.NewBox(gtk.OrientationHorizontal, 0)
	box.SetHExpand(true)
	return box
}
