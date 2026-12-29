package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
	"golang.org/x/sys/unix"
)

const statusSyntax = "coop status --json [--watch] [--all-projects]"

// statusJSON is coop status --json: what a program supervising this project reads, in one call.
// Each part is the document of the command that shows it to a person, so the two cannot drift.
// Account usage is left out because reading it takes seconds: coop usage --json.
type statusJSON struct {
	LoadingArchive []string  `json:"loading_archive,omitempty"` // Completed IDs in a desktop preview only.
	Version        int       `json:"version"`
	Project        string    `json:"project"`
	GeneratedAt    time.Time `json:"generated_at"`
	// Queues and Tasks are coop tasks watch --json's.
	Queues []tasks.ProjectQueueSnapshot `json:"queues"`
	Tasks  []tasks.ProjectTaskSnapshot  `json:"tasks"`
	// Backlog is the ideas in each queue's backlog drawer.
	Backlog []tasks.ProjectBacklogItem `json:"backlog"`
	// SavedWork is what stopped sessions could not put into the project.
	SavedWork []statusSavedWork `json:"saved_work,omitempty"`
	// Forks is coop fork ls --json's, without Compose service URLs.
	Forks any `json:"forks"`
	// Desktop only. A fork can request different access from its parent.
	ForkApprovals map[string]statusForkApproval `json:"fork_approvals,omitempty"`
	// Runs are the boxes running now and who works in each.
	Runs []statusRun `json:"runs"`
	// Loop is the project's background loop (coop loop -d): the one running now, else how the last
	// one ended. Its boxes are in Runs, as a foreground loop's are.
	Loop *statusLoop `json:"loop,omitempty"`
	// StrayContainers are containers coop started for this project whose box is gone.
	StrayContainers []statusStray `json:"stray_containers"`
	Branch          *statusBranch `json:"branch,omitempty"`
	// Worktree is set when the project is a linked Git worktree.
	Worktree *statusWorktree `json:"worktree,omitempty"`
	// Network is coop net --json's.
	Network *netAccessJSON `json:"network,omitempty"`
	// Secrets is the project's secret review: what box.secrets lists, what is saved and approved,
	// and what an agent asked for. Desktop only, and absent when the project lists no secret and
	// nothing is asked. It holds no value.
	Secrets *box.SecretReview `json:"secrets,omitempty"`
	// Unapproved names what else coop approve reviews and nobody approved on this computer: "uses",
	// the project's dependencies, which coop up refuses to start until then, and "mcp", its MCP
	// servers, which runs start without until then. "private_folders" keeps previous folders private.
	// "hidden_files" is an approved tracked file that changed, so boxes no longer see it.
	Unapproved []string `json:"unapproved,omitempty"`
	// HostFiles is each file that runs on this computer and that a box proposes to change, waiting
	// for coop approve.
	HostFiles []string `json:"host_files,omitempty"`
	// AutoServices is true when coop up can start a uses: dependency.
	AutoServices        bool     `json:"auto_services,omitempty"`
	AutoServiceProjects []string `json:"auto_service_projects,omitempty"`
	// A configured server can start even without Compose or an automatic dependency.
	DevServer  bool              `json:"dev_server,omitempty"`
	ServePorts []statusServePort `json:"serve_ports,omitempty"`
	// BoxBuild is set while a box with restricted network access needs a build because the project's
	// box Dockerfile is not built for the files as they are now. Absent also says Coop could not
	// look, as with a stopped container runtime, which Problems reports under containers.
	BoxBuild *statusBoxBuild `json:"box_build,omitempty"`
	Checks   statusChecks    `json:"checks"`
	// Accounts is coop credentials --json's.
	Accounts credentialsJSON `json:"accounts"`
	// Problems are the parts that could not be read; the rest of the document still stands.
	Problems []string `json:"problems,omitempty"`
}

// statusServePort is one serve.ports entry and the stable host port its dev server is reached at.
type statusServePort struct {
	Host   int    `json:"host"`
	Port   int    `json:"port"`
	Name   string `json:"name,omitempty"`
	Scheme string `json:"scheme"`
	// Published: a running box of the project publishes Host now, as coop up --serve's does. An
	// editor session forwards the port itself, so it publishes nothing here. It is nil, and left out,
	// when the containers could not be read: false would say that no box publishes it.
	Published *bool `json:"published,omitempty"`
}

// statusBoxBuild distinguishes a rebuild from a request for new approval.
type statusBoxBuild struct {
	Reason  string   `json:"reason"`
	Command []string `json:"command"`
	// Refused: Coop refused these exact files, and Reason says what to fix before building again.
	Refused  bool `json:"refused,omitempty"`
	Approved bool `json:"approved,omitempty"`
}

// statusBoxBuildTimeout bounds the box build question. It reads the files a build would read and
// asks the runtime about two images, and a status document does not wait long for either.
const statusBoxBuildTimeout = 8 * time.Second

// statusBoxBuildOf asks what a launch asks before it starts a box (box.ProjectBuildStatus). It only
// reads. A project with no box Dockerfile, or one whose boxes are not network-restricted, costs a
// file check and no call to the runtime.
func (a *app) statusBoxBuildOf(repo string, rt runtime.Runtime) *statusBoxBuild {
	ctx, cancel := context.WithTimeout(context.Background(), statusBoxBuildTimeout)
	defer cancel()
	var required *box.ProjectBuildRequired
	if !errors.As(box.ProjectBuildStatus(a.cfg.Clone(), rt, box.RunSpec{Repo: repo, Ctx: ctx}, a.network.admission()), &required) {
		return nil // built, not needed, or a failure to look, which says nothing either way
	}
	if required.Approved && !required.Refused {
		return &statusBoxBuild{Reason: sentence(required.Reason), Command: []string{"coop", "build", approvedOnly}, Approved: true}
	}
	return &statusBoxBuild{Reason: sentence(required.Reason), Command: box.ProjectBuildArgv(), Refused: required.Refused}
}

