# Working in this repository

- Work directly on `main`; do not create a branch unless the user asks for one.
- After making edits, run the relevant checks, commit the changes, and push them to `origin/main`.
- If `origin/main` advanced, fetch and rebase before pushing. 
- Commit and push any change in the tree, including other sessions' edits; never leave uncommitted
  files behind.
- Write scoped subjects, `area: description`, where the area is the part of the code that changed (`daemon:`,
  `ui/publish:`, `packages:`).
- The repository is public. Keep the README user-facing and put implementation notes here.

## Checks

```bash
gofmt -l . ; go vet ./... ; go test ./...
go build -o git-gui . && ./git-gui install
```

gotk4 prints cgo `free` warnings while building; filter them with
`grep -v "cgo-generated\|^# github.com/diamondburned"`. `git-gui install`
restarts the daemon; running commands keep going because each has its own supervisor process and
the unit uses `KillMode=process`.

To look at the window without a desktop, run it under Broadway:
`gtk4-broadwayd --port 8099 :9 &` then `GDK_BACKEND=broadway BROADWAY_DISPLAY=:9 ./git-gui` and
open http://localhost:8099. A second instance needs its own session bus (`dbus-run-session`),
because the app ID is single-instance. Never click buttons that commit, push, publish or release
while testing against real repositories.

## Window and daemon

- The window draws and sends requests. Anything that watches GitHub in the background, runs a
  command or must work with the window closed belongs to the daemon. The window never sends
  notifications; the daemon does.
- The window starts commands with `start` over `$XDG_RUNTIME_DIR/git-gui-daemon.sock`, sending its
  own environment so commands find the user's tools. The daemon starts `git-gui supervise`, a
  separate process in its own session that runs the command, holds the slot's lock (one job per
  repo and key), writes `job.json` and `output.log` under `$XDG_STATE_HOME/git-gui/jobs` and sends
  the finished notification. The runner attaches to running jobs and replays saved output. Stop,
  pause and resume are `signal` requests.
- A `git-gui publish` or `git-gui rufin-release` started outside the window, by an agent, shows in
  its tab as an observed process, without output or exit code.
- Every tab has a terminal notebook. Top-bar commands (fetch, pull, sync, Android, restart) run in
  the project's `git-tools` slot and show on one Commands page that moves into the visible tab's
  terminal, so they never share a slot with the tab's own job. Changes and Packages have no job of
  their own and get a shell-only terminal on `git-tools-shell`.
- A runner replays a saved log in one read off the GTK thread; the console inserts only the
  10,000 lines it keeps, while the tab's parsers see all of it. Attaches read `job.json` once
  per main loop dispatch (`slotJobs`). The daemon keeps each slot's newest 20 jobs
  (`pruneJobs`, daily).
- Tabs read git and jj off the GTK thread through `loader`, which drops a result a newer request
  replaced. The diff view ignores a diff it already shows and file lists keep their rows when the
  paths are unchanged, so refreshes keep scroll, selection and File mode. No pane's minimum size
  depends on what it lists: rows and titles ellipsize and file lists scroll sideways; the window
  has no outer scroll.
- Publish and Commit put the files above a composer (`composer`, `textArea`, `actionButton`)
  that holds no lists, so it keeps one height; the action button is as wide as its longest
  label. Publish's branches (open, queued, parked) are the Branches page beside PR Checks, and
  the header's Run split button runs the shared checkout in one click; its menu lists every
  checkout the app can run from.
- PR Checks' title is a picker of the shown PR and the daemon's other open PRs of the repository,
  so Admin Merge reaches any of them. Branch discovery replaces only the PR it found itself, so a
  picked PR stays until the branch changes.
- Every view that reads `daemon.json` registers with `onDaemonState`; the daemon replaces the file
  on every pass. Separate GIO monitors per view stopped delivering events, so keep one.
- Each daemon pass reloads the visible tab's working tree (`tab.local`) while the window is on
  screen, and the whole tab (`tab.refresh`, which asks GitHub) only when the daemon's PRs of that
  project changed. Nothing else in the window polls.

## Rufin publishing

