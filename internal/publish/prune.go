package publish

import (
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Cargo never deletes what it built, so a build directory keeps every version of every crate it
// compiled. PruneBuilds deletes what no build has read for buildAge: each build reads the
// fingerprint of every crate it uses, and rustc the incremental data it resumes from. The
// filesystem updates read times at most daily, hence days.
const buildAge = 3 * 24 * time.Hour

// PruneBuilds prunes the build directories of the shared checkout at main, its session workspaces
// and its publish workspace.
func PruneBuilds(main string) {
	c, err := Open(main)
	if err != nil {
		return
	}
	dirs := []string{c.Main, c.Worktree()}
	for _, name := range Workspaces(c.Main) {
		dirs = append(dirs, WorkspacePath(c.Main, name))
	}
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
					pruneProfile(filepath.Dir(build))
				}
			}
		}
	}
}

// pruneProfile prunes one profile directory, unless a build holds it. A crate's builds are
// build/<package>/<hash>, each with its fingerprint.
func pruneProfile(profile string) {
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
	units, _ := filepath.Glob(filepath.Join(profile, "build", "*", "*"))
	for _, unit := range units {
		read := filepath.Join(unit, "fingerprint")
		if _, err := os.Stat(read); err != nil {
			read = unit
		}
		if unused(read) {
			_ = os.RemoveAll(unit)
			_ = os.Remove(filepath.Dir(unit)) // the package, once its last build went
		}
	}
	incremental, _ := filepath.Glob(filepath.Join(profile, "incremental", "*"))
	for _, crate := range incremental {
		if unused(crate) {
			_ = os.RemoveAll(crate)
		}
	}
}

// unused reports whether no file under dir was read or written, and no folder under it changed,
// for buildAge. Listing a folder, as a disk usage tool does, counts as neither.
func unused(dir string) bool {
	cutoff := time.Now().Add(-buildAge).Unix()
	return filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Mtim.Sec > cutoff || !e.IsDir() && st.Atim.Sec > cutoff {
			return fs.ErrExist
		}
		return nil
	}) == nil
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
