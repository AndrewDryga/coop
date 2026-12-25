package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	hostruntime "runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/consult"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/taskchannel"
	"github.com/AndrewDryga/coop/internal/testutil/procharness"
)

const (
	traceVersion           = 1
	maxConsultCalls        = 4
	maxConsultSteps        = 16
	consultOverflowBytes   = (1 << 20) + 1
	largeConsultReplyBytes = 270000
	consultCursorFileName  = "consult-cursor.json"
	// hostSetupHoldFile, while it exists, blocks the host-side setup of every box run (see
	// holdHostSetup). teardownHoldFile blocks the removal of a box's task-channel volume, the
	// last runtime call of a stopping loop's teardown. The test that creates one owns removing it.
	hostSetupHoldFile  = "runtime-setup-hold"
	teardownHoldFile   = "runtime-teardown-hold"
	hostSetupHoldLimit = 60 * time.Second // as long as the tests wait for steps they run during the hold
)

type runtimeCommand struct {
	Kind    string
	Run     runCommand
	Filters map[string]string
	IDs     []string
	Columns []string // labels a one-call ps listing prints after each id
}

type runCommand struct {
	privateProject string
	Image          string            `json:"image"`
	Workdir        string            `json:"workdir"`
	HostWorkdir    string            `json:"host_workdir"`
	Provider       string            `json:"provider"`
	ProviderArgv   []string          `json:"provider_argv"`
	Mounts         []mount           `json:"mounts"`
	Environment    []envTrace        `json:"environment,omitempty"`
	Env            map[string]string `json:"-"`
	EnvFiles       []string          `json:"env_files,omitempty"`
	Labels         []string          `json:"labels,omitempty"`
	Tmpfs          []string          `json:"-"`
	Network        string            `json:"network,omitempty"`
	Init           bool              `json:"init,omitempty"`
	Interactive    bool              `json:"interactive,omitempty"`
	TTY            bool              `json:"tty,omitempty"`
}

type mount struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only"`
	Named    bool   `json:"named,omitempty"`
	// MCPServers are the server names a generated MCP config carries, read WHILE the launch is
	// happening — coop removes these generated files when the run ends, so a test that looked
	// afterwards would find nothing. Only server names, never a config's other contents, so this
	// cannot become a way for the trace to collect whatever a box was handed.
	MCPServers []string `json:"mcp_servers,omitempty"`
}

type envTrace struct {
	Name     string `json:"name"`
	Value    string `json:"value,omitempty"`
	Redacted bool   `json:"redacted,omitempty"`
}

type traceRecord struct {
	Version     int            `json:"version"`
	Sequence    int            `json:"sequence"`
	Source      string         `json:"source"`
	Event       string         `json:"event"`
	PID         int            `json:"pid"`
	ParentPID   int            `json:"parent_pid,omitempty"`
	Argv        []string       `json:"argv,omitempty"`
	Cwd         string         `json:"cwd,omitempty"`
	Run         *runCommand    `json:"run,omitempty"`
	Environment []envTrace     `json:"environment,omitempty"`
	ExitCode    *int           `json:"exit_code,omitempty"`
	Signal      string         `json:"signal,omitempty"`
	Consult     *consultTrace  `json:"consult,omitempty"`
	Delegate    *delegateTrace `json:"delegate,omitempty"`
}

type scenario struct {
	Version       int               `json:"version"`
	Provider      string            `json:"provider"`
	ProviderHomes []string          `json:"provider_homes,omitempty"`
	Marker        string            `json:"marker"`
	Output        *string           `json:"output,omitempty"`
	Behavior      string            `json:"behavior,omitempty"`
	ExitCode      int               `json:"exit_code"`
	NativeSession *nativeSession    `json:"native_session,omitempty"`
	Consult       *consultScenario  `json:"consult,omitempty"`
	Delegate      *delegateScenario `json:"delegate,omitempty"`
	Loop          *loopScenario     `json:"loop,omitempty"`
}

type nativeSession struct {
	Account string `json:"account"`
	CWD     string `json:"cwd"`
	ID      string `json:"id"`
}

