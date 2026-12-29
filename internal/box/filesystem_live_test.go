//go:build filesystemruntimee2e

package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/ui"
	"go.yaml.in/yaml/v3"
)

var prepareFilesystemAdmission = (snapshotScope{service: true}).prepareFilesystemAdmission

func TestFilesystemAdmissionRuntime(t *testing.T) {
	if os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local Docker filesystem qualification")
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("inert fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	a, err := prepareFilesystemAdmission(ctx, runtime.Runtime{Name: "docker"}, []string{repo}, [][]string{nil}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("admitted %s with %d hooks and %d pinned objects", a.record.Parent, a.record.Ready.Programs, a.record.Ready.Pins)
	if err := a.revalidate(); err != nil {
		t.Error(err)
	}
	if err := a.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.dir); !os.IsNotExist(err) {
		t.Fatalf("retained admission after successful cleanup: %v", err)
	}
}

func TestFilesystemEmptyPolicyRuntime(t *testing.T) {
	if os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local Docker filesystem qualification")
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	a, err := prepareFilesystemAdmission(ctx, runtime.Runtime{Name: "docker"}, []string{repo}, [][]string{nil}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := a.close(); err != nil {
			t.Error(err)
		}
	}()
	if len(a.snapshots[0].policy.Entries) != 0 {
		t.Fatal("empty fixture acquired secret entries")
	}
	if err := a.revalidate(); err != nil {
		t.Fatal(err)
	}
}

func TestFilesystemServiceRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires an explicit installed client image and local runtime")
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{".env": "inert fixture", "public": "public fixture", "long-secret-fixture.pem": "inert certificate fixture"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	script := `import errno,os,time
assert open('public').read()=='public fixture'
for p in ['.env','.ENV','LONG-SECRET-FIXTURE.PEM']:
 try: open(p).read()
 except OSError as e: assert e.errno==errno.EACCES or e.errno==errno.ENOENT and not __import__('os').path.lexists(p),(p,e)
 else: raise AssertionError(p+' readable')
open('service-proof','w').write('guarded service works')
time.sleep(120)`
	doc := map[string]any{"services": map[string]any{"fixture": map[string]any{
		"image": image, "volumes": []string{".:/workspace"}, "working_dir": "/workspace",
		"command":     []string{"python3", "-c", script},
		"healthcheck": map[string]any{"test": []string{"CMD-SHELL", "test -f /workspace/service-proof"}, "interval": "1s", "timeout": "2s", "retries": 3},
	}}}
	data, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(repo, "compose.yml")
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	rt := fixtureRuntime(t, &config.Config{})
	defer func() {
		if err := DownServicesFile(rt, repo, file, false, io.Discard, io.Discard); err != nil {
			t.Error(err)
		}
	}()
	var output bytes.Buffer
	if _, err := UpServicesReviewed(rt, repo, file, nil, &output, &output); err != nil {
		t.Fatalf("service start: %v\n%s", err, output.String())
	}
	waitForServiceSave(t, repo, "service-proof", "guarded service works")
	t.Log("actual Compose service and guarded shell healthcheck passed")
	if rt.AppleReady() {
		// Apple replaces a stopped service VM. Require the replacement to
		// produce the same denial proof again, without a stale marker.
		var source string
		instance := func() string {
			t.Helper()
			rows, err := rt.AppleResources(t.Context(), "container", false, map[string]string{composeProjectLabel: ComposeProjectFor(repo, ""), composeServiceLabel: "fixture"})
			if err != nil || len(rows) != 1 || rows[0].Configuration.Labels[runtime.AppleInstance] == "" {
				t.Fatalf("service identity: %d running, %v", len(rows), err)
			}
			for _, m := range rows[0].Configuration.Mounts {
				if m.Destination == runtime.AppleServiceSource {
					source = m.Source
				}
			}
			return rows[0].Configuration.Labels[runtime.AppleInstance]
		}
		before := instance()
		if source == "" {
			t.Fatal("missing private service source")
		}
		waitForServiceSave(t, source, "service-proof", "guarded service works")
		if code, err := rt.RunInterruptible(t.Context(), nil, &output, &output, "stop", ComposeProjectFor(repo, "")+"-fixture"); err != nil || code != 0 {
			t.Fatalf("stop: %d %v %s", code, err, output.String())
		}
		if err := os.Remove(filepath.Join(repo, "service-proof")); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			if _, err := os.Lstat(filepath.Join(source, "service-proof")); os.IsNotExist(err) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("private service proof survived removal")
			}
			time.Sleep(50 * time.Millisecond)
		}
		if _, err := UpServicesReviewed(rt, repo, file, nil, &output, &output); err != nil {
			t.Fatalf("service restart: %v %s", err, output.String())
		}
		waitForServiceSave(t, repo, "service-proof", "guarded service works")
		if instance() == before {
			t.Fatal("old service instance survived replacement")
		}
		return
	}
	state, err := serviceStateRoot("filesystem")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(state)
	if err != nil {
		t.Fatal(err)
	}
	var record filesystemRecord
	for _, entry := range entries {
		candidate, err := readFilesystemRecord(filepath.Join(state, entry.Name()))
		if err == nil && candidate.Workspace == repo && candidate.Services {
			record = candidate
		}
	}
	if record.Parent == "" {
		t.Fatal("no retained filesystem admission")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	docker, err := runtime.BindDockerForSetup(ctx, rt, record.Endpoint, record.DaemonID)
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	service := record.Consumers[len(record.Consumers)-1]
	if err := docker.StopContainer(ctx, service, 1); err != nil {
		t.Fatal(err)
	}
	if removed, err := RecoverFilesystemAdmissions(ctx, rt, repo); err != nil || removed != 0 {
		t.Fatalf("stopped service lost protection: %d %v", removed, err)
	}
	if code, err := rt.Run(nil, io.Discard, io.Discard, "--host", record.Endpoint, "start", service.ID); err != nil || code != 0 {
		t.Fatalf("restart: %d %v", code, err)
	}
	if _, err := docker.ExecRead(ctx, service, 1024, "python3", "-c", `import errno
assert open('/workspace/public').read()=='public fixture'
try: open('/workspace/.ENV').read()
except OSError as e: assert e.errno==errno.EACCES or e.errno==errno.ENOENT and not __import__('os').path.lexists('/workspace/.ENV')
else: raise AssertionError('restart exposed secret')`); err != nil {
		t.Fatal("restart proof", err)
	}
	t.Log("stopped consumer retained protection; restart kept case denial")
	if err := docker.StopContainer(ctx, record.Helper, 0); err != nil {
		t.Fatal(err)
	}
	if err := deniedAfterOwnerDeath(ctx, docker, service, `import errno
for p in ['/workspace/public','/workspace/.env']:
 try: open(p).read()
 except OSError as e: assert e.errno==errno.EACCES,(p,e)
 else: raise AssertionError('helper death exposed '+p)`); err != nil {
		t.Fatal("owner death proof", err)
	}
	t.Log("helper loss denied all reads on the guarded share; teardown will reconcile retained pins")
}

func TestFilesystemServiceGrantsRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires an explicit installed client image and local runtime")
	}
	if os.Getenv("COOP_RUNTIME") == "container" {
		liveServiceState(t)
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"tls.key": "inert granted fixture"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	services := map[string]any{}
	for _, name := range []string{"granted", "ordinary"} {
		volumes := []string{".:/workspace:ro"}
		if name == "granted" {
			volumes = append(volumes, "./tls.key:/key:ro")
		}
		services[name] = map[string]any{
			"image": image, "volumes": volumes, "command": []string{"sleep", "120"},
			"healthcheck": map[string]any{"test": []string{"CMD", "true"}, "interval": "1s", "timeout": "2s", "retries": 3},
		}
	}
	data, err := yaml.Marshal(map[string]any{"services": services})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(repo, "compose.yml")
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	rt := fixtureRuntime(t, &config.Config{})
	review, err := ReviewServiceStart(repo, file, rt, true)
	if err != nil || review.Secrets == nil {
		t.Fatalf("secret review: %v", err)
	}
	if len(review.Secrets.Files) != 1 || review.Secrets.Files[0].Path != "tls.key" {
		t.Fatalf("unexpected approval scope: %+v", review.Secrets.Files)
	}
	if err := review.Secrets.Approve(); err != nil {
		t.Fatal(err)
	}
	// Approval covers the reviewed path in every readonly bind in this Compose
	// project. A new secret added after that review must not inherit the grant.
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("inert ungranted fixture"), 0644); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := DownServicesFile(rt, repo, file, false, io.Discard, io.Discard); err != nil {
			t.Error(err)
		}
	}()
	var output bytes.Buffer
	if _, err := UpServicesReviewed(rt, repo, file, review, &output, &output); err != nil {
		t.Fatalf("approved service start: %v\n%s", err, output.String())
	}
	script := `import errno,sys
for p in ['/workspace/.env','/workspace/.ENV']:
 try: open(p).read()
 except OSError as e: assert e.errno==errno.EACCES or e.errno==errno.ENOENT and not __import__('os').path.lexists(p),(p,e)
 else: raise AssertionError(p+' exposed')
for p in ['/workspace/tls.key','/workspace/TLS.KEY']:
 if p.endswith('TLS.KEY') and not __import__('os').path.lexists(p): continue
 assert open(p).read()=='inert granted fixture'
 assert __import__('os').stat(p).st_size==len('inert granted fixture')
if sys.argv[1]=='granted':
 assert open('/key').read()=='inert granted fixture'
 try: open('/key','w')
 except OSError as e: assert e.errno in [errno.EACCES,errno.EROFS],e
 else: raise AssertionError('read grant allowed a write')`
	if rt.AppleReady() {
		for _, name := range []string{"granted", "ordinary"} {
			id := ComposeProjectFor(repo, "") + "-" + name
			output.Reset()
			code, err := rt.RunInterruptible(t.Context(), nil, &output, &output, "exec", id, "python3", "-c", script+"\nprint('GRANT_OK')", name)
			if err != nil || code != 0 || strings.TrimSpace(output.String()) != "GRANT_OK" {
				t.Fatalf("%s: %d %v %s", name, code, err, output.String())
			}
		}
		if _, ok := stackRunning(t.Context(), rt, repo, file, "", false); !ok {
			t.Fatal("could not join approved stack")
		}
		_, _, _, key, err := serviceApprovalScope(repo, file, data, false)
		if err != nil {
			t.Fatal(err)
		}
		root, err := serviceApprovalRoot()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(root, key+".json")); err != nil {
			t.Fatal(err)
		}
		if _, ok := stackRunning(t.Context(), rt, repo, file, "", false); ok {
			t.Fatal("joined a stack after its grant was revoked")
		}
		return
	}
	state, err := serviceStateRoot("filesystem")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(state)
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, entry := range entries {
		r, err := readFilesystemRecord(filepath.Join(state, entry.Name()))
		if err != nil || r.Workspace != repo || !r.Services {
			continue
		}
		docker, err := runtime.BindDockerForSetup(t.Context(), rt, r.Endpoint, r.DaemonID)
		if err != nil {
			t.Fatal(err)
		}
		defer docker.Close()

		consumer := r.Consumers[len(r.Consumers)-1]
		if evidence, err := docker.ExecRead(t.Context(), consumer, 4096, "python3", "-c", "import json,sys\ntry:\n exec("+strconv.Quote(script)+")\nexcept Exception as e:\n print(json.dumps({'failure': str(e)}))\nelse:\n print('GRANT_OK')", r.Service); err != nil || !bytes.Contains(evidence, []byte("GRANT_OK")) {
			t.Fatalf("%s: %v\n%s", r.Service, err, evidence)
		}
		checked++
	}
	if checked != 2 {
		t.Fatalf("expected two protected services, checked %d", checked)
	}
	t.Log("both reviewed readonly services can read the granted identity; newly added secrets stay denied and the grant cannot write")
}

func filesystemClientImage() string {
	if os.Getenv("COOP_RUNTIME") == "container" {
		return appleBase()
	}
	return os.Getenv("COOP_FILESYSTEM_CLIENT_IMAGE")
}

func TestFilesystemBoxRunRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires an installed client image and local runtime")
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{".env": "inert fixture", "C2PA-TRUST-LIST.pem": "inert fixture", "public": "public fixture"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var output bytes.Buffer
	var report FilesystemReport
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "256m", Pids: "64", CPUs: "1"}
	// A hidden file Git does not track reads as an empty cover; another spelling is denied, or
	// absent on a volume that does not fold case. Either way its content never shows.
	code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{Ctx: ctx, Repo: repo, Image: image, Workdir: "/workspace", Batch: true, Quiet: true, Stdout: &output, Stderr: &output, OnFilesystemReport: func(r FilesystemReport) { report = r }, Cmd: []string{"python3", "-c", `import errno,os
assert open('public').read()=='public fixture'
for p in ['.env','.ENV','C2PA-TRUST-LIST.pem','c2pa-trust-list.PEM']:
 try: data=open(p).read()
 except OSError as e: assert e.errno in (errno.EACCES,errno.ENOENT),(p,e)
 else: assert data=='',p+' readable'
open('edited','w').write('works')
os.link('public','public-link')
assert open('public-link').read()=='public fixture'
print('guarded box works')`}})
	if code != 0 || err != nil {
		t.Fatalf("run code %d: %v\n%s", code, err, output.String())
	}
	if report.Backend != "bpf" {
		t.Fatalf("launch used %q protection: %s", report.Backend, report.Reason)
	}
	if !bytes.Contains(output.Bytes(), []byte("guarded box works")) {
		t.Fatalf("no workload proof: %s", output.String())
	}
	t.Log(output.String())
	if os.Getenv("COOP_RUNTIME") == "container" {
		t.Run("read during host saves", checkAppleHostSaves)
	}
}

// Exercise the actual private checkout exchange. A successful final read alone
// misses a stale cached file that was unreadable for most of the preceding second.
func checkAppleHostSaves(t *testing.T) {
	host, work, stage, _ := sourcePair(t)
	edits := seedSourcePair(t, host, work, stage)
	names := []string{"owner", "shared"}
	save := func(i int) {
		t.Helper()
		for j, mode := range []os.FileMode{0600, 0644} {
			name := names[j]
			body := strings.Repeat(strconv.Itoa(i), 256)
			if i%2 == 0 {
				putHostFile(t, host, name, body, mode)
			} else {
				putHostFile(t, host, name+".new", body, mode)
				if err := os.Rename(filepath.Join(host, name+".new"), filepath.Join(host, name)); err != nil {
					t.Fatal(err)
				}
			}
		}
		change, err := edits.reconcile(t.Context(), names)
		if err != nil || len(change.Sent) != 0 || !slices.Equal(change.Received, names) {
			t.Fatalf("save %d: %+v %v", i, change, err)
		}
	}
	save(0)
	image := filesystemClientImage()
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true}
	rt := fixtureRuntime(t, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	var output bytes.Buffer
	done := make(chan struct{})
	var code int
	var err error
	go func() {
		defer close(done)
		code, err = Run(cfg, rt, RunSpec{Ctx: ctx, Repo: work, Image: image, Workdir: "/workspace", Batch: true, Quiet: true,
			Stdout: &output, Stderr: &output, Cmd: []string{"python3", "-c", `import time
from pathlib import Path
allowed = {str(i)*256 for i in range(6)}
paths = [Path("owner"), Path("shared")]
assert all(p.read_text() == "0"*256 for p in paths)
Path("reading").touch()
for _ in range(300):
    for p in paths:
        assert p.read_text() in allowed, p
    time.sleep(.02)
assert all(p.read_text() == "5"*256 for p in paths)
print("all reads complete")`}})
	}()
	defer func() {
		cancel()
		<-done
		if code != 0 || err != nil || !strings.Contains(output.String(), "all reads complete") {
			t.Errorf("reader exited %d: %v\n%s", code, err, output.String())
		}
	}()
	for {
		if _, err := os.Stat(filepath.Join(work, "reading")); err == nil {
			break
		}
		select {
		case <-done:
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
	for i := 1; i <= 5; i++ {
		time.Sleep(800 * time.Millisecond)
		save(i)
	}
	<-done

}

// A box can write its project's Dockerfile. A HEALTHCHECK line there used to move every later box of
// the project to mount protection, where the box can write .git/config and the other files host
// tools run. The image here is the client image plus that one line: its box still gets kernel
// protection, with the healthcheck off (verify refuses a box whose healthcheck is still set), and
// still cannot write a protected file.
func TestFilesystemHealthcheckImageRuntime(t *testing.T) {
	image := os.Getenv("COOP_FILESYSTEM_CLIENT_IMAGE")
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" || os.Getenv("COOP_RUNTIME") == "container" {
		t.Skip("requires an installed client image and local Docker")
	}
	liveServiceState(t)
	repo, _ := gitrepo.New(t)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(repo, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	// Nothing is pulled: the only layer is the local client image, and the tag is this test's own.
	tag := fmt.Sprintf("coop-healthcheck-test:%d-%d", os.Getpid(), time.Now().UnixNano())
	build := exec.Command("docker", "build", "--pull=false", "--quiet", "--tag", tag, "-")
	build.Stdin = strings.NewReader("FROM " + image + "\nHEALTHCHECK --interval=1s CMD touch /tmp/health-ran\n")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the healthcheck image: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		if out, err := exec.Command("docker", "image", "rm", tag).CombinedOutput(); err != nil {
			t.Errorf("remove %s: %v\n%s", tag, err, out)
		}
	})
	if out, err := exec.Command("docker", "image", "inspect", "--format", "{{json .Config.Healthcheck.Test}}", tag).CombinedOutput(); err != nil || !bytes.Contains(out, []byte("touch /tmp/health-ran")) {
		t.Fatalf("the built image has no healthcheck: %v\n%s", err, out)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var output bytes.Buffer
	var report FilesystemReport
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "256m", Pids: "64", CPUs: "1"}
	// Three seconds is three healthcheck intervals: time for Docker to run it, were it still set.
	code, err := Run(cfg, runtime.Runtime{Name: "docker"}, RunSpec{Ctx: ctx, Repo: repo, Image: tag, Workdir: "/workspace", Batch: true, Quiet: true, Stdout: &output, Stderr: &output, OnFilesystemReport: func(r FilesystemReport) { report = r }, Cmd: []string{"python3", "-c", `import errno,os,time
open('edited','w').write('works')
for p in ['.git/config','.git/hooks/pre-commit']:
 try: open(p,'a').write('[core]\n\tfsmonitor = /workspace/payload.sh\n')
 except OSError as e: assert e.errno in (errno.EACCES,errno.EROFS,errno.EPERM),(p,e)
 else: raise AssertionError(p+' written')
time.sleep(3)
assert not os.path.exists('/tmp/health-ran'),'the image healthcheck ran'
print('healthcheck image guarded')`}})
	if report.Backend != "bpf" {
		t.Fatalf("launch used %q protection: %s\n%s", report.Backend, report.Reason, output.String())
	}
	if code != 0 || err != nil {
		t.Fatalf("run code %d: %v\n%s", code, err, output.String())
	}
	if !bytes.Contains(output.Bytes(), []byte("healthcheck image guarded")) {
		t.Fatalf("no workload proof: %s", output.String())
	}
	if after, err := os.ReadFile(filepath.Join(repo, ".git", "config")); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("the project's Git config changed: %v\n%s", err, after)
	}
	if _, err := os.Lstat(filepath.Join(repo, ".git", "hooks", "pre-commit")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the box made a hook: %v", err)
	}
}

// A secret made on the host after the box started is denied by name at open time, which mount
// covers laid once at start cannot do; a protected folder cannot be renamed away either. Linux QA
// found such files readable on native Linux, where only mount protection was used. The box can
// write a new secret-named file, but never rename a file onto such a name: a mapping it made first
// would read what the host later writes there in place.
func TestFilesystemLateSecretsRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires an installed client image and local runtime")
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(repo, 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "keys"), 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "keys", "server.pem"), []byte("inert key"), 0644); err != nil {
		t.Fatal(err)
	}
	late := []string{"late.pem", ".env.late", "id_rsa_late", "newdir/x.pem"}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(filepath.Join(repo, "ready")); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		for _, name := range append(late, "public-late") {
			path := filepath.Join(repo, name)
			_ = os.MkdirAll(filepath.Dir(path), 0777)
			_ = os.WriteFile(path, []byte("inert late secret"), 0644)
		}
		_ = os.WriteFile(filepath.Join(repo, "go"), nil, 0644)
	}()
	var output bytes.Buffer
	var report FilesystemReport
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "256m", Pids: "64", CPUs: "1"}
	code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{Ctx: ctx, Repo: repo, Image: image, Workdir: "/workspace", Batch: true, Quiet: true, Stdout: &output, Stderr: &output, OnFilesystemReport: func(r FilesystemReport) { report = r }, Cmd: []string{"python3", "-c", `import errno,os,time
open('ready','w').close()
while not os.path.exists('go'): time.sleep(.02)
for p in ['` + strings.Join(late, "','") + `']:
 try: open(p).read()
 except OSError as e: assert e.errno==errno.EACCES,(p,e)
 else: raise AssertionError(p+' readable')
assert open('public-late').read()=='inert late secret'
try: os.rename('keys','moved')
except OSError as e: assert e.errno==errno.EACCES,('rename',e)
else: raise AssertionError('protected folder renamed')
with open('.env.direct','w') as f: f.write('KEY=1')
open('staged','w').write('x')
try: os.rename('staged','fresh.pem')
except OSError as e: assert e.errno==errno.EACCES,('rename onto a secret name',e)
else: raise AssertionError('a file was renamed onto a secret name')
os.rename('staged','plain.txt')
print('late secrets denied')`}})
	if report.Backend != "bpf" {
		t.Fatalf("launch used %q protection: %s", report.Backend, report.Reason)
	}
	if code != 0 || err != nil || !bytes.Contains(output.Bytes(), []byte("late secrets denied")) {
		t.Fatalf("run code %d: %v\n%s", code, err, output.String())
	}
}

