package forkctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

func (c *Control) ForkLs(args []string) (int, error) {
	asJSON := false
	rest := make([]string, 0, len(args))
	for _, x := range args {
		if x == "--json" {
			asJSON = true
			continue
		}
		rest = append(rest, x)
	}
	if len(rest) > 0 { // a stray token should fail, not be silently ignored
		return 2, ui.ExtraArgument(rest[0], "coop fork ls", "coop fork ls [--json]", []string{"--json"})
	}
	repo, err := box.ResolveRepo(c.cfg.RepoOverride)
	if err != nil {
		return -1, err
	}
	if asJSON {
		return c.forkLsJSON(repo)
	}
	projectSnapshot := tasks.ReadProjectSnapshot(repo, nil)
	nameSet := map[string]bool{}
	lifecycleNames, err := forkspace.LifecycleNames(repo)
	if err != nil {
		return -1, err
	}
	for _, name := range lifecycleNames {
		nameSet[name] = true
	}
	for _, fork := range projectSnapshot.Forks {
		nameSet[fork.Name] = true
	}
	names := make([]string, 0, len(nameSet))
	for name := range nameSet {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		listing("No forks yet.")
		listing("")
		// A fork is a copy of a Git repository, so outside one the way forward is Git, not a fork.
		if c.cfg.RepoOverride == "" {
			if _, found, err := box.FindRepo(); err == nil && !found {
				listing("  Forks need a Git repository: run git init, then coop init.")
				return 0, nil
			}
		}
		listing("  Create one: coop fork myfork claude")
		return 0, nil
	}
	statuses := c.gatherForkStatuses(repo, names, projectSnapshot)
	// One compact block per fork, not an eight-column table: a table truncates names, hides what
	// its symbols mean, and pads every fork to the widest one. Each row is a labeled fact, and a
	// fact nobody recorded is left out rather than shown as a dash.
	listing("Forks")
	for _, s := range statuses {
		listing("")
		state := stateWords(s.stateCell(), s.Elsewhere)
		if s.neverStarted() {
			state = "never started"
		}
		if s.requestState() == "working" && s.stateCell() == "running" {
			state = "working on requested changes"
		}
		heading := "  " + s.Name + " · " + state
		if s.Updated != "" {
			heading += " · updated " + s.Updated
		}
		listing("%s", heading)
		if s.neverStarted() {
			listing("    Start failed: %s", ui.SafeInline(s.StartError)) // the agent can write the note
		}
		if s.stateCell() == "failed" {
			listing("    Loop failed: %s", ui.SafeInline(s.LoopError))
		}
		if s.stateCell() == "idle" && s.LoopEnd != "" {
			listing("    Last loop: %s", ui.SafeInline(s.LoopEnd)) // the agent can write the note
		}
		if s.stateCell() == "launch-wait" {
			listing("    %s", ui.SafeInline(s.launchWaitLine()))
		}
		if s.stateCell() == "changed" || s.stateCell() == "conflict" {
			listing("    %s", s.driftLine())
		}
		if s.stateCell() == "partly-removed" {
			listing("    Finish removing it: coop fork rm %s", s.Name)
		}
		if s.Agent != "" && s.Agent != "?" {
			listing("    Agent: %s", ui.SafeInline(s.Agent)) // a target the agent can write, parsed but not escaped
		}
		if s.Isolated {
			listing("    Isolated: yes")
		}
		if s.Branch != "" {
			listing("    Branch: %s", s.Branch)
		}
		if tasksLine := s.tasksLine(); tasksLine != "" {
			listing("    Tasks: %s", tasksLine)
		}
		if line := s.requestLine(); line != "" {
			listing("    Requested changes: %s", line)
		}
		if s.Ins != 0 || s.Del != 0 || s.Dirty {
			listing("    Changes: %s", s.changesLine())
		}
		if cost := s.costLine(); cost != "" {
			listing("    Reported cost: %s", cost)
		}
	}
	// A fork whose name is (or became) a reserved verb is unreachable by `coop fork <name>` — that
	// spelling runs the subcommand. forkspace.ValidName now refuses such names, so this only catches
	// forks made before that guard; point at the escape hatch (path/rm still take it as an explicit
	// arg).
	for _, n := range names {
		if forkspace.Reserved(n) {
			forkProblem(n, "Its name is also a fork command, so coop fork "+n+" runs that command.", "Its folder: coop fork path "+n)
		}
	}
	seenProblems := map[string]bool{}
	for _, status := range statuses {
		for _, problem := range status.Problems {
			if seenProblems[status.Name+problem] {
				continue
			}
			seenProblems[status.Name+problem] = true
			forkProblem(status.Name, problem, "")
		}
	}
	for _, problem := range projectSnapshot.Problems {
		if !seenProblems[problem] {
			seenProblems[problem] = true
			ui.Note("")
			ui.Note("  %s", ui.Yellow("⚠ Could not read this project's fork activity"))
			ui.Note("")
			ui.Note("        %s", problem)
		}
	}
	listing("")
	listing("%s", forkSummary(statuses))
	listing("Review a fork: coop fork review <name>")
	return 0, nil
}

