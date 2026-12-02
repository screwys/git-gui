package publish

import (
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Cargo never deletes what it built, so a build directory keeps every version of every crate it
// compiled. PruneBuilds deletes the crates no build has read for buildAge, as cargo-sweep --time
// does: each build reads the .fingerprint folder of every crate it uses, and the crate's files
// elsewhere carry the same hash. rustc names its incremental folders itself, so their own times
// date them. The filesystem updates read times at most daily, hence days.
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
		// Profiles are target/<profile>, or target/<triple>/<profile> for a cross build.
		near, _ := filepath.Glob(filepath.Join(dir, "target", "*", ".fingerprint"))
		cross, _ := filepath.Glob(filepath.Join(dir, "target", "*", "*", ".fingerprint"))
		for _, fingerprints := range append(near, cross...) {
			pruneProfile(filepath.Dir(fingerprints))
		}
	}
}

// pruneProfile prunes one profile directory, unless a build holds it.
func pruneProfile(profile string) {
	lock, err := os.OpenFile(filepath.Join(profile, ".cargo-lock"), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return
	}
	stale := map[string]bool{}
	fingerprints, _ := os.ReadDir(filepath.Join(profile, ".fingerprint"))
	for _, e := range fingerprints {
		if hash := cargoHash(e.Name()); hash != "" && unused(filepath.Join(profile, ".fingerprint", e.Name())) {
			stale[hash] = true
		}
	}
	// The fingerprint goes last, so an interrupted prune is finished the next day.
	for _, dir := range []string{"build", "deps", "native", "", ".fingerprint"} {
		entries, _ := os.ReadDir(filepath.Join(profile, dir))
		for _, e := range entries {
			if stale[cargoHash(e.Name())] {
				_ = os.RemoveAll(filepath.Join(profile, dir, e.Name()))
			}
		}
	}
	incremental, _ := os.ReadDir(filepath.Join(profile, "incremental"))
	for _, e := range incremental {
		if path := filepath.Join(profile, "incremental", e.Name()); e.IsDir() && unused(path) {
			_ = os.RemoveAll(path)
		}
	}
}

// cargoHash is the 16-digit hash cargo puts in a build file's name, or "".
func cargoHash(name string) string {
	name, _, _ = strings.Cut(name, ".")
	i := strings.LastIndexByte(name, '-')
	if i < 0 || len(name)-i-1 != 16 {
		return ""
	}
	hash := name[i+1:]
	if strings.Trim(hash, "0123456789abcdef") != "" {
		return ""
	}
	return hash
}

// unused reports whether nothing in dir was read or written for buildAge.
func unused(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	cutoff := time.Now().Add(-buildAge).Unix()
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			return false
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Atim.Sec > cutoff || st.Mtim.Sec > cutoff {
			return false
		}
	}
	return true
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