// statusRun is one running box: what kind it is, what it works on, and who works in it.
type statusRun struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"` // local-loop, fork-loop, interactive, acp, review, gate…
	Role      string    `json:"role"`
	Workspace string    `json:"workspace"`
	Fork      string    `json:"fork,omitempty"`
	Task      string    `json:"task,omitempty"`
	StartedAt time.Time `json:"started_at"`
	// WaitingForServices: the box waits for another box to finish starting the project's services.
	WaitingForServices bool `json:"waiting_for_services,omitempty"`
	// Who works in it, when the box recorded it (forkspace.ExecutionFacts).
	Agent  string                         `json:"agent,omitempty"`
	Target string                         `json:"target,omitempty"`
	Stage  string                         `json:"stage,omitempty"`
	Roles  []forkspace.ExecutionFactsRole `json:"roles,omitempty"`
	// An editor session's box: Session is the same for every box of one coop acp process, and Label
	// is that session's --label. A dev server also names itself in Label.
	Session string `json:"session,omitempty"`
	Label   string `json:"label,omitempty"`
	// A loop box's run usage over the stages finished before it started (forkspace.ExecutionFacts).
	TokensIn        *int     `json:"tokens_in,omitempty"`
	TokensOut       *int     `json:"tokens_out,omitempty"`
	ReportedCostUSD *float64 `json:"reported_cost_usd,omitempty"`
	// Containers are the ones coop started for this box; null when the runtime could not be read.
	Containers []statusContainer `json:"containers"`
}

