//go:build providere2e

package cli

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	hostruntime "runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/wait"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/taskchannel"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
)

type processTrace struct {
	Version     int                   `json:"version"`
	Sequence    int                   `json:"sequence"`
	Source      string                `json:"source"`
	Event       string                `json:"event"`
	PID         int                   `json:"pid"`
	Argv        []string              `json:"argv"`
	Cwd         string                `json:"cwd"`
	Run         *processRun           `json:"run"`
	Environment []processEnv          `json:"environment"`
	ExitCode    *int                  `json:"exit_code"`
	Signal      string                `json:"signal"`
	Consult     *processConsultTrace  `json:"consult"`
	Delegate    *processDelegateTrace `json:"delegate"`
}

type processConsultTrace struct {
	Step        int    `json:"step"`
	Provider    string `json:"provider"`
	Delivery    string `json:"delivery"`
	Result      string `json:"result"`
	Model       string `json:"model"`
	Effort      string `json:"effort"`
	SessionHash string `json:"session_hash"`
	PromptHash  string `json:"prompt_hash"`
}

type processDelegateTrace struct {
	Step       int    `json:"step"`
	Provider   string `json:"provider"`
	Result     string `json:"result"`
	Model      string `json:"model"`
	Effort     string `json:"effort"`
	PromptHash string `json:"prompt_hash"`
}

type processRun struct {
	Image        string         `json:"image"`
	Workdir      string         `json:"workdir"`
	HostWorkdir  string         `json:"host_workdir"`
	Provider     string         `json:"provider"`
	ProviderArgv []string       `json:"provider_argv"`
	Mounts       []processMount `json:"mounts"`
	Environment  []processEnv   `json:"environment"`
	EnvFiles     []string       `json:"env_files"`
	Labels       []string       `json:"labels"`
	Network      string         `json:"network"`
	Init         bool           `json:"init"`
	Interactive  bool           `json:"interactive"`
	TTY          bool           `json:"tty"`
}

type processMount struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only"`
	Named    bool   `json:"named"`
	// MCPServers are the server names a generated MCP config carried at launch time; coop removes
	// those files when the run ends, so the fixture reads them while they exist.
	MCPServers []string `json:"mcp_servers"`
}

type processEnv struct {
	Name     string `json:"name"`
	Value    string `json:"value"`
	Redacted bool   `json:"redacted"`
}

// processLeaseAuthorityRoot is where a spawned coop resolves its task-authority registry: the
// durable state root under the fixture's own HOME, never a cache directory. In-process helpers that
// seed or inspect host records must point at exactly this path, or they write somewhere the child
// will never read.
func processLeaseAuthorityRoot(layout procharness.Layout) string {
	return filepath.Join(layout.Home, ".local", "state", "coop", "task-leases", tasks.LeaseAuthorityVersion)
}

type processLeaseMetadata struct {
	Version       int       `json:"version"`
	RunID         string    `json:"run_id"`
	ControllerPID int       `json:"controller_pid"`
	Provider      string    `json:"provider"`
	Target        string    `json:"target"`
	AcquiredAt    time.Time `json:"acquired_at"`
	HeartbeatAt   time.Time `json:"heartbeat_at"`
}

func processLeaseRecordPaths(t *testing.T, layout procharness.Layout, taskID string) (string, string) {
	t.Helper()
	key, err := tasks.LeaseAuthorityKey(filepath.Join(layout.Repo, tasksRoot), taskID)
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(processLeaseAuthorityRoot(layout), key)
	return base + ".lock", base + ".json"
}

