package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/wait"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/consult"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/mcp"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

func TestDecideTTY(t *testing.T) {
	cases := []struct {
		spec  RunSpec
		stdin stdinKind
		want  ttyMode
	}{
		{RunSpec{ForceNoTTY: true}, stdinTerminal, ttyStdinOnly},           // ACP wins even on a tty
		{RunSpec{Batch: true}, stdinTerminal, ttyNone},                     // batch never gets a tty
		{RunSpec{}, stdinTerminal, ttyInteractive},                         // interactive terminal
		{RunSpec{}, stdinInput, ttyNone},                                   // an agent session ignores piped input
		{RunSpec{ForceNoTTY: true, Batch: true}, stdinEmpty, ttyStdinOnly}, // ACP precedence
		{RunSpec{ForwardStdin: true}, stdinInput, ttyStdinOnly},            // coop run/shell read piped input
		{RunSpec{ForwardStdin: true}, stdinTerminal, ttyInteractive},       // ...and stay interactive on a tty
		{RunSpec{ForwardStdin: true}, stdinEmpty, ttyNone},                 // /dev/null attaches nothing
		{RunSpec{ForwardStdin: true, Batch: true}, stdinInput, ttyNone},    // batch never reads stdin
	}
	for i, c := range cases {
		if got := decideTTY(c.spec, c.stdin); got != c.want {
			t.Errorf("case %d: decideTTY = %d, want %d", i, got, c.want)
		}
	}
}

// A pipe, a redirected file and a socket are input for the command; /dev/null and a descriptor
// that is not open are not, so they keep the plain argv and never hold a stream open.
func TestClassifyStdin(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	file, err := os.Create(filepath.Join(t.TempDir(), "input"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	socket, peer := os.NewFile(uintptr(fds[0]), "socket"), os.NewFile(uintptr(fds[1]), "peer")
	defer socket.Close()
	defer peer.Close()
	closed, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	for _, c := range []struct {
		name string
		f    *os.File
		want stdinKind
	}{
		{"pipe", r, stdinInput},
		{"file", file, stdinInput},
		{"socket", socket, stdinInput},
		{"dev null", null, stdinEmpty},
		{"closed", closed, stdinEmpty},
		{"nil", nil, stdinEmpty},
	} {
		if got := classifyStdin(c.f); got != c.want {
			t.Errorf("%s: classifyStdin = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestResolveWorkdir(t *testing.T) {
	cases := []struct {
		name        string
		specWorkdir string
		cfgWorkdir  string
		repo        string
		want        string
	}{
		{"default is the real repo path", "", "", "/Users/x/proj", "/Users/x/proj"},
		{"COOP_WORKDIR overrides the default", "", "/workspace", "/Users/x/proj", "/workspace"},
		{"explicit spec wins over both", "/probe", "/workspace", "/Users/x/proj", "/probe"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spec := RunSpec{Repo: c.repo, Workdir: c.specWorkdir}
			cfg := &config.Config{Workdir: c.cfgWorkdir}
			if got := resolveWorkdir(spec, cfg); got != c.want {
				t.Errorf("resolveWorkdir = %q, want %q", got, c.want)
			}
		})
	}
}

func TestRunRepoReadOnly(t *testing.T) {
	repo := t.TempDir()
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
	spec := RunSpec{
		Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"true"},
		RepoReadOnly: true, Batch: true, Quiet: true,
	}
	if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
		t.Fatalf("Run = %d, %v; want 0, nil", code, err)
	}
	args, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	want := repo + ":/workspace:ro"
	if !slices.Contains(strings.Fields(string(args)), want) {
		t.Fatalf("read-only repo mount %q missing from:\n%s", want, args)
	}
}

// Only a launch that stopped before the runtime was asked to start the box is a LaunchRefused: the
// loop stops at the first one, since nothing ran and the same launch is refused again. A runtime
// that fails once the launch began, a daemon that did not answer, and a setup the caller canceled
// keep their own errors, so the loop retries them.
func TestRunRefusesOnlyBeforeTheRuntimeLaunch(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
	launch := func(t *testing.T, spec RunSpec, rt runtime.Runtime, atLaunch func()) (int, error) {
		t.Helper()
		spec.Image, spec.Repo, spec.Workdir, spec.Cmd, spec.Batch, spec.Quiet = "i", t.TempDir(), "/workspace", []string{"true"}, true, true
		spec.OnRuntimeLaunch = atLaunch
		return Run(cfg, rt, spec)
	}

	t.Run("refused setup", func(t *testing.T) {
		rt := recorderRuntime(t, filepath.Join(t.TempDir(), "runtime-args"))
		code, err := launch(t, RunSpec{ForkName: "f"}, rt, func() { t.Error("a refused launch reached the runtime") })
		var refused *LaunchRefused
		if code != -1 || !errors.As(err, &refused) || err.Error() != "fork box requires both name and scoped owner" {
			t.Fatalf("Run = (%d, %v), want the refusal unchanged as a LaunchRefused", code, err)
		}
	})
	t.Run("runtime failure after launch", func(t *testing.T) {
		rt := recorderRuntime(t, filepath.Join(t.TempDir(), "runtime-args"))
		launches := 0
		// The runtime disappears at the boundary, so starting the box itself fails.
		code, err := launch(t, RunSpec{}, rt, func() {
			launches++
			if err := os.Remove(rt.Name); err != nil {
				t.Fatal(err)
			}
		})
		if code != -1 || launches != 1 || !errors.Is(err, os.ErrNotExist) || errors.As(err, new(*LaunchRefused)) {
			t.Fatalf("Run = (%d, %v) after %d launches, want the runtime's own start failure", code, err, launches)
		}
	})
	t.Run("canceled setup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		rt := recorderRuntime(t, filepath.Join(t.TempDir(), "runtime-args"))
		code, err := launch(t, RunSpec{Ctx: ctx}, rt, func() { t.Error("a canceled launch reached the runtime") })
		if code != -1 || !errors.Is(err, context.Canceled) || errors.As(err, new(*LaunchRefused)) {
			t.Fatalf("Run = (%d, %v), want the cancellation, not a refusal", code, err)
		}
	})
	t.Run("daemon not answering", func(t *testing.T) {
		// A Docker client whose daemon does not answer: every `docker info` fails.
		shim := filepath.Join(t.TempDir(), "docker")
		if err := os.WriteFile(shim, []byte("#!/bin/sh\n[ \"$1\" = info ] && exit 1\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		code, err := launch(t, RunSpec{}, runtime.Runtime{Name: shim}, func() { t.Error("a launch reached a daemon that did not answer") })
		if code != -1 || !errors.Is(err, runtime.ErrDaemonUnavailable) || errors.As(err, new(*LaunchRefused)) {
			t.Fatalf("Run = (%d, %v), want the unavailable daemon, not a refusal", code, err)
		}
	})
}

func TestLoopRefusesUnsafeComposeBeforeAgentLaunch(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"),
		[]byte("services:\n  unsafe:\n    image: example/unsafe\n    privileged: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open", AutoUp: true}
	spec := RunSpec{
		Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"claude"}, Agent: "claude",
		AgentCommand: true, Network: true, Batch: true, LoopPresentation: true,
	}
	launches := 0
	spec.OnRuntimeLaunch = func() { launches++ }
	var code int
	var runErr error
	output := captureStderr(t, func() { code, runErr = Run(cfg, recorderRuntime(t, recorder), spec) })
	var refused *ComposeRefused
	if code != -1 || !errors.As(runErr, &refused) {
		t.Fatalf("loop launch = (%d, %v), want a Compose refusal", code, runErr)
	}
	if !strings.Contains(output, "Starting services") || !strings.Contains(output, "Services were not started") ||
		strings.Contains(output, "Starting Claude") || launches != 0 {
		t.Fatalf("refused service launch narration = %q", output)
	}
	if data, err := os.ReadFile(recorder); err == nil && strings.Contains(string(data), " up ") {
		t.Fatalf("Compose started after a fatal refusal: %q", data)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestRunRepoWritable(t *testing.T) {
	repo := t.TempDir()
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
	spec := RunSpec{
		Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"true"},
		Batch: true, Quiet: true,
	}
	if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
		t.Fatalf("Run = %d, %v; want 0, nil", code, err)
	}
	args, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(args))
	if !slices.Contains(fields, repo+":/workspace") {
		t.Fatalf("writable repo mount missing from:\n%s", args)
	}
	if slices.Contains(fields, repo+":/workspace:ro") {
		t.Fatalf("full-write repo mount must not be read-only:\n%s", args)
	}
}

func TestRunSnapshotsCoopIgnorePoliciesForAnchoredProject(t *testing.T) {
	pinHome(t)
	spec, _ := anchoredProjectFixture(t)
	nested := filepath.Join(spec.Repo, "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(spec.Repo, CoopIgnoreFile), filepath.Join(nested, CoopIgnoreFile)} {
		if err := os.WriteFile(path, []byte("*.secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
	spec.Image, spec.Workdir, spec.Cmd, spec.Batch, spec.Quiet = "i", "/workspace", []string{"true"}, true, true
	if code, err := Run(cfg, recorderRuntime(t, recorder), spec); code != 0 || err != nil {
		t.Fatalf("anchored run with %s = (%d, %v), want success", CoopIgnoreFile, code, err)
	}
	data, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Fields(string(data))
	for _, target := range []string{"/workspace/" + CoopIgnoreFile, "/workspace/nested/" + CoopIgnoreFile} {
		source := ""
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-v" && strings.HasSuffix(args[i+1], ":"+target+":ro") {
				source = strings.TrimSuffix(args[i+1], ":"+target+":ro")
			}
		}
		if source == "" || source == filepath.Join(spec.Repo, strings.TrimPrefix(target, "/workspace/")) ||
			pathContains(spec.Repo, source) {
			t.Fatalf("policy target %s was not mounted from a private snapshot: %q\n%s", target, source, data)
		}
	}
}

func TestRunArtifactsStayOutOfSystemTempAcrossRuns(t *testing.T) {
	sharedTemp := t.TempDir()
	t.Setenv("TMPDIR", sharedTemp)
	// Test binaries ordinarily put service authority below TMPDIR. Keep that unrelated host state
	// outside the broad bind so this fixture isolates the run-artifact confidentiality boundary.
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, CoopIgnoreFile), []byte("*.secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	boxHome := t.TempDir()
	cfg := &config.Config{
		BoxHome: boxHome, ConfigDir: filepath.Join(boxHome, "agents"), HomeInBox: "/home/node", Egress: "none",
		ExtraRunArgs: []string{"-v", sharedTemp + ":/host-tmp"},
	}
	firstRecorder := filepath.Join(t.TempDir(), "runtime-args")
	if code, err := Run(cfg, recorderRuntime(t, firstRecorder), RunSpec{
		Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"true"}, Batch: true, Quiet: true,
	}); code != 0 || err != nil {
		t.Fatalf("first run with broad system-temp bind = (%d, %v)", code, err)
	}
	// A later run has no broad bind, but its secrets must still land under the same protected Coop
	// root rather than somewhere the first, potentially long-lived box can watch.
	cfg.ExtraRunArgs = nil
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	artifacts := defaultCompositionArtifactOps()
	var writtenParents []string
	originalWrite := artifacts.writeFile
	artifacts.writeFile = func(parent, content string) (string, error) {
		writtenParents = append(writtenParents, parent)
		return originalWrite(parent, content)
	}
	code, err := runWithCompositionArtifacts(cfg, recorderRuntime(t, recorder), RunSpec{
		Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"true"}, Batch: true, Quiet: true,
	}, artifacts)
	if code != 0 || err != nil {
		t.Fatalf("later run = (%d, %v)", code, err)
	}
	if len(writtenParents) == 0 {
		t.Fatal("fixture produced no private artifact")
	}
	expectedRoot, err := filepath.EvalSymlinks(filepath.Join(boxHome, "runfiles"))
	if err != nil {
		t.Fatal(err)
	}
	for _, parent := range writtenParents {
		if pathContains(sharedTemp, parent) || !pathContains(expectedRoot, parent) {
			t.Fatalf("private artifact parent %q is visible through the prior temp bind", parent)
		}
	}
}

func TestRunRejectsBroadRunfilesBindBeforeWritingPrivateArtifacts(t *testing.T) {
	boxHome := t.TempDir()
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, CoopIgnoreFile), []byte("*.secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{
		BoxHome: boxHome, ConfigDir: filepath.Join(boxHome, "agents"), HomeInBox: "/home/node", Egress: "none",
		ExtraRunArgs: []string{"-v", boxHome + ":/host-coop"},
	}
	artifacts := defaultCompositionArtifactOps()
	writes := 0
	artifacts.writeFile = func(string, string) (string, error) {
		writes++
		return "", errors.New("artifact writer must not run")
	}
	code, err := runWithCompositionArtifacts(cfg, recorderRuntime(t, recorder), RunSpec{
		Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"true"}, Batch: true, Quiet: true,
	}, artifacts)
	if code != -1 || err == nil || !strings.Contains(err.Error(), "private run artifacts") {
		t.Fatalf("broad runfiles bind launch = (%d, %v), want pre-generation refusal", code, err)
	}
	if writes != 0 {
		t.Fatalf("private artifact writes before broad runfiles refusal = %d, want 0", writes)
	}
	if _, statErr := os.Lstat(recorder); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("runtime launched after broad runfiles bind refusal: %v", statErr)
	}
}

func TestRunRejectsInvalidProjectBeforeRuntime(t *testing.T) {
	for name, body := range map[string]string{
		"bad yaml":    "box: [\n",
		"unknown key": "box:\n  egres: none\n",
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(repo, project.File), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			recorder := filepath.Join(t.TempDir(), "runtime-args")
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open"}
			code, err := Run(cfg, recorderRuntime(t, recorder), RunSpec{
				Image: "i", Repo: repo, Cmd: []string{"true"}, Batch: true, Quiet: true,
			})
			if code != -1 || err == nil || !strings.Contains(err.Error(), project.File) {
				t.Fatalf("Run = (%d, %v), want policy error", code, err)
			}
			if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("runtime was invoked before policy validation: %v", statErr)
			}
		})
	}
}

func TestRunCarriesValidatedServePortsIntoArguments(t *testing.T) {
	policyRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(policyRepo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(policyRepo, project.File), []byte("serve:\n  ports: [5173]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open"}
	if code, err := Run(cfg, recorderRuntime(t, recorder), RunSpec{
		Image: "i", Repo: repo, PolicyRepo: policyRepo, Cmd: []string{"true"}, Batch: true, Quiet: true, Serve: true,
	}); code != 0 || err != nil {
		t.Fatalf("Run = (%d, %v), want success", code, err)
	}
	args, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("COOP_SERVE_URL_5173=http://localhost:%d", project.HostPort(repo, 5173))
	if !strings.Contains(string(args), want) {
		t.Fatalf("runtime args missing %q:\n%s", want, args)
	}
}

// A box that runs the project's checks serves nothing: a gate or review run publishes none of the
// dev server's ports and gets no address of a dev server, even when its caller asks to publish.
func TestRunCheckBoxPublishesNoServePorts(t *testing.T) {
	policyRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(policyRepo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(policyRepo, project.File), []byte("serve:\n  ports: [5173]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []forkspace.ExecutionKind{forkspace.ExecutionGate, forkspace.ExecutionReview} {
		for _, serve := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s serve=%v", kind, serve), func(t *testing.T) {
				repo := t.TempDir()
				recorder := filepath.Join(t.TempDir(), "runtime-args")
				cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open"}
				if code, err := Run(cfg, recorderRuntime(t, recorder), RunSpec{
					Image: "i", Repo: repo, PolicyRepo: policyRepo, Cmd: []string{"true"}, Batch: true, Quiet: true,
					Serve: serve, Review: kind == forkspace.ExecutionReview, ActivityRepo: policyRepo, ActivityKind: kind,
				}); code != 0 || err != nil {
					t.Fatalf("Run = (%d, %v), want success", code, err)
				}
				args, err := os.ReadFile(recorder)
				if err != nil {
					t.Fatal(err)
				}
				if host := fmt.Sprintf("127.0.0.1:%d:5173", project.HostPort(repo, 5173)); strings.Contains(string(args), host) || strings.Contains(string(args), "COOP_SERVE_URL_") {
					t.Fatalf("a %s box publishes or names the dev server's port:\n%s", kind, args)
				}
			})
		}
	}
}

// The consult lead's instruction file is written apart from the other agents' files, and it must
// still learn which serve ports reached the host.
func TestRunTellsTheConsultLeadItsServePorts(t *testing.T) {
	policyRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(policyRepo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(policyRepo, project.File), []byte("serve:\n  ports: [5173]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	capture := filepath.Join(t.TempDir(), "lead-instructions")
	shim := filepath.Join(t.TempDir(), "rt")
	script := "#!/bin/sh\nfor a in \"$@\"; do case \"$a\" in *:/home/node/.claude/CLAUDE.md:ro) cat \"${a%%:/home/node/*}\" >> " +
		strconv.Quote(capture) + " ;; esac; done\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open"}
	if code, err := Run(cfg, runtime.Runtime{Name: shim}, RunSpec{
		Image: "i", Repo: repo, PolicyRepo: policyRepo, Cmd: []string{"true"}, Batch: true, Quiet: true, Serve: true,
		Agent: "claude", Homes: true, ConsultLead: "claude",
	}); code != 0 || err != nil {
		t.Fatalf("Run = (%d, %v), want success", code, err)
	}
	got, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("the lead's instruction file was not mounted: %v", err)
	}
	if want := "your port 5173 is"; !strings.Contains(string(got), want) {
		t.Fatalf("the lead's instructions lack %q:\n%s", want, got)
	}
}

// Agents take the box note as ground truth, so each apt-installed tool it names must be one the
// image's Dockerfile installs. The base node image ships no wget, and since Node 26 no yarn.
func TestBoxEnvNoteNamesOnlyInstalledTools(t *testing.T) {
	dockerfile, err := BaseDockerfile("amd64")
	if err != nil {
		t.Fatal(err)
	}
	note := boxEnvNote(false)
	for tool, pkg := range map[string]string{"curl": "curl", "jq": "jq", "rg": "ripgrep", "fd": "fd-find", "psql": "postgresql-client"} {
		if strings.Contains(note, " "+tool+",") && !strings.Contains(dockerfile, " "+pkg+" ") {
			t.Errorf("the note names %s, but the image does not install %s", tool, pkg)
		}
	}
	if strings.Contains(note, "wget") && !strings.Contains(dockerfile, " wget ") {
		t.Error("the note names wget, which the image does not install")
	}
	if strings.Contains(note, " yarn,") {
		t.Error("the note names yarn, which the image does not install")
	}
	// Kernel protection refuses the folder with no reason of its own.
	if !strings.Contains(note, `"Permission denied" on .venv`) || !strings.Contains(note, "box.private in .agent/project.yaml") {
		t.Error("the note does not say why .venv cannot be created or what to do")
	}
	if strings.Contains(note, "once per machine") {
		t.Error("~/.cache is a per-project volume; the browser download repeats per project")
	}
}

func TestRunRepoWritableWithReadOnlyDescendant(t *testing.T) {
	pinHome(t)
	repo := t.TempDir()
	queue := filepath.Join(repo, ".agent", "tasks")
	if err := os.MkdirAll(queue, 0o755); err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
	spec := RunSpec{
		Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"true"},
		RepoReadOnlyPaths: []string{queue}, Batch: true, Quiet: true,
	}
	if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
		t.Fatalf("Run = %d, %v; want 0, nil", code, err)
	}
	args, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(args))
	if want := repo + ":/workspace"; !slices.Contains(fields, want) {
		t.Fatalf("mount %q missing from:\n%s", want, args)
	}
	readonlySource := ""
	for _, field := range fields {
		if source, ok := strings.CutSuffix(field, ":/workspace/.agent/tasks:ro"); ok {
			readonlySource = source
		}
	}
	if readonlySource == "" || readonlySource == queue || strings.HasPrefix(readonlySource, repo+string(filepath.Separator)) {
		t.Fatalf("read-only descendant was not mounted from a private snapshot: %q\n%s", readonlySource, args)
	}
}

