package publish

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// scratch is a jj checkout of one file, f, whose ledger has been started.
type scratch struct {
	t    *testing.T
	root string
	c    Checkout
}

func newScratch(t *testing.T) *scratch {
	if _, err := exec.LookPath("jj"); err != nil {
		t.Skip("jj is not installed")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	config := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(config, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JJ_CONFIG", config)
	t.Setenv("JJ_USER", "test")
	t.Setenv("JJ_EMAIL", "test@example.com")
	s := &scratch{t: t, root: t.TempDir()}
	s.run("git", "init", "--colocate")
	s.write("1", "2", "3", "4", "5", "6", "7", "8", "9")
	s.run("commit", "-m", "base")
	var err error
	if s.c, err = Open(s.root); err != nil {
		t.Fatal(err)
	}
	s.record(Event{})
	return s
}

func (s *scratch) run(args ...string) string {
	s.t.Helper()
	out, err := jjOut(s.root, args...)
	if err != nil {
		s.t.Fatal(err)
	}
	return out
}

func (s *scratch) write(lines ...string) {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.root, "f"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		s.t.Fatal(err)
	}
}

func (s *scratch) read() string {
	data, _ := os.ReadFile(filepath.Join(s.root, "f"))
	return string(data)
}

func (s *scratch) record(e Event) {
	s.t.Helper()
	if err := Record(s.root, e); err != nil {
		s.t.Fatal(err)
	}
}

// edit writes f during one tool call of the session; path is the file the call names, if any.
func (s *scratch) edit(session, path string, lines ...string) {
	s.t.Helper()
	s.record(Event{Session: session, Call: session + "-call", Path: path, Start: true})
	s.write(lines...)
	s.record(Event{Session: session, Call: session + "-call", End: true})
}

func (s *scratch) picked(session string) string {
	s.t.Helper()
	picks, err := s.c.pick(session, []string{"f"}, false)
	if err != nil {
		s.t.Fatal(err)
	}
	if len(picks) != 1 {
		s.t.Fatalf("picked %d paths", len(picks))
	}
	return string(picks[0].content)
}

// Two sessions edit one file of a shared checkout; a publish takes only the publishing session's
// hunks and leaves the other's in the working copy.
func TestPublishTakesOnlyTheSessionsHunks(t *testing.T) {
	s := newScratch(t)
	root, c, run, write, record := s.root, s.c, s.run, s.write, s.record
	edit := s.edit
	edit("a", "", "1", "A", "3", "4", "5", "6", "7", "8", "9")
	edit("b", "f", "1", "A", "3", "4", "5", "6", "7", "B", "9")
	picks, err := c.pick("a", []string{"f"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(picks[0].content); got != "1\nA\n3\n4\n5\n6\n7\n8\n9\n" {
		t.Fatalf("picked %q", got)
	}
	base, _ := c.base()
	change, err := newChange(root, "a's change", base)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.addParent(change); err != nil {
		t.Fatal(err)
	}
	tool, cleanup, err := c.stage(picks)
	if err != nil {
		t.Fatal(err)
	}
	run(append(append([]string{"squash", "--from", "@", "--into", change}, tool...), "f")...)
	cleanup()
	if got := run("file", "show", "-r", change, "f"); got != "1\nA\n3\n4\n5\n6\n7\n8\n9" {
		t.Fatalf("the change holds %q", got)
	}
	if data, _ := os.ReadFile(filepath.Join(root, "f")); string(data) != "1\nA\n3\n4\n5\n6\n7\nB\n9\n" {
		t.Fatalf("the working copy holds %q", data)
	}
	if left := run("diff", "--git", "--context=0", "-r", "@"); !strings.Contains(left, "+B") || strings.Contains(left, "+A") {
		t.Fatalf("the working copy keeps %s", left)
	}

	// a's line next to b's shares their hunk, and each takes its own line of it; an edit made
	// while both ran is ambiguous, one made while neither ran unowned.
	edit("a", "", "1", "A", "3", "4", "5", "6", "a", "B", "9")
	if got := s.picked("a"); got != "1\nA\n3\n4\n5\n6\na\n8\n9\n" {
		t.Fatalf("a picked %q", got)
	}
	if got := s.picked("b"); got != "1\nA\n3\n4\n5\n6\n7\nB\n9\n" {
		t.Fatalf("b picked %q", got)
	}
	write("1", "A", "3", "4", "5", "6", "7", "B", "9")
	record(Event{Session: "a", Call: "1", Start: true})
	record(Event{Session: "b", Call: "2", Start: true})
	write("1", "A", "3", "x", "5", "6", "7", "B", "9")
	record(Event{Session: "a", Call: "1", End: true})
	record(Event{Session: "b", Call: "2", End: true})
	write("1", "A", "3", "x", "5", "6", "7", "B", "9", "10")
	_, err = c.pick("b", []string{"f"}, false)
	if err == nil || !strings.Contains(err.Error(), "f:4 ambiguous") || !strings.Contains(err.Error(), "f:10 unowned") {
		t.Fatalf("ambiguous and unowned: %v", err)
	}
	if taken, err := Claim(root, "b", "f", 4, 10, false); err != nil || taken != 2 {
		t.Fatalf("claim took %d: %v", taken, err)
	}
	if picks, err = c.pick("b", []string{"f"}, false); err != nil {
		t.Fatal(err)
	}
	if got := string(picks[0].content); got != "1\nA\n3\nx\n5\n6\n7\nB\n9\n10\n" {
		t.Fatalf("picked %q", got)
	}

	// Another session's hunk, alone or next to b's, is b's only with --all.
	edit("a", "", "1", "A", "3", "x", "5", "a", "7", "B", "9", "10")
	if taken, err := Claim(root, "b", "f", 6, 6, false); err != nil || taken != 0 {
		t.Fatalf("claim without --all took %d: %v", taken, err)
	}
	if taken, err := Claim(root, "b", "f", 6, 6, true); err != nil || taken != 1 {
		t.Fatalf("claim --all took %d: %v", taken, err)
	}
	edit("a", "", "1", "A", "3", "x", "5", "a", "7", "aB", "9", "10")
	if taken, err := Claim(root, "b", "f", 0, 0, true); err != nil || taken != 1 {
		t.Fatalf("claim --all of the shared hunk took %d: %v", taken, err)
	}
	if picks, err = c.pick("b", []string{"f"}, false); err != nil {
		t.Fatal(err)
	}
	if got := string(picks[0].content); got != "1\nA\n3\nx\n5\na\n7\naB\n9\n10\n" {
		t.Fatalf("picked %q", got)
	}
}

// publish moves the session's edits of f into a new parent of @, as a publish does.
func (s *scratch) publish(session string) {
	s.t.Helper()
	picks, err := s.c.pick(session, []string{"f"}, false)
	if err != nil {
		s.t.Fatal(err)
	}
	base, _ := s.c.base()
	change, err := newChange(s.root, session+"'s change", base)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := s.c.addParent(change); err != nil {
		s.t.Fatal(err)
	}
	tool, cleanup, err := s.c.stage(picks)
	if err != nil {
		s.t.Fatal(err)
	}
	s.run(append(append([]string{"squash", "--from", "@", "--into", change}, tool...), "f")...)
	cleanup()
}

// Sessions whose edits touch share a hunk; each takes its own lines of it, and the base's lines
// the others took out stay.
func TestPublishSplitsSharedHunks(t *testing.T) {
	s := newScratch(t)
	// Lines added next to each other.
	s.edit("a", "", "1", "2", "3", "4", "5", "a", "6", "7", "8", "9")
	s.edit("b", "f", "1", "2", "3", "4", "5", "a", "b", "6", "7", "8", "9")
	if got := s.picked("a"); got != "1\n2\n3\n4\n5\na\n6\n7\n8\n9\n" {
		t.Fatalf("a picked %q", got)
	}
	if got := s.picked("b"); got != "1\n2\n3\n4\n5\nb\n6\n7\n8\n9\n" {
		t.Fatalf("b picked %q", got)
	}
	// A line changed next to one added, and a line taken out next to both.
	s.edit("a", "", "1", "2", "A", "4", "5", "a", "b", "6", "7", "8", "9")
	s.edit("b", "f", "1", "2", "A", "x", "4", "5", "a", "b", "6", "7", "8", "9")
	s.edit("c", "f", "1", "A", "x", "4", "5", "a", "b", "6", "7", "8", "9")
	if got := s.picked("a"); got != "1\n2\nA\n4\n5\na\n6\n7\n8\n9\n" {
		t.Fatalf("a picked %q", got)
	}
	if got := s.picked("b"); got != "1\n2\n3\nx\n4\n5\nb\n6\n7\n8\n9\n" {
		t.Fatalf("b picked %q", got)
	}
	if got := s.picked("c"); got != "1\n3\n4\n5\n6\n7\n8\n9\n" {
		t.Fatalf("c picked %q", got)
	}
	// Once a's lines are published, the base holds them and the hunks left are b's and c's.
	s.publish("a")
	s.record(Event{})
	if got := s.picked("b"); got != "1\n2\nA\nx\n4\n5\na\nb\n6\n7\n8\n9\n" {
		t.Fatalf("b picked %q after a published", got)
	}
	if got := s.picked("c"); got != "1\nA\n4\n5\na\n6\n7\n8\n9\n" {
		t.Fatalf("c picked %q after a published", got)
	}
	// Rewriting another session's line makes the line and what it replaced the rewriter's.
	s.edit("a", "", "1", "A", "x", "4", "5", "a", "b", "6", "7", "8", "a9")
	s.edit("b", "f", "1", "A", "x", "4", "5", "a", "b", "6", "7", "8", "b9")
	if got := s.picked("b"); got != "1\n2\nA\nx\n4\n5\na\nb\n6\n7\n8\nb9\n" {
		t.Fatalf("b picked %q after rewriting a's line", got)
	}
}

// A deletion the ledger recorded before it kept the lines taken out still names its owner, but
// cannot be split from another session's edit beside it.
func TestOldDeletionsAreNotSplit(t *testing.T) {
	s := newScratch(t)
	s.edit("b", "f", "1", "2", "3", "4", "b", "6", "7", "8", "9")
	file := ledgerPath(s.root)
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	// The line taken out before b's, as an older ledger noted it.
	old := strings.Replace(string(data), `"f":{`, `"f":{"gaps":{"4":"a"},`, 1)
	if err := os.WriteFile(file, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.c.pick("b", []string{"f"}, false); err == nil || !strings.Contains(err.Error(), "f:5 also written by session a, which took out lines there too") {
		t.Fatalf("old deletion: %v", err)
	}
}

// A path that names no file of the checkout stops the publish, rather than publishing without it.
func TestPublishRefusesPathsThatAreNoFiles(t *testing.T) {
	s := newScratch(t)
	s.edit("a", "f", "1", "A", "3")
	_, err := s.c.pick("a", []string{"f", "--body"}, false)
	if err == nil || !strings.Contains(err.Error(), "--body: no such file") {
		t.Fatalf("unknown path: %v", err)
	}
	if err := os.Mkdir(filepath.Join(s.root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.c.pick("a", []string{"f", "dir"}, false); err == nil || !strings.Contains(err.Error(), "dir: a folder") {
		t.Fatalf("folder: %v", err)
	}
	if picks, err := s.c.pick("a", []string{"f"}, false); err != nil || len(picks) != 1 {
		t.Fatalf("file: %v", err)
	}
}

// A park takes only the parking session's hunks, and unparking gives them back to it whoever
// unparks.
func TestParkKeepsOwners(t *testing.T) {
	s := newScratch(t)
	s.edit("a", "", "1", "A", "3", "4", "5", "6", "7", "8", "9")
	s.edit("b", "f", "1", "A", "3", "4", "5", "6", "7", "B", "9")
	if err := Park(s.root, "mine", "a", nil); err != nil {
		t.Fatal(err)
	}
	if got := s.read(); got != "1\n2\n3\n4\n5\n6\n7\nB\n9\n" {
		t.Fatalf("after parking, f holds %q", got)
	}
	if got := s.run("file", "show", "-r", bookmark("park/mine"), "f"); got != "1\nA\n3\n4\n5\n6\n7\n8\n9" {
		t.Fatalf("the park holds %q", got)
	}
	s.record(Event{Session: "b", Call: "unpark", Start: true})
	if err := Unpark(s.root, "mine"); err != nil {
		t.Fatal(err)
	}
	s.record(Event{Session: "b", Call: "unpark", End: true})
	if got := s.read(); got != "1\nA\n3\n4\n5\n6\n7\nB\n9\n" {
		t.Fatalf("after unparking, f holds %q", got)
	}
	if got := s.picked("a"); got != "1\nA\n3\n4\n5\n6\n7\n8\n9\n" {
		t.Fatalf("a's hunks after unparking: %q", got)
	}
	if got := s.picked("b"); got != "1\n2\n3\n4\n5\n6\n7\nB\n9\n" {
		t.Fatalf("b's hunks after unparking: %q", got)
	}
}

// Edits of a branch that leaves the checkout unmerged come back as the publishing session's,
// though another session's call runs the sync.
func TestReturningEditsKeepTheirOwner(t *testing.T) {
	s := newScratch(t)
	s.edit("a", "", "1", "A", "3", "4", "5", "6", "7", "8", "9")
	s.edit("b", "f", "1", "A", "3", "4", "5", "6", "7", "B", "9")
	picks, err := s.c.pick("a", []string{"f"}, false)
	if err != nil {
		t.Fatal(err)
	}
	base, _ := s.c.base()
	change, err := newChange(s.root, "a's change", base)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.c.addParent(change); err != nil {
		t.Fatal(err)
	}
	tool, cleanup, err := s.c.stage(picks)
	if err != nil {
		t.Fatal(err)
	}
	s.run(append(append([]string{"squash", "--from", "@", "--into", change}, tool...), "f")...)
	cleanup()
	if err := s.c.published("topic", "a"); err != nil {
		t.Fatal(err)
	}
	s.record(Event{})
	s.record(Event{Session: "b", Call: "sync", Start: true})
	if err := s.c.returning("topic", change, func() error {
		_, err := jjOut(s.root, "abandon", "--restore-descendants", change)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s.record(Event{Session: "b", Call: "sync", End: true})
	if got := s.picked("a"); got != "1\nA\n3\n4\n5\n6\n7\n8\n9\n" {
		t.Fatalf("a's hunks after the branch left: %q", got)
	}
	if got := s.picked("b"); got != "1\n2\n3\n4\n5\n6\n7\nB\n9\n" {
		t.Fatalf("b's hunks after the branch left: %q", got)
	}
}

// A conversation Claude Code continues under a new ID keeps the hunks it wrote under the old one;
// a fork whose parent goes on working beside it does not take the parent's.
func TestContinuedSessionKeepsItsHunks(t *testing.T) {
	s := newScratch(t)
	transcript := func(id string, from ...string) string {
		path := filepath.Join(t.TempDir(), id+".jsonl")
		line := `{"type":"derived-from","sessions":[`
		for i, f := range from {
			if i > 0 {
				line += ","
			}
			line += `{"type":"claude_code_session","id":"` + f + `","via":"fork"}`
		}
		if err := os.WriteFile(path, []byte(`{"type":"mode"}`+"\n"+line+"]}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	s.edit("old", "", "1", "O", "3", "4", "5", "6", "7", "8", "9")
	s.record(Event{Session: "new", Call: "n1", Transcript: transcript("new", "old"), Start: true})
	s.write("1", "O", "3", "4", "5", "6", "7", "N", "9")
	s.record(Event{Session: "new", Call: "n1", End: true})
	if got := s.picked("new"); got != "1\nO\n3\n4\n5\n6\n7\nN\n9\n" {
		t.Fatalf("the continued session picked %q", got)
	}

	// The parent of a fork works on after the fork started: its hunks stay its own.
	time.Sleep(1100 * time.Millisecond)
	s.record(Event{Session: "fork", Call: "f1", Transcript: transcript("fork", "parent"), Start: true})
	s.record(Event{Session: "fork", Call: "f1", End: true})
	time.Sleep(1100 * time.Millisecond)
	s.record(Event{Session: "parent", Call: "p1", Start: true})
	s.write("1", "O", "P", "4", "5", "6", "7", "N", "9")
	s.record(Event{Session: "parent", Call: "p1", End: true})
	picks, err := s.c.pick("fork", []string{"f"}, false)
	if err != nil || len(picks) != 0 {
		t.Fatalf("the fork took its parent's hunks: %v %v", picks, err)
	}
}

func TestTheCommandThatNamesAFileWroteIt(t *testing.T) {
	l := &ledger{Windows: []window{
		{Call: "a", Session: "builder", Command: "cargo test -p rufin-core"},
		{Call: "b", Session: "editor", Command: "python3 - <<'EOF'\np=pathlib.Path(\"crates/core/src/plugins/mod.rs\")\nEOF"},
	}}
	if got := l.owner("crates/core/src/plugins/mod.rs"); got != "editor" {
		t.Fatalf("owner = %q, want editor", got)
	}
	// By its file name alone, when no command names the path.
	if got := l.owner("crates/core/src/other/mod.rs"); got != "editor" {
		t.Fatalf("owner by file name = %q, want editor", got)
	}
	// Two sessions naming it, or none, is still not guessed.
	l.Windows = append(l.Windows, window{Call: "c", Session: "third", Command: "sed -i s/a/b/ crates/core/src/plugins/mod.rs"})
	if got := l.owner("crates/core/src/plugins/mod.rs"); got != ambiguous {
		t.Fatalf("owner with two naming it = %q, want ambiguous", got)
	}
	if got := l.owner("README.md"); got != ambiguous {
		t.Fatalf("owner with none naming it = %q, want ambiguous", got)
	}
	// An Edit naming the file still comes first.
	l.Windows = append(l.Windows, window{Call: "d", Session: "writer", Path: "README.md"})
	if got := l.owner("README.md"); got != "writer" {
		t.Fatalf("owner with an Edit = %q, want writer", got)
	}
}