func assertProcessLeaseHeld(t *testing.T, layout procharness.Layout, taskID, provider, target string) {
	t.Helper()
	lockPath, metadataPath := processLeaseRecordPaths(t, layout, taskID)
	lock, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	locked := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if locked == nil {
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		_ = lock.Close()
		t.Fatal("loop task authority is not held by the controller")
	}
	if closeErr := lock.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if !errors.Is(locked, syscall.EWOULDBLOCK) && !errors.Is(locked, syscall.EAGAIN) {
		t.Fatalf("probe loop task authority: %v", locked)
	}
	data, err := os.ReadFile(metadataPath)
	if err != nil {
		t.Fatal(err)
	}
	var meta processLeaseMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Version != 1 || meta.RunID == "" || meta.ControllerPID <= 1 ||
		meta.Provider != provider || meta.Target != target ||
		meta.AcquiredAt.IsZero() || meta.HeartbeatAt.IsZero() {
		t.Fatalf("loop authority metadata = %+v, want %s on %s", meta, provider, target)
	}
}

func buildProcessBinary(t *testing.T, root, output, pkg string) {
	t.Helper()
	// The fakeruntime tag lets this coop run against the scripted runtime; a release build refuses it.
	if err := fixtureBinaries.Copy(t.Context(), root, output, pkg, "fakeruntime"); err != nil {
		t.Fatalf("build %s: %v", pkg, err)
	}
}

func installDockerRuntimeFixture(t *testing.T, fixtureBin string) string {
	t.Helper()
	runtimeBin := filepath.Join(filepath.Dir(fixtureBin), "docker")
	if err := os.Link(fixtureBin, runtimeBin); err != nil {
		t.Fatalf("install Docker runtime fixture: %v", err)
	}
	return runtimeBin
}

func initProcessRepo(t *testing.T, gitBin, repo string, env []string) {
	t.Helper()
	run := func(args ...string) {
		cmd := exec.Command(gitBin, args...)
		cmd.Dir, cmd.Env = repo, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	run("init", "-q")
	run("config", "user.name", "Coop Fixture")
	run("config", "user.email", "fixture@invalid")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".agent/presets/\n.agent/runs/\n.agent/tasks/\n.delegate-ignored\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md", ".gitignore")
	run("commit", "-q", "-m", "fixture root")
}

func controlledPath(paths ...string) string {
	seen := map[string]bool{}
	var out []string
	for _, path := range append(paths, "/usr/bin", "/bin") {
		if path != "" && !seen[path] {
			seen[path] = true
			out = append(out, path)
		}
	}
	return strings.Join(out, string(os.PathListSeparator))
}

func readProcessTrace(t *testing.T, path string) []*processTrace {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var trace []*processTrace
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 128<<10)
	for scanner.Scan() {
		var event processTrace
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatalf("decode process trace: %v\n%s", err, scanner.Bytes())
		}
		trace = append(trace, &event)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return trace
}

// One box run's whole trace: four runtime invocations (image probe, daemon probe, the daemon named
// again at the box's start, run), the parsed run contract, provider start and exit, and the
// runtime's exit. A command that reaps orphaned boxes on its way in (loop, fork, build) adds exactly
// two runtime `ps` listings (boxes, then a dead run's own project services), one `volume` listing
// (dead runs' task channels) and one `network` listing. A box that serves task tools — a loop WORK box, or an agent session in a project with a
// task queue — adds its task channel on top (box/taskchannel.go): the run-private volume is
// created, coop's helper container is started on it, the host checks the volume's backing exposure
// before launch, and the volume is removed after the box — four more runtime invocations.
type traceShape int

const (
	noOrphanBoxSweep  traceShape = iota // a direct provider run: only the two listings of a launch sweep on its way in
	sweepsOrphanBoxes                   // this command reaps orphaned boxes and networks before it starts
	loopWorkBox                         // sweeps, then carries the task channel around the box run
	sessionTaskBox                      // a direct provider run that carries the task channel around its box
)

const (
	baseTraceEvents        = 8
	directTraceEvents      = baseTraceEvents + 1 // two launch listings, one fewer probe on the pinned daemon
	sweptTraceEvents       = baseTraceEvents + 4
	loopWorkTraceEvents    = sweptTraceEvents + 2 // private worker pins the daemon before starting
	sessionTaskTraceEvents = directTraceEvents + 3
)