func main() {
	root, image, trace, scenarioPath, err := fixtureConfig()
	if err != nil {
		fatalf("configuration: %v", err)
	}
	alias := filepath.Base(os.Args[0])
	if alias == "timeout" {
		if err := serveTimeout(root, trace, scenarioPath, os.Args[1:]); err != nil {
			exitFixtureAlias("timeout", err)
		}
		return
	} else if alias == "flock" {
		if err := serveFlock(root, trace, os.Args[1:]); err != nil {
			exitFixtureAlias("flock", err)
		}
		return
	} else if alias == "setsid" {
		if err := serveSetsid(root, trace, os.Args[1:]); err != nil {
			exitFixtureAlias("setsid", err)
		}
		return
	} else if provider, ok := executableProvider(alias); ok {
		if err := serveConsultPeer(root, trace, scenarioPath, provider, os.Args[1:]); err != nil {
			exitFixtureAlias("consult peer", err)
		}
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "provider" {
		if err := serveProvider(root, trace, scenarioPath, os.Args[2:]); err != nil {
			fatalf("provider: %v", err)
		}
		return
	}
	// A descendant of the provider that only writes to the stdout it inherited — the box process
	// the host's trust boundary is actually about.
	if len(os.Args) >= 2 && os.Args[1] == "inject" {
		if err := serveForgedLoopEvents(os.Args[2:]); err != nil {
			fatalf("inject: %v", err)
		}
		return
	}
	if err := serveRuntime(root, image, trace, scenarioPath, os.Args[1:]); err != nil {
		var status *fixtureExitError
		if errors.As(err, &status) {
			fmt.Fprintf(os.Stderr, "providerfixture: runtime: %v\n", err)
			os.Exit(status.Code)
		}
		_ = record(root, trace, traceRecord{Source: "runtime", Event: "error", PID: os.Getpid(), Argv: traceRuntimeArgv(root, image, os.Args[1:])})
		fatalf("runtime: %v", err)
	}
}

func fixtureConfig() (root, image, trace, scenarioPath string, err error) {
	root = os.Getenv("COOP_PROVIDER_FIXTURE_ROOT")
	if root == "" {
		return "", "", "", "", errors.New("COOP_PROVIDER_FIXTURE_ROOT is empty")
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", "", "", "", fmt.Errorf("resolve root: %w", err)
	}
	self, selfErr := os.Executable()
	if selfErr != nil {
		return "", "", "", "", selfErr
	}
	if _, err = procharness.CanonicalUnderRoot(root, self); err != nil {
		return "", "", "", "", fmt.Errorf("fixture executable: %w", err)
	}
	image = os.Getenv("COOP_PROVIDER_FIXTURE_IMAGE")
	if image == "" {
		return "", "", "", "", errors.New("COOP_PROVIDER_FIXTURE_IMAGE is empty")
	}
	trace, err = procharness.CanonicalUnderRoot(root, os.Getenv("COOP_PROVIDER_FIXTURE_TRACE"))
	if err != nil {
		return "", "", "", "", fmt.Errorf("trace: %w", err)
	}
	scenarioPath, err = procharness.CanonicalUnderRoot(root, os.Getenv("COOP_PROVIDER_FIXTURE_SCENARIO"))
	if err != nil {
		return "", "", "", "", fmt.Errorf("scenario: %w", err)
	}
	for label, path := range map[string]string{"trace": trace, "scenario": scenarioPath} {
		f, openErr := procharness.OpenRegularFile(root, path, os.O_RDONLY)
		if openErr != nil {
			return "", "", "", "", fmt.Errorf("%s: %w", label, openErr)
		}
		f.Close()
	}
	return root, image, trace, scenarioPath, nil
}

// The pinned Docker client selects immutable 64-hex IDs. Map back to
// fixture records before using the usual PID and start-token checks.
func fixtureDaemonID(id string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
}

func serveRuntime(root, image, trace, scenarioPath string, args []string) error {
	var exactID string
	boundList := false
	// Private workers pin the daemon for the life of the draft.
	// Accept only the disposable client and test socket.
	if len(args) >= 5 && args[0] == "--config" && args[2] == "--host" {
		client, err := procharness.CanonicalUnderRoot(root, args[1])
		endpoint, ok := strings.CutPrefix(args[3], "unix://")
		if err != nil || filepath.Dir(client) != filepath.Join(root, "xdg", "state", "coop", "runfiles") ||
			!strings.HasPrefix(filepath.Base(client), "coop-docker-client-") || !ok || filepath.Base(endpoint) != "docker.sock" ||
			!strings.HasPrefix(filepath.Base(filepath.Dir(endpoint)), "coop-sock-") ||
			(filepath.Dir(filepath.Dir(endpoint)) != "/tmp" && filepath.Dir(filepath.Dir(endpoint)) != "/private/tmp") {
			return errors.New("runtime binding rejected")
		}
		args = args[4:]
		switch {
		case slices.Equal(args, []string{"ps", "-q", "--no-trunc", "-a"}):
			args = []string{"ps", "-q", "-a"}
			boundList = true
		case len(args) >= 8 && slices.Equal(args[:6], []string{"container", "ls", "--all", "--no-trunc", "--format", "{{.ID}}"}):
			if len(args) == 8 && args[6] == "--filter" && strings.HasPrefix(args[7], "id=") {
				exactID = strings.TrimPrefix(args[7], "id=")
				if len(exactID) != 64 || strings.Trim(exactID, "0123456789abcdef") != "" {
					return errors.New("invalid immutable container id")
				}
				args = []string{"ps", "-q", "-a"}
			} else {
				args = append([]string{"ps", "-q", "-a"}, args[6:]...)
			}
			boundList = true
		case len(args) == 4 && slices.Equal(args[:3], []string{"container", "rm", "--force"}):
			ids, err := matchingRuntimeContainers(root, nil)
			if err != nil {
				return err
			}
			var match string
			for _, id := range ids {
				if fixtureDaemonID(id) == args[3] {
					match = id
				}
			}
			if match == "" {
				return errors.New("no such fixture container")
			}
			args = []string{"rm", "-f", match}
		}
	}
	var activeScenario scenario
	var err error
	if len(args) > 0 && args[0] == "run" {
		activeScenario, err = readScenario(root, scenarioPath)
		if err != nil {
			return errors.New("scenario rejected")
		}
	}
	expectedProvider := activeScenario.Provider
	if activeScenario.Loop != nil {
		expectedProvider = ""
	}
	parsed, err := parseRuntimeForProvider(root, image, args, expectedProvider, activeScenario.ProviderHomes...)
	if err != nil {
		return errors.New("runtime invocation rejected")
	}
	if parsed.Kind == "run" {
		if err := validateWrapperMountCardinality(parsed.Run, consult.ConsultWrapperPath, activeScenario.Consult != nil || (activeScenario.Delegate != nil && activeScenario.Delegate.Consult != nil)); err != nil {
			return errors.New("runtime invocation rejected")
		}
		if err := validateWrapperMountCardinality(parsed.Run, preset.DelegateWrapperPath, activeScenario.Delegate != nil); err != nil {
			return errors.New("runtime invocation rejected")
		}
		// Every box carries the gate slot helper, so any project's gate can opt in with one word.
		if err := validateWrapperMountCardinality(parsed.Run, box.GateSlotPath, true); err != nil {
			return errors.New("runtime invocation rejected")
		}
		if err := validateGitSettingsCardinality(parsed.Run); err != nil {
			return errors.New("runtime invocation rejected")
		}
		// On Docker the helper comes with the memory folder it points a gate's temp files at.
		if len(parsed.Run.Tmpfs) != 1 {
			return errors.New("runtime invocation rejected")
		}
	}
	if err := record(root, trace, traceRecord{Source: "runtime", Event: "invoke", PID: os.Getpid(), ParentPID: os.Getppid(), Argv: traceRuntimeArgv(root, image, args)}); err != nil {
		return err
	}
	switch parsed.Kind {
	case "version":
		fmt.Println("coop-provider-fixture 1")
		return nil
	case "info", "daemon-id":
		// The daemon probe opens every box run, so it is the harness's handle on HOST-side box
		// setup — the work a test holds to prove no provider clock is running during it. The run
		// names its daemon again just before the box starts, by when any hold is released.
		if err := holdHostSetup(root, trace); err != nil {
			return err
		}
		if parsed.Kind == "daemon-id" {
			fmt.Println("fixture-daemon")
		}
		return nil
	case "volume":
		if args[1] == "rm" {
			return holdWhilePresent(root, trace, teardownHoldFile, "teardown-hold")
		}
		return nil
	case "inspect", "network-ls", "volume-ls":
		return nil
	case "task-channel":
		return serveTaskChannelHelper()
	case "ps":
		ids, err := matchingRuntimeContainers(root, parsed.Filters)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if boundList {
				if full := fixtureDaemonID(id); exactID == "" || full == exactID {
					fmt.Println(full)
				}
				continue
			}
			if parsed.Columns == nil {
				fmt.Println(id)
				continue
			}
			record, err := readRuntimeContainer(root, id)
			if err != nil {
				return err
			}
			row := []string{id}
			for _, name := range parsed.Columns {
				row = append(row, record.Labels[name])
			}
			data, err := json.Marshal(row)
			if err != nil {
				return err
			}
			fmt.Println(string(data))
		}
		return nil
	case "remove", "kill":
		for _, id := range parsed.IDs {
			if err := removeRuntimeContainer(root, id); err != nil {
				return err
			}
		}
		return nil
	case "run":
		if activeScenario.Loop == nil && activeScenario.Provider != parsed.Run.Provider {
			return fmt.Errorf("scenario provider %q does not match runtime provider %q", activeScenario.Provider, parsed.Run.Provider)
		}
		parsed.Run.Environment = traceEnvironment(parsed.Run.Env)
		traceRun := traceRunCommand(root, parsed.Run)
		if err := record(root, trace, traceRecord{Source: "runtime", Event: "run", PID: os.Getpid(), Run: &traceRun}); err != nil {
			return err
		}
		if hasRuntimeLabel(parsed.Run.Labels, "coop.fork-owner") {
			containerID, err := registerRuntimeContainer(root, parsed.Run.Labels)
			if err != nil {
				return err
			}
			defer unregisterRuntimeContainer(root, containerID)
		}
		if activeScenario.Delegate != nil {
			exitCode, runErr := serveDelegateRuntime(root, image, trace, scenarioPath, parsed.Run, activeScenario)
			_ = record(root, trace, traceRecord{Source: "runtime", Event: "exit", PID: os.Getpid(), ExitCode: &exitCode})
			if runErr != nil {
				return &fixtureExitError{Code: exitCode, Err: runErr}
			}
			return nil
		}
		if activeScenario.Consult != nil {
			exitCode, runErr := serveConsultRuntime(root, image, trace, scenarioPath, parsed.Run, activeScenario)
			_ = record(root, trace, traceRecord{Source: "runtime", Event: "exit", PID: os.Getpid(), ExitCode: &exitCode})
			if runErr != nil {
				return &fixtureExitError{Code: exitCode, Err: runErr}
			}
			return nil
		}
		self, err := os.Executable()
		if err != nil {
			return err
		}
		childArgs := []string{"provider", parsed.Run.Provider, "--"}
		childArgs = append(childArgs, parsed.Run.ProviderArgv...)
		cmd := exec.Command(self, childArgs...)
		cmd.Dir = parsed.Run.HostWorkdir
		if activeScenario.NativeSession != nil {
			var launchHome string
			for _, m := range parsed.Run.Mounts {
				target := "/home/node/" + agents.HomeDir(parsed.Run.Provider)
				source := m.Source
				if parsed.Run.Provider == "antigravity" {
					if m.Target == target && !m.ReadOnly {
						launchHome = m.Source
					}
					target += "/.coop-history"
					source = filepath.Dir(m.Source)
				}
				if m.Target == target {
					project := parsed.Run.HostWorkdir
					if parsed.Run.privateProject != "" {
						project = parsed.Run.privateProject
					}
					expected, pathErr := box.NativeHomePath(&config.Config{ConfigDir: filepath.Join(root, "config")}, parsed.Run.Provider, activeScenario.NativeSession.Account, project, false)
					if pathErr != nil || source != expected || m.ReadOnly {
						return errors.New("native session account does not match its mounted home")
					}
					parsed.Run.Env["COOP_PROVIDER_FIXTURE_NATIVE_HOME"] = source
				}
			}
			if parsed.Run.Env["COOP_PROVIDER_FIXTURE_NATIVE_HOME"] == "" {
				return errors.New("native session has no mounted home")
			}
			if parsed.Run.Provider == "antigravity" {
				if launchHome == "" {
					return errors.New("missing private Antigravity home")
				}
				parsed.Run.Env["COOP_PROVIDER_FIXTURE_NATIVE_HOME"] = launchHome
			}
		}
		cmd.Env = providerEnvironment(root, image, trace, scenarioPath, parsed.Run.Env)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		err = cmd.Run()
		exitCode, signal := commandExit(err)
		_ = record(root, trace, traceRecord{Source: "runtime", Event: "exit", PID: os.Getpid(), ExitCode: &exitCode, Signal: signal})
		if err != nil {
			if exitCode < 1 || exitCode > 255 {
				exitCode = 1
			}
			return &fixtureExitError{Code: exitCode, Err: fmt.Errorf("provider %s: %w", parsed.Run.Provider, err)}
		}
		return nil
	default:
		return fmt.Errorf("unsupported parsed command %q", parsed.Kind)
	}
}

// holdHostSetup blocks the box run's host-side setup while the test holds it.
func holdHostSetup(root, trace string) error {
	return holdWhilePresent(root, trace, hostSetupHoldFile, "hold")
}

