package publish

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Parking stashes uncommitted edits: they move into a change of their own beside the working copy,
// under the bookmark park/NAME, and the files here lose them. Unpark puts them back as uncommitted
// edits on top of whatever the files hold by then. A session parks only its own hunks, as publish
// takes them, and they come back as that session's whoever unparks them.
const parkPrefix = "park/"

// Park takes the session's uncommitted hunks of the paths, or all of its hunks without paths, out
// of the checkout in dir and keeps them as name. Without a session it takes the paths' edits
// whole, or every uncommitted edit.
func Park(dir, name, session string, paths []string) error {
	c, err := Open(dir)
	if err != nil {
		return err
	}
	unlock, _ := c.Lock(true)
	defer unlock()
	root, stash := c.Root, bookmark(parkPrefix+name)
	if exists(root, stash) {
		return fmt.Errorf("%s is already parked; unpark it or pick another name", name)
	}
	if len(paths) == 0 {
		if paths, err = c.edited(session); err != nil {
			return err
		}
	}
	if len(paths) == 0 {
		return errors.New("no uncommitted edits to park")
	}
	picks, err := c.pick(session, paths, false)
	if err != nil {
		return err
	}
	if len(picks) == 0 {
		return errors.New("no uncommitted edits of this session in those paths")
	}
	parents, err := ids(root, "parents(@)")
	if err != nil {
		return err
	}
	change, err := newChange(root, "park: "+name, parents...)
	if err != nil {
		return err
	}
	tool, cleanup, err := c.stage(picks)
	if err == nil {
		var moved []string
		for _, p := range picks {
			moved = append(moved, p.path)
		}
		_, err = jjOut(root, append(append([]string{"squash", "--from", "@", "--into", change}, tool...), fileset(moved)...)...)
		cleanup()
	}
	if err == nil && exists(root, change+" & empty()") {
		err = errors.New("no uncommitted edits in those paths")
	}
	if err == nil {
		_, err = jjOut(root, "bookmark", "set", parkPrefix+name, "-r", change)
	}
	if err != nil {
		_, _ = jjOut(root, "squash", "-u", "--from", change, "--into", "@")
		return err
	}
	if session == "" {
		return nil
	}
	return withLedger(root, func(l *ledger) error {
		if l.Parked == nil {
			l.Parked = map[string]string{}
		}
		l.Parked[name] = session
		return nil
	})
}

// edited lists the paths the working copy changes: those where the session wrote a hunk, or all
// without a session.
func (c Checkout) edited(session string) ([]string, error) {
	if session == "" {
		return files(c.Root, "@")
	}
	var paths []string
	err := withLedger(c.Root, func(l *ledger) error {
		if err := l.record(c.Root, Event{}); err != nil {
			return err
		}
		for path, o := range l.Files {
			writers := append([]string{o.Binary}, o.Lines...)
			for _, rs := range o.Removed {
				for _, r := range rs {
					writers = append(writers, r.Who)
				}
			}
			if slices.ContainsFunc(writers, func(s string) bool { return s != "" && s != ambiguous && l.heir(s) == session }) {
				paths = append(paths, path)
			}
		}
		return nil
	})
	slices.Sort(paths)
	return paths, err
}

// Unpark puts the edits parked as name back into the checkout in dir, uncommitted and owned by
// the session that parked them. Nothing changes when they conflict with the files here.
func Unpark(dir, name string) error {
	c, err := Open(dir)
	if err != nil {
		return err
	}
	unlock, _ := c.Lock(true)
	defer unlock()
	root, stash := c.Root, bookmark(parkPrefix+name)
	if !exists(root, stash) {
		return fmt.Errorf("nothing is parked as %s", name)
	}
	// The ledger is held throughout, so what comes back is told apart from other edits.
	return withLedger(root, func(l *ledger) error {
		if err := l.record(root, Event{}); err != nil {
			return err
		}
		parents, err := ids(root, "parents("+stash+")")
		if err != nil {
			return err
		}
		paths, err := files(root, stash)
		if err != nil {
			return err
		}
		// On top of the files here, the parked change holds what unparking leaves in them.
		if _, err := jjOut(root, "rebase", "-r", stash, "-o", "@"); err != nil {
			return err
		}
		if exists(root, stash+" & conflicts()") {
			conflicted := conflictPaths(root, stash)
			back := []string{"rebase", "-r", stash}
			for _, p := range parents {
				back = append(back, "-o", p)
			}
			_, _ = jjOut(root, back...)
			return fmt.Errorf("%s conflicts with the files here in %s; nothing changed", name, strings.Join(conflicted, ", "))
		}
		change, err := jjOut(root, "log", "--no-graph", "-r", stash, "-T", "change_id")
		if err != nil {
			return err
		}
		_, _ = jjOut(root, "bookmark", "delete", "exact:"+parkPrefix+name)
		if _, err := jjOut(root, "squash", "-u", "--from", change, "--into", "@"); err != nil {
			return err
		}
		if who, ok := l.Parked[name]; ok {
			l.as = map[string]string{}
			for _, p := range paths {
				l.as[p] = l.heir(who)
			}
			delete(l.Parked, name)
		}
		err = l.record(root, Event{})
		l.as = nil
		return err
	})
}

// Parked lists the parked edits by name, with their files.
func Parked(root string) []Branch {
	listed, _ := names(root, "bookmarks(glob:"+quote(parkPrefix+"*")+")")
	var out []Branch
	for _, b := range listed {
		if name, ok := strings.CutPrefix(b, parkPrefix); ok {
			changed, _ := files(root, bookmark(b))
			out = append(out, Branch{Name: name, Files: changed})
		}
	}
	return out
}

// conflictPaths lists the files conflicted in revision.
func conflictPaths(root, revision string) []string {
	listed, _ := jjOut(root, "resolve", "--list", "-r", revision)
	var paths []string
	for _, line := range strings.Split(listed, "\n") {
		if fields := strings.Fields(line); len(fields) > 0 {
			paths = append(paths, fields[0])
		}
	}
	return paths
}