func (s traceShape) events() int {
	switch s {
	case sweepsOrphanBoxes:
		return sweptTraceEvents
	case loopWorkBox:
		return loopWorkTraceEvents
	case sessionTaskBox:
		return sessionTaskTraceEvents
	}
	return directTraceEvents
}

// sweeps reports whether this shape's command reaps orphaned boxes on its way in.
func (s traceShape) sweeps() bool { return s == sweepsOrphanBoxes || s == loopWorkBox }

// servesTasks reports whether this shape's box carries the task channel.
func (s traceShape) servesTasks() bool { return s == loopWorkBox || s == sessionTaskBox }

func assertSequentialTrace(t *testing.T, trace []*processTrace, want int) {
	t.Helper()
	if len(trace) != want {
		var sequence []string
		for _, event := range trace {
			name := event.Source + "/" + event.Event
			if event.Source == "runtime" && event.Event == "invoke" && len(event.Argv) > 0 {
				name += "/" + event.Argv[0]
			}
			sequence = append(sequence, name)
		}
		t.Fatalf("process trace has %d events, want %d: %v", len(trace), want, sequence)
	}
	for i, event := range trace {
		if event.Version != 1 || event.Sequence != i+1 {
			t.Fatalf("trace event %d has version/sequence %d/%d", i, event.Version, event.Sequence)
		}
		if event.Event == "error" {
			t.Fatalf("trace contains runtime error event: %#v", event)
		}
	}
}

func assertDirectRuntimeInvocations(t *testing.T, trace []*processTrace, shape traceShape, provider string) {
	t.Helper()
	var got [][]string
	for _, event := range trace {
		if event.Source == "runtime" && event.Event == "invoke" {
			got = append(got, event.Argv)
		}
	}
	wantPrefix := [][]string{{"image", "inspect", "fixture-image"}}
	if shape.sweeps() {
		// The orphan sweep, before the box work begins: label-filtered container listings for boxes and
		// for a dead run's own project services, the task-channel volumes dead runs left, then one for
		// the compose networks a dead session leaves holding a subnet.
		wantPrefix = append(wantPrefix, []string{"ps", "<validated>"}, []string{"ps", "<validated>"}, []string{"volume", "<validated>"}, []string{"network", "<validated>"})
	}
	if !shape.sweeps() {
		// A direct launch removes what a killed session left: containers for boxes, and for services.
		wantPrefix = append(wantPrefix, []string{"ps", "<validated>"}, []string{"ps", "<validated>"})
	}
	// The daemon probe also names the daemon, which the run records for the daily temp sweep.
	wantPrefix = append(wantPrefix, []string{"info", "--format", "{{.ID}}"})
	wantSuffix := [][]string{}
	if shape.servesTasks() {
		// The task channel brackets the box: its volume and helper come up first (the box must
		// find the socket listening), and the volume goes once the box is gone.
		// Coop owns this volume. Only external mounts need an extra inspection.
		wantPrefix = append(wantPrefix, []string{"volume", "<validated>"}, []string{"run", "<task-channel>"})
		wantSuffix = [][]string{{"volume", "<validated>"}}
	}
	// Named again just before the box starts: the CLI starts it on whichever daemon the current
	// Docker context selects by then.
	if shape == sweepsOrphanBoxes {
		wantPrefix = append(wantPrefix, []string{"info", "--format", "{{.ID}} {{.NCPU}} {{.MemTotal}}"})
	}
	run := len(wantPrefix)
	if len(got) != run+1+len(wantSuffix) || !reflect.DeepEqual(got[:run], wantPrefix) || len(got[run]) == 0 || got[run][0] != "run" ||
		!reflect.DeepEqual(got[run+1:], wantSuffix) {
		t.Fatalf("runtime invocations = %q, want %q then run then %q", got, wantPrefix, wantSuffix)
	}
}