// holdWhilePresent blocks while the test holds the named file — a brake the test releases by
// removing it. It records event once so the test can wait for the brake to bite instead of
// sleeping blind, and gives up rather than wedging the suite when nobody releases.
func holdWhilePresent(root, trace, name, event string) error {
	path := filepath.Join(root, "state", name)
	held := false
	deadline := time.Now().Add(hostSetupHoldLimit)
	for {
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("runtime hold %q is not a regular file", path)
		}
		if !held {
			held = true
			if err := record(root, trace, traceRecord{Source: "runtime", Event: event, PID: os.Getpid()}); err != nil {
				return err
			}
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("runtime hold %q was never released", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// daemonIDProbe is a box launch's daemon probe, which also asks which daemon answered
// for the daily temp sweep. The final probe also asks for the size of the machine.
func daemonIDProbe(args []string) bool {
	return len(args) == 3 && args[0] == "info" && args[1] == "--format" && (args[2] == "{{.ID}}" || args[2] == "{{.ID}} {{.NCPU}} {{.MemTotal}}")
}

func parseRuntimeForProvider(root, image string, args []string, provider string, providerHomes ...string) (runtimeCommand, error) {
	if len(args) == 1 && args[0] == "--version" {
		return runtimeCommand{Kind: "version"}, nil
	}
	// A loop work iteration gives its box coop's task tools, which coop serves through a helper
	// container on a run-private volume (box/taskchannel.go). Both are coop's own resources, not
	// the agent's, so the fixture models them exactly as far as the launch depends on them: the
	// volume calls succeed, and the helper reports its socket ready and then waits.
	if len(args) == 5 && args[0] == "volume" && args[1] == "ls" && args[2] == "--quiet" && args[3] == "--filter" && strings.HasPrefix(args[4], "name=") && len(args[4]) > len("name=") {
		// This runtime fixture creates no persistent backing storage. Even its task-channel
		// create call is a simulated socket handshake, so no volume is exposed on the host.
		return runtimeCommand{Kind: "volume-ls"}, nil
	}
	// The orphan sweep lists coop's labeled volumes once, with their kind and owner labels, and
	// keeps the task-channel and SSH-channel ones (box.ReapOrphanChannels). The fixture keeps none
	// past its run, so it answers with none.
	if len(args) == 6 && args[0] == "volume" && args[1] == "ls" && args[2] == "--filter" &&
		args[3] == "label=coop" && args[4] == "--format" && args[5] == `[{{json .Name}},{{json (.Label "coop")}},{{json (.Label "coop.host")}}]` {
		return runtimeCommand{Kind: "volume-ls"}, nil
	}
	if len(args) > 1 && args[0] == "volume" {
		if (args[1] != "create" && args[1] != "rm") || len(args) < 3 {
			return runtimeCommand{}, fmt.Errorf("unsupported volume command %q", strings.Join(args, " "))
		}
		return runtimeCommand{Kind: "volume"}, nil
	}
	if isTaskChannelHelper(args) {
		return runtimeCommand{Kind: "task-channel"}, nil
	}
	if len(args) == 1 && args[0] == "info" {
		return runtimeCommand{Kind: "info"}, nil
	}
	if daemonIDProbe(args) {
		return runtimeCommand{Kind: "daemon-id"}, nil
	}
	if len(args) == 3 && args[0] == "image" && args[1] == "inspect" && args[2] == image {
		return runtimeCommand{Kind: "inspect"}, nil
	}
	// The orphan-NETWORK sweep lists compose networks by label before any box work (box.
	// ReapOrphanNetworks, and a session's project cleanup) in one call that prints each network's
	// id, name and labels (runtime.Networks). The fixture has no networks, so it answers with none —
	// which is also what proves the sweep asks once and then leaves the runtime alone.
	if len(args) > 0 && args[0] == "network" {
		if len(args) != 7 || args[1] != "ls" || args[2] != "--no-trunc" || args[3] != "--filter" ||
			!strings.HasPrefix(args[4], "label=") || args[5] != "--format" || !strings.HasPrefix(args[6], `[{{json .ID}},{{json .Name}}`) {
			return runtimeCommand{}, fmt.Errorf("unsupported network command %q", strings.Join(args, " "))
		}
		return runtimeCommand{Kind: "network-ls"}, nil
	}
	if len(args) > 0 && args[0] == "ps" {
		// The services sweep lists labels in one call (runtime.ContainerLabels); the fixture answers
		// that exact format and rejects any other.
		if len(args) == 7 && args[1] == "-a" && args[2] == "--no-trunc" && args[3] == "--filter" && args[5] == "--format" {
			filters, err := parsePS([]string{"-q", "--filter", args[4]}, true)
			columns, ok := containerLabelColumns(args[6])
			if err != nil || !ok {
				return runtimeCommand{}, fmt.Errorf("unsupported ps arguments %q", args[1:])
			}
			return runtimeCommand{Kind: "ps", Filters: filters, Columns: columns}, nil
		}
		filters, err := parsePS(args[1:], false)
		if err != nil {
			return runtimeCommand{}, err
		}
		return runtimeCommand{Kind: "ps", Filters: filters}, nil
	}
	if len(args) > 1 && (args[0] == "rm" || args[0] == "kill") {
		ids, err := parseRemoval(args)
		if err != nil {
			return runtimeCommand{}, err
		}
		kind := "remove"
		if args[0] == "kill" {
			kind = "kill"
		}
		return runtimeCommand{Kind: kind, IDs: ids}, nil
	}
	if len(args) == 0 || args[0] != "run" {
		return runtimeCommand{}, fmt.Errorf("unsupported runtime command %q", strings.Join(args, " "))
	}
	run, err := parseRun(root, image, args[1:], provider, providerHomes)
	if err != nil {
		return runtimeCommand{}, err
	}
	return runtimeCommand{Kind: "run", Run: run}, nil
}

func parseRun(root, image string, args []string, provider string, providerHomes []string) (runCommand, error) {
	run := runCommand{Env: map[string]string{}}
	var memory, shm string
	seen := map[string]bool{}
	imageAt := -1
	for i := 0; i < len(args); {
		arg := args[i]
		if arg == image {
			imageAt = i
			break
		}
		switch arg {
		case "--rm", "--init":
			if seen[arg] {
				return runCommand{}, fmt.Errorf("duplicate runtime flag %s", arg)
			}
			seen[arg] = true
			if arg == "--init" {
				run.Init = true
			}
			i++
		case "-i":
			if run.Interactive {
				return runCommand{}, errors.New("duplicate interactive runtime flag")
			}
			run.Interactive = true
			i++
		case "-t":
			if run.TTY {
				return runCommand{}, errors.New("duplicate TTY runtime flag")
			}
			run.TTY = true
			i++
		case "-it":
			if run.Interactive || run.TTY {
				return runCommand{}, errors.New("duplicate interactive/TTY runtime flag")
			}
			run.Interactive, run.TTY = true, true
			i++
		case "--label", "-e", "-v", "--mount", "--env-file", "--network", "-w", "--security-opt", "--cap-drop", "--pids-limit", "--memory", "--shm-size", "--cpus", "--tmpfs":
			if i+1 >= len(args) || args[i+1] == image {
				return runCommand{}, fmt.Errorf("runtime flag %s has no value", arg)
			}
			value := args[i+1]
			if arg != "--label" && arg != "-e" && arg != "-v" && arg != "--mount" && seen[arg] {
				return runCommand{}, fmt.Errorf("duplicate runtime flag %s", arg)
			}
			seen[arg] = true
			var err error
			switch arg {
			case "--label":
				if !strings.Contains(value, "=") {
					return runCommand{}, fmt.Errorf("invalid label %q", value)
				}
				run.Labels = append(run.Labels, value)
			case "-e":
				err = applyEnv(run.Env, value)
			case "-v", "--mount":
				var m mount
				if arg == "--mount" {
					m, err = parseBindMount(root, value)
				} else {
					m, err = parseMount(root, value)
				}
				if err == nil {
					if mcpConfigTarget(m.Target) {
						m.MCPServers = mcpServerNames(m.Source)
					}
					run.Mounts = append(run.Mounts, m)
				}
			case "--env-file":
				var path string
				path, err = procharness.CanonicalUnderRoot(root, value)
				if err == nil {
					err = readEnvFile(root, run.Env, path)
					run.EnvFiles = append(run.EnvFiles, path)
				}
			case "--memory":
				memory = value
			case "--shm-size":
				shm = value
			case "--tmpfs":
				run.Tmpfs = append(run.Tmpfs, value)
			case "--network":
				run.Network = value
			case "-w":
				run.Workdir = value
			}
			if err != nil {
				return runCommand{}, fmt.Errorf("runtime flag %s: %w", arg, err)
			}
			i += 2
		default:
			return runCommand{}, fmt.Errorf("unsupported runtime flag or positional %q", arg)
		}
	}
	// A project's memory cap may override the environment. Validate both
	// mounts against the actual launch options, regardless of their order.
	if seen["--shm-size"] && shm != box.SharedMemorySize(memory) {
		return runCommand{}, fmt.Errorf("unexpected shared memory size %q", shm)
	}
	for _, value := range run.Tmpfs {
		if !box.IsGateTmpfs(value, memory) {
			return runCommand{}, fmt.Errorf("%q is not the gate's temp folder", value)
		}
	}
	if imageAt < 0 {
		return runCommand{}, fmt.Errorf("run command has no exact image %q", image)
	}
	if imageAt+1 >= len(args) {
		return runCommand{}, errors.New("run command has no provider argv")
	}
	tail := append([]string(nil), args[imageAt+1:]...)
	for _, arg := range tail {
		if arg == image {
			return runCommand{}, fmt.Errorf("image %q appears again in provider argv", image)
		}
	}
	executable, err := providerToken(tail[0])
	if err != nil {
		return runCommand{}, err
	}
	if provider == "" {
		provider = executable
		if name, ok := executableProvider(executable); ok {
			provider = name
		}
	} else if _, err := providerToken(provider); err != nil {
		return runCommand{}, err
	}
	if run.Workdir == "" || !filepath.IsAbs(run.Workdir) || filepath.Clean(run.Workdir) != run.Workdir {
		return runCommand{}, fmt.Errorf("run workdir %q is not absolute", run.Workdir)
	}
	hostWorkdir, err := translateWorkdir(root, run.Workdir, run.Mounts)
	if err != nil {
		return runCommand{}, err
	}
	run.Image, run.Provider, run.ProviderArgv, run.HostWorkdir = image, provider, tail, hostWorkdir
	run.privateProject = fixtureProject(root, run)
	if err := validateMountPolicy(root, run, providerHomes); err != nil {
		return runCommand{}, err
	}
	return run, nil
}

// Match the host-owned volume names exactly; a prefix alone would let a scripted
// run hide an unintended named volume from the exposure checks.
func cacheVolume(name string) string {
	return cacheVolumeForIdentity(name, hostruntime.GOOS == "linux" && os.Getuid() != 0, os.Getuid(), os.Getgid())
}

// projectCacheVolumeName is a project's ~/.cache volume, without the identity suffix: its folder
// name and a digest of its path, and the scope digest of an isolated cache when present.
var projectCacheVolumeName = regexp.MustCompile(`^coop-cache-[a-z0-9_-]*-[0-9a-f]{8}(-isolated-[0-9a-f]{32})?$`)

// isCacheVolume reports whether name is exactly a project cache volume's name, for this host's
// identity.
func isCacheVolume(name string) bool {
	suffix := cacheVolume("")
	return strings.HasSuffix(name, suffix) && projectCacheVolumeName.MatchString(strings.TrimSuffix(name, suffix))
}

// traceVolume names a cache volume in a trace without the project's digest, so traces stay the same
// on every machine.
func traceVolume(string) string {
	return cacheVolume("coop-cache-<project>")
}

func cacheVolumeForIdentity(name string, nativeLinux bool, uid, gid int) string {
	if !nativeLinux || (uid == 1000 && gid == 1000) {
		return name
	}
	return fmt.Sprintf("%s-%d-%d", name, uid, gid)
}

func parseBindMount(root, value string) (mount, error) {
	fields, err := csv.NewReader(strings.NewReader(value)).Read()
	if err != nil || strings.ContainsAny(value, "\r\n") {
		return mount{}, errors.New("invalid bind mount fields")
	}
	values := map[string]string{}
	for _, field := range fields {
		key, value, assigned := strings.Cut(field, "=")
		if _, exists := values[key]; exists {
			return mount{}, errors.New("duplicate bind mount field")
		}
		switch key {
		case "type", "source", "target":
			if !assigned || value == "" {
				return mount{}, errors.New("empty bind mount field")
			}
		case "readonly":
			if assigned {
				return mount{}, errors.New("invalid bind mount mode")
			}
		default:
			return mount{}, errors.New("unsupported bind mount field")
		}
		values[key] = value
	}
	if values["type"] != "bind" || !filepath.IsAbs(values["source"]) || !filepath.IsAbs(values["target"]) {
		return mount{}, errors.New("bind mount requires absolute source and target")
	}
	spec := values["source"] + ":" + values["target"]
	if _, readonly := values["readonly"]; readonly {
		spec += ":ro"
	}
	return parseMount(root, spec)
}

func parseMount(root, value string) (mount, error) {
	parts := strings.Split(value, ":")
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || parts[1] == "" {
		return mount{}, fmt.Errorf("invalid mount %q", value)
	}
	if len(parts) == 3 && parts[2] != "ro" {
		return mount{}, fmt.Errorf("unsupported mount mode %q", parts[2])
	}
	m := mount{Source: parts[0], Target: parts[1], ReadOnly: len(parts) == 3}
	if !filepath.IsAbs(m.Target) || filepath.Clean(m.Target) != m.Target {
		return mount{}, fmt.Errorf("mount target %q is not a clean absolute path", m.Target)
	}
	if !filepath.IsAbs(m.Source) {
		// The persistent caches, and the run-private task-channel volume coop created for this
		// launch (box/taskchannel.go) — whose name carries a fresh nonce, so it is recognized by
		// its prefix and the mountpoint it is bound at, read-only.
		channel := strings.HasPrefix(m.Source, "coop-tasks-") && m.Target == taskchannel.BoxSocketDir && m.ReadOnly
		if !isCacheVolume(m.Source) && !channel {
			return mount{}, fmt.Errorf("unknown named volume %q", m.Source)
		}
		m.Named = true
		return m, nil
	}
	canonical, err := procharness.CanonicalUnderRoot(root, m.Source)
	if err != nil {
		return mount{}, err
	}
	m.Source = canonical
	return m, nil
}

func translateWorkdir(root, workdir string, mounts []mount) (string, error) {
	best := -1
	host := ""
	for _, m := range mounts {
		if m.Named {
			continue
		}
		rel, err := filepath.Rel(m.Target, workdir)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if len(m.Target) <= best {
			continue
		}
		host = filepath.Join(m.Source, rel)
		best = len(m.Target)
	}
	if best < 0 {
		return "", fmt.Errorf("workdir %q is not covered by a host bind", workdir)
	}
	return procharness.CanonicalUnderRoot(root, host)
}

func validateIsolatedSlots(root, dir string) error {
	suffix := "-isolated" + cacheVolume("")
	name, ok := strings.CutSuffix(filepath.Base(dir), suffix)
	if !ok || !projectCacheVolumeName.MatchString(name) || !pathAtOrBelow(root, dir) || filepath.Base(filepath.Dir(dir)) != "gate-slots" {
		return fmt.Errorf("unexpected isolated gate directory %q", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		return fmt.Errorf("expected two project slots under %q", dir)
	}
	for i, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() != 0 || entry.Name() != fmt.Sprintf("slot-%d", i) {
			return fmt.Errorf("unexpected isolated gate file in %q", dir)
		}
	}
	return nil
}

// validateCachePrivateMount accepts the run's own empty stand-in for a cache subdirectory an
// adapter keeps per-project data in (box.cachePrivateDirs), and nothing else under ~/.cache.
func validateCachePrivateMount(m mount, dir string) error {
	declared := false
	for _, name := range agents.Names() {
		if ag, ok := agents.Get(name); ok {
			if private, ok := ag.(agents.CachePrivateDirs); ok && slices.Contains(private.CachePrivateDirs(), dir) {
				declared = true
			}
		}
	}
	info, err := os.Stat(m.Source)
	if !declared || err != nil || !info.IsDir() || !strings.HasPrefix(filepath.Base(m.Source), "coop-cache-"+dir+"-") {
		return fmt.Errorf("unexpected cache mount %q:%q", m.Source, m.Target)
	}
	entries, err := os.ReadDir(m.Source)
	if err != nil || len(entries) != 0 {
		return fmt.Errorf("cache stand-in %q must start empty", m.Source)
	}
	return nil
}

func modelCacheFixture() ([]string, string) {
	client, _ := agents.Get("codex")
	return client.(agents.ModelCacheProvider).ModelCacheFiles()
}

// A loop's three private outputs belong to one active assignment and sit
// under its generated read-only queue, even when no trailer hook is stamped.
func fixtureTaskOutputs(root string, run runCommand) (map[string]string, error) {
	out := map[string]string{}
	parent, assigned := "", ""
	for _, m := range run.Mounts {
		dir := filepath.Dir(m.Source)
		if !strings.HasPrefix(filepath.Base(dir), "coop-task-outputs-draft-") {
			continue
		}
		name, err := generatedFixtureArtifactName(root, dir)
		id := filepath.Base(filepath.Dir(m.Target))
		leaf := filepath.Base(m.Target)
		task := filepath.Dir(m.Target)
		queue := filepath.Dir(filepath.Dir(task))
		if err != nil || name != filepath.Base(dir) || m.ReadOnly || m.Named ||
			!slices.Contains([]string{"tmp", "artifacts", "screenshots"}, leaf) ||
			leaf != filepath.Base(m.Source) || !safeLoopTaskID(id) || filepath.Base(filepath.Dir(task)) != "10_in_progress" ||
			out[m.Target] != "" || parent != "" && (dir != parent || task != assigned) {
			return nil, errors.New("invalid assigned task output")
		}
		valid := slices.ContainsFunc(run.Mounts, func(view mount) bool {
			if !view.ReadOnly || view.Target != queue || filepath.Dir(filepath.Dir(view.Source)) != filepath.Dir(dir) {
				return false
			}
			base, err := generatedFixtureArtifactName(root, view.Source)
			if err != nil || !strings.HasPrefix(base, "coop-readonly-") {
				return false
			}
			info, err := os.Lstat(filepath.Join(view.Source, "10_in_progress", id, "task.md"))
			return err == nil && info.Mode().IsRegular()
		})
		if !valid {
			return nil, errors.New("missing read-only assigned task view")
		}
		parent, assigned = dir, task
		out[m.Target] = m.Source
	}
	for _, m := range run.Mounts {
		if src := out[m.Target]; src != "" && src != m.Source {
			return nil, errors.New("overlapping assigned task output mounts")
		}
	}
	if len(out) != 0 && len(out) != 3 {
		return nil, errors.New("incomplete assigned task output mounts")
	}
	return out, nil
}

func validateMountPolicy(root string, run runCommand, providerHomes []string) error {
	outputs, err := fixtureTaskOutputs(root, run)
	if err != nil {
		return err
	}
	repoMounts := 0
	var codexHomes, snapshots, grokHomes, grokSessions, claudeHomes, claudeProjects, agyHomes, agyHistory int
	names, expired := modelCacheFixture()
	targets := map[string]bool{}
	sources := map[string]bool{}
	for _, m := range run.Mounts {
		if m.Named {
			// coop's own task channel is the one named volume that is READ-ONLY by design: the
			// box connects to the socket the helper made and can neither replace nor unlink it.
			if strings.HasPrefix(m.Source, "coop-tasks-") {
				if m.Target != taskchannel.BoxSocketDir || !m.ReadOnly {
					return fmt.Errorf("task channel volume %q:%q must be %s, read-only", m.Source, m.Target, taskchannel.BoxSocketDir)
				}
				continue
			}
			if m.Target != "/home/node/.cache" {
				return fmt.Errorf("named volume %q has unexpected target %q", m.Source, m.Target)
			}
			if m.ReadOnly {
				return fmt.Errorf("named volume %q:%q must be writable", m.Source, m.Target)
			}
			continue
		}
		if m.Target == "/coop/task-outputs" && !m.ReadOnly {
			if name, err := generatedFixtureArtifactName(root, m.Source); err == nil && strings.HasPrefix(name, "coop-task-outputs-draft-") && slices.ContainsFunc(run.Mounts, func(channel mount) bool {
				return channel.Named && channel.Target == taskchannel.BoxSocketDir && channel.ReadOnly
			}) {
				continue
			}
			return errors.New("unexpected session output mount")
		}
		if m.Target == run.Workdir {
			repoMounts++
			if m.Source != run.HostWorkdir {
				return fmt.Errorf("repo mount %q:%q must be the translated workdir", m.Source, m.Target)
			}
			info, err := os.Stat(m.Source)
			if err != nil || !info.IsDir() {
				return fmt.Errorf("repo mount source %q is not a directory", m.Source)
			}
			continue
		}
		if !m.ReadOnly && slices.Contains(providerHomes, "antigravity") {
			switch m.Target {
			case "/home/node/.gemini":
				if name, err := generatedFixtureArtifactName(root, m.Source); err == nil && strings.HasPrefix(name, "coop-settings-antigravity-draft-") {
					agyHomes++
					continue
				}
			case "/home/node/.gemini/.coop-history":
				if filepath.Base(m.Source) == "antigravity-cli" && credentialSourceMatches(root, "antigravity", filepath.Dir(m.Source), run) {
					agyHistory++
					continue
				}
			}
		}
		if !m.ReadOnly && slices.Contains(providerHomes, "claude") {
			leaf := filepath.Base(m.Target)
			if slices.Contains([]string{"file-history", "plans", "todos", "paste-cache", "image-cache"}, leaf) && m.Target == "/home/node/.claude/"+leaf && filepath.Base(m.Source) == leaf && credentialSourceMatches(root, "claude", filepath.Dir(m.Source), run) {
				continue
			}
			switch m.Target {
			case "/home/node/.claude":
				if name, err := generatedFixtureArtifactName(root, m.Source); err == nil && strings.HasPrefix(name, "coop-settings-claude-draft-") {
					claudeHomes++
					continue
				}
			case "/home/node/.claude/projects":
				if filepath.Base(m.Source) == "projects" && credentialSourceMatches(root, "claude", filepath.Dir(m.Source), run) {
					claudeProjects++
					continue
				}
			}
		}
		if !m.ReadOnly && slices.Contains(providerHomes, "grok") {
			switch m.Target {
			case "/home/node/.grok":
				if name, err := generatedFixtureArtifactName(root, m.Source); err == nil && strings.HasPrefix(name, "coop-settings-grok-draft-") {
					grokHomes++
					continue
				}
			case "/home/node/.grok/sessions":
				if filepath.Base(m.Source) == "sessions" && credentialSourceMatches(root, "grok", filepath.Dir(m.Source), run) {
					grokSessions++
					continue
				}
			}
		}
		if provider, ok := credentialMountProvider(m.Target); ok && credentialSourceMatches(root, provider, m.Source, run) {
			if provider == "codex" {
				codexHomes++
			}
			if !slices.Contains(providerHomes, provider) {
				return fmt.Errorf("credential mount for %q is outside scenario provider_homes", provider)
			}
			if m.ReadOnly {
				return fmt.Errorf("credential mount %q:%q must be writable", m.Source, m.Target)
			}
			continue
		}
		if !m.ReadOnly && (outputs[m.Target] != "" && outputs[m.Target] == m.Source || personalInputMount(root, m, providerHomes)) {
			continue
		}
		if leaf, ok := strings.CutPrefix(m.Target, "/home/node/.codex/"); ok && slices.Contains(names, leaf) {
			name, err := generatedFixtureArtifactName(root, m.Source)
			if err != nil || !strings.HasPrefix(name, "coop-mcp-") || m.ReadOnly || !slices.Contains(providerHomes, "codex") || sources[m.Source] || targets[leaf] {
				return fmt.Errorf("unexpected model cache mount %q:%q", m.Source, m.Target)
			}
			info, err := os.Lstat(m.Source)
			if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(expired)) {
				return fmt.Errorf("invalid initial model cache file %q", leaf)
			}
			if data, err := os.ReadFile(m.Source); err != nil || string(data) != expired {
				return fmt.Errorf("model cache %q did not start expired", leaf)
			}
			sources[m.Source] = true
			targets[leaf] = true
			continue
		}
		if m.Target == "/home/node/.codex/shell_snapshots" {
			snapshots++
			name, err := generatedFixtureArtifactName(root, m.Source)
			if err != nil || !strings.HasPrefix(name, "coop-shell-codex-") || m.ReadOnly || !slices.Contains(providerHomes, "codex") {
				return fmt.Errorf("unexpected shell snapshot mount %q:%q", m.Source, m.Target)
			}
			if entries, err := os.ReadDir(m.Source); err != nil || len(entries) != 0 {
				return fmt.Errorf("shell snapshot folder did not start empty: %v", err)
			}
			continue
		}
		if provider, ok := skillsMountProvider(m.Target); ok {
			if err := validateSkillsMount(root, provider, m, providerHomes); err != nil {
				return err
			}
			continue
		}
		if dir, ok := strings.CutPrefix(m.Target, "/home/node/.cache/"); ok && !m.ReadOnly {
			if err := validateCachePrivateMount(m, dir); err != nil {
				return err
			}
			continue
		}
		if strings.ToLower(strings.TrimPrefix(m.Target, run.Workdir+"/")) == ".git/hooks" && run.HostWorkdir == run.Workdir {
			name, err := generatedFixtureArtifactName(root, m.Source)
			info, statErr := os.Lstat(m.Source)
			if err != nil || !strings.HasPrefix(name, "coop-git-hooks-") || statErr != nil || !info.IsDir() || m.ReadOnly {
				return errors.New("invalid git hooks copy")
			}
			continue
		}
		if m.Target == box.GitSettingsPath {
			if err := validateGitSettingsMount(root, m); err != nil {
				return err
			}
			continue
		}
		if !m.ReadOnly {
			return fmt.Errorf("unexpected writable mount %q:%q", m.Source, m.Target)
		}
		if rel, err := filepath.Rel(run.HostWorkdir, m.Source); err == nil && rel != "." &&
			rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) &&
			filepath.Join(run.Workdir, rel) == m.Target {
			info, err := os.Stat(m.Source)
			if err != nil || !info.IsDir() {
				return fmt.Errorf("nested read-only repo mount source %q is not a directory", m.Source)
			}
			continue
		}
		if m.Target == consult.ConsultWrapperPath {
			if err := validateConsultWrapperMount(root, m); err != nil {
				return err
			}
			continue
		}
		if m.Target == preset.DelegateWrapperPath {
			if err := validateDelegateWrapperMount(root, m); err != nil {
				return err
			}
			continue
		}
		if m.Target == box.IsolatedSlotsPath {
			if err := validateIsolatedSlots(root, m.Source); err != nil {
				return err
			}
			continue
		}
		if m.Target == box.GateSlotPath {
			helper := box.GateSlotScript()
			if slices.ContainsFunc(run.Mounts, func(x mount) bool { return x.Named && x.Target == taskchannel.BoxSocketDir }) && slices.ContainsFunc(run.Mounts, func(x mount) bool { return x.Named && x.Target == "/home/node/.cache" }) {
				helper = box.DockerGateSlotScript()
			}
			if err := validateGeneratedWrapperMount(root, m, box.GateSlotPath, helper, "gate slot"); err != nil {
				return err
			}
			continue
		}
		if m.Target == box.GitLauncherPath {
			if err := validateGeneratedWrapperMount(root, m, box.GitLauncherPath, box.GitLauncherScript(), "git launcher"); err != nil {
				return err
			}
			continue
		}
		if !pathAtOrBelow(run.Workdir, m.Target) && !pathAtOrBelow("/home/node", m.Target) {
			return fmt.Errorf("read-only mount target %q is outside the repo and fixture home", m.Target)
		}
		if err := validateGeneratedReadOnlyMount(root, run, m, providerHomes); err != nil {
			return err
		}
	}
	if agyHomes != agyHistory || agyHomes > 1 {
		return fmt.Errorf("run has %d Antigravity homes and %d conversation folders", agyHomes, agyHistory)
	}
	if claudeHomes != claudeProjects || claudeHomes > 1 {
		return fmt.Errorf("run has %d Claude homes and %d conversation folders", claudeHomes, claudeProjects)
	}
	if grokHomes != grokSessions || grokHomes > 1 {
		return fmt.Errorf("run has %d Grok homes and %d conversation folders", grokHomes, grokSessions)
	}
	if len(targets) != codexHomes*len(names) {
		return fmt.Errorf("run has %d Codex homes and %d private model catalogs", codexHomes, len(targets))
	}
	if snapshots != codexHomes || snapshots > 1 {
		return fmt.Errorf("run has %d Codex homes and %d snapshot folders, want one snapshot folder per mounted home", codexHomes, snapshots)
	}
	if repoMounts != 1 {
		return fmt.Errorf("run has %d repo mounts, want one", repoMounts)
	}
	return nil
}

// validateGitSettingsMount accepts a box's private Git folder: a writable bind of a folder made
// for this launch in co:op's own state, under the checkout's folder there, which a hash names.
func validateGitSettingsMount(root string, m mount) error {
	source, err := procharness.CanonicalUnderRoot(root, m.Source)
	if err != nil {
		return fmt.Errorf("git settings mount source: %w", err)
	}
	info, err := os.Lstat(source)
	boxes := filepath.Dir(source)
	checkout := filepath.Base(filepath.Dir(boxes))
	if m.ReadOnly || m.Named || err != nil || !info.IsDir() || filepath.Base(boxes) != "boxes" ||
		filepath.Base(filepath.Dir(filepath.Dir(boxes))) != "git-settings" ||
		len(checkout) != 64 || strings.Trim(checkout, "0123456789abcdef") != "" {
		return fmt.Errorf("unexpected git settings mount %q:%q", m.Source, m.Target)
	}
	return nil
}

// validateGitSettingsCardinality checks that a run which can write a checkout with a real .git
// folder carries a private Git folder and the git launcher, once each, and that no
// other run carries either.
func validateGitSettingsCardinality(run runCommand) error {
	want := false
	for _, m := range run.Mounts {
		if m.Target == run.Workdir && !m.Named && !m.ReadOnly {
			info, err := os.Lstat(filepath.Join(m.Source, ".git"))
			want = err == nil && info.IsDir() && !fixtureLocalWorker(run.Workdir, run.HostWorkdir) && run.privateProject == ""
		}
	}
	for _, target := range []string{box.GitSettingsPath, box.GitLauncherPath} {
		if err := validateWrapperMountCardinality(run, target, want); err != nil {
			return err
		}
	}
	return nil
}

func validateGeneratedReadOnlyMount(root string, run runCommand, m mount, providerHomes []string) error {
	name, err := generatedFixtureArtifactName(root, m.Source)
	if err != nil {
		return fmt.Errorf("read-only mount source %q is not generated fixture state", m.Source)
	}
	providerHome := "/home/node/" + agents.HomeDir(run.Provider)
	switch {
	case strings.HasPrefix(name, "coop-decoy-"):
		if slices.Contains(providerHomes, "antigravity") && filepath.Dir(m.Target) == "/home/node/.gemini/.coop-history" && slices.Contains([]string{"cache", "settings.json", "antigravity-oauth-token"}, filepath.Base(m.Target)) {
			return nil
		}
		if !pathAtOrBelow(run.Workdir, m.Target) {
			return fmt.Errorf("decoy mount target %q is outside the repo", m.Target)
		}
	case strings.HasPrefix(name, "coop-readonly-"):
		if m.Target == run.Workdir || !pathAtOrBelow(run.Workdir, m.Target) {
			return fmt.Errorf("read-only repository snapshot target %q is outside the repo", m.Target)
		}
		if info, err := os.Stat(m.Source); err != nil || !info.IsDir() {
			return fmt.Errorf("read-only repository snapshot source %q is not a directory", m.Source)
		}
	case strings.HasPrefix(name, "coop-mcp-"):
		// `/home/node/.mcp.json` is claude's shared-MCP mount. A loop WORK box always carries one
		// now, even with no operator MCP file: coop binds its own task tools into the snapshot
		// (mcp.BindTaskTools), which is how the box reaches its queue at all.
		if strings.ToLower(strings.TrimPrefix(m.Target, run.Workdir+"/")) == ".git/config" && run.HostWorkdir == run.Workdir {
			info, err := os.Lstat(m.Source)
			if err != nil || !info.Mode().IsRegular() || !m.ReadOnly {
				return errors.New("invalid git config snapshot")
			}
			return nil
		}
		if !scenarioProviderHomeTarget(m.Target, providerHomes) && !scenarioProviderHomeTarget(m.Target, agents.Names()) && !peerContractTarget(m.Target) && m.Target != "/home/node/.gitconfig" && m.Target != "/home/node/.coop-gitignore" && m.Target != "/home/node/.mcp.json" {
			return fmt.Errorf("generated config mount target %q is outside the provider and git homes", m.Target)
		}
	case strings.HasPrefix(name, "coop-githooks-"):
		if m.Target != "/home/node/.coop-git-hooks" {
			return fmt.Errorf("generated git hooks target %q is unexpected", m.Target)
		}
	case strings.HasPrefix(name, "coop-agents-"):
		if !pathAtOrBelow(providerHome, m.Target) {
			return fmt.Errorf("generated agent mount target %q is outside the provider home", m.Target)
		}
	default:
		return fmt.Errorf("read-only mount source %q is not an allowed generated fixture class", m.Source)
	}
	return nil
}

// Ordinary runs keep generated mounts in an owner-private runfiles directory; older fixture
// paths under TMPDIR are still used by tests that exercise the parser directly.
func generatedFixtureArtifactName(root, source string) (string, error) {
	if rel, err := filepath.Rel(filepath.Join(root, "xdg", "state", "coop", "runfiles"), source); err == nil && filepath.IsLocal(rel) && rel != "." {
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) == 2 && strings.HasPrefix(parts[0], "coop-run-") && parts[1] != "" {
			return parts[1], nil
		}
		if len(parts) == 3 && strings.HasPrefix(parts[0], "coop-run-") && strings.HasPrefix(parts[1], "coop-readonly-") && parts[2] == "tree" {
			return parts[1], nil
		}
		return "", errors.New("not an owned run artifact")
	}
	if rel, err := filepath.Rel(filepath.Join(root, "tmp"), source); err == nil && filepath.IsLocal(rel) && rel != "." {
		return strings.Split(rel, string(filepath.Separator))[0], nil
	}
	return "", errors.New("outside generated fixture state")
}