// forkSummary is the listing's last fact: how many forks there are, then the ones that wait on a
// person, so a long listing does not hide them. Each group names its first forks and counts the rest.
func forkSummary(statuses []forkStatus) string {
	var failed, conflicting, ready []string
	for _, s := range statuses {
		switch {
		case s.neverStarted() || s.stateCell() == "failed":
			failed = append(failed, s.Name)
		case s.stateCell() == "conflict":
			conflicting = append(conflicting, s.Name)
		case s.stateCell() == "ready":
			ready = append(ready, s.Name)
		}
	}
	parts := []string{ui.Count(len(statuses), "fork")}
	for _, group := range []struct {
		words string
		names []string
	}{{"failed", failed}, {"conflicting", conflicting}, {"ready to merge", ready}} {
		if len(group.names) == 0 {
			continue
		}
		const shown = 3
		names := strings.Join(group.names[:min(len(group.names), shown)], ", ")
		if len(group.names) > shown {
			names += fmt.Sprintf(" +%d", len(group.names)-shown)
		}
		parts = append(parts, fmt.Sprintf("%d %s: %s", len(group.names), group.words, names))
	}
	return strings.Join(parts, " · ")
}

// listing writes one line of `coop fork ls`'s RESULT to stdout — the listing is the answer the
// command was run for, so it stays pipeable (`coop fork ls | grep`), exactly like the --json form
// and every other listing. Warnings and problems keep ui's stderr, where exceptions belong.
func listing(format string, a ...any) {
	fmt.Fprintf(os.Stdout, format+"\n", a...)
}

// forkProblem reports why ONE fork's state could not be established, nested under the listing it
// belongs to: the headline sits at the forks' own indent and its cause six spaces further in, the
// same relationship a top-level block has.
func forkProblem(name, cause, action string) {
	ui.Note("")
	ui.Note("  %s", ui.Yellow("⚠ Could not check fork "+name))
	ui.Note("")
	ui.Note("        %s", cause)
	if action != "" {
		ui.Note("")
		ui.Note("    %s", action)
	}
}

// forkLsJSON prints the repo's workspaces (root first, then forks) as JSON, each with its path and
// per-port serve URLs — machine-readable discovery for host tooling (screenshots, config
// generation) so it never reproduces coop's host-port hash. Each URL is keyed on the WORKSPACE
// path, so a fork's URLs are its own — matching what that fork's box publishes.
func (c *Control) forkLsJSON(repo string) (int, error) {
	payload, err := c.ForkStatuses(repo, true)
	if err != nil {
		return -1, err
	}
	b, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return 1, err
	}
	fmt.Println(string(b))
	return 0, nil
}

