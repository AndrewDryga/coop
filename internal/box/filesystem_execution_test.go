package box

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/dockersock"
)

// COOP_RUNTIME may name Docker by path. Such a launch is still a kernel-protection candidate; it
// used to fall back to mount protection with no word, because the check compared the name to "docker".
func TestPathValuedDockerRuntimeIsAKernelProtectionCandidate(t *testing.T) {
	repo := t.TempDir()
	if !filesystemProfileCandidate(repo) {
		t.Skip("the temporary folder's filesystem is not a kernel-protection candidate")
	}
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "absent.sock"))
	cfg := &config.Config{ConfigDir: t.TempDir(), NoNewPrivileges: true}
	for _, test := range []struct {
		name      string
		candidate bool
	}{
		{filepath.Join(t.TempDir(), "docker"), true},
		{filepath.Join(t.TempDir(), "docker-wrapper"), false},
	} {
		var report FilesystemReport
		spec := RunSpec{Repo: repo, Quiet: true, OnFilesystemReport: func(r FilesystemReport) { report = r }}
		admission, err := selectFilesystemAdmission(t.Context(), runtime.Runtime{Name: test.name}, cfg, spec, nil, nil, nil)
		if err != nil || admission != nil {
			t.Fatalf("%s: admission = (%v, %v), want a mount-protection fallback", test.name, admission, err)
		}
		if report.kernelCandidate != test.candidate {
			t.Errorf("%s: kernel-protection candidate = %t, want %t (reason %q)", test.name, report.kernelCandidate, test.candidate, report.Reason)
		}
	}
}

// An agent box's image is built from a Dockerfile the box can write. A HEALTHCHECK in it used to
// move every later box of the project to mount protection, where the box can write the files host
// tools run. The box now starts without the healthcheck and stays a kernel-protection workload.
func TestFilesystemAgentImageHealthcheckKeepsKernelProtection(t *testing.T) {
	base := []string{"--user", "1000:1000", "-v", "/host/project:/workspace"}
	for _, test := range []struct {
		name     string
		health   []string
		disabled bool
	}{
		{"plain", nil, false}, {"empty", []string{}, false}, {"disabled", []string{"NONE"}, false},
		{"exec health", []string{"CMD", "true"}, true}, {"shell health", []string{"CMD-SHELL", "true"}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			image := runtime.DockerImageExecution{Volumes: map[string]struct{}{"/data": {}}}
			if test.health != nil {
				image.Healthcheck = &runtime.DockerHealthcheck{Test: test.health}
			}
			if target := filesystemControlVolume(image); target != "" {
				t.Fatalf("the image was refused over the volume %q", target)
			}
			options, err := filesystemWorkloadOptions(image, base)
			if err != nil {
				t.Fatalf("the image was refused: %v", err)
			}
			want := slices.Clone(base)
			if test.disabled {
				want = append(want, "--no-healthcheck")
			}
			if !slices.Equal(options, want) {
				t.Fatalf("run options = %q, want %q", options, want)
			}
			if !slices.Equal(base, []string{"--user", "1000:1000", "-v", "/host/project:/workspace"}) {
				t.Fatalf("the caller's options changed: %q", base)
			}
		})
	}
}