// boxLabelsWithoutDynamicAuthorities drops the two runtime-generated authority labels after
// proving every box carries exactly one non-empty value for each. Their values are deliberately
// unpredictable, but their absence would make either orphan cleanup or project activity incomplete.
func boxLabelsWithoutDynamicAuthorities(t *testing.T, labels []string, provider string) []string {
	t.Helper()
	var kept []string
	counts := map[string]int{box.LabelHost: 0, box.LabelExecution: 0}
	for _, label := range labels {
		dynamic := false
		for key := range counts {
			prefix := key + "="
			if strings.HasPrefix(label, prefix) {
				if strings.TrimPrefix(label, prefix) == "" {
					t.Fatalf("box labels %q carry an empty %s", labels, key)
				}
				counts[key]++
				dynamic = true
				break
			}
		}
		if dynamic {
			continue
		}
		kept = append(kept, label)
	}
	for key, count := range counts {
		if count != 1 {
			t.Fatalf("box labels %q carry %d %s labels, want exactly one", labels, count, key)
		}
	}
	return kept
}

func oneProcessEvent(t *testing.T, trace []*processTrace, source, event string) *processTrace {
	t.Helper()
	var matches []*processTrace
	for _, record := range trace {
		if record.Source == source && record.Event == event {
			matches = append(matches, record)
		}
	}
	if len(matches) != 1 {
		t.Fatalf("trace has %d %s/%s events, want one", len(matches), source, event)
	}
	return matches[0]
}

func processNativeHome(t *testing.T, layout procharness.Layout, provider, account, repo string) string {
	t.Helper()
	home, err := box.NativeHomePath(&config.Config{ConfigDir: layout.Config}, provider, account, repo, false)
	if err != nil {
		t.Fatal(err)
	}
	return processTracePath(layout.Root, filepath.Join(home, processPersistentDir(provider)))
}

func processPersistentDir(provider string) string {
	a, _ := agents.Get(provider)
	if state, ok := a.(agents.ConversationSettings); ok {
		dir, _, _ := state.ConversationStorage()
		return dir
	}
	if editable, ok := a.(agents.EditableSettings); ok {
		return editable.SettingsHistoryDir()
	}
	return ""
}

func processProfileTarget(provider string) string {
	if provider == "antigravity" {
		return "<container>/home/node/.gemini/.coop-history"
	}
	return filepath.Join("<container>/home/node", agents.HomeDir(provider), processPersistentDir(provider))
}

func localProcessCheckout(t *testing.T, layout procharness.Layout, run *processRun) string {
	t.Helper()
	prefix := fmt.Sprintf("<root>/home/.local/state/coop/forks/%x/local-workers/", sha256.Sum256([]byte(layout.Repo)))
	rel, ok := strings.CutPrefix(run.HostWorkdir, prefix)
	parts := strings.Split(rel, "/")
	if run.Workdir != processTracePath(layout.Root, layout.Repo) || !ok || len(parts) != 3 || len(parts[0]) != 32 || len(parts[1]) != 32 || len(parts[2]) != 17 || !strings.HasPrefix(parts[2], "checkout-") || strings.Trim(parts[0]+parts[1]+strings.TrimPrefix(parts[2], "checkout-"), "0123456789abcdef") != "" {
		t.Fatalf("invalid local worker mount %s at %s", run.HostWorkdir, run.Workdir)
	}
	return filepath.Join(layout.Root, strings.TrimPrefix(run.HostWorkdir, "<root>/"))
}
func localSessionCheckout(t *testing.T, layout procharness.Layout, run *processRun) string {
	t.Helper()
	prefix := fmt.Sprintf("<root>/home/.local/state/coop/forks/%x/local-sessions/", sha256.Sum256([]byte(layout.Repo)))
	rel, ok := strings.CutPrefix(run.HostWorkdir, prefix)
	key, suffix, cut := strings.Cut(rel, "/checkout-")
	if run.Workdir != processTracePath(layout.Root, layout.Repo) || !ok || !cut || len(key) != 32 || len(suffix) != 8 || strings.Trim(key+suffix, "0123456789abcdef") != "" {
		t.Fatalf("invalid local session mount %s at %s", run.HostWorkdir, run.Workdir)
	}
	return filepath.Join(layout.Root, strings.TrimPrefix(run.HostWorkdir, "<root>/"))
}