// ForkStatuses is the coop fork ls --json document: the root workspace, then each fork with its
// status, and the problems reading them. services adds each workspace's Compose service URLs,
// which asks the container runtime, so coop status, which reads often, leaves them out.
func (c *Control) ForkStatuses(repo string, services bool) (map[string]any, error) {
	p, err := project.Load(repo)
	if err != nil {
		return nil, err
	}
	// Sidecar URLs need the runtime for `docker compose config`; detect it best-effort (fork ls is
	// otherwise pure-local, so no runtime → serve URLs still list, service URLs just don't).
	if services {
		_ = c.ensureRuntime()
	}
	serveURLs := func(ws string) map[string]string {
		if len(p.Serve.Ports) == 0 {
			return nil
		}
		m := make(map[string]string, len(p.Serve.Ports))
		for _, port := range p.Serve.Ports {
			m[strconv.Itoa(port)] = fmt.Sprintf("http://localhost:%d", project.HostPort(ws, port))
		}
		return m
	}
	// Sidecar URLs need the compose config; skip the docker call for workspaces without a compose
	// file, and stay best-effort (no docker / parse error → omitted, never an error).
	svcURLs := func(ws string) map[string]string {
		cf := box.ComposeFileAt(ws, p.ComposeRel())
		if cf == "" || !services {
			return nil
		}
		m := map[string]string{}
		for _, sp := range box.ServicePorts(c.rt, ws, cf, append(box.ConfigExposureRoots(c.cfg), repo)...) {
			m[fmt.Sprintf("%s:%d", sp.Service, sp.ContainerPort)] = fmt.Sprintf("%s://localhost:%d", sp.Scheme, sp.HostPort)
		}
		if len(m) == 0 {
			return nil
		}
		return m
	}
	type forkJSONStatus struct {
		State               string           `json:"state"`
		Tasks               tasks.TaskCounts `json:"tasks"`
		ActiveSandboxes     int              `json:"active_sandboxes"`
		ParkedSandboxes     int              `json:"parked_sandboxes"`
		CleanupSandboxes    int              `json:"cleanup_sandboxes"`
		UnverifiedSandboxes int              `json:"unverified_sandboxes"`
		DetachedRunning     bool             `json:"detached_running"`
		DetachedSystem      string           `json:"detached_system,omitempty"` // set only for a loop another OS started
		WorkspaceReserved   bool             `json:"workspace_reserved"`
		Candidate           bool             `json:"candidate"`
		Landing             bool             `json:"landing"`
		CleanupPending      bool             `json:"cleanup_pending"`
		Isolated            bool             `json:"isolated"`
		Problems            []string         `json:"problems,omitempty"`
		LoopError           string           `json:"loop_error,omitempty"`
		LaunchWait          []string         `json:"launch_wait,omitempty"` // what a "launch-wait" fork's box waits for
		Drift               string           `json:"drift,omitempty"`       // what moved a "changed" or "conflict" fork off its review
		DriftLine           string           `json:"drift_line,omitempty"`  // the listing's line for it, with the next step
		// Offered only when the desktop can plan more work in this exact checkout.
		TaskGeneration forkspace.Generation `json:"task_generation,omitempty"`
		// The facts the text listing prints, as values, so a tool never parses the listing.
		Agent       string         `json:"agent,omitempty"` // the saved target, agent[:model][@account]
		Branch      string         `json:"branch,omitempty"`
		Insertions  int            `json:"insertions"`
		Deletions   int            `json:"deletions"`
		Uncommitted bool           `json:"uncommitted"`
		UpdatedAt   *time.Time     `json:"updated_at,omitempty"`
		Phases      forkJSONPhases `json:"phases"`
		StartError  string         `json:"start_error,omitempty"`
		LastLoop    string         `json:"last_loop,omitempty"`
		Cost        float64        `json:"reported_cost_usd,omitempty"`
		// LastChecks is the last run of the project's checks on the fork, by a review or a merge.
		LastChecks *lastChecks      `json:"last_checks,omitempty"`
		Request    *forkJSONRequest `json:"requested_changes,omitempty"`
	}
	type workspace struct {
		Name     string                       `json:"name"`
		Path     string                       `json:"path"`
		Serve    map[string]string            `json:"serve,omitempty"`
		Services map[string]string            `json:"services,omitempty"`
		Uses     map[string]map[string]string `json:"uses,omitempty"`
		Status   *forkJSONStatus              `json:"status,omitempty"`
		// DevServer is whether this workspace's own project file sets serve.command: a fork starts
		// its dev server from its own file, which may differ from the project's. Always written:
		// a reader tells "sets none" from a coop that does not say.
		DevServer bool `json:"dev_server"`
	}
	// A fork's file that cannot be read sets no command, as a start from it would find.
	devServer := func(ws string) bool {
		own, err := project.Load(ws)
		return err == nil && own.Serve.Command != ""
	}
	var problems []string
	// A fork resolves its dependencies as the main checkout does, so every workspace has the same.
	var uses map[string]map[string]string
	if services && len(p.Uses) > 0 {
		var err error
		if uses, err = usesValues(repo, p); err != nil {
			problems = append(problems, "uses: "+err.Error())
		}
	}
	projectSnapshot := tasks.ReadProjectSnapshot(repo, nil)
	nameSet := map[string]bool{}
	lifecycleNames, err := forkspace.LifecycleNames(repo)
	if err != nil {
		return nil, err
	}
	for _, name := range lifecycleNames {
		nameSet[name] = true
	}
	for _, fork := range projectSnapshot.Forks {
		nameSet[fork.Name] = true
	}
	names := make([]string, 0, len(nameSet))
	for name := range nameSet {
		names = append(names, name)
	}
	sort.Strings(names)
	// One runtime call per workspace with a compose file, side by side: the root's, then each fork's.
	serviceURLs := make([]map[string]string, 1+len(names))
	readSideBySide(len(serviceURLs), func(i int) {
		if i == 0 {
			serviceURLs[0] = svcURLs(repo)
		} else {
			serviceURLs[i] = svcURLs(forkspace.Workspace(repo, names[i-1]))
		}
	})
	out := []workspace{{Name: "root", Path: repo, Serve: serveURLs(repo), Services: serviceURLs[0], Uses: uses, DevServer: p.Serve.Command != ""}}
	for i, s := range c.gatherForkStatuses(repo, names, projectSnapshot) {
		n := names[i]
		ws := forkspace.Workspace(repo, n)
		status := &forkJSONStatus{
			State: s.stateCell(), Tasks: s.Counts, ActiveSandboxes: s.Active,
			ParkedSandboxes: s.Parked, CleanupSandboxes: s.CleanupSandboxes,
			UnverifiedSandboxes: s.UnverifiedSandboxes,
			DetachedRunning:     s.Running, DetachedSystem: s.Elsewhere,
			WorkspaceReserved: s.Reserved, Candidate: s.Ready,
			Landing: s.Landing, CleanupPending: s.Cleanup, Isolated: s.Isolated, Problems: s.Problems,
			Branch: s.Branch, Insertions: s.Ins, Deletions: s.Del, Uncommitted: s.Dirty,
			Phases:     forkJSONPhases{InProgress: s.Doing, Reviewing: s.Reviewing, Ready: s.ReadyTasks, Blocked: s.Blocked},
			StartError: s.StartError, Cost: s.Cost,
		}
		if status.State == "idle" || status.State == "failed" {
			status.TaskGeneration = s.TaskGeneration
		}
		if s.Agent != "?" {
			status.Agent = s.Agent
		}
		if !s.UpdatedAt.IsZero() {
			at := s.UpdatedAt.UTC()
			status.UpdatedAt = &at
		}
		if s.stateCell() == "idle" {
			status.LastLoop = s.LoopEnd
		}
		if s.stateCell() == "failed" {
			status.LoopError = s.LoopError
		}
		if s.stateCell() == "launch-wait" {
			status.LaunchWait = s.LaunchWait
		}
		if s.stateCell() == "changed" || s.stateCell() == "conflict" {
			status.Drift, status.DriftLine = driftNames[s.Drift], s.driftLine()
		}
		if state := s.requestState(); state != "" {
			status.Request = &forkJSONRequest{State: state, AskedAt: s.Request.AskedAt, AnsweredAt: s.Request.AnsweredAt, Tasks: s.Request.Tasks}
		}
		if last, err := readLastChecks(repo, n); err != nil {
			status.Problems = append(status.Problems, err.Error())
		} else {
			status.LastChecks = last
		}
		out = append(out, workspace{Name: n, Path: ws, Serve: serveURLs(ws), Services: serviceURLs[i+1], Uses: uses, Status: status, DevServer: devServer(ws)})
		for _, problem := range status.Problems {
			problems = append(problems, "fork "+n+": "+problem)
		}
	}
	problems = append(problems, projectSnapshot.Problems...)
	payload := map[string]any{"workspaces": out}
	if len(problems) > 0 {
		payload["problems"] = problems
	}
	return payload, nil
}

