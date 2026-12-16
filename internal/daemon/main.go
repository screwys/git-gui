// Package daemon does git-gui's work that is not drawing the window.
//
// It runs commands under detached supervisors, so they outlive the window and the daemon.
// It watches the user's open pull requests: failed checks, a failed merge queue run and conflicts
// raise notifications, and a Rufin merge syncs the Rufin checkout. It follows the checks of commits pushed straight to a branch when git-gui wait-push
// asks. It holds commands scheduled to run after a PR merges, and publishes queued behind
// other work once that merged. git-gui talks to it over a Unix socket and reads its state
// file, $XDG_STATE_HOME/git-gui/daemon.json.
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/screwys/git-gui/internal/config"
	"github.com/screwys/git-gui/internal/publish"
)

// Supervise runs one job's command; the daemon starts it as "<binary> supervise <job.json>".
func Supervise(path string) int { return supervise(path) }

// Run serves git-gui until the process ends.
func Run() {
	log.SetFlags(0)
	d := &daemon{
		client:    &http.Client{Timeout: 30 * time.Second},
		statePath: StatePath(),
		notified:  map[string]bool{},
		syncError: map[string]string{},
		wake:      make(chan struct{}, 1),
	}
	if data, err := os.ReadFile(d.statePath); err == nil {
		_ = json.Unmarshal(data, &d.state)
	}
	for _, key := range d.state.Notified {
		d.notified[key] = true
	}
	d.loadCheckouts()
	if err := d.serve(); err != nil {
		log.Fatal(err)
	}
	for {
		if err := d.pass(context.Background()); err != nil {
			log.Print(err)
		}
		interval := 30 * time.Second
		if d.activeSchedules() || d.followingPushes() {
			interval = 10 * time.Second
		}
		select {
		case <-time.After(interval):
		case <-d.wake:
		}
	}
}

// State is the file git-gui and other readers use.
type State struct {
	Updated     int64       `json:"updated"`
	PRs         []PR        `json:"prs"`
	Leaving     []PR        `json:"leaving"` // gone from the open search, not yet seen merged or closed
	SyncPending []string    `json:"sync_pending"`
	Notified    []string    `json:"notified"`
	Schedules   []*Schedule `json:"schedules"`
	Releases    []*Release  `json:"releases"` // what each project's release jobs view follows
	Pushes      []*Push     `json:"pushes"`   // pushed commits git-gui wait-push follows
}

type daemon struct {
	mu        sync.Mutex // guards state, notified and syncError
	client    *http.Client
	token     string
	statePath string
	checkouts map[string]string // "owner/name" -> the shared checkout git-gui publishes from
	base      string            // the branch synced after merges
	state     State
	notified  map[string]bool
	syncError map[string]string
	wake      chan struct{}
	pruned    time.Time   // when the jobs and jj's operation logs were last pruned
	built     time.Time   // when the build directories were last pruned
	pruning   atomic.Bool // a build prune is running
}

func (d *daemon) pass(ctx context.Context) error {
	// Each pass records the checkouts' edits in jj's operation log, so an edit a stash, reset or
	// checkout throws away can be restored, and in the hunk ledger, which gives what changed
	// to the tool calls running meanwhile.
	for _, checkout := range d.checkouts {
		_ = publish.Record(checkout, publish.Event{})
		for _, name := range publish.Workspaces(checkout) {
			_ = publish.Record(publish.WorkspacePath(checkout, name), publish.Event{})
		}
	}
	var checkouts []string
	for _, checkout := range d.checkouts {
		checkouts = append(checkouts, checkout)
	}
	// Every six hours the build directories lose what no build has used for days and, over the
	// limit, what was used longest ago. A pass reads only file metadata, about a second per 200 GB;
	// a day of builds can add about 100 GB.
	if time.Since(d.built) > 6*time.Hour && d.pruning.CompareAndSwap(false, true) {
		d.built = time.Now()
		limit := int64(config.Load().BuildCacheLimitGB) << 30
		go func() {
			defer d.pruning.Store(false)
			for _, checkout := range checkouts {
				publish.PruneBuilds(checkout, limit)
			}
		}()
	}
	// Once a day each command slot keeps its newest jobs, session workspaces and .local/tmp lose
	// what went unused for three days, and jj's operation log loses the operations older than a
	// week, once no publish or tool call runs.
	if time.Since(d.pruned) > 24*time.Hour {
		d.pruned = time.Now()
		go func() {
			pruneJobs()
			for _, checkout := range checkouts {
				publish.PruneWorkspaces(checkout)
				publish.PruneTemporary(checkout)
				for try := 0; try < 120 && !publish.PruneOperations(checkout); try++ {
					time.Sleep(time.Minute)
				}
			}
		}()
	}
	watchErr := errors.Join(d.watchPRs(ctx), d.watchPushes(ctx))
	d.runSchedules(ctx)
	d.pollReleases(ctx)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.state.Updated = time.Now().Unix()
	if err := d.save(); err != nil {
		return err
	}
	return watchErr
}

func (d *daemon) poke() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

func (d *daemon) save() error {
	data, err := json.MarshalIndent(d.state, "", " ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(d.statePath), 0o700); err != nil {
		return err
	}
	tmp := d.statePath + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, d.statePath)
}

// StatePath is the state file the window and other readers use.
func StatePath() string { return filepath.Join(stateHome(), "git-gui", "daemon.json") }

func stateHome() string { return publish.StateHome() }
