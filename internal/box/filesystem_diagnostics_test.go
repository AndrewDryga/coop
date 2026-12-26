package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/dockersock"
	"github.com/AndrewDryga/coop/internal/ui"
)

func TestFilesystemBuildDiagnosticSurvivesCleanup(t *testing.T) {
	file := filepath.Join(t.TempDir(), "build.log")
	if err := os.WriteFile(file, []byte(strings.Repeat("old output\n", 10000)+"\x1b[31mcompiler failed\x1b[0m\n"), 0600); err != nil {
		t.Fatal(err)
	}
	err := filesystemBuildError(context.Canceled, file)
	if removeErr := os.Remove(file); removeErr != nil {
		t.Fatal(removeErr)
	}
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "compiler failed") || strings.Contains(err.Error(), "\x1b") || len(err.Error()) > 17000 || strings.Count(err.Error(), "old output") > 19 {
		t.Fatalf("unusable bounded diagnostic: %v", err)
	}
	if err := filesystemBuildError(context.Canceled, file); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "read filesystem build diagnostic") {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := filesystemBuildError(context.Canceled, file); err != context.Canceled {
		t.Fatal(err)
	}
}

// The fixture is the log of a real failed helper build. Its first compiler error is above the last
// ten step lines BuildKit repeats in its footer, and the footer alone fills the old last 20 lines.
func TestFilesystemBuildDiagnosticKeepsTheCompilerError(t *testing.T) {
	err := filesystemBuildError(context.Canceled, filepath.Join("testdata", "filesystem_helper_build_failure.log"))
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Filesystem helper build output:",
		"loader.c: In function 'recover':",
		"loader.c:334:105: error: '%s' directive output may be truncated",
		"cc1: all warnings being treated as errors",
		"did not complete successfully: exit code: 1",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
	for _, wrapper := range []string{"Dockerfile:15", ">>>", "#8 "} {
		if strings.Contains(err.Error(), wrapper) {
			t.Errorf("kept the wrapper %q in:\n%v", wrapper, err)
		}
	}
	if len(err.Error()) > 17000 {
		t.Fatalf("unbounded diagnostic: %d bytes", len(err.Error()))
	}
}