func scenarioProviderHomeTarget(target string, providerHomes []string) bool {
	rel, err := filepath.Rel("/home/node", target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	provider, ok := homeProvider(strings.Split(rel, string(filepath.Separator))[0])
	return ok && slices.Contains(providerHomes, provider)
}

func credentialMountProvider(target string) (string, bool) {
	dir, base := filepath.Split(filepath.Clean(target))
	if strings.TrimRight(dir, string(filepath.Separator)) != "/home/node" {
		return "", false
	}
	return homeProvider(base)
}

// homeProvider names the provider whose client keeps its home in dir, a folder of the box user's
// home. A registered client's home is not always "." + its provider's name — Antigravity CLI's is
// .gemini — and a provider the registry does not know yet keeps that default.
func homeProvider(dir string) (string, bool) {
	for _, name := range agents.Names() {
		if agents.HomeDir(name) == dir {
			return name, true
		}
	}
	name, ok := strings.CutPrefix(dir, ".")
	if _, registered := agents.Get(name); !ok || registered {
		return "", false
	}
	_, err := providerToken(name)
	return name, err == nil
}

// providerExecutable is the command a provider's client runs as in a box, its pinned CLI's binary,
// which is not always the provider's name: antigravity runs agy.
func providerExecutable(provider string) string {
	if ag, ok := agents.Get(provider); ok {
		for _, client := range ag.LockedClients(agents.ClientPlatform{OS: "linux", Architecture: "arm64", Libc: "glibc"}) {
			if client.Client == egress.ClientCLI && client.Binary != "" {
				return client.Binary
			}
		}
	}
	return provider
}

// executableProvider names the provider whose client runs as executable.
func executableProvider(executable string) (string, bool) {
	for _, name := range agents.Names() {
		if providerExecutable(name) == executable {
			return name, true
		}
	}
	return "", false
}

func credentialSourceMatches(root, provider, source string, run runCommand) bool {
	info, err := os.Stat(source)
	if err != nil || !info.IsDir() {
		return false
	}
	rel, err := filepath.Rel(filepath.Join(root, "config"), source)
	if err != nil {
		return false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 5 || parts[0] != provider || parts[1] != "native-homes" || parts[2] == "" || parts[4] != "home" {
		return false
	}
	repo := run.HostWorkdir
	if run.privateProject != "" {
		repo = run.privateProject
	} else if fixtureLocalWorker(run.Workdir, repo) {
		repo = run.Workdir
	}
	// Format-only reviewer continuation hides the workspace behind an empty, read-only
	// run-local decoy. It retains the original repository's reviewer session home.
	for _, m := range run.Mounts {
		if m.Target != run.Workdir || !m.ReadOnly || m.Named {
			continue
		}
		name, err := generatedFixtureArtifactName(root, m.Source)
		if err != nil || !strings.HasPrefix(name, "coop-decoy-dir-") {
			continue
		}
		entries, err := os.ReadDir(m.Source)
		if err != nil || len(entries) != 0 {
			return false
		}
		repo, err = procharness.CanonicalUnderRoot(root, run.Workdir)
		if err != nil {
			return false
		}
	}
	want, err := box.NativeHomePath(&config.Config{ConfigDir: filepath.Join(root, "config")}, provider, parts[2], repo, false)
	return err == nil && source == want
}

func pathAtOrBelow(base, path string) bool {
	rel, err := filepath.Rel(base, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func applyEnv(env map[string]string, value string) error {
	key, resolved, ok := strings.Cut(value, "=")
	if !ok {
		if value != "TERM" {
			return fmt.Errorf("bare environment key %q is unsupported", value)
		}
		key, resolved = value, os.Getenv(value)
	}
	if key == "" || strings.ContainsAny(key, " \t\r\n\x00") || strings.ContainsRune(resolved, '\x00') {
		return fmt.Errorf("invalid environment entry %q", value)
	}
	env[key] = resolved
	return nil
}

func readEnvFile(root string, env map[string]string, path string) error {
	f, err := procharness.OpenRegularFile(root, path, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Mode().Perm() != 0o600 {
		return fmt.Errorf("env file is not private (0600): %v", err)
	}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if err := applyEnv(env, line); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func providerToken(command string) (string, error) {
	if len(command) == 0 || len(command) > 64 || command[0] < 'a' || command[0] > 'z' {
		return "", fmt.Errorf("unsafe provider command %q", command)
	}
	for _, r := range command[1:] {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return "", fmt.Errorf("unsafe provider command %q", command)
		}
	}
	return command, nil
}

// parsePS reads `ps -q`'s label filters. bare allows a key without a value, which only the label
// listing asks for (the box survey reads every coop container's labels in one call); a listing whose
// ids coop goes on to remove must always name each label's value.
func parsePS(args []string, bare bool) (map[string]string, error) {
	if len(args) == 0 || args[0] != "-q" {
		return nil, fmt.Errorf("unsupported ps arguments %q", args)
	}
	filters := map[string]string{}
	i := 1
	if i < len(args) && args[i] == "-a" {
		i++
	}
	for ; i < len(args); i += 2 {
		if i+1 >= len(args) || args[i] != "--filter" || !strings.HasPrefix(args[i+1], "label=") {
			return nil, fmt.Errorf("unsupported ps arguments %q", args)
		}
		key, value, hasValue := strings.Cut(strings.TrimPrefix(args[i+1], "label="), "=")
		if key == "" || !hasValue && !bare || hasValue && value == "" || strings.ContainsAny(key+value, "\x00\r\n") {
			return nil, fmt.Errorf("unsupported ps arguments %q", args)
		}
		filters[key] = value
	}
	return filters, nil
}

// containerLabelColumns reads the label names out of runtime.ContainerLabels' format,
// `[{{json .ID}},{{json (.Label "name")}},...]`, and refuses any other format.
func containerLabelColumns(format string) ([]string, bool) {
	inner, ok := strings.CutPrefix(format, "[{{json .ID}}")
	if !ok {
		return nil, false
	}
	if inner, ok = strings.CutSuffix(inner, "]"); !ok {
		return nil, false
	}
	columns := []string{}
	for inner != "" {
		rest, ok := strings.CutPrefix(inner, `,{{json (.Label "`)
		if !ok {
			return nil, false
		}
		name, tail, ok := strings.Cut(rest, `")}}`)
		if !ok || name == "" || strings.ContainsAny(name, "\"{}\x00\r\n") {
			return nil, false
		}
		columns = append(columns, name)
		inner = tail
	}
	return columns, true
}

func parseRemoval(args []string) ([]string, error) {
	start := 1
	if args[0] == "rm" && len(args) > 1 && args[1] == "-f" {
		start = 2
	}
	if start >= len(args) {
		return nil, fmt.Errorf("%s has no container id", args[0])
	}
	for _, id := range args[start:] {
		if id == "" || strings.HasPrefix(id, "-") || strings.ContainsAny(id, " \t\r\n") {
			return nil, fmt.Errorf("unsafe container id %q", id)
		}
	}
	return append([]string(nil), args[start:]...), nil
}

func serveProvider(root, trace, scenarioPath string, args []string) error {
	if len(args) < 3 || args[1] != "--" {
		return errors.New("provider mode requires NAME -- ARGV")
	}
	provider := args[0]
	if _, err := providerToken(provider); err != nil {
		return err
	}
	providerArgv := append([]string(nil), args[2:]...)
	if len(providerArgv) == 0 {
		return fmt.Errorf("provider %s received no executable", provider)
	}
	if _, err := providerToken(providerArgv[0]); err != nil {
		return fmt.Errorf("provider %s executable: %w", provider, err)
	}
	s, err := readScenario(root, scenarioPath)
	if err != nil {
		return err
	}
	if s.Loop == nil && s.Provider != provider {
		return fmt.Errorf("scenario provider %q does not match %q", s.Provider, provider)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	if _, err := procharness.CanonicalUnderRoot(root, cwd); err != nil {
		return fmt.Errorf("provider cwd: %w", err)
	}
	if err := record(root, trace, traceRecord{Source: "provider", Event: "start", PID: os.Getpid(), ParentPID: os.Getppid(), Argv: traceProviderArgv(providerArgv), Cwd: traceContainerPath(root, cwd), Environment: traceEnvironment(environmentMap(os.Environ()))}); err != nil {
		return err
	}
	if s.NativeSession != nil {
		if err := writeNativeSession(root, provider, *s.NativeSession); err != nil {
			return err
		}
	}
	if s.Loop != nil {
		exitCode, signal, runErr := serveLoopAttempt(root, trace, provider, providerArgv, *s.Loop)
		if err := record(root, trace, traceRecord{Source: "provider", Event: "exit", PID: os.Getpid(), ExitCode: &exitCode, Signal: signal}); err != nil {
			return err
		}
		if runErr != nil {
			return runErr
		}
		if exitCode != 0 {
			os.Exit(exitCode)
		}
		return nil
	}
	if s.Output != nil {
		fmt.Fprint(os.Stdout, *s.Output)
	} else {
		marker := s.Marker
		if marker == "" {
			marker = "fixture-ok-" + provider
		}
		fmt.Println(marker)
	}
	if s.Behavior == "wait" {
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
		defer signal.Stop(signals)
		if err := record(root, trace, traceRecord{Source: "provider", Event: "ready", PID: os.Getpid()}); err != nil {
			return err
		}
		got := <-signals
		sig, _ := got.(syscall.Signal)
		exitCode := 128 + int(sig)
		if err := record(root, trace, traceRecord{Source: "provider", Event: "exit", PID: os.Getpid(), ExitCode: &exitCode, Signal: got.String()}); err != nil {
			return err
		}
		os.Exit(exitCode)
	}
	exitCode := s.ExitCode
	if err := record(root, trace, traceRecord{Source: "provider", Event: "exit", PID: os.Getpid(), ExitCode: &exitCode}); err != nil {
		return err
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
	return nil
}

func readScenario(root, path string) (scenario, error) {
	const maxScenarioBytes = 64 << 10
	f, err := procharness.OpenRegularFile(root, path, os.O_RDONLY)
	if err != nil {
		return scenario{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxScenarioBytes+1))
	if err != nil {
		return scenario{}, err
	}
	if len(data) > maxScenarioBytes {
		return scenario{}, fmt.Errorf("scenario exceeds %d bytes", maxScenarioBytes)
	}
	var s scenario
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&s); err != nil {
		return scenario{}, err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return scenario{}, errors.New("scenario contains more than one JSON value")
		}
		return scenario{}, err
	}
	if _, err := providerToken(s.Provider); err != nil {
		return scenario{}, err
	}
	seenHomes := map[string]bool{}
	for _, provider := range s.ProviderHomes {
		if _, err := providerToken(provider); err != nil {
			return scenario{}, fmt.Errorf("scenario provider home: %w", err)
		}
		if seenHomes[provider] {
			return scenario{}, fmt.Errorf("scenario provider home %q is duplicated", provider)
		}
		seenHomes[provider] = true
	}
	if s.Loop != nil {
		if s.Version != 6 {
			return scenario{}, fmt.Errorf("loop scenario version %d is unsupported", s.Version)
		}
		if s.Consult != nil || s.Delegate != nil || s.NativeSession != nil || s.Marker != "" || s.Output != nil || s.Behavior != "" || s.ExitCode != 0 {
			return scenario{}, errors.New("loop scenario cannot set consult, delegate, or direct-provider result fields")
		}
		if err := validateLoopScenario(s.Provider, seenHomes, *s.Loop); err != nil {
			return scenario{}, err
		}
		return s, nil
	}
	if s.Delegate != nil {
		if s.Version != 3 {
			return scenario{}, fmt.Errorf("delegate scenario version %d is unsupported", s.Version)
		}
		if s.Consult != nil || s.NativeSession != nil || s.Marker != "" || s.Output != nil || s.Behavior != "" || s.ExitCode != 0 {
			return scenario{}, errors.New("delegate scenario cannot set consult or direct-provider result fields")
		}
		if err := validateDelegateScenario(s.Provider, seenHomes, *s.Delegate); err != nil {
			return scenario{}, err
		}
		return s, nil
	}
	if s.Consult != nil {
		if s.Version != 2 {
			return scenario{}, fmt.Errorf("consult scenario version %d is unsupported", s.Version)
		}
		if s.NativeSession != nil || s.Marker != "" || s.Output != nil || s.Behavior != "" || s.ExitCode != 0 {
			return scenario{}, errors.New("consult scenario cannot set direct-provider result fields")
		}
		if err := validateConsultScenario(s.Provider, seenHomes, *s.Consult); err != nil {
			return scenario{}, err
		}
		return s, nil
	}
	if s.Version != 1 {
		return scenario{}, fmt.Errorf("direct scenario version %d is unsupported", s.Version)
	}
	if s.ExitCode < 0 || s.ExitCode > 255 {
		return scenario{}, fmt.Errorf("scenario exit code %d is outside 0..255", s.ExitCode)
	}
	if s.Marker != "" && s.Output != nil {
		return scenario{}, errors.New("scenario cannot set both marker and output")
	}
	if s.NativeSession != nil {
		if s.Provider != "codex" && s.Provider != "antigravity" {
			return scenario{}, errors.New("native_session is supported only for codex and antigravity, which name their own sessions")
		}
		account := s.NativeSession.Account
		if account == "" || account == "." || account == ".." || filepath.Base(account) != account || strings.HasPrefix(account, "-") || !filepath.IsAbs(s.NativeSession.CWD) || len(s.NativeSession.CWD) > 4<<10 {
			return scenario{}, errors.New("native_session requires a mounted account and bounded absolute cwd")
		}
		if !agents.ValidSessionID(s.NativeSession.ID) {
			return scenario{}, errors.New("native_session id must be a canonical UUID")
		}
	}
	if err := validateScenarioText("marker", s.Marker); err != nil {
		return scenario{}, err
	}
	if s.Output != nil {
		if err := validateScenarioText("output", *s.Output); err != nil {
			return scenario{}, err
		}
	}
	switch s.Behavior {
	case "", "complete":
	case "wait":
		if s.ExitCode != 0 {
			return scenario{}, errors.New("wait scenario cannot set exit_code")
		}
	default:
		return scenario{}, fmt.Errorf("scenario behavior %q is unsupported", s.Behavior)
	}
	return s, nil
}

func writeNativeSession(root, provider string, session nativeSession) error {
	if provider != "codex" && provider != "antigravity" {
		return fmt.Errorf("native session provider %q is unsupported", provider)
	}
	home, err := procharness.CanonicalUnderRoot(root, os.Getenv("COOP_PROVIDER_FIXTURE_NATIVE_HOME"))
	if err != nil {
		return err
	}
	if provider == "antigravity" {
		return writeAntigravityLastConversation(home, session)
	}
	dir := filepath.Join(home, "sessions", "2026", "07", "16")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(map[string]any{
		"type":    "session_meta",
		"payload": map[string]string{"id": session.ID, "cwd": session.CWD, "source": "cli"},
	})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "fixture-"+session.ID+".jsonl"), append(data, '\n'), 0o600)
}

// writeAntigravityLastConversation records the session as the conversation agy last ran in its cwd,
// as agy does when a run ends, keeping the other folders' entries.
func writeAntigravityLastConversation(home string, session nativeSession) error {
	path := filepath.Join(home, "antigravity-cli", "cache", "last_conversations.json")
	last := map[string]string{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &last); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	last[session.CWD] = session.ID
	data, err := json.Marshal(last)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

func validateScenarioText(label, value string) error {
	if len(value) > 4<<10 {
		return fmt.Errorf("scenario %s exceeds 4 KiB", label)
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("scenario %s contains control characters", label)
		}
	}
	return nil
}

func providerEnvironment(root, image, trace, scenarioPath string, values map[string]string) []string {
	values = cloneMap(values)
	values["HOME"] = filepath.Join(root, "home")
	values["PATH"] = os.Getenv("PATH")
	values["TMPDIR"] = filepath.Join(root, "tmp")
	// The provider's own git commands (a loop worker's commit) read the layout's git config, with
	// its maintenance switched off, and never the host's system config (rule hermetic-git-tests).
	values["GIT_CONFIG_GLOBAL"] = filepath.Join(root, "state", "gitconfig")
	values["GIT_CONFIG_NOSYSTEM"] = "1"
	values["COOP_PROVIDER_FIXTURE_ROOT"] = root
	values["COOP_PROVIDER_FIXTURE_IMAGE"] = image
	values["COOP_PROVIDER_FIXTURE_TRACE"] = trace
	values["COOP_PROVIDER_FIXTURE_SCENARIO"] = scenarioPath
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		env = append(env, key+"="+values[key])
	}
	return env
}

func environmentMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, item := range env {
		if key, value, ok := strings.Cut(item, "="); ok {
			out[key] = value
		}
	}
	return out
}

func traceEnvironment(env map[string]string) []envTrace {
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]envTrace, 0, len(keys))
	for _, key := range keys {
		entry := envTrace{Name: key}
		if traceableEnvValue(key) {
			entry.Value = env[key]
		} else {
			entry.Redacted = true
		}
		out = append(out, entry)
	}
	return out
}

