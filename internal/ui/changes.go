package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/diamondburned/gotk4/pkg/glib/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"

	"github.com/screwys/git-gui/internal/git"
)

const commitPage = 200

// ChangesTab reviews a work tree read-only: its branch against a base, its uncommitted
// changes, or one commit of its history.
type ChangesTab struct {
	Root     *gtk.Box
	repo     string
	worktree *gtk.DropDown
	trees    []git.Worktree
	treeList *gtk.StringList
	scope    *gtk.DropDown
	options  *gtk.Box
	base     *gtk.Entry
	refs     *gtk.StringList
	refPop   *gtk.Popover
	include  *gtk.CheckButton
	history  *gtk.Box
	commits  []git.Commit
	logList  *gtk.StringList
	logPick  *gtk.SingleSelection
	more     *gtk.Button
	files    *FileList
	diff     *DiffView
	status   *gtk.Label

	path, shownScope string // what is loaded
	limit            int
	updating         bool // the tab is changing its own controls

	// The comparison on screen; ok is false when it failed.
	ok          bool
	left, right string
	listed      []git.File
	preview     []string
	loadedBase  string

	reads, diffs loader // the comparison's reads and the diff's
}

// NewChangesTab builds the tab for repo.
func NewChangesTab(repo string) *ChangesTab {
	c := &ChangesTab{repo: repo, limit: commitPage, files: NewFileList("", false), diff: NewDiffView(repo)}
	c.diff.ReadOnly = true
	c.diff.updateControls()
	c.Root = gtk.NewBox(gtk.OrientationVertical, 6)
	margins(c.Root, 6)

	controls := gtk.NewBox(gtk.OrientationHorizontal, 6)
	c.treeList = gtk.NewStringList(nil)
	c.worktree = gtk.NewDropDown(c.treeList, nil)
	// Bare, prunable and missing work trees are listed but cannot be picked.
	c.worktree.SetFactory(labelFactory(func(item *gtk.ListItem, label *gtk.Label) {
		label.SetText(c.treeList.String(item.Position()))
		if i := int(item.Position()); i < len(c.trees) {
			usable := usableTree(c.trees[i])
			label.SetTooltipText(c.trees[i].Path)
			label.SetSensitive(usable)
			item.SetActivatable(usable)
			item.SetSelectable(usable)
		}
	}))
	c.worktree.SetSizeRequest(200, -1)
	c.worktree.SetHExpand(true)
	c.scope = gtk.NewDropDownFromStrings([]string{"Branch", "Working tree", "Commit"})
	refresh := gtk.NewButtonWithLabel("Refresh")
	controls.Append(gtk.NewLabel("Worktree"))
	controls.Append(c.worktree)
	controls.Append(gtk.NewLabel("View"))
	controls.Append(c.scope)
	controls.Append(refresh)
	c.Root.Append(controls)

	c.options = gtk.NewBox(gtk.OrientationHorizontal, 6)
	c.base = gtk.NewEntry()
	c.base.SetSizeRequest(180, -1)
	c.base.SetHExpand(true)
	refs := gtk.NewMenuButton()
	c.refPop = c.refPicker()
	refs.SetPopover(c.refPop)
	baseField := gtk.NewBox(gtk.OrientationHorizontal, 0)
	baseField.AddCSSClass("linked")
	baseField.SetHExpand(true)
	baseField.Append(c.base)
	baseField.Append(refs)
	c.include = gtk.NewCheckButtonWithLabel("Include uncommitted")
	c.include.SetActive(true)
	c.options.Append(gtk.NewLabel("Base"))
	c.options.Append(baseField)
	c.options.Append(c.include)
	c.Root.Append(c.options)

	left := gtk.NewBox(gtk.OrientationVertical, 6)
	left.SetMarginEnd(6)
	c.history = gtk.NewBox(gtk.OrientationVertical, 6)
	c.history.SetVExpand(true)
	c.logList = gtk.NewStringList(nil)
	c.logPick = gtk.NewSingleSelection(c.logList)
	log := gtk.NewColumnView(c.logPick)
	// The subject takes the remaining width and is shortened to fit, with the full text as tooltip.
	column := func(title string, subject bool, text func(git.Commit) string) {
		col := gtk.NewColumnViewColumn(title, labelFactory(func(item *gtk.ListItem, label *gtk.Label) {
			if i := int(item.Position()); i < len(c.commits) {
				label.SetText(text(c.commits[i]))
				if subject {
					label.SetEllipsize(3) // end
					label.SetTooltipText(c.commits[i].Subject)
				}
			}
		}))
		col.SetExpand(subject)
		col.SetResizable(true)
		log.AppendColumn(col)
	}
	column("Commit", false, func(commit git.Commit) string { return commit.Short })
	column("Date", false, func(commit git.Commit) string { return commit.Date })
	column("Subject", true, func(commit git.Commit) string { return commit.Subject })
	logScroll := gtk.NewScrolledWindow()
	logScroll.SetChild(log)
	logScroll.SetPolicy(gtk.PolicyNever, gtk.PolicyAutomatic)
	logScroll.SetVExpand(true)
	c.more = gtk.NewButtonWithLabel("Load more commits")
	c.history.Append(logScroll)
	c.history.Append(c.more)
	left.Append(c.history)
	c.files.Root.SetVExpand(true)
	left.Append(c.files.Root)
	c.diff.Root.SetMarginStart(6)
	panes := split(left, c.diff.Root)
	panes.SetVExpand(true)
	c.Root.Append(panes)
	c.status = gtk.NewLabel("")
	c.status.SetXAlign(0)
	c.status.SetWrap(true)
	c.Root.Append(c.status)

	c.worktree.NotifyProperty("selected", c.changed(c.Refresh))
	c.scope.NotifyProperty("selected", c.changed(c.Refresh))
	refresh.ConnectClicked(c.Refresh)
	c.base.ConnectActivate(c.applyBase)
	focus := gtk.NewEventControllerFocus()
	focus.ConnectLeave(c.applyBase)
	c.base.AddController(focus)
	c.include.ConnectToggled(c.changed(c.load))
	c.more.ConnectClicked(func() {
		c.limit += commitPage
		c.Refresh()
	})
	c.logPick.ConnectSelectionChanged(func(uint, uint) {
		if !c.updating {
			c.preview = nil
			c.load()
		}
	})
	c.files.OnActivate = func(path string) { c.show([]string{path}) }
	c.files.OnView = c.show
	c.files.OnChecked = func() { c.show(c.files.Checked()) }
	c.setScopeControls()
	return c
}