func TestFilesystemBuildDiagnosticSelectsTheCause(t *testing.T) {
	footer := "------\n > [build 5/5] RUN make:\n------\nDockerfile:15\n--------------------\n" +
		strings.Repeat("  15 | >>> "+strings.Repeat("x", 1024)+"\n", 40) +
		"--------------------\nERROR: failed to build: failed to solve: process \"/bin/sh -c make\" did not complete successfully: exit code: 137\n"
	var compile strings.Builder
	compile.WriteString("#8 [build 5/5] RUN make\n#8 0.1 go: downloading golang.org/x/sys v0.49.0\n#8 0.2 loader.c:10:3: error: unknown type name 'first_cause'\n")
	for i := range 60 {
		compile.WriteString("#8 0.3 loader.c:" + strconv.Itoa(i+20) + ":3: note: cascade " + strconv.Itoa(i) + "\n")
	}
	compile.WriteString("#8 0.4 cc1: all warnings being treated as errors\n#8 ERROR: process \"/bin/sh -c make\" did not complete successfully: exit code: 1\n")
	for _, tc := range []struct {
		name   string
		log    string
		want   []string
		reject []string
	}{
		{
			name:   "the first of many compiler errors survives a footer larger than the old window",
			log:    compile.String() + footer,
			want:   []string{"error: unknown type name 'first_cause'", "note: cascade 59", "cc1: all warnings being treated as errors", "lines omitted", "exit code: 137"},
			reject: []string{"go: downloading", "note: cascade 30", ">>>"},
		},
		{
			name: "a package manager failure, with another stage's lines mixed in",
			log: "#5 [build 2/5] RUN apt-get update\n#6 [other 1/1] RUN sleep\n#5 0.1 Get:1 https://snapshot.debian.org/ bookworm InRelease\n#6 0.1 unrelated stage output\n" +
				"#5 0.2 E: Failed to fetch https://snapshot.debian.org/ 503 Service Unavailable\n#5 ERROR: process \"/bin/sh -c apt-get update\" did not complete successfully: exit code: 100\n#6 CANCELED\n" + footer,
			want:   []string{"Get:1 https://snapshot.debian.org/", "E: Failed to fetch https://snapshot.debian.org/ 503 Service Unavailable", "exit code: 137"},
			reject: []string{"unrelated stage output", ">>>", "lines omitted"},
		},
		{
			name: "a step that failed without output reads from the end of the log",
			log: "#3 [internal] load metadata for docker.io/library/golang:1.27.3-bookworm\n#3 ERROR: pull access denied\n------\n > [internal] load metadata:\n------\n" +
				"ERROR: failed to build: failed to solve: golang:1.27.3-bookworm: pull access denied\n",
			want: []string{"ERROR: failed to build: failed to solve: golang:1.27.3-bookworm: pull access denied"},
		},
		{
			name:   "a long line keeps both of its ends",
			log:    "#8 0.1 start-of-line " + strings.Repeat("y", 8192) + " end-of-line\n#8 ERROR: exit code: 1\nERROR: failed to solve\n",
			want:   []string{"start-of-line", "end-of-line", "ERROR: failed to solve"},
			reject: []string{strings.Repeat("y", 1024)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "build.log")
			if err := os.WriteFile(file, []byte(tc.log), 0600); err != nil {
				t.Fatal(err)
			}
			err := filesystemBuildError(context.Canceled, file)
			if !errors.Is(err, context.Canceled) || len(err.Error()) > 17000 || strings.Count(err.Error(), "\n") > 24 {
				t.Fatalf("unusable bounded diagnostic (%d bytes): %v", len(err.Error()), err)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("missing %q in:\n%v", want, err)
				}
			}
			for _, reject := range tc.reject {
				if strings.Contains(err.Error(), reject) {
					t.Errorf("kept %q in:\n%v", reject, err)
				}
			}
		})
	}
}

func TestFilesystemSelectionReportsQuietFallback(t *testing.T) {
	var reports []FilesystemReport
	spec := RunSpec{Quiet: true, OnFilesystemReport: func(report FilesystemReport) { reports = append(reports, report) }}
	a, err := selectFilesystemAdmission(t.Context(), runtime.Runtime{Name: "podman"}, &config.Config{NoNewPrivileges: true}, spec, nil, nil, nil)
	if err != nil || a != nil || len(reports) != 1 || reports[0].Backend != "mounts" || reports[0].Reason == "" {
		t.Fatalf("fallback: %v %v %+v", a, err, reports)
	}
	// The doctor line above the reason already says "mounts": the reason names the cause.
	if reason := reports[0].Reason; !strings.Contains(reason, "needs Docker") || strings.Contains(reason, "mount-based") {
		t.Fatalf("reason restates the backend instead of its cause: %q", reason)
	}
	reports = nil
	if _, err := selectFilesystemAdmission(t.Context(), runtime.Runtime{Name: "podman"}, &config.Config{}, spec, nil, nil, nil); err != nil || len(reports) != 1 || !strings.Contains(reports[0].Reason, "no-new-privileges") {
		t.Fatalf("no-new-privileges fallback: %v %+v", err, reports)
	}
}

