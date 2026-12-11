package ui

import (
	"github.com/diamondburned/gotk4/pkg/gdk/v4"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
	"github.com/diamondburned/gotk4/pkg/pango"
)

// Colours carry meaning everywhere: green added or passed, red deleted or failed, blue running,
// amber modified or waiting, grey idle, purple renamed.
const css = `
.pill { border-radius: 999px; padding: 2px 10px; font-size: 0.85em; font-weight: bold; }
.pill.idle { background: alpha(@view_fg_color, 0.1); color: alpha(@view_fg_color, 0.7); }
.pill.running { background: alpha(@accent_bg_color, 0.2); color: @accent_color; }
.pill.success { background: alpha(@success_bg_color, 0.2); color: @success_color; }
.pill.failed { background: alpha(@error_bg_color, 0.2); color: @error_color; }
.pill.waiting { background: alpha(@warning_bg_color, 0.2); color: @warning_color; }
.added { color: @success_color; }
.deleted { color: @error_color; }
.modified { color: @warning_color; }
.renamed { color: #c061cb; }
.untracked { color: alpha(@view_fg_color, 0.55); }
.status-letter { font-family: monospace; font-weight: bold; min-width: 1.2em; }
.console, .diff { font-family: monospace; font-size: 0.92em; }
.gutter { font-family: monospace; font-size: 0.92em; }
.dim { color: alpha(@view_fg_color, 0.55); }
.pill.parked { background: alpha(#c061cb, 0.2); color: #c061cb; }
.composer { padding: 10px; border-top: 1px solid alpha(@window_fg_color, 0.1); background: alpha(@window_fg_color, 0.03); }
`

func loadCSS() {
	provider := gtk.NewCSSProvider()
	provider.LoadFromString(css)
	gtk.StyleContextAddProviderForDisplay(gdk.DisplayGetDefault(), provider, gtk.STYLE_PROVIDER_PRIORITY_APPLICATION)
}

// setClasses replaces a widget's pill state class.
func setPill(label *gtk.Label, text, state string) {
	label.SetText(text)
	label.SetTooltipText(text)
	for _, c := range []string{"idle", "running", "success", "failed", "waiting"} {
		label.RemoveCSSClass(c)
	}
	label.AddCSSClass(state)
}

// newPill makes a status label; it ellipsizes, so a changing status such as a running timer never
// moves the minimum width of the row it sits in.
func newPill() *gtk.Label {
	label := gtk.NewLabel("Idle")
	label.SetEllipsize(pango.EllipsizeEnd)
	label.AddCSSClass("pill")
	label.AddCSSClass("idle")
	return label
}

// split puts a list or form beside the diff or output it drives. The start pane keeps its width
// when the window resizes and the end pane takes the change, so hidden projects and tabs, which
// are not allocated while hidden, show the same split when they come back.
func split(start, end gtk.Widgetter) *gtk.Paned {
	p := gtk.NewPaned(gtk.OrientationHorizontal)
	p.SetStartChild(start)
	p.SetEndChild(end)
	p.SetResizeStartChild(false)
	p.SetShrinkStartChild(false)
	p.SetShrinkEndChild(false)
	p.SetPosition(420)
	return p
}

// margins sets the same margin on all four sides of w.
func margins(w gtk.Widgetter, n int) {
	b := gtk.BaseWidget(w)
	b.SetMarginStart(n)
	b.SetMarginEnd(n)
	b.SetMarginTop(n)
	b.SetMarginBottom(n)
}

// statusClass is the CSS class for a file status letter.
func statusClass(status string) string {
	switch status {
	case "A":
		return "added"
	case "D":
		return "deleted"
	case "R":
		return "renamed"
	case "U":
		return "untracked"
	}
	return "modified"
}