func traceableEnvValue(key string) bool {
	switch key {
	case "TZ", "TERM", "COOP_PRIMARY", "COOP_PEERS", "COOP_RUN_ID", "COOP_PEER_DRAFT", "COOP_CONSULT_TIMEOUT", "COOP_DELEGATE_TIMEOUT", "COOP_DELEGATE_DEPTH", "FIXTURE_SAFE",
		"COOP_REVIEW_BASE":
		return true
	}
	if strings.HasPrefix(key, "COOP_CONSULT_") && strings.HasSuffix(key, "_TARGETS") {
		return true
	}
	if strings.HasPrefix(key, "COOP_DELEGATE_") && strings.HasSuffix(key, "_TARGETS") {
		return true
	}
	return strings.HasPrefix(key, "COOP_PEER_MODEL_") || strings.HasPrefix(key, "COOP_PEER_EFFORT_") ||
		strings.HasSuffix(key, "_MODEL") || strings.HasSuffix(key, "_EFFORT") || strings.HasSuffix(key, "_EFFORT_LEVEL")
}

// isTaskChannelHelper reports whether this run is coop's task-channel multiplexer: the box's own
// image started on the mux script with node as its entrypoint. Recognized by the script it runs,
// which no agent launch ever names.
func isTaskChannelHelper(args []string) bool {
	return len(args) > 0 && args[0] == "run" && (slices.Contains(args, taskchannel.BoxSocketPath) || slices.Contains(args, taskchannel.GateSocketPath)) &&
		slices.Contains(args, "--entrypoint")
}