func TestReviewTaskQueueSnapshotPreservesSubjectEvidenceWithoutArchivedBulk(t *testing.T) {
	pinHome(t)
	repo := t.TempDir()
	queue := filepath.Join(repo, ".agent", "tasks")
	for _, rel := range []string{
		"README.md",
		"10_in_progress/current/task.md",
		"10_in_progress/current/artifacts/evidence.txt",
		"10_in_progress/current/tmp/worktree/source.go",
		"99_done/old/task.md",
		"99_done/old/artifacts/large.bin",
		"99_done/old/screenshots/page.png",
		"99_done/review-subject/task.md",
		"99_done/review-subject/artifacts/evidence.txt",
		"99_done/review-subject/screenshots/page.png",
	} {
		path := filepath.Join(queue, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("fixture\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mounts, snapshots, err := repoReadOnlyPathMounts(t.Context(), repo, "/workspace", []string{queue}, t.TempDir(), []string{"review-subject"})
	if err != nil || len(mounts) != 1 || len(snapshots) != 2 || snapshots[1] != mounts[0].Source {
		t.Fatalf("task queue snapshot = %v, %v, %v; want the mounted tree listed beside its parent", mounts, snapshots, err)
	}
	defer os.RemoveAll(snapshots[0])
	for _, rel := range []string{"README.md", "10_in_progress/current/task.md", "10_in_progress/current/artifacts/evidence.txt", "99_done/old/task.md", "99_done/review-subject/artifacts/evidence.txt", "99_done/review-subject/screenshots/page.png"} {
		if _, err := os.Stat(filepath.Join(mounts[0].Source, rel)); err != nil {
			t.Fatalf("review lost %s: %v", rel, err)
		}
	}
	for _, rel := range []string{"10_in_progress/current/tmp", "99_done/old/artifacts", "99_done/old/screenshots"} {
		if _, err := os.Lstat(filepath.Join(mounts[0].Source, rel)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("review copied bulk %s: %v", rel, err)
		}
	}
}

// The backlog and the archive grow without bound, so a queue past the copy budget in them still
// gives a review its subjects' whole folders and every task's notes. A queue whose live tasks alone
// exceed it is refused by name, not with a generic copy error.
func TestReviewTaskQueueSnapshotFitsTheBudgetWithoutBacklogAndArchiveBulk(t *testing.T) {
	pinHome(t)
	repo := t.TempDir()
	queue := filepath.Join(repo, ".agent", "tasks")
	made := map[string]bool{}
	write := func(rel string) {
		path := filepath.Join(queue, rel)
		if dir := filepath.Dir(path); !made[dir] {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			made[dir] = true
		}
		if err := os.WriteFile(path, []byte("fixture\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for i := range maxSourceCopyEntries / 2 {
		write(fmt.Sprintf("xx_backlog/idea/artifacts/%d.txt", i))
	}
	for i := range maxSourceCopyEntries / 2 {
		write(fmt.Sprintf("99_done/old/notes/%d.txt", i))
	}
	for _, rel := range []string{
		"10_in_progress/current/task.md", "10_in_progress/current/state.md",
		"99_done/old/task.md", "99_done/old/state.md", "99_done/old/log.md",
		"99_done/review-subject/task.md", "99_done/review-subject/state.md",
		"99_done/review-subject/notes/evidence.txt", "99_done/review-subject/artifacts/evidence.txt",
	} {
		write(rel)
	}
	mounts, snapshots, err := repoReadOnlyPathMounts(t.Context(), repo, "/workspace", []string{queue}, t.TempDir(), []string{"review-subject"})
	if err != nil || len(mounts) != 1 {
		t.Fatalf("a review over a queue whose bulk is backlog and archive = %v, %v; want it copied", mounts, err)
	}
	defer os.RemoveAll(snapshots[0])
	for _, rel := range []string{
		"10_in_progress/current/task.md", "10_in_progress/current/state.md",
		"99_done/old/task.md", "99_done/old/state.md", "99_done/old/log.md",
		"99_done/review-subject/task.md", "99_done/review-subject/notes/evidence.txt", "99_done/review-subject/artifacts/evidence.txt",
	} {
		if _, err := os.Stat(filepath.Join(mounts[0].Source, rel)); err != nil {
			t.Fatalf("review lost %s: %v", rel, err)
		}
	}
	for _, rel := range []string{"xx_backlog", "99_done/old/notes"} {
		if _, err := os.Lstat(filepath.Join(mounts[0].Source, rel)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("review copied bulk %s: %v", rel, err)
		}
	}

	for i := range maxSourceCopyEntries {
		write(fmt.Sprintf("10_in_progress/current/artifacts/%d.txt", i))
	}
	_, _, err = repoReadOnlyPathMounts(t.Context(), repo, "/workspace", []string{queue}, t.TempDir(), []string{"review-subject"})
	if err == nil || !strings.Contains(err.Error(), "task queue "+queue) || !strings.Contains(err.Error(), fmt.Sprint(maxSourceCopyEntries)) {
		t.Fatalf("a queue whose live tasks exceed the budget = %v; want a refusal naming the queue and the limit", err)
	}
}

func TestRepoReadOnlyPathMountsRejectEscapeAndSymlink(t *testing.T) {
	repo := t.TempDir()
	queue := filepath.Join(repo, ".agent", "tasks")
	if err := os.MkdirAll(filepath.Dir(queue), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, queue); err != nil {
		t.Fatal(err)
	}
	artifacts := t.TempDir()
	for _, path := range []string{outside, queue, repo} {
		if mounts, _, err := repoReadOnlyPathMounts(t.Context(), repo, "/workspace", []string{path}, artifacts, nil); err == nil || len(mounts) != 0 {
			t.Errorf("repoReadOnlyPathMounts(%q) = %#v, %v; want rejection", path, mounts, err)
		}
	}
}

func TestRepoReadOnlyPathMountsRejectAbsentDescendantWithoutCreatingIt(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	queue := filepath.Join(repo, ".agent", "tasks")
	mounts, _, err := repoReadOnlyPathMounts(t.Context(), repo, "/workspace", []string{queue}, t.TempDir(), nil)
	if err == nil || !strings.Contains(err.Error(), "create the configured task queue") {
		t.Fatalf("absent queue mounts = %#v, %v; want actionable rejection", mounts, err)
	}
	if _, statErr := os.Lstat(queue); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("read-only mount validation created the absent host queue")
	}
}

func TestRunProjectEnvAndIdentityWithoutHomes(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, project.File), []byte(
		"box:\n  env:\n    PGPORT: \"5432\"\n    PGHOST: db\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	runtimeCLI := filepath.Join(dir, "runtime")
	argsFile := filepath.Join(dir, "args")
	envCopy := filepath.Join(dir, "env")
	if err := os.WriteFile(runtimeCLI, []byte(`#!/bin/sh
printf '%s\n' "$*" > "$COOP_TEST_ARGS"
while [ "$#" -gt 0 ]; do
	if [ "$1" = --env-file ]; then
		shift
		cp "$1" "$COOP_TEST_ENV_COPY"
		break
	fi
	shift
done
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_TEST_ARGS", argsFile)
	t.Setenv("COOP_TEST_ENV_COPY", envCopy)
	cfg := &config.Config{
		ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none",
		ExtraRunArgs: []string{"-e", "COOP_BOX=0"},
	}
	spec := RunSpec{Image: "i", Repo: repo, Cmd: []string{"true"}, Batch: true, Quiet: true}
	if code, err := Run(cfg, runtime.Runtime{Name: runtimeCLI}, spec); err != nil || code != 0 {
		t.Fatalf("Run = %d, %v; want 0, nil", code, err)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	gotArgs := string(args)
	if !strings.Contains(gotArgs, "--env-file") {
		t.Fatalf("Homes=false project env did not reach the runtime:\n%s", gotArgs)
	}
	if i, j := strings.Index(gotArgs, "COOP_BOX=0"), strings.LastIndex(gotArgs, "COOP_BOX=1"); i < 0 || j < 0 || i >= j {
		t.Fatalf("co:op-owned box identity must override invocation args:\n%s", gotArgs)
	}
	env, err := os.ReadFile(envCopy)
	if err != nil {
		t.Fatal(err)
	}
	if string(env) != "PGHOST=db\nPGPORT=5432\n" {
		t.Errorf("project env = %q", env)
	}
}

func TestRunRejectsExtraEnvironmentFileThatRestoresOutOfScopeCredentials(t *testing.T) {
	configDir := t.TempDir()
	sharedEnv := filepath.Join(configDir, "env")
	if err := os.WriteFile(sharedEnv, []byte("ANTHROPIC_API_KEY=must-not-reenter\nNORMAL=value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{
		ConfigDir: configDir, HomeInBox: "/home/node", Egress: "none",
		ExtraRunArgs: []string{"--env-file", sharedEnv},
	}
	spec := RunSpec{
		Image: "i", Repo: t.TempDir(), Cmd: []string{"codex"}, Agent: "codex",
		AgentCommand: true, Homes: true, Batch: true, Quiet: true,
	}
	code, err := Run(cfg, recorderRuntime(t, recorder), spec)
	if code != -1 || err == nil || !strings.Contains(err.Error(), "not the scoped environment co:op prepared") {
		t.Fatalf("Run = (%d, %v), want the extra environment file refused", code, err)
	}
	if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("unscoped environment reached the runtime")
	}
}

func TestRunRepoReadOnlyHasNoWritableDescendants(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent", "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
	spec := RunSpec{
		Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"true"},
		RepoReadOnly: true, Batch: true, Quiet: true,
	}
	if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
		t.Fatalf("Run = %d, %v; want 0, nil", code, err)
	}
	args, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(args))
	if !slices.Contains(fields, repo+":/workspace:ro") {
		t.Fatalf("read-only repo mount missing from:\n%s", args)
	}
	for _, field := range fields {
		if strings.Contains(field, "/.agent/tasks:") {
			t.Fatalf("read-only run gained a nested task mount %q:\n%s", field, args)
		}
	}
}

// The loop clocks its provider from this signal, so it must land after ALL host setup and before
// the container — not at Run's entry, where the projection and network work below would be timed
// as provider silence.
func TestRunSignalsTheRuntimeLaunchAfterHostSetup(t *testing.T) {
	repo := t.TempDir()
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open"}
	signals := 0
	atLaunch := ""
	spec := RunSpec{
		Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"true"},
		Batch: true, Quiet: true, Network: true,
		OnRuntimeLaunch: func() {
			signals++
			data, err := os.ReadFile(recorder)
			if err != nil {
				t.Errorf("read runtime recorder at launch: %v", err)
			}
			atLaunch = string(data)
		},
	}
	if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
		t.Fatalf("Run = %d, %v; want 0, nil", code, err)
	}
	if signals != 1 {
		t.Fatalf("runtime launch signaled %d times, want exactly one", signals)
	}
	if !strings.Contains(atLaunch, "network inspect ") {
		t.Fatalf("launch was signaled before host network setup:\n%s", atLaunch)
	}
	if runInvocations(atLaunch) != 0 {
		t.Fatalf("launch was signaled after the container started:\n%s", atLaunch)
	}
	args, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	if runInvocations(string(args)) != 1 {
		t.Fatalf("run invocations = %d, want one:\n%s", runInvocations(string(args)), args)
	}
}

func TestRunPreservesSuccessfulProviderResultWhenActivityCleanupCannotBeProven(t *testing.T) {
	repo := t.TempDir()
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
	spec := RunSpec{
		Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"true"},
		Batch: true, Quiet: true, ActivityRepo: repo, ActivityKind: forkspace.ExecutionInteractive,
		OnRuntimeLaunch: func() {
			entries, err := os.ReadDir(filepath.Join(forkspace.StateDir(repo), "executions"))
			if err != nil || len(entries) != 1 {
				t.Fatalf("published activity = %v, err=%v", entries, err)
			}
			if err := os.WriteFile(filepath.Join(forkspace.StateDir(repo), "executions", entries[0].Name()), []byte("corrupt\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	}
	if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
		t.Fatalf("successful runtime result was rewritten by activity cleanup: code=%d err=%v", code, err)
	}
}

// runInvocations counts container launches in the recorder shim's log — one line per runtime
// invocation, so a `run ...` line is a started container and every probe line is not.
func runInvocations(recorded string) int {
	n := 0
	for _, line := range strings.Split(recorded, "\n") {
		if strings.HasPrefix(line, "run ") {
			n++
		}
	}
	return n
}

// TestCtxStep: a nil or live Ctx never fails a step (the ordinary run, and every caller but the
// loop, since only the loop ever sets RunSpec.Ctx); a canceled one fails naming the step, wrapping
// the underlying ctx.Err() so errors.Is(err, context.Canceled) still holds through the wrapper.
func TestCtxStep(t *testing.T) {
	var unset context.Context // the ordinary run's RunSpec.Ctx: a typed nil, not a bare literal (SA1012)
	if err := ctxStep(unset, "anything"); err != nil {
		t.Errorf("nil Ctx must never fail a step, got %v", err)
	}
	if err := ctxStep(context.Background(), "anything"); err != nil {
		t.Errorf("a live Ctx must never fail a step, got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := ctxStep(ctx, "sibling services")
	if err == nil || !strings.Contains(err.Error(), "sibling services") {
		t.Fatalf("canceled Ctx = %v, want an error naming the step", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("canceled Ctx error must still satisfy errors.Is(context.Canceled): %v", err)
	}
}

// TestRunAbortsBeforeFirstPhaseWhenCtxAlreadyCanceled: a Ctx canceled before Run is even called
// (the loop's second Ctrl-C landing between iterations) must abort before any host work starts —
// same error shape as a mid-setup cancellation, never signaling OnRuntimeLaunch or touching the
// runtime at all.
func TestRunAbortsBeforeFirstPhaseWhenCtxAlreadyCanceled(t *testing.T) {
	repo := t.TempDir()
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	launches := 0
	spec := RunSpec{
		Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"true"},
		Batch: true, Quiet: true, Ctx: ctx,
		OnRuntimeLaunch: func() { launches++ },
	}
	code, err := Run(cfg, recorderRuntime(t, recorder), spec)
	if code != -1 || err == nil || !strings.Contains(err.Error(), "filesystem projection") {
		t.Fatalf("Run = (%d, %v), want -1 naming the first phase (filesystem projection)", code, err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("abort error must still satisfy errors.Is(context.Canceled): %v", err)
	}
	if launches != 0 {
		t.Errorf("an aborted setup must never signal OnRuntimeLaunch, got %d signal(s)", launches)
	}
	if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("an already-canceled Ctx must abort before any runtime call; recorder error = %v", statErr)
	}
}

// TestRunAbortsAtNextBoundaryOnMidSetupCancelAndCleansUpArtifacts: a Ctx canceled WHILE the
// filesystem-projection phase is still writing composition artifacts (a Ctrl-C racing that work)
// is not caught mid-phase — the phase runs to completion, exactly like every declared-artifact
// failure already stops before the provider (TestRunDeclaredCompositionArtifactFailuresStopBefore
// Provider) — and the abort lands at the NEXT boundary (sibling services), naming it. Every
// composition artifact the phase created is still removed: the accumulated defer cleanup
// (tmpFiles/tmpDirs at the top of runWithCompositionArtifacts) runs on this early return exactly
// as it does on any other, since it closes over the slices by reference, not their value at
// registration time.
func TestRunAbortsAtNextBoundaryOnMidSetupCancelAndCleansUpArtifacts(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	ctx, cancel := context.WithCancel(context.Background())
	launches := 0
	spec := RunSpec{
		Image: "i", Cmd: []string{"true"}, Agent: "claude", Homes: true, Batch: true, Quiet: true,
		ConsultLead: "claude", Repo: t.TempDir(), Ctx: ctx,
		OnRuntimeLaunch: func() { launches++ },
	}
	artifacts := defaultCompositionArtifactOps()
	var created []string
	canceled := false
	artifacts.writeFile = func(_, content string) (string, error) {
		if !canceled {
			canceled = true
			cancel() // a Ctrl-C racing in mid-phase — the write below still completes normally
		}
		path, err := writeTempFile("", content)
		if err == nil {
			created = append(created, path)
		}
		return path, err
	}

	code, err := runWithCompositionArtifacts(cfg, recorderRuntime(t, recorder), spec, artifacts)
	if code != -1 || err == nil || !strings.Contains(err.Error(), "sibling services") {
		t.Fatalf("Run = (%d, %v), want -1 naming the NEXT boundary (sibling services), not the phase already in flight", code, err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("abort error must still satisfy errors.Is(context.Canceled): %v", err)
	}
	if launches != 0 {
		t.Errorf("an aborted setup must never signal OnRuntimeLaunch, got %d signal(s)", launches)
	}
	if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("a mid-projection cancellation must abort before any runtime call; recorder error = %v", statErr)
	}
	if len(created) == 0 {
		t.Fatal("test setup did not exercise any artifacts.writeFile call")
	}
	for _, path := range created {
		if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("temporary composition artifact %s was not removed after the aborted setup; stat error = %v", path, statErr)
		}
	}
}

func TestRunUsesTrustedPolicyRepo(t *testing.T) {
	repo, policyRepo := t.TempDir(), t.TempDir()
	for dir, egress := range map[string]string{repo: "open", policyRepo: "offline"} {
		if err := os.MkdirAll(filepath.Join(dir, ".agent"), 0o755); err != nil {
			t.Fatal(err)
		}
		data := "box:\n  egress: " + egress + "\nreview:\n  env:\n    CHECK_MODE: " + egress + "\n"
		if err := os.WriteFile(filepath.Join(dir, project.File), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open"}
	spec := RunSpec{
		Image: "i", Repo: repo, PolicyRepo: policyRepo, Workdir: "/workspace", Cmd: []string{"true"},
		Batch: true, Quiet: true,
	}
	if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
		t.Fatalf("Run = %d, %v; want 0, nil", code, err)
	}
	args, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	if !containsSeq(strings.Fields(string(args)), []string{"--network", "none"}) {
		t.Fatalf("trusted policy repo's egress:offline missing from:\n%s", args)
	}
	if strings.Contains(string(args), "CHECK_MODE=") {
		t.Fatalf("ordinary launch got a review variable:\n%s", args)
	}
	spec.Review = true
	if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
		t.Fatalf("review = %d, %v", code, err)
	}
	args, err = os.ReadFile(recorder)
	if err != nil || !strings.Contains(string(args), "CHECK_MODE=offline") || strings.Contains(string(args), "CHECK_MODE=open") {
		t.Fatalf("review must use the policy repository's environment: %v\n%s", err, args)
	}

	// A broken edit to the policy must not fall back to either the candidate or the host's open default.
	for _, invalid := range []string{
		"box: [invalid]\n",
		"box:\n  env:\n    COOP_BOX: disabled\n",
		"review:\n  env:\n    COOP_REVIEW: disabled\n",
		"box:\n  private: [../outside]\n",
	} {
		if err := os.WriteFile(filepath.Join(policyRepo, project.File), []byte(invalid), 0o644); err != nil {
			t.Fatal(err)
		}
		output := filepath.Join(t.TempDir(), "args")
		if code, err := Run(cfg, recorderRuntime(t, output), spec); code != -1 || err == nil || !strings.Contains(err.Error(), project.File) {
			t.Fatalf("invalid policy %q gave %d, %v", invalid, code, err)
		}
		if _, err := os.Stat(output); !os.IsNotExist(err) {
			t.Fatalf("invalid policy %q reached the runtime: %v", invalid, err)
		}
	}
}

func TestControllerJobRunIgnoresRepositoryBoxSettings(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	// This would fail project.Load and could otherwise alter network, env, services, and limits.
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte("box: [not a box]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte("services:\n  database:\n    image: postgres:18\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open", AutoUp: true, ServicesNet: "shared-services"}
	spec := RunSpec{Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"true"},
		Batch: true, Quiet: true, ControllerJob: true, Serve: true, Network: true, Cache: true}
	if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
		t.Fatalf("controller job Run = %d, %v", code, err)
	}
	args, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"shared-services", "up -d", "coop-cache", "postgres:18", "--publish"} {
		if strings.Contains(string(args), forbidden) {
			t.Fatalf("controller job inherited repository/host setting %q: %s", forbidden, args)
		}
	}
}

func TestRunAppliesTrustedReviewEnvironment(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	projectFile := "review:\n  env:\n    CI: \"1\"\n    DATABASE_URL: postgres://postgres@db/test\n"
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte(projectFile), 0o644); err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
	spec := RunSpec{
		Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"true"},
		Review: true, Batch: true, Quiet: true,
	}
	if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
		t.Fatalf("Run = %d, %v; want 0, nil", code, err)
	}
	data, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	args := string(data)
	for _, want := range []string{"COOP_REVIEW=1", "CI=1", "DATABASE_URL=postgres://postgres@db/test"} {
		if !strings.Contains(args, want) {
			t.Fatalf("review environment %q missing from:\n%s", want, args)
		}
	}
}

func TestFormatCorrectionOmitsReviewSetupAndRepository(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	projectFile := "review:\n  compose: review-compose.yml\n  env:\n    CORRECTION_MUST_NOT_SEE: project\n"
	if err := os.WriteFile(filepath.Join(repo, ".agent", "project.yaml"), []byte(projectFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "review-compose.yml"), []byte("services:\n  db:\n    image: postgres:18\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{
		ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open", AutoUp: true,
		Cache: true, ServicesNet: "ordinary-shared-network",
	}
	spec := RunSpec{
		Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"claude", "-p", "correct"},
		Agent: "claude", AgentCommand: true, Homes: true, Batch: true, Review: true,
		RepoReadOnly: true, Network: true, Cache: true, LoopPresentation: true, FormatCorrection: true,
	}
	if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
		t.Fatalf("Run = %d, %v; want 0, nil", code, err)
	}
	data, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	args := string(data)
	for _, forbidden := range []string{repo + ":/workspace", "up -d", "COOP_REVIEW=1", "CORRECTION_MUST_NOT_SEE", "coop-cache", "ordinary-shared-network"} {
		if strings.Contains(args, forbidden) {
			t.Fatalf("format correction retained %q:\n%s", forbidden, args)
		}
	}
	foundEmptyWorkspace := false
	for _, field := range strings.Fields(args) {
		if strings.HasSuffix(field, ":/workspace:ro") {
			foundEmptyWorkspace = true
		}
	}
	if !foundEmptyWorkspace || runInvocations(args) != 1 {
		t.Fatalf("format correction did not launch once with an empty read-only workspace:\n%s", args)
	}
}

func TestRunReviewDoesNotRepeatWorkerServiceStartup(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(repo, ".agent", "project.yaml"),
		[]byte("review:\n  compose: review-compose.yml\n"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(repo, "review-compose.yml"),
		[]byte("services:\n  db:\n    image: postgres:18\n"),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{
		ConfigDir: t.TempDir(), HomeInBox: "/home/node",
		Egress: "open", AutoUp: true, ServicesNet: "ordinary-shared-network",
	}
	spec := RunSpec{
		Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"true"},
		Review: true, Network: true, Batch: true, Quiet: true,
	}
	if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
		t.Fatalf("Run = %d, %v; want 0, nil", code, err)
	}
	data, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	args := string(data)
	if strings.Contains(args, "up -d --wait") || strings.Contains(args, "down --remove-orphans") {
		t.Fatalf("review repeated worker service lifecycle:\n%s", args)
	}
	reviewNetwork := ComposeProject(repo) + "_default"
	if !containsSeq(strings.Fields(args), []string{"--network", reviewNetwork}) {
		t.Fatalf("review box did not join its disposable service network %q:\n%s", reviewNetwork, args)
	}
	if containsSeq(strings.Fields(args), []string{"--network", cfg.ServicesNet}) {
		t.Fatalf("review box joined the ordinary shared-services network:\n%s", args)
	}
}

func TestRunKeepsGeneratedGitMountsOutOfConfigHome(t *testing.T) {
	repo := t.TempDir()
	ignore := filepath.Join(t.TempDir(), "global-ignore")
	if err := os.WriteFile(ignore, []byte(".DS_Store\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte("[core]\n\texcludesFile = "+ignore+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "system"))

	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open"}
	spec := RunSpec{
		Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"true"}, Agent: "claude",
		Homes: true, Batch: true, Quiet: true,
	}
	if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
		t.Fatalf("Run = %d, %v; want 0, nil", code, err)
	}
	data, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	args := string(data)
	for _, target := range []string{"/home/node/.coop-git-hooks", "/home/node/.coop-gitignore"} {
		if !strings.Contains(args, ":"+target+":ro") {
			t.Errorf("generated Git mount %q missing from:\n%s", target, args)
		}
	}
	if strings.Contains(args, ":/home/node/.config/") {
		t.Fatalf("generated mount would make Docker create a root-owned config parent:\n%s", args)
	}
}

func TestRunMountsCompanionRepositoriesReadOnly(t *testing.T) {
	repo := t.TempDir()
	companion := t.TempDir()
	companion, err := filepath.EvalSymlinks(companion)
	if err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{
		ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open",
	}
	spec := RunSpec{
		Image: "i", Repo: repo, Workdir: "/workspace",
		Cmd: []string{"true"}, Batch: true, Quiet: true,
		CompanionRepositories: []CompanionRepository{{
			Name: "topology", HostPath: companion,
			BaseCommit: strings.Repeat("a", 40),
		}},
	}
	if code, err := Run(
		cfg, recorderRuntime(t, recorder), spec,
	); err != nil || code != 0 {
		t.Fatalf("Run = %d, %v; want 0, nil", code, err)
	}
	data, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	args := string(data)
	if !strings.Contains(
		args, companion+":/coop/repositories/topology:ro",
	) {
		t.Fatalf("companion read-only mount missing from:\n%s", args)
	}
	if !strings.Contains(args, "COOP_COMPANION_REPOSITORIES_JSON=") ||
		!strings.Contains(args, `"path":"/coop/repositories/topology"`) {
		t.Fatalf("companion environment missing from:\n%s", args)
	}
}

func TestAssembleArgsMinimal(t *testing.T) {
	cfg := &config.Config{
		HomeInBox: "/home/node",
		ConfigDir: t.TempDir(), // empty: no env/instructions/mcp
		Egress:    "open",      // the production default (config.Load); else the box fails closed to --network none
	}
	home := filepath.Join(cfg.ConfigDir, "claude", "native-homes", "default", "repo", "home")
	cfg = cfg.WithNativeHomes(map[string]string{"claude": home})
	spec := RunSpec{Image: "coop-box", Repo: "/repo", Cmd: []string{"claude"}, Agent: "claude", Homes: true}
	mounts := []Mount{{Kind: Bind, Source: "/repo", Target: "/workspace"}}
	t.Setenv("TZ", "America/Merida") // pin hostTimezone so the exact-args check is machine-independent

	// A plain `coop claude` mounts only its own credential home — never the Codex/Antigravity ones.
	got := assembleArgs(cfg, true, spec, mounts, "/tmp/decoy", "/tmp/decoydir", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	want := []string{
		"run", "--rm", "--init",
		"-e", "TZ=America/Merida",
		"-v", "/repo:/workspace",
		"--mount", networkMount("bind", home, "/home/node/.claude", false),
		"-e", "COOP_PRIMARY=claude",
		"-e", "CLAUDE_CONFIG_DIR=/home/node/.claude",
		"-e", "CLAUDE_CODE_SUBPROCESS_ENV_SCRUB=0",
		"-e", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"-e", "DISABLE_UPDATES=1",
		"-e", "CODEX_SQLITE_HOME=/home/node/.codex-state", // every agent's BoxEnv is exported (inert here)
		"-e", "GROK_TELEMETRY_ENABLED=false",
		"-e", "GROK_FOLDER_TRUST=0",
		"-e", "GROK_DISABLE_AUTOUPDATER=1",
		"-e", "COOP_CONFIG_PUBLICATION=",
		"--label", "coop=box",
		// Every box records the host process supervising it (see TestAssembleArgsSupervisorLabel).
		"--label", "coop.host=" + supervisorLabelValue(workspaceScope("/repo"), os.Getpid()),
		"-e", "COOP_BOX=1",
		"-w", "/workspace", "coop-box", "claude",
	}
	if !slices.Equal(got, want) {
		t.Errorf("assembleArgs minimal:\n got %v\nwant %v", got, want)
	}
}

// A fully featured launch keeps its profile byte for byte: limits pass through, a decoy and every
// generated file mount read-only, the run carries its labels, and the cache volumes are named for
// the native host identity.
func TestAssembleArgsFullLaunchGolden(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: dir, BaseImage: "coop-box", MCPFile: filepath.Join(dir, "mcp.json"), MCPInBox: "/home/node/.mcp.json", Egress: "open", ConsultTimeout: "30"}
	home := filepath.Join(dir, "claude", "native-homes", "default", "repo", "home")
	cfg = cfg.WithNativeHomes(map[string]string{"claude": home})
	t.Setenv("TZ", "America/Merida")
	t.Setenv("COLORTERM", "")
	spec := RunSpec{Image: "coop-box", Repo: "/repo", Cmd: []string{"claude"}, Agent: "claude", Homes: true, Cache: true, Network: true, Serve: true, RunID: "run-1", SuperviseDescendants: true, ExtraArgs: []string{"-e", "X=1"}, claudeMCPFile: cfg.MCPFile, cacheVolume: "coop-cache-repo-12345678"}
	mounts := []Mount{{Kind: Bind, Source: "/repo", Target: "/workspace"}, {Kind: Decoy, Target: "/workspace/.env"}}
	got := assembleArgs(cfg, true, spec, mounts, "/d", "/dd", "/workspace", ttyInteractive, true,
		[]extraMount{{"/tmp/g", "/home/node/.gemini/config/mcp_config.json"}}, []extraMount{{"/tmp/c", "/home/node/.claude/CLAUDE.md"}},
		[]extraMount{{"/tmp/gc", "/home/node/.gitconfig"}}, []extraMount{{"/tmp/i", "/home/node/.codex/AGENTS.md"}},
		[]extraMount{{"/tmp/s", "/home/node/.claude/skills"}}, "coop-repo_default", filepath.Join(dir, "env"), "--cap-drop", "ALL")
	want := []string{
		"run", "--rm", "--init",
		"-it", "-e", "TERM",
		"-e", "TZ=America/Merida",
		"--cap-drop", "ALL",
		"-v", "/repo:/workspace",
		"-v", "/d:/workspace/.env:ro",
		"--mount", networkMount("bind", home, "/home/node/.claude", false),
		"-v", "/tmp/s:/home/node/.claude/skills",
		"-e", "COOP_PRIMARY=claude",
		"-e", "CLAUDE_CONFIG_DIR=/home/node/.claude",
		"-e", "CLAUDE_CODE_SUBPROCESS_ENV_SCRUB=0",
		"-e", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"-e", "DISABLE_UPDATES=1",
		"-e", "CODEX_SQLITE_HOME=/home/node/.codex-state",
		"-e", "GROK_TELEMETRY_ENABLED=false",
		"-e", "GROK_FOLDER_TRUST=0",
		"-e", "GROK_DISABLE_AUTOUPDATER=1",
		"-e", "COOP_CONSULT_TIMEOUT=30",
		"-v", "/tmp/i:/home/node/.codex/AGENTS.md:ro",
		"-v", "/tmp/c:/home/node/.claude/CLAUDE.md:ro",
		"-v", "/tmp/gc:/home/node/.gitconfig:ro",
		"-v", cfg.MCPFile + ":/home/node/.mcp.json:ro",
		"-v", "/tmp/g:/home/node/.gemini/config/mcp_config.json:ro",
		"--env-file", filepath.Join(dir, "env"),
		"-e", "X=1",
		"-e", "COOP_CONFIG_PUBLICATION=",
		"--label", "coop=box",
		"--label", "coop.host=" + supervisorLabelValue(workspaceScope("/repo"), os.Getpid()),
		"--label", "coop.run=run-1",
		"-e", "COOP_BOX=1",
		"-e", "COOP_SUPERVISE_DESCENDANTS=1",
		"--network", "coop-repo_default",
		"-v", "coop-cache-repo-12345678:/home/node/.cache",
		"-w", "/workspace", "coop-box", "claude",
	}
	if !slices.Equal(got, want) {
		t.Errorf("full launch:\n got %q\nwant %q", got, want)
	}
}

func TestAssembleArgsEvalWebToolPolicy(t *testing.T) {
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir()}
	spec := RunSpec{Image: "coop-box", Agent: "codex", Homes: true}
	for _, enabled := range []bool{false, true} {
		cfg.EvalDisableWebTools = enabled
		args := assembleArgs(cfg, true, spec, nil, "", "", "/app", ttyNone, false, nil, nil, nil, nil, nil, "", "")
		if slices.Contains(args, "COOP_EVAL_DISABLE_WEB_TOOLS=1") != enabled {
			t.Fatalf("policy %t was not carried to role launches: %v", enabled, args)
		}
	}
}

func TestAssembleArgsInitProcess(t *testing.T) {
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir()}
	args := func(initProcess bool) []string {
		return assembleArgs(cfg, initProcess, RunSpec{Image: "i", Repo: "/r"},
			[]Mount{{Kind: Bind, Source: "/r", Target: "/workspace"}},
			"/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	}
	if got := strings.Count(strings.Join(args(true), " "), "--init"); got != 1 {
		t.Errorf("Docker run must contain one --init, got %d", got)
	}
	if slices.Contains(args(false), "--init") {
		t.Error("a runtime without the verified init contract received --init")
	}
}

func TestAssembleArgsDescendantSupervisionIsOptIn(t *testing.T) {
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir()}
	mounts := []Mount{{Kind: Bind, Source: "/r", Target: "/workspace"}}
	plain := assembleArgs(cfg, true, RunSpec{Image: "i", Repo: "/r"}, mounts, "/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	supervised := assembleArgs(cfg, true, RunSpec{Image: "i", Repo: "/r", SuperviseDescendants: true}, mounts, "/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	if slices.Contains(plain, "COOP_SUPERVISE_DESCENDANTS=1") {
		t.Fatal("ordinary and interactive boxes must retain the exec entrypoint contract")
	}
	if !containsSeq(supervised, []string{"-e", "COOP_SUPERVISE_DESCENDANTS=1"}) {
		t.Fatalf("supervised run omitted entrypoint opt-in: %v", supervised)
	}
}

// TestAssembleArgsHostTimezone: every box (any mode, Homes or not) carries the host's
// timezone, so in-box agents render clock times ("try again at 4:28 PM") on the host's
// wall clock — coop parses that prose back host-local when scheduling a rate-limit wait.
func TestAssembleArgsHostTimezone(t *testing.T) {
	t.Setenv("TZ", "Europe/Kyiv")
	if got := hostTimezone(); got != "Europe/Kyiv" {
		t.Fatalf("hostTimezone must honor $TZ first, got %q", got)
	}
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir()}
	got := assembleArgs(cfg, true, RunSpec{Image: "i", Repo: "/r"}, []Mount{{Kind: Bind, Source: "/r", Target: "/workspace"}},
		"/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	if !containsSeq(got, []string{"-e", "TZ=Europe/Kyiv"}) {
		t.Errorf("box args must carry the host timezone: %v", got)
	}
}

func TestBoxEnvironmentTimezoneWinsOverTheHosts(t *testing.T) {
	t.Setenv("TZ", "Europe/Kyiv")
	envFile := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(envFile, []byte("TZ=UTC\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir()}
	args := assembleArgs(cfg, true, RunSpec{Image: "i", Repo: "/r", ControllerJob: true},
		[]Mount{{Kind: Bind, Source: "/r", Target: "/workspace"}},
		"/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", envFile)
	if !containsSeq(args, []string{"--env-file", envFile}) || containsSeq(args, []string{"-e", "TZ=Europe/Kyiv"}) {
		t.Fatalf("controller job work timezone was overwritten: %v", args)
	}
	local := assembleArgs(cfg, true, RunSpec{Image: "i", Repo: "/r"},
		[]Mount{{Kind: Bind, Source: "/r", Target: "/workspace"}},
		"/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", envFile)
	if !containsSeq(local, []string{"--env-file", envFile}) || slices.ContainsFunc(local, func(arg string) bool { return strings.HasPrefix(arg, "TZ=") }) {
		t.Fatalf("the box.env timezone was overwritten: %v", local)
	}
	if err := os.WriteFile(envFile, []byte("PGHOST=db\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := assembleArgs(cfg, true, RunSpec{Image: "i", Repo: "/r"},
		[]Mount{{Kind: Bind, Source: "/r", Target: "/workspace"}},
		"/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", envFile)
	if !containsSeq(other, []string{"-e", "TZ=Europe/Kyiv"}) {
		t.Fatalf("a box with no TZ of its own lost the host timezone: %v", other)
	}
}

// A clock time an agent printed is read in the zone its box ran in: agents/env over box.env, as the
// box gets them, else the host's. A box without the agent homes gets no agents/env, and an unknown
// name is UTC in the box. So is "Local", which only Go reads as this computer's zone.
func TestTimezoneIsTheOneTheBoxRunsIn(t *testing.T) {
	repo := t.TempDir()
	cfg := &config.Config{ConfigDir: t.TempDir(), Homes: true}
	if got := Timezone(cfg, repo); got != time.Local {
		t.Fatalf("no TZ set = %v, want the host's", got)
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	project := filepath.Join(repo, ".agent", "project.yaml")
	write(project, "box:\n  env:\n    TZ: Asia/Tokyo\n")
	if got := Timezone(cfg, repo); got.String() != "Asia/Tokyo" {
		t.Fatalf("box.env TZ = %v", got)
	}
	write(cfg.EnvFile(), "TZ=America/Merida\n")
	if got := Timezone(cfg, repo); got.String() != "America/Merida" {
		t.Fatalf("agents/env TZ over box.env = %v", got)
	}
	cfg.Homes = false
	if got := Timezone(cfg, repo); got.String() != "Asia/Tokyo" {
		t.Fatalf("a box without the agent homes = %v, want box.env's TZ", got)
	}
	cfg.Homes = true
	for _, name := range []string{"../../etc/passwd", "Local"} {
		write(cfg.EnvFile(), "TZ="+name+"\n")
		if got := Timezone(cfg, repo); got != time.UTC {
			t.Fatalf("TZ=%s = %v, want UTC", name, got)
		}
	}
	if got := JobTimezone(map[string]string{"TZ": "Local"}, nil); got != time.UTC {
		t.Fatalf("a job's TZ=Local = %v, want UTC", got)
	}
}

func TestAssembleArgsInteractiveTTY(t *testing.T) {
	t.Setenv("COLORTERM", "truecolor")
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir()}
	got := assembleArgs(cfg, true, RunSpec{Image: "i", Repo: "/r"}, []Mount{{Kind: Bind, Source: "/r", Target: "/workspace"}},
		"/d", "/dd", "/workspace", ttyInteractive, false, nil, nil, nil, nil, nil, "", "")
	if !slices.Contains(got, "-it") {
		t.Errorf("interactive run should pass -it: %v", got)
	}
	if !containsSeq(got, []string{"-e", "TERM"}) {
		t.Errorf("interactive run should propagate TERM for color: %v", got)
	}
	if !containsSeq(got, []string{"-e", "COLORTERM=truecolor"}) {
		t.Errorf("interactive run should propagate COLORTERM for true color: %v", got)
	}
}

// Piped input attaches stdin without a tty: a tty would mangle the bytes and refuse a non-terminal.
func TestAssembleArgsStdinOnly(t *testing.T) {
	t.Setenv("COLORTERM", "truecolor")
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir()}
	got := assembleArgs(cfg, true, RunSpec{Image: "i", Repo: "/r", Cmd: []string{"wc", "-l"}}, []Mount{{Kind: Bind, Source: "/r", Target: "/workspace"}},
		"/d", "/dd", "/workspace", ttyStdinOnly, false, nil, nil, nil, nil, nil, "", "")
	if !slices.Contains(got, "-i") || slices.Contains(got, "-it") || slices.Contains(got, "-t") || slices.Contains(got, "TERM") || slices.Contains(got, "COLORTERM=truecolor") {
		t.Errorf("stdin-only run should pass -i alone: %v", got)
	}
}

func TestAssembleArgsWiresHomesEnvInstructionsMCP(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "env"), []byte("X=1"), 0o644)
	os.WriteFile(filepath.Join(dir, "INSTRUCTIONS.md"), []byte("hi"), 0o644)
	os.WriteFile(filepath.Join(dir, "mcp.json"), []byte("{}"), 0o644)
	cfg := &config.Config{
		HomeInBox: "/home/node",
		ConfigDir: dir,
		MCPFile:   filepath.Join(dir, "mcp.json"),
		MCPInBox:  "/home/node/.mcp.json",
		Egress:    "open", // production default; required for the services-net join below
	}
	spec := RunSpec{Image: "i", Repo: "/r", Agent: "claude", Homes: true, Network: true, Cache: true, claudeMCPFile: filepath.Join(dir, "claude-mcp.json"), cacheVolume: "coop-cache-r-12345678"}
	mcpMounts := []extraMount{{"/tmp/g", "/home/node/.gemini/config/mcp_config.json"}}
	gitMounts := []extraMount{{"/tmp/gc", "/home/node/.gitconfig"}}
	instructionMounts := []extraMount{{filepath.Join(dir, "INSTRUCTIONS.md"), "/home/node/.claude/CLAUDE.md"}}

	got := assembleArgs(cfg, true, spec, []Mount{{Kind: Bind, Source: "/r", Target: "/workspace"}},
		"/d", "/dd", "/workspace", ttyNone, true, mcpMounts, nil, gitMounts, instructionMounts, nil, "coop-r_default", filepath.Join(dir, "env"))
	joined := slices.Clone(got)

	mustContain := func(seq ...string) {
		t.Helper()
		if !containsSeq(joined, seq) {
			t.Errorf("args missing %v in:\n%v", seq, joined)
		}
	}
	mustContain("-e", "CLAUDE_CONFIG_DIR=/home/node/.claude")
	mustContain("-e", "CLAUDE_CODE_SUBPROCESS_ENV_SCRUB=0")
	mustContain("-e", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "-e", "DISABLE_UPDATES=1")
	mustContain("-e", "GROK_TELEMETRY_ENABLED=false")
	mustContain("-e", "GROK_FOLDER_TRUST=0")
	mustContain("-e", "GROK_DISABLE_AUTOUPDATER=1")
	mustContain("--env-file", filepath.Join(dir, "env"))
	mustContain("-v", filepath.Join(dir, "INSTRUCTIONS.md")+":/home/node/.claude/CLAUDE.md:ro")
	mustContain("-v", spec.claudeMCPFile+":/home/node/.mcp.json:ro")
	mustContain("-v", "/tmp/g:/home/node/.gemini/config/mcp_config.json:ro")
	mustContain("-v", "/tmp/gc:/home/node/.gitconfig:ro")
	mustContain("--network", "coop-r_default")
	mustContain("-v", "coop-cache-r-12345678:/home/node/.cache")
}

func TestRunProjectsSharedMCPForNestedClaudeCommandsOnly(t *testing.T) {
	configDir := t.TempDir()
	mcpFile := filepath.Join(configDir, "mcp.json")
	if err := os.WriteFile(mcpFile, []byte(`{"mcpServers":{"shared":{"command":"true"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "env"), []byte("COOP_CLAUDE_MCP_CONFIG=/tmp/untrusted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	seedCanonicalFixture(t, &config.Config{ConfigDir: configDir}, "claude", "default")
	newConfig := func() *config.Config {
		return &config.Config{
			ConfigDir: configDir, HomeInBox: "/home/node", MCPFile: mcpFile,
			MCPInBox: "/home/node/.mcp.json", Egress: "none",
		}
	}
	rolePreset := &preset.Preset{Name: "nested", LeadTargets: []agents.Target{{Provider: "codex"}}, Roles: []preset.Role{{
		Name: "fast", Mode: preset.ModeDelegate, Targets: []agents.Target{{Provider: "claude"}},
	}}}
	tests := []struct {
		name       string
		spec       RunSpec
		wantNested bool
	}{
		{
			name: "explicit peer",
			spec: RunSpec{Image: "i", Repo: t.TempDir(), Cmd: []string{"codex"}, Agent: "codex",
				AgentCommand: true, Homes: true, Batch: true, Quiet: true, ConsultLead: "codex",
				Peers: []agents.Target{{Provider: "claude"}}},
			wantNested: true,
		},
		{
			name: "preset role",
			spec: RunSpec{Image: "i", Repo: t.TempDir(), Cmd: []string{"codex"}, Agent: "codex",
				AgentCommand: true, Homes: true, Batch: true, Quiet: true, ConsultLead: "codex",
				Preset: rolePreset},
			wantNested: true,
		},
		{
			name: "plain Claude ACP",
			spec: RunSpec{Image: "i", Repo: t.TempDir(), Cmd: []string{"claude-agent-acp"}, Agent: "claude",
				Homes: true, Batch: true, Quiet: true, ForceNoTTY: true},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorder := filepath.Join(t.TempDir(), "runtime-args")
			if code, err := Run(newConfig(), recorderRuntime(t, recorder), tc.spec); err != nil || code != 0 {
				t.Fatalf("Run = (%d, %v), want success", code, err)
			}
			args, err := os.ReadFile(recorder)
			if err != nil {
				t.Fatal(err)
			}
			text := string(args)
			hasMount := strings.Contains(text, ":/home/node/.mcp.json:ro")
			hasEnv := strings.Contains(text, "COOP_CLAUDE_MCP_CONFIG=/home/node/.mcp.json")
			if hasMount != tc.wantNested || hasEnv != tc.wantNested {
				t.Errorf("nested MCP projection = (mount %v, env %v), want both %v:\n%s", hasMount, hasEnv, tc.wantNested, text)
			}
			if tc.wantNested {
				fields := strings.Fields(text)
				envFileAt := slices.Index(fields, "--env-file")
				trustedAt := slices.Index(fields, "COOP_CLAUDE_MCP_CONFIG=/home/node/.mcp.json")
				if envFileAt < 0 || trustedAt < 0 || trustedAt < envFileAt {
					t.Errorf("trusted nested MCP env must follow the user env file: %v", fields)
				}
			}
		})
	}
}

func TestRunRejectsAmbiguousMCPBeforeRuntime(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "case-insensitive duplicate headers",
			body: `{"mcpServers":{"dupe":{"url":"https://example.test/mcp","headers":{"X-Api-Key":"one","x-api-key":"two"}}}}`,
			want: "duplicate case-insensitive headers",
		},
		{
			name: "competing authorization sources",
			body: `{"mcpServers":{"auth":{"url":"https://example.test/mcp","headers":{"Authorization":"Bearer inline"},"bearer_token_env_var":"TOKEN"}}}`,
			want: "one Authorization source",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			configDir := t.TempDir()
			mcpFile := filepath.Join(configDir, "mcp.json")
			if err := os.WriteFile(mcpFile, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{
				ConfigDir: configDir,
				HomeInBox: "/home/node",
				MCPFile:   mcpFile,
				MCPInBox:  "/home/node/.mcp.json",
				Egress:    "none",
			}
			recorder := filepath.Join(t.TempDir(), "runtime-args")
			spec := RunSpec{
				Image: "i", Repo: t.TempDir(), Cmd: []string{"claude"}, Agent: "claude",
				AgentCommand: true, Homes: true, Batch: true, Quiet: true,
			}
			code, err := Run(cfg, recorderRuntime(t, recorder), spec)
			if code != -1 || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Run = (%d, %v), want -1 with %q", code, err, tc.want)
			}
			if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("ambiguous MCP reached the runtime; recorder error = %v", statErr)
			}
		})
	}
}

func TestRunRejectsAlternateNativeMCPBeforeHomeMutation(t *testing.T) {
	tests := []struct {
		name, agent string
		peers       []agents.Target
		configs     map[string]string
		wantAgent   string
	}{
		{
			name: "codex direct", agent: "codex", wantAgent: "codex",
			configs: map[string]string{"codex": `mcp_servers.stale.command = "gone"`},
		},
		{
			name: "grok direct", agent: "grok", wantAgent: "grok",
			configs: map[string]string{"grok": `mcp_servers = { stale = { command = "gone" } }`},
		},
		{
			name: "later grok peer cannot leak earlier codex defaults", agent: "codex", wantAgent: "grok",
			peers: []agents.Target{{Provider: "grok"}},
			configs: map[string]string{
				"codex": "model = \"o3\"\n",
				"grok":  `"mcp_servers".stale.command = "gone"`,
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			configDir := t.TempDir()
			mcpFile := filepath.Join(t.TempDir(), "mcp.json")
			if err := os.WriteFile(mcpFile, []byte(`{"mcpServers":{"shared":{"command":"true"}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{ConfigDir: configDir, HomeInBox: "/home/node", MCPFile: mcpFile, MCPInBox: "/home/node/.mcp.json", Egress: "none"}
			repo := t.TempDir()
			paths := map[string]string{}
			for agent, body := range tc.configs {
				path := filepath.Join(scopedFixtureHome(t, cfg, agent, repo, false), "config.toml")
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				paths[agent] = path
			}
			recorder := filepath.Join(t.TempDir(), "runtime-args")
			spec := RunSpec{Image: "i", Repo: repo, Cmd: []string{"true"}, Agent: tc.agent, AgentCommand: true, Homes: true, Batch: true, Quiet: true, Peers: tc.peers}
			code, err := Run(cfg, recorderRuntime(t, recorder), spec)
			if code != -1 || err == nil || !strings.Contains(err.Error(), "assemble MCP config for "+tc.wantAgent) || !strings.Contains(err.Error(), "cannot safely remove") {
				t.Fatalf("Run = (%d, %v), want %s native MCP refusal", code, err, tc.wantAgent)
			}
			if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("denied native MCP reached container runtime; recorder error = %v", statErr)
			}
			for agent, path := range paths {
				after, readErr := os.ReadFile(path)
				if readErr != nil || string(after) != tc.configs[agent] {
					t.Fatalf("%s config changed before denial = (%q, %v), want %q", agent, after, readErr, tc.configs[agent])
				}
			}
		})
	}
}

// Without shared MCP the codex overlay still exists — it carries the managed-client defaults —
// but it leaves the profile's own servers alone in any spelling, and it is the one place a broken
// native config is refused, before the launch.
func TestRunKeepsInactiveMCPSeparateFromCodexDefaultsValidation(t *testing.T) {
	nativeCases := []struct {
		name    string
		make    func(*testing.T, string)
		wantErr string
	}{
		{name: "alternate", make: func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte(`mcp_servers.stale.command = "native"`), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "malformed", wantErr: "not valid TOML", make: func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte(`broken = {`), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "unreadable shape", wantErr: "not a regular file", make: func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, shared := range []struct {
		name, body string
	}{
		{name: "missing"},
		{name: "empty", body: `{"mcpServers":{}}`},
	} {
		for _, native := range nativeCases {
			t.Run(shared.name+" shared, "+native.name+" native", func(t *testing.T) {
				configDir := t.TempDir()
				mcpFile := filepath.Join(t.TempDir(), "mcp.json")
				if shared.body != "" {
					if err := os.WriteFile(mcpFile, []byte(shared.body), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				cfg := &config.Config{ConfigDir: configDir, HomeInBox: "/home/node", MCPFile: mcpFile, MCPInBox: "/home/node/.mcp.json", Egress: "none"}
				repo := t.TempDir()
				nativePath := filepath.Join(scopedFixtureHome(t, cfg, "codex", repo, false), "config.toml")
				if err := os.Remove(nativePath); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(nativePath), 0o700); err != nil {
					t.Fatal(err)
				}
				native.make(t, nativePath)
				recorder := filepath.Join(t.TempDir(), "runtime-args")
				spec := RunSpec{Image: "i", Repo: repo, Cmd: []string{"true"}, Agent: "codex", AgentCommand: true, Homes: true, Batch: true, Quiet: true}
				code, runErr := Run(cfg, recorderRuntime(t, recorder), spec)
				if native.wantErr != "" {
					if code != -1 || runErr == nil || !strings.Contains(runErr.Error(), "assemble MCP config for codex") || !strings.Contains(runErr.Error(), native.wantErr) {
						t.Fatalf("Run = (%d, %v), want native codex config refusal containing %q", code, runErr, native.wantErr)
					}
					if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
						t.Fatalf("invalid Codex defaults launched provider: %v", statErr)
					}
					return
				}
				if code != 0 || runErr != nil {
					t.Fatalf("Run = (%d, %v), want valid native defaults to preserve launch", code, runErr)
				}
				args, err := os.ReadFile(recorder)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Count(string(args), ":/home/node/.codex/config.toml:ro") != 1 {
					t.Fatalf("inactive shared MCP must still mount the managed-defaults overlay once:\n%s", args)
				}
			})
		}
	}
}

func TestRunUsesOneValidatedMCPSnapshotAfterSourceMutation(t *testing.T) {
	configDir := t.TempDir()
	mcpFile := filepath.Join(configDir, "mcp.json")
	before := `{"mcpServers":{"before":{"command":"true"}}}`
	after := `{"mcpServers":{"after":{"command":"false"}}}`
	if err := os.WriteFile(mcpFile, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		ConfigDir: configDir,
		HomeInBox: "/home/node",
		MCPFile:   mcpFile,
		MCPInBox:  "/home/node/.mcp.json",
		Egress:    "none",
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	claude, _ := agents.Get("claude")
	spec := RunSpec{
		Image: "i", Repo: t.TempDir(), Cmd: claude.Interactive(cfg), Agent: "claude",
		AgentCommand: true, Homes: true, Batch: true, Quiet: true,
		Peers: []agents.Target{{Provider: "codex"}, {Provider: "antigravity"}, {Provider: "grok"}},
	}
	artifacts := defaultCompositionArtifactOps()
	var paths, written []string
	originalWrite := artifacts.writeFile
	artifacts.writeFile = func(_, content string) (string, error) {
		path, err := originalWrite("", content)
		if err != nil {
			return "", err
		}
		written = append(written, content)
		paths = append(paths, path)
		if len(paths) == 1 {
			if err := os.WriteFile(mcpFile, []byte(after), 0o600); err != nil {
				return "", err
			}
		}
		return path, nil
	}

	if code, err := runWithCompositionArtifacts(cfg, recorderRuntime(t, recorder), spec, artifacts); err != nil || code != 0 {
		t.Fatalf("Run = (%d, %v), want 0, nil", code, err)
	}
	if len(written) < 2 {
		t.Fatalf("composition artifacts = %d writes, want the snapshot plus generated adapters", len(written))
	}
	if written[0] != before {
		t.Fatalf("first MCP artifact = %q, want exact source snapshot", written[0])
	}
	generated := 0
	for i, content := range written[1:] {
		// Required instruction, Git and gate slot artifacts now use the same failure-injection seam.
		// This assertion concerns only adapter configs, identifiable by either MCP server name.
		if content == GateSlotScript() || !strings.Contains(content, "before") && !strings.Contains(content, "after") {
			continue
		}
		generated++
		if strings.Contains(content, "after") || !strings.Contains(content, "before") {
			t.Errorf("generated MCP artifact %d did not use the frozen snapshot:\n%s", i+1, content)
		}
	}
	if generated == 0 {
		t.Fatal("no generated adapter config contained the frozen MCP server")
	}
	args, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(args), mcpFile+":"+cfg.MCPInBox) {
		t.Fatalf("runtime mounted mutable MCP source:\n%s", args)
	}
	// claude reads its own view of the frozen snapshot, written right after it.
	if !strings.Contains(written[1], "before") || strings.Contains(written[1], "after") ||
		!strings.Contains(string(args), paths[1]+":"+cfg.MCPInBox+":ro") {
		t.Fatalf("runtime did not mount claude's view of the validated snapshot:\n%s", args)
	}
	for _, path := range paths[:2] {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("MCP snapshot %s was not removed after the run: %v", path, err)
		}
	}
}

func TestRunClaudeMCPCommandUsesSnapshotPresence(t *testing.T) {
	active := `{"mcpServers":{"active":{"command":"true"}}}`
	inert := `{"mcpServers":{}}`
	tests := []struct {
		name          string
		before, after string
		wantMCP       bool
	}{
		{"empty to active", inert, active, true},
		{"active to empty", active, inert, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			configDir := t.TempDir()
			mcpFile := filepath.Join(configDir, "mcp.json")
			if err := os.WriteFile(mcpFile, []byte(tc.before), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{
				ConfigDir: configDir, HomeInBox: "/home/node", MCPFile: mcpFile,
				MCPInBox: "/home/node/.mcp.json", Egress: "none",
			}
			claude, _ := agents.Get("claude")
			cmd := claude.Interactive(cfg) // deliberately built before the source changes
			if err := os.WriteFile(mcpFile, []byte(tc.after), 0o600); err != nil {
				t.Fatal(err)
			}
			recorder := filepath.Join(t.TempDir(), "runtime-args")
			spec := RunSpec{
				Image: "i", Repo: t.TempDir(), Cmd: cmd, Agent: "claude", AgentCommand: true,
				Homes: true, Batch: true, Quiet: true,
			}
			if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
				t.Fatalf("Run = (%d, %v), want 0, nil", code, err)
			}
			args, err := os.ReadFile(recorder)
			if err != nil {
				t.Fatal(err)
			}
			hasFlag := containsSeq(strings.Fields(string(args)), []string{"--mcp-config", cfg.MCPInBox})
			hasMount := strings.Contains(string(args), ":"+cfg.MCPInBox+":ro")
			if hasFlag != tc.wantMCP || hasMount != tc.wantMCP {
				t.Fatalf("snapshot MCP command/mount = (%v, %v), want both %v:\n%s", hasFlag, hasMount, tc.wantMCP, args)
			}
		})
	}
}

func TestRunRejectsConfiguredMCPSourceInsideBroadMount(t *testing.T) {
	active := `{"mcpServers":{"x":{"command":"true"}}}`
	inert := `{"mcpServers":{}}`
	tests := []struct {
		name    string
		kind    string
		body    string
		missing bool
		set     func(*testing.T, *config.Config, *RunSpec) string
	}{
		{
			name: "active repository source",
			kind: "mounted repository",
			body: active,
			set: func(t *testing.T, _ *config.Config, spec *RunSpec) string {
				return filepath.Join(spec.Repo, "project-mcp.json")
			},
		},
		{
			name: "empty repository source",
			kind: "mounted repository",
			body: inert,
			set: func(t *testing.T, _ *config.Config, spec *RunSpec) string {
				return filepath.Join(spec.Repo, "empty-mcp.json")
			},
		},
		{
			name:    "missing repository source",
			kind:    "mounted repository",
			missing: true,
			set: func(t *testing.T, _ *config.Config, spec *RunSpec) string {
				return filepath.Join(spec.Repo, "future", "mcp.json")
			},
		},
		{
			name:    "missing repository target through outside symlink",
			kind:    "mounted repository",
			missing: true,
			set: func(t *testing.T, cfg *config.Config, spec *RunSpec) string {
				link := filepath.Join(cfg.ConfigDir, "future-mcp-link.json")
				if err := os.Symlink(filepath.Join(spec.Repo, "future-mcp.json"), link); err != nil {
					t.Fatal(err)
				}
				return link
			},
		},
		{
			name: "repository parent symlink to outside target",
			kind: "mounted repository",
			body: active,
			set: func(t *testing.T, _ *config.Config, spec *RunSpec) string {
				outside := t.TempDir()
				link := filepath.Join(spec.Repo, "outside-link")
				if err := os.Symlink(outside, link); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(link, "mcp.json")
			},
		},
		{
			name: "credential home",
			kind: "mounted claude repository native home",
			body: active,
			set: func(t *testing.T, cfg *config.Config, spec *RunSpec) string {
				path := filepath.Join(scopedFixtureHome(t, cfg, "claude", spec.Repo, false), "shared-mcp.json")
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				return path
			},
		},
		{
			name: "companion repository",
			kind: "mounted companion repository",
			body: active,
			set: func(t *testing.T, _ *config.Config, spec *RunSpec) string {
				companion := t.TempDir()
				spec.CompanionRepositories = []CompanionRepository{{Name: "docs", HostPath: companion, BaseCommit: strings.Repeat("a", 40)}}
				return filepath.Join(companion, "shared-mcp.json")
			},
		},
		{
			name: "ACP session store",
			kind: "mounted claude repository native home",
			body: active,
			set: func(t *testing.T, cfg *config.Config, spec *RunSpec) string {
				spec.ShareACPSessions = true
				path := filepath.Join(scopedFixtureHome(t, cfg, "claude", spec.Repo, true), "projects", "shared-mcp.json")
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				return path
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", MCPInBox: "/home/node/.mcp.json", Egress: "none"}
			spec := RunSpec{Image: "i", Repo: t.TempDir(), Cmd: []string{"claude"}, Agent: "claude", AgentCommand: true, Homes: true, Batch: true, Quiet: true}
			cfg.MCPFile = tc.set(t, cfg, &spec)
			body := []byte(tc.body)
			if !tc.missing {
				if err := os.WriteFile(cfg.MCPFile, body, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			recorder := filepath.Join(t.TempDir(), "runtime-args")
			code, err := Run(cfg, recorderRuntime(t, recorder), spec)
			if code != -1 || err == nil || !strings.Contains(err.Error(), tc.kind) || !strings.Contains(err.Error(), "move the file and set COOP_MCP_FILE") {
				t.Fatalf("Run = (%d, %v), want isolated-source error naming %q", code, err, tc.kind)
			}
			if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("overlapping MCP source reached runtime; recorder error = %v", statErr)
			}
			got, readErr := os.ReadFile(cfg.MCPFile)
			if tc.missing {
				if !errors.Is(readErr, os.ErrNotExist) {
					t.Fatalf("rejected missing MCP source was created: %v", readErr)
				}
			} else if readErr != nil || !slices.Equal(got, body) {
				t.Fatalf("rejected MCP source changed = (%q, %v)", got, readErr)
			}
		})
	}
}

func TestRunRejectsRepositoryMCPSourceBeforeOpeningIt(t *testing.T) {
	tests := []struct {
		name string
		make func(*testing.T, string)
	}{
		{
			name: "fifo",
			make: func(t *testing.T, path string) {
				if err := syscall.Mkfifo(path, 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "oversized regular file",
			make: func(t *testing.T, path string) {
				file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				if err := file.Truncate(8 << 20); err != nil {
					file.Close()
					t.Fatal(err)
				}
				if err := file.Close(); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			mcpFile := filepath.Join(repo, "mcp.json")
			tc.make(t, mcpFile)
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", MCPFile: mcpFile, MCPInBox: "/home/node/.mcp.json", Egress: "none"}
			recorder := filepath.Join(t.TempDir(), "runtime-args")
			rt := recorderRuntime(t, recorder)
			spec := RunSpec{Image: "i", Repo: repo, Cmd: []string{"claude"}, Agent: "claude", AgentCommand: true, Homes: true, Batch: true, Quiet: true}
			type result struct {
				code int
				err  error
			}
			resultCh := make(chan result, 1)
			go func() {
				code, err := Run(cfg, rt, spec)
				resultCh <- result{code: code, err: err}
			}()

			// Run synchronously initializes host/native state before checking isolation.
			// This deadline guards a hang, not one-second launch latency.
			var got result
			select {
			case got = <-resultCh:
			case <-time.After(wait.Deadline):
				var stacks bytes.Buffer
				if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
					t.Logf("writing goroutine stacks: %v", err)
				}
				t.Logf("goroutine stacks before timeout cleanup:\n%s", stacks.String())
				if tc.name == "fifo" {
					writer, err := os.OpenFile(mcpFile, os.O_WRONLY|syscall.O_NONBLOCK, 0)
					t.Logf("nonblocking FIFO writer open: writer=%v err=%v", writer, err)
					if err == nil {
						_, _ = writer.WriteString("{}")
						_ = writer.Close()
					}
				}
				select {
				case cleanupResult := <-resultCh:
					t.Logf("Run completed during timeout cleanup: code=%d err=%v", cleanupResult.code, cleanupResult.err)
				case <-time.After(wait.Deadline):
					t.Log("Run remains pending after timeout cleanup")
				}
				t.Fatalf("Run did not reject the repository-contained MCP source within %s", wait.Deadline)
			}
			if got.code != -1 || got.err == nil || !strings.Contains(got.err.Error(), "inside mounted repository") {
				t.Fatalf("Run = (%d, %v), want repository source refusal before file read", got.code, got.err)
			}
			if strings.Contains(got.err.Error(), "byte limit") || strings.Contains(got.err.Error(), "regular file") {
				t.Fatalf("Run inspected repository source before isolation: %v", got.err)
			}
			if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("repository MCP source reached runtime; recorder error = %v", statErr)
			}
		})
	}
}

func TestRunRejectsCaseVariantMCPSourceInsideRepository(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "RepoCase")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	variant := filepath.Join(base, "repocase")
	repoInfo, repoErr := os.Stat(repo)
	variantInfo, variantErr := os.Stat(variant)
	if repoErr != nil || variantErr != nil || !os.SameFile(repoInfo, variantInfo) {
		t.Skip("filesystem is case-sensitive")
	}
	mcpFile := filepath.Join(variant, "mcp.json")
	body := []byte(`{"mcpServers":{"x":{"command":"true"}}}`)
	if err := os.WriteFile(mcpFile, body, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", MCPFile: mcpFile, MCPInBox: "/home/node/.mcp.json", Egress: "none"}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	spec := RunSpec{Image: "i", Repo: repo, Cmd: []string{"claude"}, Agent: "claude", AgentCommand: true, Homes: true, Batch: true, Quiet: true}
	code, err := Run(cfg, recorderRuntime(t, recorder), spec)
	if code != -1 || err == nil || !strings.Contains(err.Error(), "inside mounted repository") {
		t.Fatalf("Run = (%d, %v), want case-variant source refusal", code, err)
	}
	if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("case-variant MCP source reached runtime; recorder error = %v", statErr)
	}
}

func TestRunRejectsMCPSourceWithParentComponentBeforeSymlinkResolution(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, "subdir"), 0o700); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"mcpServers":{"inside":{"command":"true"}}}`)
	if err := os.WriteFile(filepath.Join(repo, "mcp.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	link := filepath.Join(outside, "link")
	if err := os.Symlink(filepath.Join(repo, "subdir"), link); err != nil {
		t.Fatal(err)
	}
	// filepath.Join would clean the parent component before the OS can resolve link. Keep the raw
	// spelling: open(link/../mcp.json) follows link into repo/subdir, then walks to repo/mcp.json.
	mcpFile := link + string(filepath.Separator) + ".." + string(filepath.Separator) + "mcp.json"
	if got, err := os.ReadFile(mcpFile); err != nil || !slices.Equal(got, body) {
		t.Fatalf("fixture path does not resolve through symlink into repository = (%q, %v)", got, err)
	}
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", MCPFile: mcpFile, MCPInBox: "/home/node/.mcp.json", Egress: "none"}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	spec := RunSpec{Image: "i", Repo: repo, Cmd: []string{"claude"}, Agent: "claude", AgentCommand: true, Homes: true, Batch: true, Quiet: true}
	code, err := Run(cfg, recorderRuntime(t, recorder), spec)
	if code != -1 || err == nil || !strings.Contains(err.Error(), "canonical path without '..'") {
		t.Fatalf("Run = (%d, %v), want parent-component refusal", code, err)
	}
	if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("parent-component MCP source reached runtime; recorder error = %v", statErr)
	}
	if after, err := os.ReadFile(filepath.Join(repo, "mcp.json")); err != nil || !slices.Equal(after, body) {
		t.Fatalf("rejected in-repo MCP source changed = (%q, %v)", after, err)
	}
}

func TestRunRejectsMCPSourceTraversingMountedSubdirectory(t *testing.T) {
	repo := t.TempDir()
	subdir := filepath.Join(repo, "subdir")
	if err := os.Mkdir(subdir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	body := []byte(`{"mcpServers":{"outside":{"command":"true"}}}`)
	if err := os.WriteFile(filepath.Join(target, "mcp.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(subdir, "out")); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(subdir, alias); err != nil {
		t.Fatal(err)
	}
	mcpFile := filepath.Join(alias, "out", "mcp.json")
	if got, err := os.ReadFile(mcpFile); err != nil || !slices.Equal(got, body) {
		t.Fatalf("fixture path does not traverse repository and return outside = (%q, %v)", got, err)
	}

	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", MCPFile: mcpFile, MCPInBox: "/home/node/.mcp.json", Egress: "none"}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	spec := RunSpec{Image: "i", Repo: repo, Cmd: []string{"claude"}, Agent: "claude", AgentCommand: true, Homes: true, Batch: true, Quiet: true}
	code, err := Run(cfg, recorderRuntime(t, recorder), spec)
	if code != -1 || err == nil || !strings.Contains(err.Error(), "inside mounted repository") {
		t.Fatalf("Run = (%d, %v), want mounted-subdirectory traversal refusal", code, err)
	}
	if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("traversing MCP source reached runtime; recorder error = %v", statErr)
	}
	if after, err := os.ReadFile(filepath.Join(target, "mcp.json")); err != nil || !slices.Equal(after, body) {
		t.Fatalf("rejected outside MCP target changed = (%q, %v)", after, err)
	}
}

func TestRunRejectsMCPSourceTraversingMountedSymlinkEntry(t *testing.T) {
	repo := t.TempDir()
	target := t.TempDir()
	body := []byte(`{"mcpServers":{"outside":{"command":"true"}}}`)
	if err := os.WriteFile(filepath.Join(target, "mcp.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	bridge := filepath.Join(repo, "bridge")
	if err := os.Symlink(target, bridge); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(bridge, alias); err != nil {
		t.Fatal(err)
	}
	mcpFile := filepath.Join(alias, "mcp.json")
	if got, err := os.ReadFile(mcpFile); err != nil || !slices.Equal(got, body) {
		t.Fatalf("fixture double symlink does not resolve outside = (%q, %v)", got, err)
	}

	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", MCPFile: mcpFile, MCPInBox: "/home/node/.mcp.json", Egress: "none"}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	spec := RunSpec{Image: "i", Repo: repo, Cmd: []string{"claude"}, Agent: "claude", AgentCommand: true, Homes: true, Batch: true, Quiet: true}
	code, err := Run(cfg, recorderRuntime(t, recorder), spec)
	if code != -1 || err == nil || !strings.Contains(err.Error(), "inside mounted repository") {
		t.Fatalf("Run = (%d, %v), want mounted symlink-entry refusal", code, err)
	}
	if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("double-symlink MCP source reached runtime; recorder error = %v", statErr)
	}
	if after, err := os.ReadFile(filepath.Join(target, "mcp.json")); err != nil || !slices.Equal(after, body) {
		t.Fatalf("rejected double-symlink target changed = (%q, %v)", after, err)
	}
}

func TestValidatedMCPSourceCannotBeRetargetedThroughParentSymlink(t *testing.T) {
	targetA := t.TempDir()
	targetB := t.TempDir()
	bodyA := []byte(`{"mcpServers":{"before":{"command":"true"}}}`)
	bodyB := []byte(`{"mcpServers":{"after":{"command":"false"}}}`)
	if err := os.WriteFile(filepath.Join(targetA, "mcp.json"), bodyA, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetB, "mcp.json"), bodyB, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "source")
	if err := os.Symlink(targetA, link); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{ConfigDir: t.TempDir(), MCPFile: filepath.Join(link, "mcp.json")}
	spec := RunSpec{Repo: t.TempDir()}
	validated, err := validateMCPSourceIsolation(cfg, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetB, link); err != nil {
		t.Fatal(err)
	}
	snapshot, active, err := mcp.ReadValidatedSnapshot(validated)
	if err != nil || !active || !slices.Equal(snapshot, bodyA) {
		t.Fatalf("validated snapshot after parent retarget = (%q, %v, %v), want original bytes", snapshot, active, err)
	}
}

// A COOP_MCP_FILE that names no file is refused by name, at network admission and at the launch,
// before the runtime runs anything: a mistyped path would otherwise start every box without its
// servers. A missing default file still means no servers, a sign-in box loads none, and a launch
// whose caller pointed MCPFile elsewhere or turned MCP off has made its own choice.
func TestAChosenMCPFileThatDoesNotExistIsRefused(t *testing.T) {
	load := func(t *testing.T) *config.Config {
		t.Helper()
		cfg, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		cfg.Egress = "none"
		return cfg
	}
	launch := func(t *testing.T, cfg *config.Config, spec RunSpec) error {
		t.Helper()
		rt, _, _ := envCapturingRuntime(t)
		code, err := runWithCompositionArtifacts(cfg, rt, spec, defaultCompositionArtifactOps())
		if err == nil && code != 0 {
			err = fmt.Errorf("exit %d", code)
		}
		return err
	}
	claude, _ := agents.Get("claude")
	spec := RunSpec{Image: "i", Repo: t.TempDir(), Agent: "claude", AgentCommand: true, Homes: true, Batch: true, Quiet: true}
	t.Setenv("COOP_CONFIG_DIR", t.TempDir())
	t.Setenv("COOP_MCP_FILE", "")
	if err := os.Unsetenv("COOP_MCP_FILE"); err != nil {
		t.Fatal(err)
	}
	unset := load(t)
	spec.Cmd = claude.Interactive(unset)
	if err := launch(t, unset, spec); err != nil {
		t.Fatalf("a missing default MCP file stopped the launch: %v", err)
	}

	missing := filepath.Join(t.TempDir(), "nope.json")
	t.Setenv("COOP_MCP_FILE", missing)
	cfg := load(t)
	want := fmt.Sprintf("COOP_MCP_FILE names %q, which does not exist", missing)
	if _, err := networkMCPSnapshot(cfg, spec); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("admission's MCP read = %v, want %q", err, want)
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	if code, err := Run(cfg, recorderRuntime(t, recorder), spec); code != -1 || err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Run = (%d, %v), want %q", code, err, want)
	}
	if _, err := os.Stat(recorder); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the runtime ran with a missing MCP file: %v", err)
	}
	login := spec
	login.Login = true
	if _, err := networkMCPSnapshot(cfg, login); err != nil {
		t.Fatalf("a sign-in box's admission = %v", err)
	}
	if _, err := mcpScrub(cfg, login); err != nil {
		t.Fatalf("a sign-in box's scrub = %v", err)
	}
	for name, path := range map[string]string{"pointed elsewhere": filepath.Join(t.TempDir(), "mcp.json"), "turned off": ""} {
		other := cfg.Clone()
		other.MCPFile = path
		if err := launch(t, other, spec); err != nil {
			t.Fatalf("MCP %s: %v", name, err)
		}
	}
	writeRepoFile(t, missing, `{"mcpServers":{"local":{"command":"true"}}}`)
	if err := launch(t, cfg, spec); err != nil {
		t.Fatalf("the chosen file, once there: %v", err)
	}
}

func TestResolvePathTrace(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(*testing.T, string) (input, endpoint string, trace []string)
		wantErr string
	}{
		{
			name: "relative symlink target",
			setup: func(t *testing.T, base string) (string, string, []string) {
				links := filepath.Join(base, "links")
				target := filepath.Join(base, "target")
				for _, dir := range []string{links, target} {
					if err := os.Mkdir(dir, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				link := filepath.Join(links, "source")
				if err := os.Symlink("../target", link); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(link, "mcp.json"), filepath.Join(target, "mcp.json"), []string{link, target}
			},
		},
		{
			name: "parent component in symlink target",
			setup: func(t *testing.T, base string) (string, string, []string) {
				for _, dir := range []string{filepath.Join(base, "hop"), filepath.Join(base, "target")} {
					if err := os.Mkdir(dir, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				link := filepath.Join(base, "source")
				if err := os.Symlink("hop/../target", link); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(link, "mcp.json"), filepath.Join(base, "target", "mcp.json"), []string{link, filepath.Join(base, "hop"), base}
			},
		},
		{
			name: "missing suffix behind parent symlink",
			setup: func(t *testing.T, base string) (string, string, []string) {
				target := filepath.Join(base, "target")
				if err := os.Mkdir(target, 0o700); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(base, "source")
				if err := os.Symlink("target", link); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(link, "future", "mcp.json"), filepath.Join(target, "future", "mcp.json"), []string{link, filepath.Join(target, "future")}
			},
		},
		{
			name: "symlink loop",
			setup: func(t *testing.T, base string) (string, string, []string) {
				first := filepath.Join(base, "first")
				second := filepath.Join(base, "second")
				if err := os.Symlink("second", first); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("first", second); err != nil {
					t.Fatal(err)
				}
				return first, "", nil
			},
			wantErr: "too many symbolic links",
		},
		{
			name: "regular file is an intermediate component",
			setup: func(t *testing.T, base string) (string, string, []string) {
				file := filepath.Join(base, "file")
				if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(file, "mcp.json"), "", nil
			},
			wantErr: "is not a directory",
		},
		{
			name: "missing path before symlink parent component",
			setup: func(t *testing.T, base string) (string, string, []string) {
				link := filepath.Join(base, "source")
				if err := os.Symlink("missing/../target", link); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(link, "mcp.json"), "", nil
			},
			wantErr: "missing path",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			input, wantEndpoint, wantTrace := tc.setup(t, base)
			endpoint, trace, err := resolvePathTrace(input)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("resolvePathTrace error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || endpoint != wantEndpoint {
				t.Fatalf("resolvePathTrace = (%q, %v), want %q", endpoint, err, wantEndpoint)
			}
			for _, want := range wantTrace {
				if !slices.Contains(trace, want) {
					t.Errorf("trace %q does not contain %q", trace, want)
				}
			}
		})
	}
}

// agy's MCP config is mounted only when there is a shared MCP file to project, for the lead and for
// a peer alike; without one the box keeps the account's own config.
func TestRunMountsAntigravityMCPConfigOnlyWithSharedMCP(t *testing.T) {
	cases := []struct {
		name        string
		agent       string
		consultLead string
		peers       []agents.Target
		mcpBody     string
		wantMounts  int
		wantMount   string
	}{
		{"antigravity without MCP", "antigravity", "", nil, "", 0, ""},
		{"antigravity peer without MCP", "claude", "claude", []agents.Target{{Provider: "antigravity"}}, "", 0, ""},
		{"antigravity with MCP has one mount", "antigravity", "", nil, `{"mcpServers":{"x":{"command":"true"}}}`, 1, ""},
		{"antigravity peer with MCP has one mount", "claude", "claude", []agents.Target{{Provider: "antigravity"}}, `{"mcpServers":{"x":{"command":"true"}}}`, 1, ""},
		{"claude without MCP", "claude", "", nil, "", 0, ""},
		// codex's overlay is always on too: it carries the managed-client defaults.
		{"codex without MCP", "codex", "", nil, "", 0, ":/home/node/.codex/config.toml:ro"},
		{"codex with empty MCP stub", "codex", "", nil, `{"mcpServers":{}}`, 0, ":/home/node/.codex/config.toml:ro"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			configDir := t.TempDir()
			mcpFile := filepath.Join(configDir, "mcp.json")
			if c.mcpBody != "" {
				if err := os.WriteFile(mcpFile, []byte(c.mcpBody), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cfg := &config.Config{
				ConfigDir: configDir,
				HomeInBox: "/home/node",
				MCPFile:   mcpFile,
				MCPInBox:  "/home/node/.mcp.json",
				Egress:    "none",
			}
			recorder := filepath.Join(t.TempDir(), "runtime-args")
			spec := RunSpec{
				Image:       "i",
				Repo:        t.TempDir(),
				Cmd:         []string{"true"},
				Agent:       c.agent,
				Homes:       true,
				Batch:       true,
				Quiet:       true,
				ConsultLead: c.consultLead,
				Peers:       c.peers,
			}
			if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
				t.Fatalf("Run = %d, %v; want 0, nil", code, err)
			}
			args, err := os.ReadFile(recorder)
			if err != nil {
				t.Fatal(err)
			}
			const mountTarget = ":/home/node/.gemini/config/mcp_config.json:ro"
			if got := strings.Count(string(args), mountTarget); got != c.wantMounts {
				t.Errorf("antigravity MCP config mounts = %d, want %d in:\n%s", got, c.wantMounts, args)
			}
			if c.wantMount != "" && strings.Count(string(args), c.wantMount) != 1 {
				t.Errorf("the always-on overlay %q must be mounted exactly once in:\n%s", c.wantMount, args)
			}
		})
	}
}

// TestAssembleArgsEgressFailsClosed: the box gets full/services networking ONLY when Egress is
// exactly "open"; "none", a typo, or an unnormalized empty value all yield --network none, so a
// missed config.normalizeEgress can never silently grant outbound at the box boundary.
func TestAssembleArgsEgressFailsClosed(t *testing.T) {
	for _, shape := range []struct {
		name string
		spec RunSpec
	}{
		{"agent homes", RunSpec{Image: "i", Repo: "/r", Agent: "claude", Homes: true, Network: true}},
		{"raw command", RunSpec{Image: "i", Repo: "/r"}},
	} {
		t.Run(shape.name, func(t *testing.T) {
			netArgs := func(egress, servicesNet string) []string {
				cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir(), Egress: egress}
				return assembleArgs(cfg, true, shape.spec, []Mount{{Kind: Bind, Source: "/r", Target: "/workspace"}},
					"/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, servicesNet, "")
			}
			if !containsSeq(netArgs("open", "coop-r_default"), []string{"--network", "coop-r_default"}) {
				t.Error("open egress must join the services network")
			}
			if slices.Contains(netArgs("open", ""), "--network") {
				t.Error("open egress without services must leave the default bridge")
			}
			for _, egress := range []string{"none", "None", "off", "", "yes", "full"} {
				if !containsSeq(netArgs(egress, "coop-r_default"), []string{"--network", "none"}) {
					t.Errorf("Egress %q must fail closed to --network none", egress)
				}
			}
		})
	}
}

// TestAssembleArgsConsultTimeout: config.Load canonicalizes a validated positive timeout for the
// box and represents the unlimited default as empty. assembleArgs only has to preserve those two
// states; malformed user input is rejected before a Config exists (internal/config tests).
func TestAssembleArgsConsultTimeout(t *testing.T) {
	mk := func(timeout string) []string {
		cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir(), ConsultTimeout: timeout}
		spec := RunSpec{Image: "i", Repo: "/r", Agent: "claude", Homes: true}
		return assembleArgs(cfg, true, spec, []Mount{{Kind: Bind, Source: "/r", Target: "/workspace"}},
			"/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	}
	if !containsSeq(mk("3600"), []string{"-e", "COOP_CONSULT_TIMEOUT=3600"}) {
		t.Error("valid timeout should be forwarded as -e COOP_CONSULT_TIMEOUT")
	}
	if containsSeq(mk(""), []string{"-e", "COOP_CONSULT_TIMEOUT="}) {
		t.Error("unlimited timeout should not be forwarded")
	}
}

// containsSeq reports whether want appears as a contiguous subsequence of s.
func containsSeq(s, want []string) bool {
	if len(want) == 0 {
		return true
	}
	for i := 0; i+len(want) <= len(s); i++ {
		if slices.Equal(s[i:i+len(want)], want) {
			return true
		}
	}
	return false
}

// TestInstructionOverrideUsed: an agent with a per-agent override gets it (after the box
// note); an agent without one gets the shared INSTRUCTIONS.md.
func TestInstructionOverrideUsed(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "INSTRUCTIONS.md"), []byte("SHARED"), 0o644)
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: dir}
	// The per-agent override lives in the agent's active-profile dir (profiles/default now).
	os.MkdirAll(cfg.AgentDir("claude"), 0o755)
	os.WriteFile(filepath.Join(cfg.AgentDir("claude"), "CLAUDE.md"), []byte("OVERRIDE"), 0o644)

	if c, err := agentBaseInstructions(cfg, "claude", "CLAUDE.md", "", false); err != nil || !strings.Contains(c, "OVERRIDE") || strings.Contains(c, "SHARED") {
		t.Errorf("claude should use its per-agent override, not the shared file:\n%s", c)
	}
	if x, err := agentBaseInstructions(cfg, "codex", "AGENTS.md", "", false); err != nil || !strings.Contains(x, "SHARED") {
		t.Errorf("codex (no override) should use the shared file:\n%s", x)
	}
	// The empty file a run's mount leaves behind, or one holding only blank lines, is not an
	// override: the shared file still applies on every later run.
	for _, stub := range []string{"", " \n\n"} {
		os.MkdirAll(cfg.AgentDir("antigravity"), 0o755)
		os.WriteFile(filepath.Join(cfg.AgentDir("antigravity"), "AGENTS.md"), []byte(stub), 0o644)
		if g, err := agentBaseInstructions(cfg, "antigravity", "AGENTS.md", "", false); err != nil || !strings.Contains(g, "SHARED") {
			t.Errorf("an empty instruction file %q hid the shared file:\n%s", stub, g)
		}
	}
}

func TestInstructionOverrideIsBoundedNonblockingAndRootConfined(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: dir}
	profile := cfg.AgentDir("claude")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	override := filepath.Join(profile, "CLAUDE.md")

	if err := os.WriteFile(override, make([]byte, maxInstructionFileBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := agentBaseInstructions(cfg, "claude", "CLAUDE.md", "", false); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized instruction error = %v", err)
	}
	if err := os.Remove(override); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(override, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := agentBaseInstructions(cfg, "claude", "CLAUDE.md", "", false)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("FIFO instruction error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("instruction reader blocked on a provider-profile FIFO")
	}
	if err := os.Remove(override); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("HOST SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, override); err != nil {
		t.Fatal(err)
	}
	if _, err := agentBaseInstructions(cfg, "claude", "CLAUDE.md", "", false); err == nil {
		t.Fatal("out-of-profile instruction symlink was read")
	}
	if err := os.Remove(override); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profile, "rules.md"), []byte("INTERNAL RULE"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("rules.md", override); err != nil {
		t.Fatal(err)
	}
	if got, err := agentBaseInstructions(cfg, "claude", "CLAUDE.md", "", false); err != nil || !strings.Contains(got, "INTERNAL RULE") {
		t.Fatalf("internal instruction symlink = %q, %v", got, err)
	}
}

// TestAssembleArgsMountsInstructions: assembleArgs read-only-mounts the per-agent instruction
// mounts and the consult/preset augmented mount it is given. The selection (which agents, lead
// excluded) and the content live in instructionPlan/agentBaseInstructions, tested below.
func TestAssembleArgsMountsInstructions(t *testing.T) {
	cfg := &config.Config{HomeInBox: "/home/node"}
	mounts := []Mount{{Kind: Bind, Source: "/r", Target: "/workspace"}}
	consultMounts := []extraMount{
		{"/tmp/consult", "/home/node/.codex/AGENTS.md"},
		// The coop-consult wrapper mounts at an absolute path on PATH, not under HOME.
		{"/tmp/coop-consult", consult.ConsultWrapperPath},
	}
	instructionMounts := []extraMount{
		{"/tmp/claude-ins", "/home/node/.claude/CLAUDE.md"},
		{"/tmp/antigravity-ins", "/home/node/.gemini/AGENTS.md"},
	}
	got := assembleArgs(cfg, true, RunSpec{Image: "i", Repo: "/r", Homes: true, Agent: "codex", ConsultLead: "codex"}, mounts,
		"/d", "/dd", "/workspace", ttyStdinOnly, false, nil, consultMounts, nil, instructionMounts, nil, "", "")
	for _, want := range [][]string{
		{"-e", "COOP_PRIMARY=codex"},
		{"-v", "/tmp/consult:/home/node/.codex/AGENTS.md:ro"},
		{"-v", "/tmp/coop-consult:" + consult.ConsultWrapperPath + ":ro"},
		{"-v", "/tmp/claude-ins:/home/node/.claude/CLAUDE.md:ro"},
		{"-v", "/tmp/antigravity-ins:/home/node/.gemini/AGENTS.md:ro"},
	} {
		if !containsSeq(got, want) {
			t.Errorf("assembleArgs missing instruction mount %v", want)
		}
	}
}

// TestInstructionPlan: only scoped non-lead agents get a plan item carrying the box env note;
// the consult lead is excluded (it gets its augmented file instead).
func TestInstructionPlan(t *testing.T) {
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir()}
	if got, err := instructionPlan(cfg, RunSpec{}, "", false); err != nil || got != nil {
		t.Errorf("no homes → no plan, got %v", got)
	}
	if got, err := instructionPlan(cfg, RunSpec{Homes: true}, "", false); err != nil || got != nil {
		t.Errorf("raw run has no selected providers, got %v, %v", got, err)
	}
	plan, err := instructionPlan(cfg, RunSpec{Homes: true, Agent: "claude"}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 1 || plan[0].agent != "claude" {
		t.Fatalf("plan = %v, want only selected claude", plan)
	}
	for _, it := range plan {
		if !strings.Contains(it.content, "Environment (coop box)") {
			t.Errorf("%s plan content missing the box env note", it.agent)
		}
	}
	plan, err = instructionPlan(cfg, RunSpec{Homes: true, Agent: "claude"}, "", true)
	if err != nil || len(plan) != 1 || !strings.Contains(plan[0].content, ".agent/Dockerfile installs them") {
		t.Errorf("a filtered run's plan must carry the filtered box note, got %v, %v", plan, err)
	}
	plan, err = instructionPlan(cfg, RunSpec{Homes: true, ConsultLead: "claude", Peers: []agents.Target{{Provider: "codex"}}}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range plan {
		if it.agent == "claude" {
			t.Error("consult lead must be excluded from instructionPlan")
		}
	}
	if len(plan) != 1 || plan[0].agent != "codex" {
		t.Fatalf("consult plan = %v, want only selected non-lead codex", plan)
	}
}

// An account name becomes a folder name, so one that climbs out of the provider's folders stops the
// launch before the runtime, and whatever it names stays as it was.
func TestRunRefusesAnAccountNameOutsideItsFolderBeforeRuntime(t *testing.T) {
	for _, name := range []string{"../../../outside", "../../../fresh/deep/dir"} {
		t.Run(name, func(t *testing.T) { refusesAccountNameOutsideItsFolder(t, name) })
	}
}

// A refused name writes nothing anywhere: not in the folder it names, and no lock beside it.
func refusesAccountNameOutsideItsFolder(t *testing.T, name string) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := &config.Config{ConfigDir: filepath.Join(root, "agents"), HomeInBox: "/home/node", Egress: "none"}
	cfg.SetActiveProfile("codex", name)
	code, err := Run(cfg, recorderRuntime(t, recorder), RunSpec{
		Image: "i", Repo: t.TempDir(), Workdir: "/workspace", Cmd: []string{"true"},
		Homes: true, Agent: "codex", Batch: true, Quiet: true,
	})
	if code != -1 || err == nil || !strings.Contains(err.Error(), "invalid native account selection") {
		t.Fatalf("Run = (%d, %v), want the account name refused", code, err)
	}
	if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("an account name outside its folder reached the runtime: %v", statErr)
	}
	info, err := os.Stat(outside)
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("the folder the name points at changed: info=%v err=%v", info, err)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("the launch wrote into the folder the name points at: %v, %v", entries, err)
	}
	var made []string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && path != root && path != outside && !strings.HasPrefix(path, filepath.Join(root, "agents")+string(filepath.Separator)) && path != filepath.Join(root, "agents") {
			made = append(made, path)
		}
		return nil
	})
	if len(made) != 0 {
		t.Fatalf("a refused name wrote outside the settings folder: %q", made)
	}
}

// TestModelEnvArgs: a scoped agent's resolved model is exported into the box — its own env
// var (claude's ANTHROPIC_MODEL, for the flagless ACP adapter) always, and COOP_PEER_MODEL_<AGENT>
// only on a consult-capable run (where the coop-consult wrapper expands it into each peer's
// --model). No resolved model → nothing exported; codex has no ModelEnv, so only the wrapper var.
func TestModelEnvArgs(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}

	// No model anywhere → no env args at all.
	if got := modelEnvArgs(cfg, RunSpec{Homes: true, Agent: "claude"}, []string{"claude"}); got != nil {
		t.Errorf("no model → no env args, got %v", got)
	}

	cfg.SetActiveModel("claude", "opus")
	cfg.SetActiveModel("codex", "gpt-5")

	// A plain run exports the agent's own env var but NOT the wrapper var (no consult wired).
	got := modelEnvArgs(cfg, RunSpec{Homes: true, Agent: "claude"}, []string{"claude"})
	if want := []string{"-e", "ANTHROPIC_MODEL=opus"}; !slices.Equal(got, want) {
		t.Errorf("plain run env args = %v, want %v", got, want)
	}

	// A consult run exports the wrapper var per scoped agent too; codex (no ModelEnv) gets
	// only the wrapper var.
	got = modelEnvArgs(cfg, RunSpec{Homes: true, Agent: "claude", ConsultLead: "claude"}, []string{"claude", "codex"})
	want := []string{"-e", "ANTHROPIC_MODEL=opus", "-e", "COOP_PEER_MODEL_CLAUDE=opus", "-e", "COOP_PEER_MODEL_CODEX=gpt-5"}
	if !slices.Equal(got, want) {
		t.Errorf("consult run env args = %v, want %v", got, want)
	}

	// An EXPLICIT peer target's :model pins COOP_PEER_MODEL_<X>, overriding the config default
	// (codex's active model is gpt-5, but the --peer codex:gpt-5.5 target wins).
	got = modelEnvArgs(cfg, RunSpec{Homes: true, Agent: "claude", ConsultLead: "claude",
		Peers: []agents.Target{{Provider: "codex", Model: "gpt-5.5"}}}, []string{"claude", "codex"})
	want = []string{"-e", "ANTHROPIC_MODEL=opus", "-e", "COOP_PEER_MODEL_CLAUDE=opus", "-e", "COOP_PEER_MODEL_CODEX=gpt-5.5"}
	if !slices.Equal(got, want) {
		t.Errorf("explicit peer model env args = %v, want %v", got, want)
	}
}

// An effort an agent cannot express stops the box before anything is projected — the scoped
// agent's own, an explicit peer's, and a preset role rung's alike, each as the box would resolve it.
func TestCheckEffortsChecksOnlyTheModelSettingsTheBoxReads(t *testing.T) {
	t.Setenv("COOP_CLAUDE_MODEL", "opus/bogus") // Claude takes low, medium, high, xhigh or max
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	codex := RunSpec{Homes: true, Agent: "codex"}
	if err := checkEfforts(cfg, codex); err != nil {
		t.Fatalf("a bad COOP_CLAUDE_MODEL stopped a codex box: %v", err)
	}
	claudePeer := func(model, effort string) RunSpec {
		return RunSpec{Homes: true, Agent: "codex", ConsultLead: "codex",
			Peers: []agents.Target{{Provider: "claude", Model: model, Effort: effort}}}
	}
	if err := checkEfforts(cfg, claudePeer("opus", "high")); err != nil {
		t.Fatalf("a claude peer naming its model and effort read the setting: %v", err)
	}
	var failure *config.Failure
	if err := checkEfforts(cfg, claudePeer("opus", "")); !errors.As(err, &failure) || !strings.Contains(err.Error(), "COOP_CLAUDE_MODEL") {
		t.Fatalf("a claude peer falling back to the bad setting = %v, want refused naming it", err)
	}

	claude := RunSpec{Homes: true, Agent: "claude"}
	err := checkEfforts(cfg, claude)
	if !errors.As(err, &failure) || failure.Headline != "Invalid value for COOP_CLAUDE_MODEL" ||
		failure.Where != "Set in the environment." || !strings.Contains(failure.Problem, `not "bogus"`) ||
		!strings.Contains(failure.Action, "unset COOP_CLAUDE_MODEL") {
		t.Fatalf("claude box with COOP_CLAUDE_MODEL=opus/bogus = %#v, want refused naming the variable and the fix", err)
	}
	cfg.SetActiveModel("claude", "opus") // a target naming both never reads the setting
	cfg.SetActiveEffort("claude", "high")
	if err := checkEfforts(cfg, claude); err != nil {
		t.Fatalf("claude:opus/high read the bad setting: %v", err)
	}
	cfg.SetActiveEffort("claude", "") // naming only the model still takes the effort from it
	if err := checkEfforts(cfg, claude); !errors.As(err, &failure) {
		t.Fatalf("claude:opus with COOP_CLAUDE_MODEL=opus/bogus = %v, want refused", err)
	}
}

func TestCheckEffortsRefusesWhatTheBoxCannotCarry(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	lead := RunSpec{Homes: true, Agent: "claude"}
	cfg.SetActiveEffort("claude", "low")
	if err := checkEfforts(cfg, lead); err != nil {
		t.Fatalf("claude at low was refused: %v", err)
	}
	cfg.SetActiveEffort("claude", "whatever") // an effort that reached the config without a parser
	if err := checkEfforts(cfg, lead); err == nil || !strings.Contains(err.Error(), "xhigh, or max") {
		t.Fatalf("claude effort whatever = %v, want refused naming the levels", err)
	}
	cfg.SetActiveEffort("claude", "")
	peer := RunSpec{Homes: true, Agent: "codex", ConsultLead: "codex",
		Peers: []agents.Target{{Provider: "claude", Model: "opus", Effort: "bogus"}}}
	if err := checkEfforts(cfg, peer); err == nil || !strings.Contains(err.Error(), `not "bogus"`) {
		t.Fatalf("explicit peer at an effort it cannot take = %v, want refused", err)
	}
	role := RunSpec{Homes: true, Agent: "claude", Preset: &preset.Preset{Roles: []preset.Role{
		{Name: "fast", Mode: preset.ModeDelegate, Targets: []agents.Target{{Provider: "claude", Model: "sonnet", Effort: "bogus"}}},
	}}}
	if err := checkEfforts(cfg, role); err == nil || !strings.Contains(err.Error(), `not "bogus"`) {
		t.Fatalf("role rung at an effort it cannot take = %v, want refused", err)
	}
	// An agent that passes the level on to be judged is not second-guessed here — Codex, and
	// Antigravity, whose agy refuses a level its model family lacks before it sends anything.
	// Claude, which would quietly run at its default instead, is.
	for _, agent := range []string{"codex", "antigravity"} {
		cfg.SetActiveEffort(agent, "whatever")
		if err := checkEfforts(cfg, RunSpec{Homes: true, Agent: agent}); err != nil {
			t.Fatalf("%s effort was judged by coop: %v", agent, err)
		}
		cfg.SetActiveEffort(agent, "")
	}

	recorder := filepath.Join(t.TempDir(), "runtime.log")
	cfg.SetActiveEffort("claude", "whatever")
	code, err := runWithCompositionArtifacts(cfg, recorderRuntime(t, recorder), RunSpec{
		Image: "i", Repo: t.TempDir(), Agent: "claude", Cmd: []string{"claude"}, Homes: true, Quiet: true, Batch: true,
	}, defaultCompositionArtifactOps())
	if code != -1 || err == nil || !strings.Contains(err.Error(), "xhigh, or max") {
		t.Fatalf("box with an inexpressible effort = %d, %v", code, err)
	}
	if _, err := os.Stat(recorder); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("runtime launched with an effort the box could not carry")
	}
}

func TestCheckClaudeHaikuEffortRefusesBeforeRuntime(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node"}
	cfg.SetActiveModel("claude", "claude-haiku-4-5")
	cfg.SetActiveEffort("claude", "low")
	recorder := filepath.Join(t.TempDir(), "runtime.log")
	code, err := runWithCompositionArtifacts(cfg, recorderRuntime(t, recorder), RunSpec{
		Image: "i", Repo: t.TempDir(), Agent: "claude", Cmd: []string{"claude"}, Homes: true, Quiet: true, Batch: true,
	}, defaultCompositionArtifactOps())
	if code != -1 || err == nil || !strings.Contains(err.Error(), "without /low") {
		t.Fatalf("resolved Haiku effort = %d, %v, want refusal before runtime", code, err)
	}
	if _, err := os.Stat(recorder); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("runtime launched with unsupported Haiku effort")
	}
}

// TestLeadInstructionMount: a consult lead is ALWAYS excluded from instructionPlan, so it must
// still receive its base instructions here even with NO named peer — otherwise it would run with
// none (no box env note, no INSTRUCTIONS.md). With a peer NAMED, the second-opinion directive is
// injected and coop-consult is wired.
func TestLeadInstructionMount(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "claude", "profiles", "default"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{ConfigDir: dir, HomeInBox: "/home/node"}

	content, file, wired, ok, err := leadInstructionMount(cfg, "claude", nil, nil, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || file != "CLAUDE.md" {
		t.Fatalf("leadInstructionMount ok=%v file=%q, want true CLAUDE.md", ok, file)
	}
	if !strings.Contains(content, "Environment (coop box)") {
		t.Errorf("a consult lead with no peers must still get the box env note, got:\n%s", content)
	}
	if wired {
		t.Error("no named peer → no consult directive, so wired must be false")
	}

	// With a peer NAMED, the directive is injected and coop-consult is wired.
	content, _, wired, _, err = leadInstructionMount(cfg, "claude", nil, []string{"codex"}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !wired {
		t.Error("with a named peer, expected the consult directive to be wired")
	}
	if !strings.Contains(content, "second opinion") {
		t.Errorf("with a named peer, expected the second-opinion directive, got:\n%s", content)
	}
	if content, _, _, _, err := leadInstructionMount(cfg, "claude", nil, nil, "", true); err != nil || !strings.Contains(content, ".agent/Dockerfile installs them") {
		t.Errorf("a filtered run's lead must get the filtered box note, got %v:\n%s", err, content)
	}
}

// Every box shares ~/.cache through one volume, across repositories and accounts, and Claude Code
// keeps per-project MCP logs in ~/.cache/claude-cli-nodejs. A box with Claude in scope gets an
// empty directory of its own there, removed after the run; a box without Claude, or without the
// cache, gets nothing extra.
func TestRunGivesClaudeAPrivateCacheLogDir(t *testing.T) {
	standIn := regexp.MustCompile(`-v (\S*/coop-cache-claude-cli-nodejs-[^:\s]*):/home/node/\.cache/claude-cli-nodejs(\s|$)`)
	for _, tc := range []struct {
		name  string
		agent string
		cache bool
		want  bool
	}{{"claude with the cache", "claude", true, true}, {"codex with the cache", "codex", true, false}, {"claude without the cache", "claude", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
			recorder := filepath.Join(t.TempDir(), "runtime-args")
			code, err := Run(cfg, recorderRuntime(t, recorder), RunSpec{
				Image: "i", Repo: t.TempDir(), Cmd: []string{"true"}, Agent: tc.agent, Homes: true, Batch: true, Quiet: true, Cache: tc.cache,
			})
			if err != nil || code != 0 {
				t.Fatalf("Run = (%d, %v), want success", code, err)
			}
			args, err := os.ReadFile(recorder)
			if err != nil {
				t.Fatal(err)
			}
			match := standIn.FindStringSubmatch(string(args))
			if strings.Contains(string(args), "/home/node/.cache/cargo") || strings.Contains(string(args), "/home/node/.cache/go-mod") {
				t.Errorf("a Docker box does not share the project's downloads:\n%s", args)
			}
			if (match != nil) != tc.want {
				t.Fatalf("private Claude cache dir mounted = %t, want %t:\n%s", match != nil, tc.want, args)
			}
			if match != nil {
				if _, err := os.Stat(match[1]); !os.IsNotExist(err) {
					t.Errorf("the run's cache stand-in %s outlived the run: %v", match[1], err)
				}
			}
		})
	}
}

func TestRunPresetRoleMountsConsultWrapperAndRoleEnv(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{ConfigDir: dir, HomeInBox: "/home/node", Egress: "none"}
	seedCanonicalFixture(t, cfg, "codex", "default")
	repo := t.TempDir()
	p := &preset.Preset{Name: "council", LeadTargets: []agents.Target{{Provider: "claude"}}, Roles: []preset.Role{
		{Name: "critic", Mode: preset.ModeConsult, Targets: []agents.Target{{Provider: "codex", Model: "gpt-role"}}},
	}}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	code, err := Run(cfg, recorderRuntime(t, recorder), RunSpec{
		Image: "i", Repo: repo, Cmd: []string{"true"}, Agent: "claude", Homes: true, Batch: true, Quiet: true,
		ConsultLead: "claude", Preset: p,
	})
	if err != nil || code != 0 {
		t.Fatalf("Run = (%d, %v), want success", code, err)
	}
	args, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		":" + consult.ConsultWrapperPath + ":ro",
		"COOP_CONSULT_CRITIC_TARGETS=codex:gpt-role",
		"target=/home/node/.codex",
	} {
		if !strings.Contains(string(args), want) {
			t.Errorf("preset role runtime args missing %q:\n%s", want, args)
		}
	}
}

func TestRunDeclaredCompositionArtifactFailuresStopBeforeProvider(t *testing.T) {
	sentinel := errors.New("fixture artifact failure")
	consultPreset := func() *preset.Preset {
		return &preset.Preset{Name: "consult", LeadTargets: []agents.Target{{Provider: "claude"}}, Roles: []preset.Role{{
			Name: "critic", Mode: preset.ModeConsult, Targets: []agents.Target{{Provider: "codex", Model: "gpt-role"}}, PromptText: "consult-persona-sentinel",
		}}}
	}
	delegatePreset := func() *preset.Preset {
		return &preset.Preset{Name: "delegate", LeadTargets: []agents.Target{{Provider: "claude"}}, Roles: []preset.Role{{
			Name: "fast", Mode: preset.ModeDelegate, Targets: []agents.Target{{Provider: "codex", Model: "gpt-role"}}, PromptText: "delegate-contract-sentinel",
		}}}
	}
	nativePreset := func() *preset.Preset {
		return &preset.Preset{Name: "native", LeadTargets: []agents.Target{{Provider: "claude"}}, Roles: []preset.Role{{
			Name: "thinker", Mode: preset.ModeNative, Targets: []agents.Target{{Provider: "claude", Model: "claude-role"}}, PromptText: "native-persona-sentinel",
		}}}
	}
	normalSpec := func(p *preset.Preset) RunSpec {
		return RunSpec{Image: "i", Cmd: []string{"true"}, Agent: "claude", Homes: true, Batch: true, Quiet: true, ConsultLead: "claude", Preset: p}
	}
	tests := []struct {
		name       string
		spec       RunSpec
		want       string
		failWrite  func(string) bool
		failChmod  bool
		failAgents bool
	}{
		{"preset instruction", normalSpec(consultPreset()), "assemble lead instruction", func(content string) bool { return strings.HasPrefix(content, "# Orchestration preset") }, false, false},
		{"consult wrapper write", normalSpec(consultPreset()), "assemble consult wrapper", func(content string) bool { return content == consult.ConsultWrapper() }, false, false},
		{"consult wrapper chmod", normalSpec(consultPreset()), "make consult wrapper executable", nil, true, false},
		{"delegate wrapper write", normalSpec(delegatePreset()), "assemble delegate wrapper", func(content string) bool { return content == preset.DelegateWrapper() }, false, false},
		{"delegate wrapper chmod", normalSpec(delegatePreset()), "make delegate wrapper executable", nil, true, false},
		{"delegate contract", normalSpec(delegatePreset()), `assemble delegate role "fast" contract`, func(content string) bool { return strings.HasPrefix(content, "## fast") }, false, false},
		{"native role", normalSpec(nativePreset()), "assemble native roles for claude", nil, false, true},
		{"consult persona", normalSpec(consultPreset()), `assemble consult role "critic" persona`, func(content string) bool { return content == "consult-persona-sentinel" }, false, false},
		{"gate slot helper write", normalSpec(nil), "assemble gate slot helper", func(content string) bool { return content == GateSlotScript() }, false, false},
		{"gate slot helper chmod", normalSpec(nil), "make gate slot helper executable", nil, true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none", AutoUp: false}
			tc.spec.Repo = t.TempDir()
			recorder := filepath.Join(t.TempDir(), "runtime-args")
			artifacts := defaultCompositionArtifactOps()
			var created []string
			artifacts.writeFile = func(_, content string) (string, error) {
				if tc.failWrite != nil && tc.failWrite(content) {
					return "", sentinel
				}
				path, err := writeTempFile("", content)
				if err == nil {
					created = append(created, path)
				}
				return path, err
			}
			if tc.failChmod {
				artifacts.chmod = func(string, os.FileMode) error { return sentinel }
			}
			if tc.failAgents {
				artifacts.assembleAgentsDir = func(string, []genFile) (string, error) { return "", sentinel }
			}

			code, err := runWithCompositionArtifacts(cfg, recorderRuntime(t, recorder), tc.spec, artifacts)
			if code != -1 || err == nil || !errors.Is(err, sentinel) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Run = (%d, %v), want -1 with %q wrapping sentinel", code, err, tc.want)
			}
			if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("container run started despite assembly failure; recorder error = %v", statErr)
			}
			for _, path := range created {
				if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
					t.Errorf("temporary composition artifact %s was not removed; stat error = %v", path, statErr)
				}
			}
		})
	}
}

