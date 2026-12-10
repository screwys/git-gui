package ui

import (
	stdcontext "context"

	"github.com/diamondburned/gotk4/pkg/gdk/v4"
	"github.com/diamondburned/gotk4/pkg/glib/v2"
)

func context() stdcontext.Context { return stdcontext.Background() }

// copyText puts text on the clipboard.
func copyText(text string) {
	gdk.DisplayGetDefault().Clipboard().SetText(text)
}

// loader runs a view's reads off the GTK thread. prepare runs on the GTK thread and takes the
// widget state the reads need; it returns the reads, or nil for none, and they return what puts
// their result on screen, which runs on the GTK thread. A request made while reads run replaces
// their result: it is prepared once they finish, from the widgets as they are then.
type loader struct {
	busy bool
	next func() func() func()
}

func (l *loader) run(prepare func() func() func()) {
	if l.busy {
		l.next = prepare
		return
	}
	read := prepare()
	if read == nil {
		return
	}
	l.busy = true
	go func() {
		apply := read()
		glib.IdleAdd(func() {
			l.busy = false
			if next := l.next; next != nil {
				l.next = nil
				l.run(next)
				return
			}
			apply()
		})
	}()
}