// changed runs f for user changes only, not for the tab filling its own controls.
func (c *ChangesTab) changed(f func()) func() {
	return func() {
		if !c.updating {
			f()
		}
	}
}

func usableTree(tree git.Worktree) bool {
	info, err := os.Stat(tree.Path)
	return !tree.Bare && !tree.Prunable && err == nil && info.IsDir()
}

func (c *ChangesTab) scopeName() string {
	return []string{"Branch", "Working tree", "Commit"}[min(int(c.scope.Selected()), 2)]
}

func (c *ChangesTab) setScopeControls() {
	c.options.SetVisible(c.scopeName() == "Branch")
	c.history.SetVisible(c.scopeName() == "Commit")
}

// refPicker lists every branch, remote branch and tag to pick as the base.
func (c *ChangesTab) refPicker() *gtk.Popover {
	c.refs = gtk.NewStringList(nil)
	view := gtk.NewListView(gtk.NewNoSelection(c.refs), labelFactory(func(item *gtk.ListItem, label *gtk.Label) {
		label.SetText(c.refs.String(item.Position()))
	}))
	view.SetSingleClickActivate(true)
	view.ConnectActivate(func(position uint) {
		c.base.SetText(c.refs.String(position))
		c.refPop.Popdown()
		c.applyBase()
	})
	scroll := gtk.NewScrolledWindow()
	scroll.SetChild(view)
	scroll.SetMaxContentHeight(360)
	scroll.SetMinContentWidth(240)
	scroll.SetPropagateNaturalHeight(true)
	popover := gtk.NewPopover()
	popover.SetChild(scroll)
	return popover
}

// applyBase compares against a typed or picked base once it is complete.
func (c *ChangesTab) applyBase() {
	if strings.TrimSpace(c.base.Text()) != c.loadedBase {
		c.load()
	}
}

// changesQuery is what the controls ask for, taken on the GTK thread.
type changesQuery struct {
	want, loaded string // the picked work tree and the one on screen
	scope, base  string
	include      bool
	limit        int
	commit       string // the picked commit's hash
}

func (c *ChangesTab) query() changesQuery {
	q := changesQuery{want: c.repo, loaded: c.path, scope: c.scopeName(), base: strings.TrimSpace(c.base.Text()),
		include: c.include.Active(), limit: c.limit}
	if i := int(c.worktree.Selected()); i < len(c.trees) {
		q.want = c.trees[i].Path
	}
	if i := int(c.logPick.Selected()); i < len(c.commits) {
		q.commit = c.commits[i].Hash
	}
	return q
}

// changesRead is what a refresh or a load reads off the GTK thread.
type changesRead struct {
	trees   []git.Worktree
	index   int // the work tree compared, -1 for none
	refs    []string
	base    string
	limit   int
	commits []git.Commit
	comparison
}