func TestRunRequiredBoxArtifactFailuresStopBeforeRuntime(t *testing.T) {
	pinHome(t)
	sentinel := errors.New("fixture required artifact failure")
	newFixture := func(t *testing.T, agent string) (*config.Config, RunSpec, compositionArtifactOps, string, runtime.Runtime) {
		t.Helper()
		cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none", AutoUp: false}
		spec := RunSpec{
			Image: "i", Repo: t.TempDir(), Cmd: []string{"true"}, Agent: agent,
			Homes: true, Batch: true, Quiet: true,
		}
		recorder := filepath.Join(t.TempDir(), "runtime-args")
		runtimeDir := t.TempDir()
		runtimePath := filepath.Join(runtimeDir, "docker")
		script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(recorder) + "\n"
		if err := os.WriteFile(runtimePath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return cfg, spec, defaultCompositionArtifactOps(), recorder, runtime.Runtime{Name: runtimePath}
	}
	assertStopped := func(t *testing.T, cfg *config.Config, spec RunSpec, artifacts compositionArtifactOps, recorder string, rt runtime.Runtime, want string, wantSentinel bool) {
		t.Helper()
		code, err := runWithCompositionArtifacts(cfg, rt, spec, artifacts)
		if code != -1 || err == nil || !strings.Contains(err.Error(), want) || (wantSentinel && !errors.Is(err, sentinel)) {
			t.Fatalf("Run = (%d, %v), want -1 with %q", code, err, want)
		}
		if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("container runtime was touched despite required artifact failure; recorder error = %v", statErr)
		}
	}
	assertTempIgnored := func(t *testing.T, cfg *config.Config, spec RunSpec, artifacts compositionArtifactOps, recorder string, rt runtime.Runtime) {
		t.Helper()
		var parents []string
		write := artifacts.writeFile
		artifacts.writeFile = func(parent, content string) (string, error) {
			parents = append(parents, parent)
			return write(parent, content)
		}
		if code, err := runWithCompositionArtifacts(cfg, rt, spec, artifacts); code != 0 || err != nil {
			t.Fatalf("Run with exposed TMPDIR = (%d, %v), want safe private runfiles", code, err)
		}
		if _, err := os.Stat(recorder); err != nil {
			t.Fatalf("runtime was not reached: %v", err)
		}
		root, err := filepath.EvalSymlinks(filepath.Join(cfg.ConfigDir, "runfiles"))
		if err != nil {
			t.Fatal(err)
		}
		if len(parents) == 0 {
			t.Fatal("fixture produced no private artifact")
		}
		for _, parent := range parents {
			if !pathContains(root, parent) {
				t.Fatalf("artifact parent %q is outside private runfiles %q", parent, root)
			}
		}
	}

	t.Run("credential-home TMPDIR does not redirect private copies", func(t *testing.T) {
		cfg, spec, artifacts, recorder, rt := newFixture(t, "codex")
		writeCopyFixture(t, filepath.Join(spec.Repo, ".agent", "skills", "SKILL.md"), "inside")
		if err := os.MkdirAll(cfg.AgentDir("codex"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMPDIR", cfg.AgentDir("codex"))
		assertTempIgnored(t, cfg, spec, artifacts, recorder, rt)
	})

	t.Run("ACP-alias TMPDIR does not redirect private copies", func(t *testing.T) {
		cfg, spec, artifacts, recorder, rt := newFixture(t, "codex")
		writeCopyFixture(t, filepath.Join(spec.Repo, ".agent", "skills", "SKILL.md"), "inside")
		outside := t.TempDir()
		link := filepath.Join(filepath.Join(cfg.ConfigDir, "claude", "acp-sessions"), "projects")
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMPDIR", outside)
		assertTempIgnored(t, cfg, spec, artifacts, recorder, rt)
	})

	t.Run("shared instruction read", func(t *testing.T) {
		cfg, spec, artifacts, recorder, rt := newFixture(t, "codex")
		if err := os.Mkdir(cfg.Instructions(), 0o700); err != nil {
			t.Fatal(err)
		}
		assertStopped(t, cfg, spec, artifacts, recorder, rt, "read shared instructions", false)
	})

	t.Run("selected provider instruction write", func(t *testing.T) {
		cfg, spec, artifacts, recorder, rt := newFixture(t, "codex")
		originalWrite := artifacts.writeFile
		artifacts.writeFile = func(_, content string) (string, error) {
			if strings.HasPrefix(content, boxEnvNote(false)) {
				return "", sentinel
			}
			return originalWrite("", content)
		}
		assertStopped(t, cfg, spec, artifacts, recorder, rt, "assemble instruction for codex", true)
	})

	t.Run("selected provider skills source", func(t *testing.T) {
		cfg, spec, artifacts, recorder, rt := newFixture(t, "codex")
		path := filepath.Join(spec.Repo, ".agent", "skills")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("not a directory"), 0o644); err != nil {
			t.Fatal(err)
		}
		assertStopped(t, cfg, spec, artifacts, recorder, rt, "inspect shared skills source", false)
	})

	t.Run("selected provider skills copy", func(t *testing.T) {
		cfg, spec, artifacts, recorder, rt := newFixture(t, "codex")
		source := filepath.Join(spec.Repo, ".agent", "skills")
		if err := os.MkdirAll(source, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(filepath.Join(source, "broken-pipe"), 0o600); err != nil {
			t.Fatal(err)
		}
		assertStopped(t, cfg, spec, artifacts, recorder, rt, "copy skills for codex", false)
	})

	t.Run("selected provider fallback settings", func(t *testing.T) {
		cfg, spec, artifacts, recorder, rt := newFixture(t, "claude")
		path := filepath.Join(spec.Repo, ".agent", "claude", "settings.json")
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		assertStopped(t, cfg, spec, artifacts, recorder, rt, "inspect fallback .agent/claude/settings.json for claude", false)
	})

	t.Run("assigned task Git hook", func(t *testing.T) {
		cfg, spec, artifacts, recorder, rt := newFixture(t, "")
		spec.AssignedTask = "2026-09-02-required-hook"
		artifacts.gitHookDir = func(string) (string, error) { return "", sentinel }
		assertStopped(t, cfg, spec, artifacts, recorder, rt, "prepare box Git hook", true)
	})

	t.Run("box Git config", func(t *testing.T) {
		cfg, spec, artifacts, recorder, rt := newFixture(t, "")
		originalWrite := artifacts.writeFile
		artifacts.writeFile = func(_, content string) (string, error) {
			if strings.Contains(content, "[commit]\n\tgpgsign = false") {
				return "", sentinel
			}
			return originalWrite("", content)
		}
		assertStopped(t, cfg, spec, artifacts, recorder, rt, "prepare box Git config", true)
	})
}

func TestRunUnusedProviderArtifactsAndOptionalGitIgnoreDoNotBlock(t *testing.T) {
	repo := t.TempDir()
	settings := filepath.Join(repo, ".agent", "claude", "settings.json")
	if err := os.MkdirAll(settings, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none", AutoUp: false}
	unusedInstruction := filepath.Join(cfg.AgentDir("claude"), "CLAUDE.md")
	if err := os.MkdirAll(unusedInstruction, 0o700); err != nil {
		t.Fatal(err)
	}

	const ignoreBody = "optional-global-ignore-sentinel\n"
	ignore := filepath.Join(t.TempDir(), "global-ignore")
	if err := os.WriteFile(ignore, []byte(ignoreBody), 0o644); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte("[core]\n\texcludesFile = "+ignore+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "system"))

	artifacts := defaultCompositionArtifactOps()
	originalWrite := artifacts.writeFile
	artifacts.writeFile = func(_, content string) (string, error) {
		if content == ignoreBody {
			return "", errors.New("fixture optional ignore failure")
		}
		return originalWrite("", content)
	}
	var notices []string
	ui.SetLiveSink(func(line string) { notices = append(notices, line) })
	t.Cleanup(func() { ui.SetLiveSink(nil) })
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	spec := RunSpec{
		Image: "i", Repo: repo, Cmd: []string{"true"}, Agent: "codex",
		Homes: true, Batch: true, Quiet: true,
	}
	code, err := runWithCompositionArtifacts(cfg, recorderRuntime(t, recorder), spec, artifacts)
	if err != nil || code != 0 {
		t.Fatalf("Run = (%d, %v), want success despite unused/optional artifacts", code, err)
	}
	args, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(args), boxGitIgnoreName) {
		t.Fatalf("failed optional global ignore was still wired into runtime args:\n%s", args)
	}
	if !slices.ContainsFunc(notices, func(line string) bool { return strings.Contains(line, "global Git ignore") }) {
		t.Fatalf("optional ignore failure had no warning: %v", notices)
	}
}

func TestRunActiveMCPArtifactFailuresStopBeforeProvider(t *testing.T) {
	sentinel := errors.New("fixture MCP artifact failure")
	newConfig := func(t *testing.T) *config.Config {
		t.Helper()
		configDir := t.TempDir()
		mcpFile := filepath.Join(configDir, "mcp.json")
		if err := os.WriteFile(mcpFile, []byte(`{"mcpServers":{"x":{"command":"true"}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		return &config.Config{
			ConfigDir: configDir, HomeInBox: "/home/node", MCPFile: mcpFile,
			MCPInBox: "/home/node/.mcp.json", Egress: "none", AutoUp: false,
		}
	}
	assertStopped := func(t *testing.T, cfg *config.Config, spec RunSpec, artifacts compositionArtifactOps, want string, wantSentinel bool, created *[]string) {
		t.Helper()
		recorder := filepath.Join(t.TempDir(), "runtime-args")
		code, err := runWithCompositionArtifacts(cfg, recorderRuntime(t, recorder), spec, artifacts)
		if code != -1 || err == nil || !strings.Contains(err.Error(), want) || (wantSentinel && !errors.Is(err, sentinel)) {
			t.Fatalf("Run = (%d, %v), want -1 with %q", code, err, want)
		}
		if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("container run started despite MCP assembly failure; recorder error = %v", statErr)
		}
		for _, path := range *created {
			if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("temporary MCP artifact %s was not removed; stat error = %v", path, statErr)
			}
		}
	}

	t.Run("generated config write", func(t *testing.T) {
		cfg := newConfig(t)
		seeded := map[string]string{
			"codex": "model = \"o3\"\n",
			"grok":  "model = \"grok-4\"\n",
		}
		paths := map[string]string{}
		for name, body := range seeded {
			path := filepath.Join(cfg.AgentDir(name), "config.toml")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			paths[name] = path
		}
		artifacts := defaultCompositionArtifactOps()
		var created []string
		originalWrite := artifacts.writeFile
		writes := 0
		artifacts.writeFile = func(_, content string) (string, error) {
			writes++
			if writes == 4 { // shared snapshot, claude's view, Codex overlay, then Grok overlay
				return "", sentinel
			}
			path, err := originalWrite("", content)
			if err == nil {
				created = append(created, path)
			}
			return path, err
		}
		spec := RunSpec{
			Image: "i", Repo: t.TempDir(), Cmd: []string{"codex"}, Agent: "codex",
			AgentCommand: true, Homes: true, Batch: true, Quiet: true,
			Peers: []agents.Target{{Provider: "grok"}},
		}
		assertStopped(t, cfg, spec, artifacts, "write MCP config for grok", true, &created)
		for name, path := range paths {
			after, err := os.ReadFile(path)
			if err != nil || string(after) != seeded[name] {
				t.Fatalf("%s config after later artifact failure = (%q, %v), want %q", name, after, err, seeded[name])
			}
		}
	})

	// With no MCP configured the generated file still carries the adapter's managed defaults, so
	// failing to write it stops the launch rather than starting the agent without them.
	t.Run("generated config write without MCP", func(t *testing.T) {
		cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none", AutoUp: false}
		artifacts := defaultCompositionArtifactOps()
		var created []string
		originalWrite := artifacts.writeFile
		artifacts.writeFile = func(_, content string) (string, error) {
			if strings.Contains(content, "check_for_update_on_startup") {
				return "", sentinel
			}
			path, err := originalWrite("", content)
			if err == nil {
				created = append(created, path)
			}
			return path, err
		}
		spec := RunSpec{Image: "i", Repo: t.TempDir(), Cmd: []string{"codex"}, Agent: "codex", AgentCommand: true, Homes: true, Batch: true, Quiet: true}
		assertStopped(t, cfg, spec, artifacts, "write MCP config for codex", true, &created)
	})
}

func TestRunActiveMCPDoesNotInspectOutOfScopeAdapterConfig(t *testing.T) {
	configDir := t.TempDir()
	mcpFile := filepath.Join(configDir, "mcp.json")
	if err := os.WriteFile(mcpFile, []byte(`{"mcpServers":{"x":{"command":"true"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{ConfigDir: configDir, HomeInBox: "/home/node", MCPFile: mcpFile, MCPInBox: "/home/node/.mcp.json", Egress: "none"}
	// Codex's adapter merges into its account's own config.toml, so a malformed one stops a Codex box.
	settings := filepath.Join(cfg.AgentDir("codex"), "config.toml")
	if err := os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, []byte("[malformed"), 0o600); err != nil {
		t.Fatal(err)
	}
	claude, _ := agents.Get("claude")
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	spec := RunSpec{
		Image: "i", Repo: t.TempDir(), Cmd: claude.Interactive(cfg), Agent: "claude", AgentCommand: true,
		Homes: true, Batch: true, Quiet: true,
	}
	if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
		t.Fatalf("Run = (%d, %v), want scoped Claude run to ignore Codex config", code, err)
	}
}

func TestRunDoesNotMountDirectMCPForMaintenanceCommand(t *testing.T) {
	configDir := t.TempDir()
	mcpFile := filepath.Join(configDir, "mcp.json")
	if err := os.WriteFile(mcpFile, []byte(`{"mcpServers":{"x":{"command":"true"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{ConfigDir: configDir, HomeInBox: "/home/node", MCPFile: mcpFile, MCPInBox: "/home/node/.mcp.json", Egress: "none"}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	spec := RunSpec{
		Image: "i", Repo: t.TempDir(), Cmd: []string{"sh", "/probe.sh"}, Agent: "claude",
		Homes: true, Batch: true, Quiet: true,
	}
	if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
		t.Fatalf("Run = (%d, %v), want 0, nil", code, err)
	}
	args, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(args), cfg.MCPInBox) || strings.Contains(string(args), mcpFile) {
		t.Fatalf("maintenance command received MCP authority:\n%s", args)
	}
}

// A preset or a peer cannot run with COOP_HOMES=0. Each is refused before the runtime, in the
// shared block: what needs the homes, why, and how to run it.
func TestRunDeclaredCompositionRequiresHomes(t *testing.T) {
	tests := []struct {
		name string
		spec RunSpec
		want string
	}{
		{
			name: "preset",
			spec: RunSpec{Preset: &preset.Preset{Name: "frontier"}, ConsultLead: "claude"},
			want: `Preset "frontier" needs agent homes — Its instructions, wrappers and roles mount in the agents' homes, and COOP_HOMES=0 keeps them out. — Run it with COOP_HOMES=1, the default.`,
		},
		{
			name: "explicit consult",
			spec: RunSpec{ConsultLead: "claude", Peers: []agents.Target{{Provider: "codex"}}},
			want: "Peers need agent homes — A peer's instructions, wrapper and sign-in mount in the agents' homes, and COOP_HOMES=0 keeps them out. — Run it with COOP_HOMES=1, the default.",
		},
		{
			name: "lead without peers", // a fork's agent
			spec: RunSpec{Agent: "claude", ConsultLead: "claude", AgentCommand: true},
			want: "Claude Code needs its home for this run — Its consult instructions and wrapper mount in its home, and COOP_HOMES=0 keeps it out. — Run it with COOP_HOMES=1, the default.",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.spec.Image = "i"
			tc.spec.Repo = t.TempDir()
			recorder := filepath.Join(t.TempDir(), "runtime-args")
			code, err := Run(&config.Config{ConfigDir: t.TempDir()}, recorderRuntime(t, recorder), tc.spec)
			var refusal *ui.UsageError
			if code != -1 || !errors.As(err, &refusal) || refusal.ExitCode != 1 || refusal.Error() != tc.want {
				t.Fatalf("Run = (%d, %v), want the pre-runtime refusal %q", code, err, tc.want)
			}
			if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("container run started without required homes; recorder error = %v", statErr)
			}
		})
	}
}

func TestPresetRoleTargetDefaultsDoNotInheritRawPeerOverride(t *testing.T) {
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir()}
	cfg.SetActiveModel("codex", "configured-default")
	p := &preset.Preset{Roles: []preset.Role{{Name: "thinker", Mode: preset.ModeConsult, Targets: []agents.Target{{Provider: "codex"}}}}}
	_, args, files, dirs, err := presetRoleMounts(cfg, RunSpec{
		Homes: true, Preset: p, ConsultLead: "claude",
		Peers: []agents.Target{{Provider: "codex", Model: "raw-peer-model"}},
	}, defaultCompositionArtifactOps())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, path := range files {
			_ = os.Remove(path)
		}
		for _, path := range dirs {
			_ = os.RemoveAll(path)
		}
	}()
	if !containsSeq(args, []string{"-e", "COOP_CONSULT_THINKER_TARGETS=codex:configured-default"}) {
		t.Errorf("role target must materialize its provider default, got %v", args)
	}
}

// TestAgentBaseInstructions: the box env note is always present and comes first; the user's
// shared INSTRUCTIONS.md, when present, follows it.
func TestAgentBaseInstructions(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: dir}
	got, err := agentBaseInstructions(cfg, "claude", "CLAUDE.md", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "Environment (coop box)") || !strings.Contains(got, "python (= python3)") {
		t.Errorf("box note missing/incomplete with no user file:\n%s", got)
	}
	// A tracked shadowed path reads as modified, so the note has to say what that is AND that
	// staging it would commit an empty decoy over real repository content — an agent that only
	// knows "you can't read them" still reasons its way there once per run, or sweeps them into a
	// blanket `git add -A`.
	for _, want := range []string{"shows as modified", "Never stage, commit", "git add -A"} {
		if !strings.Contains(got, want) {
			t.Errorf("box note does not warn about shadowed decoys in git status (%q):\n%s", want, got)
		}
	}
	// Toolchains: an open box's tools are built into its image from .tool-versions; a filtered box's
	// image has none, so its note must send the agent to the project's .agent/Dockerfile.
	if !strings.Contains(got, "they are built into this box's image before it starts") {
		t.Errorf("an open box's note must keep the .tool-versions promise:\n%s", got)
	}
	filtered, err := agentBaseInstructions(cfg, "claude", "CLAUDE.md", "", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{".agent/Dockerfile installs them", `"coop init --stack asdf" writes one`, "Nothing is installed when this box starts."} {
		if !strings.Contains(filtered, want) {
			t.Errorf("a filtered box's note must say where toolchains come from (%q):\n%s", want, filtered)
		}
	}
	if strings.Contains(filtered, "built into this box's image") {
		t.Errorf("a filtered box's note promises .tool-versions provisioning it can't do:\n%s", filtered)
	}
	for _, note := range []string{got, filtered} {
		if strings.Contains(note, "%!") || strings.Contains(note, "%s") {
			t.Errorf("box note has a formatting leftover:\n%s", note)
		}
	}
	os.WriteFile(filepath.Join(dir, "INSTRUCTIONS.md"), []byte("MY RULE"), 0o644)
	got, err = agentBaseInstructions(cfg, "claude", "CLAUDE.md", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if i, j := strings.Index(got, "Environment (coop box)"), strings.Index(got, "MY RULE"); i < 0 || j < 0 || i > j {
		t.Errorf("want box note then the user rule, got:\n%s", got)
	}
}

func TestSharedMemorySize(t *testing.T) {
	for limit, want := range map[string]int64{
		"": 1 << 30, "0": 1 << 30, "32m": 32 << 20, "128m": 64 << 20, "512m": 128 << 20,
		"1.5GiB": 384 << 20, "32g": 4 << 30, "4095p": 4 << 30,
	} {
		if got := SharedMemorySize(limit); got != fmt.Sprint(want) {
			t.Errorf("shared memory for %q = %s, want %d", limit, got, want)
		}
	}
}

func TestBoxLimits(t *testing.T) {
	// docker gets the caps; values come from config.
	cfg := &config.Config{Pids: "4096", Memory: "4g", CPUs: "2", NoNewPrivileges: true}
	for _, name := range []string{"docker", "/usr/local/bin/docker", "/opt/homebrew/bin/docker"} {
		rt := runtime.Runtime{Name: name}
		got := boxLimits(cfg, rt, 0)
		for _, want := range [][]string{
			{"--security-opt", "no-new-privileges"}, {"--pids-limit", "4096"},
			{"--memory", "4g"}, {"--shm-size", "1073741824"}, {"--cpus", "2"}, {"--cap-drop", "ALL"},
		} {
			if !containsSeq(got, want) {
				t.Errorf("%s: boxLimits missing %v in %v", name, want, got)
			}
		}
	}
	fraction := &config.Config{Memory: "67108864.999999999"}
	if got := boxLimits(fraction, runtime.Runtime{Name: "docker"}, 0); !containsSeq(got, []string{"--memory", "67108864"}) {
		t.Errorf("fractional memory rounded beyond the ceiling: %v", got)
	}
	// Apple `container` (and any non-OCI/unknown runtime) gets none — its CLI differs.
	if got := boxLimits(cfg, runtime.Runtime{Name: "container"}, 0); got != nil {
		t.Errorf("container runtime should get no docker flags, got %v", got)
	}
	// Off switches drop the resource/privilege flags, but --cap-drop ALL is unconditional (the
	// agent workloads need no capabilities). Shared memory is still private and bounded.
	off := &config.Config{Pids: "unlimited", NoNewPrivileges: false}
	if got := boxLimits(off, runtime.Runtime{Name: "docker"}, 0); !slices.Equal(got, []string{"--cap-drop", "ALL", "--shm-size", "1073741824"}) {
		t.Errorf("with optional limits off, want capability drop and private shared memory, got %v", got)
	}
}

func TestBuildArgs(t *testing.T) {
	cfg := &config.Config{BaseImage: "coop-box"}
	id := boxAgentIdentity()

	// Stable build pins the FROM image; fresh (coop update) floats it and adds --pull --no-cache.
	// Either way the runtime's platform flags hold the build to the platform its clients were
	// rendered for, and the staged context carries the Dockerfile.
	platform := []string{"--platform", "linux/arm64"}
	if a := baseBuildArgs(cfg, false, platform, "/ctx"); !slices.Equal(a, []string{
		"build", "--platform", "linux/arm64",
		"--build-arg", "NODE_IMAGE=" + pinnedNodeImage,
		"--build-arg", "COOP_BOX_UID=" + fmt.Sprint(id.uid),
		"--build-arg", "COOP_BOX_GID=" + fmt.Sprint(id.gid),
		"-t", "coop-box", "-f", filepath.Join("/ctx", "Dockerfile"), "/ctx",
	}) {
		t.Errorf("base cached: args=%v", a)
	}
	if a := baseBuildArgs(cfg, true, nil, "/ctx"); !slices.Equal(a, []string{
		"build", "--pull", "--no-cache",
		"--build-arg", "NODE_IMAGE=" + floatingNodeImage,
		"--build-arg", "COOP_BOX_UID=" + fmt.Sprint(id.uid),
		"--build-arg", "COOP_BOX_GID=" + fmt.Sprint(id.gid),
		"-t", "coop-box", "-f", filepath.Join("/ctx", "Dockerfile"), "/ctx",
	}) {
		t.Errorf("base fresh: args=%v", a)
	}
	// (A repo with a .agent/Dockerfile builds from a shadow-filtered staged context — see
	// TestStageBuildContext; that path lives in Build, not baseBuildArgs.)
}

// A detached fork loop's box has a readable name and a repo-scoped owner used for cleanup.
func TestAssembleArgsForkLabel(t *testing.T) {
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir(), Egress: "open"}
	mounts := []Mount{{Kind: Bind, Source: "/r", Target: "/workspace"}}
	with := assembleArgs(cfg, true, RunSpec{Image: "i", Repo: "/r", Agent: "claude", Homes: true, ForkName: "perf", ForkOwner: "v1-owner"},
		mounts, "/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	if !containsSeq(with, []string{"--label", "coop.fork=perf"}) {
		t.Errorf("a fork-loop box must be labeled coop.fork=perf: %v", with)
	}
	if !containsSeq(with, []string{"--label", "coop.fork-owner=v1-owner"}) {
		t.Errorf("a fork-loop box must carry its scoped cleanup owner: %v", with)
	}
	without := assembleArgs(cfg, true, RunSpec{Image: "i", Repo: "/r", Agent: "claude", Homes: true},
		mounts, "/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	if slices.Contains(without, "coop.fork=") || containsSeq(without, []string{"--label", "coop.fork=perf"}) {
		t.Errorf("a non-fork box must not carry a coop.fork label: %v", without)
	}
}

// Each project's boxes get the project's own ~/.cache: one project's box cannot change the modules
// another project's box uses. Forks share their project's; each isolated checkout has its own cache.
func TestEachProjectHasItsOwnCacheVolume(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	volumeOf := func(spec RunSpec) string {
		t.Helper()
		volume, _, err := projectCacheVolume(spec)
		if err != nil {
			t.Fatal(err)
		}
		return volume
	}
	first, second := volumeOf(RunSpec{Repo: a}), volumeOf(RunSpec{Repo: b})
	if first == second || !strings.HasPrefix(first, "coop-cache-") {
		t.Fatalf("two projects share a cache volume: %q, %q", first, second)
	}
	if got := volumeOf(RunSpec{Repo: b, PolicyRepo: a}); got != first {
		t.Errorf("a job run for project a uses %q, want its project's %q", got, first)
	}
	// On native Linux the volume names end in the box user's IDs, after the isolated mark.
	candidate := RunSpec{Repo: b, IsolatedParent: a, PolicyRepo: a}
	isolated, owner, err := projectCacheVolume(candidate)
	if err != nil || owner != canonicalWorkspace(b) || !strings.Contains(isolated, "-isolated-") || isolated == first || isolated == second {
		t.Fatalf("isolated volume %q owner %q err %v", isolated, owner, err)
	}
	if volumeOf(candidate) != isolated || volumeOf(RunSpec{Repo: t.TempDir(), IsolatedParent: a}) == isolated {
		t.Error("a disposable check must reuse its own cache only")
	}
	if _, _, err := projectCacheVolume(RunSpec{IsolatedParent: a}); err == nil {
		t.Error("isolated check without checkout got a volume")
	}
	if _, _, err := projectCacheVolume(RunSpec{}); err == nil {
		t.Error("a cache with no project got a volume")
	}
	cfg := &config.Config{HomeInBox: "/home/node", BaseImage: "coop-box", ConfigDir: t.TempDir()}
	args := assembleArgs(cfg, true, RunSpec{Image: "coop-box", Repo: a, Homes: true, Cache: true, cacheVolume: first},
		[]Mount{{Kind: Bind, Source: a, Target: "/workspace"}}, "/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	if strings.Contains(strings.Join(args, " "), "/home/node/.asdf") {
		t.Errorf("the base image still mounts a shared ~/.asdf:\n%v", args)
	}
}

func TestAssembleArgsSupervisedLabel(t *testing.T) {
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir()}
	mounts := []Mount{{Kind: Bind, Source: "/r", Target: "/workspace"}}

	sup := assembleArgs(cfg, true, RunSpec{Image: "i", Repo: "/r", SupervisorID: "abc123"}, mounts,
		"/d", "/dd", "/workspace", ttyStdinOnly, false, nil, nil, nil, nil, nil, "", "")
	if !containsSeq(sup, []string{"--label", "coop.supervised=1"}) {
		t.Errorf("supervised run should be tagged coop.supervised=1 so build/update restart it: %v", sup)
	}
	if !containsSeq(sup, []string{"--label", "coop.sup=abc123"}) {
		t.Errorf("supervised run should carry coop.sup=<id> for precise teardown: %v", sup)
	}

	plain := assembleArgs(cfg, true, RunSpec{Image: "i", Repo: "/r"}, mounts,
		"/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	if slices.Contains(plain, "coop.supervised=1") {
		t.Errorf("non-supervised run must not carry the supervised label: %v", plain)
	}
}