func TestFilesystemFirstLaunchAfterFilteredBuild(t *testing.T) {
	const hidden = "marker/trust/C2PA-TRUST-LIST.pem"
	x := newApprovedRebuildFixture(t)
	x.write(hidden, "inert fixture")
	x.explicitBuild()
	spec := RunSpec{Repo: x.repo, Quiet: true, CapturedEgress: &CapturedEgress{}}
	if err := x.f.selectImage(t.Context(), x.rt, x.cfg, spec, x.candidate, true); err != nil {
		t.Fatal(err)
	}
	spec.Image = x.f.image

	// The build succeeded and the launch proved its ID. Only the first filesystem
	// inspection misses it. Falling back here would refuse this name on APFS.
	var inspections atomic.Int32
	endpoint := dockersock.ServeHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info":
			_ = json.NewEncoder(w).Encode(dockersock.Info{ID: "fixture-daemon", OSType: "linux", Architecture: "arm64", ServerVersion: "29.4.0", KernelVersion: "fixture"})
		case "/images/" + fixtureBuiltImage + "/json":
			if inspections.Add(1) != 2 {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": fixtureBuiltImage, "Config": map[string]any{"Cmd": []string{"sh"}}})
		default:
			t.Errorf("unexpected Docker request %s", r.URL.Path)
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	}))
	docker, err := runtime.BindDockerForSetup(t.Context(), x.rt, endpoint, "fixture-daemon")
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	execution, err := filesystemLaunchImage(t.Context(), docker, spec)
	if err != nil || execution == nil || execution.ID != fixtureBuiltImage || len(execution.Cmd) != 1 || execution.Cmd[0] != "sh" {
		t.Fatalf("first launch lost the built image: %+v, %v", execution, err)
	}
	snapshot, err := captureFilesystemSnapshot(x.repo, fsfilter.Profile{Fold: true, Normalize: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.protected[snapshot.objects[hidden].id]&fsfilter.Secret == 0 {
		t.Fatal("long PEM name escaped the case-folding policy")
	}
	// A genuinely removed image must stop the launch without suggesting case exposure.
	execution, err = filesystemLaunchImage(t.Context(), docker, spec)
	if execution != nil || !errors.Is(err, runtime.ErrDockerImageMissing) || !strings.Contains(err.Error(), fixtureBuiltImage) || inspections.Load() != 4 {
		t.Fatalf("removed image: %+v, %v after %d inspections", execution, err, inspections.Load())
	}
}

func TestRunPreservesFilesystemFallbackReason(t *testing.T) {
	repo := t.TempDir()
	if !filesystemProfileCandidate(repo) {
		t.Skip("requires a case-insensitive APFS share")
	}
	recorder := filepath.Join(t.TempDir(), "calls")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho \"$@\" >> "+strconv.Quote(recorder)+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "tcp://unsupported.invalid:2375")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none", NoNewPrivileges: true}
	for _, name := range []string{"credentials.json", ".env"} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(repo, name), []byte("inert fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(filepath.Join(repo, name)) })
			if !foldsCase(filepath.Join(repo, name)) {
				t.Skip("requires a case-insensitive share")
			}
			var reports []FilesystemReport
			var code int
			var err error
			out := captureStderr(t, func() {
				code, err = Run(cfg, runtime.Runtime{Name: "docker"}, RunSpec{
					Image: "i", Repo: repo, Workdir: "/workspace", Cmd: []string{"true"}, Batch: true, Quiet: true,
					OnFilesystemReport: func(report FilesystemReport) { reports = append(reports, report) },
				})
			})
			if len(reports) != 1 || reports[0].Backend != "mounts" || !strings.Contains(reports[0].Reason, "absolute local unix:// Docker endpoint") {
				t.Fatalf("qualification report = %+v; Run = %d, %v", reports, code, err)
			}
			if name == "credentials.json" {
				var fallback *FilesystemFallbackError
				var uncovered *UncoveredSpellings
				if code != -1 || !errors.As(err, &fallback) || !errors.As(err, &uncovered) || !strings.Contains(err.Error(), reports[0].Reason) {
					t.Fatalf("lost qualification or fallback error: Run = %d, %v", code, err)
				}
				if calls, _ := os.ReadFile(recorder); strings.Contains(string(calls), "run ") {
					t.Fatalf("refused workload ran: %s", calls)
				}
			} else if code != 0 || err != nil || out != "" {
				t.Fatalf("supported fallback = %d, %v; output %q", code, err, out)
			} else if calls, _ := os.ReadFile(recorder); !strings.Contains(string(calls), "run ") {
				t.Fatalf("supported fallback did not launch: %s", calls)
			}
		})
	}
}