// comparison is a work tree's changes between two revisions.
type comparison struct {
	path, scope        string
	left, right, title string
	files              []git.File
	noCommits          bool
	err                error
}

// Refresh reloads the work trees, refs and history, then the comparison.
func (c *ChangesTab) Refresh() {
	c.setScopeControls()
	c.reads.run(func() func() func() {
		q, repo := c.query(), c.repo
		return func() func() {
			r := readChanges(repo, q)
			return func() { c.showRead(r) }
		}
	})
}

func readChanges(repo string, q changesQuery) changesRead {
	r := changesRead{trees: git.Worktrees(repo), index: -1, base: q.base, limit: q.limit}
	for i, tree := range r.trees {
		if r.index < 0 && sameDir(tree.Path, q.want) {
			r.index = i
		}
	}
	for i, tree := range r.trees {
		if r.index < 0 && sameDir(tree.Path, repo) {
			r.index = i
		}
	}
	if r.index < 0 {
		r.err = fmt.Errorf("No working tree available")
		return r
	}
	path := r.trees[r.index].Path
	r.refs = git.Refs(path)
	if path != q.loaded {
		r.base, r.limit, q.commit = defaultBase(path, r.refs), commitPage, ""
	}
	commit := ""
	if q.scope == "Commit" {
		var err error
		if r.commits, err = git.Log(path, r.limit); err != nil && git.Head(path) != "" {
			r.path, r.scope, r.err = path, q.scope, err
			return r
		}
		for _, cm := range r.commits {
			if cm.Hash == q.commit {
				commit = cm.Hash
			}
		}
		if commit == "" && len(r.commits) > 0 {
			commit = r.commits[0].Hash
		}
	}
	r.comparison = compareChanges(path, q.scope, r.base, q.include, commit, r.commits)
	return r
}

// showRead puts a refresh's work trees, refs and history on screen, then its comparison.
func (c *ChangesTab) showRead(r changesRead) {
	c.updating = true
	c.trees = r.trees
	labels := make([]string, len(r.trees))
	for i, tree := range r.trees {
		head := tree.Branch
		if head == "" {
			head = tree.Head[:min(8, len(tree.Head))]
		}
		if head == "" {
			head = "bare"
		}
		labels[i] = filepath.Base(tree.Path) + ": " + head
	}
	// Spliced every time: a work tree can become unusable without its label changing.
	c.treeList.Splice(0, c.treeList.NItems(), labels)
	if r.index >= 0 {
		c.worktree.SetSelected(uint(r.index))
	}
	c.updating = false
	if r.index < 0 {
		c.fail(r.err.Error())
		return
	}
	path := r.trees[r.index].Path
	if path != c.path || r.scope != c.shownScope {
		c.preview = nil
	}
	c.shownScope = r.scope
	setStrings(c.refs, r.refs)
	c.diff.Repo = path
	if path != c.path {
		c.path = path
		c.base.SetText(r.base)
		c.files.SetFiles(nil, nil)
	}
	c.limit = r.limit
	if r.scope == "Branch" {
		c.loadedBase = r.base
	}
	if r.scope == "Commit" {
		c.showHistory(r.commits, r.comparison.right)
	}
	c.showComparison(r.comparison)
}

// showHistory lists the newest commits with the compared one selected.
func (c *ChangesTab) showHistory(commits []git.Commit, selected string) {
	c.updating = true
	c.commits = commits
	hashes := make([]string, len(commits))
	index := 0
	for i, commit := range commits {
		hashes[i] = commit.Hash
		if commit.Hash == selected {
			index = i
		}
	}
	setStrings(c.logList, hashes)
	if len(commits) > 0 {
		c.logPick.SetSelected(uint(index))
	}
	c.updating = false
	c.more.SetSensitive(len(commits) == c.limit)
}

// defaultBase is origin's copy of the default branch, else the local one.
func defaultBase(path string, refs []string) string {
	branch := git.DefaultBranch(path)
	if slices.Contains(refs, "origin/"+branch) {
		return "origin/" + branch
	}
	return branch
}

// load compares according to the view and shows the result.
func (c *ChangesTab) load() {
	c.reads.run(func() func() func() {
		q, path := c.query(), c.path
		if q.scope == "Branch" {
			c.loadedBase = q.base
		}
		commits := c.commits
		return func() func() {
			result := compareChanges(path, q.scope, q.base, q.include, q.commit, commits)
			return func() { c.showComparison(result) }
		}
	})
}