func TestAssembleArgsRunLabel(t *testing.T) {
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir()}
	mounts := []Mount{{Kind: Bind, Source: "/r", Target: "/workspace"}}

	args := assembleArgs(cfg, true, RunSpec{Image: "i", Repo: "/r", RunID: "run123"}, mounts,
		"/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
	if !containsSeq(args, []string{"--label", "coop.run=run123"}) {
		t.Errorf("loop run should carry coop.run=<id> for precise cancellation cleanup: %v", args)
	}
}

func TestAssembleArgsUsesCompleteNativeHomeForACP(t *testing.T) {
	for _, acp := range []bool{false, true} {
		for _, supervisor := range []string{"", "abc123"} {
			cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir()}
			repo := t.TempDir()
			home := scopedFixtureHome(t, cfg, "antigravity", repo, acp)
			cfg = cfg.WithNativeHomes(map[string]string{"antigravity": home})
			args := assembleArgs(cfg, true, RunSpec{Image: "i", Repo: repo, Agent: "antigravity", Homes: true, SupervisorID: supervisor, ShareACPSessions: acp}, nil, "/d", "/dd", "/workspace", ttyNone, false, nil, nil, nil, nil, nil, "", "")
			if !containsSeq(args, []string{"--mount", networkMount("bind", home, "/home/node/.gemini", false)}) {
				t.Fatal("complete home not mounted", args)
			}
			if strings.Contains(strings.Join(args, " "), "/acp-sessions/") || strings.Contains(strings.Join(args, " "), "/profiles/") {
				t.Fatal("legacy overlay mounted", args)
			}
		}
	}
}

