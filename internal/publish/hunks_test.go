package publish

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Two sessions edit one file of a shared checkout; a publish takes only the publishing session's
// hunks and leaves the other's in the working copy.
func TestPublishTakesOnlyTheSessionsHunks(t *testing.T) {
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
	root := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		out, err := jjOut(root, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	write := func(lines ...string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, "f"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	record := func(e Event) {
		t.Helper()
		if err := Record(root, e); err != nil {
			t.Fatal(err)
		}
	}
	edit := func(session, path string, lines ...string) {
		t.Helper()
		record(Event{Session: session, Call: session + "-call", Path: path, Start: true})
		write(lines...)
		record(Event{Session: session, Call: session + "-call", End: true})
	}
	run("git", "init", "--colocate")
	write("1", "2", "3", "4", "5", "6", "7", "8", "9")
	run("commit", "-m", "base")
	c, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	record(Event{})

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

	// a's line next to b's mixes their hunk; an edit made while both ran is ambiguous, one made
	// while neither ran unowned.
	edit("a", "", "1", "A", "3", "4", "5", "6", "a", "B", "9")
	if _, err := c.pick("a", []string{"f"}, false); err == nil || !strings.Contains(err.Error(), "f:7-8 also written by session b") {
		t.Fatalf("overlap: %v", err)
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
	if taken, err := Claim(root, "b", "f", 4, 10); err != nil || taken != 2 {
		t.Fatalf("claim took %d: %v", taken, err)
	}
	if picks, err = c.pick("b", []string{"f"}, false); err != nil {
		t.Fatal(err)
	}
	if got := string(picks[0].content); got != "1\nA\n3\nx\n5\n6\n7\nB\n9\n10\n" {
		t.Fatalf("picked %q", got)
	}
}