- Rufin is a colocated jj repository (`internal/publish/jj.go`). A checkout's working-copy
  commit `@` holds the uncommitted edits; its parents are the base (`master@origin`, the first
  parent, so Git's HEAD is the base) and the checkout's open branches, one bookmark each. Every jj
  command that rewrites `@` or a parent of it runs in that checkout: a workspace rewritten from
  another one goes stale, and edits made while it is stale do not survive `update-stale`. jj
  commands running at once in one workspace are safe.
- Repo config, in jj's repo config (`jj config edit --repo`): `trunk()` is `master@origin`,
  signing `drop` with `revsets.git-sign-on-push`, and `git.abandon-unreachable-commits = false`.
  With the default, a fetch that sees a merged branch deleted abandons its commits, rebasing other
  workspaces' working copies from the fetching one.
- `git-gui publish` makes the branch's next commit on the base, the branch, or the open branches
  whose edits the paths build on, adds it as a parent of `@`, and moves the session's hunks of the
  paths into it with `jj squash --tool git-gui-hunks`, a diff editor that writes the picked
  contents, so the files here never change and other sessions' hunks stay in `@`. The bookmark is set at once, so rerunning a
  stopped publish continues it. An own branch is then folded (`fold`): its own commits are squashed
  into their first, which keeps its description (title and trailers), since the merge queue lands a PR as a merge commit
  over its branch; generation's changes join that commit too, and the push moves the branch
  sideways. `--keep-commits` and `--pr N` keep the commits as they are. `--rebase` moves an own
  branch onto the base; a named path that conflicts gets the branch's hunks since its fork point
  put on the base's version of the file (`place`), and one whose lines the base changed too is
  refused unless the branch's lines there hold the base's, as a resolution by hand does. Generate and check run in the `publish` workspace at
  `<git-common-dir>/git-gui/publish`, on an empty child of the commit; what generation changes is
  squashed in from the checkout (`publish@`), and `keepEdits` gives back the checkout's version
  of a file whose edit made there conflicts with it. `--run` without paths leaves the commit out
  of `@`, as the release prep needs. `--pr N` builds on the PR's head (`N@pull` for a fork,
  fetched into `refs/remotes/pull/N`, which also marks the PR adopted) and restores the files from
  `@` the same way, whole but for other sessions' hunks. Pushes go through `jj git push`, which signs; a fork's goes to its URL with
  `git push` after `jj sign`.
- Hunk ownership (`hunks.go`): Claude Code's PreToolUse, PostToolUse, PostToolUseFailure and
  PermissionDenied hooks for Edit, Write, NotebookEdit and Bash (in `~/.claude/settings.json`) run
  `git-gui record`. Each record snapshots (after a call as `operation.username=<session>`), moves
  the line owners of `$XDG_STATE_HOME/git-gui/hunks/<workspace>.json` through the diff since the
  last record, giving
  it to the one session with a call open (one naming the file wins over Bash), `*` for several and
  `""` for none. The base's lines a change takes out are kept, with their text, as `removed` before
  the line they stood at; one replacing another session's line takes over what that line had
  taken out. Then the ledger keeps only owners of lines `jj diff -r @` still changes, and the
  removals whose text the base still holds there, so a publish or sync drops those it landed.
  Claude Code gives a
  continued conversation a new session ID and lists the old ones in its transcript's
  `derived-from` record; the ledger's `sessions` keeps them with each ID's first and last hook,
  and `heir` passes an old ID's hunks to the new one unless the old one ran a hook after the new
  one's first (a fork working beside it). Publish takes the
  session from `CLAUDE_CODE_SESSION_ID` or `--session`. A hunk it wrote with other sessions
  (their edits touch) gives only its own lines and keeps the base's lines the others took out;
  it is refused only when the ledger cannot tell whose the taken-out lines are (a ledger's old
  `gaps` entries kept no text). A named path with an ambiguous or unowned hunk is refused;
  `git-gui claim` takes those, `claim --all` every hunk, other sessions' included. Without a session paths go
  whole. The window's publish tab lists the sessions with uncommitted hunks (`publish.Owners`,
  read from the ledger without a snapshot, titled from the `customTitle` at the end of each
  session's transcript under `~/.claude/projects`), lets only the picked session's files be checked,
  always passes `--session`, and its "Take Edits" dialog runs `claim --all` on the files checked
  in it; files whose only other hunks are unattributed start checked. The ledger's `branches` names the sessions each branch's commits hold; when a
  closed branch or a cancelled queued publish gives its edits back with `--restore-descendants`
  (`returning`), the files stay and the base loses them, so the lines `@`'s diff covers only
  afterwards go to that session, or are ambiguous for several.
- Queued publishes (`queue.go`) are bookmarks that are not pushed and have other open branches
  below them; the daemon's schedule reruns `git-gui publish --branch <branch>` once each of those
  is pushed and GitHub lists none of their PRs open. Cancelling abandons the branch's own commits with `--restore-descendants`, so the edits
  stay here.
- `git-gui drop BRANCH` runs the cancel of a queued publish (`Dequeue`) on any open branch that is
  not pushed, such as one whose checks failed: its edits stay here, uncommitted.
