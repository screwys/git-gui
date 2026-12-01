package publish

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// A machine that goes down while jj writes, as a publish's signing push does, can leave the Git
// objects it wrote as empty files: jj does not flush them. jj then fails on every command, because
// its newest operation names commits that cannot be read, and workspaces it rewrote record that
// operation. repair takes the checkout back to the newest operation whose commits all read, which
// loses only the rewrites the crash cut short; GitHub's copy of a pushed commit comes back by
// fetch, and the working copy goes back on it.

var (
	lostObject = regexp.MustCompile(`(?:Object|reading object) ([0-9a-f]{40})`)
	staleCopy  = regexp.MustCompile(`sibling of the working copy's operation|working copy is stale`)
)

// flush writes what the filesystems hold to disk.
func flush() { syscall.Sync() }

// repair makes the workspace usable again after a crash or a rewrite from another workspace.
func (c Checkout) repair() error {
	_, err := jjOut(c.Root, "util", "snapshot")
	if err != nil && (lostObject.MatchString(err.Error()) || strings.Contains(err.Error(), "Empty loose object file")) {
		if rerr := c.repairObjects(); rerr != nil {
			return fmt.Errorf("%w; repair failed: %v", err, rerr)
		}
		_, err = jjOut(c.Root, "util", "snapshot")
	}
	if err != nil && staleCopy.MatchString(err.Error()) {
		_, _ = jjOut(c.Root, "workspace", "update-stale")
		_, err = jjOut(c.Root, "util", "snapshot")
	}
	return err
}

func (c Checkout) damaged() string { return filepath.Join(c.Common, "git-gui", "damaged") }

func (c Checkout) repairObjects() error {
	aside := filepath.Join(c.damaged(), time.Now().Format("20060102-150405"))
	if err := c.setAsideEmpty(aside); err != nil {
		return err
	}
	// What the crash cut short was pushed, or is rewritten again by the next publish.
	_ = gitRun(c.Main, nil, "fetch", "--quiet", "origin")
	head, err := c.rollBack(aside)
	if err != nil {
		return err
	}
	if _, err := jjOut(c.Main, "--ignore-working-copy", "git", "import"); err != nil {
		return err
	}
	for name, path := range c.allWorkspaces() {
		if _, err := jjOut(path, "workspace", "update-stale"); err != nil {
			if !c.isLost(err) {
				return fmt.Errorf("workspace %s: %w", name, err)
			}
			// Its working-copy commit is gone; its files are what it holds, and the next
			// snapshot records them on the commit the operation names.
			if err := pointAt(path, head, aside); err != nil {
				return fmt.Errorf("workspace %s: %w", name, err)
			}
		}
	}
	c.restoreBranches()
	return nil
}

// setAsideEmpty moves empty object and ref files out of the repository, keeping their names.
func (c Checkout) setAsideEmpty(aside string) error {
	var lost []string
	for _, tree := range []string{"objects", "refs"} {
		err := filepath.WalkDir(filepath.Join(c.Common, tree), func(path string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			info, err := entry.Info()
			if err != nil || info.Size() != 0 || entry.Name() == "alternates" {
				return err
			}
			rel, _ := filepath.Rel(c.Common, path)
			if err := os.MkdirAll(filepath.Dir(filepath.Join(aside, rel)), 0o755); err != nil {
				return err
			}
			if tree == "objects" && len(rel) == len("objects/xx/")+38 {
				lost = append(lost, filepath.Base(filepath.Dir(path))+entry.Name())
			}
			return os.Rename(path, filepath.Join(aside, rel))
		})
		if err != nil {
			return err
		}
	}
	if len(lost) == 0 {
		return nil
	}
	return os.WriteFile(filepath.Join(aside, "lost"), []byte(strings.Join(lost, "\n")+"\n"), 0o644)
}

// isLost reports whether err is about an object a repair set aside.
func (c Checkout) isLost(err error) bool {
	match := lostObject.FindStringSubmatch(err.Error())
	if match == nil {
		return false
	}
	lists, _ := filepath.Glob(filepath.Join(c.damaged(), "*", "lost"))
	for _, list := range lists {
		data, _ := os.ReadFile(list)
		if slices.Contains(strings.Fields(string(data)), match[1]) {
			return true
		}
	}
	return false
}