func assertSessionProcessMounts(t *testing.T, layout procharness.Layout, provider, account string, run *processRun) {
	t.Helper()
	localSessionCheckout(t, layout, run)
	assertProcessMountSources(t, layout, layout.Repo, run.HostWorkdir, run.Workdir, provider, account, run.Mounts)
}

func assertWorkerProcessMounts(t *testing.T, layout procharness.Layout, provider, account string, run *processRun) {
	t.Helper()
	localProcessCheckout(t, layout, run)
	assertProcessMountSources(t, layout, layout.Repo, run.HostWorkdir, run.Workdir, provider, account, run.Mounts)
}
func assertProcessMounts(t *testing.T, layout procharness.Layout, provider, account string, mounts []processMount) {
	assertProcessMountsAtTarget(t, layout, layout.Repo, processTracePath(layout.Root, layout.Repo), provider, account, mounts)
}

func assertProcessMountsAtTarget(t *testing.T, layout procharness.Layout, repo, repoTarget, provider, account string, mounts []processMount) {
	t.Helper()
	assertProcessMountSources(t, layout, repo, processTracePath(layout.Root, repo), repoTarget, provider, account, mounts)
}
func assertProcessMountSources(t *testing.T, layout procharness.Layout, repo, repoSource, repoTarget, provider, account string, mounts []processMount) {
	t.Helper()
	profileSource := processNativeHome(t, layout, provider, account, repo)
	profileTarget := processProfileTarget(provider)
	foundProfile, foundRepo := false, false
	for _, mount := range mounts {
		if mount.Named {
			// The run-private task channel (box/taskchannel.go) is the one named volume a box
			// mounts READ-ONLY: coop's helper made the socket, the box only connects to it.
			if strings.HasPrefix(mount.Source, "coop-tasks-") {
				if mount.Target != "<container>"+taskchannel.BoxSocketDir || !mount.ReadOnly {
					t.Errorf("task channel volume must be %s, read-only: %#v", taskchannel.BoxSocketDir, mount)
				}
				continue
			}
			if mount.Source != processCacheVolume("coop-cache-<project>") {
				t.Errorf("unknown named mount %#v", mount)
			}
			if mount.ReadOnly {
				t.Errorf("named volume must be writable: %#v", mount)
			}
			continue
		}
		if !recordedFixturePath(mount.Source) {
			t.Errorf("recorded mount escaped fixture root: %#v", mount)
		}
		if mount.Source == repoSource && mount.Target == repoTarget && !mount.ReadOnly {
			foundRepo = true
			continue
		}
		if mount.Source == profileSource && mount.Target == profileTarget && !mount.ReadOnly {
			foundProfile = true
			continue
		}
		if mount.Target == profileTarget && !mount.ReadOnly {
			t.Errorf("unexpected account mounted for %s: %#v", provider, mount)
			continue
		}
		if recordedHistorySidecar(mount, provider, profileSource, profileTarget) ||
			recordedWorkerMount(mount, repoTarget) || recordedClientInputs(mount, provider) {
			continue
		}
		if strings.ToLower(strings.TrimPrefix(mount.Target, repoTarget+"/")) == ".git/hooks" &&
			!mount.ReadOnly && recordedGeneratedMountPath(mount.Source) && strings.HasPrefix(filepath.Base(mount.Source), "coop-git-hooks-") {
			continue
		}
		// The checkout's private Git settings folder (box/gitsettings.go), in co:op's own state.
		if mount.Target == "<container>"+box.GitSettingsPath && !mount.ReadOnly && strings.HasPrefix(mount.Source, "<root>/home/.local/state/coop/git-settings/") {
			continue
		}
		if !mount.ReadOnly {
			t.Errorf("unexpected writable mount %#v", mount)
		} else if !recordedGeneratedMountPath(mount.Source) {
			t.Errorf("read-only mount did not come from generated fixture state: %#v", mount)
		}
	}
	if !foundRepo {
		t.Fatalf("writable repo mount %s:%s missing from %#v", repoSource, repoTarget, mounts)
	}
	if !foundProfile {
		t.Fatalf("profile mount %s:%s missing from %#v", profileSource, profileTarget, mounts)
	}
}