func TestRunPreparesSharedSessionsOnlyWhenRequested(t *testing.T) {
	for _, tc := range []struct {
		name       string
		supervisor string
		share      bool
	}{
		{name: "plain"},
		{name: "supervised non-ACP", supervisor: "abc123"},
		{name: "unsupervised ACP", share: true},
		{name: "supervised ACP", supervisor: "abc123", share: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
			recorder := filepath.Join(t.TempDir(), "runtime-args")
			spec := RunSpec{
				Image: "i", Repo: t.TempDir(), Cmd: []string{"true"}, Agent: "antigravity",
				Homes: true, Batch: true, Quiet: true, SupervisorID: tc.supervisor,
				ShareACPSessions: tc.share,
			}
			if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
				t.Fatalf("Run = %d, %v; want 0, nil", code, err)
			}
			home, err := NativeHomePath(cfg, "antigravity", "default", spec.Repo, tc.share)
			if err != nil || !dirExists(home) {
				t.Fatal("selected complete home missing", err)
			}
			other, err := NativeHomePath(cfg, "antigravity", "default", spec.Repo, !tc.share)
			if err != nil || dirExists(other) {
				t.Fatal("unselected history scope created", err)
			}
			if dirExists(filepath.Join(cfg.ConfigDir, "antigravity", "acp-sessions")) {
				t.Fatal("retired global ACP store created")
			}

		})
	}
}

