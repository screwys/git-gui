package publish

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
// ran. Edit, Write and NotebookEdit name their file; a Bash call may write any. A change made while
// no call ran is unowned and one made while two sessions' calls ran is ambiguous; neither is
// guessed. Publish takes the session's own hunks of each path and leaves the rest here.

const (
	ambiguous = "*" // the owner of a change made while two sessions' tool calls ran
	// A tool call open this long lost its closing hook; foreground commands stop after 10 minutes.
	windowLimit = 20 * time.Minute
)

// SessionEnv names the Claude Code session in the environment its commands run with.
const SessionEnv = "CLAUDE_CODE_SESSION_ID"

// Event is what a hook reports: a tool call of a session starting or ending. Path is the one file
// an Edit or Write call writes, relative to the workspace root.
type Event struct {
	Session, Call, Path string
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
}

// owners says who wrote a path's edits: Lines[i] wrote the working copy's line i, Gaps[i] deleted
// the lines that stood before line i (Gaps at the line count, those at the end). Sessions that
// deleted lines at one place are joined by commas. "" is unowned.
type owners struct {
	Lines  []string       `json:"-"`
	Gaps   map[int]string `json:"gaps,omitempty"`
	Binary string         `json:"binary,omitempty"`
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
	return nil
}

func (o *owners) line(i int) string {
	if o == nil || i >= len(o.Lines) {
		return ""
	}
	return o.Lines[i]
}

func (o *owners) empty() bool {
	return o.Binary == "" && len(o.Gaps) == 0 && !slices.ContainsFunc(o.Lines, func(s string) bool { return s != "" })
}

