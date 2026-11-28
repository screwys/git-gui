package publish

import (
	"os"
	"path/filepath"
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
