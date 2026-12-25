package box

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// A service may share a Unix socket through a bind, as Compose validation allows, and may bind a
// folder; a path the project declares as needing a real file must be one, also when the bind reaches
// it through a link, and a device or named pipe is never a bind source.
func TestServiceBindSourcesAllowSocketsUnlessTheProjectNeedsARealFile(t *testing.T) {
	// A Unix socket path must stay short, so the project lives under /tmp, not t.TempDir().
	workspace, err := os.MkdirTemp("/tmp", "cbs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(workspace) })
	agent := filepath.Join(workspace, ".agent")
	for _, dir := range []string{agent, filepath.Join(workspace, "run"), filepath.Join(workspace, "data")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	listener, err := net.Listen("unix", filepath.Join(workspace, "run", "app.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	if err := syscall.Mkfifo(filepath.Join(workspace, "run", "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "config.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("data", filepath.Join(workspace, "data-link")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(agent, "compose.yml")
	project := func(required string) {
		t.Helper()
		body := "box:\n  egress: filtered\n"
		if required != "" {
			body += "services:\n  require_real_files: [" + required + "]\n"
		}
		if err := os.WriteFile(filepath.Join(agent, "project.yaml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	compose := func(source string) []byte {
		return []byte("services:\n  app:\n    image: busybox\n    volumes:\n      - " + source + ":/mnt/x\n")
	}
	for _, tc := range []struct {
		name, source, required, refusal string
	}{
		{name: "socket", source: "../run/app.sock"},
		{name: "folder", source: "../data"},
		{name: "regular file", source: "../config.txt", required: "config.txt"},
		{name: "socket the project needs as a real file", source: "../run/app.sock", required: "run/app.sock", refusal: "must be a regular file"},
		{name: "folder the project needs as a real file", source: "../data", required: "data", refusal: "must be a regular file"},
		{name: "the same folder through a link", source: "../data-link", required: "data", refusal: "must be a regular file"},
		{name: "named pipe", source: "../run/pipe", refusal: "must be a regular file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project(tc.required)
			err := checkServiceBindSources(workspace, file, compose(tc.source), nil)
			switch {
			case tc.refusal == "" && err != nil:
				t.Fatalf("bind of %s refused: %v", tc.source, err)
			case tc.refusal != "" && (err == nil || !strings.Contains(err.Error(), tc.refusal)):
				t.Fatalf("bind of %s = %v, want %q", tc.source, err, tc.refusal)
			}
		})
	}
}

// aliasedRepo is a repository with a data folder, a link beside it that names the repository, and a
// link beside it that names the data folder: two ways to reach the repository by another path.
func aliasedRepo(t *testing.T) (repo, file, alias, dataLink string) {
	t.Helper()
	parent := t.TempDir()
	repo = filepath.Join(parent, "repo")
	for _, dir := range []string{filepath.Join(repo, ".agent"), filepath.Join(repo, "data")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	alias, dataLink = filepath.Join(parent, "link-to-repo"), filepath.Join(parent, "data-link")
	if err := os.Symlink(repo, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repo, "data"), dataLink); err != nil {
		t.Fatal(err)
	}
	return repo, filepath.Join(repo, ".agent", "compose.yml"), alias, dataLink
}

func writeBindCompose(t *testing.T, file, source, extra string) []byte {
	t.Helper()
	body := []byte("services:\n  db:\n    image: postgres:18\n" + extra + "    volumes:\n      - type: bind\n        source: " + source + "\n        target: /data\n")
	if err := os.WriteFile(file, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return body
}

// A bind that reaches the repository through a link to it resolves inside, so the file validates, but
// a start places each bind by its spelling and cannot mount it. The start says so before Compose runs,
// and so does coop up's review before it asks anything, each naming the spelling that works. A service
// behind a profile counts too: the snapshot rewrites every bind of the file.
func TestAStartNamesTheSpellingOfABindThatReachesTheRepoByAnotherPath(t *testing.T) {
	repo, file, alias, dataLink := aliasedRepo(t)
	for _, tc := range []struct {
		name, source, extra, spelling string
	}{
		{name: "absolute, through a link to the repo", source: alias + "/data", spelling: "../data"},
		{name: "relative, through a link to the repo", source: "../../link-to-repo/data", spelling: "../data"},
		{name: "a link outside the repo to a folder in it", source: dataLink, spelling: "../data"},
		{name: "the repo itself", source: alias, spelling: ".."},
		{name: "a service behind a profile", source: alias + "/data", extra: "    profiles: [debug]\n", spelling: "../data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeBindCompose(t, file, tc.source, tc.extra)
			data, err := readValidatedCompose(file, repo, false)
			if err != nil {
				t.Fatalf("validation, which inspection and teardown also run, refused it: %v", err)
			}
			want := fmt.Sprintf(bindByAnotherPath, "db", tc.source, tc.spelling)
			if err := checkServiceBindSources(repo, file, data, nil); err == nil || err.Error() != want {
				t.Fatalf("start check = %v\nwant %s", err, want)
			}
			recorder := filepath.Join(t.TempDir(), "runtime.log")
			if _, err := ReviewServiceStart(repo, file, recorderRuntime(t, recorder), true); err == nil || err.Error() != want {
				t.Fatalf("review = %v\nwant %s", err, want)
			}
			_, err = startAutomaticTestServices(recorderRuntime(t, recorder), repo, file, io.Discard, io.Discard)
			var refused *ComposeRefused
			if !errors.As(err, &refused) || refused.Err.Error() != want {
				t.Fatalf("start = %v\nwant a refusal: %s", err, want)
			}
			if calls, _ := os.ReadFile(recorder); strings.Contains(string(calls), "compose ") {
				t.Fatalf("Compose ran before the refusal:\n%s", calls)
			}
			// The spelling the refusal names is one a start accepts and mounts.
			data = writeBindCompose(t, file, tc.spelling, tc.extra)
			if err := checkServiceBindSources(repo, file, data, nil); err != nil {
				t.Fatalf("the named spelling %s was refused: %v", tc.spelling, err)
			}
			if _, err := composeSnapshot(repo, file, data, false); err != nil {
				t.Fatalf("the named spelling %s did not mount: %v", tc.spelling, err)
			}
		})
	}
}

// A bind written under the workspace, as it is spelled or as it resolves, or through a link inside it,
// still starts. The workspace is named through a link here, so the two spellings differ on any disk.
func TestAStartAcceptsABindSpelledInsideTheWorkspace(t *testing.T) {
	repo, _, workspace, _ := aliasedRepo(t)
	real, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("data", filepath.Join(repo, "inside-link")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(workspace, ".agent", "compose.yml")
	for _, source := range []string{"../data", workspace + "/data", real + "/data", "../inside-link", ".."} {
		data := writeBindCompose(t, file, source, "")
		if err := checkServiceBindSources(workspace, file, data, nil); err != nil {
			t.Errorf("%s: start check refused it: %v", source, err)
		}
		if _, err := composeSnapshot(workspace, file, data, false); err != nil {
			t.Errorf("%s: snapshot refused it: %v", source, err)
		}
	}
}

// Inspection and teardown start nothing, so a bind a start refuses for its spelling is left out of
// their snapshot, never kept as a bind, and stopping the services does not depend on it. The snapshot
// a start runs still refuses it.
func TestInspectionAndTeardownLeaveOutABindAStartRefuses(t *testing.T) {
	repo, file, alias, _ := aliasedRepo(t)
	body := "services:\n  db:\n    image: postgres:18\n    volumes:\n      - " + alias + "/data:/aliased\n      - ../data:/data:ro\n      - pgdata:/var/lib/postgresql\nvolumes:\n  pgdata: {}\n"
	if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := composeSnapshot(repo, file, []byte(body), false); err == nil || !strings.Contains(err.Error(), "not spelled inside the workspace") {
		t.Fatalf("a start's snapshot = %v; want the bind refused", err)
	}
	args, cleanup, _, err := snapshotComposeArgsForInspect(repo, file, "", false)
	if err != nil {
		t.Fatalf("inspection refused the file: %v", err)
	}
	snapshot, err := os.ReadFile(args[slices.Index(args, "-f")+1])
	cleanup()
	if err != nil {
		t.Fatal(err)
	}
	volumes, declared := snapshotVolumes(t, snapshot)
	if want := []any{workspaceMount("data", true, "/data"), "pgdata:/var/lib/postgresql"}; !reflect.DeepEqual(volumes, want) {
		t.Fatalf("volumes = %#v\nwant %#v", volumes, want)
	}
	if _, ok := declared[serviceWorkspaceVolume]; !ok || strings.Contains(string(snapshot), "link-to-repo") {
		t.Fatalf("snapshot lost the workspace volume or kept the refused source:\n%s", snapshot)
	}
	// With no other bind there is nothing to mount, and still no bind of the refused source.
	alone := "services:\n  db:\n    image: postgres:18\n    volumes: [\"" + alias + "/data:/aliased\"]\n"
	snapshot, err = composeSnapshot(repo, file, []byte(alone), true)
	if err != nil {
		t.Fatal(err)
	}
	if volumes, declared := snapshotVolumes(t, snapshot); len(volumes) != 0 || len(declared) != 0 || strings.Contains(string(snapshot), "link-to-repo") {
		t.Fatalf("snapshot of the refused bind alone:\n%s", snapshot)
	}
	recorder := filepath.Join(t.TempDir(), "runtime.log")
	if err := DownServicesFile(recorderRuntime(t, recorder), repo, file, false, io.Discard, io.Discard); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	calls, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	assertComposeSnapshotCall(t, strings.Split(string(calls), "\n")[0], repo, "down --remove-orphans")
}

// The snapshot that asks whether a project's services already run is a start's own, the strict one.
// Built the way inspection's is, it would leave the refused bind out and find the stack running, and
// a box would then join services whose file no start accepts.
func TestTheRunningCheckUsesAStartsSnapshot(t *testing.T) {
	repo, file, alias, _ := aliasedRepo(t)
	body := "services:\n  db:\n    image: postgres:18\n    volumes:\n      - " + alias + "/data:/aliased\n"
	if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	// What stackRunning builds before it asks Compose anything (service_observation.go).
	if _, cleanup, _, err := snapshotComposeArgsForStartData(repo, file, "", []byte(body), true); err == nil {
		cleanup()
		t.Fatal("the snapshot of the running check left a refused bind out; it must refuse the file as a start does")
	} else if !strings.Contains(err.Error(), "not spelled inside the workspace") {
		t.Fatalf("the snapshot of the running check = %v; want the bind refused for its spelling", err)
	}
}

// A missing bind source is named by Coop, in a start and in coop up's review, before any Compose
// command runs, and nothing is created in its place. Stopping the same services still works. The long
// form binds a host path even when its source is a bare word, which the short form reads as a
// volume's name.
func TestAMissingBindSourceIsNamedBeforeComposeRuns(t *testing.T) {
	for name, tc := range map[string]struct{ source, path, volume string }{
		"short":           {"../missing", "missing", "\"../missing:/data\""},
		"long":            {"../missing", "missing", "{type: bind, source: ../missing, target: /data, read_only: true}"},
		"long, bare word": {"missing", ".agent/missing", "{type: bind, source: missing, target: /data}"},
	} {
		t.Run(name, func(t *testing.T) {
			repo, file := writeCompose(t, "services:\n  db:\n    image: postgres:18\n    volumes: ["+tc.volume+"]\n")
			// The path is the source's place in the repository, not its spelling in the Compose file.
			want := "Service db needs " + tc.path + ", which does not exist.\nCreate it on the host, then run the command again."
			named := func(err error) bool {
				var missing *ServiceFilesMissing
				return errors.As(err, &missing) && missing.Error() == want &&
					slices.Equal(missing.Missing, []MissingServiceFile{{Service: "db", Path: tc.path}})
			}
			recorder := filepath.Join(t.TempDir(), "runtime.log")
			if _, err := ReviewServiceStart(repo, file, recorderRuntime(t, recorder), true); !named(err) {
				t.Fatalf("review = %v\nwant %s", err, want)
			}
			_, err := startAutomaticTestServices(recorderRuntime(t, recorder), repo, file, io.Discard, io.Discard)
			var refused *ComposeRefused
			if !errors.As(err, &refused) || !named(refused.Err) {
				t.Fatalf("start = %v\nwant a refusal: %s", err, want)
			}
			if strings.Contains(err.Error(), repo) {
				t.Fatalf("the refusal names the absolute host path: %v", err)
			}
			if calls, _ := os.ReadFile(recorder); strings.Contains(string(calls), "compose ") {
				t.Fatalf("Compose ran before the refusal:\n%s", calls)
			}
			if _, err := os.Lstat(filepath.Join(repo, ".agent", tc.source)); !os.IsNotExist(err) {
				t.Fatalf("the missing source appeared on disk: %v", err)
			}
			if err := DownServicesFile(recorderRuntime(t, recorder), repo, file, false, io.Discard, io.Discard); err != nil {
				t.Fatalf("teardown with a missing source: %v", err)
			}
			if calls, _ := os.ReadFile(recorder); !strings.Contains(string(calls), " down --remove-orphans") {
				t.Fatalf("Compose down did not run:\n%s", calls)
			}
		})
	}
}

// Every missing source of the services a start selects is named at once, by service and by its place in
// the repository, so one round of preparation on the host is enough. A source that exists, and one of a
// service the start leaves out, are not named. Nothing in the refusal is an absolute host path or a
// stat error, and a source is never opened: a file nobody may read counts as present.
func TestEveryMissingBindSourceIsNamedAtOnce(t *testing.T) {
	repo, file := writeCompose(t, `services:
  web:
    image: nginx:1.29
    depends_on: [keycloak]
    volumes: ["../web/site.conf:/etc/nginx/site.conf:ro"]
  keycloak:
    image: example/keycloak:1
    volumes:
      - "../dev/certs/tls.key:/certs/tls.key:ro"
      - "../dev/certs/tls.crt:/certs/tls.crt:ro"
      - "../dev/realm.json:/realm.json:ro"
      - "../dev/certs/tls.crt:/other/tls.crt:ro"
  unused:
    image: alpine
    volumes: ["../unused/gone:/gone"]
`)
	if err := os.MkdirAll(filepath.Join(repo, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "dev", "realm.json"), []byte("secret"), 0o000); err != nil {
		t.Fatal(err)
	}
	data, err := readValidatedCompose(file, repo, false)
	if err != nil {
		t.Fatal(err)
	}
	err = checkServiceBindSources(repo, file, data, []string{"web"})
	var missing *ServiceFilesMissing
	if !errors.As(err, &missing) {
		t.Fatalf("check = %v, want the missing files", err)
	}
	const want = "Service keycloak needs dev/certs/tls.crt, which does not exist.\n" +
		"Service keycloak needs dev/certs/tls.key, which does not exist.\n" +
		"Service web needs web/site.conf, which does not exist.\n" +
		"Create them on the host, then run the command again."
	if err.Error() != want {
		t.Fatalf("refusal =\n%v\nwant:\n%s", err, want)
	}
	if strings.Contains(err.Error(), repo) || strings.Contains(err.Error(), "no such file") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("the refusal carries a host path, a stat error or a file's content:\n%v", err)
	}
	// Preparing on the host settles it, and the same check then passes.
	for _, path := range []string{"dev/certs/tls.crt", "dev/certs/tls.key", "web/site.conf"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, path), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkServiceBindSources(repo, file, data, []string{"web"}); err != nil {
		t.Fatalf("check once the files exist = %v", err)
	}
}

// A source Coop cannot look at is not called missing, and the refusal leaves out the absolute host
// path the system's error carries.
func TestABindSourceThatCannotBeCheckedIsNotCalledMissing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	repo, file := writeCompose(t, "services:\n  db:\n    image: postgres:18\n    volumes: [\"../locked/data:/data\"]\n")
	locked := filepath.Join(repo, "locked")
	if err := os.Mkdir(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	err = checkServiceBindSources(repo, file, data, nil)
	const want = `service "db": bind source "../locked/data" cannot be checked: permission denied`
	if err == nil || err.Error() != want {
		t.Fatalf("check = %v\nwant %s", err, want)
	}
}

// A start needs the bind sources of the services it starts and of those they depend on. The source
// of any other service may be missing: a default start leaves out a service behind a profile, and a
// filtered box starts only the services approved for it.
func TestAStartNeedsBindSourcesOnlyOfTheServicesItStarts(t *testing.T) {
	const missing = "    volumes: [\"../missing:/data\"]\n"
	behindProfile := "  app:\n    image: alpine\n  tools:\n    image: alpine\n    profiles: [tools]\n" + missing
	unrelated := "  app:\n    image: alpine\n  other:\n    image: alpine\n" + missing
	dependency := "  app:\n    image: alpine\n    depends_on: [db]\n  db:\n    image: postgres:18\n" + missing
	for _, tc := range []struct {
		name, services string
		selected       []string
		refused        string // the service whose missing source stops the start
	}{
		{name: "behind a profile, default start", services: behindProfile},
		{name: "behind a profile, selected", services: behindProfile, selected: []string{"tools"}, refused: "tools"},
		{name: "outside the selection", services: unrelated, selected: []string{"app"}},
		{name: "a dependency of the selection", services: dependency, selected: []string{"app"}, refused: "db"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, file := writeCompose(t, "services:\n"+tc.services)
			data, err := readValidatedCompose(file, repo, false)
			if err != nil {
				t.Fatal(err)
			}
			rt := recorderRuntime(t, filepath.Join(t.TempDir(), "runtime.log"))
			_, cleanup, _, err := snapshotComposeArgsForStartPinned(t.Context(), rt, repo, file, "", data, tc.selected, false)
			if cleanup != nil {
				cleanup()
			}
			if tc.refused == "" {
				if err != nil {
					t.Fatalf("the start was refused for a source it does not mount: %v", err)
				}
				return
			}
			want := fmt.Sprintf("Service %s needs missing, which does not exist.", tc.refused)
			var missing *ServiceFilesMissing
			if !errors.As(err, &missing) || len(missing.Missing) != 1 || !strings.Contains(err.Error(), want) {
				t.Fatalf("start = %v\nwant %s", err, want)
			}
		})
	}
}

// A bind source that follows a link to nowhere cannot be compared with the file's other binds, so
// validation refuses the file when one of them is writable. The refusal names the service and the
// source as written, whichever side of the comparison it was on. With no writable bind nothing is
// compared: the file validates, and a start names the source as missing.
func TestValidateComposeNamesABindThatFollowsADanglingLink(t *testing.T) {
	for name, tc := range map[string]struct{ web, db, service, source string }{
		"the link itself":              {db: `"../gone:/data"`, service: "db", source: "../gone"},
		"a path under the link":        {db: `"../gone/sub:/data"`, service: "db", source: "../gone/sub"},
		"beside another writable bind": {web: `"../data:/srv"`, db: `"../gone:/data:ro"`, service: "db", source: "../gone"},
		"beside a read-only bind":      {web: `"../data:/srv:ro"`, db: `"../gone:/data"`, service: "db", source: "../gone"},
		"no writable bind":             {db: `"../gone:/data:ro"`},
	} {
		t.Run(name, func(t *testing.T) {
			repo, file := writeCompose(t, "services:\n  web:\n    image: nginx:1.29\n    volumes: ["+tc.web+"]\n  db:\n    image: postgres:18\n    volumes: ["+tc.db+"]\n")
			if err := os.Mkdir(filepath.Join(repo, "data"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(repo, "nowhere"), filepath.Join(repo, "gone")); err != nil {
				t.Fatal(err)
			}
			data, err := readValidatedCompose(file, repo, false)
			if tc.service == "" {
				if err != nil {
					t.Fatalf("validation = %v, want the file accepted", err)
				}
				if err := checkServiceBindSources(repo, file, data, nil); err == nil || !strings.Contains(err.Error(), "Service db needs gone, which does not exist.") {
					t.Fatalf("start check = %v, want the source named as missing", err)
				}
				return
			}
			want := fmt.Sprintf("service %q: bind mount %q follows a link whose target does not exist — create the target or remove the link", tc.service, tc.source)
			if err == nil || err.Error() != want {
				t.Fatalf("validation = %v\nwant %s", err, want)
			}
		})
	}
}

// repoBindSpelling places a path by the folder it is in, not by how it is spelled, and writes it the
// way a Compose file in that folder must: with a leading dot, or Compose reads a volume's name.
func TestRepoBindSpelling(t *testing.T) {
	repo, _, alias, _ := aliasedRepo(t)
	real, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	agent := filepath.Join(repo, ".agent")
	for _, tc := range []struct {
		composeDir, path, want string
	}{
		{agent, filepath.Join(real, "data"), "../data"},
		{agent, filepath.Join(alias, "data", "new"), "../data/new"}, // another name of the repo, as another letter case is
		{agent, filepath.Join(real, ".agent", "init.sql"), "./init.sql"},
		{agent, real, ".."},
		{repo, filepath.Join(real, "data"), "./data"},
		{repo, real, "."},
		{".agent", filepath.Join(real, "data"), filepath.Join(repo, "data")}, // no relative form
	} {
		if got, ok := repoBindSpelling(tc.composeDir, repo, real, tc.path); !ok || got != tc.want {
			t.Errorf("repoBindSpelling(%s, %s) = %q, %v; want %q", tc.composeDir, tc.path, got, ok, tc.want)
		}
	}
	if got, ok := repoBindSpelling(agent, repo, real, filepath.Dir(real)); ok {
		t.Errorf("a path outside the repo got the spelling %q", got)
	}
}

// On a disk that ignores letter case, a bind written in another case of the repository's own path is
// in the repository. Validation refuses it as before, and now names the spelling to use instead of
// calling it outside the repo.
func TestValidateComposeNamesTheSpellingOfABindInAnotherLetterCase(t *testing.T) {
	repo, file, _, _ := aliasedRepo(t)
	if !foldsCase(repo) {
		t.Skip("this disk keeps letter case")
	}
	upper := filepath.Join(filepath.Dir(repo), "REPO")
	for _, source := range []string{upper + "/data", "../../REPO/data"} {
		writeBindCompose(t, file, source, "")
		want := fmt.Sprintf(bindByAnotherPath, "db", source, "../data")
		if _, err := readValidatedCompose(file, repo, false); err == nil || err.Error() != want {
			t.Errorf("validation = %v\nwant %s", err, want)
		}
	}
	writeBindCompose(t, file, filepath.Dir(repo), "")
	if _, err := readValidatedCompose(file, repo, false); err == nil || !strings.Contains(err.Error(), "resolves outside the repo") {
		t.Errorf("a bind outside the repo = %v", err)
	}
}

func composeSnapshot(workspace, file string, data []byte, inspect bool) ([]byte, error) {
	return composeSourceSnapshot(workspace, file, data, inspect, nil)
}

func snapshotComposeArgsForStartData(workspace, file, owner string, data []byte, allowOutsideData bool, exposedRoots ...string) (args []string, cleanup func(), hidden []string, err error) {
	return snapshotComposeArgsForStartDataMode(nil, nil, workspace, file, owner, data, allowOutsideData, true, false, exposedRoots...)
}