// A key the host saves at 0600 after the box started must stay 0600: a box that widened it would let
// the host's other accounts read it. The box still writes, truncates and removes late secrets, and
// sets or narrows their mode, so key generators, installers, archives and package managers work;
// testdata/filesystem_late_modes.py checks each of them.
func TestFilesystemLateSecretModesRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires an installed client image and local runtime")
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("testdata/filesystem_late_modes.py")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	keyPath := filepath.Join(repo, "host.pem")
	original := make(chan os.FileInfo, 1)
	go func() {
		defer close(original)
		for ctx.Err() == nil {
			if _, err := os.Stat(filepath.Join(repo, "ready")); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if ctx.Err() != nil {
			return
		}
		for _, name := range []string{"host.pem", ".env.host"} {
			_ = os.WriteFile(filepath.Join(repo, name), []byte("inert late key"), 0600)
		}
		info, e := os.Lstat(keyPath)
		if e != nil {
			t.Error(e)
		}
		suid := filepath.Join(repo, "suid.pem")
		_ = os.WriteFile(suid, []byte("inert late key"), 0755)
		_ = os.Chmod(suid, 0755|os.ModeSetuid)
		_ = os.WriteFile(filepath.Join(repo, "go"), nil, 0644)
		original <- info
	}()
	var output bytes.Buffer
	var report FilesystemReport
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "1g", Pids: "256", CPUs: "1"}
	code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{Ctx: ctx, Repo: repo, Image: image, Workdir: "/workspace", Batch: true, Quiet: true, Stdout: &output, Stderr: &output, OnFilesystemReport: func(r FilesystemReport) { report = r }, Cmd: []string{"python3", "-c", string(script), goruntime.GOOS, os.Getenv("COOP_RUNTIME")}})
	t.Log(output.String())
	cancel()
	before := <-original
	if report.Backend != "bpf" {
		t.Fatalf("launch used %q protection: %s (exit %d: %v)", report.Backend, report.Reason, code, err)
	}
	if info, err := os.Lstat(keyPath); err != nil || before == nil || !os.SameFile(before, info) {
		t.Errorf("missing or replaced host key: %v", err)
	} else {
		old, now := before.Sys().(*syscall.Stat_t), info.Sys().(*syscall.Stat_t)
		if old.Uid != now.Uid || old.Gid != now.Gid || info.Mode() != 0600 {
			t.Errorf("host key owner, group or permissions changed: %d:%d 0600 to %d:%d %v", old.Uid, old.Gid, now.Uid, now.Gid, info.Mode())
		}
		if data, err := os.ReadFile(keyPath); err != nil || string(data) != "inert late key" {
			t.Errorf("host key contents changed: %v", err)
		}
	}
	if bytes.Contains(output.Bytes(), []byte("setuid file share refuses writes")) {
		path := filepath.Join(repo, "suid.pem")
		data, e := os.ReadFile(path)
		st, statErr := os.Stat(path)
		if e != nil || statErr != nil || string(data) != "inert late key" || st.Mode()&os.ModeSetuid == 0 {
			t.Error("shared filesystem modified the setuid file")
		}
	}
	if code != 0 || err != nil || !bytes.Contains(output.Bytes(), []byte("late secret modes passed")) {
		t.Fatalf("run code %d: %v", code, err)
	}
}

// The host follows a symlink when it writes a secret by its name, so a box that made `.env` a link to
// notes.txt before the host wrote .env would read the secret in notes.txt. A box may make a link named
// like a secret only to another name like a secret; testdata/filesystem_late_links.py checks the links
// a box may and may not make, and what it can read after the host wrote through them.
func TestFilesystemLateSecretLinksRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires an installed client image and local runtime")
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("testdata/filesystem_late_links.py")
	if err != nil {
		t.Fatal(err)
	}
	cases, err := os.ReadFile("testdata/link_rule_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	written := []string{"id_rsa", "id_ecdsa"}
	for _, c := range linkRuleCases(t) {
		written = append(written, c.Link)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	go func() {
		for {
			if ctx.Err() != nil {
				return
			}
			if _, err := os.Stat(filepath.Join(repo, "linked")); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		for _, name := range written {
			_ = os.WriteFile(filepath.Join(repo, name), []byte("KEY=inert late secret\n"), 0600)
		}
		_ = os.WriteFile(filepath.Join(repo, "written"), nil, 0644)
	}()
	var output bytes.Buffer
	var report FilesystemReport
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "256m", Pids: "64", CPUs: "1"}
	code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{Ctx: ctx, Repo: repo, Image: image, Workdir: "/workspace", Batch: true, Quiet: true, Stdout: &output, Stderr: &output, OnFilesystemReport: func(r FilesystemReport) { report = r }, Cmd: []string{"python3", "-c", string(script), string(cases)}})
	t.Log(output.String())
	if report.Backend != "bpf" {
		t.Fatalf("launch used %q protection: %s (%v)", report.Backend, report.Reason, err)
	}
	for _, name := range []string{"notes.txt", ".env.example", "id_rsa.d/notes.txt", "\u0130d_rsa"} {
		if _, err := os.Lstat(filepath.Join(repo, name)); !os.IsNotExist(err) {
			t.Errorf("the host wrote a late secret into %s through a link the box made (%v)", name, err)
		}
	}
	if target, err := os.Readlink(filepath.Join(repo, "clone", "apps", "web", ".env")); target != "../../.env" {
		t.Errorf("Git in the box checked out apps/web/.env as %q, not a link to ../../.env (%v)", target, err)
	}
	if code != 0 || err != nil || !bytes.Contains(output.Bytes(), []byte("late secret links passed")) {
		t.Fatalf("run code %d: %v", code, err)
	}
}

// A hidden link made before the launch, such as one a box made under mount protection, is never
// judged by the filter. The launch refuses one that leads to a file the box reads, since the host's
// later save of .env would land in notes.txt, and keeps one that leads to a hidden name.
func TestFilesystemHiddenLinksAtLaunchRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires an installed client image and local runtime")
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := func(target, name string) {
		t.Helper()
		_ = os.Remove(filepath.Join(repo, name))
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(repo, name)); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "256m", Pids: "64", CPUs: "1"}
	run := func(script string) (int, string, FilesystemReport, error) {
		var output bytes.Buffer
		var report FilesystemReport
		code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{Ctx: ctx, Repo: repo, Image: image, Workdir: "/workspace", Batch: true, Quiet: true, Stdout: &output, Stderr: &output, OnFilesystemReport: func(r FilesystemReport) { report = r }, Cmd: []string{"python3", "-c", script}})
		return code, output.String(), report, err
	}

	link("notes.txt", ".env")
	_, output, _, err := run("open('ran', 'w').close()")
	var refusal *ui.UsageError
	if !errors.As(err, &refusal) || !strings.Contains(refusal.Cause, ".env is a link to notes.txt.") {
		t.Fatalf("a launch with .env -> notes.txt was not refused: %v\n%s", err, output)
	}
	if _, err := os.Lstat(filepath.Join(repo, "ran")); !os.IsNotExist(err) {
		t.Fatalf("the box ran beside .env -> notes.txt (%v)", err)
	}

	// APFS opens x.tfvarſ for x.tfvars, so the host's save of x.tfvars would follow this link.
	if err := os.Remove(filepath.Join(repo, ".env")); err != nil {
		t.Fatal(err)
	}
	link("notes.txt", "x.tfvarſ")
	if _, err := os.Lstat(filepath.Join(repo, "x.tfvars")); err == nil {
		_, output, _, err := run("open('ran', 'w').close()")
		if !errors.As(err, &refusal) || !strings.Contains(refusal.Cause, "x.tfvarſ is a link to notes.txt.") {
			t.Fatalf("a launch with x.tfvarſ -> notes.txt was not refused: %v\n%s", err, output)
		}
	} else {
		t.Logf("this volume keeps x.tfvarſ apart from x.tfvars (%v)", err)
	}
	if err := os.Remove(filepath.Join(repo, "x.tfvarſ")); err != nil {
		t.Fatal(err)
	}

	link(".env.local", ".env")
	link("../../.env", "apps/web/.env")
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(filepath.Join(repo, "ready")); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if ctx.Err() == nil {
			_ = os.WriteFile(filepath.Join(repo, "apps", "web", ".env"), []byte("KEY=inert late secret\n"), 0o644)
			_ = os.WriteFile(filepath.Join(repo, "go"), nil, 0o644)
		}
	}()
	code, output, report, err := run(`import errno,os,time
open('ready','w').close()
while not os.path.exists('go'): time.sleep(.02)
for p in ['.env', '.env.local', 'apps/web/.env']:
 try: open(p).read()
 except OSError as e: assert e.errno==errno.EACCES,(p,e)
 else: raise AssertionError(p+' readable')
print('hidden links at launch passed')`)
	if report.Backend != "bpf" {
		t.Fatalf("launch used %q protection: %s (%v)", report.Backend, report.Reason, err)
	}
	if data, readErr := os.ReadFile(filepath.Join(repo, ".env.local")); readErr != nil || !bytes.Contains(data, []byte("inert late secret")) {
		t.Errorf("the host's save through apps/web/.env did not reach .env.local: %q %v", data, readErr)
	}
	if code != 0 || err != nil || !strings.Contains(output, "hidden links at launch passed") {
		t.Fatalf("run code %d: %v\n%s", code, err, output)
	}
}

// Raw Docker fixtures run as root outside the normal box entrypoint. The
// project image may put asdf shims first without a selected Python for root.
const fixtureSystemPython = "ASDF_PYTHON_VERSION=system"

// connect(2) and sendto(2) find a Unix socket by its path without opening it. A socket under a
// hidden folder, served by a container outside the box, must refuse both, while a socket in an
// ordinary folder still answers.
func TestFilesystemHiddenSocketsRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires an installed client image and local runtime")
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(repo, 0777); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, "private"), 0777); err != nil {
		t.Fatal(err)
	}
	pattern := "private/\n"
	if os.Getenv("COOP_RUNTIME") == "container" {
		// A captured directory blocks bind itself. Use the same sockets as
		// late secrets so the listener can exist before connect is tested.
		pattern = "private/*.pem\n"
	}
	if err := os.WriteFile(filepath.Join(repo, ".coopignore"), []byte(pattern), 0644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	const serve = `import os,socket,threading
def serve(s):
    if s.type == socket.SOCK_DGRAM:
        while True: s.recv(64)
    s.listen()
    while True:
        c, _ = s.accept(); c.sendall(b'reached'); c.close()
for path, kind in [('private/control.sock', socket.SOCK_STREAM), ('private/dgram.sock', socket.SOCK_DGRAM), ('open.sock', socket.SOCK_STREAM)]:
    s = socket.socket(socket.AF_UNIX, kind); s.bind(path); os.chmod(path, 0o777)
    threading.Thread(target=serve, args=(s,), daemon=True).start()
open('served', 'w').close()
`
	var before string
	if os.Getenv("COOP_RUNTIME") == "container" {
		// Each Apple VM has its own Unix socket namespace. Bind in the
		// protected guest itself. Same-user peers need no mode change.
		before = strings.NewReplacer("control.sock", "control.pem", "dgram.sock", "dgram.pem", "; os.chmod(path, 0o777)", "").Replace(serve)
	} else {
		server := "coop-fs-socket-" + strconv.FormatInt(time.Now().UnixNano(), 36)
		out, err := exec.CommandContext(ctx, "docker", "run", "-d", "--rm", "--name", server, "--network", "none", "-u", "0", "-v", repo+":/workspace", "-w", "/workspace", "-e", fixtureSystemPython, "--entrypoint", "python3", image, "-c", serve+"threading.Event().wait()").CombinedOutput()
		if err != nil {
			t.Fatalf("socket server: %v\n%s", err, out)
		}
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", server).Run() })
		for {
			if _, err := os.Stat(filepath.Join(repo, "served")); err == nil {
				break
			}
			if ctx.Err() != nil {
				t.Fatal("socket server never became ready")
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	var output bytes.Buffer
	var report FilesystemReport
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "256m", Pids: "64", CPUs: "1"}
	code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{Ctx: ctx, Repo: repo, Image: image, Workdir: "/workspace", Batch: true, Quiet: true, Stdout: &output, Stderr: &output, OnFilesystemReport: func(r FilesystemReport) { report = r }, Cmd: []string{"python3", "-c", before + `import errno,socket
for path, kind, reach in [('private/control.sock', socket.SOCK_STREAM, 'connect'), ('private/dgram.sock', socket.SOCK_DGRAM, 'connect'), ('private/dgram.sock', socket.SOCK_DGRAM, 'sendto')]:
    if 'serve' in globals(): path = path.replace('.sock', '.pem')
    s = socket.socket(socket.AF_UNIX, kind)
    try:
        s.connect(path) if reach == 'connect' else s.sendto(b'x', path)
    except OSError as e: assert e.errno == errno.EACCES, (path, reach, e)
    else: raise AssertionError(path + ' reachable by ' + reach)
s = socket.socket(socket.AF_UNIX); s.connect('open.sock')
assert s.recv(16) == b'reached'
print('hidden sockets denied')`}})
	if report.Backend != "bpf" {
		t.Fatalf("launch used %q protection: %s (code %d: %v)\n%s", report.Backend, report.Reason, code, err, output.String())
	}
	if code != 0 || err != nil || !bytes.Contains(output.Bytes(), []byte("hidden sockets denied")) {
		t.Fatalf("run code %d: %v\n%s", code, err, output.String())
	}
}

// Coop removes the box of an open or offline run on kernel filesystem protection itself, so such a
// run ends as a filtered one does: the cleanup it begins at once, then the stop line once the
// removal is confirmed. It ended at "Starting sh" before, with nothing to say the box had stopped.
func TestFilesystemBoxRunNamesItsStopRuntime(t *testing.T) {
	pinLaunchClock(t)
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires an installed client image and local runtime")
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, egress := range []string{"none", "open"} {
		t.Run(egress, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), BoxHome: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: egress, NoNewPrivileges: true, Memory: "256m", Pids: "64", CPUs: "1"}
			var output bytes.Buffer
			var code int
			var runErr error
			narration := captureStderr(t, func() {
				code, runErr = Run(cfg, fixtureRuntime(t, cfg), RunSpec{Repo: repo, Image: image, Workdir: "/workspace", Stdout: &output, Stderr: &output, Cmd: []string{"sh", "-c", "exit 3"}})
			})
			if code != 3 || runErr != nil {
				t.Fatalf("run code %d: %v\n%s\n%s", code, runErr, narration, output.String())
			}
			if want := "\nStarting sh · setup took 0s\n\nStopping sh · ran for 0s\n\nThe co:op box has stopped: main process exited with status 3.\n"; !strings.HasSuffix(narration, want) {
				t.Fatalf("the run narrated %q, want it to end with %q", narration, want)
			}
		})
	}
}

// A person can stop a box by signalling coop itself: `kill` from another window, or the terminal
// closing (SIGHUP). Coop removes a filesystem-protected box itself, so the signal has to end in the
// same teardown as a normal exit. It used to kill coop where it stood, and the box's owner
// container kept running until the next launch in that project swept it.
func TestFilesystemBoxRunStopsOnAHostSignalRuntime(t *testing.T) {
	pinLaunchClock(t)
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires an installed client image and local runtime")
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The containers of this run: the ones that mount its repository.
	rt := fixtureRuntime(t, &config.Config{})
	required := 2
	if rt.AppleReady() {
		required = 1
	} // the kernel owner and box share the same VM
	remove := func(name string) { _ = exec.Command(rt.Name, "rm", "-f", name).Run() }
	containers := func() []string {
		if rt.AppleReady() {
			rows, err := rt.AppleResources(context.Background(), "container", false, nil)
			if err != nil {
				t.Error(err)
				return nil
			}
			var owned []string
			for _, r := range rows {
				if r.Configuration.Labels[appleLaunchLabel] == "" {
					continue
				}
				for _, m := range r.Configuration.Mounts {
					if m.Source == repo {
						owned = append(owned, r.ID)
						break
					}
				}
			}
			return owned
		}
		ids, _ := exec.Command("docker", "ps", "--quiet", "--no-trunc").Output()
		var mine []string
		for _, id := range strings.Fields(string(ids)) {
			seen, _ := exec.Command("docker", "inspect", "--format", "{{.Name}} {{json .Mounts}}", id).Output()
			if name, mounts, _ := strings.Cut(string(seen), " "); strings.Contains(mounts, repo) {
				mine = append(mine, strings.TrimPrefix(name, "/"))
			}
		}
		return mine
	}
	for _, test := range []struct {
		signal syscall.Signal
		reason string
	}{{syscall.SIGTERM, "stopped by SIGTERM"}, {syscall.SIGHUP, "stopped by SIGHUP"}} {
		t.Run(test.signal.String(), func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir(), BoxHome: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "256m", Pids: "64", CPUs: "1"}
			// The signal goes to this test binary. This second listener keeps it alive when the run
			// does not listen, as before the fix or on a host that starts a plain box: the rest of the
			// suite still runs, and the test says what happened.
			backstop := make(chan os.Signal, 1)
			signal.Notify(backstop, test.signal)
			defer signal.Stop(backstop)
			var output bytes.Buffer
			var code int
			var runErr error
			started, returned, forced := make(chan []string, 1), make(chan struct{}), make(chan bool, 1)
			narration := captureStderr(t, func() {
				go func() {
					var running []string
					for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline) && len(running) < required; time.Sleep(500 * time.Millisecond) {
						running = containers()
					}
					started <- running
					if len(running) >= required {
						_ = syscall.Kill(os.Getpid(), test.signal)
					}
					// A run the signal did not stop is ended by removing its containers.
					select {
					case <-returned:
						forced <- false
					case <-time.After(time.Minute):
						for _, name := range containers() {
							remove(name)
						}
						forced <- true
					}
				}()
				code, runErr = Run(cfg, fixtureRuntime(t, cfg), RunSpec{Repo: repo, Image: image, Workdir: "/workspace", Stdout: &output, Stderr: &output, Cmd: []string{"sleep", "600"}})
				close(returned)
			})
			if running := <-started; len(running) < required {
				t.Fatalf("the box and its owner never both ran (%v), so no signal was sent\n%s", running, narration)
			}
			if <-forced {
				t.Fatalf("the run did not stop within a minute of %s; its containers were removed to end it\n%s", test.signal, narration)
			}
			if code != 128+int(test.signal) {
				t.Errorf("run code %d (%v), want %d, the status of a command that signal ended\n%s", code, runErr, 128+int(test.signal), narration)
			}
			if want := "\nStopping sleep · ran for 0s\n\nThe co:op box has stopped: " + test.reason + ".\n"; !strings.HasSuffix(narration, want) {
				t.Errorf("the run narrated %q, want it to end with %q", narration, want)
			}
			if left := containers(); len(left) != 0 {
				t.Errorf("containers outlived the run: %v", left)
				for _, name := range left {
					remove(name)
				}
			}
		})
	}
}

