package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// pruneJobs deletes saved history, so it must keep each slot's newest jobs and every running one.
func TestPruneJobs(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	self := ProcessIdentity(os.Getpid())
	write := func(name, key string, started float64, running bool) {
		dir := filepath.Join(JobsRoot(), name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		code := 0
		record := Record{Cwd: "/repo", Key: key, StartedAt: started, ExitCode: &code}
		if running {
			record.ExitCode, record.Pid, record.Identity = nil, os.Getpid(), self
		}
		if err := writeRecord(filepath.Join(dir, "job.json"), record); err != nil {
			t.Fatal(err)
		}
	}
	for i := range keepJobs + 5 {
		write(fmt.Sprintf("a%02d", i), "a", float64(i), i == 0)
	}
	write("b", "b", 1, false)
	pruneJobs()
	for i := range keepJobs + 5 {
		_, err := os.Stat(filepath.Join(JobsRoot(), fmt.Sprintf("a%02d", i)))
		if kept := err == nil; kept != (i == 0 || i >= 5) {
			t.Errorf("job a%02d kept = %v", i, kept)
		}
	}
	if _, err := os.Stat(filepath.Join(JobsRoot(), "b")); err != nil {
		t.Error("another slot's job was deleted")
	}
}