// agy keeps its whole home in ~/.gemini, so a box mounts Antigravity's account home, its global
// instructions (AGENTS.md) and its synthesized skills there, as the lead and as a peer alike —
// never under a ~/.antigravity folder agy would not read.
func TestRunMountsAntigravityHomeInstructionsAndSkillsUnderDotGemini(t *testing.T) {
	for _, tc := range []struct {
		name string
		spec RunSpec
	}{
		{"lead", RunSpec{Agent: "antigravity"}},
		{"peer", RunSpec{Agent: "claude", ConsultLead: "claude", Peers: []agents.Target{{Provider: "antigravity"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
			writeCopyFixture(t, filepath.Join(cfg.ConfigDir, "INSTRUCTIONS.md"), "USER RULES FIXTURE")
			repo := t.TempDir()
			writeCopyFixture(t, filepath.Join(repo, ".agent", "skills", "probe", "SKILL.md"), "---\nname: probe\n---\n")
			spec := tc.spec
			spec.Image, spec.Repo, spec.Cmd, spec.Homes, spec.Batch, spec.Quiet = "i", repo, []string{"true"}, true, true, true
			artifacts := defaultCompositionArtifactOps()
			written := map[string]string{}
			originalWrite := artifacts.writeFile
			artifacts.writeFile = func(parent, content string) (string, error) {
				path, err := originalWrite(parent, content)
				if err == nil {
					written[path] = content
				}
				return path, err
			}
			recorder := filepath.Join(t.TempDir(), "runtime-args")
			if code, err := runWithCompositionArtifacts(cfg, dockerRecorder(t, recorder), spec, artifacts); err != nil || code != 0 {
				t.Fatalf("Run = %d, %v; want 0, nil", code, err)
			}
			args := recordedRun(t, recorder)
			home, err := NativeHomePath(cfg, "antigravity", "default", repo, false)
			if err != nil {
				t.Fatal(err)
			}
			if containsSeq(args, []string{"--mount", networkMount("bind", home, "/home/node/.gemini", false)}) ||
				!containsSeq(args, []string{"--mount", networkMount("bind", filepath.Join(home, "antigravity-cli"), "/home/node/.gemini/"+conversationStore, false)}) {
				t.Error("expected the conversation store and a private settings root")
			}
			instructions, skills := false, false
			for i := 0; i+1 < len(args); i++ {
				if args[i] != "-v" {
					continue
				}
				source, target, _ := strings.Cut(args[i+1], ":")
				switch target {
				case "/home/node/.gemini/AGENTS.md:ro":
					instructions = strings.Contains(written[source], "USER RULES FIXTURE")
				case "/home/node/.gemini/skills":
					skills = true
				}
			}
			if !instructions {
				t.Errorf("Antigravity's instructions are not mounted at ~/.gemini/AGENTS.md:\n%q", args)
			}
			if !skills {
				t.Errorf("Antigravity's skills are not mounted at ~/.gemini/skills:\n%q", args)
			}
			if strings.Contains(strings.Join(args, " "), "/home/node/.antigravity") {
				t.Errorf("a mount went to ~/.antigravity, which agy never reads:\n%q", args)
			}
		})
	}
}

// frontierPreset is a loaded-preset literal for box tests (no YAML round-trip needed):
// one role per mode, matching the docs' frontier recipe.
func frontierPreset() *preset.Preset {
	return &preset.Preset{
		Name: "frontier", LeadTargets: []agents.Target{{Provider: "claude", Model: "claude-fable-5"}},
		Roles: []preset.Role{
			{Name: "critic", Mode: preset.ModeConsult, Targets: []agents.Target{{Provider: "codex", Model: "gpt-5.5"}}},
			{Name: "fast", Mode: preset.ModeDelegate, Targets: []agents.Target{{Provider: "antigravity", Model: "gemini-3.8-flash"}}},
			{Name: "thinker", Mode: preset.ModeNative, Targets: []agents.Target{{Provider: "claude", Model: "claude-opus-4-8"}}, Subagent: "deep-reasoner"},
		},
	}
}

// A preset lead's instruction file carries the generated routing contract (exact role
// invocations), keeps the base, and wires coop-consult only when a preset consult role
// or an explicit peer needs it.
func TestLeadInstructionMountPreset(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "INSTRUCTIONS.md"), []byte("BASE RULES"), 0o644)
	cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: dir}

	content, file, wired, ok, err := leadInstructionMount(cfg, "claude", frontierPreset(), nil, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || file != "CLAUDE.md" {
		t.Fatalf("mount = (file=%q, ok=%v)", file, ok)
	}
	if !wired {
		t.Error("a consult role must wire coop-consult")
	}
	for _, want := range []string{`preset "frontier"`, "coop-consult critic --fresh", "coop-delegate fast", "the deep-reasoner subagent", "BASE RULES"} {
		if !strings.Contains(content, want) {
			t.Errorf("preset lead instructions missing %q:\n%s", want, content)
		}
	}
	// With no explicit peers, the preset block needs no generic directive.
	if strings.Contains(content, "second opinion is available") {
		t.Error("preset with no explicit peers should omit the generic consult directive")
	}

	// A delegate-only preset wires no consult (nothing read-only to call).
	delegateOnly := &preset.Preset{Name: "d", LeadTargets: []agents.Target{{Provider: "claude"}},
		Roles: []preset.Role{{Name: "fast", Mode: preset.ModeDelegate, Targets: []agents.Target{{Provider: "antigravity"}}}}}
	if _, _, wired, _, err := leadInstructionMount(cfg, "claude", delegateOnly, nil, "", false); err != nil {
		t.Fatal(err)
	} else if wired {
		t.Error("a delegate-only preset must not mount coop-consult")
	}

	// An explicit peer composes with a preset instead of disappearing behind it. This
	// also wires coop-consult for a preset that has no consult roles of its own.
	content, _, wired, _, err = leadInstructionMount(cfg, "claude", delegateOnly, []string{"codex"}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !wired {
		t.Error("a delegate-only preset with an explicit peer must mount coop-consult")
	}
	for _, want := range []string{`preset "d"`, "coop-delegate fast", "coop-consult codex --fresh", "BASE RULES"} {
		if !strings.Contains(content, want) {
			t.Errorf("preset plus explicit peer instructions missing %q:\n%s", want, content)
		}
	}
}

// A preset scopes credentials precisely: the lead plus its (authed) consult/delegate
// role agents — never the blanket all-authed-peers widening, and never a native role.
func TestCredentialScopePreset(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	// All three authed with a saved sign-in.
	for _, agent := range []string{"claude", "codex", "antigravity"} {
		seedCanonicalFixture(t, cfg, agent, "default")
	}

	p := frontierPreset()
	scope := credentialScope(cfg, RunSpec{Homes: true, Agent: "claude", ConsultLead: "claude", Preset: p})
	if !slices.Equal(scope, []string{"claude", "codex", "antigravity"}) {
		t.Errorf("preset scope = %v, want [claude codex antigravity] (lead + consult + delegate)", scope)
	}

	// A consult-role-only preset must not drag in agents with no role (no blanket widening).
	oneRole := &preset.Preset{Name: "one", LeadTargets: []agents.Target{{Provider: "claude"}},
		Roles: []preset.Role{{Name: "critic", Mode: preset.ModeConsult, Targets: []agents.Target{{Provider: "codex"}}}}}
	scope = credentialScope(cfg, RunSpec{Homes: true, Agent: "claude", ConsultLead: "claude", Preset: oneRole})
	if !slices.Equal(scope, []string{"claude", "codex"}) {
		t.Errorf("one-role preset scope = %v, want [claude codex] — antigravity has no role", scope)
	}

	// Every fallback provider joins the scope before the box starts; mounting only the
	// primary rung would make a syntactically-valid ladder fail when it rotates.
	ladderRole := &preset.Preset{Name: "fallback", LeadTargets: []agents.Target{{Provider: "claude"}},
		Roles: []preset.Role{{Name: "critic", Mode: preset.ModeConsult, Targets: []agents.Target{
			{Provider: "codex", Model: "gpt-5.6-sol"},
			{Provider: "antigravity", Model: "gemini-3.8-flash"},
		}}}}
	scope = credentialScope(cfg, RunSpec{Homes: true, Agent: "claude", ConsultLead: "claude", Preset: ladderRole})
	if !slices.Equal(scope, []string{"claude", "codex", "antigravity"}) {
		t.Errorf("fallback role scope = %v, want every rung [claude codex antigravity]", scope)
	}
}

// A preset with a consult role exports COOP_PEER_MODEL_<AGENT> for scoped agents whose
// model resolves — that's how the consult wrapper learns each role's model.
func TestModelEnvArgsPreset(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	cfg.SetActiveModel("codex", "gpt-5.5")
	spec := RunSpec{Preset: frontierPreset()}
	args := modelEnvArgs(cfg, spec, []string{"codex"})
	if !containsSeq(args, []string{"-e", "COOP_PEER_MODEL_CODEX=gpt-5.5"}) {
		t.Errorf("preset consult run should export the peer model: %v", args)
	}
}

// A box whose lead cannot host one of its preset's native roles refuses before the runtime is
// touched — the last line behind every launcher's own check — rather than run the role as a
// read-only consult it was never declared to be.
func TestRunRefusesALeadThatCannotHostANativeRole(t *testing.T) {
	p := &preset.Preset{Name: "t", Dir: t.TempDir(), Roles: []preset.Role{{Name: "thinker", Mode: preset.ModeNative, Targets: []agents.Target{{Provider: "claude"}}}}}
	recorder := filepath.Join(t.TempDir(), "runtime.log")
	_, err := Run(&config.Config{}, recorderRuntime(t, recorder), RunSpec{Repo: t.TempDir(), Homes: true, Agent: "codex", ConsultLead: "codex", Preset: p})
	if err == nil || !strings.Contains(err.Error(), "thinker is a native claude subagent, but codex can lead this preset too") {
		t.Fatalf("a codex box with a native claude role = %v", err)
	}
	if _, statErr := os.Stat(recorder); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("the refused box reached the runtime: %v", statErr)
	}
}

