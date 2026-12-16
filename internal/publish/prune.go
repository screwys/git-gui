package publish

import (
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Cargo never deletes what it built, so a build directory keeps every version of every crate it
// compiled, and each different set of packages built resolves features differently and compiles
// much of the tree again. PruneBuilds deletes what no build has used for buildAge, then, while a
// repository's build directories together exceed the limit, what was used longest ago. Each build
// reads the fingerprint of every crate it uses, and rustc the incremental data it resumes from;
// the filesystem updates read times at most daily, so the age is in days and the limit decides
// within a day by when a crate was built.
const buildAge = 3 * 24 * time.Hour

// cached is one crate build, build/<package>/<hash> with its fingerprint, or one crate's
// incremental data.
type cached struct {
	path, profile string
	used          time.Time
	size          int64
}

// PruneBuilds prunes the build directories of the shared checkout at main, its session workspaces
// and its publish workspace, keeping them under limit bytes together.
func PruneBuilds(main string, limit int64) {
	c, err := Open(main)
	if err != nil {
		return
	}
	dirs := []string{c.Main, c.Worktree()}
	for _, name := range Workspaces(c.Main) {
		dirs = append(dirs, WorkspacePath(c.Main, name))
	}
	var all []cached
	var total int64
	cutoff := time.Now().Add(-buildAge)
	for _, dir := range dirs {
		// Cargo keeps .rustc_info.json in its build directories, such as target and
		// android/build/rust.
		for _, depth := range []string{"*", "*/*", "*/*/*"} {
			tags, _ := filepath.Glob(filepath.Join(dir, depth, ".rustc_info.json"))
			for _, tag := range tags {
				// Profiles are <profile>, or <triple>/<profile> for a cross build.
				near, _ := filepath.Glob(filepath.Join(filepath.Dir(tag), "*", "build"))
				cross, _ := filepath.Glob(filepath.Join(filepath.Dir(tag), "*", "*", "build"))
				for _, build := range append(near, cross...) {
					for _, item := range contents(filepath.Dir(build)) {
						if item.used.Before(cutoff) {
							evict(item.profile, []cached{item})
							continue
						}
						all = append(all, item)
						total += item.size
					}
				}
			}
		}
	}
	if total <= limit {
		return
	}
	slices.SortFunc(all, func(a, b cached) int { return a.used.Compare(b.used) })
	var chosen []cached
	for _, item := range all {
		if total <= limit {
			break
		}
		chosen = append(chosen, item)
		total -= item.size
	}
	byProfile := map[string][]cached{}
	for _, item := range chosen {
		byProfile[item.profile] = append(byProfile[item.profile], item)
	}
	for profile, items := range byProfile {
		evict(profile, items)
	}
}

// contents lists a profile directory's crate builds and incremental data.
func contents(profile string) []cached {
	var out []cached
	units, _ := filepath.Glob(filepath.Join(profile, "build", "*", "*"))
	for _, unit := range units {
		read := filepath.Join(unit, "fingerprint")
		if _, err := os.Stat(read); err != nil {
			read = unit
		}
		out = append(out, cached{unit, profile, lastUse(read), sizeOf(unit)})
	}
	incremental, _ := filepath.Glob(filepath.Join(profile, "incremental", "*"))
	for _, crate := range incremental {
		out = append(out, cached{crate, profile, lastUse(crate), sizeOf(crate)})
	}
	return out
}

// evict deletes items of one profile directory, unless a build holds it or used one since it was
// listed.
func evict(profile string, items []cached) {
	for _, name := range []string{".cargo-lock", ".cargo-build-lock", ".cargo-artifact-lock"} {
		lock, err := os.OpenFile(filepath.Join(profile, name), os.O_RDWR, 0)
		if err != nil {
			continue
		}
		defer lock.Close()
		if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
			return
		}
	}
	for _, item := range items {
		read := filepath.Join(item.path, "fingerprint")
		if _, err := os.Stat(read); err != nil {
			read = item.path
		}
		if lastUse(read).After(item.used) {
			continue
		}
		_ = os.RemoveAll(item.path)
		_ = os.Remove(filepath.Dir(item.path)) // a crate's package folder, once its last build went
	}
}

// lastUse is when a file under dir was last read or written, or a folder under it changed.
// Listing a folder, as a disk usage tool does, counts as neither.
func lastUse(dir string) time.Time {
	var last int64
	_ = filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return nil
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			last = max(last, st.Mtim.Sec)
			if !e.IsDir() {
				last = max(last, st.Atim.Sec)
			}
		}
		return nil
	})
	return time.Unix(last, 0)
}

// sizeOf is the bytes of the files under dir.
func sizeOf(dir string) int64 {
	var size int64
	_ = filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if info, err := e.Info(); err == nil {
				size += info.Size()
			}
		}
		return nil
	})
	return size
}

// Session workspaces and what agents leave in .local/tmp expire once unused for expiry.
const expiry = 3 * 24 * time.Hour

// PruneWorkspaces removes the session workspaces of the shared checkout at main that no tool call
// ran in for expiry, keeping their unpublished changes in the repository as RemoveWorkspace does.
// A workspace no hook ran in yet counts from when it was made.
func PruneWorkspaces(main string) {
	cutoff := time.Now().Add(-expiry)
	for _, name := range Workspaces(main) {
		root := WorkspacePath(main, name)
		l, release, err := lockLedger(root)
		if err != nil {
			continue
		}
		var last int64
		if info, err := os.Stat(root); err == nil {
			last = info.ModTime().Unix()
		}
		for _, s := range l.Sessions {
			last = max(last, s.Last)
		}
		if len(l.Windows) == 0 && time.Unix(last, 0).Before(cutoff) {
			if err := RemoveWorkspace(main, name); err != nil {
				fmt.Println("workspace", name+":", err)
			}
		}
		_ = release(false)
	}
}

