package ui

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/diamondburned/gotk4/pkg/gtk/v4"

	"github.com/screwys/git-gui/internal/git"
)

// FileList shows changed files with a checkbox on each selectable row, a select-all box and a
// file name filter. Checks stay until the user unticks them or the file leaves the list.
type FileList struct {
	Root     *gtk.Box
	Title    *gtk.Label
	Button   *gtk.Button // the tab's primary action; hidden when unused
	View     *gtk.Button
	list     *gtk.ListBox
	scroll   *gtk.ScrolledWindow
	all      *gtk.CheckButton
	filter   *gtk.SearchEntry
	count    *gtk.Label
	totals   *gtk.Label
	checkNew bool

	Files      []git.File
	Notes      map[string]string // a dim note after a row's folder, such as who wrote it
	selectable map[string]bool
	checked    map[string]bool
	rows       []*fileRow
	updating   bool

	OnActivate func(path string)    // a row was clicked
	OnView     func(paths []string) // View Diff
	OnChecked  func()               // the checked set changed
}

// NewFileList builds a list. With checkNew, new rows arrive checked while every row is checked.
func NewFileList(action string, checkNew bool) *FileList {
	f := &FileList{Root: gtk.NewBox(gtk.OrientationVertical, 4), list: gtk.NewListBox(), checkNew: checkNew,
		checked: map[string]bool{}, selectable: map[string]bool{}}
	header := gtk.NewBox(gtk.OrientationHorizontal, 6)
	f.Title = gtk.NewLabel("Changes (0)")
	f.Title.AddCSSClass("heading")
	f.count = gtk.NewLabel("")
	f.count.AddCSSClass("dim")
	f.totals = gtk.NewLabel("")
	spacer := gtk.NewBox(gtk.OrientationHorizontal, 0)
	spacer.SetHExpand(true)
	header.Append(f.Title)
	header.Append(f.count)
	header.Append(spacer)
	header.Append(f.totals)
	f.Root.Append(header)

	// The select-all box ticks or unticks the rows the filter shows.
	filterRow := gtk.NewBox(gtk.OrientationHorizontal, 6)
	filterRow.SetMarginStart(4)
	f.all = gtk.NewCheckButton()
	f.all.SetTooltipText("Select / Deselect All")
	f.all.ConnectToggled(func() {
		if f.updating {
			return
		}
		f.setVisible(f.all.Active())
	})
	f.filter = gtk.NewSearchEntry()
	f.filter.SetPlaceholderText("Filter files")
	f.filter.SetHExpand(true)
	f.filter.ConnectSearchChanged(func() {
		f.list.InvalidateFilter()
		f.syncAll()
	})
	filterRow.Append(f.all)
	filterRow.Append(f.filter)
	f.Root.Append(filterRow)

	buttons := gtk.NewBox(gtk.OrientationHorizontal, 6)
	f.Button = gtk.NewButtonWithLabel(action)
	f.Button.AddCSSClass("suggested-action")
	f.Button.SetVisible(action != "")
	f.View = gtk.NewButtonWithLabel("View Diff")
	f.View.ConnectClicked(func() {
		if f.OnView != nil {
			f.OnView(f.Checked())
		}
	})
	buttons.Append(f.Button)
	buttons.Append(f.View)
	f.Root.Append(buttons)
	f.list.SetSelectionMode(gtk.SelectionSingle)
	f.list.SetFilterFunc(func(row *gtk.ListBoxRow) bool {
		i := row.Index()
		return i < 0 || i >= len(f.Files) || f.shows(f.Files[i].Path)
	})
	f.list.ConnectRowActivated(func(row *gtk.ListBoxRow) {
		if f.OnActivate != nil && row.Index() < len(f.Files) {
			f.OnActivate(f.Files[row.Index()].Path)
		}
	})
	f.list.SetActivateOnSingleClick(true)
	f.scroll = gtk.NewScrolledWindow()
	f.scroll.SetChild(f.list)
	f.scroll.SetVExpand(true)
	// Rows shorten their names to fit; past that they scroll, so no row sets the pane's width.
	f.scroll.SetPolicy(gtk.PolicyAutomatic, gtk.PolicyAutomatic)
	f.Root.Append(f.scroll)
	return f
}

// shows reports whether the filter lets path through: every word must appear in it, ignoring case.
func (f *FileList) shows(path string) bool {
	path = strings.ToLower(path)
	for _, word := range strings.Fields(strings.ToLower(f.filter.Text())) {
		if !strings.Contains(path, word) {
			return false
		}
	}
	return true
}

// SetFiles replaces the rows. Only paths in selectable get a checkbox; nil makes every row
// selectable. Checked and selected rows survive; with checkNew and every row checked, new
// rows arrive checked. The same paths in the same order keep their rows, so a refresh keeps
// the scroll position.
func (f *FileList) SetFiles(files []git.File, selectable []string) {
	wasAll := f.checkNew && f.allChecked(false)
	f.selectable = map[string]bool{}
	if selectable == nil {
		for _, file := range files {
			f.selectable[file.Path] = true
		}
	} else {
		for _, path := range selectable {
			f.selectable[path] = true
		}
	}
	checked := map[string]bool{}
	for path := range f.selectable {
		checked[path] = f.checked[path] || wasAll
	}
	f.checked = checked
	same := len(files) == len(f.Files)
	for i := 0; same && i < len(files); i++ {
		same = files[i].Path == f.Files[i].Path
	}
	if !same {
		selected := ""
		if row := f.list.SelectedRow(); row != nil && row.Index() < len(f.Files) {
			selected = f.Files[row.Index()].Path
		}
		f.list.RemoveAll()
		f.rows = nil
		for i, file := range files {
			r := f.newRow(file.Path)
			f.rows = append(f.rows, r)
			f.list.Append(r.box)
			if file.Path == selected {
				f.list.SelectRow(f.list.RowAtIndex(i))
			}
		}
	}
	f.Files = files
	adds, dels := 0, 0
	for i, file := range files {
		adds += file.Adds
		dels += file.Dels
		f.fill(f.rows[i], file)
	}
	f.Title.SetText(fmt.Sprintf("Changes (%d)", len(files)))
	f.totals.SetMarkup(fmt.Sprintf(`<span foreground="#3fb950">+%d</span> <span foreground="#f85149">-%d</span>`, adds, dels))
	f.syncChecks()
}