// generatedSubagentFiles returns a coop-<role>.md (name + content) only for the un-referenced
// native role, with the role's model in its frontmatter — not for a referenced native role
// (subagent set) or non-native roles.
func TestGeneratedSubagentFiles(t *testing.T) {
	p := &preset.Preset{Roles: []preset.Role{
		{Name: "thinker", Mode: preset.ModeNative, Targets: []agents.Target{{Provider: "claude", Model: "claude-opus-4-8"}}, When: []string{"architecture"}},
		{Name: "critic", Mode: preset.ModeNative, Targets: []agents.Target{{Provider: "claude"}}, Subagent: "deep-reasoner"},
		{Name: "fast", Mode: preset.ModeDelegate, Targets: []agents.Target{{Provider: "antigravity"}}},
	}}
	claude, _ := agents.Get("claude")
	support := claude.NativeSubagents()
	got := generatedSubagentFiles(p, support)
	if len(got) != 1 || got[0].name != "coop-thinker.md" {
		t.Fatalf("want only coop-thinker.md, got %+v", got)
	}
	if !strings.Contains(got[0].content, "name: coop-thinker") || !strings.Contains(got[0].content, "model: claude-opus-4-8") {
		t.Errorf("content missing frontmatter:\n%s", got[0].content)
	}
	if generatedSubagentFiles(nil, support) != nil {
		t.Error("nil preset should yield no files")
	}
	if generatedSubagentFiles(p, agents.NativeSubagentSupport{}) != nil {
		t.Error("unsupported adapter should yield no native files")
	}
}

// assembleAgentsDir builds a temp dir with ONLY the files it is handed — the user-level agents mount.
// The repo's own .claude/agents is deliberately NOT copied in: it stays the live repo mount, so
// deleting/editing the user's subagents never drags coop's preset roles along.
func TestAssembleAgentsDir(t *testing.T) {
	dir, err := assembleAgentsDir("", []genFile{{"coop-thinker.md", "generated"}})
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "coop-thinker.md" {
		t.Fatalf("assembled dir should hold only the generated files, got %v", entries)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "coop-thinker.md")); string(b) != "generated" {
		t.Errorf("generated content mismatch: %q", b)
	}
}

// TestPresetRoleMountsNativeTargetsUserAgents: the generated native-role dir mounts as the box's
// USER-level ~/.claude/agents — never over the repo's .claude/agents, which stays the live repo
// mount the user owns.
func TestPresetRoleMountsNativeTargetsUserAgents(t *testing.T) {
	cfg := &config.Config{HomeInBox: "/home/node"}
	p := &preset.Preset{LeadTargets: []agents.Target{{Provider: "claude"}}, Roles: []preset.Role{
		{Name: "thinker", Mode: preset.ModeNative, Targets: []agents.Target{{Provider: "claude", Model: "claude-opus-4-8"}}},
	}}
	mounts, _, _, tmpDirs, err := presetRoleMounts(cfg, RunSpec{Homes: true, Preset: p, ConsultLead: "claude", Repo: t.TempDir()}, defaultCompositionArtifactOps())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, d := range tmpDirs {
			os.RemoveAll(d)
		}
	}()
	var target string
	for _, m := range mounts {
		if strings.HasSuffix(m.box, "/.claude/agents") {
			target = m.box
		}
	}
	if target != "/home/node/.claude/agents" {
		t.Fatalf("native agents mount target = %q, want /home/node/.claude/agents (user-level, not the repo's)", target)
	}
}

// The generated roles are mounted over the lead home's own agents directory, so the definitions the
// user keeps there are carried in beside them — on every provider — with a generated role winning a
// name they share. A link (an agent can plant one in its own home), a directory or an oversized file
// is left out, and the user's own directory is left as it was.
func TestPresetRoleMountsKeepTheUsersOwnAgents(t *testing.T) {
	for _, provider := range agents.Names() {
		t.Run(provider, func(t *testing.T) {
			ag, _ := agents.Get(provider)
			support := ag.NativeSubagents()
			generated, _ := support.Render(agents.NativeSubagent{Name: "coop-thinker"})
			cfg := &config.Config{HomeInBox: "/home/node", ConfigDir: t.TempDir()}
			// The lead's own definitions sit in its home at the adapter's subagent folder.
			own := filepath.Join(cfg.AgentDir(provider), strings.TrimPrefix(support.HomeDir, agents.HomeDir(provider)+"/"))
			secret := filepath.Join(t.TempDir(), "host-secret")
			for path, body := range map[string]string{
				filepath.Join(own, "user-helper.md"): "the user's helper",
				filepath.Join(own, generated):        "the user's stale copy",
				filepath.Join(own, "huge.md"):        strings.Repeat("x", maxOwnAgentFileBytes+1),
				secret:                               "HOST SECRET",
			} {
				writeCopyFixture(t, path, body)
			}
			if err := os.Symlink(secret, filepath.Join(own, "linked.md")); err != nil {
				t.Fatal(err)
			}
			// A link is left out even when it stays inside the home.
			if err := os.Symlink("user-helper.md", filepath.Join(own, "linked-sibling.md")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(own, "nested"), 0o755); err != nil {
				t.Fatal(err)
			}
			p := &preset.Preset{LeadTargets: []agents.Target{{Provider: provider}}, Roles: []preset.Role{
				{Name: "thinker", Mode: preset.ModeNative, Targets: []agents.Target{{Provider: provider}}},
			}}
			mounts, _, _, tmpDirs, err := presetRoleMounts(cfg, RunSpec{Homes: true, Preset: p, ConsultLead: provider, Repo: t.TempDir()}, defaultCompositionArtifactOps())
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				for _, d := range tmpDirs {
					os.RemoveAll(d)
				}
			}()
			dir := ""
			for _, m := range mounts {
				if m.box == "/home/node/"+support.HomeDir {
					dir = m.host
				}
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("no agents mount at %s: %v", support.HomeDir, err)
			}
			var names []string
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			slices.Sort(names)
			if want := []string{generated, "user-helper.md"}; !slices.Equal(names, want) {
				t.Fatalf("mounted agents = %v, want %v", names, want)
			}
			if data, _ := os.ReadFile(filepath.Join(dir, "user-helper.md")); string(data) != "the user's helper" {
				t.Errorf("the user's helper = %q", data)
			}
			if data, _ := os.ReadFile(filepath.Join(dir, generated)); !strings.Contains(string(data), "coop-thinker") {
				t.Errorf("the generated role lost its name to the user's copy: %q", data)
			}
			if data, _ := os.ReadFile(filepath.Join(own, generated)); string(data) != "the user's stale copy" {
				t.Errorf("the user's own directory was changed: %q", data)
			}
		})
	}
}

// The box can put anything where its home's agents directory was. The launch that copies the
// definitions must neither read through a link — even one into the home, whose files the box may
// only see covered, like the auth file a credential broker mounts over — nor wait on a FIFO.
func TestOwnAgentFilesTakeOnlyARealAgentsDirectory(t *testing.T) {
	for _, test := range []struct {
		name  string
		plant func(t *testing.T, home string)
	}{
		{"a link out of the home", func(t *testing.T, home string) {
			hostDir := t.TempDir()
			writeCopyFixture(t, filepath.Join(hostDir, "id_rsa"), "HOST SECRET")
			if err := os.Symlink(hostDir, filepath.Join(home, "agents")); err != nil {
				t.Fatal(err)
			}
		}},
		{"a link into the home", func(t *testing.T, home string) {
			writeCopyFixture(t, filepath.Join(home, ".credentials.json"), "REAL CREDENTIAL")
			if err := os.Symlink(".", filepath.Join(home, "agents")); err != nil {
				t.Fatal(err)
			}
		}},
		{"a FIFO", func(t *testing.T, home string) {
			if err := syscall.Mkfifo(filepath.Join(home, "agents"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			test.plant(t, home)
			done := make(chan []genFile, 1)
			go func() { done <- ownAgentFiles(home, "claude", ".claude/agents") }()
			select {
			case own := <-done:
				if len(own) != 0 {
					t.Fatalf("read through %s: %+v", test.name, own)
				}
			case <-time.After(wait.Deadline):
				t.Fatalf("the launch blocked on %s", test.name)
			}
		})
	}
}

func TestOwnAgentFilesRefuseAnOversizedDirectoryListing(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "agents")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= maxOwnAgentFiles; i++ {
		writeCopyFixture(t, filepath.Join(dir, fmt.Sprintf("helper-%03d.md", i)), "helper")
	}
	if got := ownAgentFiles(home, "claude", ".claude/agents"); len(got) != 0 {
		t.Fatalf("oversized agent directory returned %d definitions, want a bounded refusal", len(got))
	}
}

func TestPresetRoleMountsExportsFallbackTargets(t *testing.T) {
	cfg := &config.Config{HomeInBox: "/home/node"}
	p := &preset.Preset{LeadTargets: []agents.Target{{Provider: "claude"}}, Roles: []preset.Role{
		{Name: "critic", Mode: preset.ModeConsult, Targets: []agents.Target{
			{Provider: "codex", Model: "gpt-5.6-sol", Effort: "xhigh"},
			{Provider: "grok", Model: "grok-4.5", Effort: "high"},
		}},
		{Name: "fast", Mode: preset.ModeDelegate, Targets: []agents.Target{
			{Provider: "antigravity", Model: "gemini-3.8-flash"},
			{Provider: "codex", Model: "gpt-5.4-mini"},
		}},
	}}
	_, args, tmpFiles, tmpDirs, err := presetRoleMounts(cfg, RunSpec{Homes: true, Preset: p, ConsultLead: "claude"}, defaultCompositionArtifactOps())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, path := range tmpFiles {
			os.Remove(path)
		}
		for _, path := range tmpDirs {
			os.RemoveAll(path)
		}
	}()
	for _, want := range [][]string{
		{"-e", "COOP_CONSULT_CRITIC_TARGETS=codex:gpt-5.6-sol/xhigh grok:grok-4.5/high"},
		{"-e", "COOP_DELEGATE_FAST_TARGETS=antigravity:gemini-3.8-flash codex:gpt-5.4-mini"},
	} {
		if !containsSeq(args, want) {
			t.Errorf("role mount args missing %v: %v", want, args)
		}
	}
}

// bp returns a pointer to b — for project.Box's *bool toggles in tests.
func bp(b bool) *bool { return &b }