// A volume over the guard's control path cannot run under kernel protection. It is refused with
// the path and the Dockerfile, never moved to mount protection; any other volume changes nothing.
func TestFilesystemAgentImageControlVolumeIsRefused(t *testing.T) {
	repo := t.TempDir()
	for _, test := range []struct{ volume, refused string }{
		{"/", "/"}, {"/.coop-fs", "/.coop-fs"}, {"/.coop-fs/guard", "/.coop-fs/guard"}, {"/.coop-fs/../.coop-fs", "/.coop-fs/../.coop-fs"},
		{"/data", ""}, {"/.coop-fs-other", ""},
	} {
		image := runtime.DockerImageExecution{Volumes: map[string]struct{}{"/var/lib/data": {}, test.volume: {}}}
		if got := filesystemControlVolume(image); got != test.refused {
			t.Errorf("volume %q: refused volume = %q, want %q", test.volume, got, test.refused)
		}
		if _, err := filesystemWorkloadOptions(image, nil); (err != nil) != (test.refused != "") {
			t.Errorf("volume %q: guarded options error = %v", test.volume, err)
		}
	}
	const without = "the box image declares a volume at /.coop-fs, which covers /.coop-fs where co:op's file protection runs: remove that VOLUME from its Dockerfile, then run 'coop build'"
	if got := filesystemControlVolumeError(repo, "/.coop-fs").Error(); got != without {
		t.Errorf("refusal with no project Dockerfile:\n got %s\nwant %s", got, without)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "Dockerfile"), []byte("FROM scratch\nVOLUME /.coop-fs\n"), 0644); err != nil {
		t.Fatal(err)
	}
	const named = "the box image declares a volume at /.coop-fs, which covers /.coop-fs where co:op's file protection runs: remove that VOLUME from .agent/Dockerfile, then run 'coop build'"
	if got := filesystemControlVolumeError(repo, "/.coop-fs").Error(); got != named || strings.Contains(got, "\n") {
		t.Errorf("refusal:\n got %s\nwant %s", got, named)
	}
}

// The whole decision against a daemon: an image with a healthcheck passes the image check (with no
// mount to guard, the next step is what stops this launch), and a volume over the control path
// ends the launch with no report, so nothing reads it as a fallback to mount protection.
func TestFilesystemSelectionKeepsHealthcheckImagesAndRefusesControlVolumes(t *testing.T) {
	repo := t.TempDir()
	if !filesystemProfileCandidate(repo) {
		t.Skip("the temporary folder's filesystem is not a kernel-protection candidate")
	}
	id := "sha256:" + strings.Repeat("a", 64)
	var mu sync.Mutex
	imageConfig := map[string]any{}
	set := func(key string, value any) {
		mu.Lock()
		defer mu.Unlock()
		imageConfig[key] = value
	}
	t.Setenv("DOCKER_CONTEXT", "")
	t.Setenv("DOCKER_HOST", dockersock.ServeHandler(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/info":
			_ = json.NewEncoder(w).Encode(map[string]any{"ID": "fixture-daemon", "OSType": "linux", "Architecture": "arm64", "ServerVersion": "29.4.0", "KernelVersion": "fixture", "CgroupVersion": "2", "CgroupDriver": "cgroupfs"})
		case strings.HasPrefix(r.URL.Path, "/images/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Config": imageConfig})
		default:
			http.NotFound(w, r)
		}
	})))
	shim := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{ConfigDir: t.TempDir(), NoNewPrivileges: true}
	run := func() (*filesystemAdmission, []FilesystemReport, error) {
		var reports []FilesystemReport
		spec := RunSpec{Repo: repo, Image: "fixture:latest", Quiet: true, OnFilesystemReport: func(r FilesystemReport) { reports = append(reports, r) }}
		admission, err := selectFilesystemAdmission(t.Context(), runtime.Runtime{Name: shim}, cfg, spec, nil, nil, nil)
		return admission, reports, err
	}

	_, plain, err := run()
	if err != nil || len(plain) != 1 || plain[0].Reason != errFilesystemUnsupported.Error() {
		t.Fatalf("plain image: reports %+v, error %v; the fixture should stop only at the missing mount", plain, err)
	}
	cfg.ExtraRunArgs = []string{"--storage-opt=size=32m"}
	extra, err := filteredExtraArgs(cfg.ExtraRunArgs, nil)
	if err != nil {
		t.Fatal(err)
	}
	var quota []FilesystemReport
	spec := RunSpec{Repo: repo, Image: id, Quiet: true, CapturedEgress: &CapturedEgress{}, ExtraArgs: extra,
		OnFilesystemReport: func(r FilesystemReport) { quota = append(quota, r) }}
	if _, err := selectFilesystemAdmission(t.Context(), runtime.Runtime{Name: shim}, cfg, spec, nil, nil, nil); err != nil || !slices.Equal(quota, plain) {
		t.Fatalf("a filtered quota changed kernel selection: reports %+v, error %v", quota, err)
	}
	cfg.ExtraRunArgs = nil
	set("Healthcheck", map[string]any{"Test": []string{"CMD-SHELL", "true"}})
	set("Volumes", map[string]any{"/data": map[string]any{}})
	_, health, err := run()
	if err != nil || !slices.Equal(health, plain) {
		t.Fatalf("an image with a healthcheck was not treated as a plain one: reports %+v, error %v", health, err)
	}
	set("Volumes", map[string]any{"/data": map[string]any{}, "/.coop-fs": map[string]any{}})
	admission, reports, err := run()
	if admission != nil || err == nil || len(reports) != 0 {
		t.Fatalf("a volume over the control path: admission %v, reports %+v, error %v, want a refusal with no report", admission, reports, err)
	}
	if want := "the box image declares a volume at /.coop-fs, which covers /.coop-fs where co:op's file protection runs: remove that VOLUME from its Dockerfile, then run 'coop build'"; err.Error() != want {
		t.Fatalf("refusal:\n got %s\nwant %s", err, want)
	}
}