// statusLoop is a background loop: running, or ended with ExitCode (coop help loop lists them) and,
// when it failed or was refused, Error, the reason its log ends with.
type statusLoop struct {
	Running   bool       `json:"running"`
	PID       int        `json:"pid"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	ExitCode  *int       `json:"exit_code,omitempty"`
	Error     string     `json:"error,omitempty"`
	Log       string     `json:"log"`
}

// statusLoopOf is the project's background loop, or nil when none has run.
func statusLoopOf(repo string) (*statusLoop, error) {
	loops, problems := forkspace.BackgroundLoops(repo)
	if len(problems) > 0 {
		return nil, errors.Join(problems...)
	}
	log := forkspace.LoopLogPath(repo)
	for _, observation := range loops {
		if observation.Running {
			return &statusLoop{Running: true, PID: observation.Record.PID, StartedAt: observation.Record.StartedAt.UTC(), Log: log}, nil
		}
	}
	exit, ok, err := forkspace.ReadLoopExit(repo)
	if err != nil || !ok {
		return nil, err
	}
	ended := exit.EndedAt.UTC()
	return &statusLoop{PID: exit.PID, StartedAt: exit.StartedAt.UTC(), EndedAt: &ended, ExitCode: &exit.ExitCode, Error: exit.Error, Log: log}, nil
}

// statusBranch is the checked-out branch, the commits its upstream does not have, and how many
// commits the upstream has that the branch lacks, as of the last fetch.
type statusBranch struct {
	Name     string         `json:"name"`
	Head     string         `json:"head,omitempty"`     // the checked-out commit
	Unborn   bool           `json:"unborn,omitempty"`   // the repository has no commit on it yet
	Upstream string         `json:"upstream,omitempty"` // empty when it tracks nothing
	Ahead    []statusCommit `json:"ahead"`
	Behind   int            `json:"behind"`
}

type statusCommit struct {
	ID          string    `json:"id"`
	Subject     string    `json:"subject"`
	Signed      bool      `json:"signed"`
	CommittedAt time.Time `json:"committed_at"`
}

// statusChecks is the checks a fork's merge runs, as coop resolves them, in run order.
type statusChecks struct {
	Configured bool              `json:"configured"`
	List       []statusCheckItem `json:"list"`
}

// statusCheckItem is one check: its name, absent for the one-command form, and its command.
type statusCheckItem struct {
	Name    string `json:"name,omitempty"`
	Command string `json:"command"`
}

func (a *app) cmdStatus(args []string) (int, error) {
	asJSON, watch, all := false, false, false
	options := []string{"--json", "--watch", "--all-projects"}
	for _, arg := range args {
		switch arg {
		case "--json":
			asJSON = true
		case "--watch":
			watch = true
		case "--all-projects":
			all = true
		default:
			if strings.HasPrefix(arg, "-") {
				return 2, ui.UnknownOptionAmong(arg, "coop status", options)
			}
			return 2, ui.UnexpectedArgument(arg, "coop status", statusSyntax)
		}
	}
	if !asJSON {
		return 2, &ui.UsageError{
			Headline: `"coop status" prints JSON for programs`,
			Cause:    "Add --json. To read the same yourself: coop tasks, coop fork ls and coop net.",
			Rows:     [][2]string{{"Usage:", statusSyntax}},
		}
	}
	// One project, the one this command runs in, or every project Coop was run in. COOP_TASKS
	// names queues of the project it is set in, so it is not used for the others.
	projects := box.KnownProjectPaths
	if all {
		cfg := *a.cfg
		cfg.TasksFiles = nil
		a = &app{cfg: &cfg, rt: a.rt, rtSet: a.rtSet, argv: a.argv, desktopStatus: a.desktopStatus}
	} else {
		repo, err := box.ResolveRepo(a.cfg.RepoOverride)
		if err != nil {
			return -1, err
		}
		if a.desktopStatus {
			// Adding an existing checkout in the window starts with a single read.
			// Register it for the shared watcher, just as dispatch does for status.
			box.RememberProject(repo)
		}
		projects = func() []string { return []string{repo} }
	}
	if !watch {
		var doc any
		if all {
			doc = statusAllJSON{Version: 1, GeneratedAt: time.Now().UTC(), Projects: a.statusDocuments(projects())}
		} else {
			doc = a.statusDocument(projects()[0])
		}
		encoder := json.NewEncoder(os.Stdout)
		if !a.desktopStatus {
			encoder.SetIndent("", "  ")
		}
		if err := encoder.Encode(doc); err != nil {
			return 1, err
		}
		return 0, nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, gone := untilReaderGone(ctx)
	defer gone()
	return a.watchStatus(ctx, projects, 2*time.Second)
}

// statusAllJSON is coop status --json --all-projects: every project Coop was run in, the most
// recently used first, each as its own status document.
type statusAllJSON struct {
	Version     int          `json:"version"`
	GeneratedAt time.Time    `json:"generated_at"`
	Projects    []statusJSON `json:"projects"`
}

// statusReaders is how many projects are read at once: a read is mostly file and git work, and a
// supervising program should not take every core to draw a list.
const statusReaders = 4

// statusDocuments reads several projects side by side and keeps their order.
func (a *app) statusDocuments(repos []string) []statusJSON {
	docs := make([]statusJSON, len(repos))
	var wg sync.WaitGroup
	slots := make(chan struct{}, statusReaders)
	for i, repo := range repos {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			docs[i] = a.statusDocument(repo)
		}()
	}
	wg.Wait()
	return docs
}

// statusWatched is what --watch keeps for one project between ticks.
type statusWatched struct {
	last    []byte    // digest of the last document printed, without its time
	stamp   string    // statusStamp when its last read began
	readAt  time.Time // when its last read began
	gitDir  string    // resolved once a read, so a tick starts no git
	busy    bool      // a box was running at the last read
	same    int       // timed reads in a row that found nothing new while a box ran
	reading bool      // a read is under way; the next waits for it

	dockerfile  string   // Only the configured path. Each tick still checks its file.
	queues      []string // queueRoots at queuesStamp, for the tick's stamp check
	queuesStamp string   // projectFileStamp those queues were listed under; empty holds none
}

// tickQueues is queueRoots for the tick's stamp check. The list comes from .agent/project.yaml,
// so it is listed again only when that file changed: parsing the file for every project at every
// tick was most of an idle watch's cost.
func (a *app) tickQueues(repo string, w *statusWatched) []string {
	stamp := projectFileStamp(repo, time.Now())
	if stamp != "" && stamp == w.queuesStamp {
		return w.queues
	}
	queues, err := a.queueRoots(repo)
	w.queues, w.queuesStamp = queues, ""
	p, loadErr := project.Load(repo)
	w.dockerfile = project.DefaultDockerfile
	if loadErr == nil {
		w.dockerfile = p.DockerfileRel()
		if err == nil {
			w.queuesStamp = stamp
		}
	}
	return queues
}

// projectFileStamp tracks the queue and Dockerfile configuration by file identity and times, and
// whether the project has its own queue folder. It is empty, and so matches nothing, while the
// file is under two seconds old: a disk with a coarse clock gives two quick writes one time.
func projectFileStamp(repo string, now time.Time) string {
	var st unix.Stat_t
	err := unix.Lstat(filepath.Join(repo, project.File), &st)
	own, ownErr := os.Stat(filepath.Join(repo, ".agent", "tasks"))
	hasOwn := ownErr == nil && own.IsDir()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Sprintf("none %t", hasOwn)
	case err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || now.Sub(time.Unix(0, st.Mtim.Nano())) < 2*time.Second:
		return ""
	}
	return fmt.Sprintf("%d %d %d %d %d %d %t", st.Dev, st.Ino, st.Mode, st.Size, st.Mtim.Nano(), st.Ctim.Nano(), hasOwn)
}

// reread is how long the project's last read holds while no stamp moves.
func (w *statusWatched) reread() time.Duration {
	switch {
	case w.gitDir == "":
		return statusRefresh
	case w.busy:
		return statusRefresh << w.same
	}
	return statusRefreshQuiet
}

// statusRead is one finished read of a project.
type statusRead struct {
	repo   string
	watch  *statusWatched
	doc    statusJSON
	digest []byte
	err    error
	gitDir string
	stamp  string
	readAt time.Time
	gone   bool // the folder was gone after the read, so its document is not the project's
}

// A preview keeps its worker slot. Only the complete read can advance
// freshness, suppress a later update or change the polling interval.
func (w *statusWatched) publish(read statusRead) bool {
	if len(read.doc.LoadingArchive) != 0 {
		return true
	}
	w.reading, w.gitDir = false, read.gitDir
	// Don't retain a failed listing for the five-minute quiet interval, nor for a longer
	// wait between two reads of a project with a box.
	unlisted := slices.ContainsFunc(read.doc.Problems, func(s string) bool {
		return strings.HasPrefix(s, "containers:")
	})
	w.busy = len(read.doc.Runs) > 0 || unlisted
	if unlisted || read.gone || !bytes.Equal(read.digest, w.last) {
		w.same = 0
	} else if w.same < statusRefreshSteps {
		w.same++
	}
	w.stamp, w.readAt = read.stamp, read.readAt
	if read.gone || bytes.Equal(read.digest, w.last) {
		return false
	}
	w.last = read.digest
	return true
}

// Hash in the project worker so large queues neither stall the other
// projects nor leave a whole JSON document resident for each idle watch.
func statusDigest(doc statusJSON) ([]byte, error) {
	doc.GeneratedAt = time.Time{}
	h := sha256.New()
	if err := json.NewEncoder(h).Encode(&doc); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

// statusRelist is how many ticks pass between two readings of the project list.
const statusRelist = 5

const (
	// statusBeat is the line a watch prints for the desktop app when it asks (COOP_DESKTOP_BEAT):
	// a watch with nothing new is silent for hours, and so is one that hangs. The public watch
	// never prints it.
	statusBeat = `{"beat":true}`
	// statusBeatTicks is how many ticks pass between two beats: half a minute.
	statusBeatTicks = 15
	// statusJamTicks is how many ticks reads may be under way with none of them ending before the
	// beats stop, ten minutes: the tick goes on when every reader waits for a disk or a Git that
	// does not answer, and no project's line would come any more.
	statusJamTicks = 300
)

// watchStatus prints each project's status as one line, then again each time it changes, until ctx
// ends or the reader goes away. Each line is one project's whole document, so a reader that missed
// one loses nothing. projects is asked again every few ticks: with --all-projects a project Coop is
// first run in joins the watch, and one whose folder is gone leaves it without a line.
//
// Reading a whole project takes seconds in a large one, so every tick it first compares the times
// of what a change touches (statusStamp) and reads again only when one moved, or when the project's
// reread time has passed, for the changes no file time shows. Each project is read on its own, a
// few at a time, so one whose Git does not answer holds back no other project's line.
func (a *app) watchStatus(ctx context.Context, projects func() []string, every time.Duration) (int, error) {
	// Nearly all of a read is the archive of done tasks, which does not change: this process
	// keeps what it read of each while its files are the same.
	tasks.KeepArchivedTasks()
	watched := map[string]*statusWatched{}
	done := make(chan statusRead)
	slots := make(chan struct{}, statusReaders)
	var repos []string
	beat := a.desktopStatus && os.Getenv("COOP_DESKTOP_BEAT") == "1"
	jam := 0 // ticks since a read ended, while one is under way
	tick := time.NewTimer(0)
	defer tick.Stop()
	for ticks := 0; ; {
		select {
		case <-ctx.Done():
			return 0, nil
		case read := <-done:
			jam = 0
			w := watched[read.repo]
			if w != read.watch {
				continue // it left the list while it was read
			}
			if read.err != nil {
				return 1, read.err
			}
			if !w.publish(read) {
				continue
			}
			if err := json.NewEncoder(os.Stdout).Encode(&read.doc); err != nil {
				if errors.Is(err, syscall.EPIPE) {
					return 0, nil // the reader stopped reading
				}
				return 1, err
			}
		case <-tick.C:
			// Before the tick's own work, which looks into every project's folder and can hang.
			if beat && ticks%statusBeatTicks == 0 && jam < statusJamTicks {
				if _, err := fmt.Println(statusBeat); errors.Is(err, syscall.EPIPE) {
					return 0, nil
				}
			}
			relisted := ticks%statusRelist == 0
			relist := func() {
				repos = projects()
				for repo := range watched {
					if !slices.Contains(repos, repo) {
						delete(watched, repo)
					}
				}
			}
			if relisted {
				relist()
			}
			ticks++
			jam++
			reading := false
			var due []string
			for _, repo := range repos {
				w := watched[repo]
				if w == nil {
					w = &statusWatched{}
					watched[repo] = w
				}
				if w.reading {
					reading = true
					continue
				}
				if time.Since(w.readAt) < w.reread() {
					queues := a.tickQueues(repo, w)
					if statusStampForBuild(repo, queues, w.gitDir, a.desktopStatus, w.dockerfile)+a.secretsStamp() == w.stamp {
						continue
					}
				}
				due = append(due, repo)
			}
			if !reading {
				jam = 0
			}
			// A folder that was removed moves its stamps too: the list is read again before
			// anything is, so a project that is gone leaves without a line.
			if len(due) > 0 && !relisted {
				relist()
			}
			for _, repo := range due {
				w := watched[repo]
				if w == nil {
					continue
				}
				w.reading = true
				go func() {
					select {
					case slots <- struct{}{}:
					case <-ctx.Done():
						return
					}
					// Even the first Git lookup can stall. Keep it off the tick path
					// and stamp before reading so a change during the read is seen.
					read := statusRead{repo: repo, watch: w, readAt: time.Now()}
					read.gitDir = forkspace.GitOut(repo, "rev-parse", "--absolute-git-dir")
					if read.gitDir == "" {
						read.gitDir = w.gitDir // keep watching refs across a transient Git failure
					}
					queues, err := a.queueRoots(repo)
					read.stamp = statusStamp(repo, queues, read.gitDir, a.desktopStatus) + a.secretsStamp()
					var preview func(statusJSON)
					if a.desktopStatus && w.readAt.IsZero() && err == nil && os.Getenv("COOP_DESKTOP_PROGRESSIVE") == "1" && slices.ContainsFunc(queues, tasks.LargeArchive) {
						preview = func(doc statusJSON) {
							if _, err := os.Stat(repo); err != nil {
								return
							}
							select {
							case done <- statusRead{repo: repo, watch: w, doc: doc}:
							case <-ctx.Done():
							}
						}
					}
					read.doc = a.readStatusProgressively(repo, queues, err, preview)
					read.digest, read.err = statusDigest(read.doc)
					// The folder can go between the listing and the read; the next listing drops it.
					_, err = os.Stat(repo)
					read.gone = errors.Is(err, fs.ErrNotExist)
					<-slots
					select {
					case done <- read:
					case <-ctx.Done():
					}
				}()
			}
			tick.Reset(every)
		}
	}
}

const (
	// statusRefresh is how often --watch reads a project with a running box even when no stamp
	// moved: a box changes what no file time here shows, such as its containers.
	statusRefresh = 30 * time.Second
	// statusRefreshSteps is how many times that wait doubles while the reads find nothing new, to
	// two minutes: a box that sits idle for hours, an open editor session, otherwise costs a whole
	// read of the project and its task archive twice a minute. Any change puts it back.
	statusRefreshSteps = 2
	// statusRefreshQuiet is the same for a project with no box running, where the stamps cover
	// the work and only a change made outside the project (an approval, a sign-in) is left.
	statusRefreshQuiet = 5 * time.Minute
)

// secretsStamp is the part of a desktop watch's stamp that sees a secret saved, removed or asked
// for: those records are machine-wide, outside every project folder.
func (a *app) secretsStamp() string {
	if !a.desktopStatus {
		return ""
	}
	var b strings.Builder
	for _, path := range box.SecretReviewFiles(a.cfg) {
		if info, err := os.Stat(path); err == nil {
			fmt.Fprintf(&b, "%s %d %d\n", path, info.ModTime().UnixNano(), info.Size())
		}
	}
	return b.String()
}

// statusStamp is the modification times of what a change to the status touches: the task queue
// folders (a task added or moved), each open task's task.md and decision.md (a ticked subtask, an
// answer), the fork records and running-box folders (a fork or box starting or ending), each
// fork's own Git log (its commits), the branch's Git refs and log (a commit, a sign, a push), the
// project file (its checks and network rules), the box Dockerfile and the record of its last build
// (box_build), and the project's network approval records and its uses: and mcp: approval (an
// approve or a forget, which change no file in the project but its marker). Only a reader starts
// Git, even when the last lookup failed and gitDir is empty.
func statusStamp(repo string, roots []string, gitDir string, desktop bool) string {
	return statusStampForBuild(repo, roots, gitDir, desktop, project.DockerfilePath(repo))
}

func statusStampForBuild(repo string, roots []string, gitDir string, desktop bool, dockerfile string) string {
	var b strings.Builder
	b.WriteString(tasks.QueueStamps(roots))
	b.WriteString(tasks.OpenTaskStamps(roots))
	stamp := func(path string) {
		// A sync can replace a file while retaining its size and mtime.
		var st unix.Stat_t
		if unix.Stat(path, &st) == nil {
			fmt.Fprintf(&b, "%s %d %d %d %d %d\n", path, st.Dev, st.Ino, st.Size, st.Mtim.Nano(), st.Ctim.Nano())
		}
	}
	state := forkspace.StateDir(repo)
	for _, path := range append([]string{state, filepath.Join(state, "executions"), filepath.Join(state, "execution-facts"), forkspace.Home(repo), filepath.Join(repo, ".agent", "project.yaml")}, box.ProjectBuildChangeFiles(repo, dockerfile)...) {
		stamp(path)
	}
	b.WriteString(box.SavedWorkStamp(repo))
	stampApprovals := func(dir string) {
		for _, path := range append(box.NetworkApprovalFiles(dir), box.UsesApprovalFile(dir), box.PrivateFolderApprovalFile(dir), box.ProjectAccountApprovalFile(dir)) {
			stamp(path)
		}
		stamp(filepath.Join(dir, ".agent", "loop.yaml"))
		stamp(filepath.Join(dir, preset.Dir))
		for _, name := range preset.List(dir, "") {
			stamp(filepath.Join(dir, preset.Dir, name, "preset.yaml"))
		}
	}
	stampApprovals(repo)
	names, _ := forkspace.Names(repo)
	for _, name := range names {
		dir := forkspace.Workspace(repo, name)
		stamp(filepath.Join(dir, ".git", "logs", "HEAD"))
		if !desktop {
			continue
		}
		stamp(filepath.Join(dir, ".agent", "project.yaml"))
		stampApprovals(dir)
	}
	if gitDir != "" {
		for _, path := range []string{"HEAD", "packed-refs", filepath.Join("logs", "HEAD"), "refs/heads"} {
			stamp(filepath.Join(gitDir, path))
		}
		// A push or fetch replaces a file under refs/remotes/<remote>/, which changes that folder
		// and not refs/remotes itself, so every folder below it is stamped.
		_ = filepath.WalkDir(filepath.Join(gitDir, "refs", "remotes"), func(path string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				stamp(path)
			}
			return nil
		})
	}
	return b.String()
}

// queueRoots is the project's task queue folders, as coop tasks reads them: COOP_TASKS, else the
// project's own and its subprojects'.
func (a *app) queueRoots(repo string) ([]string, error) {
	rels, err := tasks.TaskQueues(a.cfg, repo, nil)
	if err != nil {
		return nil, err
	}
	roots := make([]string, len(rels))
	for i, rel := range rels {
		roots[i] = filepath.Join(repo, rel)
	}
	return roots, nil
}

// Checkout writes need a fresh loop check, without waiting for task history,
// network, container or build status. Include foreground and detached loops.
func checkoutStatus(repo string) (statusJSON, error) {
	doc := statusJSON{Version: 2, Project: repo, Runs: []statusRun{}}
	executions, problems := forkspace.Executions(repo)
	if len(problems) != 0 {
		return doc, errors.Join(problems...)
	}
	for _, e := range executions {
		if e.Record.Kind == forkspace.ExecutionLocalLoop && !e.Stale {
			if !e.Running {
				return doc, errors.New("could not verify a local loop")
			}
			doc.Runs = append(doc.Runs, statusRun{Kind: string(e.Record.Kind)})
		}
	}
	var err error
	doc.Loop, err = statusLoopOf(repo)
	return doc, err
}

// statusDocument reads the project once. A part that cannot be read is named in Problems and left
// empty, so one failure never hides the rest.
//
// In a large project the task read, the forks' Git, the network records and the runtime each take
// a few hundred milliseconds, so the parts that need nothing from the task read are read beside it,
// each in a goroutine of its own, and joined in the order the document lists them.
func (a *app) statusDocument(repo string) statusJSON {
	queues, err := a.queueRoots(repo)
	return a.readStatus(repo, queues, err)
}

func (a *app) readStatus(repo string, queues []string, queueErr error) statusJSON {
	return a.readStatusProgressively(repo, queues, queueErr, nil)
}

func (a *app) readStatusProgressively(repo string, queues []string, queueErr error, preview func(statusJSON)) statusJSON {
	doc := statusJSON{Version: 2, Project: repo, GeneratedAt: time.Now().UTC(), Runs: []statusRun{}}
	problem := func(part string, err error) {
		doc.Problems = append(doc.Problems, part+": "+err.Error())
	}
	// Freeze the selection for this document. Other projects may refresh
	// the watch while its fork and build readers are still running.
	desktop := a.desktopStatus
	rt, rtErr := a.statusRuntime()
	a = &app{cfg: a.cfg, argv: a.argv, rt: rt, rtSet: rtErr == nil}
	containers := statusInBackground(func() statusContainersPart {
		if rtErr != nil {
			return statusContainersPart{err: rtErr}
		}
		// Desktop samples resource use independently. Do not hold up the
		// shared inventory (and every other project) waiting for stats.
		wantUse := false
		if !desktop {
			executions, _ := forkspace.Executions(repo)
			wantUse = slices.ContainsFunc(executions, func(o forkspace.ExecutionObservation) bool { return o.Running })
		}
		listed, use, err := statusContainersRead(rt, wantUse)
		return statusContainersPart{listed, use, err}
	})
	var forkApprovals func() map[string]statusForkApproval
	if desktop {
		forkApprovals = statusInBackground(func() map[string]statusForkApproval { return a.statusForkApprovals(repo) })
	}
	forks := statusInBackground(func() statusForksPart {
		forks, err := a.forkctl().ForkStatuses(repo, false)
		if err != nil {
			return statusForksPart{err: err}
		}
		problems, _ := forks["problems"].([]string)
		return statusForksPart{forks["workspaces"], problems, nil}
	})
	branchPart := statusInBackground(func() statusBranchPart {
		part := statusBranchPart{branch: statusBranchOf(repo)}
		if !desktop {
			part.worktree = statusWorktreeOf(repo)
		}
		return part
	})
	// Reads the log and counts its newest commits' lines ahead, for the statusClosingLog below. Git
	// walks the whole history when few commits carry a trailer, so with no done task it is not asked.
	var closing func() closingAt
	if !desktop && slices.ContainsFunc(queues, tasks.HasArchive) {
		closing = statusInBackground(func() closingAt { return statusClosingLog(repo) })
	}
	network := statusInBackground(func() statusNetworkPart {
		access, err := box.ProjectNetworkAccess(context.Background(), a.cfg, repo)
		if err != nil {
			return statusNetworkPart{err: err}
		}
		var services *box.ServicesNeedRules
		if access.Pending == nil || access.Pending.Additive {
			services, _ = box.ServicesRefusalUnder(a.cfg, repo, access)
		}
		network := netAccessDocument(repo, access, services, box.ServiceFilesMissingUnder(a.cfg, repo, access))
		return statusNetworkPart{&network, nil}
	})
	unapproved := statusInBackground(func() statusUnapprovedPart {
		reviews, err := a.reviewProjectDependencies(context.Background(), repo)
		part := statusUnapprovedPart{approveProjectReviews: reviews, err: err}
		if err == nil {
			// Read paths alongside the queue. Only coop approve reads
			// and presents the changes for a decision.
			part.paths, part.pathsErr = box.PendingApprovalFilePaths(a.cfg, repo)
		}
		return part
	})
	boxBuild := statusInBackground(func() *statusBoxBuild {
		if rtErr != nil {
			return nil
		}
		return a.statusBoxBuildOf(repo, rt)
	})

	if queueErr != nil {
		problem("tasks", queueErr)
	}
	tasks.ReleaseEndedClaims(context.Background(), repo, queues)
	readFull := func() tasks.ProjectSnapshot {
		snapshot := tasks.ReadProjectSnapshot(repo, queues)
		snapshot.FillStandings()
		return snapshot
	}
	var snapshot tasks.ProjectSnapshot
	var full func() tasks.ProjectSnapshot
	if preview != nil {
		full = statusInBackground(readFull)
		snapshot, doc.LoadingArchive = tasks.ReadActiveProjectSnapshot(repo, queues)
	} else {
		snapshot = readFull()
	}
	backlog, unread := tasks.ReadProjectBacklog(queues)
	doc.Backlog = backlog
	doc.Problems = append(doc.Problems, unread...)
	if saved, err := statusSavedWorkOf(repo); err != nil {
		problem("saved work", err)
	} else {
		doc.SavedWork = saved
	}
	if background, err := statusLoopOf(repo); err != nil {
		problem("loop", err)
	} else {
		doc.Loop = background
	}
	if forkApprovals != nil {
		doc.ForkApprovals = forkApprovals()
	}
	if read := forks(); read.err != nil {
		problem("forks", read.err)
	} else {
		doc.Forks = read.workspaces
		doc.Problems = append(doc.Problems, read.problems...)
	}
	branch := branchPart()
	doc.Branch, doc.Worktree = branch.branch, branch.worktree
	// HEAD again, after the task states: a task committed and marked done during this read has its
	// commit in the log at the later HEAD. statusClosingLog keeps the log by HEAD, so an unchanged
	// HEAD costs one rev-parse.
	if closing != nil {
		closing()
	}
	if !desktop && slices.ContainsFunc(snapshot.Tasks, func(t tasks.ProjectTaskSnapshot) bool { return t.State == "done" }) {
		statusClosingCommits(repo, statusClosingLog(repo), snapshot.Tasks)
	}
	if read := network(); read.err != nil {
		problem("network", read.err)
	} else {
		doc.Network = read.network
	}
	if desktop {
		if review, err := box.ReviewSecrets(a.cfg, repo); err != nil {
			problem("secrets", err)
		} else if len(review.Secrets) != 0 || len(review.Requests) != 0 {
			doc.Secrets = &review
		}
	}
	reviews := unapproved()
	doc.DevServer = reviews.serve.Command != ""
	for _, port := range reviews.serve.Entries() {
		doc.ServePorts = append(doc.ServePorts, statusServePort{
			Host: project.HostPort(repo, port.Port), Port: port.Port, Name: port.Name, Scheme: port.URLScheme(),
		})
	}
	if reviews.err != nil {
		problem("approvals", reviews.err)
	} else {
		doc.Unapproved = reviews.pending()
		if reviews.pathsErr != nil {
			problem("host files", reviews.pathsErr)
		} else {
			doc.HostFiles = reviews.paths
		}
		doc.AutoServices = reviews.autoServices
		doc.AutoServiceProjects = reviews.autoServiceProjects
		if reviews.usesErr != nil {
			problem("uses", reviews.usesErr) // coop up refuses until it resolves
		}
	}
	doc.BoxBuild = boxBuild()
	doc.Checks.List = []statusCheckItem{}
	if checks, err := a.forkctl().MergeChecks(repo); err != nil {
		problem("checks", err)
	} else {
		doc.Checks.Configured = len(checks) > 0
		for _, check := range checks {
			doc.Checks.List = append(doc.Checks.List, statusCheckItem{Name: check.Name, Command: check.Command})
		}
	}
	if !desktop {
		var blocks []accountBlock
		for _, agent := range agents.Names() {
			blocks = append(blocks, a.accountBlock(agent))
		}
		doc.Accounts = credentialsDocument(blocks)
	}
	read := containers()
	if read.err != nil {
		problem("containers", read.err)
	}
	if full != nil {
		if len(doc.LoadingArchive) != 0 {
			preview(doc.withTasks(snapshot, read))
			doc.LoadingArchive = nil
		}
		snapshot = full()
	}
	return doc.withTasks(snapshot, read)
}

// Both updates share the same host and approval reads. Bind running
// containers to the execution registry read with each set of tasks.
func (doc statusJSON) withTasks(snapshot tasks.ProjectSnapshot, read statusContainersPart) statusJSON {
	repo := doc.Project
	doc.Queues, doc.Tasks = snapshot.Queues, snapshot.Tasks
	doc.Problems = append(slices.Clip(doc.Problems), snapshot.Problems...)
	var facts map[string]forkspace.ExecutionFacts
	for _, observation := range snapshot.Executions {
		if !observation.Running {
			continue
		}
		record := observation.Record
		run := statusRun{
			ID: record.ID, Kind: string(record.Kind), Role: string(record.Role), Workspace: record.Workspace,
			StartedAt: record.StartedAt.UTC(), WaitingForServices: observation.WaitingForServices,
		}
		if record.Fork != nil {
			run.Fork = record.Fork.Name
		}
		if record.Task != nil {
			run.Task = record.Task.ID
		}
		if len(doc.Runs) == 0 {
			facts = forkspace.ReadExecutionFacts(repo)
		}
		if f, ok := facts[record.ID]; ok {
			run.Agent, run.Target, run.Stage, run.Roles = f.Agent, f.Target, f.Stage, f.Roles
			run.TokensIn, run.TokensOut, run.ReportedCostUSD = f.TokensIn, f.TokensOut, f.ReportedCostUSD
			run.Session, run.Label = f.Session, f.Label
		}
		doc.Runs = append(doc.Runs, run)
	}
	if read.err == nil {
		byRun, strays := statusContainers(repo, doc.Runs, read.listed, read.use)
		for i := range doc.Runs {
			doc.Runs[i].Containers = nonNil(byRun[doc.Runs[i].ID])
		}
		doc.StrayContainers = strays
		doc.ServePorts = slices.Clone(doc.ServePorts) // an earlier copy of the document may be printing
		for i := range doc.ServePorts {
			published := slices.ContainsFunc(doc.Runs, func(run statusRun) bool {
				return slices.ContainsFunc(run.Containers, func(c statusContainer) bool {
					return slices.ContainsFunc(c.PublishedPorts, func(entry string) bool { return publishesHostPort(entry, doc.ServePorts[i].Host) })
				})
			})
			doc.ServePorts[i].Published = &published
		}
	}
	return doc
}

// What the parts of statusDocument read beside the task read.
type (
	statusContainersPart struct {
		listed []runtime.ListedContainer
		use    map[string]runtime.ContainerUse
		err    error
	}
	statusForksPart struct {
		workspaces any
		problems   []string
		err        error
	}
	statusBranchPart struct {
		branch   *statusBranch
		worktree *statusWorktree
	}
	statusNetworkPart struct {
		network *netAccessJSON
		err     error
	}
	statusUnapprovedPart struct {
		approveProjectReviews
		err      error
		paths    []string
		pathsErr error
	}
)

type statusForkApproval struct {
	Reason  string `json:"reason"`
	Refused bool   `json:"refused,omitempty"`
	// RunsOnApproval is set when the fork's agents still start, with the access approved before.
	RunsOnApproval bool `json:"runs_on_approval,omitempty"`
}

// Only send the menu hint. Opening a row reads the actual review in that checkout.
func (a *app) statusForkApprovals(repo string) map[string]statusForkApproval {
	pending := make(map[string]statusForkApproval)
	names, _ := forkspace.Names(repo)
	ctx := context.Background()
	for _, name := range names {
		dir := forkspace.Workspace(repo, name)
		access, err := box.ProjectNetworkAccess(ctx, a.cfg, dir)
		if err == nil && access.Pending != nil {
			pending[dir] = statusForkApproval{Reason: access.Pending.Sentence(), Refused: access.Refused != nil, RunsOnApproval: access.Pending.Additive}
			continue
		}
		if deps, _ := a.reviewProjectDependencies(ctx, dir); deps.mcp != nil {
			pending[dir] = statusForkApproval{Reason: "MCP server access"}
		} else if deps.uses != nil {
			pending[dir] = statusForkApproval{Reason: "Project dependencies"}
		} else if deps.accounts != nil {
			pending[dir] = statusForkApproval{Reason: "Project account selection", RunsOnApproval: true}
		} else if deps.folders != nil {
			pending[dir] = statusForkApproval{Reason: "Private folder access", RunsOnApproval: true}
		} else if err == nil {
			if services, _ := box.ServicesRefusalUnder(a.cfg, dir, access); services != nil {
				pending[dir] = statusForkApproval{Reason: services.Headline()}
			}
		}
	}
	return pending
}

// statusInBackground starts read in a goroutine of its own and returns what waits for its value.
func statusInBackground[T any](read func() T) func() T {
	done := make(chan T, 1)
	go func() { done <- read() }()
	return sync.OnceValue(func() T { return <-done })
}

// statusBranchOf is the checked-out branch and what its upstream lacks, newest first, at most 2000
// commits. A commit is signed when it carries a signature header, as coop sign decides it.
func statusBranchOf(repo string) *statusBranch {
	head, name, _ := strings.Cut(forkspace.GitOut(repo, "rev-parse", "HEAD", "--abbrev-ref", "HEAD"), "\n")
	unborn := name == ""
	if unborn { // before the first commit HEAD resolves to nothing, but it names the branch
		name = forkspace.GitOut(repo, "symbolic-ref", "--quiet", "--short", "HEAD")
	}
	if name == "" {
		return nil
	}
	branch := &statusBranch{Name: name, Head: head, Unborn: unborn, Ahead: []statusCommit{}}
	branch.Upstream = forkspace.GitOut(repo, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
	if branch.Upstream == "" {
		return branch
	}
	branch.Ahead = parseRawLog(forkspace.GitOut(repo, "log", "-n", "2000", "--pretty=raw", "@{upstream}..HEAD"))
	// No fetch here: the count is what the last fetch saw.
	branch.Behind, _ = strconv.Atoi(forkspace.GitOut(repo, "rev-list", "--count", "HEAD..@{upstream}"))
	return branch
}

// parseRawLog reads git log --pretty=raw: each commit's header, a blank line, then its message
// indented by four spaces.
func parseRawLog(raw string) []statusCommit {
	commits := []statusCommit{}
	var current *statusCommit
	inHeader := false
	for _, line := range strings.Split(raw, "\n") {
		if id, ok := strings.CutPrefix(line, "commit "); ok {
			commits = append(commits, statusCommit{ID: strings.Fields(id + " ")[0]})
			current, inHeader = &commits[len(commits)-1], true
			continue
		}
		if current == nil {
			continue
		}
		switch {
		case inHeader && line == "":
			inHeader = false
		case inHeader && (strings.HasPrefix(line, "gpgsig ") || strings.HasPrefix(line, "gpgsig-sha256 ")):
			current.Signed = true
		case inHeader && strings.HasPrefix(line, "committer "):
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if secs, err := strconv.ParseInt(fields[len(fields)-2], 10, 64); err == nil {
					current.CommittedAt = time.Unix(secs, 0).UTC()
				}
			}
		case !inHeader && current.Subject == "" && strings.HasPrefix(line, "    "):
			current.Subject = strings.TrimPrefix(line, "    ")
		}
	}
	return commits
}
