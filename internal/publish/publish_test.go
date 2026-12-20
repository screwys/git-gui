package publish

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBranchFor(t *testing.T) {
	for _, tt := range []struct{ title, branch string }{
		{"ui/library: artist name shows up properly in small windows", "ui-library"},
		{"ui/library: another change: with a colon", "ui-library"},
		{"fix(player): avoid crash", "fix-player"},
		{"fix: avoid crash", "fix"},
		{" UI/Library :", "ui-library"},
		{"Update library", "chore/update-library"},
		{"", "chore/update"},
	} {
		t.Run(tt.title, func(t *testing.T) {
			if got := BranchFor(tt.title); got != tt.branch {
				t.Errorf("BranchFor(%q) = %q, want %q", tt.title, got, tt.branch)
			}
		})
	}
}

// rebaseRepo makes a colocated jj checkout of a repository holding base, whose origin/master has
// since moved to upstream, and returns it with its base commit.
func rebaseRepo(t *testing.T, base, upstream map[string]string) (c Checkout, m0 string, run func(where, name string, args ...string) string, write func(rel, content string)) {
	t.Helper()
	if _, err := exec.LookPath("jj"); err != nil {
		t.Skip("jj not installed")
	}
	dir := t.TempDir()
	remote := filepath.Join(dir, "remote.git")
	repo := filepath.Join(dir, "repo")
	other := filepath.Join(dir, "other")
	run = func(where, name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = where
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v failed: %v\n%s", name, args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	writeIn := func(root string, files map[string]string) {
		t.Helper()
		for rel, content := range files {
			if err := os.WriteFile(filepath.Join(root, rel), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	write = func(rel, content string) { t.Helper(); writeIn(repo, map[string]string{rel: content}) }

	run(dir, "git", "init", "--bare", "-b", "master", remote)
	run(dir, "git", "clone", remote, repo)
	writeIn(repo, base)
	run(repo, "git", "add", ".")
	run(repo, "git", "commit", "-m", "base")
	run(repo, "git", "push", "-u", "origin", "master")

	run(dir, "git", "clone", remote, other)
	writeIn(other, upstream)
	run(other, "git", "commit", "-am", "upstream")
	run(other, "git", "push", "origin", "master")

	run(repo, "jj", "git", "init", "--colocate")
	run(repo, "jj", "config", "set", "--repo", "user.name", "Test")
	run(repo, "jj", "config", "set", "--repo", "user.email", "test@example.com")
	run(repo, "jj", "bookmark", "track", "master", "--remote", "origin")
	c, err := Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	if m0, err = c.base(); err != nil {
		t.Fatal(err)
	}
	return c, m0, run, write
}

func TestRebaseOnto(t *testing.T) {
	c, m0, run, write := rebaseRepo(t,
		map[string]string{"lock.txt": "a = 1\nb = 1\n]\n", "other.txt": "base\n"},
		map[string]string{"lock.txt": "a = 1\nb = 2\n]\n"})
	repo := c.Root

	// Open branch on M0: conflicts with upstream's b = 2, plus feature.txt.
	change, err := newChange(repo, "topic: feature", m0)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.addParent(change); err != nil {
		t.Fatal(err)
	}
	write("lock.txt", "a = 1\nb = 3\n]\nnew_pkg = 1\n]\n")
	write("feature.txt", "hello\n")
	write("other.txt", "uncommitted wip\n")
	run(repo, "jj", "squash", "--from", "@", "--into", change, "lock.txt", "feature.txt")
	run(repo, "jj", "bookmark", "set", "topic", "-r", change)
	c.record("topic")

	if err := c.fetch(); err != nil {
		t.Fatal(err)
	}
	trunk := trunkOf("master")

	// Without naming lock.txt, rebaseOnto must fail and revert cleanly.
	if err := c.rebaseOnto("topic", change, "master", trunk, nil); err == nil {
		t.Fatal("expected conflict error when lock.txt is not in paths")
	}
	if exists(repo, change+" & conflicts()") || exists(repo, "@ & conflicts()") {
		t.Fatal("failed rebase left conflicts behind")
	}
	if exists(repo, trunk+" & ::"+change) {
		t.Fatal("failed rebase did not revert branch parent")
	}

	// Resolve lock.txt in @ and squash into topic, then rebaseOnto with lock.txt named.
	write("lock.txt", "a = 1\nb = 2\n]\nnew_pkg = 1\n]\n")
	run(repo, "jj", "squash", "--from", "@", "--into", change, "lock.txt")

	// With lock.txt named, rebaseOnto must move topic onto trunk and resolve lock.txt cleanly.
	if err := c.rebaseOnto("topic", change, "master", trunk, []string{"lock.txt"}); err != nil {
		t.Fatalf("rebaseOnto with resolved path failed: %v", err)
	}
	if !exists(repo, trunk+" & ::"+change) {
		t.Fatal("branch does not descend from trunk after rebase")
	}
	if exists(repo, change+" & conflicts()") || exists(repo, "@ & conflicts()") {
		t.Fatal("rebased commits still have conflicts")
	}
	if err := c.sync("master"); err != nil {
		t.Fatalf("sync after rebase failed: %v", err)
	}
	gotLock, err := os.ReadFile(filepath.Join(repo, "lock.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotLock) != "a = 1\nb = 2\n]\nnew_pkg = 1\n]\n" {
		t.Fatalf("unexpected lock.txt: %q", gotLock)
	}
	gotOther, err := os.ReadFile(filepath.Join(repo, "other.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotOther) != "uncommitted wip\n" {
		t.Fatalf("unrelated uncommitted edit lost: %q", gotOther)
	}
}

// A named path that conflicts gets only the branch's own hunks on the base's version: the base's
// lines next to them stay, and a hunk whose lines the base changed too is refused by name.
func TestRebasePlacesOwnHunks(t *testing.T) {
	c, m0, run, write := rebaseRepo(t,
		map[string]string{
			"help.json": "{\n  \"a\": \"A\",\n  \"b\": \"B\",\n  \"c\": \"C\",\n  \"d\": \"D\"\n}\n",
			"clash.txt": "one\ntwo\nthree\n",
		},
		map[string]string{
			// Lines added and rewritten on both sides of "b", and one more at the end.
			"help.json": "{\n  \"a\": \"A\",\n  \"a2\": \"A2\",\n  \"b\": \"B\",\n  \"c\": \"C, rewritten\",\n  \"d\": \"D\",\n  \"e\": \"E\"\n}\n",
			"clash.txt": "one\ntwo, upstream\nthree\n",
		})
	repo := c.Root
	change, err := newChange(repo, "topic: feature", m0)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.addParent(change); err != nil {
		t.Fatal(err)
	}
	write("help.json", "{\n  \"a\": \"A\",\n  \"b\": \"B, changed\",\n  \"c\": \"C\",\n  \"d\": \"D\"\n}\n")
	write("clash.txt", "one\ntwo, mine\nthree\n")
	run(repo, "jj", "squash", "--from", "@", "--into", change, "help.json", "clash.txt")
	run(repo, "jj", "bookmark", "set", "topic", "-r", change)
	c.record("topic")
	if err := c.fetch(); err != nil {
		t.Fatal(err)
	}
	trunk := trunkOf("master")
	paths := []string{"help.json", "clash.txt"}

	err = c.rebaseOnto("topic", change, "master", trunk, paths)
	if err == nil || !strings.Contains(err.Error(), "clash.txt:2") || strings.Contains(err.Error(), "help.json") {
		t.Fatalf("want a refusal naming clash.txt:2 alone, got %v", err)
	}
	if exists(repo, trunk+" & ::"+change) || exists(repo, change+" & conflicts()") {
		t.Fatal("refused rebase was not reverted")
	}

	// With clash.txt as the base has it, help.json's one change goes onto the base's version.
	write("clash.txt", "one\ntwo, upstream\nthree\n")
	run(repo, "jj", "squash", "--from", "@", "--into", change, "clash.txt")
	if err := c.rebaseOnto("topic", change, "master", trunk, paths); err != nil {
		t.Fatal(err)
	}
	if !exists(repo, trunk+" & ::"+change) || exists(repo, change+" & conflicts()") {
		t.Fatal("branch was not rebased cleanly")
	}
	got := run(repo, "jj", "file", "show", "-r", change, "help.json")
	want := "{\n  \"a\": \"A\",\n  \"a2\": \"A2\",\n  \"b\": \"B, changed\",\n  \"c\": \"C, rewritten\",\n  \"d\": \"D\",\n  \"e\": \"E\"\n}"
	if got != want {
		t.Fatalf("help.json on the branch:\n%s\nwant:\n%s", got, want)
	}
}