- `git-gui park NAME` (`park.go`) is a stash: it squashes the session's hunks of the paths (all of
  its hunks without paths), picked as publish picks them, from `@` into a change on `@`'s parents
  under the bookmark `park/NAME`, and names the session in the ledger's `parked`. `unpark` rebases
  that change onto `@`, rebases it back when that conflicts, and otherwise squashes it into `@`,
  holding the ledger so what comes back is that session's whoever unparks. Both run jj quietly: its
  conflict hints would send an agent to `jj new`.
- `refs/git-gui/published/<branch>` keeps each branch's head. `sync` (`sync.go`) fetches, then
  takes out every branch whose bookmark is gone: a merged one by rebasing what was built on it
  straight onto the base and abandoning it, a closed one with `--restore-descendants`; then it
  rebases `@` alone onto the base, leaving pushed branches where they are, and puts the shared
  checkout's detached HEAD back on `master` (Claude Code shows no diff without a branch). Its operations carry a
  tag in `operation.username`, so a sync that would leave a conflict reverts exactly its own
  operations with `jj op revert`, after an untagged snapshot. The daemon deletes the bookmark of a
  PR that merged or closed (`publish.Forget`), and a merge's `--delete-branch` makes the fetch
  delete it.
- Sync first repairs the workspace (`repair.go`). A stale one, as another workspace's rewrite or
  a rollback leaves it, gets `jj workspace update-stale`. A crash during a jj write leaves the Git
  objects it wrote empty, since jj does not flush them, and jj then fails on every command. Repair
  moves the empty objects and refs to `<git-common-dir>/git-gui/damaged/<time>/` (listing the
  objects in `lost`), fetches origin, makes the newest operation whose commits all read jj's
  operation head (only operations failing on a listed object are passed over; their files stay),
  imports, points each workspace whose working-copy commit is gone at that operation (the
  `working_copy/checkout` record, whose second field is the operation ID; its files are what it
  holds), tracks each published branch on origin again and moves working copies from the
  unsigned copy of a branch's commit onto the signed one GitHub has. `jj op restore` cannot do
  the rollback: its git import walks the lost commits. Publish calls `sync()` after the push.
- Session workspaces (`workspace.go`, `git-gui workspace`) live in `.claude/worktrees/<name>`,
  which `.git/info/exclude` keeps out of the shared checkout, and get `cp --reflink` copies of
  `target/debug`, `android/.toolchains` and the devel profile (`.local/profile`, which Rufin's
  `just debug` uses). A link in place of the toolchains would be tracked, since the ignore rule
  names a directory, and publish would carry it. The build directory is copied, not shared:
  Cargo matches a checkout's crates to builds by relative path and file time, so a shared build
  directory reuses another checkout's builds. Rufin's `.claude/settings.local.json` points the
  WorktreeCreate and WorktreeRemove hooks at `git-gui workspace hook`. Each workspace syncs
  itself; another checkout's branch is left to its own sync.