func TestFilesystemServiceExecutionPreservesComposeSemantics(t *testing.T) {
	image := runtime.DockerImageExecution{Entrypoint: []string{"image-entry"}, Cmd: []string{"image$$arg"}, Shell: []string{"custom-shell", "-c"}, Healthcheck: &runtime.DockerHealthcheck{Test: []string{"CMD-SHELL", "image$$health"}, Interval: 5 * time.Second, Retries: 2}}
	for _, test := range []struct {
		name            string
		service         map[string]any
		command, health []string
	}{
		{"image defaults", map[string]any{}, []string{"image-entry", "image$$arg"}, []string{"custom-shell", "-c", "image$$health"}},
		{"command dollars", map[string]any{"command": []any{"echo", "$$VALUE", "cost$$5"}}, []string{"image-entry", "echo", "$VALUE", "cost$5"}, []string{"custom-shell", "-c", "image$$health"}},
		{"explicit entry suppresses cmd", map[string]any{"entrypoint": []any{"custom$$entry"}}, []string{"custom$entry"}, []string{"custom-shell", "-c", "image$$health"}},
		{"cleared entry", map[string]any{"entrypoint": []any{}, "command": []any{"program"}}, []string{"program"}, []string{"custom-shell", "-c", "image$$health"}},
		{"compose shell health", map[string]any{"healthcheck": map[string]any{"test": []any{"CMD-SHELL", "echo $$VALUE"}}}, []string{"image-entry", "image$$arg"}, []string{"custom-shell", "-c", "echo $VALUE"}},
		{"compose exec health", map[string]any{"healthcheck": map[string]any{"test": []any{"CMD", "check", "$$arg"}}}, []string{"image-entry", "image$$arg"}, []string{"check", "$arg"}},
		{"disabled health", map[string]any{"healthcheck": map[string]any{"disable": true}}, []string{"image-entry", "image$$arg"}, nil},
		{"NONE health", map[string]any{"healthcheck": map[string]any{"test": []any{"NONE"}}}, []string{"image-entry", "image$$arg"}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			manifest, health, err := serviceFilesystemExecution(test.service, image)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(manifest.Command, test.command) || !slices.Equal(manifest.Healthcheck, test.health) {
				t.Fatalf("execution changed: %#v", manifest)
			}
			if health["interval"] != "5s" || health["retries"] != 2 {
				t.Fatalf("health timing lost: %#v", health)
			}
		})
	}
	for _, service := range []map[string]any{{"command": "unresolved"}, {"command": []any{7}}, {"entrypoint": []any{}, "command": []any{}}, {"healthcheck": map[string]any{"test": []any{"CMD-SHELL", "a", "b"}}}, {"healthcheck": map[string]any{"test": []any{"invalid"}}}} {
		if _, _, err := serviceFilesystemExecution(service, image); err == nil {
			t.Fatalf("accepted invalid command %#v", service)
		}
	}
}