// serveTaskChannelHelper stands in for the multiplexer inside the box's kernel: it reports its
// socket ready — which is what the launch waits for — and then holds until coop closes its input,
// exactly as mux.js does. Nothing in a scripted box connects, so no client frame ever arrives.
func serveTaskChannelHelper() error {
	if _, err := fmt.Println(`{"e":"ready"}`); err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	return nil
}

func traceRuntimeArgv(root, image string, args []string) []string {
	if len(args) == 0 {
		return []string{"<rejected>"}
	}
	if isTaskChannelHelper(args) {
		return []string{"run", "<task-channel>"}
	}
	if args[0] != "run" {
		switch args[0] {
		case "volume":
			return []string{"volume", "<validated>"}
		case "--version", "info":
			if len(args) == 1 || daemonIDProbe(args) {
				return append([]string(nil), args...)
			}
			return []string{"<rejected>"}
		case "image":
			if len(args) == 3 && args[1] == "inspect" && args[2] == image {
				return []string{"image", "inspect", image}
			}
			return []string{"<rejected>"}
		case "ps", "rm", "kill":
			return []string{args[0], "<validated>"}
		case "network":
			return []string{"network", "<validated>"}
		default:
			return []string{"<rejected>"}
		}
	}
	covers := gitCoverTrace{}
	out := []string{"run"}
	for i := 1; i < len(args); {
		arg := args[i]
		if arg == image {
			out = append(out, image)
			out = append(out, traceProviderArgv(args[i+1:])...)
			break
		}
		out = append(out, arg)
		switch arg {
		case "--rm", "--init", "-i", "-t", "-it":
			i++
		case "-e":
			if i+1 >= len(args) {
				return append(out, "<missing>")
			}
			out = append(out, traceEnvArg(args[i+1]))
			i += 2
		case "-v", "--mount":
			if i+1 >= len(args) {
				return append(out, "<missing>")
			}
			if arg == "--mount" {
				m, err := parseBindMount(root, args[i+1])
				if err != nil {
					out = append(out, "<rejected>")
				} else {
					if covers.repeat(m.Source, m.Target, m.ReadOnly) {
						out = out[:len(out)-1]
					} else {
						out = append(out, traceRootPath(root, m.Source)+":"+traceContainerPath(root, m.Target))
					}
				}
			} else {
				parts := strings.Split(args[i+1], ":")
				if len(parts) >= 2 && covers.repeat(parts[0], parts[1], len(parts) == 3) {
					out = out[:len(out)-1]
				} else {
					out = append(out, traceMountArg(root, args[i+1]))
				}
			}
			i += 2
		case "--env-file":
			if i+1 >= len(args) {
				return append(out, "<missing>")
			}
			out = append(out, traceRootPath(root, args[i+1]))
			i += 2
		case "-w":
			if i+1 >= len(args) {
				return append(out, "<missing>")
			}
			out = append(out, traceContainerPath(root, args[i+1]))
			i += 2
		case "--label":
			if i+1 >= len(args) {
				return append(out, "<missing>")
			}
			out = append(out, traceLabel(args[i+1]))
			i += 2
		case "--network":
			if i+1 >= len(args) {
				return append(out, "<missing>")
			}
			value := args[i+1]
			if value != "none" {
				value = traceValue(value)
			}
			out = append(out, value)
			i += 2
		case "--security-opt", "--cap-drop", "--pids-limit", "--memory", "--shm-size", "--cpus", "--tmpfs":
			if i+1 >= len(args) {
				return append(out, "<missing>")
			}
			out = append(out, traceValue(args[i+1]))
			i += 2
		default:
			return []string{"<rejected>"}
		}
	}
	return out
}