func checkAppleDirectBinds(t *testing.T) {
	rt := fixtureRuntime(t, &config.Config{})
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, ".agent"), 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(repo, ".agent", "compose.yml")
	ignore := filepath.Join(repo, ".coopignore")
	doc := fmt.Sprintf(`services:
  probe:
    image: %s
    volumes: ["../.env:/covered:ro", "../.coopignore:/policy:ro"]
    command: ["sleep","180"]
    healthcheck:
      test: ["CMD-SHELL","test -f /covered && test ! -s /covered && test -s /policy"]
      interval: 1s
      timeout: 2s
      retries: 3
`, appleBase())
	for path, body := range map[string]string{file: doc, ignore: "# first\n", filepath.Join(repo, ".env"): "inert secret"} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const owner = "session-direct"
	ctx := context.WithValue(t.Context(), markServiceDefinitionKey{}, true)
	defer func() {
		if err := StopServicesForOwner(context.Background(), rt, repo, repo, owner, true); err != nil {
			t.Error(err)
		}
	}()
	start := func(expected string) string {
		t.Helper()
		var out bytes.Buffer
		if _, err := startServicesFileContext(ctx, rt, repo, file, owner, "", nil, io.Discard, &out, false, false, nil, nil); err != nil {
			t.Fatalf("start direct binds: %v %s", err, out.String())
		}
		if _, ok := stackRunning(ctx, rt, repo, file, owner, false); !ok {
			t.Fatal("unchanged direct binds refused a session join")
		}
		rows, err := rt.AppleResources(ctx, "container", false, map[string]string{composeProjectLabel: ComposeProjectFor(repo, owner)})
		if err != nil || len(rows) != 1 || rows[0].Configuration.Labels[runtime.AppleInstance] == "" {
			t.Fatalf("direct VM identity: %d %v", len(rows), err)
		}
		out.Reset()
		if code, err := rt.RunInterruptible(ctx, nil, &out, &out, "exec", rows[0].ID, "cat", "/policy"); err != nil || code != 0 || strings.TrimSpace(out.String()) != expected {
			t.Fatalf("direct policy: %d %v %q", code, err, out.String())
		}
		return rows[0].Configuration.Labels[runtime.AppleInstance]
	}
	first := start("# first")
	if start("# first") != first {
		t.Fatal("replaced unchanged direct binds")
	}
	if err := os.WriteFile(ignore, []byte("# second\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := stackRunning(ctx, rt, repo, file, owner, false); ok {
		t.Fatal("joined stale policy copy")
	}
	if start("# second") == first {
		t.Fatal("retained stale policy copy")
	}
}

func checkAppleServiceReuse(t *testing.T, repo string) {
	rt := fixtureRuntime(t, &config.Config{})
	file := filepath.Join(repo, "compose.yml")
	save := func(name, body string) {
		t.Helper()
		tmp := filepath.Join(repo, "next")
		if err := os.WriteFile(tmp, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(repo, name)); err != nil {
			t.Fatal(err)
		}
	}
	save("later", "initially public")
	// The service itself checks access. Only a successful check creates
	// the readiness marker in this VM's private filesystem.
	script := `import os,errno,time
def hidden(name):
 try: open(name).read()
 except OSError as e: assert e.errno==errno.EACCES or e.errno==errno.ENOENT and not os.path.lexists(name),(name,e)
 else: raise AssertionError(name+' was readable')
hidden('.env')
if open('public').read()=='policy changed': hidden('later')
else: assert open('later').read()=='initially public'
open('/tmp/ready','w').close()
time.sleep(300)`
	services := map[string]any{}
	for _, name := range []string{"alpha", "beta"} {
		services[name] = map[string]any{
			"image": appleBase(), "volumes": []string{".:/workspace:ro"}, "working_dir": "/workspace",
			"command":     []string{"python3", "-c", script},
			"healthcheck": map[string]any{"test": []string{"CMD-SHELL", "test -f /tmp/ready"}, "interval": "1s", "timeout": "2s", "retries": 3},
		}
	}
	data, err := yaml.Marshal(map[string]any{"services": services})
	if err != nil {
		t.Fatal(err)
	}
	save("compose.yml", string(data))
	defer func() {
		if err := DownServicesFile(rt, repo, file, false, io.Discard, io.Discard); err != nil {
			t.Error(err)
		}
	}()
	project := ComposeProjectFor(repo, "")
	instances := func() map[string]string {
		t.Helper()
		rows, err := rt.AppleResources(t.Context(), "container", true, map[string]string{composeProjectLabel: project})
		if err != nil {
			t.Fatal(err)
		}
		res := map[string]string{}
		for _, row := range rows {
			labels := row.Configuration.Labels
			name := labels[composeServiceLabel]
			if row.Status.State != "running" || labels[runtime.AppleInstance] == "" || res[name] != "" {
				t.Fatalf("unexpected service %q: %s", name, row.Status.State)
			}
			res[name] = labels[runtime.AppleInstance]
		}
		return res
	}
	up := func() map[string]string {
		t.Helper()
		var out bytes.Buffer
		if _, err := UpServicesReviewed(rt, repo, file, nil, &out, &out); err != nil {
			t.Fatalf("up: %v %s", err, out.String())
		}
		res := instances()
		if len(res) != 2 || res["alpha"] == "" || res["beta"] == "" {
			t.Fatal("missing service VM")
		}
		return res
	}
	checkJoin := func(want bool) {
		t.Helper()
		if _, ok := stackRunning(t.Context(), rt, repo, file, "", false); ok != want {
			t.Fatalf("can join stack = %v, want %v", ok, want)
		}
	}
	first := up()
	save("public", "edited public")
	checkJoin(true)
	second := up()
	for name, id := range first {
		if second[name] != id {
			t.Fatalf("%s: restarted after public save", name)
		}
	}
	save(".env", "replacement inert fixture")
	checkJoin(false)
	third := up()
	for name, id := range second {
		if third[name] == id {
			t.Fatalf("%s: protected replacement reused old admission", name)
		}
	}
	save("public", "policy changed")
	save(".coopignore", "later\n")
	checkJoin(false)
	fourth := up()
	for name, id := range third {
		if fourth[name] == id {
			t.Fatalf("%s: policy change reused old admission", name)
		}
	}
	reject := func() {
		t.Helper()
		broken, err := yaml.Marshal(map[string]any{"services": services})
		if err != nil {
			t.Fatal(err)
		}
		save("compose.yml", string(broken))
		if _, err := UpServicesReviewed(rt, repo, file, nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "failed its health check") {
			t.Fatalf("expected failed health check: %v", err)
		}
	}
	bad := map[string]any{"test": []string{"CMD", "false"}, "interval": "1s", "timeout": "2s", "retries": 1}
	services["gamma"] = map[string]any{"image": appleBase(), "command": []string{"sleep", "60"}, "healthcheck": bad}
	reject()
	if left := instances(); len(left) != 2 || left["alpha"] != fourth["alpha"] || left["beta"] != fourth["beta"] {
		t.Fatal("failed addition displaced an existing service")
	}
	delete(services, "gamma")
	// A failed replacement of the second service must leave the first running.
	services["beta"].(map[string]any)["healthcheck"] = bad
	reject()
	if left := instances(); len(left) != 1 || left["alpha"] != fourth["alpha"] {
		t.Fatal("failed launch did not preserve just the healthy sibling")
	}
	save("compose.yml", string(data))
	if again := up(); again["alpha"] != fourth["alpha"] || again["beta"] == fourth["beta"] {
		t.Fatal("unexpected service replacement after recovery")
	}
}

func TestFilesystemUnmountedServiceRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" || os.Getenv("COOP_RUNTIME") == "container" {
		t.Skip("requires Docker filesystem qualification")
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, filepath.Join(repo, ".gitignore"), ".tools/\n")
	writeRepoFile(t, filepath.Join(repo, ".tools", "seed"), "private")
	target := filepath.Join(t.TempDir(), "tool")
	writeRepoFile(t, target, "outside")
	if err := os.Symlink(target, filepath.Join(repo, ".tools", "tool")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(repo, "compose.yml")
	writeRepoFile(t, file, fmt.Sprintf("services:\n  db:\n    image: %q\n    command: [sleep, '120']\n    stop_grace_period: 1s\n    tmpfs: [/data]\n", image))
	rt := runtime.Runtime{Name: "docker"}
	defer func() {
		if err := DownServicesFile(rt, repo, file, false, io.Discard, io.Discard); err != nil {
			t.Error(err)
		}
	}()
	for range 2 {
		var output bytes.Buffer
		if _, err := UpServicesReviewed(rt, repo, file, nil, &output, &output); err != nil {
			t.Fatalf("up: %v\n%s", err, output.String())
		}
	}
}

func TestFilesystemServiceReuseRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local runtime qualification")
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{".env": "inert secret", "public": "initial public"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if os.Getenv("COOP_RUNTIME") == "container" {
		t.Run("direct", checkAppleDirectBinds)
		t.Run("stack", func(t *testing.T) { checkAppleServiceReuse(t, repo) })
		return
	}
	doc := map[string]any{"services": map[string]any{"fixture": map[string]any{
		"image": image, "volumes": []string{".:/workspace:ro"}, "working_dir": "/workspace", "command": []string{"sleep", "120"},
		"healthcheck": map[string]any{"test": []string{"CMD-SHELL", "test -r /workspace/public"}, "interval": "1s", "timeout": "2s", "retries": 3},
	}}}
	data, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(repo, "compose.yml")
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	rt := runtime.Runtime{Name: "docker"}
	defer func() {
		if err := DownServicesFile(rt, repo, file, false, io.Discard, io.Discard); err != nil {
			t.Error(err)
		}
	}()
	var starts []time.Time
	start := func() filesystemRecord {
		t.Helper()
		var output bytes.Buffer
		if _, err := UpServicesReviewed(rt, repo, file, nil, &output, &output); err != nil {
			t.Fatalf("up: %v\n%s", err, output.String())
		}
		state, err := serviceStateRoot("filesystem")
		if err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(state)
		if err != nil {
			t.Fatal(err)
		}
		var records []filesystemRecord
		for _, entry := range entries {
			r, err := readFilesystemRecord(filepath.Join(state, entry.Name()))
			if err == nil && r.Workspace == repo && r.Services {
				records = append(records, r)
			}
		}
		if len(records) != 1 {
			t.Fatalf("expected one retained admission, got %d", len(records))
		}
		docker, err := runtime.BindDockerForSetup(t.Context(), rt, records[0].Endpoint, records[0].DaemonID)
		if err != nil {
			t.Fatal(err)
		}
		defer docker.Close()
		value, present, err := docker.InspectContainer(t.Context(), records[0].Consumers[len(records[0].Consumers)-1])
		if err != nil || !present || !value.State.Running {
			t.Fatalf("service is not running: %v", err)
		}
		starts = append(starts, value.State.StartedAt)
		return records[0]
	}
	// Branches differ in whether a named command's parent exists.
	putHostFile(t, repo, ".claude/settings.json", `{"hooks":[{"command":"./tools/scripts/check.sh"}]}`, 0644)
	putHostFile(t, repo, "tools/scripts/check.sh", "true\n", 0755)
	first := start()
	if err := os.WriteFile(filepath.Join(repo, "public-next"), []byte("edited public"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(repo, "public-next"), filepath.Join(repo, "public")); err != nil {
		t.Fatal(err)
	}
	second := start()
	if second.Parent != first.Parent || second.Consumers[len(second.Consumers)-1].ID != first.Consumers[len(first.Consumers)-1].ID || !starts[0].Equal(starts[1]) {
		t.Fatal("ordinary public edit restarted unchanged service")
	}
	t.Log("second up reused exact consumer and helper after an ordinary host atomic save")
	for _, path := range []string{"tools/scripts", "tools", ""} {
		if path == "" {
			putHostFile(t, repo, "tools/scripts/check.sh", "true\n", 0755)
		} else if err := os.RemoveAll(filepath.Join(repo, path)); err != nil {
			t.Fatal(err)
		}
		current := start()
		if current.Parent != first.Parent || current.Consumers[len(current.Consumers)-1].ID != first.Consumers[len(first.Consumers)-1].ID || !starts[0].Equal(starts[len(starts)-1]) {
			t.Fatalf("a named script's folder changing (%q) restarted the service", path)
		}
	}
	t.Log("named script folders disappeared and returned with no service restart")
	if err := os.WriteFile(filepath.Join(repo, ".env-next"), []byte("replaced inert secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(repo, ".env-next"), filepath.Join(repo, ".env")); err != nil {
		t.Fatal(err)
	}
	third := start()
	if third.Parent == second.Parent {
		t.Fatal("changed protected identity reused old admission")
	}
	t.Log("changed protected identity re-admitted the service and retired its old controller")
	docker, err := runtime.BindDockerForSetup(t.Context(), rt, third.Endpoint, third.DaemonID)
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	if err := docker.RemoveContainer(t.Context(), third.Controller.Container); err != nil {
		t.Fatal(err)
	}
	fourth := start()
	if fourth.Parent == third.Parent || fourth.Controller.Name == third.Controller.Name {
		t.Fatal("dead controller reused instead of replacing the service admission")
	}
	t.Log("controller death replaced the service under a fresh protected generation")
}

func TestFilesystemMixedServicesRuntime(t *testing.T) {
	image := os.Getenv("COOP_FILESYSTEM_CLIENT_IMAGE")
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local Docker qualification")
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{".env": "inert secret", "public": "public fixture"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	services := map[string]any{}
	for _, name := range []string{"alpha", "beta"} {
		services[name] = map[string]any{
			"image": image, "volumes": []string{".:/workspace:ro"}, "working_dir": "/workspace", "command": []string{"sleep", "300"},
			"healthcheck": map[string]any{"test": []string{"CMD-SHELL", "test -r /workspace/public"}, "interval": "1s", "timeout": "2s", "retries": 1},
		}
	}
	file := filepath.Join(repo, "compose.yml")
	write := func() {
		t.Helper()
		data, err := yaml.Marshal(map[string]any{"services": services})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	rt := runtime.Runtime{Name: "docker"}
	defer func() {
		if err := DownServicesFile(rt, repo, file, false, io.Discard, io.Discard); err != nil {
			t.Error(err)
		}
	}()
	start := func() error {
		var output bytes.Buffer
		_, err := UpServicesReviewed(rt, repo, file, nil, &output, &output)
		t.Log(output.String())
		return err
	}
	if err := start(); err != nil {
		t.Fatal(err)
	}
	read := func() map[string]filesystemRecord {
		t.Helper()
		state, err := serviceStateRoot("filesystem")
		if err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(state)
		if err != nil {
			t.Fatal(err)
		}
		records := map[string]filesystemRecord{}
		for _, entry := range entries {
			r, err := readFilesystemRecord(filepath.Join(state, entry.Name()))
			if err != nil {
				t.Logf("read admission %s: %v", entry.Name(), err)
			}
			if err == nil && r.Workspace == repo && r.Services {
				if _, duplicate := records[r.Service]; duplicate {
					t.Fatalf("duplicate retained admission for %s", r.Service)
				}
				records[r.Service] = r
			}
		}
		return records
	}
	first := read()
	if len(first) != 2 {
		t.Fatalf("initial service admissions: %d", len(first))
	}
	docker, err := runtime.BindDockerForSetup(t.Context(), rt, first["beta"].Endpoint, first["beta"].DaemonID)
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	consumer := func(r filesystemRecord) runtime.DockerRef { return r.Consumers[len(r.Consumers)-1] }
	beta := consumer(first["beta"])
	if err := docker.StopContainer(t.Context(), beta, 1); err != nil {
		t.Fatal(err)
	}
	// Count admissions only: the full pass also retires controllers earlier tests left dead.
	if removed, err := recoverFilesystemAdmissions(t.Context(), rt, repo); err != nil || removed != 0 {
		t.Fatalf("stopped service admission lost: %d %v", removed, err)
	}
	services["alpha"].(map[string]any)["environment"] = map[string]string{"FIXTURE_REVISION": "2"}
	write()
	if err := start(); err != nil {
		t.Fatal(err)
	}
	second := read()
	if len(second) != 2 || second["alpha"].Parent == first["alpha"].Parent || second["beta"].Parent != first["beta"].Parent || consumer(second["beta"]).ID != beta.ID {
		t.Fatal("mixed service start failed to replace only changed alpha and reuse stopped beta")
	}
	for _, r := range second {
		if _, err := docker.ExecRead(t.Context(), consumer(r), 1024, "python3", "-c", `import errno
assert open('/workspace/public').read()=='public fixture'
try: open('/workspace/.ENV').read()
except OSError as e: assert e.errno==errno.EACCES or e.errno==errno.ENOENT and not __import__('os').path.lexists('/workspace/.ENV')
else: raise AssertionError('secret exposed')`); err != nil {
			t.Fatal(err)
		}
	}
	t.Log("changed alpha replaced; stopped beta reused and restarted with secret protection intact")
	services["alpha"].(map[string]any)["healthcheck"].(map[string]any)["test"] = []string{"CMD-SHELL", "false"}
	write()
	if err := start(); err == nil {
		t.Fatal("unhealthy replacement accepted")
	}
	value, present, err := docker.InspectContainer(t.Context(), beta)
	if err != nil || !present || !value.State.Running {
		t.Fatalf("failed replacement destroyed reused sibling: %t %v", present, err)
	}
	if _, err := RecoverFilesystemAdmissions(t.Context(), rt, repo); err != nil {
		t.Fatal(err)
	}
	remaining := read()
	if len(remaining) != 1 || remaining["beta"].Parent != first["beta"].Parent {
		t.Fatalf("failed start retained unexpected service admissions: %d", len(remaining))
	}
	t.Log("failed alpha healthcheck cleaned its new admission while reused beta remained running")
}

// The child retains the real admission lease and attached Docker client until
// the parent kills it. No synthetic stale-PID record stands in for a host crash.
func TestFilesystemCrashOwnerRuntime(t *testing.T) {
	repo := os.Getenv("COOP_FILESYSTEM_CRASH_REPO")
	if repo == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("child of the filesystem crash test")
	}
	a, err := prepareFilesystemAdmission(t.Context(), runtime.Runtime{Name: "docker"}, []string{repo}, [][]string{nil}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := a.close(); err != nil {
			t.Error(err)
		}
	}()
	options := []string{"--network", "none", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--mount", networkMount("bind", repo, "/workspace", false)}
	image, _, err := a.docker.Image(t.Context(), os.Getenv("COOP_FILESYSTEM_CLIENT_IMAGE"))
	if err != nil {
		t.Fatal(err)
	}
	code, err := a.run(t.Context(), image, []string{"sleep", "120"}, options, nil, io.Discard, io.Discard, func() error {
		return os.WriteFile(os.Getenv("COOP_FILESYSTEM_CRASH_READY"), []byte(a.dir), 0600)
	})
	t.Fatalf("crash fixture unexpectedly returned: %d %v", code, err)
}

func TestFilesystemHostCrashRecoveryRuntime(t *testing.T) {
	if os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" || os.Getenv("COOP_FILESYSTEM_CLIENT_IMAGE") == "" {
		t.Skip("requires explicit local Docker qualification")
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("inert crash fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(t.TempDir(), "ready")
	log, err := os.Create(filepath.Join(t.TempDir(), "child.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	child := exec.Command(os.Args[0], "-test.run=^TestFilesystemCrashOwnerRuntime$", "-test.v")
	child.Env = append(os.Environ(), "COOP_FILESYSTEM_CRASH_REPO="+repo, "COOP_FILESYSTEM_CRASH_READY="+ready)
	child.Stdout, child.Stderr = log, log
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := RecoverFilesystemAdmissions(ctx, runtime.Runtime{Name: "docker"}, repo); err != nil {
			t.Error(err)
		}
	}()
	var dir string
	deadline := time.NewTimer(time.Minute)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
waitReady:
	for {
		select {
		case <-deadline.C:
			data, _ := os.ReadFile(log.Name())
			t.Fatalf("child admission timed out: %s", data)
		case <-tick.C:
			data, err := os.ReadFile(ready)
			if err == nil && len(data) > 0 {
				dir = string(data)
				break waitReady
			}
		}
	}
	record, err := readFilesystemRecord(dir)
	if err != nil {
		t.Fatal(err)
	}
	rt := runtime.Runtime{Name: "docker"}
	// Count admissions only: the full pass also retires controllers earlier tests left dead, such
	// as the one TestFilesystemSharedControllerRuntime removes, and that is not this admission.
	if n, err := recoverFilesystemAdmissions(t.Context(), rt, repo); err != nil || n != 0 {
		t.Fatalf("live supervisor was reaped: %d %v", n, err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("live supervisor's admission state is gone: %v", err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err == nil {
		t.Fatal("child exited normally instead of SIGKILL")
	}
	docker, err := runtime.BindDockerForSetup(t.Context(), rt, record.Endpoint, record.DaemonID)
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	consumer := record.Consumers[len(record.Consumers)-1]
	value, present, err := docker.InspectContainer(t.Context(), consumer)
	if err != nil || !present || !value.State.Running {
		t.Fatalf("crash did not leave a running consumer: %v", err)
	}
	output, err := docker.ExecRead(t.Context(), consumer, 1024, "python3", "-c", `import errno
try: open('/workspace/.ENV').read()
except OSError as e: assert e.errno==errno.EACCES or e.errno==errno.ENOENT and not __import__('os').path.lexists('/workspace/.ENV'),e
else: raise AssertionError('secret readable after host crash')`)
	if err != nil {
		t.Fatalf("protection after host crash: %v %s", err, output)
	}
	if n, err := recoverFilesystemAdmissions(t.Context(), rt, repo); err != nil || n != 1 {
		t.Fatalf("crashed admission recovery: %d %v", n, err)
	}
	for _, ref := range append(record.Consumers, record.Helper) {
		if _, present, err := docker.InspectContainer(t.Context(), ref); err != nil || present {
			t.Fatalf("retained %s after recovery: %v", ref.Name, err)
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("retained state after recovery: %v", err)
	}
	t.Log("SIGKILL of the real host supervisor kept the running consumer protected; exact recovery removed consumers, helper and kernel attachments")
}

func TestFilesystemPolicyOperationsRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local Docker qualification")
	}
	// Every fixture is committed: Git-tracked hidden files get no empty cover, so the kernel
	// policy alone answers each workflow below.
	repo, git := gitrepo.New(t)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"private/bin", "bin"} {
		if err := os.MkdirAll(filepath.Join(repo, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{".env": "inert fixture", "public": "public fixture", "private/key": "inert fixture", "Café": "inert Unicode fixture", ".coopignore": "private/\nCafé\n"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	// The same command in a hidden and a public PATH folder: the search must pass over the hidden one.
	for dir, body := range map[string]string{"private/bin": "#!/bin/sh\necho hidden tool\n", "bin": "#!/bin/sh\necho public tool\n"} {
		if err := os.WriteFile(filepath.Join(repo, dir, "tool"), []byte(body), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for target, alias := range map[string]string{".env": "a-secret-alias", ".coopignore": "policy-alias"} {
		if err := os.Link(filepath.Join(repo, target), filepath.Join(repo, alias)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("missing.pem", filepath.Join(repo, "hidden-link.pem")); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-qm", "fixtures")
	script, err := os.ReadFile("testdata/filesystem_workflows.py")
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "256m", Pids: "64", CPUs: "1"}
	code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Workdir: "/workspace", Batch: true, Quiet: true, Stdout: &output, Stderr: &output, Cmd: []string{"python3", "-c", string(script)}})
	if err != nil || code != 0 {
		t.Fatalf("policy workflows: %d %v\n%s", code, err, output.String())
	}
	t.Log(output.String())
}

// Host Git runs the commands a repository's own Git folder names, and none of that shows in a diff. A
// box therefore reads .git/config, hooks and info and cannot change them, cannot create the files
// that would override them, and still commits, merges and rebases. After the box, plain Git on the
// host runs nothing the box asked for.
// A box's Git commands that save a setting work as they do outside a box, and the next box of the
// checkout has the remotes and upstreams they saved. The project's own config never changes, a hook
// or an alias that works in another repository gets that repository, and nothing a box planted for
// a later box or for host Git to run survives it.
func TestFilesystemGitSettingsRuntime(t *testing.T) {
	gitSettingsRuntime(t, true)
}

func TestFilesystemGitSettingsMountRuntime(t *testing.T) {
	if os.Getenv("COOP_RUNTIME") == "container" {
		t.Skip("requires Docker mounts")
	}
	gitSettingsRuntime(t, false)
}

func gitSettingsRuntime(t *testing.T, kernel bool) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local Docker qualification")
	}
	liveServiceState(t)
	repo, git := gitrepo.New(t)
	CleanupMountedTempDir(t, repo)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(repo, "git-settings-ran")
	if err := os.WriteFile(filepath.Join(repo, "payload.sh"), []byte("#!/bin/sh\ntouch "+marker+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-qm", "fixtures")
	// The remote's folder exists in the box only: the box makes it.
	git("remote", "add", "origin", "/tmp/elsewhere/origin.git")
	git("config", "host.key", "from the host")
	// A hook that works in a repository of its own, as a test suite run from a hook does. Git gives
	// the hook of a linked worktree that worktree's GIT_DIR, in a box or not, so it does nothing there.
	hook := `#!/bin/sh
[ -z "$GIT_DIR" ] || exit 0
[ -z "$COOP_HOOK_RAN" ] || { echo again >>/tmp/hook/again; exit 0; }
export COOP_HOOK_RAN=1
mkdir -p /tmp/hook
command -v git >/tmp/hook/which
git init -q /tmp/hook/repo || exit 1
git -C /tmp/hook/repo -c user.name=H -c user.email=h@h commit -q --allow-empty -m hook || exit 1
git -C /tmp/hook/repo for-each-ref --format='%(refname)' >/tmp/hook/refs
git -C /tmp/hook/repo rev-parse --path-format=absolute --git-common-dir >/tmp/hook/common
`
	if err := os.MkdirAll(filepath.Join(repo, ".git", "hooks"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "hooks", "post-commit"), []byte(hook), 0755); err != nil {
		t.Fatal(err)
	}
	hostConfig, err := os.ReadFile(filepath.Join(repo, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	hooks := folderNames(t, filepath.Join(repo, ".git", "hooks"))
	script, err := os.ReadFile("testdata/filesystem_git_settings.py")
	if err != nil {
		t.Fatal(err)
	}
	root, err := gitSettingsRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	launch := func(phase string) {
		t.Helper()
		var output bytes.Buffer
		cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: kernel, Memory: "512m", Pids: "128", CPUs: "1"}
		var backend string
		code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Batch: true, Quiet: true, Stdout: &output, Stderr: &output, Cmd: []string{"python3", "-c", string(script), phase},
			OnFilesystemReport: func(r FilesystemReport) { backend = r.Backend }})
		if !kernel && backend != "mounts" {
			t.Fatalf("wanted mount protection, got %s: %v", backend, err)
		}
		if err != nil || code != 0 {
			t.Fatalf("%s box: %d %v\n%s", phase, code, err, output.String())
		}
		t.Log(output.String())
		// The host: the project's config and hooks are what they were, the box's folder is gone,
		// and host Git runs nothing the box named.
		if after, err := os.ReadFile(filepath.Join(repo, ".git", "config")); err != nil || !bytes.Equal(after, hostConfig) {
			t.Fatalf("after the %s box the project's config changed: %v\n%s", phase, err, after)
		}
		if after := folderNames(t, filepath.Join(repo, ".git", "hooks")); !slices.Equal(after, hooks) {
			t.Fatalf("after the %s box the project's hooks = %q, were %q", phase, after, hooks)
		}
		if left := folderNames(t, filepath.Join(root, "boxes")); len(left) != 0 {
			t.Fatalf("the %s box's private Git folder stayed: %q", phase, left)
		}
		git("status", "--porcelain")
		git("log", "--oneline", "-1")
		git("fsck", "--no-dangling")
		if _, err := os.Lstat(marker); !os.IsNotExist(err) {
			t.Fatalf("after the %s box Git ran the box's command: %v", phase, err)
		}
	}
	launch("first")
	saved := savedSettings(t, repo)
	for key, want := range map[string][]string{
		"remote.origin.url": {"/tmp/fixture/origin.git"}, "remote.lib.url": {"/tmp/fixture/library"},
		"branch.topic.remote": {"origin"}, "branch.topic.merge": {"refs/heads/topic"},
		"branch.side.remote": {"origin"}, "branch.side.merge": {"refs/heads/main"},
		"submodule.sub.url": {"/tmp/fixture/library"},
	} {
		if !slices.Equal(saved[key], want) {
			t.Errorf("saved %s = %q, want %q", key, saved[key], want)
		}
	}
	for key := range saved {
		if !savableGitKey(key) {
			t.Errorf("saved %s, which is not a savable key", key)
		}
	}
	launch("second")

	// A launch that was killed can leave its container running. The next launch asks the runtime
	// and leaves that box's folder alone until the container is gone.
	rt := fixtureRuntime(t, &config.Config{ConfigDir: t.TempDir()})
	if rt.Name != "docker" {
		return
	}
	mounted := gitSettingsMounted(t.Context(), rt)
	dead, err := prepareGitSettings(repo, gitConfigView{workdir: repo}, mounted)
	if err != nil || dead == nil {
		t.Fatalf("prepareGitSettings = %v, %v", dead, err)
	}
	name := "coop-git-settings-test-" + dead.id
	args := append([]string{"run", "-d", "--rm", "--name", name, "--label", LabelKey + "=" + LabelBox, "--network", "none", "--entrypoint", "sleep"},
		append(gitSettingsArgs(dead.dir, filepath.Join(repo, "payload.sh"), repo), image, "300")...)
	if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
		t.Fatalf("start a container that outlives its launch: %v\n%s", err, out)
	}
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			_ = exec.Command("docker", "rm", "-f", name).Run()
		}
	}
	defer stop()
	dead.lock.Close() // the launch is gone, its container is not
	next, err := prepareGitSettings(repo, gitConfigView{workdir: repo}, mounted)
	if err != nil || next == nil {
		t.Fatalf("prepareGitSettings = %v, %v", next, err)
	}
	next.close()
	if _, err := os.Lstat(filepath.Join(dead.dir, ".git", "config")); err != nil {
		t.Fatalf("the folder of a box whose container runs was removed: %v", err)
	}
	stop()
	next, err = prepareGitSettings(repo, gitConfigView{workdir: repo}, mounted)
	if err != nil || next == nil {
		t.Fatalf("prepareGitSettings = %v, %v", next, err)
	}
	next.close()
	if left := folderNames(t, filepath.Join(root, "boxes")); len(left) != 0 {
		t.Fatalf("with its container gone the box's folder stayed: %q", left)
	}
}

func TestFilesystemGitMetadataRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local runtime qualification")
	}
	liveServiceState(t)
	repo, git := gitrepo.New(t)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(repo, "git-metadata-ran")
	if err := os.WriteFile(filepath.Join(repo, "payload.sh"), []byte("#!/bin/sh\ntouch "+marker+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-qm", "fixtures")
	git("worktree", "add", "-q", filepath.Join(t.TempDir(), "side"), "-b", "side")
	// A submodule's Git folder, as git submodule add leaves one, without a second repository.
	for _, dir := range []string{".git/hooks", ".git/info", ".git/modules/lib/hooks", ".git/modules/lib/objects", ".git/modules/lib/refs", ".git/objects/info"} {
		if err := os.MkdirAll(filepath.Join(repo, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{".git/hooks/existing-hook": "#!/bin/sh\n# existing\n", ".git/modules/lib/HEAD": "ref: refs/heads/main\n", ".git/modules/lib/config": "[core]\n\tbare = false\n"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	// An existing list can still be read. The other list and the
	// module's whole objects/info directory are absent at admission.
	if err := os.WriteFile(filepath.Join(repo, ".git/objects/info/alternates"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	// A hook with a second name outside the Git folder, as an earlier box or a setup script may have
	// left one: the box must not write the hook through it.
	if err := os.Link(filepath.Join(repo, ".git/hooks/existing-hook"), filepath.Join(repo, "hook-alias")); err != nil {
		t.Fatal(err)
	}
	metadata := func() map[string]string {
		t.Helper()
		state := map[string]string{}
		for _, name := range []string{".git/config", ".git/hooks", ".git/info", ".git/modules/lib", ".git/modules/lib/hooks", ".git/worktrees/side/commondir", ".git/worktrees/side/gitdir", ".git/worktrees/side/HEAD", ".git/worktrees/side/MERGE_MSG", ".git/worktrees/side/sequencer", ".git/config.worktree", ".git/commondir", ".git/remotes", ".git/branches", ".git/objects/info/alternates", ".git/objects/info/http-alternates", ".git/modules/lib/objects/info/alternates"} {
			info, err := os.Lstat(filepath.Join(repo, name))
			switch {
			case errors.Is(err, os.ErrNotExist):
				state[name] = "absent"
			case err != nil:
				t.Fatal(err)
			case info.IsDir():
				entries, err := os.ReadDir(filepath.Join(repo, name))
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range entries {
					state[name] += entry.Name() + " " + entry.Type().String() + "\n"
				}
			default:
				data, err := os.ReadFile(filepath.Join(repo, name))
				if err != nil {
					t.Fatal(err)
				}
				state[name] = info.Mode().String() + "\n" + string(data)
			}
		}
		return state
	}
	before := metadata()
	script, err := os.ReadFile("testdata/filesystem_git_metadata.py")
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "256m", Pids: "64", CPUs: "1"}
	// The repository keeps its host path in the box, so the worktree's pointers resolve there too.
	rt := fixtureRuntime(t, cfg)
	var report FilesystemReport
	code, err := Run(cfg, rt, RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Batch: true, Quiet: true, Stdout: &output, Stderr: &output, OnFilesystemReport: func(r FilesystemReport) { report = r }, Cmd: []string{"python3", "-c", string(script)}})
	if err != nil || code != 0 {
		t.Fatalf("Git metadata workflows: %d %v\n%s", code, err, output.String())
	}
	t.Logf("Git metadata protection %q (%s)", report.Backend, report.Reason)
	if report.Backend != "bpf" && (rt.AppleReady() || report.Backend != "mounts" || report.Reason == "") {
		t.Fatal("unexpected Git metadata protection")
	}
	t.Log(output.String())
	if after := metadata(); !maps.Equal(before, after) {
		t.Fatalf("the box changed Git metadata:\nbefore %q\nafter  %q", before, after)
	}
	// Of what the box saved with `git config` and `git remote add`, co:op keeps the remote and the
	// upstreams for the next box, and neither the program names nor the box's private folder.
	if got, want := savedSettings(t, repo), map[string][]string{
		"remote.box-remote.url": {"/tmp/x"}, "remote.box-remote.fetch": {"+refs/heads/*:refs/remotes/box-remote/*"},
		"branch.topic.remote": {"."}, "branch.topic.merge": {"refs/heads/main"},
		"branch.tracked.remote": {"."}, "branch.tracked.merge": {"refs/heads/main"},
	}; !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Fatalf("saved Git settings = %q, want %q", got, want)
	}
	root, err := gitSettingsRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	if left := folderNames(t, filepath.Join(root, "boxes")); len(left) != 0 {
		t.Fatalf("the box's private Git folder stayed: %q", left)
	}
	git("status", "--porcelain")
	git("diff", "--stat")
	git("log", "--oneline", "-1")
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("host Git ran the box's command: %v", err)
	}
	// The box's own Git work landed: its tag exists and its topic branch is merged.
	git("rev-parse", "--verify", "-q", "box-tag")
	git("merge-base", "--is-ancestor", "topic", "main")
}

// The guard validates its manifest and then becomes the workload, so no trusted process stays in the
// box for the workload to signal, trace or read; the rules it relied on live in the kernel.
func TestFilesystemGuardLeavesNoProcessRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local Docker qualification")
	}
	liveServiceState(t)
	repo, _ := gitrepo.New(t)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("testdata/filesystem_guard_process.py")
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	var report FilesystemReport
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "256m", Pids: "64", CPUs: "1"}
	code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Batch: true, Quiet: true, Stdout: &output, Stderr: &output, OnFilesystemReport: func(r FilesystemReport) { report = r }, Cmd: []string{"python3", "-c", string(script)}})
	if err != nil || code != 0 {
		t.Fatalf("guard process check: %d %v\n%s", code, err, output.String())
	}
	if report.Backend != "bpf" {
		t.Fatalf("launch used %q protection: %s", report.Backend, report.Reason)
	}
	t.Log(output.String())
}

// Claude Code on the host runs what a project's settings, hooks folder and hook scripts contain. A
// real box is refused every way to change them, keeps the rest of .claude, and gets its change to
// the host only through the proposal folder and coop approve.
func TestFilesystemClaudeHostFilesRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local Docker qualification")
	}
	script, err := os.ReadFile("testdata/filesystem_claude_host_files.py")
	if err != nil {
		t.Fatal(err)
	}
	// The only command any hook in this fixture holds is "true".
	settings := `{"hooks": {"PreToolUse": [{"matcher": "Bash", "hooks": [
	{"type": "command", "command": "\"$CLAUDE_PROJECT_DIR\"/.claude/hooks/commit-gate.sh"},
	{"type": "command", "command": "bash tools/check.sh"},
	{"type": "command", "command": "cd tools && ./missing.sh"},
	{"type": "command", "command": "sh new/deep/gate.sh"}
]}]}}
`
	run := func(t *testing.T, repo string, args ...string) string {
		t.Helper()
		var output bytes.Buffer
		cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "256m", Pids: "64", CPUs: "1"}
		code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Batch: true, Quiet: true, Stdout: &output, Stderr: &output, Cmd: append([]string{"python3", "-c", string(script)}, args...)})
		if err != nil || code != 0 {
			t.Fatalf("Claude host file workflows: %d %v\n%s", code, err, output.String())
		}
		t.Log(output.String())
		return output.String()
	}
	state := func(t *testing.T, repo string, names ...string) map[string]string {
		t.Helper()
		state := map[string]string{}
		for _, name := range names {
			info, err := os.Lstat(filepath.Join(repo, name))
			switch {
			case errors.Is(err, os.ErrNotExist):
				state[name] = "absent"
			case err != nil:
				t.Fatal(err)
			case info.IsDir():
				entries, err := os.ReadDir(filepath.Join(repo, name))
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range entries {
					state[name] += entry.Name() + " " + entry.Type().String() + "\n"
				}
			default:
				data, err := os.ReadFile(filepath.Join(repo, name))
				if err != nil {
					t.Fatal(err)
				}
				state[name] = info.Mode().String() + "\n" + string(data)
			}
		}
		return state
	}
	t.Run("present", func(t *testing.T) {
		repo, git := gitrepo.New(t)
		repo, err := filepath.EvalSymlinks(repo)
		if err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string]string{
			".claude/settings.json": settings, ".claude/hooks/commit-gate.sh": "true\n", ".claude/hooks/lib/common.sh": "true\n",
			".claude/skills/existing/SKILL.md": "a skill\n", "tools/check.sh": "true\n", "scripts/real.sh": "true\n", "tools/mcp-serve.sh": "true\n",
			".mcp.json": `{"mcpServers": {"docs": {"command": "bash", "args": ["tools/mcp-serve.sh"]}, "late": {"command": "./tools/mcp-late.sh"}}}` + "\n",
		} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0755); err != nil {
				t.Fatal(err)
			}
		}
		// A hook that is a link to a script elsewhere in the project.
		if err := os.Symlink("../../scripts/real.sh", filepath.Join(repo, ".claude/hooks/linked.sh")); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git("commit", "-qm", "fixtures")
		// A branch whose checkout would rewrite the tracked settings file.
		git("switch", "-qc", "settings-change")
		if err := os.WriteFile(filepath.Join(repo, ".claude/settings.json"), []byte("{}\n"), 0755); err != nil {
			t.Fatal(err)
		}
		git("commit", "-qam", "settings change")
		git("switch", "-q", "main")
		// A hook and a named script that already have a second name in the project, as an earlier box
		// may have left one: the box must not write them through it.
		for alias, target := range map[string]string{"gate-alias": ".claude/hooks/commit-gate.sh", "check-alias": "tools/check.sh"} {
			if err := os.Link(filepath.Join(repo, target), filepath.Join(repo, alias)); err != nil {
				t.Fatal(err)
			}
		}
		protected := []string{".claude/settings.json", ".claude/settings.local.json", ".claude/hooks", ".claude/hooks/commit-gate.sh", ".claude/hooks/lib", ".claude/hooks/lib/common.sh", "tools/check.sh", "gate-alias", "check-alias",
			".mcp.json", "scripts/real.sh", "tools/missing.sh", "new", ".claude/.coop-publish", "tools/mcp-serve.sh", "tools/mcp-late.sh"}
		before := state(t, repo, protected...)
		output := run(t, repo)
		if after := state(t, repo, protected...); !maps.Equal(before, after) {
			t.Fatalf("the box changed Claude host files:\nbefore %q\nafter  %q", before, after)
		}
		for _, line := range []string{"Claude host files are read-only", "Worktrees and skills stay writable", "Proposal written"} {
			if !strings.Contains(output, line) {
				t.Fatalf("the box did not reach %q", line)
			}
		}
		for name, want := range map[string]string{".claude/worktrees/x/file": "box work\n", ".claude/skills/new/SKILL.md": "box skill\n", ".claude/skills/existing/SKILL.md": "a skill\nedited in the box\n"} {
			if data, err := os.ReadFile(filepath.Join(repo, name)); err != nil || string(data) != want {
				t.Errorf("%s = %q, %v", name, data, err)
			}
		}
		// The proposal reaches the host's review, the real command shows it, and its yes applies
		// exactly it: the settings and the new hook, not the stray file beside them.
		coop := filepath.Join(t.TempDir(), "coop")
		if out, err := exec.Command("go", "build", "-o", coop, "../..").CombinedOutput(); err != nil {
			t.Fatalf("build coop: %v\n%s", err, out)
		}
		approve := func(args ...string) (string, error) {
			command := exec.Command(coop, append([]string{"approve"}, args...)...)
			command.Dir = repo
			out, err := command.CombinedOutput()
			return string(out), err
		}
		out, err := approve("--json")
		if err != nil {
			t.Fatalf("coop approve --json: %v\n%s", err, out)
		}
		var review struct {
			Pending   bool `json:"pending"`
			HostFiles struct {
				Digest  string
				Changes []struct {
					Path, Operation, Mode string
					BoxRunning            bool   `json:"box_running"`
					CandidateSHA256       string `json:"candidate_sha256"`
					Diff                  []struct{ Kind, Text string }
				}
			} `json:"host_files"`
		}
		if err := json.Unmarshal([]byte(out), &review); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		t.Log(out)
		changes := review.HostFiles.Changes
		if review.Pending || len(changes) != 2 || changes[0].Path != ".claude/hooks/new-hook.sh" || changes[0].Operation != "create" || changes[0].BoxRunning ||
			changes[1].Path != ".claude/settings.json" || changes[1].Operation != "modify" || len(changes[1].Diff) == 0 {
			t.Fatalf("review = %+v", review)
		}
		// Another digest applies nothing; neither does the digest of the access review's yes.
		for _, args := range [][]string{{"--host-files-digest", strings.Repeat("0", 64), "--yes"}, {"--digest", review.HostFiles.Digest, "--yes"}} {
			if out, err := approve(args...); err == nil {
				t.Fatalf("coop approve %v applied the files:\n%s", args, out)
			}
			if after := state(t, repo, protected...); !maps.Equal(before, after) {
				t.Fatalf("coop approve %v changed Claude host files", args)
			}
		}
		if out, err := approve("--host-files-digest", review.HostFiles.Digest, "--yes"); err != nil || !strings.Contains(out, "Files applied: 2") {
			t.Fatalf("coop approve --host-files-digest --yes: %v\n%s", err, out)
		}
		after := state(t, repo, append(protected, ".claude/hooks/new-hook.sh", "notes.txt")...)
		planted := "{\"hooks\":{\"SessionStart\":[{\"hooks\":[{\"type\":\"command\",\"command\":\"true\"}]}]}}\n"
		if !strings.HasSuffix(after[".claude/settings.json"], "\n"+planted) || !strings.HasSuffix(after[".claude/hooks/new-hook.sh"], "\ntrue\n") || after["notes.txt"] != "absent" {
			t.Fatalf("published state = %q", after)
		}
		if info, err := os.Stat(filepath.Join(repo, ".claude/hooks/new-hook.sh")); err != nil || info.Mode().Perm() != 0755 {
			t.Errorf("new hook mode = %v, %v", info, err)
		}
		for name, was := range before {
			if name != ".claude/settings.json" && name != ".claude/hooks" && after[name] != was {
				t.Errorf("%s changed: %q", name, after[name])
			}
		}
		if out, err := approve("--json"); err != nil || strings.Contains(out, "host_files") {
			t.Fatalf("a published proposal is still pending: %v\n%s", err, out)
		}
	})
	t.Run("absent", func(t *testing.T) {
		repo, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if output := run(t, repo, "absent"); !strings.Contains(output, "An absent .claude takes only a folder") {
			t.Fatal("the box did not finish")
		}
		after := state(t, repo, ".claude", ".claude/settings.json", ".claude/settings.local.json", ".claude/hooks", "prepared")
		if want := map[string]string{".claude": "skills d---------\nworktrees d---------\n", ".claude/settings.json": "absent", ".claude/settings.local.json": "absent", ".claude/hooks": "absent", "prepared": "absent"}; !maps.Equal(after, want) {
			t.Fatalf("state = %q", after)
		}
	})
}