func TestFilesystemPreparationNarrationStartsBeforeBuild(t *testing.T) {
	for _, quiet := range []bool{false, true} {
		out := captureStderr(t, func() {
			sections := newLaunchSections(RunSpec{Quiet: quiet})
			sections.prepareSecrets()
			sections.filesystemProgress("Building the filesystem protection helper")
			sections.secrets(2, 0)
		})
		if quiet {
			if out != "" {
				t.Fatal(out)
			}
			continue
		}
		if strings.Count(out, "Protecting secrets") != 1 || strings.Index(out, "Protecting secrets") > strings.Index(out, "Building the filesystem") || strings.Index(out, "Building the filesystem") > strings.Index(out, "2 secret paths hidden") {
			t.Fatal(out)
		}
	}
}

// A .coopignore coop cannot read stopped a run with two blocks saying the same thing: the launch's
// "Could not start" under Protecting secrets, then the CLI's, which also says how to fix it. The
// launch leaves it to the CLI, which draws it once.
func TestUnreadableCoopignoreRefusalHasOneRenderer(t *testing.T) {
	refusal := UnreadableCoopignore{File: ".coopignore", Reason: "is a folder"}
	for _, err := range []error{refusal, &LaunchRefused{Err: fmt.Errorf("prepare the box: %w", refusal)}} {
		sections := newLaunchSections(RunSpec{Cmd: []string{"true"}})
		captureStderr(t, func() { sections.prepareSecrets() })
		out := captureStderr(t, func() {
			if got := sections.failed(err); got != err {
				t.Fatalf("the refusal changed before the CLI drew it: %v", got)
			}
		})
		if out != "" {
			t.Fatalf("the refusal was drawn before the CLI's block: %s", out)
		}
	}
}

// A hidden link to a readable file stopped a run with its block twice: once squeezed onto the
// "Could not start" line, then the CLI's, which draws every usage block. Joined with a cleanup
// failure, the CLI's block would drop that failure, so the section still says both, once each.
func TestUsageRefusalHasOneRenderer(t *testing.T) {
	refusal := ui.CommandFailed("A hidden link leads to a path that is not hidden", ".env is a link to notes.txt.", [2]string{"", "Replace each link with the file it leads to."})
	for _, err := range []error{refusal, &LaunchRefused{Err: fmt.Errorf("prepare the box: %w", refusal)}} {
		sections := newLaunchSections(RunSpec{Cmd: []string{"true"}})
		captureStderr(t, func() { sections.prepareSecrets() })
		out := captureStderr(t, func() {
			if got := sections.failed(err); got != err {
				t.Fatalf("the refusal changed before the CLI drew it: %v", got)
			}
		})
		if out != "" {
			t.Fatalf("the refusal was drawn before the CLI's block: %s", out)
		}
	}
	custody := errors.New("filesystem custody retained at /state/coop-fs-1")
	for _, err := range []error{errors.Join(refusal, custody), &LaunchRefused{Err: errors.Join(fmt.Errorf("prepare the box: %w", refusal), custody)}} {
		sections := newLaunchSections(RunSpec{Cmd: []string{"true"}})
		captureStderr(t, func() { sections.prepareSecrets() })
		var got error
		out := captureStderr(t, func() { got = sections.failed(err) })
		if !errors.Is(got, ui.ErrReported) || strings.Count(out, ".env is a link to notes.txt.") != 1 || strings.Count(out, custody.Error()) != 1 {
			t.Fatalf("a refusal joined with a cleanup failure did not show both once: %v\n%s", got, out)
		}
	}
}

