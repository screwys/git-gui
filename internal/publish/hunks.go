package publish

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Sessions sharing a checkout edit one working copy, and jj records no hand in it. Claude Code's
// hooks run "git-gui record" before and after every tool call that can write, and the ledger kept
// for the workspace outside the repository says which session wrote each line of the working
// copy's edits: what changed between two records changed while the tool calls open between them
// ran. Edit, Write and NotebookEdit name their file; a Bash call may write any, and the one whose
// command names the file wrote it when calls of several sessions were open. A change made while no
// call ran is unowned and one made while two sessions' calls ran, none or several of them naming
// it, is ambiguous; neither is guessed. Publish takes the session's own hunks of each path and leaves the rest here.

const (
	ambiguous = "*" // the owner of a change made while two sessions' tool calls ran
	// A tool call open this long lost its closing hook; foreground commands stop after 10 minutes.
	windowLimit = 20 * time.Minute
)

// SessionEnv names the Claude Code session in the environment its commands run with.
const SessionEnv = "CLAUDE_CODE_SESSION_ID"

// Event is what a hook reports: a tool call of a session starting or ending. Path is the one file
// an Edit or Write call writes, relative to the workspace root; Command is a Bash call's command.
type Event struct {
	Session, Call, Path string
	Command             string
	Transcript          string // the session's transcript, which names the IDs it continues
	Start, End          bool
}

type ledger struct {
	Commit  string             `json:"commit"` // the working-copy commit at the last record
	Windows []window           `json:"windows,omitempty"`
	Files   map[string]*owners `json:"files,omitempty"`
	Parked  map[string]string  `json:"parked,omitempty"` // the session whose hunks each park holds
	// The sessions whose hunks each branch's commits hold, for when its edits come back.
	Branches map[string][]string `json:"branches,omitempty"`
	Sessions map[string]*seen    `json:"sessions,omitempty"`
	as       map[string]string   // paths whose next change is given to a session, as unparking does
}

// seen is when a session's hooks first and last ran here, and the earlier IDs of its
// conversation: Claude Code gives a continued conversation a new ID and lists the old ones in the
// transcript's "derived-from" record.
type seen struct {
	First int64    `json:"first"`
	Last  int64    `json:"last"`
	From  []string `json:"from,omitempty"`
}

// heir is the session whose hunks an owner's are now: the one that continues it under a new ID,
// unless the old ID went on working after the new one started, as a fork beside it does. A
// session the continuation starts carries its history too: the first to start continues, and
// the ones that started while it worked do not.
func (l *ledger) heir(s string) string {
	for range 8 {
		var next *seen
		heir := ""
		for id, d := range l.Sessions {
			if id == s || !slices.Contains(d.From, s) {
				continue
			}
			if old := l.Sessions[s]; old != nil && old.Last > d.First {
				continue
			}
			if next == nil || d.First < next.First {
				heir, next = id, d
			}
		}
		if next == nil {
			return s
		}
		for id, d := range l.Sessions {
			if id != s && id != heir && slices.Contains(d.From, s) && d.First >= next.Last {
				return s
			}
		}
		s = heir
	}
	return s
}