func addOwner(gaps map[int]string, gap int, who string) {
	if who == "" {
		return
	}
	all := strings.Split(gaps[gap], ",")
	if gaps[gap] == "" {
		all = nil
	}
	if !slices.Contains(all, who) {
		all = append(all, who)
		slices.Sort(all)
	}
	gaps[gap] = strings.Join(all, ",")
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
		l.Windows = append(l.Windows, window{e.Call, e.Session, e.Path, now.Unix()})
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
// one session with a call open that may write any.
func (l *ledger) owner(path string) string {
	if who, ok := l.as[path]; ok {
		return who
	}
	exact, any := map[string]bool{}, map[string]bool{}
	for _, w := range l.Windows {
		switch w.Path {
		case path:
			exact[w.Session] = true
		case "":
			any[w.Session] = true
		}
	}
	pick := exact
	if len(exact) == 0 {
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

func (o *owners) shift(hunks []hunk, who string) {
	end := len(o.Lines)
	for _, h := range hunks {
		end = max(end, h.OldStart+h.OldLen)
	}
	old := make([]string, end)
	copy(old, o.Lines)
	var lines []string
	gaps := map[int]string{}
	i := 0
	for _, h := range hunks {
		lines = append(lines, old[i:h.OldStart]...)
		for range h.NewLen {
			lines = append(lines, who)
		}
		if h.NewLen == 0 {
			addOwner(gaps, h.NewStart, who)
		}
		i = h.OldStart + h.OldLen
	}
	lines = append(lines, old[i:]...)
	for g, all := range o.Gaps {
		for _, s := range strings.Split(all, ",") {
			addOwner(gaps, movedGap(g, hunks), s)
		}
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	o.Lines, o.Gaps = lines, gaps
}

// movedGap is where the gap before old line g is after the hunks; one inside replaced lines joins
// what replaced them.
func movedGap(g int, hunks []hunk) int {
	d := 0
	for _, h := range hunks {
		if g <= h.OldStart {
			return g + d
		}
		if g < h.OldStart+h.OldLen {
			return h.NewStart
		}
		d = h.NewStart + h.NewLen - h.OldStart - h.OldLen
	}
	return g + d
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
		n := &owners{Binary: o.Binary, Gaps: map[int]string{}}
		if !d.Binary {
			n.Binary = ""
			for _, h := range d.Hunks {
				for i := h.NewStart; i < h.NewStart+h.NewLen; i++ {
					for len(n.Lines) <= i {
						n.Lines = append(n.Lines, "")
					}
					n.Lines[i] = o.line(i)
				}
				for g := h.NewStart; g <= h.NewStart+h.NewLen; g++ {
					if all, ok := o.Gaps[g]; ok {
						n.Gaps[g] = all
					}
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
			old := revert(lines, r.hunks)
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

// revert undoes the hunks, which keep is true for, in the lines they produced.
func revert(lines []string, hunks []hunk, keep ...func(hunk) bool) []string {
	var out []string
	at := 0
	for _, h := range hunks {
		if h.NewStart > len(lines) || h.NewStart+h.NewLen > len(lines) {
			break
		}
		out = append(out, lines[at:h.NewStart]...)
		if len(keep) > 0 && keep[0](h) {
			out = append(out, lines[h.NewStart:h.NewStart+h.NewLen]...)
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
	if o != nil {
		for g := h.NewStart; g <= h.NewStart+h.NewLen; g++ {
			if all, ok := o.Gaps[g]; ok {
				deleted = true
				for _, s := range strings.Split(all, ",") {
					set[s] = true
				}
			}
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
// hunks. It refuses a path with a hunk the session shares with another or that nobody or several
// sessions may have written. Without a session, every hunk is taken. With every, a path holding
// only other sessions' hunks is built too, as its base.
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
			before := len(refused)
			o := l.Files[d.Path]
			own := map[int]bool{}
			for i, h := range d.Hunks {
				who := l.whose(o, h, d.Binary)
				problem := ""
				switch {
				case session == "" || slices.Equal(who, []string{session}):
					own[i] = true
				case slices.Contains(who, session):
					problem = "also written by " + others(who, session)
				case slices.Contains(who, ambiguous):
					problem = "ambiguous: written while several sessions' tool calls ran"
				case slices.Contains(who, ""):
					problem = "unowned: written outside any session's tool call"
				}
				if problem != "" {
					name := h.name(d.Path)
					if d.Binary {
						name = d.Path
					}
					refused = append(refused, name+" "+problem)
				}
			}
			if len(own) == 0 && !every {
				if len(refused) == before {
					fmt.Printf("%s holds only other sessions' edits; it stays here (\"git-gui claim --all %s\" takes them).\n", d.Path, d.Path)
				}
				continue
			}
			p := picked{path: d.Path, exists: !(d.Deleted && len(own) == len(d.Hunks))}
			switch {
			case !d.Deleted:
				content, err := fileAt(c.Root, l.Commit, d.Path)
				if err != nil {
					return err
				}
				p.content = content
				if !d.Binary {
					p.content = []byte(strings.Join(revertOwn(splitLines(content), d.Hunks, own), ""))
				}
			case p.exists:
				p.content = []byte(strings.Join(revertOwn(nil, d.Hunks, own), ""))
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

func revertOwn(lines []string, hunks []hunk, own map[int]bool) []string {
	i := -1
	return revert(lines, hunks, func(hunk) bool { i++; return own[i] })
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
			if o.Gaps == nil {
				o.Gaps = map[int]string{}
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
					if owners, ok := o.Gaps[g]; ok && !all {
						kept := slices.DeleteFunc(strings.Split(owners, ","), func(s string) bool { return s == ambiguous })
						if len(kept) == len(strings.Split(owners, ",")) {
							continue
						}
						delete(o.Gaps, g)
						for _, s := range kept {
							addOwner(o.Gaps, g, s)
						}
						addOwner(o.Gaps, g, session)
					} else if ok {
						o.Gaps[g] = session
					}
				}
				if h.NewLen == 0 {
					addOwner(o.Gaps, h.NewStart, session)
				}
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
			if o.Gaps == nil {
				o.Gaps = map[int]string{}
			}
			if d.Binary && had[d.Path] == nil {
				o.Binary = who
			}
			for at := range covered(d) {
				switch {
				case had[d.Path][at] || d.Binary:
				case at < 0:
					addOwner(o.Gaps, -at-1, who)
				default:
					for len(o.Lines) <= at {
						o.Lines = append(o.Lines, "")
					}
					o.Lines[at] = who
				}
			}
			if !o.empty() {
				l.Files[d.Path] = o
			}
		}
		return nil
	})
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