// forkJSONRequest is a person's latest request for changes (coop fork rework): state is "working",
// "answered", "not_answered" or "waiting" (forkStatus.requestState).
type forkJSONRequest struct {
	State      string     `json:"state"`
	AskedAt    time.Time  `json:"asked_at"`
	AnsweredAt *time.Time `json:"answered_at,omitempty"`
	Tasks      []string   `json:"tasks"`
}

// forkJSONPhases counts a fork's tasks by the phase its own records give each one. The status's
// tasks counts fold reviewing and ready into done; these keep a passed review apart.
type forkJSONPhases struct {
	InProgress int `json:"in_progress"`
	Reviewing  int `json:"reviewing"`
	Ready      int `json:"ready"`
	Blocked    int `json:"blocked"`
}

// forkWorkTree reads the branch a fork is on, as gitBranch names it, and whether gitDirty finds
// uncommitted work there, in one Git call. It runs against an agent-controlled tree (post-work), so
// it uses the hardened helpers: a plain status would fire a planted core.fsmonitor.
func forkWorkTree(ws string) (branch string, dirty bool) {
	ctx, cancel := context.WithTimeout(context.Background(), forkspace.PayloadTimeLimit)
	defer cancel()
	if err := forkspace.VisitStatus(ctx, ws, func(entry string) error {
		if name, ok := strings.CutPrefix(entry, "# branch.head "); ok {
			branch = name
		} else if !strings.HasPrefix(entry, "# ") {
			dirty = true
		}
		return nil
	}, "--branch", "--no-ahead-behind"); err != nil {
		return gitBranch(ws), false // no status, as with a damaged index, still leaves the branch to name
	}
	if branch == "(detached)" {
		branch = "HEAD"
	}
	return branch, dirty
}