type gitCoverTrace map[struct {
	source, target string
	readOnly       bool
}]bool

func (seen gitCoverTrace) repeat(source, target string, readOnly bool) bool {
	parent := filepath.Dir(target)
	name := strings.ToLower(filepath.Base(target))
	if !strings.EqualFold(filepath.Base(parent), ".git") || (name != "config" && name != "hooks") {
		return false
	}
	key := struct {
		source, target string
		readOnly       bool
	}{source, filepath.Join(filepath.Dir(parent), ".git", name), readOnly}
	found := seen[key]
	seen[key] = true
	return found
}

func traceRunCommand(root string, run runCommand) runCommand {
	out := run
	out.Workdir = traceContainerPath(root, run.Workdir)
	out.HostWorkdir = traceRootPath(root, run.HostWorkdir)
	out.ProviderArgv = traceProviderArgv(run.ProviderArgv)
	out.Env = nil
	out.EnvFiles = make([]string, len(run.EnvFiles))
	for i, path := range run.EnvFiles {
		out.EnvFiles[i] = traceRootPath(root, path)
	}
	// On folding volumes hundreds of spellings cover the same two
	// Git entries. Validate every mount, then trace equivalent aliases
	// once so the record stays within its 64 KiB limit.
	out.Mounts = make([]mount, 0, len(run.Mounts))
	covers := gitCoverTrace{}
	for _, m := range run.Mounts {
		if covers.repeat(m.Source, m.Target, m.ReadOnly) {
			continue
		}
		if !m.Named {
			m.Source = traceRootPath(root, m.Source)
		}
		m.Target = traceContainerPath(root, m.Target)
		out.Mounts = append(out.Mounts, m)
	}
	out.Labels = make([]string, len(run.Labels))
	for i, label := range run.Labels {
		out.Labels[i] = traceLabel(label)
	}
	if out.Network != "" && out.Network != "none" {
		out.Network = traceValue(out.Network)
	}
	return out
}