// compareChanges lists what changed in a work tree for a view: the branch since base, the
// working tree, or a commit of commits.
func compareChanges(path, scope, base string, include bool, commit string, commits []git.Commit) comparison {
	r := comparison{path: path, scope: scope}
	untracked := false
	switch scope {
	case "Working tree":
		r.left, r.right, untracked, r.title = git.Head(path), git.WorkingTree, true, "Working tree"
		if r.left == "" {
			r.left = git.EmptyTree
		}
	case "Branch":
		baseCommit, err := git.Run(path, "rev-parse", "--verify", "--end-of-options", base+"^{commit}")
		if err != nil {
			r.err = err
			return r
		}
		head, err := git.Run(path, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
		if err != nil {
			r.err = err
			return r
		}
		if r.left, err = git.MergeBase(path, baseCommit, head); err != nil {
			r.err = err
			return r
		}
		r.right, r.title = head, base+" → "+git.CurrentBranch(path)
		if include {
			r.right, untracked = git.WorkingTree, true
			r.title += " + uncommitted"
		}
	default:
		i := slices.IndexFunc(commits, func(cm git.Commit) bool { return cm.Hash == commit })
		if i < 0 {
			r.noCommits = true
			return r
		}
		r.left, r.right, r.title = git.Parent(path, commit), commit, commits[i].Short+": "+commits[i].Subject
	}
	r.files, r.err = git.Compare(path, r.left, r.right, untracked)
	return r
}

// showComparison lists a comparison's files and shows their diff.
func (c *ChangesTab) showComparison(r comparison) {
	if r.path != c.path {
		return // the work tree changed while it was read
	}
	switch {
	case r.noCommits:
		c.ok = false
		c.listed = nil
		c.files.SetFiles(nil, nil)
		c.diff.ShowMessage("Commit", "No commits")
		c.status.SetText("No commits")
		return
	case r.err != nil:
		c.fail(r.err.Error())
		return
	}
	c.ok, c.left, c.right, c.listed = true, r.left, r.right, r.files
	c.files.SetFiles(r.files, nil)
	c.status.SetText(fmt.Sprintf("%s · %d files · Base %s", r.title, len(r.files), r.left[:min(8, len(r.left))]))
	c.status.SetTooltipText(c.path)
	var keep []string
	for _, path := range c.preview {
		if slices.ContainsFunc(r.files, func(f git.File) bool { return f.Path == path }) {
			keep = append(keep, path)
		}
	}
	if len(keep) == 0 {
		keep = c.files.Checked() // the checked files when the previewed ones left
	}
	c.show(keep)
}

// show diffs the given listed paths, or everything when there are none.
func (c *ChangesTab) show(paths []string) {
	c.diffs.run(func() func() func() {
		if !c.ok {
			return nil
		}
		c.preview = paths
		chosen := c.listed
		var want []git.File // nil diffs the whole comparison
		if len(paths) > 0 {
			chosen = pick(c.listed, paths)
			want = chosen
		}
		path, left, right := c.path, c.left, c.right
		return func() func() {
			text, err := git.Diff(path, left, right, want)
			return func() {
				if !c.ok || c.path != path || c.left != left || c.right != right {
					return // another comparison replaced this one
				}
				if err != nil {
					c.fail(err.Error())
					return
				}
				title := "Selected changes"
				switch len(paths) {
				case 0:
					title = "All changes"
				case 1:
					title = paths[0]
				}
				if strings.TrimSpace(text) == "" {
					c.diff.ShowMessage(title, "No changes")
					return
				}
				adds, dels := totals(chosen)
				c.diff.ShowDiff(title, text, adds, dels, "")
			}
		}
	})
}

func (c *ChangesTab) fail(message string) {
	c.ok = false
	c.listed = nil
	c.files.SetFiles(nil, nil)
	c.diff.ShowMessage("Diff unavailable", "Diff unavailable")
	c.status.SetText(message)
}

// setStrings replaces a list's strings only when they changed, so a periodic refresh keeps
// the list's scroll position and open popups.
func setStrings(list *gtk.StringList, values []string) {
	n := list.NItems()
	if int(n) == len(values) {
		same := true
		for i, v := range values {
			same = same && list.String(uint(i)) == v
		}
		if same {
			return
		}
	}
	list.Splice(0, n, values)
}

// labelFactory makes list rows of one label; bind fills the label for its item. Column view
// cells are list items too.
func labelFactory(bind func(item *gtk.ListItem, label *gtk.Label)) *gtk.ListItemFactory {
	factory := gtk.NewSignalListItemFactory()
	factory.ConnectSetup(func(object *glib.Object) {
		label := gtk.NewLabel("")
		label.SetXAlign(0)
		object.CastType(gtk.GTypeListItem).(*gtk.ListItem).SetChild(label)
	})
	factory.ConnectBind(func(object *glib.Object) {
		item := object.CastType(gtk.GTypeListItem).(*gtk.ListItem)
		bind(item, item.Child().(*gtk.Label))
	})
	return &factory.ListItemFactory
}