// forkUpdated is when a fork last did something, as the listing says it.
func forkUpdated(at time.Time) string {
	if at.IsZero() {
		return "—"
	}
	return ui.Ago(at)
}

// forkUpdatedAt is that time; base is the project's HEAD.
func forkUpdatedAt(repo, base, ws string) time.Time {
	// Show the fork's OWN latest activity. A fresh fork has no commit, so `git log -1` would report
	// the base commit it inherited from the clone — misreading a seconds-old fork as hours/days stale
	// (and a truly idle fork as fresh). So its own commits count only beyond the base, and so does the
	// clone's own age. A chat or a loop that commits nothing is activity too: the agent note is
	// rewritten when a launch starts and when an interactive session ends (NoteForkStart), and a loop
	// writes its log. The latest of these reads as ui.Ago: git's own "%cr" would say "0 seconds ago"
	// where the clone's age says "just now".
	var latest time.Time
	later := func(at time.Time) {
		if at.After(latest) {
			latest = at
		}
	}
	if base != "" {
		if n := forkspace.GitOut(ws, "rev-list", "--count", base+"..HEAD"); n != "" && n != "0" {
			if at, err := strconv.ParseInt(forkspace.GitOut(ws, "log", "-1", "--format=%ct"), 10, 64); err == nil {
				later(time.Unix(at, 0))
			}
		}
	}
	if fi, err := os.Stat(ws); err == nil {
		later(fi.ModTime())
	}
	// The note sits where the agent can write, so it is read through the same no-follow root as
	// every fork note; its time is only shown.
	if meta, err := tasks.OpenTaskMetadataRoot(filepath.Join(ws, ".coop")); err == nil {
		if fi, err := meta.Lstat(filepath.Base(forkAgentFile(ws))); err == nil && fi.Mode().IsRegular() {
			later(fi.ModTime())
		}
		_ = meta.Close()
	}
	if fi, err := os.Lstat(forkspace.LogPath(repo, filepath.Base(ws))); err == nil {
		later(fi.ModTime())
	}
	return latest
}

// usesValues is each approved uses: dependency's variables, as a box gets them.
func usesValues(repo string, p *project.Project) (map[string]map[string]string, error) {
	review, err := box.ReviewUses(context.Background(), repo, p)
	if err != nil {
		return nil, err
	}
	if review.Pending() {
		return nil, errors.New("not approved; run coop approve")
	}
	values := map[string]map[string]string{}
	for _, use := range review.Uses {
		if !use.Missing() {
			values[use.Name] = use.Env
		}
	}
	return values, nil
}