func TestFilesystemFallbackRefusalHasOneRenderer(t *testing.T) {
	fallback := &FilesystemFallbackError{Reason: "Kernel filesystem protection requires Docker cgroupfs with cgroup v2", Err: &UncoveredSpellings{Paths: []string{"credentials.json"}}}
	for _, err := range []error{fallback, errors.Join(fallback, errors.New("cleanup remains pending"))} {
		sections := newLaunchSections(RunSpec{Agent: "claude"})
		captureStderr(t, func() { sections.prepareSecrets() })
		out := captureStderr(t, func() {
			if got := sections.failed(err); got != err {
				t.Fatalf("mount refusal changed before CLI rendering: %v", got)
			}
		})
		if out != "" {
			t.Fatalf("mount refusal was rendered before its remedy: %s", out)
		}
	}
}

func TestFilesystemOrdinaryImageRechecksMissingTag(t *testing.T) {
	var tags, ids atomic.Int32
	endpoint := dockersock.ServeHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info":
			_ = json.NewEncoder(w).Encode(dockersock.Info{ID: "fixture-daemon", OSType: "linux", Architecture: "arm64", ServerVersion: "29.4.0", KernelVersion: "fixture"})
			return
		case "/images/checkout:local/json":
			if tags.Add(1) != 2 {
				http.NotFound(w, r)
				return
			}
		case "/images/" + fixtureBuiltImage + "/json":
			if ids.Add(1) > 1 {
				http.NotFound(w, r)
				return
			}
		default:
			t.Errorf("unexpected Docker request %s", r.URL.Path)
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": fixtureBuiltImage, "Config": map[string]any{"Cmd": []string{"sh"}}})
	}))
	// The binding resolves a CLI, but every image query must use the fixture socket.
	shim := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\nexit 91\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	docker, err := runtime.BindDockerForSetup(t.Context(), runtime.Runtime{Name: shim}, endpoint, "fixture-daemon")
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	spec := RunSpec{Image: "checkout:local"}
	execution, err := filesystemLaunchImage(t.Context(), docker, spec)
	if err != nil || execution == nil || execution.ID != fixtureBuiltImage || tags.Load() != 2 || ids.Load() != 1 {
		t.Fatalf("lost local image after one miss: execution=%+v, err=%v, tags=%d, ids=%d", execution, err, tags.Load(), ids.Load())
	}
	execution, err = filesystemLaunchImage(t.Context(), docker, spec)
	if execution != nil || err != nil || tags.Load() != 4 || ids.Load() != 1 {
		t.Fatalf("genuine miss: execution=%+v, err=%v, tags=%d, ids=%d", execution, err, tags.Load(), ids.Load())
	}
	spec.Image, spec.ExpectedImageID = fixtureBuiltImage, fixtureBuiltImage
	execution, err = filesystemLaunchImage(t.Context(), docker, spec)
	if execution != nil || !errors.Is(err, runtime.ErrDockerImageMissing) || ids.Load() != 3 {
		t.Fatalf("pinned workload treated as a pullable tag: %+v, %v, ids=%d", execution, err, ids.Load())
	}
}

func TestFilesystemLaunchKeepsHelperImages(t *testing.T) {
	const tag = "checkout:local"
	const client = "filtered-client"
	spec := RunSpec{Image: tag}
	if got := spec.helperImage(""); got != tag {
		t.Fatalf("mount-only setup lost image: %s", got)
	}
	spec.filesystem = &filesystemAdmission{workloadImage: fixtureBuiltImage}
	spec.Image = "checkout:changed"
	if got := spec.helperImage(""); got != fixtureBuiltImage {
		t.Fatalf("helper switched to %s", got)
	}
	if got := spec.helperImage(client); got != client {
		t.Fatalf("filtered relay switched to %s", got)
	}
}