func traceProviderArgv(args []string) []string {
	out := make([]string, len(args))
	for i, arg := range args {
		if i == 0 {
			if _, err := providerToken(arg); err == nil {
				out[i] = arg
			} else {
				out[i] = "<redacted-provider>"
			}
		} else if safeFlagToken(arg) {
			out[i] = arg
		} else {
			out[i] = traceValue(arg)
		}
	}
	return out
}

func safeFlagToken(value string) bool {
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

func traceEnvArg(value string) string {
	key, resolved, ok := strings.Cut(value, "=")
	if !ok {
		if value == "TERM" {
			return value
		}
		return "<redacted-env>"
	}
	if traceableEnvValue(key) {
		return key + "=" + resolved
	}
	return key + "=<redacted>"
}

func traceLabel(value string) string {
	key, resolved, ok := strings.Cut(value, "=")
	if !ok {
		return "<redacted>"
	}
	if key == "coop" && resolved == "box" {
		return value
	}
	return key + "=" + traceValue(resolved)
}

func traceMountArg(root, value string) string {
	parts := strings.Split(value, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return "<redacted-mount>"
	}
	if filepath.IsAbs(parts[0]) {
		parts[0] = traceRootPath(root, parts[0])
	} else if isCacheVolume(parts[0]) {
		parts[0] = traceVolume(parts[0])
	} else {
		parts[0] = "<redacted-volume>"
	}
	parts[1] = traceContainerPath(root, parts[1])
	if len(parts) == 3 && parts[2] != "ro" {
		parts[2] = "<redacted-mode>"
	}
	return strings.Join(parts, ":")
}

func traceRootPath(root, path string) string {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "<outside-root>"
	}
	if rel == "." {
		return "<root>"
	}
	return "<root>/" + filepath.ToSlash(rel)
}

func traceContainerPath(root, path string) string {
	if traced := traceRootPath(root, path); traced != "<outside-root>" {
		return traced
	}
	return "<container>" + filepath.ToSlash(filepath.Clean(path))
}

func traceValue(value string) string {
	digest := sha256.Sum256([]byte(value))
	return fmt.Sprintf("<sha256:%x>", digest[:8])
}

func cloneMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func commandExit(err error) (int, string) {
	if err == nil {
		return 0, ""
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return -1, ""
	}
	signal := ""
	if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		signal = status.Signal().String()
	}
	return exitErr.ExitCode(), signal
}

type fixtureExitError struct {
	Code int
	Err  error
}

func (e *fixtureExitError) Error() string { return e.Err.Error() }
func (e *fixtureExitError) Unwrap() error { return e.Err }

func record(root, path string, entry traceRecord) error {
	entry.Version = traceVersion
	f, err := procharness.OpenRegularFile(root, path, os.O_RDWR|os.O_APPEND)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > 8<<20 {
		return fmt.Errorf("unsafe trace file mode/size %s/%d", info.Mode(), info.Size())
	}
	if _, err := f.Seek(0, 0); err != nil {
		return err
	}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 128<<10)
	for scanner.Scan() {
		entry.Sequence++
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	entry.Sequence++
	encoded, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	if len(encoded) > 64<<10 {
		return errors.New("trace record exceeds 64 KiB")
	}
	_, err = f.Write(append(encoded, '\n'))
	return err
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "providerfixture: "+format+"\n", args...)
	os.Exit(1)
}

func exitFixtureAlias(label string, err error) {
	var status *fixtureExitError
	if errors.As(err, &status) && status.Code >= 1 && status.Code <= 255 {
		fmt.Fprintf(os.Stderr, "providerfixture: %s: %v\n", label, err)
		os.Exit(status.Code)
	}
	fatalf("%s: %v", label, err)
}

// A provider can edit its own per-launch copies. A preset's
// generated roles remain in the ordinary read-only mount checks.
func personalInputMount(root string, m mount, providers []string) bool {
	for _, name := range providers {
		provider, ok := agents.Get(name)
		if !ok {
			continue
		}
		kind := ""
		if m.Target == "/home/node/.gemini/config" && name == "antigravity" {
			kind = "settings"
		} else if m.Target == "/home/node/"+provider.NativeSubagents().HomeDir {
			kind = "roles"
		} else if inputs, ok := provider.(agents.PersonalInputs); ok {
			for _, dir := range inputs.PersonalInputDirs() {
				if m.Target == "/home/node/"+agents.HomeDir(name)+"/"+dir {
					kind = dir
				}
			}
		}
		if kind == "" {
			continue
		}
		base, err := generatedFixtureArtifactName(root, m.Source)
		info, statErr := os.Lstat(m.Source)
		return err == nil && strings.HasPrefix(base, "coop-"+kind+"-"+name+"-draft-") && statErr == nil && info.IsDir()
	}
	return false
}

// skillsMountProvider recognizes a shared-skills mount: <provider home>/skills.
func skillsMountProvider(target string) (string, bool) {
	dir, base := filepath.Split(filepath.Clean(target))
	if base != "skills" {
		return "", false
	}
	return credentialMountProvider(strings.TrimRight(dir, string(filepath.Separator)))
}

// validateSkillsMount pins the contract for the repo's shared `.agent/skills`: it arrives at the
// client's OWN skills directory, from a synthesized copy under fixture temp state, and WRITABLE —
// a client that installs a skill into its skills dir must not be broken by a read-only mount, and
// the copy is what keeps the host's tree clean when it does.
func validateSkillsMount(root, provider string, m mount, providerHomes []string) error {
	if !slices.Contains(providerHomes, provider) {
		return fmt.Errorf("skills mount for %q is outside scenario provider_homes", provider)
	}
	if m.ReadOnly {
		return fmt.Errorf("skills mount %q:%q must be writable", m.Source, m.Target)
	}
	name, err := generatedFixtureArtifactName(root, m.Source)
	if err != nil || (!strings.HasPrefix(name, "coop-agents-") && !strings.HasPrefix(name, "coop-skills-")) {
		return fmt.Errorf("skills mount source %q is not a synthesized fixture copy", m.Source)
	}
	return nil
}

// mcpConfigTarget reports whether a box path is a client's MCP configuration.
func mcpConfigTarget(target string) bool {
	switch filepath.Base(target) {
	case ".mcp.json", "config.toml", "mcp_config.json":
		return true
	}
	return false
}

// mcpServerNames extracts the server names a generated MCP config declares. The clients use two
// formats (claude and antigravity JSON `mcpServers`, codex/grok TOML `[mcp_servers.<name>]`), so
// this reads names rather than parsing each dialect: it is evidence for a test, not a parser
// anything depends on.
func mcpServerNames(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil || len(data) > 1<<20 {
		return nil
	}
	text := string(data)
	var names []string
	seen := map[string]bool{}
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	// TOML: [mcp_servers.<name>] / [mcpServers.<name>]
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		for _, prefix := range []string{"[mcp_servers.", "[mcpServers."} {
			if strings.HasPrefix(line, prefix) && strings.HasSuffix(line, "]") {
				add(strings.Trim(strings.TrimSuffix(strings.TrimPrefix(line, prefix), "]"), `"`))
			}
		}
	}
	// JSON: {"mcpServers": {"<name>": {...}}}
	var doc struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if json.Unmarshal(data, &doc) == nil {
		for name := range doc.MCPServers {
			add(name)
		}
	}
	sort.Strings(names)
	return names
}