- `git-gui status` is the agents' session start: sync, failing PRs, the checkout's open branches.
- `git-gui rufin-release` publishes the preparation PR with `--run "xtask release prepare"`, tags
  its merge commit with `xtask release notes`, follows Rufin's `release.yml`, then dispatches the
  Homebrew cask and lands the Flathub PR. Every step is skipped when already done, so Resume
  reruns the same command. The daemon shows `release.yml`'s jobs as the release rows.
  Replace keeps the draft, which `release.yml` continues, and moves the tag with the notes read
  from the draft on GitHub (`tasks.ReplaceNotes`; the old tag's without a draft), so notes
  edited on GitHub survive; the window's Replace form loads the same notes.
- The form state of a publish lives in `state.json` as `rufin_publish_pending`. It is cleared when
  the publish completes or when PR discovery finds the branch's PR merged or closed.
- A fork's PR is the branch `pr/N` everywhere (publish, the queue, `daemon.json`, `wait-pr`). Its
  title and body are never edited; the merge queue names its merge commit.
- **Release after PR merges** is a daemon schedule followed through `ScheduleFollower`.
- PR titles and bodies a failed publish saved in branch config (`rufin-pr-title`, `rufin-pr-body`)
  are read back as drafts.

## git-gui-daemon

- One GraphQL query every 30 s, 10 s while a schedule is active, with the `gh auth token`: the
  user's open PRs (`is:pr is:open author:@me`) and, by number, the adopted PRs of the publishing
  checkout, which are watched like the user's own. The token is read again after a 401 and never stored.
- Rufin's master requires a merge queue (merge commits); `gh pr merge --auto` puts a PR in it once
  its checks pass, and the queue tests it on the latest base, so nothing updates branches. A PR
  with a `mergeQueueEntry` is `merging`; its entry's head commit carries the queue's checks. A
  `RemovedFromMergeQueueEvent` at the PR's head, not `manual`, with no newer auto-merge request, makes it
  `failing` with the event's reason.
- A repository with `.github/workflows/retry.yml` (probed as `retry` in the PR and push queries)
  reruns each job cancelled before its first step, which never got a runner; Rufin's Required job
  puts such a merge queue entry back at the end itself. There, failed checks beside such a job read
  as `running`, not `failing` (`checkRollup.read`).
- A PR `publish` opens gets `updateSubscription` UNSUBSCRIBED (`unsubscribe`): the daemon's
  notices replace GitHub's, and mentions still notify.
- `git-gui admin-merge N` (`tasks/adminmerge.go`) dequeues a queued PR (`dequeuePullRequest`; gh
  refuses `--admin` on one in the queue and cannot dequeue) and runs `gh pr merge --admin --merge`. The
  checks view's Admin Merge button (`ChecksView.adminMerge`) runs it after a confirmation.
- `git-gui wait-push`, which agents run in the background after pushing straight to a branch
  (nocblue), sends `follow_push`; the daemon queries that commit's checks every pass (10 s) in a
  second query until they finish, keeps it in `pushes[]` (one per repo and branch, a newer push
  replaces it) and notifies on failure or once all passed. Nothing else follows pushes. A passing
  push to the repository of the booted image (`ghcr.io/<owner>/<name>`, i.e. nocblue) runs
  `rpm-ostree upgrade` (`osupdate.go`).
- Notifications: failing and conflicting PRs once per head commit (keys persisted), checks passing,
  merges (unless a schedule announces it), schedule outcomes, release workflow conclusions and
  finished jobs. Failures are critical, the rest normal.
- Every PR that leaves the open search stays in `leaving` until GitHub reports it merged or closed.
  A Rufin merge or close syncs the checkout at `rufin_repo_path` and its session workspaces,
  waiting while a publish holds the lock. Every pass records them in the hunk ledger, which
  snapshots them, so `jj op restore` can bring back an edit a stash, reset or checkout threw away.
  Once a day, while no publish or tool call runs, it abandons operations older than a week
  (`PruneOperations`), but none from the oldest workspace's recorded operation on, and points each
  workspace's `working_copy/checkout` record at its rewritten operation: abandoning rewrites every
  later operation, and a workspace left on an old ID fails every command. Then `jj util gc`.
- Releases: the window calls `follow_release` with repo, kind, tag, its pid and the job path. The
  daemon polls a followed release every pass while a release job runs, a workflow is unfinished or
  the window asked, every 5 minutes while only the window lives, and stops once the runs finished
  and the window is gone.
- `daemon.json` is a contract with its readers (the window and Rufin's session startup report).
  Keep `updated`, `prs[].repo`, `number`, `title`, `url`, `branch`, `head`, `status`, `failed`
  and `checks`, `schedules[]`, `releases` and `pushes[]` stable. `git-gui wait-pr`, which agents run in the
  background after publishing, waits on `prs[]` and exits on failing, conflict, merged or closed;
  given a queued branch it follows `schedules[]` and the publish job's record until the PR opens. A PR's `status` is one of `running`, `passing`,
  `merging`, `failing` or `conflict`.

## Releases for other projects

- Release tags are annotated and created at the commit the user confirms. A retry reuses a tag at
  the same commit; a tag at another commit is never replaced.
- Unticking **Push tag to origin** publishes a release for a tag already on GitHub, which must
  point at the selected commit. Unticking both options only creates the tag locally.
- A tag workflow that runs `gh release create` or `softprops/action-gh-release` is detected and
  selected as the publisher; the job waits for it, then sets the notes. Otherwise `gh` creates the
  release.

## Packages

- Package lists come from BlueBuild recipes (DNF and rpm-ostree install and remove lists),
  `Brewfile`s and plain lists such as `manifests/nix-profile.txt`. Edits keep the file's layout
  and fill a subject such as `packages: add postgres and postgres-server` unless the user
  wrote one. `go test ./internal/packages` covers the edits and the mirror restore.
- RPM completion runs `dnf --cacheonly repoquery` once per app session, on first use, and shares
  the result across project tabs. It never downloads metadata.
- In nocblue, a manifest edit also rewrites its runtime copy under
  `files/system/usr/share/nocblue/manifests`, and restores both files if a write fails.