// fileRow is one row's widgets; fill sets them from a file.
type fileRow struct {
	box                               *gtk.Box
	check                             *gtk.CheckButton
	letter, name, where, note, counts *gtk.Label
}

func (f *FileList) newRow(path string) *fileRow {
	r := &fileRow{box: gtk.NewBox(gtk.OrientationHorizontal, 6), check: gtk.NewCheckButton(), letter: gtk.NewLabel(""),
		name: gtk.NewLabel(""), where: gtk.NewLabel(""), note: gtk.NewLabel(""), counts: gtk.NewLabel("")}
	r.box.SetMarginStart(4)
	r.box.SetMarginEnd(14) // clear of the overlay scrollbar
	r.check.ConnectToggled(func() {
		if f.updating || !f.selectable[path] {
			return
		}
		f.checked[path] = r.check.Active()
		f.syncAll()
		if f.OnChecked != nil {
			f.OnChecked()
		}
	})
	r.letter.AddCSSClass("status-letter")
	r.name.SetXAlign(0)
	// A long name is shortened instead of widening the pane; up to 20 characters of it stay
	// before the folder gives way.
	r.name.SetEllipsize(2) // middle, keeping the extension
	r.where.AddCSSClass("dim")
	r.where.SetXAlign(0)
	r.where.SetHExpand(true)
	r.where.SetEllipsize(2) // middle
	r.note.AddCSSClass("dim")
	r.note.SetEllipsize(3) // end
	r.note.SetMaxWidthChars(24)
	for _, w := range []gtk.Widgetter{r.check, r.letter, r.name, r.where, r.note, r.counts} {
		r.box.Append(w)
	}
	return r
}

func (f *FileList) fill(r *fileRow, file git.File) {
	selectable := f.selectable[file.Path]
	r.check.SetSensitive(selectable)
	if selectable {
		r.check.SetOpacity(1)
	} else {
		r.check.SetOpacity(0)
	}
	r.letter.SetText(file.Status)
	r.letter.SetCSSClasses([]string{"status-letter", statusClass(file.Status)})
	base := filepath.Base(file.Path)
	r.name.SetText(base)
	r.name.SetWidthChars(min(len([]rune(base)), 20))
	dir := filepath.Dir(file.Path)
	if dir == "." {
		dir = ""
	}
	r.where.SetText(dir)
	text := f.Notes[file.Path]
	r.note.SetText(text)
	r.note.SetVisible(text != "")
	if text != "" {
		r.box.SetTooltipText(file.Path + "\n" + text)
	} else {
		r.box.SetTooltipText(file.Path)
	}
	r.counts.SetCSSClasses(nil)
	switch {
	case file.Binary:
		r.counts.SetText("bin")
		r.counts.AddCSSClass("dim")
	case file.Dels > 0:
		r.counts.SetMarkup(fmt.Sprintf(`<span foreground="#3fb950">+%d</span> <span foreground="#f85149">-%d</span>`, file.Adds, file.Dels))
	default:
		r.counts.SetMarkup(fmt.Sprintf(`<span foreground="#3fb950">+%d</span>`, file.Adds))
	}
}

// setVisible ticks or unticks every selectable row the filter shows.
func (f *FileList) setVisible(on bool) {
	for path := range f.selectable {
		if f.shows(path) {
			f.checked[path] = on
		}
	}
	f.syncChecks()
	if f.OnChecked != nil {
		f.OnChecked()
	}
}

func (f *FileList) syncChecks() {
	f.updating = true
	for i, r := range f.rows {
		r.check.SetActive(f.checked[f.Files[i].Path])
	}
	f.updating = false
	f.syncAll()
}

// syncAll sets the select-all box from the shown rows and counts the checked ones.
func (f *FileList) syncAll() {
	some := false
	for path := range f.selectable {
		some = some || (f.checked[path] && f.shows(path))
	}
	f.updating = true
	all := f.allChecked(true)
	f.all.SetActive(all)
	f.all.SetInconsistent(some && !all)
	f.updating = false
	if n := len(f.Checked()); n > 0 {
		f.count.SetText(fmt.Sprintf("%d selected", n))
	} else {
		f.count.SetText("")
	}
}

// allChecked reports whether every selectable row, or every one the filter shows, is checked.
func (f *FileList) allChecked(shown bool) bool {
	for path := range f.selectable {
		if !f.checked[path] && (!shown || f.shows(path)) {
			return false
		}
	}
	return true
}

// Checked lists the checked paths in list order, including rows the filter hides.
func (f *FileList) Checked() []string {
	var paths []string
	for _, file := range f.Files {
		if f.checked[file.Path] {
			paths = append(paths, file.Path)
		}
	}
	return paths
}

// Selectable lists the paths that can be checked.
func (f *FileList) Selectable() []string {
	var paths []string
	for _, file := range f.Files {
		if f.selectable[file.Path] {
			paths = append(paths, file.Path)
		}
	}
	return paths
}