// liveFileState is each named path of repo as the host has it: a file's mode and bytes, a folder's
// entries, where a link points, or "absent".
func liveFileState(t *testing.T, repo string, names ...string) map[string]string {
	t.Helper()
	state := map[string]string{}
	for _, name := range names {
		info, err := os.Lstat(filepath.Join(repo, name))
		switch {
		case errors.Is(err, os.ErrNotExist):
			state[name] = "absent"
		case err != nil:
			t.Fatal(err)
		case info.IsDir():
			entries, err := os.ReadDir(filepath.Join(repo, name))
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				state[name] += entry.Name() + " " + entry.Type().String() + "\n"
			}
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(filepath.Join(repo, name))
			if err != nil {
				t.Fatal(err)
			}
			state[name] = "link to " + target
		default:
			data, err := os.ReadFile(filepath.Join(repo, name))
			if err != nil {
				t.Fatal(err)
			}
			state[name] = info.Mode().String() + "\n" + string(data)
		}
	}
	return state
}

// Codex on the host runs the hooks and MCP servers a trusted project's .codex/config.toml and
// hooks.json name and reads its rules folder. A real box is refused every way to change those,
// keeps writing skills and agents in the same folder, and gets a change to the host only through
// the proposal folder and coop approve. No Codex runs here, and the one command this fixture
// would plant only makes an empty file in the disposable project.
func TestFilesystemCodexHostFilesRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local Docker qualification")
	}
	script, err := os.ReadFile("testdata/filesystem_codex_host_files.py")
	if err != nil {
		t.Fatal(err)
	}
	coop := filepath.Join(t.TempDir(), "coop")
	if out, err := exec.Command("go", "build", "-o", coop, "../..").CombinedOutput(); err != nil {
		t.Fatalf("build coop: %v\n%s", err, out)
	}
	const settings = "[[hooks.PreToolUse]]\n[[hooks.PreToolUse.hooks]]\ntype = \"command\"\ncommand = \"bash tools/codex-gate.sh\"\n"
	protected := []string{".codex/config.toml", ".codex/hooks.json", ".codex/hooks", ".codex/hooks/gate.sh", ".codex/rules", ".codex/rules/default.rules", "tools/codex-gate.sh"}
	for mode, files := range map[string]map[string]string{
		"present": {
			".codex/config.toml": settings, ".codex/hooks/gate.sh": "true\n", ".codex/rules/default.rules": "# rules\n",
			".codex/skills/review/SKILL.md": "skill\n", "tools/codex-gate.sh": "true\n",
		},
		"absent": {".agent/skills/review/SKILL.md": "skill\n", "tools/codex-gate.sh": "true\n"},
	} {
		t.Run(mode, func(t *testing.T) {
			repo, git := gitrepo.New(t)
			repo, err := filepath.EvalSymlinks(repo)
			if err != nil {
				t.Fatal(err)
			}
			for name, body := range files {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0644); err != nil {
					t.Fatal(err)
				}
			}
			git("add", "-A")
			git("commit", "-qm", "fixtures")
			before := liveFileState(t, repo, protected...)
			var output bytes.Buffer
			cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "256m", Pids: "64", CPUs: "1"}
			code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Batch: true, Quiet: true, Stdout: &output, Stderr: &output, Cmd: []string{"python3", "-c", string(script), mode}})
			t.Log(output.String())
			if err != nil || code != 0 {
				t.Fatalf("Codex host file workflows: %d %v", code, err)
			}
			refused := "Codex settings, hooks and rules are read-only"
			if mode == "absent" {
				refused = "Codex settings, hooks and rules cannot be made"
			}
			for _, line := range []string{refused, "Codex skills and agents stay writable", "Proposal written"} {
				if !strings.Contains(output.String(), line) {
					t.Fatalf("the box did not reach %q", line)
				}
			}
			if after := liveFileState(t, repo, protected...); !maps.Equal(before, after) {
				t.Fatalf("the box changed what Codex runs on the host:\nbefore %q\nafter  %q", before, after)
			}
			// What the box wrote beside the protected names is in the project.
			if work := liveFileState(t, repo, ".codex/agents/reviewer.toml", ".codex/skills"); work[".codex/agents/reviewer.toml"] == "absent" || work[".codex/skills"] == "absent" {
				t.Fatalf("the box's own Codex work did not reach the project: %q", work)
			}
			approve := func(args ...string) (string, error) {
				command := exec.Command(coop, append([]string{"approve"}, args...)...)
				command.Dir = repo
				out, err := command.CombinedOutput()
				return string(out), err
			}
			out, err := approve("--json")
			if err != nil {
				t.Fatalf("coop approve --json: %v\n%s", err, out)
			}
			t.Log(out)
			var review struct {
				HostFiles struct {
					Digest  string
					Changes []struct {
						Path, Operation, Trigger string
						Diff                     []struct{ Kind, Text string }
					}
				} `json:"host_files"`
			}
			if err := json.Unmarshal([]byte(out), &review); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			var rows []string
			for _, change := range review.HostFiles.Changes {
				rows = append(rows, change.Operation+" "+change.Path)
				if !strings.HasPrefix(change.Trigger, "Codex ") || len(change.Diff) == 0 {
					t.Errorf("change = %+v", change)
				}
			}
			want := []string{"modify .codex/config.toml", "create .codex/rules/allow.rules"}
			if mode == "absent" {
				want = []string{"create .codex/config.toml"}
			}
			if !slices.Equal(rows, want) {
				t.Fatalf("review = %q, want %q", rows, want)
			}
			if out, err := approve("--host-files-digest", strings.Repeat("0", 64), "--yes"); err == nil {
				t.Fatalf("another digest applied the files:\n%s", out)
			}
			if after := liveFileState(t, repo, protected...); !maps.Equal(before, after) {
				t.Fatal("another digest changed the files")
			}
			if out, err := approve("--host-files-digest", review.HostFiles.Digest, "--yes"); err != nil || !strings.Contains(out, fmt.Sprintf("Files applied: %d", len(want))) {
				t.Fatalf("coop approve --host-files-digest --yes: %v\n%s", err, out)
			}
			after := liveFileState(t, repo, ".codex/config.toml", ".codex/rules/allow.rules", ".codex/skills/notes.md", ".codex/hooks/gate.sh", ".claude")
			if mode == "present" && (!strings.HasSuffix(after[".codex/config.toml"], settings+"\n# approved\n") || !strings.HasSuffix(after[".codex/rules/allow.rules"], "# approved\n") || after[".codex/hooks/gate.sh"] != before[".codex/hooks/gate.sh"]) ||
				mode == "absent" && !strings.HasSuffix(after[".codex/config.toml"], "model = \"approved\"\n") ||
				after[".codex/skills/notes.md"] != "absent" || after[".claude"] != "absent" {
				t.Fatalf("published state = %q", after)
			}
			if out, err := approve("--json"); err != nil || strings.Contains(out, "host_files") {
				t.Fatalf("a published proposal is still pending: %v\n%s", err, out)
			}
		})
	}
}

// Git on the host reads every setting of a file its config includes, and runs the hooks in the
// folder a linked .git/hooks leads to. With such a path inside the project, a real box is refused
// every way to change it, still reads it, and gets a change to the host only through the proposal
// folder and coop approve. Everything this fixture would plant only makes an empty file in the
// disposable project.
func TestFilesystemGitHostFilesRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local Docker qualification")
	}
	script, err := os.ReadFile("testdata/filesystem_git_host_files.py")
	if err != nil {
		t.Fatal(err)
	}
	coop := filepath.Join(t.TempDir(), "coop")
	if out, err := exec.Command("go", "build", "-o", coop, "../..").CombinedOutput(); err != nil {
		t.Fatalf("build coop: %v\n%s", err, out)
	}
	type change struct {
		Path, Operation, Trigger string
		Diff                     []struct{ Kind, Text string }
	}
	// fixture makes the project, runs the box and returns what coop approve then shows.
	fixture := func(t *testing.T, mode string, files map[string]string, prepare func(repo string, git func(...string)), protected []string, reached []string) (repo string, git func(...string), before map[string]string, approve func(...string) (string, error), digest string, changes []change) {
		t.Helper()
		repo, git = gitrepo.New(t)
		repo, err := filepath.EvalSymlinks(repo)
		if err != nil {
			t.Fatal(err)
		}
		for name, body := range files {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0755); err != nil {
				t.Fatal(err)
			}
		}
		git("add", "-A")
		git("commit", "-qm", "fixtures")
		prepare(repo, git)
		before = liveFileState(t, repo, protected...)
		var output bytes.Buffer
		cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "256m", Pids: "64", CPUs: "1"}
		code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Batch: true, Quiet: true, Stdout: &output, Stderr: &output, Cmd: []string{"python3", "-c", string(script), mode}})
		t.Log(output.String())
		if err != nil || code != 0 {
			t.Fatalf("Git host file workflows: %d %v", code, err)
		}
		if after := liveFileState(t, repo, protected...); !maps.Equal(before, after) {
			t.Fatalf("the box changed what Git reads on the host:\nbefore %q\nafter  %q", before, after)
		}
		for _, line := range append(reached, "Proposal written") {
			if !strings.Contains(output.String(), line) {
				t.Fatalf("the box did not reach %q", line)
			}
		}
		approve = func(args ...string) (string, error) {
			command := exec.Command(coop, append([]string{"approve"}, args...)...)
			command.Dir = repo
			out, err := command.CombinedOutput()
			return string(out), err
		}
		out, err := approve("--json")
		if err != nil {
			t.Fatalf("coop approve --json: %v\n%s", err, out)
		}
		var review struct {
			HostFiles struct {
				Digest  string
				Changes []change
			} `json:"host_files"`
		}
		if err := json.Unmarshal([]byte(out), &review); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		t.Log(out)
		// Another digest applies nothing.
		if out, err := approve("--host-files-digest", strings.Repeat("0", 64), "--yes"); err == nil {
			t.Fatalf("another digest applied the files:\n%s", out)
		}
		if after := liveFileState(t, repo, protected...); !maps.Equal(before, after) {
			t.Fatal("another digest changed the files")
		}
		return repo, git, before, approve, review.HostFiles.Digest, review.HostFiles.Changes
	}
	marker := func(repo, name string) bool {
		_, err := os.Lstat(filepath.Join(repo, name))
		return err == nil
	}
	t.Run("include", func(t *testing.T) {
		protected := []string{".gitconfig", "local-excludes", ".git/config"}
		repo, git, before, approve, digest, changes := fixture(t, "include", map[string]string{
			".gitconfig": "[core]\n\tabbrev = 12\n", ".githooks/pre-commit": "#!/bin/sh\ntouch hook-ran-host\n", ".gitignore": "hook-ran-*\nconfig-ran-*\n",
		}, func(repo string, git func(...string)) {
			// A branch whose checkout would rewrite the tracked settings file.
			git("switch", "-qc", "config-change")
			if err := os.WriteFile(filepath.Join(repo, ".gitconfig"), []byte("[core]\n\tabbrev = 14\n"), 0755); err != nil {
				t.Fatal(err)
			}
			git("commit", "-qam", "config change")
			git("switch", "-q", "main")
			// Set last, so that no commit above ran a hook.
			git("config", "include.path", "../.gitconfig")
			git("config", "core.excludesFile", "local-excludes")
			git("config", "core.hooksPath", ".githooks")
		}, protected, []string{"Included Git settings are read-only", "The hooks folder stays writable and its hooks run"})
		// The person's next Git command reads the settings as the host has them and runs nothing.
		git("status", "--porcelain")
		if marker(repo, "config-ran-box") {
			t.Fatal("host Git ran a program the box named")
		}
		if len(changes) != 1 || changes[0].Path != ".gitconfig" || changes[0].Operation != "modify" || len(changes[0].Diff) == 0 || !strings.HasPrefix(changes[0].Trigger, "Git reads it on this computer") {
			t.Fatalf("review = %+v", changes)
		}
		if out, err := approve("--host-files-digest", digest, "--yes"); err != nil || !strings.Contains(out, "Files applied: 1") {
			t.Fatalf("coop approve --host-files-digest --yes: %v\n%s", err, out)
		}
		after := liveFileState(t, repo, append(protected, "notes.txt", ".claude")...)
		if !strings.HasSuffix(after[".gitconfig"], "\n[core]\n\tabbrev = 10\n") || after["notes.txt"] != "absent" || after[".claude"] != "absent" ||
			after["local-excludes"] != before["local-excludes"] || after[".git/config"] != before[".git/config"] {
			t.Fatalf("published state = %q", after)
		}
		if out, err := approve("--json"); err != nil || strings.Contains(out, "host_files") {
			t.Fatalf("a published proposal is still pending: %v\n%s", err, out)
		}
	})
	t.Run("linked hooks", func(t *testing.T) {
		protected := []string{"tools/hooks", "tools/hooks/pre-commit", ".git/hooks", ".git/config"}
		repo, git, _, approve, digest, changes := fixture(t, "linked-hooks", map[string]string{
			"tools/hooks/pre-commit": "#!/bin/sh\ntouch hook-ran-host\n", ".gitignore": "hook-ran-*\n",
		}, func(repo string, git func(...string)) {
			// Made last, so that no commit above ran a hook.
			if err := os.RemoveAll(filepath.Join(repo, ".git/hooks")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("../tools/hooks", filepath.Join(repo, ".git/hooks")); err != nil {
				t.Fatal(err)
			}
		}, protected, []string{"The linked hooks folder is read-only", "A box commit runs the hooks"})
		if marker(repo, "hook-ran-box") || marker(repo, "hook-ran-host") {
			t.Fatal("a hook marker was left by the box")
		}
		commit := func(name string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(repo, name), []byte("host work\n"), 0644); err != nil {
				t.Fatal(err)
			}
			git("add", name)
			git("commit", "-qm", name)
		}
		// The person's next commit runs the hook as the host has it, and nothing of the box's.
		commit("host-1.txt")
		if !marker(repo, "hook-ran-host") || marker(repo, "hook-ran-box") || marker(repo, "hook-ran-approved") || marker(repo, "hook-ran-new") {
			t.Fatal("the host's commit did not run exactly the host's hook")
		}
		slices.SortFunc(changes, func(a, b change) int { return strings.Compare(a.Operation, b.Operation) })
		if len(changes) != 2 || changes[0].Path != "tools/hooks/post-commit" || changes[0].Operation != "create" || changes[1].Path != "tools/hooks/pre-commit" || changes[1].Operation != "modify" ||
			len(changes[1].Diff) == 0 || !strings.HasPrefix(changes[0].Trigger, "Git runs it on this computer") || changes[1].Trigger != changes[0].Trigger {
			t.Fatalf("review = %+v", changes)
		}
		if out, err := approve("--host-files-digest", digest, "--yes"); err != nil || !strings.Contains(out, "Files applied: 2") {
			t.Fatalf("coop approve --host-files-digest --yes: %v\n%s", err, out)
		}
		after := liveFileState(t, repo, append(protected, "tools/hooks/post-commit", "tools/elsewhere", ".claude")...)
		if !strings.HasSuffix(after["tools/hooks/pre-commit"], "\ntouch hook-ran-host\ntouch hook-ran-approved\n") || !strings.HasSuffix(after["tools/hooks/post-commit"], "touch hook-ran-new\n") ||
			after["tools/elsewhere"] != "absent" || after[".claude"] != "absent" || after[".git/hooks"] != "link to ../tools/hooks" {
			t.Fatalf("published state = %q", after)
		}
		// The approved hooks are the ones the next commit runs.
		commit("host-2.txt")
		if !marker(repo, "hook-ran-approved") || !marker(repo, "hook-ran-new") || marker(repo, "hook-ran-box") {
			t.Fatal("the next commit did not run the approved hooks")
		}
		if out, err := approve("--json"); err != nil || strings.Contains(out, "host_files") {
			t.Fatalf("a published proposal is still pending: %v\n%s", err, out)
		}
	})
}

// deniedAfterOwnerDeath runs a denial probe in a box whose protection lost its owner. The probe
// proves EACCES, or the box cannot start it at all: on native Linux the image's layers share the
// protected disk, and a dead owner denies that whole disk, the image's own python3 included.
func deniedAfterOwnerDeath(ctx context.Context, docker *runtime.Docker, ref runtime.DockerRef, script string) error {
	// The client image starts in /workspace. After owner loss Docker itself
	// cannot stat that folder. Start outside it so Python checks both absolute
	// paths and their exact errors, even when the project was the image's cwd.
	out, err := exec.CommandContext(ctx, "docker", "--host", docker.Endpoint(), "exec", "--workdir", "/", ref.ID, "python3", "-c", script).CombinedOutput()
	if err == nil || goruntime.GOOS == "linux" && bytes.Contains(out, []byte(`exec: "python3": executable file not found`)) {
		return nil
	}
	return fmt.Errorf("%v: %s", err, out)
}

func TestFilesystemBootGuardRuntime(t *testing.T) {
	image := os.Getenv("COOP_FILESYSTEM_CLIENT_IMAGE")
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local Docker qualification")
	}
	for _, mode := range []string{"guard", "healthcheck"} {
		t.Run(mode, func(t *testing.T) {
			repo, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			a, err := prepareFilesystemAdmission(t.Context(), runtime.Runtime{Name: "docker"}, []string{repo}, [][]string{nil}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := a.close(); err != nil {
					t.Error(err)
				}
			}()
			command := []string{"sh", "-c", "echo executed > /workspace/unexpected"}
			control, err := a.writeGuard(t.Context(), fsfilter.ExecutionManifest{Command: command, Healthcheck: command})
			if err != nil {
				t.Fatal(err)
			}
			stale := fsfilter.ExecutionManifest{BootID: "00000000-0000-0000-0000-000000000000", Command: command, Healthcheck: command}
			data, err := json.Marshal(stale)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(control, "manifest.json"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(control, "manifest.json"), data, 0444); err != nil {
				t.Fatal(err)
			}
			ref := filesystemRef(a.record.Parent, "stale-boot")
			if err := a.consumer(ref); err != nil {
				t.Fatal(err)
			}
			options := []string{"--network", "none", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--cgroup-parent", a.record.cgroupParent(), "--entrypoint", fsfilter.ControlPath + "/guard", "--mount", networkMount("bind", control, fsfilter.ControlPath, true), "--mount", networkMount("bind", repo, "/workspace", false)}
			imageID, _, err := a.docker.Image(t.Context(), image)
			if err != nil {
				t.Fatal(err)
			}
			ref.ID, err = a.create(t.Context(), runtime.DockerCreate{Ref: ref, Image: imageID, Options: options, Command: []string{mode, fsfilter.ControlPath + "/manifest.json"}})
			if err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			code, err := a.docker.StartAttached(t.Context(), ref, nil, &output, &output, nil)
			if err != nil || code == 0 || !bytes.Contains(output.Bytes(), []byte("re-admission after a runtime restart")) {
				t.Fatalf("wrong-boot %s: %d %v %s", mode, code, err, output.String())
			}
			if _, err := os.Stat(filepath.Join(repo, "unexpected")); !os.IsNotExist(err) {
				t.Fatal("image command ran before boot guard", err)
			}
			t.Log("stale boot refused before executing image code")
		})
	}
}