// rollBack makes the newest operation whose commits all read jj's head, and returns it. Only
// operations that fail on objects a repair set aside are dropped; their files stay in the store.
func (c Checkout) rollBack(aside string) (string, error) {
	heads := filepath.Join(c.Main, ".jj", "repo", "op_heads", "heads")
	current, err := os.ReadDir(heads)
	if err != nil || len(current) != 1 {
		return "", fmt.Errorf("jj has %d operation heads; repair it by hand", len(current))
	}
	listed, err := jjOut(c.Main, "--ignore-working-copy", "op", "log", "--no-graph", "--limit", "20", "-T", `id ++ "\n"`)
	if err != nil {
		return "", err
	}
	for _, op := range strings.Fields(listed) {
		_, err := jjOut(c.Main, "--ignore-working-copy", "--at-op", op, "log", "--no-graph", "-r",
			"visible_heads() | working_copies() | bookmarks() | remote_bookmarks()", "-T", `description.first_line() ++ "\n"`)
		if err == nil {
			if op == current[0].Name() {
				return op, nil
			}
			if err := os.MkdirAll(filepath.Join(aside, "op_heads"), 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(filepath.Join(heads, op), nil, 0o644); err != nil {
				return "", err
			}
			return op, os.Rename(filepath.Join(heads, current[0].Name()), filepath.Join(aside, "op_heads", current[0].Name()))
		}
		if !c.isLost(err) {
			return "", fmt.Errorf("operation %.12s: %w", op, err)
		}
	}
	return "", fmt.Errorf("no recent operation reads; repair it by hand")
}

// allWorkspaces maps every workspace's name to its root.
func (c Checkout) allWorkspaces() map[string]string {
	out := map[string]string{"default": c.Main}
	if _, err := os.Stat(filepath.Join(c.Worktree(), ".jj")); err == nil {
		out["publish"] = c.Worktree()
	}
	for _, name := range Workspaces(c.Main) {
		out[name] = WorkspacePath(c.Main, name)
	}
	return out
}

// pointAt records op as the operation the workspace at path was last updated at: the second field
// of jj's working_copy/checkout record.
func pointAt(path, op, aside string) error {
	record := filepath.Join(path, ".jj", "working_copy", "checkout")
	data, err := os.ReadFile(record)
	id, derr := hex.DecodeString(op)
	if err != nil || derr != nil || len(id) != 64 || len(data) < 66 || !bytes.HasPrefix(data, []byte{0x12, 0x40}) {
		return fmt.Errorf("unexpected working-copy record %s", record)
	}
	_ = os.WriteFile(filepath.Join(aside, "checkout-"+filepath.Base(path)), data, 0o644)
	return os.WriteFile(record, append(append([]byte{0x12, 0x40}, id...), data[66:]...), 0o644)
}

// restoreBranches tracks each published branch on GitHub again and puts the working copies that
// stood on the copy the crash lost back on the branch: the import moved the bookmark to GitHub's
// commit, which is the same change.
func (c Checkout) restoreBranches() {
	listed, _ := gitOut(c.Main, nil, "for-each-ref", "--format=%(refname)", publishedRefs)
	for _, ref := range strings.Fields(listed) {
		branch := strings.TrimPrefix(ref, publishedRefs)
		if !exists(c.Main, remote(branch, "origin")) {
			continue
		}
		_, _ = jjOut(c.Main, "bookmark", "track", branch+"@origin")
		head, err := commitID(c.Main, bookmark(branch))
		if err != nil {
			continue
		}
		for name, path := range c.allWorkspaces() {
			if name == "publish" {
				continue
			}
			stale, _ := jjOut(path, "log", "--no-graph", "-r",
				fmt.Sprintf("parents(@) & change_id(%s) ~ %s", changeOf(c.Main, head), head), "-T", "commit_id")
			if stale == "" {
				continue
			}
			parents, _ := jjOut(path, "log", "--no-graph", "-r", "@", "-T", `parents.map(|p| p.commit_id()).join(" ")`)
			args := []string{"rebase", "-r", "@"}
			for _, parent := range strings.Fields(parents) {
				if parent == stale {
					parent = head
				}
				args = append(args, "-o", parent)
			}
			// The publish workspace holds no edits; another session's working copy keeps it.
			w := Checkout{path, c.Common, c.Main}
			if _, err := jjOut(path, args...); err == nil && !exists(path, stale+" & ::("+w.otherCopies()+")") {
				_, _ = jjOut(path, "abandon", stale)
			}
		}
	}
}

func changeOf(dir, commit string) string {
	change, _ := jjOut(dir, "log", "--no-graph", "-r", commit, "-T", "change_id")
	return change
}