func processCacheVolume(name string) string {
	if hostruntime.GOOS != "linux" || os.Getuid() == 0 || (os.Getuid() == 1000 && os.Getgid() == 1000) {
		return name
	}
	return fmt.Sprintf("%s-%d-%d", name, os.Getuid(), os.Getgid())
}

// The runtime fixture checks all three outputs against one task and the
// same run's read-only view. Also constrain each recorded destination.
func recordedWorkerMount(m processMount, repo string) bool {
	if m.Target == "<container>/coop/task-outputs" {
		return !m.Named && !m.ReadOnly && recordedGeneratedMountPath(m.Source) && strings.HasPrefix(filepath.Base(m.Source), "coop-task-outputs-draft-")
	}
	rel, err := filepath.Rel(repo, m.Target)
	if err != nil || !filepath.IsLocal(rel) || rel == "." || m.Named {
		return false
	}
	dir := filepath.Dir(m.Source)
	if !recordedGeneratedMountPath(dir) {
		return false
	}
	leaf := filepath.Base(rel)
	if m.ReadOnly {
		return (leaf == "tasks" || leaf == "proposals") && filepath.Base(m.Source) == "tree" && strings.HasPrefix(filepath.Base(dir), "coop-readonly-")
	}
	parent := filepath.Dir(filepath.Dir(rel))
	return filepath.Base(parent) == tasks.StateInProgress && filepath.Base(filepath.Dir(parent)) == "tasks" &&
		(leaf == "tmp" || leaf == "artifacts" || leaf == "screenshots") && leaf == filepath.Base(m.Source) && strings.HasPrefix(filepath.Base(dir), "coop-task-outputs-draft-")
}

func TestProviderScriptedHistoryMountFollowsTheReviewedAccount(t *testing.T) {
	const source = "<root>/config/claude/native-homes/work/project/home"
	const target = "<container>/home/node/.claude"
	match := func(m processMount) bool {
		return recordedHistorySidecar(m, "claude", source+"/projects", target+"/projects")
	}
	good := processMount{Source: source + "/plans", Target: target + "/plans"}
	if !match(good) {
		t.Fatal("the account's plans directory was rejected")
	}
	for _, bad := range []processMount{
		{Source: strings.Replace(good.Source, "/work/", "/other/", 1), Target: good.Target},
		{Source: good.Source, Target: target + "/todos"},
		{Source: source + "/settings.json", Target: target + "/settings.json"},
		{Source: good.Source, Target: good.Target, ReadOnly: true},
		{Source: good.Source, Target: good.Target, Named: true},
	} {
		if match(bad) {
			t.Errorf("unexpected history mount %#v", bad)
		}
	}
}

func recordedHistorySidecar(m processMount, provider, source, target string) bool {
	if m.Named || m.ReadOnly {
		return false
	}
	a, _ := agents.Get(provider)
	sidecars, ok := a.(agents.HistorySidecars)
	leaf := filepath.Base(m.Target)
	return ok && slices.Contains(sidecars.HistorySidecars(), leaf) &&
		m.Target == filepath.Join(filepath.Dir(target), leaf) &&
		m.Source == filepath.Join(filepath.Dir(source), leaf)
}