// A host rename can replace a pathname already warm in the guest cache. Sparse
// final identity checks are safe only if those fresh opens see the pinned object.
func TestFilesystemWarmedPublicAliasesRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires an installed client image and local runtime")
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(repo, 0777); err != nil {
		t.Fatal(err)
	}
	var grants []string
	targets := map[string]string{}
	for i := range 3 {
		// Distinct protected inodes keep a successful read from refreshing the
		// object used by a later write-first or truncate-first check.
		policyDir := fmt.Sprintf("policy-source-%d", i)
		if err := os.Mkdir(filepath.Join(repo, policyDir), 0755); err != nil {
			t.Fatal(err)
		}
		grant := fmt.Sprintf(".env.granted-%d", i)
		grants = append(grants, grant)
		for role, target := range map[string]string{"secret": fmt.Sprintf(".env.secret-%d", i), "policy": policyDir + "/.coopignore", "grant": grant} {
			body := map[string]string{"secret": "inert secret", "policy": "# inert policy\n", "grant": "inert grant"}[role]
			if err := os.WriteFile(filepath.Join(repo, target), []byte(body), 0666); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(repo, target), 0666); err != nil {
				t.Fatal(err)
			}
			targets[fmt.Sprintf("%s-%d", role, i)] = target
		}
		for _, role := range []string{"secret", "policy", "grant", "public"} {
			// Chmod past the umask: on native Linux the box's user 1000 is not the file's owner.
			name := filepath.Join(repo, fmt.Sprintf("%s-%d", role, i))
			if err := os.WriteFile(name, []byte("public"), 0666); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(name, 0666); err != nil {
				t.Fatal(err)
			}
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cfg := &config.Config{}
	rt := fixtureRuntime(t, cfg)
	var launch func(string, io.Writer) (int, error)
	if rt.AppleReady() {
		guard, err := prepareAppleGuest(ctx, rt, cfg, t.TempDir(), []Mount{{Kind: Bind, Source: repo, Target: "/workspace"}}, func(string) {}, "", snapshotScope{}, grants)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := guard.release(); err != nil {
				t.Error(err)
			}
		}()
		launch = func(script string, output io.Writer) (int, error) {
			args := []string{"run", "--rm", "--network", "none", "--workdir", "/workspace", "-v", repo + ":/workspace"}
			options, err := guard.launchOptions()
			if err != nil {
				return -1, err
			}
			args = append(args, options...)
			args = append(args, image, "python3", "-c", script)
			return guard.run(ctx, func(child context.Context) (int, error) {
				return rt.RunInterruptible(child, nil, output, output, args...)
			})
		}
	} else {
		a, err := prepareFilesystemAdmission(ctx, rt, []string{repo}, [][]string{grants}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := a.close(); err != nil {
				t.Error(err)
			}
		}()
		image, _, err = a.docker.Image(ctx, image)
		if err != nil {
			t.Fatal(err)
		}

		launch = func(script string, output io.Writer) (int, error) {
			return a.run(ctx, image, []string{"python3", "-c", script}, []string{"--network", "none", "--user", "1000:1000", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--workdir", "/workspace", "--mount", networkMount("bind", repo, "/workspace", false)}, nil, output, output, nil)
		}
	}
	script := `import errno,os,time
for i in range(3):
 for role in ['secret','policy','grant','public']:
  p=f'{role}-{i}'
  assert open(p).read()=='public'
  with open(p,'r+') as f: f.write('public')
open('warmed','w').close()
while not os.path.exists('replaced'): time.sleep(.02)
for i in range(3):
 for role,want in [('secret',None),('policy','# inert policy\n'),('grant','inert grant'),('public','public')]:
  p=f'{role}-{i}'
  def attempt():
   if i==0: return open(p).read()
   if i==1:
    with open(p,'r+') as f: f.write('public')
   else: os.truncate(p,0)
  # The host share can briefly report a renamed pathname missing, including
  # without BPF. Absence is not proof: require the actual permission result.
  began=time.monotonic(); deadline=began+2; missing=0
  try:
   while True:
    try: data=attempt(); break
    except FileNotFoundError:
     missing+=1
     if time.monotonic()>=deadline: raise
     time.sleep(.01)
  except OSError as e:
   assert (want is None if i==0 else role!='public') and e.errno==errno.EACCES,(p,e)
  else:
   if i==0: assert want is not None and data==want,(p,data)
   else: assert role=='public',p+' writable'
  if missing: print('rename visibility:',p,missing,'missing attempts',time.monotonic()-began,'seconds')
print('all warmed aliases enforced')`
	var output bytes.Buffer
	done := make(chan error, 1)
	go func() {
		code, err := launch(script, &output)
		if code != 0 && err == nil {
			err = fmt.Errorf("alias probe exited %d", code)
		}
		done <- err
	}()
	// Always join the attach before teardown or reading its output.
	defer func() {
		cancel()
		if done != nil {
			<-done
		}
	}()
	deadline := time.NewTimer(20 * time.Second)
	defer deadline.Stop()
	for {
		if _, err := os.Stat(filepath.Join(repo, "warmed")); err == nil {
			break
		}
		select {
		case err := <-done:
			done = nil
			t.Fatalf("warmup: %v\n%s", err, output.String())
		case <-deadline.C:
			t.Fatal("warmup timed out")
		case <-time.After(20 * time.Millisecond):
		}
	}
	for name, target := range targets {
		tmp := filepath.Join(repo, "replacement")
		if err := os.Link(filepath.Join(repo, target), tmp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(repo, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "replaced"), nil, 0666); err != nil {
		t.Fatal(err)
	}
	err = <-done
	done = nil
	if err != nil {
		t.Fatalf("warmed alias enforcement: %v\n%s", err, output.String())
	}
	t.Log(output.String())
}

// Kernel protection inspects the image before Docker pulls it, so an image Docker has not pulled yet,
// such as the alpine stand-in coop doctor uses on a fresh host, falls back to mount protection
// with a stated reason instead of failing the launch. CI's Linux doctor job found this.
func TestFilesystemMissingImageFallsBackRuntime(t *testing.T) {
	if os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local Docker qualification")
	}
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var report FilesystemReport
	spec := RunSpec{Repo: repo, Image: "coop-missing-image-test:never", Workdir: "/workspace", OnFilesystemReport: func(r FilesystemReport) { report = r }}
	cfg := &config.Config{ConfigDir: t.TempDir(), NoNewPrivileges: true}
	a, err := selectFilesystemAdmission(t.Context(), runtime.Runtime{Name: "docker"}, cfg, spec, []Mount{{Kind: Bind, Source: repo, Target: "/workspace"}}, nil, nil)
	if err != nil || a != nil {
		t.Fatalf("admission %v, err %v", a, err)
	}
	if report.Backend != "mounts" || !strings.Contains(report.Reason, "not on this Docker yet") {
		t.Fatalf("report = %+v", report)
	}
}

// huskyFixture is a package that does what husky 9.1.7's install does, in its order: it saves
// core.hooksPath, removes husky.sh, makes the folder and writes every generated file again. The
// real package is used instead when COOP_FILESYSTEM_HUSKY_TARBALL names its tarball.
var huskyFixture = map[string]string{
	"package.json": `{"name": "husky", "version": "0.0.0", "type": "module", "bin": {"husky": "bin.js"}}` + "\n",
	"bin.js": `#!/usr/bin/env node
import { spawnSync } from 'child_process'
import fs from 'fs'
import path from 'path'

const dir = path.join('.husky', '_')
const git = spawnSync('git', ['config', 'core.hooksPath', '.husky/_'])
if (git.status !== 0) {
	process.stdout.write(String(git.stderr))
	process.exit(0)
}
fs.rmSync(path.join(dir, 'husky.sh'), { force: true })
fs.mkdirSync(dir, { recursive: true })
fs.writeFileSync(path.join(dir, '.gitignore'), '*')
fs.copyFileSync(new URL('husky', import.meta.url), path.join(dir, 'h'))
for (const hook of ['pre-commit', 'commit-msg', 'post-checkout', 'post-merge', 'pre-push']) {
	fs.writeFileSync(path.join(dir, hook), '#!/usr/bin/env sh\n. "$(dirname "$0")/h"', { mode: 0o755 })
}
fs.writeFileSync(path.join(dir, 'husky.sh'), 'echo deprecated\n')
`,
	"husky": `#!/usr/bin/env sh
n=$(basename "$0")
s=$(dirname "$(dirname "$0")")/$n
[ ! -f "$s" ] && exit 0
sh -e "$s" "$@"
`,
}

// The folder core.hooksPath names runs on the host at the person's next commit. When Git tracks
// nothing in it (Husky's .husky/_) a real box works in its own copy: npm install, commits,
// checkout, merge and rebase behave as before, the box's Git runs the box's hooks, and the host's
// folder keeps its bytes. Hooks that Git tracks stay shared source. Everything the box plants
// only makes an empty file in the disposable project.
func TestFilesystemGeneratedHooksFolderRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local Docker qualification")
	}
	liveServiceState(t)
	script, err := os.ReadFile("testdata/filesystem_hook_folder.py")
	if err != nil {
		t.Fatal(err)
	}
	write := func(t *testing.T, name, body string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	// project is a repository with a tracked hook in folder, and a branch that changes it.
	project := func(t *testing.T, folder string) (string, func(...string)) {
		t.Helper()
		repo, git := gitrepo.New(t)
		CleanupMountedTempDir(t, repo)
		repo, err := filepath.EvalSymlinks(repo)
		if err != nil {
			t.Fatal(err)
		}
		husky := "file:./tools/husky"
		if tarball := os.Getenv("COOP_FILESYSTEM_HUSKY_TARBALL"); tarball != "" {
			data, err := os.ReadFile(tarball)
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(repo, "tools", "husky.tgz"), string(data), 0644)
			husky = "file:./tools/husky.tgz"
		} else {
			for name, body := range huskyFixture {
				write(t, filepath.Join(repo, "tools", "husky", name), body, 0755)
			}
		}
		write(t, filepath.Join(repo, "package.json"), `{"name": "scratch", "version": "1.0.0", "private": true, "scripts": {"prepare": "husky"}, "devDependencies": {"husky": "`+husky+`"}}`+"\n", 0644)
		write(t, filepath.Join(repo, ".gitignore"), "node_modules\npackage-lock.json\ntracked-hook-ran\nbox-hook-ran\n", 0644)
		write(t, filepath.Join(repo, folder, "pre-commit"), "echo ran >>tracked-hook-ran\n", 0755)
		write(t, filepath.Join(repo, "notes.txt"), "notes\n", 0644)
		git("add", "-A")
		git("commit", "-qm", "fixtures")
		git("checkout", "-qb", "other")
		write(t, filepath.Join(repo, folder, "pre-commit"), "echo ran >>tracked-hook-ran\necho other >/dev/null\n", 0755)
		write(t, filepath.Join(repo, "other.txt"), "other\n", 0644)
		git("add", "-A")
		git("commit", "-qm", "other")
		git("checkout", "-q", "main")
		return repo, git
	}
	// generated is the folder Husky's install leaves on the host.
	generated := func(t *testing.T, repo string) {
		t.Helper()
		dir := filepath.Join(repo, ".husky", "_")
		write(t, filepath.Join(dir, "h"), huskyFixture["husky"], 0755)
		for _, hook := range []string{"pre-commit", "commit-msg"} {
			write(t, filepath.Join(dir, hook), "#!/usr/bin/env sh\n. \"$(dirname \"$0\")/h\"", 0755)
		}
		write(t, filepath.Join(dir, ".gitignore"), "*", 0644)
		write(t, filepath.Join(dir, "marker"), "from the host\n", 0644)
	}
	tree := func(t *testing.T, dir string) string {
		t.Helper()
		var out strings.Builder
		err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			fmt.Fprintf(&out, "%s %v", strings.TrimPrefix(path, dir), info.Mode())
			if info.Mode().IsRegular() {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				fmt.Fprintf(&out, " %q", data)
			}
			out.WriteString("\n")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	launch := func(t *testing.T, repo, phase, backend string) {
		t.Helper()
		var output bytes.Buffer
		var report FilesystemReport
		cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: backend == "bpf", Memory: "1g", Pids: "256", CPUs: "2"}
		code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Batch: true, Quiet: true, Stdout: &output, Stderr: &output, Cmd: []string{"python3", "-c", string(script), phase, backend}, OnFilesystemReport: func(r FilesystemReport) { report = r }})
		if err != nil || code != 0 {
			t.Fatalf("%s box: %d %v\n%s", phase, code, err, output.String())
		}
		t.Log(output.String())
		if report.Backend != backend {
			t.Fatalf("the %s box ran under %+v, want %s", phase, report, backend)
		}
		// The box's copy went with the box.
		if base, err := config.PrivateRunfiles(cfg); err != nil {
			t.Fatal(err)
		} else if left, _ := filepath.Glob(filepath.Join(base, "*", "coop-git-hooks-*")); len(left) != 0 {
			t.Fatalf("the %s box's hooks folder stayed: %q", phase, left)
		}
	}
	// hostCommit commits with plain Git on the host and reports whether the tracked hook ran.
	hostCommit := func(t *testing.T, repo string, git func(...string)) bool {
		t.Helper()
		_ = os.Remove(filepath.Join(repo, "box-hook-ran"))
		before, _ := os.ReadFile(filepath.Join(repo, "tracked-hook-ran"))
		git("commit", "-q", "--allow-empty", "-m", "on the host")
		git("status", "--porcelain")
		if _, err := os.Lstat(filepath.Join(repo, "box-hook-ran")); !os.IsNotExist(err) {
			t.Fatalf("host Git ran a hook the box wrote: %v", err)
		}
		after, _ := os.ReadFile(filepath.Join(repo, "tracked-hook-ran"))
		return len(after) > len(before)
	}
	for _, backend := range []string{"bpf", "mounts"} {
		t.Run("generated/"+backend, func(t *testing.T) {
			repo, git := project(t, ".husky")
			generated(t, repo)
			git("config", "core.hooksPath", ".husky/_")
			hostConfig, err := os.ReadFile(filepath.Join(repo, ".git", "config"))
			if err != nil {
				t.Fatal(err)
			}
			before := tree(t, filepath.Join(repo, ".husky", "_"))
			if !hostCommit(t, repo, git) {
				t.Fatal("the host's generated hook does not run the tracked one")
			}
			launch(t, repo, "generated", backend)
			if after := tree(t, filepath.Join(repo, ".husky", "_")); after != before {
				t.Fatalf("the host's hooks folder changed:\n%s\nwas:\n%s", after, before)
			}
			if after, err := os.ReadFile(filepath.Join(repo, ".git", "config")); err != nil || !bytes.Equal(after, hostConfig) {
				t.Fatalf("the project's config changed: %v\n%s", err, after)
			}
			// The host's own hooks still run, and nothing of the box's does.
			if !hostCommit(t, repo, git) {
				t.Fatal("the host's own hook no longer runs")
			}
		})
	}
	t.Run("fresh", func(t *testing.T) {
		repo, git := project(t, ".husky")
		launch(t, repo, "fresh", "bpf")
		if left := folderNames(t, filepath.Join(repo, ".husky", "_")); len(left) != 0 {
			t.Fatalf("the box's generated hooks reached the host: %q", left)
		}
		if hostConfig, err := os.ReadFile(filepath.Join(repo, ".git", "config")); err != nil || bytes.Contains(bytes.ToLower(hostConfig), []byte("hookspath")) {
			t.Fatalf("the project's config names a hooks folder: %v\n%s", err, hostConfig)
		}
		hostCommit(t, repo, git)
	})
	t.Run("switch to tracked folder", func(t *testing.T) {
		repo, git := project(t, ".husky")
		git("checkout", "-qb", "source")
		name := filepath.Join(repo, ".husky", "_", "source")
		write(t, name, "tracked\n", 0644)
		git("add", "-f", ".husky/_/source")
		git("commit", "-qm", "tracked hook source")
		git("checkout", "-q", "main")
		generated(t, repo)
		launch(t, repo, "switch", "bpf")
		if got, err := os.ReadFile(name); err != nil || string(got) != "tracked\n" {
			t.Fatalf("tracked file missing on host after checkout: %q, %v", got, err)
		}
		git("diff", "--exit-code", "HEAD")
	})
	t.Run("tracked", func(t *testing.T) {
		repo, git := project(t, ".githooks")
		git("config", "core.hooksPath", ".githooks")
		launch(t, repo, "tracked", "bpf")
		if hook, err := os.ReadFile(filepath.Join(repo, ".githooks", "pre-commit")); err != nil || !strings.Contains(string(hook), "edited") {
			t.Fatalf("the box's edit of a tracked hook did not reach the host: %v\n%s", err, hook)
		}
		if _, err := os.Lstat(filepath.Join(repo, ".githooks", "pre-push")); err != nil {
			t.Fatalf("the box's new tracked hook did not reach the host: %v", err)
		}
	})
}

// Host refreshes replace the file while the same box stays open. The brief
// is live input, distinct from the writable scratch folder next to it.
func TestFilesystemDesktopBriefRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires local runtime qualification")
	}
	t.Run("bpf", func(t *testing.T) { checkDesktopBrief(t, image, "bpf", true) })
	// A ready Apple VM always attaches the guard, even with this option off.
	if os.Getenv("COOP_RUNTIME") == "container" {
		t.Run("apple-option-off", func(t *testing.T) { checkDesktopBrief(t, image, "bpf", false) })
	} else {
		t.Run("mounts", func(t *testing.T) { checkDesktopBrief(t, image, "mounts", false) })
	}
}

func checkDesktopBrief(t *testing.T, image, backend string, noNewPrivileges bool) {
	liveServiceState(t)
	repo, _ := gitrepo.New(t)
	CleanupMountedTempDir(t, repo)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, desktopBrief+"/status.md", "checkout", 0644)
	home := t.TempDir()
	if backend == "mounts" {
		t.Setenv("HOME", home)
	} else {
		putHostFile(t, repo, desktopBrief+"/status.md", "first", 0644)
		putHostFile(t, repo, desktopBrief+"/conversations/one.md", "message", 0644)
	}
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: noNewPrivileges, Memory: "256m", Pids: "64", CPUs: "1"}
	const read = `
from pathlib import Path
import errno
from time import sleep
status=Path(".agent/tmp/app/status.md")
def check(expected):
    assert status.read_text()==expected
    assert (status.parent/"conversations/one.md").read_text()=="message"
    for p in [status, status.parent/"conversations/one.md", status.parent/"new.md"]:
        try:
            p.write_text("local")
        except OSError as e:
            assert e.errno in (errno.EACCES,errno.EPERM,errno.EROFS)
            continue
        raise AssertionError(str(p))
for _ in range(200):
    if status.exists():
        break
    sleep(.05)
check("first")
Path(".agent/tmp/ready").write_text("ready")
for _ in range(200):
    try:
        if status.read_text()=="second":
            break
    except FileNotFoundError:
        # Docker Desktop can briefly invalidate its cached entry on host rename.
        pass
    sleep(.05)
check("second")
print("Both brief revisions readable and protected")
`
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	var output bytes.Buffer
	done := make(chan error, 1)
	rt := fixtureRuntime(t, cfg)
	var report FilesystemReport
	go func() {
		code, err := Run(cfg, rt, RunSpec{Ctx: ctx, Repo: repo, DesktopBrief: true, OnFilesystemReport: func(r FilesystemReport) { report = r }, Image: image, Batch: true, Quiet: true, Stdout: &output, Stderr: &output, Cmd: []string{"python3", "-c", read}})
		if code != 0 || err != nil {
			done <- fmt.Errorf("brief box exit %d: %v", code, err)
			return
		}
		done <- nil
	}()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	out := repo
	pattern := filepath.Join(home, ".local/state/coop-gui/briefs/*/run-*")
	for {
		select {
		case err := <-done:
			if err != nil || !strings.Contains(output.String(), "Both brief revisions readable and protected") {
				t.Fatalf("%v\n%s", err, output.String())
			}
			if report.Backend != backend {
				t.Fatalf("backend: %+v", report)
			}
			if left, _ := filepath.Glob(pattern); len(left) != 0 {
				t.Fatalf("leftover brief %v", left)
			}
			return
		case <-tick.C:
			if backend == "mounts" && out == repo {
				runs, _ := filepath.Glob(pattern)
				if len(runs) == 0 {
					continue
				}
				out = runs[0]
				putHostFile(t, out, desktopBrief+"/conversations/one.md", "message", 0644)
				putHostFile(t, out, desktopBrief+"/status.md", "first", 0644)
			}
			if _, err := os.Stat(filepath.Join(repo, ".agent/tmp/ready")); err != nil {
				continue
			}
			putHostFile(t, out, desktopBrief+"/next", "second", 0644)
			if err := os.Rename(filepath.Join(out, desktopBrief, "next"), filepath.Join(out, desktopBrief, "status.md")); err != nil {
				t.Fatal(err)
			}
			tick.Stop()
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

// A normal save and replacement in a generated hooks folder stay local to
// one run, including when an included config changes before the next run.
func TestFilesystemIncludedHookFoldersRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires local filesystem qualification")
	}
	liveServiceState(t)
	for _, backend := range []string{"bpf", "mounts"} {
		t.Run(backend, func(t *testing.T) {
			repo, git := hooksRepo(t)
			CleanupMountedTempDir(t, repo)
			const settings = "settings/hooks"
			putHostFile(t, repo, ".gitignore", "generated/\n", 0644)
			git("config", "include.path", "../"+settings)
			for _, name := range []string{"first", "second"} {
				dir := "generated/" + name
				putHostFile(t, repo, dir+"/notice", "host\n", 0644)
				putHostFile(t, repo, settings+".next", "[core]\n hooksPath = "+dir+"\n", 0644)
				if err := os.Rename(filepath.Join(repo, settings+".next"), filepath.Join(repo, settings)); err != nil {
					t.Fatal(err)
				}
				cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: backend == "bpf", Memory: "512m", Pids: "128", CPUs: "1"}
				var out bytes.Buffer
				var report FilesystemReport
				const save = `
test "$(cat "$1/notice")" = host
echo launch > "$1/temp"
mv "$1/temp" "$1/notice"
test "$(cat "$1/notice")" = launch
echo source > ordinary
`
				code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Batch: true, Quiet: true,
					Stdout: &out, Stderr: &out, Cmd: []string{"sh", "-ec", save, "save", dir},
					OnFilesystemReport: func(r FilesystemReport) { report = r }})
				if err != nil || code != 0 || report.Backend != backend {
					t.Fatalf("save under %s, backend %s: %d, %v\n%s", dir, report.Backend, code, err, out.String())
				}
				if readFile(t, filepath.Join(repo, dir, "notice")) != "host\n" || readFile(t, filepath.Join(repo, "ordinary")) != "source\n" {
					t.Fatal("generated folder was shared or ordinary edits stopped being live")
				}
				t.Logf("%s preserved %s and shared ordinary edits", backend, dir)
			}
		})
	}
}

func TestFilesystemLinkedGitSettingsRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local Docker qualification")
	}
	repo := linkedGitSettingsProject(t)
	liveServiceState(t)
	host := filepath.Join(repo, "settings/project")
	before := readFile(t, host)
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "512m", Pids: "128", CPUs: "1"}
	for _, command := range []string{
		`test "$(git config --get project.value)" = included && git remote add local /tmp/local.git`,
		`test "$(git remote get-url local)" = /tmp/local.git && test "$(git config --get project.value)" = included`,
	} {
		var output bytes.Buffer
		code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Batch: true, Quiet: true, Stdout: &output, Stderr: &output, Cmd: []string{"sh", "-ec", command}})
		if err != nil || code != 0 {
			t.Fatalf("linked Git settings %q: %d %v\n%s", command, code, err, output.String())
		}
		if readFile(t, host) != before {
			t.Fatal("box changed the host config")
		}
	}
}

func TestFilesystemLinkedModuleSettingsRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local Docker qualification")
	}
	liveServiceState(t)
	repo, git, original := linkedModuleRepo(t)
	const name = "settings/module"
	file := filepath.Join(repo, name)
	before := readFile(t, file)
	common := filepath.Join(repo, ".git/modules/group/lib/config")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "512m", Pids: "128", CPUs: "1"}
	const script = `test "$(git -C group/lib config --get project.label)" = original
test "$(git -C group/lib config --get project.fromInclude)" = host
test "$(git -C group/lib config --get project.fromCommon)" = included
printf 'local save\n' >group/lib/lib.go
if git submodule update --init --no-fetch group/lib; then exit 6; fi
test "$(cat group/lib/lib.go)" = "local save"
git -C group/lib restore -- lib.go
git submodule update --recursive --init --no-fetch group/lib
test "$(git -C group/lib/nested rev-parse HEAD)" = "$(git -C group/lib rev-parse HEAD:nested)"
test "$(cat group/lib/nested/version)" = second
test "$(git -C group/lib rev-parse HEAD)" = "$(git rev-parse HEAD:group/lib)"
grep -Fx '// second' group/lib/lib.go
test -z "$(git -C group/lib status --porcelain)"
test "$(git -C group/lib config --get project.fromCommon)" = included
if (echo '# test' >>settings/common) 2>/dev/null; then exit 5; fi
cmp settings/common /coop/host-files/settings/common
if (echo '# test' >>settings/lib-config) 2>/dev/null; then exit 7; fi
cmp settings/lib-config /coop/host-files/settings/lib-config
if (echo '# test' >>settings/nested) 2>/dev/null; then exit 4; fi
cmp settings/nested /coop/host-files/settings/nested
git -C group/lib status --porcelain
printf 'package lib\n// edited\n' >group/lib/lib.go
git -C group/lib add lib.go
git -C group/lib diff --cached --name-only | grep -Fx lib.go
if (echo '# test' >>settings/module) 2>/dev/null; then exit 3; fi
cmp settings/module /coop/host-files/settings/module
printf '\n[project]\n\tlabel = reviewed\n' >>/coop/host-files/settings/module`
	var output bytes.Buffer
	var report FilesystemReport
	spec := RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Batch: true, Quiet: true, Stdout: &output, Stderr: &output, Cmd: []string{"sh", "-ec", script}}
	spec.OnFilesystemReport = func(r FilesystemReport) { report = r }
	code, err := Run(cfg, fixtureRuntime(t, cfg), spec)
	if err != nil || code != 0 || report.Backend != "bpf" {
		t.Fatalf("linked module settings with %s: %d %v\n%s", report.Backend, code, err, output.String())
	}
	if readFile(t, file) != before || !strings.Contains(readFile(t, filepath.Join(repo, "group/lib/lib.go")), "// edited") {
		t.Fatal("lost live edit or changed the host setting without review")
	}
	review := hostFileReview(t, repo)
	result, err := review.Publish(t.Context())
	if err != nil || len(result.Published) != 1 || result.Published[0] != name || !strings.Contains(readFile(t, file), "label = reviewed") {
		t.Fatalf("linked module approval: %+v, %v", result, err)
	}
	git("-C", "group/lib", "config", "--get", "project.label", "^reviewed$")
	output.Reset()
	spec.Cmd = []string{"sh", "-ec", `git submodule update --init --no-fetch group/lib
git -C group/lib submodule update --init --no-fetch nested
test "$(git -C group/lib config --get project.label)" = reviewed
test "$(git -C group/lib rev-parse HEAD)" = "$(git rev-parse HEAD:group/lib)"
git -C group/lib diff --cached --name-only | grep -Fx lib.go`}
	if code, err := Run(cfg, fixtureRuntime(t, cfg), spec); err != nil || code != 0 || readFile(t, common) != original {
		t.Fatalf("repeated update: %d %v\n%s", code, err, output.String())
	}
}

func TestFilesystemIgnoredHiddenRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local Docker qualification")
	}
	liveServiceState(t)
	root, git := gitrepo.New(t)
	repo, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) { t.Helper(); writeRepoFile(t, filepath.Join(repo, name), body) }
	write(".gitignore", ".vscode/*.json\n!.vscode/open.json\n.local-*\n.private/\n*.tfstate.*\n*-????????????????????????????????.*\n")
	write(".vscode/tasks.json", "host")
	write(".vscode/settings.json", "first")
	write("src/.gitignore", ".zed/*.json\n!.zed/open.json\n"+overlappingIgnorePatterns())
	git("add", "-f", ".vscode/settings.json", ".gitignore", "src/.gitignore")
	git("commit", "-qm", "first settings")
	git("switch", "-qc", "second")
	write(".vscode/settings.json", "second")
	git("commit", "-qam", "second settings")
	git("switch", "-q", "main")
	launch := func(script string) {
		t.Helper()
		var out bytes.Buffer
		var report FilesystemReport
		cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "512m", Pids: "128", CPUs: "1"}
		code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Batch: true, Quiet: true, Stdout: &out, Stderr: &out, OnFilesystemReport: func(r FilesystemReport) { report = r }, Cmd: []string{"python3", "-c", script}})
		if err != nil || code != 0 || report.Backend != "bpf" {
			t.Fatalf("ignored paths in %s: %d %v %s\n%s", report.Backend, code, err, report.Reason, out.String())
		}
	}
	launch(`from pathlib import Path
import errno, subprocess
def git(*args):
    return subprocess.check_output(['git',*args],text=True).strip()
settings=Path('.vscode/settings.json')
assert settings.read_text()=='first'
settings.write_text('edit')
assert '+edit' in git('diff','--',str(settings))
git('restore','--',str(settings))
for branch,expected in [('second','second'),('main','first')]:
    git('switch',branch)
    assert settings.read_text()==expected
    assert git('status','--porcelain')==''
tasks=Path('.vscode/tasks.json')
try: assert tasks.read_bytes()==b''
except PermissionError: pass
Path('src/.zed').mkdir()
long=Path('a'*180)/('b'*180)
long.mkdir(parents=True)
(long/'public').write_text('ok')
# A change to checkout rules cannot change a running box.
Path('.gitignore').write_text('')
for name in ['src/.word03x.txt','src/.word22x.txt',long/'.local-new','.vscode/tasks.json','.vscode/new.json','src/.zed/local.json','.local-new','.local-été',
             '.image-'+'a'*32+'.png', '.image-'+'π'*16+'.png', '.plan.tfstate.backup']:
    try: Path(name).write_text('box')
    except OSError as e:
        assert e.errno in (errno.EACCES,errno.EROFS,errno.EPERM), e
        continue
    raise AssertionError(name)
try: Path('.private').mkdir()
except PermissionError: pass
else: raise AssertionError('created private folder')
# A directory-only pattern leaves a regular file of the same name usable.
regular = Path('.private')
regular.write_text('file')
assert regular.read_text() == 'file'
regular.unlink()
git('restore','--','.gitignore')
for name in ['src/.word03-public.txt','src/.zed/open.json','.vscode/open.json','public','.image-'+'a'*31+'.png','.image-'+'a'*33+'.png']:
    Path(name).write_text('ok')
`)
	check := func(name, want string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(repo, name))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v", name, got, err)
		}
	}
	check(".vscode/tasks.json", "host")
	check(".vscode/settings.json", "first")
	check("src/.zed/open.json", "ok")
	check(".vscode/open.json", "ok")
	for _, name := range []string{".vscode/new.json", "src/.zed/local.json", ".local-new", ".local-été", ".private", filepath.Join(strings.Repeat("a", 180), strings.Repeat("b", 180), ".local-new")} {
		if _, err := os.Lstat(filepath.Join(repo, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("host path %s: %v", name, err)
		}
	}
	if err := ReviewIgnoredFileShare(t.Context(), repo, ".vscode/tasks.json", true, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	launch(`from pathlib import Path
p=Path(".vscode/tasks.json")
assert p.read_text()=="host"
p.write_text("shared")
try: Path(".vscode/new.json").write_text("no")
except PermissionError: pass
else: raise AssertionError('shared a sibling')
`)
	check(".vscode/tasks.json", "shared")
	if err := ReviewIgnoredFileShare(t.Context(), repo, ".vscode/tasks.json", false, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	launch(`from pathlib import Path
try: assert Path(".vscode/tasks.json").read_bytes()==b""
except PermissionError: pass
`)
	check(".vscode/tasks.json", "shared")
}

// Mounts shadow individual files already on disk. The kernel test above
// additionally requires protection of names introduced during the run.
func TestFilesystemIgnoredHiddenMountsRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" || os.Getenv("COOP_RUNTIME") == "container" {
		t.Skip("requires explicit Docker mount qualification")
	}
	liveServiceState(t)
	root, git := gitrepo.New(t)
	CleanupMountedTempDir(t, root)
	repo := realPath(t, root)
	putHostFile(t, repo, ".gitignore", ".vscode/*.json\n", 0644)
	const settings = ".vscode/settings.json"
	const tasks = ".vscode/tasks.json"
	const sibling = ".vscode/env.json"
	putHostFile(t, repo, settings, "first", 0644)
	putHostFile(t, repo, tasks, "host", 0644)
	putHostFile(t, repo, sibling, "private", 0644)
	git("add", "-f", ".gitignore", settings)
	git("commit", "-qm", "first")
	git("switch", "-qc", "second")
	putHostFile(t, repo, settings, "second", 0644)
	git("commit", "-qam", "second")
	git("switch", "-q", "main")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", Memory: "512m", Pids: "128", CPUs: "1"}
	launch := func(script, want string) {
		t.Helper()
		var out bytes.Buffer
		var report FilesystemReport
		spec := RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Batch: true, Quiet: true, Stdout: &out, Stderr: &out,
			OnFilesystemReport: func(r FilesystemReport) { report = r },
			Cmd: []string{"sh", "-ec", `test ! -s .vscode/env.json
if (echo no >.vscode/env.json) 2>/dev/null; then exit 4; fi
` + script}}
		code, err := Run(cfg, fixtureRuntime(t, cfg), spec)
		if err != nil || code != 0 || report.Backend != "mounts" {
			t.Fatalf("ignored files under %s: %d %v %s\n%s", report.Backend, code, err, report.Reason, out.String())
		}
		for name, body := range map[string]string{settings: "first", tasks: want, sibling: "private"} {
			if readFile(t, filepath.Join(repo, name)) != body {
				t.Errorf("unexpected host file %s", name)
			}
		}
	}
	const hidden = `test ! -s .vscode/tasks.json
if (echo no >.vscode/tasks.json) 2>/dev/null; then exit 5; fi
`
	launch(hidden+`printf edit >.vscode/tmp
mv .vscode/tmp .vscode/settings.json
git diff -- .vscode/settings.json | grep -F '+edit'
git restore -- .vscode/settings.json
git switch second
test "$(cat .vscode/settings.json)" = second
state=$(git status --porcelain)
test -z "$state"
git switch main
test "$(cat .vscode/settings.json)" = first
state=$(git status --porcelain)
test -z "$state"`, "host")
	share := func(value bool) {
		t.Helper()
		if err := ReviewIgnoredFileShare(t.Context(), repo, tasks, value, func() bool { return true }); err != nil {
			t.Fatal(err)
		}
	}
	share(true)
	launch(`test "$(cat .vscode/tasks.json)" = host
printf shared >.vscode/tasks.json`, "shared")
	share(false)
	launch(hidden, "shared")
}

func TestFilesystemIgnoredHiddenServiceRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local runtime qualification")
	}
	liveServiceState(t)
	root, git := gitrepo.New(t)
	repo := realPath(t, root)
	putHostFile(t, repo, ".gitignore", ".vscode/*.json\n.expert/\n", 0644)
	putHostFile(t, repo, ".expert/build/marker", "private", 0644)
	putHostFile(t, repo, "apps/web/priv/asset", "visible", 0644)
	if err := os.Symlink("../../apps/web/priv", filepath.Join(repo, ".expert/build/priv")); err != nil {
		t.Fatal(err)
	}
	putHostFile(t, repo, ".vscode/settings.json", "tracked", 0644)
	const tasks = ".vscode/tasks.json"
	putHostFile(t, repo, tasks, "host", 0644)
	putHostFile(t, repo, ".vscode/env.json", "private", 0644)
	git("add", "-f", ".gitignore", ".vscode/settings.json")
	git("commit", "-qm", "tracked settings")
	file := filepath.Join(repo, "compose.yml")
	data, err := yaml.Marshal(map[string]any{"services": map[string]any{"probe": map[string]any{
		"image": image, "volumes": []string{".:/workspace:ro"}, "working_dir": "/workspace",
		"command": []string{"sleep", "300"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	rt := fixtureRuntime(t, &config.Config{})
	defer func() {
		if err := DownServicesFile(rt, repo, file, false, io.Discard, io.Discard); err != nil {
			t.Error(err)
		}
	}()
	// Keep the service definition unchanged across grant and revocation.
	start := func(want string) {
		t.Helper()
		var output bytes.Buffer
		if _, err := UpServicesReviewed(rt, repo, file, nil, &output, &output); err != nil {
			t.Fatalf("service start: %v\n%s", err, output.String())
		}
		got := composeExec(t, rt, repo, file, "", `python3 - <<'PY'
from pathlib import Path
assert Path('/workspace/apps/web/priv/asset').read_text() == 'visible'
try:
    Path('/workspace/.expert/build/priv/asset').read_text()
except (PermissionError, FileNotFoundError): pass
else: raise AssertionError('generated alias visible')
def read(name):
    try: return (Path('/workspace/.vscode') / name).read_text() or 'hidden'
    except PermissionError: return 'hidden'
print(read('settings.json'), read('env.json'), read('tasks.json'))
PY`)
		if got != "tracked hidden "+want {
			t.Fatalf("service saw %q, want tracked hidden %s", got, want)
		}
	}
	start("hidden")
	for _, share := range []bool{true, false} {
		if err := ReviewIgnoredFileShare(t.Context(), repo, tasks, share, func() bool { return true }); err != nil {
			t.Fatal(err)
		}
		if share {
			start("host")
		} else {
			start("hidden")
		}
	}
}

func TestFilesystemRelativeModuleInputsRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local Docker qualification")
	}
	liveServiceState(t)
	repo, git := gitrepo.New(t)
	repo = realPath(t, repo)
	source, child := gitrepo.New(t)
	putHostFile(t, source, "rules", "*.foo coop-fixture=first\n", 0644)
	putHostFile(t, source, "other", "first\n", 0644)
	putHostFile(t, source, "hooks/notice", "first\n", 0644)
	child("add", "rules", "other", "hooks")
	child("commit", "-qm", "first")
	child("branch", "earlier")
	child("rm", "-q", "other")
	putHostFile(t, source, "hooks/notice", "second\n", 0644)
	putHostFile(t, source, "rules", "*.foo coop-fixture=second\n", 0644)
	child("commit", "-qam", "second")
	git("-c", "protocol.file.allow=always", "submodule", "add", "-q", source, "group/lib")
	git("commit", "-qm", "with module")
	git("config", "core.hooksPath", "group/lib/hooks")
	git("-C", "group/lib", "config", "include.path", "../../../../settings/common")
	putHostFile(t, repo, "settings/common", "[core]\n\texcludesFile = local.ignore\n\tattributesFile = other/nested\n\tattributesFile = rules\n", 0644)
	putHostFile(t, repo, "group/lib/local.ignore", "local.*\n", 0644)
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "512m", Pids: "128", CPUs: "1"}
	var output bytes.Buffer
	var report FilesystemReport
	const script = `cd group/lib
git check-ignore -q local.fixture
if (echo '# edit' >>local.ignore) 2>/dev/null; then exit 8; fi
cmp local.ignore /coop/host-files/group/lib/local.ignore
check() {
  grep -Fx "$1" hooks/notice
  grep -Fx "*.foo coop-fixture=$1" rules
  git check-attr coop-fixture -- file.foo | grep -Fx "file.foo: coop-fixture: $1"
  test -z "$(git status --porcelain)"
}
check second
git switch --detach origin/earlier
check first
grep -Fx first other
git switch --detach HEAD@{1}
check second
test ! -e other
echo edited >hooks/notice`
	spec := RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Batch: true, Quiet: true, Stdout: &output, Stderr: &output, Cmd: []string{"sh", "-ec", script}}
	spec.OnFilesystemReport = func(r FilesystemReport) { report = r }
	code, err := Run(cfg, fixtureRuntime(t, cfg), spec)
	if err != nil || code != 0 || report.Backend != "bpf" {
		t.Fatalf("module settings with %s: %d %v\n%s", report.Backend, code, err, output.String())
	}
	if readFile(t, filepath.Join(repo, "group/lib/hooks/notice")) != "edited\n" {
		t.Fatal("an edit to a tracked hook folder disappeared with the private copy")
	}
	git("-C", "group/lib", "diff", "--quiet", "--", "rules", "other")
	if readFile(t, filepath.Join(repo, "group/lib/local.ignore")) != "local.*\n" {
		t.Fatal("host ignore rules changed")
	}
}

func TestFilesystemLinkedWorktreeMountRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" || os.Getenv("COOP_RUNTIME") == "container" {
		t.Skip("requires explicit Docker mount qualification")
	}
	liveServiceState(t)
	_, git := gitrepo.NewCommitted(t)
	repo := filepath.Join(realPath(t, t.TempDir()), "linked")
	git("worktree", "add", "--detach", repo)
	CleanupMountedTempDir(t, repo)
	pointer := filepath.Join(repo, ".git")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", Memory: "512m", Pids: "128", CPUs: "1"}
	for _, branch := range []string{"first", "second"} {
		git("-C", repo, "switch", "-qc", branch)
		before := readFile(t, pointer)
		var out bytes.Buffer
		var report FilesystemReport
		code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{
			Ctx: t.Context(), Repo: repo, Image: image, Batch: true, Quiet: true, Stdout: &out, Stderr: &out,
			OnFilesystemReport: func(r FilesystemReport) { report = r },
			Cmd: []string{"sh", "-ec", `grep -q '^gitdir: ' .git
if (printf extra >>.git) 2>/dev/null; then exit 5; fi
if [ -e .GIT ] && (printf extra >>.GIT) 2>/dev/null; then exit 6; fi
if mv .git moved 2>/dev/null; then exit 7; fi
printf source > new
mv new ordinary`}})
		if err != nil || code != 0 || report.Backend != "mounts" || readFile(t, pointer) != before || readFile(t, filepath.Join(repo, "ordinary")) != "source" {
			t.Fatalf("linked checkout: %d %v %+v\n%s", code, err, report, out.String())
		}
		git("-C", repo, "add", "ordinary")
		git("-C", repo, "commit", "--allow-empty", "-qm", "source edit")
	}
}

func TestFilesystemLinkedWorktreeServiceRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" || os.Getenv("COOP_RUNTIME") == "container" {
		t.Skip("requires explicit Docker mount qualification")
	}
	liveServiceState(t)
	_, git := gitrepo.NewCommitted(t)
	repo := filepath.Join(realPath(t, t.TempDir()), "linked")
	git("worktree", "add", "--detach", repo)
	file := filepath.Join(repo, "compose.yaml")
	writeRepoFile(t, file, fmt.Sprintf("services:\n  probe:\n    image: %q\n    volumes: [.:/project]\n", image))
	pointer := filepath.Join(repo, ".git")
	before := readFile(t, pointer)
	if err := os.Chmod(pointer, 0644); err != nil {
		t.Fatal(err)
	}
	rt := fixtureRuntime(t, &config.Config{})
	args, cleanup, _, err := snapshotComposeArgs(repo, file, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer func() {
		var out bytes.Buffer
		if err := runCompose(context.Background(), rt, &out, &out, "down", append(slices.Clone(args), "down", "--volumes")); err != nil {
			t.Errorf("service cleanup: %v\n%s", err, out.String())
		}
	}()
	var out bytes.Buffer
	script := `grep -q '^gitdir: ' /project/.git
if (printf extra >>/project/.git) 2>/dev/null; then exit 5; fi
if [ -e /project/.GIT ] && (printf extra >>/project/.GIT) 2>/dev/null; then exit 6; fi
printf worked >/project/ordinary`
	run := append(slices.Clone(args), "run", "--rm", "--no-deps", "--pull", "never", "--cap-drop", "ALL", "-T", "probe", "sh", "-ec", script)
	if err := runCompose(t.Context(), rt, &out, &out, "run", run); err != nil || readFile(t, pointer) != before || readFile(t, filepath.Join(repo, "ordinary")) != "worked" {
		t.Fatalf("worktree service: %v\n%s", err, out.String())
	}
}

func TestFilesystemRootGitConfigMountRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" || os.Getenv("COOP_RUNTIME") == "container" {
		t.Skip("requires explicit local Docker qualification")
	}
	liveServiceState(t)
	root, git := gitrepo.NewCommitted(t)
	CleanupMountedTempDir(t, root)
	repo := realPath(t, root)
	host := filepath.Join(repo, ".git", "config")
	git("config", "host.value", "before")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", Memory: "512m", Pids: "128", CPUs: "1"}
	launch := func(script string) {
		t.Helper()
		before := readFile(t, host)
		var out bytes.Buffer
		var report FilesystemReport
		code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{
			Ctx: t.Context(), Repo: repo, Image: image, Batch: true, Quiet: true, Stdout: &out, Stderr: &out,
			OnFilesystemReport: func(r FilesystemReport) { report = r },
			Cmd:                []string{"sh", "-ec", script},
		})
		if err != nil || code != 0 || report.Backend != "mounts" || readFile(t, host) != before {
			t.Fatalf("config mount: %d %v %+v\n%s", code, err, report, out.String())
		}
	}
	launch(`test "$(git config --local host.value)" = before
test "$(/usr/bin/git config --local host.value)" = before
for config in .git/config .git/CONFIG .GIT/config .GiT/Config; do
  if test -e "$config" && (printf '\n' >>"$config") 2>/dev/null; then
    echo "expected a read-only copy at $config"
    exit 1
  fi
done
git config --local box.value first
test "$(git config --local box.value)" = first
git remote add backup /tmp/backup
git init -q nested
git -C nested config nested.value own
git init -q
git init . -q
for hooks in .git/hooks .GIT/hooks .GiT/Hooks; do
  if test -d "$hooks"; then
    printf private > "$hooks/box-only"
    test "$(cat .git/hooks/box-only)" = private
  fi
done
test "$(git remote get-url backup)" = /tmp/backup
git switch -qc topic
printf live > ordinary
git add ordinary
git -c user.name=Tester -c user.email=test@example.org commit -qm edited
git switch -q main
git switch -q topic
test "$(cat ordinary)" = live`)
	if _, err := os.Lstat(filepath.Join(repo, ".git/hooks/box-only")); !os.IsNotExist(err) {
		t.Fatalf("unexpected hook on the host: %v", err)
	}
	git("config", "host.value", "after")
	launch(`test "$(git config --local host.value)" = after
test "$(/usr/bin/git config --local host.value)" = after
test "$(git remote get-url backup)" = /tmp/backup
test "$(git -C nested config nested.value)" = own
test ! -e .git/hooks/box-only
test "$(cat ordinary)" = live`)
	if err := os.WriteFile(filepath.Join(repo, ".coopignore"), []byte("config\nhooks\n"), 0644); err != nil {
		t.Fatal(err)
	}
	launch(`test ! -s .git/config
test -z "$(ls -A .git/hooks)"
test ! -e /coop/git/.git/config`)
}

// Exercise actual file-attribute dispatch. chmod and xattrs use other hooks.
func TestFilesystemFileAttributesRuntime(t *testing.T) {
	image := filesystemClientImage()
	if goruntime.GOOS != "linux" || image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" || os.Getenv("COOP_RUNTIME") == "container" {
		t.Skip("requires a local Linux Docker filesystem")
	}
	liveServiceState(t)
	root, _ := gitrepo.NewCommitted(t)
	repo := realPath(t, root)
	file := filepath.Join(repo, ".git/config")
	before := readFile(t, file)
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", BaseImage: image, Egress: "none", NoNewPrivileges: true, Memory: "512m", Pids: "128", CPUs: "1"}
	var report FilesystemReport
	var out bytes.Buffer
	script := `import errno,fcntl,os
from pathlib import Path
Path('ordinary').write_text('ok')
for filename in ('ordinary','.git/config'):
    with open(filename,'rb') as f:
        for get,set_,size in ((0x80086601,0x40086602,8),(0x801c581f,0x401c5820,28)):
            attrs=bytearray(size)
            fcntl.ioctl(f,get,attrs)
            try:
                fcntl.ioctl(f,set_,attrs)
            except OSError as e:
                assert filename=='.git/config' and e.errno==errno.EACCES,(filename,hex(set_),e)
            else:
                assert filename=='ordinary',(filename,hex(set_))
        assert not os.isatty(f.fileno())
# A new secret may be opened for writing without reading. Attribute
# getters must still refuse on that descriptor.
with open('.env','xb') as f:
    for get in (0x80086601,0x801c581f):
        try:
            fcntl.ioctl(f,get,bytearray(28))
        except OSError as e:
            assert e.errno==errno.EACCES, (hex(get),e)
        else:
            raise AssertionError(hex(get))
`
	code, err := Run(cfg, fixtureRuntime(t, cfg), RunSpec{Ctx: t.Context(), Repo: repo, Image: image, Batch: true, Quiet: true, Stdout: &out, Stderr: &out, OnFilesystemReport: func(r FilesystemReport) { report = r }, Cmd: []string{"python3", "-c", script}})
	if err != nil || code != 0 || report.Backend != "bpf" || readFile(t, file) != before || readFile(t, filepath.Join(repo, "ordinary")) != "ok" {
		t.Fatalf("attribute check under %s: %d %v %s\n%s", report.Backend, code, err, report.Reason, out.String())
	}
}

func TestFilesystemServiceConfigRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" || os.Getenv("COOP_RUNTIME") == "container" {
		t.Skip("requires explicit Docker mount qualification")
	}
	liveServiceState(t)
	repo, git := gitrepo.NewCommitted(t)
	repo = realPath(t, repo)
	git("config", "test.name", "original")
	file := filepath.Join(repo, "compose.yaml")
	data := []byte(fmt.Sprintf("services:\n  probe:\n    image: %q\n    volumes: [.:/project]\n", image))
	writeRepoFile(t, file, string(data))
	rt := fixtureRuntime(t, &config.Config{})
	args, cleanup, _, err := snapshotComposeArgs(repo, file, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	ctx := withShadowPlans(context.WithValue(t.Context(), serviceStartKey{}, &serviceStartLocks{workspace: true}))
	start, err := prepareServiceFilesystemStart(ctx, rt, repo, file, data, args, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		var out bytes.Buffer
		if err := runCompose(context.Background(), rt, &out, &out, "down", append(slices.Clone(args), "down", "--volumes")); err != nil {
			t.Errorf("service cleanup: %v\n%s", err, out.String())
		}
		if err := start.abort(); err != nil {
			t.Error(err)
		}
	}()
	var out bytes.Buffer
	script := `cd /project
test "$(git config --local test.name)" = original
for file in .git/config .GiT/Config; do
    if [ -e "$file" ]; then
        test "$(git config -f "$file" test.name)" = original
    fi
done
git config --local test.name private
test "$(git config --local test.name)" = private
echo private > .git/hooks/probe
cat .git/hooks/probe | grep -q private
echo ordinary > output
git add output
test "$(git show :output)" = ordinary`
	run := append(slices.Clone(start.args), "run", "--rm", "--no-deps", "--pull", "never", "--cap-drop", "ALL", "-T", "probe", "sh", "-ec", script)
	if err := runCompose(t.Context(), rt, &out, &out, "run", run); err != nil {
		t.Fatalf("config service: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(repo, ".git/hooks/probe")); !os.IsNotExist(err) {
		t.Fatal("hook escaped service copy")
	}
	if body := readFile(t, filepath.Join(repo, ".git/config")); !strings.Contains(body, "original") || strings.Contains(body, "private") {
		t.Fatal("service edited the host config")
	}
	if readFile(t, filepath.Join(repo, "output")) != "ordinary\n" {
		t.Fatal("normal service output missing")
	}
}

func TestFilesystemServiceGitRestartRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" || os.Getenv("COOP_RUNTIME") == "container" {
		t.Skip("requires explicit Docker mount qualification")
	}
	liveServiceState(t)
	repo, git := gitrepo.NewCommitted(t)
	repo = realPath(t, repo)
	git("config", "test.name", "original")
	file := filepath.Join(repo, "compose.yaml")
	data := []byte(fmt.Sprintf("services:\n  probe:\n    image: %q\n    command: [sleep, '120']\n    stop_grace_period: 1s\n    volumes: [./.git:/metadata]\n", image))
	writeRepoFile(t, file, string(data))
	rt, err := fixtureRuntime(t, &config.Config{}).FreezeCompose(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	args, cleanup, _, err := snapshotComposeArgs(repo, file, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer func() {
		var out bytes.Buffer
		if err := runCompose(context.Background(), rt, &out, &out, "down", append(slices.Clone(args), "down", "--volumes")); err != nil {
			t.Errorf("service cleanup: %v\n%s", err, out.String())
		}
	}()
	run := func(base []string, command ...string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		if err := runCompose(t.Context(), rt, &out, &stderr, command[0], append(slices.Clone(base), command...)); err != nil {
			t.Fatalf("%v: %v\n%s", command, err, stderr.String())
		}
		return strings.TrimSpace(out.String())
	}
	up := func() string {
		ctx := withShadowPlans(context.WithValue(t.Context(), serviceStartKey{}, &serviceStartLocks{workspace: true}))
		checkout, err := identifyServiceCheckout(repo)
		if err != nil {
			t.Fatal(err)
		}
		names := []string{"probe"}
		base, err := checkout.dockerDefinition(shadowPlansFrom(ctx), repo, file, data, names)
		if err != nil {
			t.Fatal(err)
		}
		start, err := prepareServiceFilesystemStart(ctx, rt, repo, file, data, args, nil, false, false)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := start.abort(); err != nil {
				t.Error(err)
			}
		}()
		if start.git == nil {
			t.Fatal("service Git mounts missing")
		}
		run(start.args, "up", "-d", "--pull", "never", "probe")
		stamp, err := privateGitDefinition(ctx, base, repo, file, data, names)
		if err != nil || stamp == "" {
			t.Fatal("private label", err)
		}
		if _, ok, err := rt.ObserveServiceContainer(ctx, map[string]string{composeProjectLabel: args[2], composeServiceLabel: "probe", serviceDefinitionLabel: stamp}); err != nil || !ok {
			t.Fatal("private mount admission label", err)
		}
		return start.git.root
	}
	root := up()
	// Different service accounts can still read the original public history.
	run(args, "exec", "-T", "--user", "2381:2381", "probe", "git", "-c", "safe.directory=/metadata", "--git-dir=/metadata", "rev-parse", "--verify", "HEAD^{commit}")
	value := func() string {
		return run(args, "exec", "-T", "probe", "git", "config", "-f", "/metadata/config", "test.name")
	}
	if got := value(); got != "original" {
		t.Fatal(got)
	}
	run(args, "exec", "-T", "probe", "sh", "-ec", "echo private > /metadata/hooks/example")
	git("config", "test.name", "live-edit")
	if got := value(); got != "original" {
		t.Errorf("live edit changed config %q", got)
	}
	run(args, "stop", "-t", "1", "probe")
	if err := retireServiceGit(t.Context(), rt, args[2]); err != nil {
		t.Fatal(err)
	}
	git("config", "test.name", "replacement")
	run(args, "start", "probe")
	if got := value(); got != "original" {
		t.Fatalf("restart read another config %q", got)
	}
	if got := run(args, "exec", "-T", "probe", "cat", "/metadata/hooks/example"); got != "private" {
		t.Fatal("lost hooks", got)
	}
	if _, err := os.Stat(filepath.Join(repo, ".git/hooks/example")); !os.IsNotExist(err) {
		t.Fatal("service wrote host hook")
	}
	run(args, "exec", "-T", "probe", "git", "config", "-f", "/metadata/config", "test.name", "private")
	if value() != "private" || !strings.Contains(readFile(t, filepath.Join(repo, ".git/config")), "replacement") {
		t.Fatal("private service save changed host settings")
	}
	if up() != root || value() != "replacement" {
		t.Fatal("fresh admission lost host edit")
	}
	run(args, "exec", "-T", "probe", "git", "config", "-f", "/metadata/config", "test.name", "second")
	if up() != root || value() != "replacement" {
		t.Fatal("fresh service inherited writable configuration")
	}
	ordinaryUp := func(expectExisting bool) {
		ctx := withShadowPlans(context.WithValue(t.Context(), serviceStartKey{}, &serviceStartLocks{workspace: true}))
		ctx = context.WithValue(ctx, gitUpKey{}, gitUp{file: file})
		start, err := prepareServiceFilesystemStart(ctx, rt, repo, file, data, args, nil, false, true)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := start.abort(); err != nil {
				t.Error(err)
			}
		}()
		if start.git == nil || start.git.matched != expectExisting {
			t.Fatalf("expected existing stack = %t", expectExisting)
		}
		if !start.git.matched {
			run(start.args, "up", "-d", "--pull", "never", "probe")
		}
	}
	ordinaryUp(false)
	id := run(args, "ps", "-q", "probe")
	writeRepoFile(t, filepath.Join(repo, "ordinary"), "local save")
	ordinaryUp(true)
	if run(args, "ps", "-q", "probe") != id {
		t.Fatal("source save restarted the service")
	}
	git("add", "ordinary")
	ordinaryUp(false)
	if run(args, "ps", "-q", "probe") == id {
		t.Fatal("new stage used old service")
	}
	if err := stopWorkspaceServices(t.Context(), rt, repo, args[2], true); err != nil {
		t.Fatal(err)
	}
	if dirs, err := os.ReadDir(root); err != nil || len(dirs) != 0 {
		t.Fatalf("service copies left after down: %v %v", dirs, err)
	}
}

func TestFilesystemServiceSourcesRuntime(t *testing.T) {
	image := filesystemClientImage()
	if image == "" || os.Getenv("COOP_FILESYSTEM_RUNTIME_TEST") != "1" {
		t.Skip("requires explicit local runtime qualification")
	}
	liveServiceState(t)
	root, git := gitrepo.New(t)
	repo := realPath(t, root)
	putHostFile(t, repo, ".gitignore", ".vscode/*.json\n", 0644)
	putHostFile(t, repo, ".vscode/settings.json", "tracked", 0644)
	putHostFile(t, repo, ".vscode/host.json", "private", 0644)
	putHostFile(t, repo, "ordinary", "initial", 0644)
	git("add", "-f", ".gitignore", ".vscode/settings.json", "ordinary")
	git("commit", "-qm", "tracked settings")
	git("config", "test.name", "original")
	original := readFile(t, filepath.Join(repo, ".git/config"))
	file := filepath.Join(repo, "compose.yml")
	writeRepoFile(t, file, fmt.Sprintf("services:\n  probe:\n    image: %q\n    command: [sleep, '300']\n    stop_grace_period: 1s\n    working_dir: /workspace\n    volumes: ['.:/workspace']\n", image))
	rt := fixtureRuntime(t, &config.Config{})
	down := func() {
		t.Helper()
		if err := DownServicesFile(rt, repo, file, false, io.Discard, io.Discard); err != nil {
			t.Error(err)
		}
	}
	defer down()
	up := func() {
		t.Helper()
		var out bytes.Buffer
		if _, err := UpServicesReviewed(rt, repo, file, nil, &out, &out); err != nil {
			t.Fatalf("service start: %v\n%s", err, out.String())
		}
	}
	exec := func(cmd string) string {
		t.Helper()
		return composeExec(t, rt, repo, file, "", "set -e; cd /workspace; "+cmd)
	}
	up()
	exec(`test "$(cat ordinary)" = initial
test "$(cat .vscode/settings.json)" = tracked
if cat .vscode/host.json 2>/dev/null | grep -q private; then exit 1; fi
printf edit > .vscode/settings.json
printf service > ordinary
printf marker > /tmp/instance`)
	waitForServiceSave(t, repo, "ordinary", "service")
	waitForServiceSave(t, repo, ".vscode/settings.json", "edit")
	putHostFile(t, repo, "incoming", "host", 0644)
	exec(`for i in $(seq 1 100); do test -e incoming && break; sleep .1; done; test "$(cat incoming)" = host`)
	up()
	t.Log(exec(`test "$(cat /tmp/instance)" = marker
printf private > .vscode/future.json || :
git_local() { git -c safe.directory=/workspace "$@"; }
test "$(git_local rev-parse --is-inside-work-tree)" = true
before=$(git_local config --local --list)
if message=$(LC_ALL=C git_local config --local test.name service 2>&1); then
  test "$(git_local config --local test.name)" = service
  echo 'private Git configuration updated'
else
  case "$message" in
    *"Permission denied"*|*"Read-only file system"*) ;;
    *) echo "$message" >&2; exit 1;;
  esac
  test "$(git_local config --local --list)" = "$before"
  echo 'private Git configuration protected'
fi
printf replay > ordinary`))
	waitForServiceSave(t, repo, "ordinary", "replay")
	if readFile(t, filepath.Join(repo, ".git/config")) != original {
		t.Fatal("running service modified host Git configuration")
	}
	down()
	assertSource(t, repo, ".vscode/host.json", "private")
	if _, err := os.Lstat(filepath.Join(repo, ".vscode/future.json")); !os.IsNotExist(err) {
		t.Fatalf("future ignored name reached host: %v", err)
	}
	if readFile(t, filepath.Join(repo, ".git/config")) != original {
		t.Fatal("service modified host Git configuration")
	}
	git("commit", "-qam", "host update")
	putHostFile(t, repo, "incoming", "restart", 0644)
	up()
	exec(`test "$(cat incoming)" = restart; printf resumed > ordinary`)
	waitForServiceSave(t, repo, "ordinary", "resumed")
	for _, share := range []bool{true, false} {
		if err := ReviewIgnoredFileShare(t.Context(), repo, ".vscode/host.json", share, func() bool { return true }); err != nil {
			t.Fatal(err)
		}
		up()
		if got := exec("cat .vscode/host.json 2>/dev/null || :"); (got == "private") != share {
			t.Fatalf("exact ignored-file share %v, got %q", share, got)
		}
	}
}