// whose lists who a hunk of the path is now: its writers, each passed to its heir.
func (l *ledger) whose(o *owners, h hunk, binary bool) []string {
	raw := o.whose(h)
	if binary {
		raw = []string{o.binaryOwner()}
	}
	var out []string
	for _, s := range raw {
		if s != "" && s != ambiguous {
			s = l.heir(s)
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

// forkedFrom lists the earlier IDs a transcript's conversation had.
func forkedFrom(transcript string) []string {
	file, err := os.Open(transcript)
	if err != nil {
		return nil
	}
	defer file.Close()
	// The record is near the start.
	sc := bufio.NewScanner(file)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for n := 0; n < 50 && sc.Scan(); n++ {
		if !strings.Contains(sc.Text(), `"derived-from"`) {
			continue
		}
		var record struct {
			Sessions []struct{ ID, Via string }
		}
		if json.Unmarshal(sc.Bytes(), &record) != nil {
			return nil
		}
		var ids []string
		for _, s := range record.Sessions {
			ids = append(ids, s.ID)
		}
		return ids
	}
	return nil
}

// window is a tool call running now.
type window struct {
	Call    string `json:"call"`
	Session string `json:"session"`
	Path    string `json:"path,omitempty"`
	Opened  int64  `json:"opened"`
	// A Bash call's command, as far as commandLimit: what files it names.
	Command string `json:"command,omitempty"`
}

// commandLimit is how much of a command a window keeps.
const commandLimit = 16 << 10

// owners says who wrote a path's edits: Lines[i] wrote the working copy's line i, and Removed[i]
// lists, in order, who took out which of the base's lines just before line i (at the line count,
// those at the end). "" is unowned.
type owners struct {
	Lines   []string          `json:"-"`
	Removed map[int][]removal `json:"removed,omitempty"`
	Binary  string            `json:"binary,omitempty"`
}

// removal is lines of the base a session took out. A removal without lines is one the ledger
// recorded before it kept them: its owner is known, not what it took out.
type removal struct {
	Who   string   `json:"o,omitempty"`
	Lines []string `json:"lines,omitempty"`
}

type run struct {
	N     int    `json:"n"`
	Owner string `json:"o,omitempty"`
}

type plainOwners owners

func (o owners) MarshalJSON() ([]byte, error) {
	aux := struct {
		plainOwners
		Runs []run `json:"runs,omitempty"`
	}{plainOwners: plainOwners(o)}
	for _, who := range o.Lines {
		if n := len(aux.Runs); n > 0 && aux.Runs[n-1].Owner == who {
			aux.Runs[n-1].N++
		} else {
			aux.Runs = append(aux.Runs, run{1, who})
		}
	}
	return json.Marshal(aux)
}

func (o *owners) UnmarshalJSON(data []byte) error {
	var aux struct {
		plainOwners
		Runs []run `json:"runs"`
		// Gaps named, joined by commas, the sessions that deleted lines before each line.
		Gaps map[int]string `json:"gaps"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*o = owners(aux.plainOwners)
	for _, r := range aux.Runs {
		for range r.N {
			o.Lines = append(o.Lines, r.Owner)
		}
	}
	for g, all := range aux.Gaps {
		for _, s := range strings.Split(all, ",") {
			o.remove(g, removal{Who: s})
		}
	}
	return nil
}

func (o *owners) line(i int) string {
	if o == nil || i >= len(o.Lines) {
		return ""
	}
	return o.Lines[i]
}

func (o *owners) empty() bool {
	return o.Binary == "" && len(o.Removed) == 0 && !slices.ContainsFunc(o.Lines, func(s string) bool { return s != "" })
}

// remove notes removals just before line g, after those already there.
func (o *owners) remove(g int, rs ...removal) {
	if len(rs) == 0 {
		return
	}
	if o.Removed == nil {
		o.Removed = map[int][]removal{}
	}
	o.Removed[g] = append(o.Removed[g], rs...)
}

// StateHome is $XDG_STATE_HOME.
func StateHome() string {
	if home := os.Getenv("XDG_STATE_HOME"); home != "" {
		return home
	}
	return filepath.Join(os.Getenv("HOME"), ".local", "state")
}

func ledgerPath(root string) string {
	sum := sha256.Sum256([]byte(root))
	return filepath.Join(StateHome(), "git-gui", "hunks", filepath.Base(root)+"-"+hex.EncodeToString(sum[:6])+".json")
}

// lockLedger loads the ledger of the workspace at root and holds it until release, which saves it
// when asked to.
func lockLedger(root string) (*ledger, func(save bool) error, error) {
	path := ledgerPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, nil, err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		lock.Close()
		return nil, nil, err
	}
	l := &ledger{}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, l)
	}
	// A ledger saved owning no files has none in its JSON.
	if l.Files == nil {
		l.Files = map[string]*owners{}
	}
	release := func(save bool) error {
		defer lock.Close()
		if !save {
			return nil
		}
		data, err := json.Marshal(l)
		if err != nil {
			return err
		}
		if err := os.WriteFile(path+".tmp", data, 0o600); err != nil {
			return err
		}
		return os.Rename(path+".tmp", path)
	}
	return l, release, nil
}

func withLedger(root string, fn func(*ledger) error) error {
	l, release, err := lockLedger(root)
	if err != nil {
		return err
	}
	err = fn(l)
	return errors.Join(err, release(err == nil))
}

// WorkspaceRoot is the jj workspace containing dir, or "".
func WorkspaceRoot(dir string) string {
	for dir = filepath.Clean(dir); ; dir = filepath.Dir(dir) {
		if info, err := os.Stat(filepath.Join(dir, ".jj")); err == nil && info.IsDir() {
			return dir
		}
		if dir == filepath.Dir(dir) {
			return ""
		}
	}
}

// Hook records a hook's event in the workspace containing dir. A call ends in the workspace it
// started in, even when its command changed directory.
func Hook(dir string, e Event) error {
	calls := filepath.Join(StateHome(), "git-gui", "hunks", "calls")
	call := filepath.Join(calls, filepath.Base(e.Call))
	root := WorkspaceRoot(dir)
	if e.End {
		if data, err := os.ReadFile(call); err == nil {
			root = string(data)
			_ = os.Remove(call)
		}
		// Calls whose end was never reported.
		listed, _ := os.ReadDir(calls)
		for _, entry := range listed {
			if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > windowLimit {
				_ = os.Remove(filepath.Join(calls, entry.Name()))
			}
		}
	}
	if root == "" {
		return nil
	}
	if e.Start && e.Call != "" {
		if err := os.MkdirAll(calls, 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(call, []byte(root), 0o600); err != nil {
			return err
		}
	}
	return Record(root, e)
}

// Record brings the ledger of the workspace at root up to the working copy and opens or closes
// the event's tool call. The snapshot after a call is jj's operation under the session's name.
func Record(root string, e Event) error {
	return withLedger(root, func(l *ledger) error { return l.record(root, e) })
}

func (l *ledger) record(root string, e Event) error {
	args := []string{"log", "--no-graph", "-r", "@", "-T", "commit_id"}
	if e.End && e.Session != "" {
		args = append([]string{"--config", "operation.username=" + e.Session}, args...)
	}
	commit, err := jjOut(root, args...)
	if err != nil {
		return err
	}
	now := time.Now()
	l.Windows = slices.DeleteFunc(l.Windows, func(w window) bool { return now.Sub(time.Unix(w.Opened, 0)) > windowLimit })
	if e.Session != "" {
		if l.Sessions == nil {
			l.Sessions = map[string]*seen{}
		}
		s := l.Sessions[e.Session]
		if s == nil {
			s = &seen{First: now.Unix(), From: forkedFrom(e.Transcript)}
			l.Sessions[e.Session] = s
		}
		s.Last = now.Unix()
	}
	if commit != l.Commit {
		if err := l.update(root, commit); err != nil {
			return err
		}
	}
	switch {
	case e.Start:
		command := e.Command
		if len(command) > commandLimit {
			command = command[:commandLimit]
		}
		l.Windows = append(l.Windows, window{e.Call, e.Session, e.Path, now.Unix(), command})
	case e.End:
		l.Windows = slices.DeleteFunc(l.Windows, func(w window) bool { return w.Call == e.Call })
	}
	return nil
}

// update gives what changed since the last record to the tool calls open meanwhile, then keeps
// only the owners of lines the working copy still changes.
func (l *ledger) update(root, commit string) error {
	if l.Commit != "" {
		// An old commit jj no longer has leaves the changes since unowned.
		if changed, err := diffOf(root, commit, "--from", l.Commit, "--to", commit); err == nil {
			for _, d := range changed {
				l.apply(d, l.owner(d.Path))
			}
		}
	}
	edits, err := diffOf(root, commit, "-r", commit)
	if err != nil {
		return err
	}
	l.normalize(edits)
	l.Commit = commit
	return nil
}

// owner is who made a change to path: the one session whose open call names the file, else the
// one session with a call open that may write any. When several sessions have such calls open, the
// one whose commands name the path wrote it, by the path or else by its file name.
func (l *ledger) owner(path string) string {
	if who, ok := l.as[path]; ok {
		return who
	}
	exact, any, named, called := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	file := filepath.Base(path)
	for _, w := range l.Windows {
		switch w.Path {
		case path:
			exact[w.Session] = true
		case "":
			any[w.Session] = true
			if strings.Contains(w.Command, path) {
				named[w.Session] = true
			} else if strings.Contains(w.Command, file) {
				called[w.Session] = true
			}
		}
	}
	pick := exact
	switch {
	case len(exact) > 0:
	case len(any) > 1 && len(named) == 1:
		pick = named
	case len(any) > 1 && len(named) == 0 && len(called) == 1:
		pick = called
	default:
		pick = any
	}
	switch len(pick) {
	case 0:
		return ""
	case 1:
		for s := range pick {
			return s
		}
	}
	return ambiguous
}

// apply moves the path's owners through a change made by who.
func (l *ledger) apply(d fileDiff, who string) {
	o := l.Files[d.Path]
	if o == nil {
		o = &owners{}
	}
	if d.Binary {
		o.Binary = who
	} else {
		o.shift(d.Hunks, who)
	}
	if o.empty() {
		delete(l.Files, d.Path)
	} else {
		l.Files[d.Path] = o
	}
}

// shift moves the path's owners through a change made by who. The lines it writes are who's, and
// so are the base's lines it takes out; replacing a line, who also takes over what that line's
// writer took out at its place.
func (o *owners) shift(hunks []hunk, who string) {
	end := len(o.Lines)
	for _, h := range hunks {
		end = max(end, h.OldStart+h.OldLen)
	}
	old := make([]string, end)
	copy(old, o.Lines)
	pending := maps.Clone(o.Removed)
	var lines []string
	removed := map[int][]removal{}
	at, d := 0, 0 // the next old line, and how far the hunks so far moved it
	keep := func(to int) {
		for ; at < to; at++ {
			if rs, ok := pending[at]; ok {
				removed[at+d] = append(removed[at+d], rs...)
				delete(pending, at)
			}
			lines = append(lines, old[at])
		}
	}
	for _, h := range hunks {
		keep(h.OldStart)
		var taken []removal
		for k := h.OldStart; k <= h.OldStart+h.OldLen; k++ {
			if k == h.OldStart+h.OldLen && k > h.OldStart {
				break // the removals before the line after the hunk stay before it
			}
			for _, r := range pending[k] {
				if h.NewLen > 0 && k < h.OldStart+h.OldLen && old[k] != "" && r.Who == old[k] {
					r.Who = who
				}
				taken = appendRemoval(taken, r)
			}
			delete(pending, k)
			if k < h.OldStart+h.OldLen && old[k] == "" && k-h.OldStart < len(h.Old) {
				taken = appendRemoval(taken, removal{Who: who, Lines: []string{h.Old[k-h.OldStart]}})
			}
		}
		if len(taken) > 0 {
			removed[h.NewStart] = append(removed[h.NewStart], taken...)
		}
		for range h.NewLen {
			lines = append(lines, who)
		}
		at, d = h.OldStart+h.OldLen, h.NewStart+h.NewLen-h.OldStart-h.OldLen
	}
	keep(end)
	for g, rs := range pending {
		removed[g+d] = append(removed[g+d], rs...)
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	o.Lines, o.Removed = lines, removed
}

// appendRemoval adds r to rs, joining it to the last removal when the same owner made both.
func appendRemoval(rs []removal, r removal) []removal {
	if n := len(rs); n > 0 && rs[n-1].Who == r.Who && len(rs[n-1].Lines) > 0 && len(r.Lines) > 0 {
		rs[n-1].Lines = append(slices.Clip(rs[n-1].Lines), r.Lines...)
		return rs
	}
	return append(rs, r)
}

// align lines up the removals at the hunk with the base's lines it takes out, in order. It keeps
// those the hunk still takes out, dropping one whose lines the base no longer holds, as after a
// publish or sync, and those the ledger kept no lines of. exact says every line the hunk takes out
// is one of a kept removal's.
func (o *owners) align(h hunk) (kept map[int][]removal, exact bool) {
	kept = map[int][]removal{}
	exact = true
	next := 0 // the first of the hunk's taken-out lines no removal accounts for
	for g := h.NewStart; g <= h.NewStart+h.NewLen; g++ {
		for _, r := range o.removals(g) {
			if len(r.Lines) == 0 {
				kept[g] = append(kept[g], r)
				exact = false
				continue
			}
			at := next
			for at+len(r.Lines) <= len(h.Old) && !slices.Equal(h.Old[at:at+len(r.Lines)], r.Lines) {
				at++
			}
			if at+len(r.Lines) > len(h.Old) {
				continue
			}
			exact = exact && at == next
			kept[g] = append(kept[g], r)
			next = at + len(r.Lines)
		}
	}
	return kept, exact && next == len(h.Old)
}

func (o *owners) removals(g int) []removal {
	if o == nil {
		return nil
	}
	return o.Removed[g]
}

// normalize keeps the owners of what the working copy changes now; published, reverted and
// merged edits leave the ledger.
func (l *ledger) normalize(edits []fileDiff) {
	keep := map[string]*owners{}
	for _, d := range edits {
		o := l.Files[d.Path]
		if o == nil {
			continue
		}
		n := &owners{Binary: o.Binary}
		if !d.Binary {
			n.Binary = ""
			for _, h := range d.Hunks {
				for i := h.NewStart; i < h.NewStart+h.NewLen; i++ {
					for len(n.Lines) <= i {
						n.Lines = append(n.Lines, "")
					}
					n.Lines[i] = o.line(i)
				}
				kept, _ := o.align(h)
				for g, rs := range kept {
					n.remove(g, rs...)
				}
			}
		}
		if !n.empty() {
			keep[d.Path] = n
		}
	}
	l.Files = keep
}

// hunk is one change of a diff without context. Starts count from 0; an empty range's start is the
// gap before that line.
type hunk struct {
	OldStart, OldLen, NewStart, NewLen int
	Old                                []string // the lines it removes, with their line endings
}

type fileDiff struct {
	Path           string
	Added, Deleted bool
	Binary         bool
	Hunks          []hunk
}

// diffOf lists, as jj's Git diff with no context, the changes of a diff ending at the commit to;
// a renamed or copied file is a new file there.
func diffOf(root, to string, args ...string) ([]fileDiff, error) {
	out, err := jjOut(root, append([]string{"--ignore-working-copy", "diff", "--git", "--context=0"}, args...)...)
	if err != nil {
		return nil, err
	}
	diffs, renamed := parseDiff(out)
	for _, r := range renamed {
		content, err := fileAt(root, to, r.to)
		if err != nil {
			return nil, err
		}
		lines := splitLines(content)
		if r.from != "" {
			// What the old path held is the new one's lines with the changes undone.
			old := revert(lines, r.hunks, nil)
			diffs = append(diffs, fileDiff{Path: r.from, Deleted: true, Hunks: []hunk{{OldLen: len(old), Old: old}}})
		}
		diffs = append(diffs, fileDiff{Path: r.to, Added: true, Hunks: []hunk{{NewLen: len(lines)}}})
	}
	// A binary or empty file is one change without lines.
	for i := range diffs {
		if d := &diffs[i]; d.Binary || len(d.Hunks) == 0 && (d.Added || d.Deleted) {
			d.Hunks = []hunk{{}}
		}
	}
	slices.SortFunc(diffs, func(a, b fileDiff) int { return strings.Compare(a.Path, b.Path) })
	return slices.DeleteFunc(diffs, func(d fileDiff) bool { return len(d.Hunks) == 0 }), nil
}

type rename struct {
	from, to string // from is "" for a copy
	hunks    []hunk
}

// parseDiff reads a Git diff without context. Hunk line counts end each hunk, so no content line
// is taken for a header.
func parseDiff(out string) ([]fileDiff, []rename) {
	var diffs []fileDiff
	var renamed []rename
	var d *fileDiff
	var r *rename
	removed := false // the last content line was an old one
	noNewline := func() {
		if n := len(d.Hunks); removed && n > 0 {
			old := d.Hunks[n-1].Old
			old[len(old)-1] = strings.TrimSuffix(old[len(old)-1], "\n")
		}
	}
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 1<<30)
	finish := func() {
		switch {
		case r != nil:
			r.hunks = d.Hunks
			renamed = append(renamed, *r)
		case d != nil:
			diffs = append(diffs, *d)
		}
		d, r = nil, nil
	}
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "diff --git a/"):
			finish()
			rest := strings.TrimPrefix(line, "diff --git ")
			d = &fileDiff{Path: rest[2 : 2+(len(rest)-5)/2]}
		case d == nil:
		case strings.HasPrefix(line, "new file mode"):
			d.Added = true
		case strings.HasPrefix(line, "deleted file mode"):
			d.Deleted = true
		case strings.HasPrefix(line, "rename from "):
			r = &rename{from: strings.TrimPrefix(line, "rename from ")}
		case strings.HasPrefix(line, "copy from "):
			r = &rename{}
		case strings.HasPrefix(line, "rename to "), strings.HasPrefix(line, "copy to "):
			_, r.to, _ = strings.Cut(line, " to ")
			d.Path = r.to
		case strings.HasPrefix(line, "+++ b/"):
			d.Path = strings.TrimPrefix(line, "+++ b/")
		case strings.HasPrefix(line, "--- a/"):
			d.Path = strings.TrimPrefix(line, "--- a/")
		case strings.HasPrefix(line, "Binary files "):
			d.Binary = true
		case strings.HasPrefix(line, "@@ -"):
			h := parseHeader(line)
			d.Hunks = append(d.Hunks, h)
			for i := 0; i < h.OldLen+h.NewLen && sc.Scan(); i++ {
				text := sc.Text()
				switch {
				case strings.HasPrefix(text, `\`):
					noNewline()
					i--
				case strings.HasPrefix(text, "-"):
					old := &d.Hunks[len(d.Hunks)-1].Old
					*old = append(*old, text[1:]+"\n")
					removed = true
				default:
					removed = false
				}
			}
		case strings.HasPrefix(line, `\`):
			noNewline()
		}
	}
	finish()
	return diffs, renamed
}

// parseHeader reads "@@ -a,b +c,d @@".
func parseHeader(line string) hunk {
	fields := strings.Fields(line)
	start := func(field string) (int, int) {
		a, b, found := strings.Cut(field[1:], ",")
		s, _ := strconv.Atoi(a)
		n := 1
		if found {
			n, _ = strconv.Atoi(b)
		}
		if n > 0 {
			s--
		}
		return s, n
	}
	h := hunk{}
	h.OldStart, h.OldLen = start(fields[1])
	h.NewStart, h.NewLen = start(fields[2])
	return h
}

func fileAt(root, commit, path string) ([]byte, error) {
	out, err := jjCmd(root, "--ignore-working-copy", "file", "show", "-r", commit, fileset([]string{path})[0]).Output()
	if err != nil {
		return nil, fmt.Errorf("jj file show %s: %w", path, err)
	}
	return out, nil
}

func splitLines(content []byte) []string {
	if len(content) == 0 {
		return nil
	}
	lines := strings.SplitAfter(string(content), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// revert undoes the hunks in the lines they produced, putting in place of each what with gives
// for it, or without with the lines it took out.
func revert(lines []string, hunks []hunk, with func(i int, h hunk) []string) []string {
	var out []string
	at := 0
	for i, h := range hunks {
		if h.NewStart > len(lines) || h.NewStart+h.NewLen > len(lines) {
			break
		}
		out = append(out, lines[at:h.NewStart]...)
		if with != nil {
			out = append(out, with(i, h)...)
		} else {
			out = append(out, h.Old...)
		}
		at = h.NewStart + h.NewLen
	}
	return append(out, lines[min(at, len(lines)):]...)
}

// whose lists who wrote a hunk of the path: "" stands for unowned lines.
func (o *owners) whose(h hunk) []string {
	set := map[string]bool{}
	for i := h.NewStart; i < h.NewStart+h.NewLen; i++ {
		set[o.line(i)] = true
	}
	deleted := false
	for g := h.NewStart; g <= h.NewStart+h.NewLen; g++ {
		for _, r := range o.removals(g) {
			deleted = true
			set[r.Who] = true
		}
	}
	if h.NewLen == 0 && !deleted {
		set[""] = true
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

// lines names a hunk by the working copy's lines, as refusals and claims do.
func (h hunk) lines() (int, int) { return h.NewStart + 1, h.NewStart + max(h.NewLen, 1) }

func (h hunk) name(path string) string {
	if from, to := h.lines(); from != to {
		return fmt.Sprintf("%s:%d-%d", path, from, to)
	}
	return fmt.Sprintf("%s:%d", path, h.NewStart+1)
}

func short(session string) string { return session[:min(8, len(session))] }

// picked is the content a publish gives each path: its base plus the session's hunks.
type picked struct {
	path    string
	content []byte
	exists  bool
	mode    os.FileMode
	link    string // the target, for a symbolic link
}

// pick brings the ledger up to date and builds each path from its base and the session's own
// edits. A hunk the session wrote with others gives only its lines, and keeps the base's lines
// the others took out. It refuses a path with a hunk nobody or several sessions at once may have
// written, or one where the ledger cannot tell whose the lines it takes out are. Without a
// session, every hunk is taken. With every, a path holding only other sessions' hunks is built
// too, as its base.
func (c Checkout) pick(session string, paths []string, every bool) ([]picked, error) {
	var out []picked
	var refused []string
	err := withLedger(c.Root, func(l *ledger) error {
		if err := l.record(c.Root, Event{}); err != nil {
			return err
		}
		edits, err := diffOf(c.Root, l.Commit, append([]string{"-r", l.Commit}, fileset(paths)...)...)
		if err != nil {
			return err
		}
		// A path names a file: one with no edits must be here, unchanged since it was published.
		var unknown []string
		for _, path := range paths {
			if slices.ContainsFunc(edits, func(d fileDiff) bool { return d.Path == path }) {
				continue
			}
			if info, err := os.Lstat(filepath.Join(c.Root, path)); err != nil {
				unknown = append(unknown, path+": no such file")
			} else if info.IsDir() {
				unknown = append(unknown, path+": a folder; name its files")
			}
		}
		if len(unknown) > 0 {
			return fmt.Errorf("nothing was published; these paths are not files of the checkout:\n  %s",
				strings.Join(unknown, "\n  "))
		}
		for _, d := range edits {
			if !slices.Contains(paths, d.Path) {
				continue // the other side of a rename
			}
			var lines []string
			if !d.Deleted {
				content, err := fileAt(c.Root, l.Commit, d.Path)
				if err != nil {
					return err
				}
				lines = splitLines(content)
			}
			before := len(refused)
			o := l.Files[d.Path]
			own := map[int]bool{}        // the hunks the session wrote alone
			shared := map[int][]string{} // what each hunk the session wrote with others gives
			for i, h := range d.Hunks {
				who := l.whose(o, h, d.Binary)
				problem := ""
				switch {
				case session == "" || slices.Equal(who, []string{session}):
					own[i] = true
				case slices.Contains(who, ambiguous):
					problem = "ambiguous: written while several sessions' tool calls ran"
				case slices.Contains(who, ""):
					problem = "unowned: written outside any session's tool call"
				case !slices.Contains(who, session):
				case d.Binary:
					problem = "also written by " + others(who, session)
				default:
					if part, ok := l.split(o, h, lines, session); ok {
						shared[i] = part
					} else {
						problem = "also written by " + others(who, session) + ", which took out lines there too"
					}
				}
				if problem != "" {
					name := h.name(d.Path)
					if d.Binary {
						name = d.Path
					}
					refused = append(refused, name+" "+problem)
				}
			}
			if len(own)+len(shared) == 0 && !every {
				if len(refused) == before {
					fmt.Printf("%s holds only other sessions' edits; it stays here (\"git-gui claim --all %s\" takes them).\n", d.Path, d.Path)
				}
				continue
			}
			p := picked{path: d.Path, exists: !(d.Deleted && len(own) == len(d.Hunks))}
			switch {
			case d.Binary && !d.Deleted:
				content, err := fileAt(c.Root, l.Commit, d.Path)
				if err != nil {
					return err
				}
				p.content = content
			case !d.Binary && p.exists:
				p.content = []byte(strings.Join(revert(lines, d.Hunks, func(i int, h hunk) []string {
					switch {
					case own[i]:
						return lines[h.NewStart : h.NewStart+h.NewLen]
					case shared[i] != nil:
						return shared[i]
					}
					return h.Old
				}), ""))
			}
			if info, err := os.Lstat(filepath.Join(c.Root, d.Path)); err == nil {
				p.mode = info.Mode()
				if info.Mode()&os.ModeSymlink != 0 {
					if len(own) != len(d.Hunks) {
						refused = append(refused, d.Path+" is a symbolic link other sessions also changed")
					}
					p.link, _ = os.Readlink(filepath.Join(c.Root, d.Path))
				}
			}
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(refused) > 0 {
		return nil, fmt.Errorf("these edits are not this session's alone, so nothing was published:\n  %s\n"+
			"Take unowned or ambiguous ones with \"git-gui claim PATH[:LINES]\", and shared ones or other sessions' with \"git-gui claim --all PATH[:LINES]\"",
			strings.Join(refused, "\n  "))
	}
	return out, nil
}

// split builds what a hunk the session wrote with other sessions gives it: its own lines, and the
// base's lines that others took out. ok is false when the ledger cannot tell whose the lines the
// hunk takes out are.
func (l *ledger) split(o *owners, h hunk, lines []string, session string) (part []string, ok bool) {
	kept, exact := o.align(h)
	if !exact {
		return nil, false
	}
	part = []string{}
	for g := h.NewStart; g <= h.NewStart+h.NewLen; g++ {
		for _, r := range kept[g] {
			if l.heir(r.Who) != session {
				part = append(part, r.Lines...)
			}
		}
		if g < h.NewStart+h.NewLen && l.heir(o.line(g)) == session {
			part = append(part, lines[g])
		}
	}
	return part, true
}

func (o *owners) binaryOwner() string {
	if o == nil {
		return ""
	}
	return o.Binary
}

func others(who []string, session string) string {
	var names []string
	for _, s := range who {
		switch s {
		case session:
		case "":
			names = append(names, "unowned edits")
		case ambiguous:
			names = append(names, "ambiguous edits")
		default:
			names = append(names, "session "+short(s))
		}
	}
	return strings.Join(names, ", ")
}

// stage writes the picked contents where jj's diff editor finds them: squash and restore take
// them for the paths with "--tool git-gui-hunks" and the returned arguments.
func (c Checkout) stage(picks []picked) ([]string, func(), error) {
	dir, err := os.MkdirTemp(filepath.Join(c.Common, "git-gui"), "hunks-")
	if err != nil {
		if err = os.MkdirAll(filepath.Join(c.Common, "git-gui"), 0o755); err == nil {
			dir, err = os.MkdirTemp(filepath.Join(c.Common, "git-gui"), "hunks-")
		}
		if err != nil {
			return nil, func() {}, err
		}
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	tree, gone := filepath.Join(dir, "tree"), filepath.Join(dir, "deleted")
	var deleted []byte
	for _, p := range picks {
		target := filepath.Join(tree, filepath.FromSlash(p.path))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			cleanup()
			return nil, func() {}, err
		}
		switch {
		case !p.exists:
			deleted = append(append(deleted, p.path...), 0)
		case p.link != "":
			err = os.Symlink(p.link, target)
		default:
			perm := os.FileMode(0o644)
			if p.mode&0o111 != 0 {
				perm = 0o755
			}
			err = os.WriteFile(target, p.content, perm)
		}
		if err != nil {
			cleanup()
			return nil, func() {}, err
		}
	}
	if err := os.WriteFile(gone, deleted, 0o644); err != nil {
		cleanup()
		return nil, func() {}, err
	}
	// The editor's right side becomes the picked contents.
	config := fmt.Sprintf("[merge-tools.git-gui-hunks]\nprogram = \"sh\"\nedit-args = [\"-c\", %s, %s, %s, \"$right\"]\n",
		strconv.Quote(`cp -a "$0"/. "$2"/ && cd "$2" && xargs -0 -r rm -f -- < "$1"`), strconv.Quote(tree), strconv.Quote(gone))
	file := filepath.Join(dir, "tool.toml")
	if err := os.WriteFile(file, []byte(config), 0o644); err != nil {
		cleanup()
		return nil, func() {}, err
	}
	return []string{"--config-file", file, "--tool", "git-gui-hunks"}, cleanup, nil
}

// Claim gives the session the unowned and ambiguous edits of the path, and with all also those
// other sessions wrote, alone or with it. It takes the hunks touching lines from to to of the
// working copy when to is not 0, and returns how many hunks it took.
func Claim(dir, session, path string, from, to int, all bool) (int, error) {
	c, err := Open(dir)
	if err != nil {
		return 0, err
	}
	if session == "" {
		return 0, fmt.Errorf("no session to claim for; pass --session or run it from Claude Code (%s)", SessionEnv)
	}
	takes := func(who []string) bool {
		if all {
			return !slices.Equal(who, []string{session})
		}
		return slices.Contains(who, "") || slices.Contains(who, ambiguous)
	}
	taken := 0
	err = withLedger(c.Root, func(l *ledger) error {
		if err := l.record(c.Root, Event{}); err != nil {
			return err
		}
		edits, err := diffOf(c.Root, l.Commit, "-r", l.Commit, fileset([]string{path})[0])
		if err != nil {
			return err
		}
		for _, d := range edits {
			if d.Path != path {
				continue
			}
			o := l.Files[path]
			if o == nil {
				o = &owners{}
			}
			if d.Binary {
				if takes(l.whose(o, hunk{}, true)) {
					o.Binary = session
					taken++
				}
				l.Files[path] = o
				continue
			}
			for _, h := range d.Hunks {
				if first, last := h.lines(); to != 0 && (last < from || first > to) {
					continue
				}
				if !takes(l.whose(o, h, false)) {
					continue
				}
				taken++
				for i := h.NewStart; i < h.NewStart+h.NewLen; i++ {
					for len(o.Lines) <= i {
						o.Lines = append(o.Lines, "")
					}
					if all || o.Lines[i] == "" || o.Lines[i] == ambiguous {
						o.Lines[i] = session
					}
				}
				for g := h.NewStart; g <= h.NewStart+h.NewLen; g++ {
					for i, r := range o.removals(g) {
						if all || r.Who == "" || r.Who == ambiguous {
							o.Removed[g][i].Who = session
						}
					}
				}
				l.settle(o, h, session)
			}
			l.Files[path] = o
		}
		return nil
	})
	return taken, err
}

// published notes that the branch's commits hold the session's hunks.
func (c Checkout) published(branch, session string) error {
	return withLedger(c.Root, func(l *ledger) error {
		if l.Branches == nil {
			l.Branches = map[string][]string{}
		}
		if !slices.Contains(l.Branches[branch], session) {
			l.Branches[branch] = append(l.Branches[branch], session)
			slices.Sort(l.Branches[branch])
		}
		return nil
	})
}

// returning runs op, which puts the edits of the branch's commits in revset back into the working
// copy, and gives them to the session that published them: edits several sessions published are
// ambiguous, and those of a branch published without one unowned. The files stay as they are and
// the base loses the edits, so what comes back is what the working copy's diff covers only after.
func (c Checkout) returning(branch, revset string, op func() error) error {
	return withLedger(c.Root, func(l *ledger) error {
		if err := l.record(c.Root, Event{}); err != nil {
			return err
		}
		paths, err := files(c.Root, revset)
		if err != nil || len(paths) == 0 {
			return err
		}
		before, err := diffOf(c.Root, l.Commit, append([]string{"-r", l.Commit}, fileset(paths)...)...)
		if err != nil {
			return err
		}
		if err := op(); err != nil {
			return err
		}
		if err := l.record(c.Root, Event{}); err != nil {
			return err
		}
		after, err := diffOf(c.Root, l.Commit, append([]string{"-r", l.Commit}, fileset(paths)...)...)
		if err != nil {
			return err
		}
		who := ambiguous
		switch sessions := l.Branches[branch]; {
		case len(sessions) == 0:
			return nil
		case len(sessions) == 1:
			who = l.heir(sessions[0])
		}
		had := map[string]map[int]bool{} // what the working copy's diff covered before, by path
		for _, d := range before {
			had[d.Path] = covered(d)
		}
		for _, d := range after {
			o := l.Files[d.Path]
			if o == nil {
				o = &owners{}
			}
			if d.Binary && had[d.Path] == nil {
				o.Binary = who
			}
			for _, h := range d.Hunks {
				if d.Binary {
					break
				}
				fresh := false
				for i := h.NewStart; i < h.NewStart+h.NewLen; i++ {
					if !had[d.Path][i] {
						for len(o.Lines) <= i {
							o.Lines = append(o.Lines, "")
						}
						o.Lines[i] = who
						fresh = true
					}
				}
				deletion := h.NewLen == 0 && !had[d.Path][-h.NewStart-1]
				if (fresh || deletion) && !l.settle(o, h, who) && deletion {
					o.remove(h.NewStart, removal{Who: who})
				}
			}
			if !o.empty() {
				l.Files[d.Path] = o
			}
		}
		return nil
	})
}

// settle gives the lines the hunk takes out to who when all else in it is who's, so that a later
// split can tell them apart, and says whether it did.
func (l *ledger) settle(o *owners, h hunk, who string) bool {
	for i := h.NewStart; i < h.NewStart+h.NewLen; i++ {
		if l.heir(o.line(i)) != who {
			return false
		}
	}
	for g := h.NewStart; g <= h.NewStart+h.NewLen; g++ {
		for _, r := range o.removals(g) {
			if l.heir(r.Who) != who {
				return false
			}
		}
	}
	for g := h.NewStart; g <= h.NewStart+h.NewLen; g++ {
		delete(o.Removed, g)
	}
	if h.OldLen > 0 {
		o.remove(h.NewStart, removal{Who: who, Lines: slices.Clone(h.Old)})
	}
	return true
}

// covered lists the working-copy lines a path's diff changes, and as -g-1 the gaps g its
// deletions are at.
func covered(d fileDiff) map[int]bool {
	out := map[int]bool{}
	for _, h := range d.Hunks {
		for i := h.NewStart; i < h.NewStart+h.NewLen; i++ {
			out[i] = true
		}
		if h.NewLen == 0 {
			out[-h.NewStart-1] = true
		}
	}
	return out
}

// forgetPublishers drops what the ledger knows of branches that left the checkout.
func (c Checkout) forgetPublishers(branches ...string) {
	_ = withLedger(c.Root, func(l *ledger) error {
		for _, b := range branches {
			delete(l.Branches, b)
		}
		return nil
	})
}

// SessionEdits is one session's share of the working copy's uncommitted edits.
type SessionEdits struct {
	ID, Title string
	Paths     []string
}

// Edits says who wrote the working copy's uncommitted edits, as the last record saw them:
// Unattributed holds, by path, the hunks no single session wrote.
type Edits struct {
	Sessions     []SessionEdits
	Unattributed map[string][]string
}

// Owners reads who wrote the edits of the checkout containing dir, without snapshotting it; the
// daemon and the hooks keep the ledger current.
func Owners(dir string) (Edits, error) {
	out := Edits{Unattributed: map[string][]string{}}
	c, err := Open(dir)
	if err != nil {
		return out, err
	}
	byID := map[string]*SessionEdits{}
	err = withLedger(c.Root, func(l *ledger) error {
		if l.Commit == "" {
			return nil
		}
		edits, err := diffOf(c.Root, l.Commit, "-r", l.Commit)
		if err != nil {
			return err
		}
		for _, d := range edits {
			o := l.Files[d.Path]
			for _, h := range d.Hunks {
				who := l.whose(o, h, d.Binary)
				for _, s := range who {
					switch s {
					case "", ambiguous:
						out.Unattributed[d.Path] = append(out.Unattributed[d.Path], h.name(d.Path))
					default:
						e := byID[s]
						if e == nil {
							e = &SessionEdits{ID: s}
							byID[s] = e
						}
						if !slices.Contains(e.Paths, d.Path) {
							e.Paths = append(e.Paths, d.Path)
						}
					}
				}
			}
		}
		return nil
	})
	for _, e := range byID {
		e.Title = SessionTitle(e.ID)
		out.Sessions = append(out.Sessions, *e)
	}
	slices.SortFunc(out.Sessions, func(a, b SessionEdits) int { return strings.Compare(a.Title, b.Title) })
	return out, err
}

// SessionTitle is the title Claude Code shows for a session, kept in its transcript, or the start
// of its ID.
func SessionTitle(id string) string {
	home, _ := os.UserHomeDir()
	found, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", filepath.Base(id)+".jsonl"))
	for _, path := range found {
		if title := lastTitle(path); title != "" {
			return title
		}
	}
	return "session " + short(id)
}

var titles = map[string]struct {
	mod   time.Time
	title string
}{}

// lastTitle reads the newest title a transcript records. Claude Code repeats it often, so the
// file's end holds it.
func lastTitle(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	if cached, ok := titles[path]; ok && cached.mod.Equal(info.ModTime()) {
		return cached.title
	}
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	const tail = 1 << 20
	offset := max(info.Size()-tail, 0)
	data := make([]byte, info.Size()-offset)
	if _, err := file.ReadAt(data, offset); err != nil {
		return ""
	}
	title := ""
	const key = `"customTitle":`
	if i := strings.LastIndex(string(data), key); i >= 0 {
		_ = json.NewDecoder(strings.NewReader(string(data[i+len(key):]))).Decode(&title)
	}
	titles[path] = struct {
		mod   time.Time
		title string
	}{info.ModTime(), title}
	return title
}