// PruneTemporary deletes what has not changed for expiry in .local/tmp of the shared checkout at
// main and of its session workspaces: the entries there and in their folders, such as one run
// folder of many, judged by their own modification time. Nothing below them is read.
func PruneTemporary(main string) {
	cutoff := time.Now().Add(-expiry)
	roots := []string{main}
	for _, name := range Workspaces(main) {
		roots = append(roots, WorkspacePath(main, name))
	}
	for _, root := range roots {
		tmp := filepath.Join(root, ".local", "tmp")
		for _, top := range entries(tmp, cutoff) {
			switch {
			case top.old:
				_ = os.RemoveAll(top.path)
			case top.dir:
				for _, inner := range entries(top.path, cutoff) {
					if inner.old {
						_ = os.RemoveAll(inner.path)
					}
				}
			}
		}
	}
}

type entry struct {
	path     string
	dir, old bool
}

// entries lists dir's entries, marking those not modified since cutoff. A link is judged as
// itself and never followed.
func entries(dir string, cutoff time.Time) []entry {
	items, _ := os.ReadDir(dir)
	var out []entry
	for _, item := range items {
		info, err := item.Info()
		if err != nil {
			continue
		}
		out = append(out, entry{filepath.Join(dir, item.Name()), item.IsDir(), info.ModTime().Before(cutoff)})
	}
	return out
}

// jj keeps every operation, about 100 KB each, and the hooks add one per editing tool call.
// PruneOperations abandons those older than opAge, so "jj op log" and --at-op still reach a week
// back, and collects what only they held. Abandoning rewrites every later operation, so a
// workspace's record of the operation it was last updated at is pointed at the rewrite; one that
// still stood on an abandoned operation would fail on every command, so the operations of the
// workspace updated longest ago stay. It runs only while no publish and no tool call runs, holding
// the ledgers so hooks wait for it, and reports false when it should be tried again later.
const opAge = 7 * 24 * time.Hour

func PruneOperations(main string) bool {
	c, err := Open(main)
	if err != nil {
		return true
	}
	unlock, ok := c.Lock(false)
	if !ok {
		return false
	}
	defer unlock()
	spaces := c.allWorkspaces()
	quiet := true
	var held []func(bool) error
	for _, root := range spaces {
		l, release, err := lockLedger(root)
		if err != nil {
			continue
		}
		held = append(held, release)
		quiet = quiet && len(l.Windows) == 0
	}
	defer func() {
		for _, release := range held {
			_ = release(false)
		}
	}()
	if !quiet {
		return false
	}
	before, err := operations(main)
	if err != nil {
		return true
	}
	cutoff := float64(time.Now().Add(-opAge).UnixMilli()) / 1000
	recorded := map[string]string{}
	for name, root := range spaces {
		if op := recordedOp(root); op != "" {
			recorded[name] = op
			if o, ok := before.byID[op]; ok {
				cutoff = min(cutoff, o.end)
			}
		}
	}
	target := ""
	for _, o := range before.list {
		if o.end < cutoff && o.parents != "" {
			target = o.id
			break
		}
	}
	if target == "" {
		return true
	}
	if _, err := jjOut(main, "--ignore-working-copy", "op", "abandon", ".."+target); err != nil {
		fmt.Println("jj op abandon:", err)
		return true
	}
	after, err := operations(main)
	if err != nil {
		return true
	}
	aside := filepath.Join(c.Common, "git-gui", "op-abandon")
	_ = os.MkdirAll(aside, 0o755)
	for name, op := range recorded {
		if _, kept := after.byID[op]; kept {
			continue
		}
		if o, ok := after.byKey[before.byID[op].key]; ok {
			if err := pointAt(spaces[name], o.id, aside); err != nil {
				fmt.Println(err)
			}
		}
	}
	for _, release := range held {
		_ = release(false)
	}
	held = nil
	if _, err := jjOut(main, "--ignore-working-copy", "util", "gc"); err != nil {
		fmt.Println("jj util gc:", err)
	}
	return true
}

type operation struct {
	id, parents, key string
	end              float64
}

type opLog struct {
	list  []operation // newest first
	byID  map[string]operation
	byKey map[string]operation
}

// operations lists the operation log. An operation keeps its times, user and description when
// abandoning older ones rewrites it, so those find its new ID.
func operations(main string) (opLog, error) {
	out, err := jjOut(main, "--ignore-working-copy", "op", "log", "--no-graph", "-T",
		`id ++ "\t" ++ parents.map(|p| p.id()).join(",") ++ "\t" ++ time.end().format("%s%.3f") ++ "\t" ++ time.start().format("%s%.3f") ++ " " ++ user ++ " " ++ description.first_line() ++ "\n"`)
	if err != nil {
		return opLog{}, err
	}
	log := opLog{byID: map[string]operation{}, byKey: map[string]operation{}}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.SplitN(line, "\t", 4)
		if len(fields) != 4 {
			continue
		}
		end, _ := strconv.ParseFloat(fields[2], 64)
		o := operation{id: fields[0], parents: fields[1], key: fields[2] + " " + fields[3], end: end}
		log.list = append(log.list, o)
		log.byID[o.id] = o
		log.byKey[o.key] = o
	}
	return log, nil
}

// recordedOp is the operation the workspace at root was last updated at.
func recordedOp(root string) string {
	data, err := os.ReadFile(filepath.Join(root, ".jj", "working_copy", "checkout"))
	if err != nil || len(data) < 66 || data[0] != 0x12 || data[1] != 0x40 {
		return ""
	}
	return hex.EncodeToString(data[2:66])
}