func recordedClientInputs(m processMount, provider string) bool {
	adapter, ok := agents.Get(provider)
	if !ok || m.ReadOnly || !recordedGeneratedMountPath(m.Source) {
		return false
	}
	base := filepath.Base(m.Source)
	prefix := "<container>/home/node/" + agents.HomeDir(provider) + "/"
	if a, ok := adapter.(agents.ReviewedSettings); ok && filepath.Dir(a.SettingsFile()) != "." && m.Target == prefix+filepath.Dir(a.SettingsFile()) {
		return strings.HasPrefix(base, "coop-settings-"+provider+"-draft-")
	}
	if _, ok := adapter.(agents.ConversationSettings); ok && m.Target+"/" == prefix {
		return strings.HasPrefix(base, "coop-settings-"+provider+"-draft-")
	}
	if _, ok := adapter.(agents.EditableSettings); ok && m.Target+"/" == prefix {
		return strings.HasPrefix(base, "coop-settings-"+provider+"-draft-")
	}
	if snapshotter, ok := adapter.(agents.ShellSnapshotter); ok && m.Target == prefix+snapshotter.ShellSnapshotDir() {
		return strings.HasPrefix(base, "coop-shell-"+provider+"-")
	}
	if catalog, ok := adapter.(agents.ModelCacheProvider); ok && strings.HasPrefix(base, "coop-mcp-") {
		names, _ := catalog.ModelCacheFiles()
		for _, leaf := range names {
			if m.Target == prefix+leaf {
				return true
			}
		}
	}
	if inputs, ok := adapter.(agents.PersonalInputs); ok {
		for _, dir := range inputs.PersonalInputDirs() {
			if m.Target == prefix+dir {
				return strings.HasPrefix(base, "coop-"+dir+"-"+provider+"-draft-")
			}
		}
	}
	if m.Target == prefix+"skills" {
		return adapter.SkillsCapable() && strings.HasPrefix(base, "coop-skills-"+provider+"-")
	}
	return m.Target == "<container>/home/node/"+adapter.NativeSubagents().HomeDir && strings.HasPrefix(base, "coop-roles-"+provider+"-")
}

func recordedGeneratedMountPath(path string) bool {
	if strings.HasPrefix(path, "<root>/tmp/coop-") {
		return true
	}
	rel := strings.TrimPrefix(path, "<root>/xdg/state/coop/runfiles/")
	if rel == path {
		return false
	}
	parts := strings.Split(rel, "/")
	return len(parts) == 2 && strings.HasPrefix(parts[0], "coop-run-") && strings.HasPrefix(parts[1], "coop-")
}

func recordedFixturePath(path string) bool {
	return path == "<root>" || strings.HasPrefix(path, "<root>/")
}

func processTracePath(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return "<outside-root>"
	}
	if rel == "." {
		return "<root>"
	}
	return "<root>/" + filepath.ToSlash(rel)
}

func processTraceArgv(args []string) []string {
	out := make([]string, len(args))
	for i, arg := range args {
		if i == 0 || processSafeFlag(arg) {
			out[i] = arg
			continue
		}
		digest := sha256.Sum256([]byte(arg))
		out[i] = fmt.Sprintf("<sha256:%x>", digest[:8])
	}
	return out
}

func processSafeFlag(value string) bool {
	if len(value) < 2 || len(value) > 64 || value[0] != '-' {
		return false
	}
	for _, r := range value[1:] {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

func awaitProcessGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(wait.Deadline) // a fixture guard, not the behavior under test
	for procharness.ProcessAlive(pid) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if procharness.ProcessAlive(pid) {
		t.Errorf("scripted process %d survived successful cleanup", pid)
	}
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func readProcessFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		return "<unreadable: " + err.Error() + ">"
	}
	return string(data)
}