// TestApplyProjectPolicy: the committed .agent/project.yaml box: policy overlays cfg ONLY where the
// user didn't explicitly set the matching COOP_* — an explicit setting always wins, egress can only
// tighten, and the shared Config is never mutated.
func TestApplyProjectPolicy(t *testing.T) {
	// No box: section → cfg returned unchanged (same pointer).
	base := &config.Config{Egress: "open", AutoUp: true, Pids: "4096"}
	if got := applyProjectPolicy(base, &project.Project{}, &RunSpec{}); got != base {
		t.Error("an empty box: policy must return cfg untouched")
	}

	// Policy fills UNSET knobs: egress tightens to none, caps + auto_up apply, network toggles spec.
	cfg := &config.Config{Egress: "open", AutoUp: true, Pids: "4096", Memory: ""}
	spec := RunSpec{Network: true}
	pol := &project.Project{Box: project.Box{Egress: "none", AutoUp: bp(false), Network: bp(false), Memory: "2g", Pids: "1024"}}
	got := applyProjectPolicy(cfg, pol, &spec)
	if got.Egress != "none" || got.AutoUp || got.Memory != "2g" || got.Pids != "1024" {
		t.Errorf("policy not applied to unset knobs: %+v", got)
	}
	if spec.Network {
		t.Error("box.network:false must turn off spec.Network")
	}
	if cfg.Egress != "open" || !cfg.AutoUp || cfg.Pids != "4096" {
		t.Errorf("the shared Config must NOT be mutated, got %+v", cfg)
	}

	// Under the filtered default the file's open would widen, and only coop approve grants that
	// (network admission): the overlay leaves the default in place, which fails closed without a
	// capture.
	widened := applyProjectPolicy(&config.Config{Egress: "filtered"}, &project.Project{Box: project.Box{Egress: "open"}}, &RunSpec{})
	if widened.Egress != "filtered" {
		t.Errorf("box.egress:open widened an unadmitted launch to %q", widened.Egress)
	}

	// An EXPLICIT env setting beats the file — the repo can't override the user's own choice.
	conf := filepath.Join(t.TempDir(), "coop.conf")
	if err := os.WriteFile(conf, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_CONF", conf)
	t.Setenv("COOP_EGRESS", "open")
	t.Setenv("COOP_MEMORY", "8g")
	expl, err := config.Load() // Egress=open, Memory=8g, both explicit
	if err != nil {
		t.Fatal(err)
	}
	got2 := applyProjectPolicy(expl, &project.Project{Box: project.Box{Egress: "none", Memory: "2g"}}, &RunSpec{})
	if got2.Egress != "open" {
		t.Errorf("explicit COOP_EGRESS=open must beat box.egress:none, got %q", got2.Egress)
	}
	if got2.Memory != "8g" {
		t.Errorf("explicit COOP_MEMORY must beat box.memory, got %q", got2.Memory)
	}
}

// The committed file can only LOWER the fork-bomb cap: a box can edit it, so raising or removing
// the cap needs the person's own COOP_PIDS, which still wins either way.
func TestProjectPolicyOnlyLowersThePidsCap(t *testing.T) {
	cfg := &config.Config{Pids: "4096"}
	for file, want := range map[string]string{"1024": "1024", "4096": "4096", "8192": "4096", "0": "4096", "unlimited": "4096"} {
		if got := applyProjectPolicy(cfg, &project.Project{Box: project.Box{Pids: file}}, &RunSpec{}); got.Pids != want {
			t.Errorf("box.pids %q gave a %q cap, want %q", file, got.Pids, want)
		}
	}
	conf := filepath.Join(t.TempDir(), "coop.conf")
	if err := os.WriteFile(conf, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COOP_CONF", conf)
	t.Setenv("COOP_PIDS", "unlimited")
	expl, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := applyProjectPolicy(expl, &project.Project{Box: project.Box{Pids: "1024"}}, &RunSpec{}); got.Pids != "unlimited" {
		t.Errorf("explicit COOP_PIDS=unlimited must beat box.pids, got %q", got.Pids)
	}
}

func TestSynthSkillsMounts(t *testing.T) {
	pinHome(t)
	copies := copyParent(t)
	repo := t.TempDir()
	mkdir := func(p string) {
		if err := os.MkdirAll(filepath.Join(repo, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Each synthesized mount is a copy the test must remove, or copyParent fails it.
	synth := func() ([]extraMount, error) {
		t.Helper()
		mounts, temps, err := synthSkillsMounts(repo, "/home/node", copies, []string{"antigravity", "claude", "codex", "grok"})
		for _, temp := range temps {
			t.Cleanup(func() { _ = os.RemoveAll(temp) })
		}
		return mounts, err
	}
	// No .agent/skills → nothing to synthesize.
	if got, err := synth(); err != nil || got != nil {
		t.Errorf("no .agent/skills → no mounts, got %v", got)
	}
	// .agent/skills present, no per-agent skills dirs → synthesize for skills-capable agents only.
	mkdir(".agent/skills")
	got, err := synth()
	if err != nil {
		t.Fatal(err)
	}
	boxPaths := map[string]bool{}
	for _, m := range got {
		boxPaths[m.box] = true
	}
	// Antigravity's client keeps its home in ~/.gemini, so its user-level skills go there.
	for _, want := range []string{"/home/node/.gemini/skills", "/home/node/.claude/skills", "/home/node/.codex/skills", "/home/node/.grok/skills"} {
		if !boxPaths[want] {
			t.Errorf("%s should be synthesized for a skills-capable agent: %v", want, got)
		}
	}
	// A .gemini/skills folder is no project skills dir of Antigravity's (it reads .agents/), so it
	// does not stop the synthesis.
	mkdir(".gemini/skills")
	if got, err = synth(); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(got, func(m extraMount) bool { return m.box == "/home/node/.gemini/skills" }) {
		t.Errorf("a repo .gemini/skills suppressed Antigravity's synthesis: %v", got)
	}
	// The repo's OWN skills dir wins — no synthesis for that agent (project beats user).
	mkdir(".claude/skills")
	mkdir(".grok/skills")
	mkdir(".agents/skills")
	got, err = synth()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range got {
		if m.box == "/home/node/.claude/skills" || m.box == "/home/node/.grok/skills" || m.box == "/home/node/.gemini/skills" {
			t.Errorf("repo has its own skills dir → must not synthesize a user-level one: %v", got)
		}
	}
	if len(got) != 1 || got[0].box != "/home/node/.codex/skills" {
		t.Errorf("only Codex lacks a project skills dir, got %v", got)
	}
}

func TestSynthSkillsMountsFallsBackToClaudeSource(t *testing.T) {
	pinHome(t)
	copies := copyParent(t)
	repo := t.TempDir()
	writeSkill := func(root, name string) {
		t.Helper()
		path := filepath.Join(repo, root, name, "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	findMount := func(mounts []extraMount, boxPath string) string {
		t.Helper()
		for _, mount := range mounts {
			if mount.box == boxPath {
				return mount.host
			}
		}
		return ""
	}
	removeTemps := func(paths []string) {
		t.Helper()
		for _, path := range paths {
			if err := os.RemoveAll(path); err != nil {
				t.Error(err)
			}
		}
	}

	writeSkill(".claude/skills", "claude-only")
	mounts, temps, err := synthSkillsMounts(repo, "/home/node", copies, []string{"claude", "codex", "antigravity"})
	if err != nil {
		t.Fatal(err)
	}
	for agent, boxPath := range map[string]string{"codex": "/home/node/.codex/skills", "antigravity": "/home/node/.gemini/skills"} {
		skills := findMount(mounts, boxPath)
		if skills == "" {
			t.Fatalf("%s skills were not synthesized from .claude/skills: %v", agent, mounts)
		}
		if _, err := os.Stat(filepath.Join(skills, "claude-only", "SKILL.md")); err != nil {
			t.Errorf("synthesized %s skills missed Claude source content: %v", agent, err)
		}
	}
	if got := findMount(mounts, "/home/node/.claude/skills"); got != "" {
		t.Errorf("project .claude/skills should suppress Claude synthesis, got %q", got)
	}
	removeTemps(temps)

	writeSkill(".agent/skills", "agent-first")
	mounts, temps, err = synthSkillsMounts(repo, "/home/node", copies, []string{"codex"})
	if err != nil {
		t.Fatal(err)
	}
	codexSkills := findMount(mounts, "/home/node/.codex/skills")
	if codexSkills == "" {
		t.Fatalf("Codex skills were not synthesized from .agent/skills: %v", mounts)
	}
	if _, err := os.Stat(filepath.Join(codexSkills, "agent-first", "SKILL.md")); err != nil {
		t.Errorf(".agent/skills did not win source priority: %v", err)
	}
	if _, err := os.Stat(filepath.Join(codexSkills, "claude-only", "SKILL.md")); !os.IsNotExist(err) {
		t.Errorf("synthesis merged lower-priority Claude skills: %v", err)
	}
	removeTemps(temps)

	symlinkRepo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(symlinkRepo, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(symlinkRepo, ".project-skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../.project-skills", filepath.Join(symlinkRepo, ".claude", "skills")); err != nil {
		t.Fatal(err)
	}
	if mounts, _, err := synthSkillsMounts(symlinkRepo, "/home/node", copies, []string{"codex"}); err != nil || mounts != nil {
		t.Errorf("symlinked .claude/skills should not become the shared source: %v", mounts)
	}
}

func TestSynthHomeFallbackMounts(t *testing.T) {
	pinHome(t)
	copies := copyParent(t)
	const home = "/home/node"
	const settingsBody = `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"$CLAUDE_CONFIG_DIR/hooks/commit-gate.sh"}]}]}}`
	const hookBody = "#!/bin/sh\nexit 0\n"

	write := func(t *testing.T, repo, rel, body string, perm os.FileMode) {
		t.Helper()
		path := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), perm); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, perm); err != nil {
			t.Fatal(err)
		}
	}
	writeSource := func(t *testing.T, repo string) {
		t.Helper()
		write(t, repo, ".agent/claude/settings.json", settingsBody, 0o644)
		write(t, repo, ".agent/claude/hooks/commit-gate.sh", hookBody, 0o755)
	}
	targets := func(mounts []extraMount) map[string]string {
		out := map[string]string{}
		for _, m := range mounts {
			out[m.box] = m.host
		}
		return out
	}
	cleanup := func(t *testing.T, dirs []string) {
		t.Helper()
		for _, dir := range dirs {
			dir := dir
			t.Cleanup(func() { os.RemoveAll(dir) })
		}
	}

	t.Run("non-Claude scope skips synthesis", func(t *testing.T) {
		repo := t.TempDir()
		writeSource(t, repo)
		if got, dirs, err := synthHomeFallbackMounts(repo, home, copies, []string{"codex", "antigravity"}); err != nil || got != nil || dirs != nil {
			t.Fatalf("non-Claude run synthesized mounts=%v dirs=%v", got, dirs)
		}
	})

	t.Run("absent source skips synthesis", func(t *testing.T) {
		if got, dirs, err := synthHomeFallbackMounts(t.TempDir(), home, copies, []string{"claude"}); err != nil || got != nil || dirs != nil {
			t.Fatalf("absent source synthesized mounts=%v dirs=%v", got, dirs)
		}
	})

	t.Run("source artifacts synthesize isolated user-level copies", func(t *testing.T) {
		repo := t.TempDir()
		writeSource(t, repo)
		mounts, dirs, err := synthHomeFallbackMounts(repo, home, copies, []string{"claude"})
		if err != nil {
			t.Fatal(err)
		}
		cleanup(t, dirs)

		byTarget := targets(mounts)
		settingsHost, ok := byTarget[home+"/.claude/settings.json"]
		if !ok {
			t.Fatalf("missing settings mount in %v", mounts)
		}
		hooksHost, ok := byTarget[home+"/.claude/hooks"]
		if !ok {
			t.Fatalf("missing hooks mount in %v", mounts)
		}
		if len(dirs) != 2 {
			t.Fatalf("cleanup dirs = %v, want settings + hooks temp dirs", dirs)
		}
		// The copy stands in for the home's settings.json, which skips Claude's bypass warning: it holds
		// the project's own settings, unchanged, and that answer, which the source does not set.
		var copied, source map[string]any
		got, err := os.ReadFile(settingsHost)
		if err != nil || json.Unmarshal(got, &copied) != nil || json.Unmarshal([]byte(settingsBody), &source) != nil {
			t.Fatalf("settings copy = %q, %v; want the source's JSON", got, err)
		}
		if !reflect.DeepEqual(copied["hooks"], source["hooks"]) || copied["skipDangerousModePermissionPrompt"] != true {
			t.Fatalf("settings copy = %q; want the project's hooks unchanged and the bypass warning skipped", got)
		}
		if dirExists(filepath.Join(filepath.Dir(settingsHost), "hooks")) {
			t.Fatal("settings temp copy must contain only settings.json, not the hooks tree")
		}
		hookPath := filepath.Join(hooksHost, "commit-gate.sh")
		if got, err := os.ReadFile(hookPath); err != nil || string(got) != hookBody {
			t.Fatalf("hook copy = %q, %v; want exact source bytes", got, err)
		}
		if fi, err := os.Stat(hookPath); err != nil || fi.Mode()&0o100 == 0 {
			t.Fatalf("hook copy is missing or not executable: %v", err)
		}

		if err := os.WriteFile(settingsHost, []byte("mutated"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(hookPath, []byte("mutated"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(filepath.Join(repo, ".agent/claude/settings.json")); string(got) != settingsBody {
			t.Fatalf("source settings mutated through temp copy: %q", got)
		}
		if got, _ := os.ReadFile(filepath.Join(repo, ".agent/claude/hooks/commit-gate.sh")); string(got) != hookBody {
			t.Fatalf("source hook mutated through temp copy: %q", got)
		}
	})

	t.Run("project artifacts win independently", func(t *testing.T) {
		repo := t.TempDir()
		writeSource(t, repo)
		write(t, repo, ".claude/settings.json", `{"project":true}`, 0o644)
		write(t, repo, ".claude/hooks/commit-gate.sh", hookBody, 0o755)
		if got, dirs, err := synthHomeFallbackMounts(repo, home, copies, []string{"claude"}); err != nil || got != nil || dirs != nil {
			t.Fatalf("project artifacts should suppress synthesis, got mounts=%v dirs=%v", got, dirs)
		}

		settingsOnly := t.TempDir()
		writeSource(t, settingsOnly)
		write(t, settingsOnly, ".claude/settings.json", `{"project":true}`, 0o644)
		got, dirs, err := synthHomeFallbackMounts(settingsOnly, home, copies, []string{"claude"})
		if err != nil {
			t.Fatal(err)
		}
		cleanup(t, dirs)
		byTarget := targets(got)
		if _, ok := byTarget[home+"/.claude/settings.json"]; ok {
			t.Fatalf("project settings must suppress settings synthesis: %v", got)
		}
		if _, ok := byTarget[home+"/.claude/hooks"]; !ok {
			t.Fatalf("project settings alone must not suppress hooks synthesis: %v", got)
		}

		hooksOnly := t.TempDir()
		writeSource(t, hooksOnly)
		write(t, hooksOnly, ".claude/hooks/commit-gate.sh", hookBody, 0o755)
		got, dirs, err = synthHomeFallbackMounts(hooksOnly, home, copies, []string{"claude"})
		if err != nil {
			t.Fatal(err)
		}
		cleanup(t, dirs)
		byTarget = targets(got)
		if _, ok := byTarget[home+"/.claude/hooks"]; ok {
			t.Fatalf("project hooks must suppress hooks synthesis: %v", got)
		}
		if _, ok := byTarget[home+"/.claude/settings.json"]; !ok {
			t.Fatalf("project hooks alone must not suppress settings synthesis: %v", got)
		}
	})

	// The box reads the copy as the home's settings.json. A source that already skips the warning, and
	// one Claude would refuse as JSON, are copied as they are: only a missing answer is filled in.
	t.Run("only a missing answer is filled into the settings copy", func(t *testing.T) {
		for name, body := range map[string]string{
			"already answers": `{"skipDangerousModePermissionPrompt":true,"theme":"light","sandbox":{"enabled":true,"failIfUnavailable":true}}`,
			"not JSON":        `{"hooks":`,
		} {
			repo := t.TempDir()
			write(t, repo, ".agent/claude/settings.json", body, 0o644)
			mounts, dirs, err := synthHomeFallbackMounts(repo, home, copies, []string{"claude"})
			if err != nil {
				t.Fatal(err)
			}
			cleanup(t, dirs)
			host, ok := targets(mounts)[home+"/.claude/settings.json"]
			if !ok {
				t.Fatalf("%s: missing settings mount in %v", name, mounts)
			}
			if got, err := os.ReadFile(host); err != nil || string(got) != body {
				t.Errorf("%s: settings copy = %q, %v; want the source's exact bytes", name, got, err)
			}
		}
	})

	t.Run("each source artifact can synthesize alone", func(t *testing.T) {
		settingsOnly := t.TempDir()
		write(t, settingsOnly, ".agent/claude/settings.json", settingsBody, 0o644)
		got, dirs, err := synthHomeFallbackMounts(settingsOnly, home, copies, []string{"claude"})
		if err != nil {
			t.Fatal(err)
		}
		cleanup(t, dirs)
		byTarget := targets(got)
		if _, ok := byTarget[home+"/.claude/settings.json"]; !ok {
			t.Fatalf("settings-only source should synthesize settings: %v", got)
		}
		if _, ok := byTarget[home+"/.claude/hooks"]; ok {
			t.Fatalf("settings-only source should not synthesize hooks: %v", got)
		}

		hooksOnly := t.TempDir()
		write(t, hooksOnly, ".agent/claude/hooks/commit-gate.sh", hookBody, 0o755)
		got, dirs, err = synthHomeFallbackMounts(hooksOnly, home, copies, []string{"claude"})
		if err != nil {
			t.Fatal(err)
		}
		cleanup(t, dirs)
		byTarget = targets(got)
		if _, ok := byTarget[home+"/.claude/hooks"]; !ok {
			t.Fatalf("hooks-only source should synthesize hooks: %v", got)
		}
		if _, ok := byTarget[home+"/.claude/settings.json"]; ok {
			t.Fatalf("hooks-only source should not synthesize settings: %v", got)
		}
	})
}

func TestRunSynthesizesClaudeConfigForClaudeScope(t *testing.T) {
	pinHome(t)
	write := func(t *testing.T, repo, rel, body string, perm os.FileMode) {
		t.Helper()
		path := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), perm); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, perm); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name         string
		agent        string
		wantSettings bool
		wantHooks    bool
	}{
		{"Claude run gets fallback config", "claude", true, true},
		{"Codex run skips Claude fallback config", "codex", false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := t.TempDir()
			write(t, repo, ".agent/claude/settings.json", `{"hooks":{}}`, 0o644)
			write(t, repo, ".agent/claude/hooks/commit-gate.sh", "#!/bin/sh\nexit 0\n", 0o755)
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none"}
			recorder := filepath.Join(t.TempDir(), "runtime-args")
			spec := RunSpec{Image: "i", Repo: repo, Cmd: []string{"true"}, Agent: c.agent, Homes: true, Batch: true, Quiet: true}
			if code, err := Run(cfg, recorderRuntime(t, recorder), spec); err != nil || code != 0 {
				t.Fatalf("Run = %d, %v; want 0, nil", code, err)
			}
			args, err := os.ReadFile(recorder)
			if err != nil {
				t.Fatal(err)
			}
			hasSettings := strings.Contains(string(args), ":/home/node/.claude/settings.json")
			hasHooks := strings.Contains(string(args), ":/home/node/.claude/hooks")
			if hasSettings != c.wantSettings {
				t.Fatalf("settings mount present=%v, want %v in:\n%s", hasSettings, c.wantSettings, args)
			}
			if hasHooks != c.wantHooks {
				t.Fatalf("hooks mount present=%v, want %v in:\n%s", hasHooks, c.wantHooks, args)
			}
			for _, target := range []string{"/home/node/.claude/settings.json", "/home/node/.claude/hooks"} {
				count := 0
				for _, arg := range strings.Fields(string(args)) {
					// Fallbacks are writable private copies, unlike read-only instruction mounts.
					host, found := strings.CutSuffix(arg, ":"+target)
					if !found {
						continue
					}
					count++
					if _, err := os.Lstat(host); !os.IsNotExist(err) {
						t.Errorf("temporary mount source %s remains after Run: %v", host, err)
					}
				}
				want := 0
				if c.agent == "claude" {
					want = 1
				}
				if count != want {
					t.Fatalf("private writable %s mounts = %d, want%d in:\n%s", target, count, want, args)
				}
			}
		})
	}
}

// Logical runs use private Compose ownership even when another box is recorded in the checkout.
// Actual concurrent mount safety is enforced by the shared/exclusive launch barrier.
func TestRunScopesSidecarsBesideAnotherRecordedBox(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"),
		[]byte("services:\n  db:\n    image: postgres:18\n    expose: [5432]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	other, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{Kind: forkspace.ExecutionLocalLoop, Workspace: repo})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forkspace.EndExecution(repo, other) })

	dir := t.TempDir()
	recorder := filepath.Join(dir, "runtime-args")
	started := filepath.Join(dir, "services-started")
	shim := filepath.Join(dir, "rt")
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + strconv.Quote(recorder) + "\n" +
		"case \"$*\" in\n" +
		"  *\"config --services\"*) printf '%s\\n' db ;;\n" +
		"  *\"config --format json\"*) printf '%s\\n' '{\"services\":{\"db\":{\"expose\":[\"5432\"]}}}' ;;\n" +
		"  *\"up -d --wait\"*) touch " + strconv.Quote(started) + " ;;\n" +
		"esac\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		ConfigDir: t.TempDir(), HomeInBox: "/home/node",
		Egress: "open", AutoUp: true, ServicesNet: "ordinary-shared-network",
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	spec := RunSpec{
		Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"true"},
		Network: true, Batch: true, Quiet: true, Ctx: ctx, RunID: "run-one",
	}
	done := make(chan struct{})
	go func() {
		_, _ = Run(cfg, runtime.Runtime{Name: shim}, spec)
		close(done)
	}()
	wait.ForFile(t, started) // a stop before this keeps the services from starting at all
	cancel()
	<-done

	data, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	args := string(data)
	if !strings.Contains(args, "up -d --wait --remove-orphans") {
		t.Fatalf("private sibling services were not started beside a recorded box:\n%s", args)
	}
	if !strings.Contains(args, "compose -p "+ComposeProjectFor(repo, "run-one")) {
		t.Fatalf("logical run did not get its own Compose project:\n%s", args)
	}
}

// A generated role file's NAME comes from the lead adapter's renderer, so it is data, not a path:
// `filepath.Join(dir, "../x.md")` lands outside the temp dir coop mounts read-only. A name that is
// not a plain local leaf is refused — never cleaned into something that happens to work.
func TestAssembleAgentsDirRejectsNonLeafNames(t *testing.T) {
	for _, tc := range []struct{ label, name string }{
		{"parent escape", "../escape.md"},
		{"subdirectory", "a/b.md"},
		{"dot", "."},
		{"dot dot", ".."},
		{"absolute", "/etc/coop-role.md"},
		{"empty", ""},
	} {
		t.Run(tc.label, func(t *testing.T) {
			parent := t.TempDir()
			dir, err := assembleAgentsDir(parent, []genFile{{tc.name, "generated"}})
			if err == nil {
				t.Errorf("assembleAgentsDir accepted %q and built %s", tc.name, dir)
			}
			entries, readErr := os.ReadDir(parent)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if len(entries) != 0 {
				var left []string
				for _, e := range entries {
					left = append(left, e.Name())
				}
				t.Errorf("name %q left %v under the parent; nothing may be written outside the temp dir, and the temp dir must be removed", tc.name, left)
			}
		})
	}
}

// The companion inventory becomes one bind mount and one env pair each, straight onto the container
// argv. It is bounded, and an inventory over the bound is REFUSED — a silently shortened list would
// start a box missing repositories the caller believes it has.
func TestCompanionRepositoryMountsBoundsTheInventory(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	inventory := func(n int) []CompanionRepository {
		out := make([]CompanionRepository, 0, n)
		for i := range n {
			name := fmt.Sprintf("repo%d", i)
			host := filepath.Join(base, name)
			if err := os.Mkdir(host, 0o755); err != nil && !os.IsExist(err) {
				t.Fatal(err)
			}
			out = append(out, CompanionRepository{Name: name, HostPath: host, BaseCommit: strings.Repeat("a", 40)})
		}
		return out
	}
	mounts, environment, err := companionRepositoryMounts(inventory(MaxCompanionRepositories))
	if err != nil || len(mounts) != MaxCompanionRepositories || len(environment) != MaxCompanionRepositories {
		t.Fatalf("exactly %d companions = %d mounts, %d env, %v; want them all accepted", MaxCompanionRepositories, len(mounts), len(environment), err)
	}
	mounts, environment, err = companionRepositoryMounts(inventory(MaxCompanionRepositories + 1))
	if err == nil || !strings.Contains(err.Error(), strconv.Itoa(MaxCompanionRepositories)) {
		t.Fatalf("over-limit inventory = %v, want a refusal naming the %d limit", err, MaxCompanionRepositories)
	}
	if len(mounts) != 0 || len(environment) != 0 {
		t.Fatalf("refused inventory still produced %d mounts and %d env entries; it must not be truncated to the cap", len(mounts), len(environment))
	}
}

// Check the complete emitted mount plan, not only its config ancestors. The
// sole authority-tree exception is an exact, locally generated mount source
// recorded by composition; the runfiles directory itself is never exposed.
func (f *filteredExecution) validateMounts(options, files, directories []string) error {
	return f.validateMountsContext(context.Background(), options, files, directories)
}

// prepareBoxEnvFile picks the env file a run passes to the runtime. Credential scope: the shared
// env file is passed in, but a scoped run strips token keys for agents it has no business reading
// and for a provider whose selected named account must not be shadowed by its global env token.
// Non-agent runtime vars always pass through; assembleArgs computes the same provider scope for
// the home mounts. tmp is the generated file the caller removes after the run ("" when the shared
// file is used as is, or none applies).
func prepareBoxEnvFile(cfg *config.Config, spec RunSpec, artifacts compositionArtifactOps, projectEnv map[string]string) (envFile, tmp string, err error) {
	return prepareBoxEnvFileWithMarkers(cfg, spec, artifacts, projectEnv, nil)
}

func TestFutureAuthorityRootOverlap(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "FutureAuthority")
	for _, test := range []struct {
		name, path string
		overlap    bool
	}{
		{"exact", root, true}, {"child", filepath.Join(root, "secret"), true},
		{"case", filepath.Join(base, "futureauthority", "secret"), true},
		{"parent", base, false}, {"sibling prefix", root + "-other", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := hostSourceOverlap([]string{test.path}, []MCPSourceRoot{{Path: root, Kind: "future authority"}})
			if err != nil || (got != nil) != test.overlap {
				t.Fatalf("overlap: %+v %v", got, err)
			}
		})
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inspection created future root: %v", err)
	}
}

func TestCompanionRepositoryInventoryRejectsPartialAuthority(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(base, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	valid := CompanionRepository{Name: "first", HostPath: base, BaseCommit: strings.Repeat("a", 40)}
	for _, test := range []struct{ name, value, field string }{
		{"duplicate", "first", "name"}, {"reserved", "primary", "name"}, {"leading punctuation", "-bad", "name"},
		{"traversal", "../bad", "name"}, {"long name", strings.Repeat("a", 49), "name"},
		{"relative", "relative", "path"}, {"unclean", base + "/../elsewhere", "path"}, {"symlink", link, "path"}, {"file", file, "path"},
		{"short commit", strings.Repeat("a", 39), "commit"}, {"uppercase commit", strings.Repeat("A", 40), "commit"}, {"nonhex", strings.Repeat("g", 64), "commit"},
	} {
		t.Run(test.name, func(t *testing.T) {
			second := valid
			second.Name = "second"
			switch test.field {
			case "name":
				second.Name = test.value
			case "path":
				second.HostPath = test.value
			case "commit":
				second.BaseCommit = test.value
			}
			mounts, env, err := companionRepositoryMounts([]CompanionRepository{valid, second})
			if err == nil || mounts != nil || env != nil {
				t.Fatalf("partial inventory returned: %+v %+v %v", mounts, env, err)
			}
		})
	}
	for _, size := range []int{40, 64} {
		companion := valid
		companion.Name = "a-_" + strings.Repeat("b", 45)
		companion.BaseCommit = strings.Repeat("b", size)
		mounts, env, err := companionRepositoryMounts([]CompanionRepository{companion})
		target := "/coop/repositories/" + companion.Name
		if err != nil || len(mounts) != 1 || len(env) != 1 {
			t.Fatalf("valid boundary: %+v %+v %v", mounts, env, err)
		}
		if !mounts[0].RO || mounts[0].Source != base || mounts[0].Target != target || env[0].Path != target || env[0].BaseCommit != companion.BaseCommit {
			t.Fatalf("wrong authority: %+v %+v", mounts, env)
		}
	}
}

func TestFitProjectLimits(t *testing.T) {
	probes := 0
	capacity := func(context.Context) runtime.Machine { probes++; return runtime.Machine{CPUs: 2, Memory: 1536 << 20} }
	spec := RunSpec{Quiet: true}
	p := &project.Project{Box: project.Box{CPUs: "2.000000001", Memory: "2g"}}
	base := &config.Config{Pids: "256", NoNewPrivileges: true}
	asked := applyProjectPolicy(base, p, &spec)
	fitted := fitProjectLimits(asked, p.Box, spec, capacity)
	if probes != 1 || fitted.CPUs != "1.5" || fitted.Memory != "1207959552" || fitted.Pids != "256" || !fitted.NoNewPrivileges ||
		asked.CPUs != "2.000000001" || asked.Memory != "2g" || base.CPUs != "" {
		t.Fatalf("wrong limits or mutated input: %v %v %v", fitted.CPUs, fitted.Memory, asked.Memory)
	}
	args := strings.Join(boxLimits(fitted, runtime.Runtime{Name: "docker"}, 0), " ")
	if !strings.Contains(args, "--memory 1207959552") || !strings.Contains(args, "--cpus 1.5") || !strings.Contains(args, "--shm-size "+SharedMemorySize("1152m")) {
		t.Fatalf("runtime plan: %s", args)
	}
	vm := strings.Join(appleVMResources(fitted.Memory, fitted.CPUs), " ")
	if quota, err := appleCPUQuota(fitted.CPUs); err != nil || quota != "150000 100000" {
		t.Fatalf("guest CPU limit: %q, %v", quota, err)
	}
	if vm != "--memory 1207959552 --cpus 2" {
		t.Fatalf("VM plan: %s", vm)
	}
	for _, tc := range []struct {
		cpus            int
		requested, want string
	}{
		{1, "2", "0.75"}, {2, "2", "2"}, {2, "1.99", "1.99"}, {4, "5", "3"}, {3, "4", "2.25"},
	} {
		got := fitProjectLimits(&config.Config{CPUs: tc.requested}, project.Box{CPUs: tc.requested}, spec, func(context.Context) runtime.Machine { return runtime.Machine{CPUs: tc.cpus} })
		if got.CPUs != tc.want || got.Memory != "" {
			t.Errorf("CPU request %s with %d cores: %s, memory %s", tc.requested, tc.cpus, got.CPUs, got.Memory)
		}
	}
	for _, tc := range []struct{ requested, want string }{
		{"1536m", "1536m"}, {"1400m", "1400m"}, {"1537m", "1207959552"},
	} {
		limit := &config.Config{Memory: tc.requested}
		got := fitProjectLimits(limit, project.Box{Memory: tc.requested}, spec, func(context.Context) runtime.Machine {
			return runtime.Machine{Memory: (1536 << 20) + 4096}
		})
		if got.Memory != tc.want || got.CPUs != "" {
			t.Errorf("memory request %s: %s, %s CPUs", tc.requested, got.Memory, got.CPUs)
		}
	}
	unknown := fitProjectLimits(asked, p.Box, spec, func(context.Context) runtime.Machine { return runtime.Machine{} })
	if unknown.Memory != asked.Memory || unknown.CPUs != asked.CPUs {
		t.Fatal("guessed unknown limits")
	}
	p.Box.CPUs, p.Box.Memory = ".375", "1.5g"
	fitted = fitProjectLimits(applyProjectPolicy(base, p, &spec), p.Box, spec, capacity)
	if fitted.Memory != "1.5g" || fitted.CPUs != ".375" {
		t.Fatal("changed supported tuning")
	}
	for _, key := range []string{"COOP_CPUS", "COOP_MEMORY"} {
		t.Run(key, func(t *testing.T) {
			conf := filepath.Join(t.TempDir(), "coop.conf")
			if err := os.WriteFile(conf, nil, 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("COOP_CONF", conf)
			// Even an empty value is an explicit choice. Restore the
			// surrounding environment through t.Setenv's cleanup.
			for _, other := range []string{"COOP_CPUS", "COOP_MEMORY"} {
				t.Setenv(other, "")
				if err := os.Unsetenv(other); err != nil {
					t.Fatal(err)
				}
			}
			wantCPU, wantMemory := "1.5", "1207959552"
			if key == "COOP_CPUS" {
				wantCPU = "7"
				t.Setenv(key, wantCPU)
			} else {
				wantMemory = "7g"
				t.Setenv(key, wantMemory)
			}
			input, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}
			projectLimits := &project.Project{Box: project.Box{CPUs: "8", Memory: "9g"}}
			got := fitProjectLimits(applyProjectPolicy(input, projectLimits, &spec), projectLimits.Box, spec, capacity)
			if got.CPUs != wantCPU || got.Memory != wantMemory {
				t.Fatalf("mixed limits: %s, %s", got.CPUs, got.Memory)
			}
		})
	}
	probes = 0
	fitProjectLimits(base, project.Box{}, spec, capacity)
	base.SetRuntimeLimits("4", "8g", "22")
	fitted = fitProjectLimits(applyProjectPolicy(base, p, &spec), p.Box, spec, capacity)
	if probes != 0 || fitted.Memory != "8g" || fitted.CPUs != "4" || fitted.Pids != "22" {
		t.Fatal("replaced explicit operator or controller grant")
	}
}
