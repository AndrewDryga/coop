package box

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func testDockerDefinition(t *testing.T, repo, file string, data []byte, names []string) string {
	t.Helper()
	def, err := testServiceCheckout(t, repo).dockerDefinition(nil, repo, file, data, names)
	if err != nil {
		t.Fatal(err)
	}
	return def
}

func testServiceCheckout(t *testing.T, repo string) serviceCheckout {
	t.Helper()
	c, err := identifyServiceCheckout(repo)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Simulate another checkout installed at the same path with identical Compose bytes.
func replaceServiceCheckout(t *testing.T, repo, compose string) {
	t.Helper()
	body, err := os.ReadFile(compose)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	old := filepath.Join(dir, "previous")
	if err := os.Rename(repo, old); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Rename(repo, filepath.Join(dir, "replacement")); err != nil {
			t.Error(err)
		}
		if err := os.Rename(old, repo); err != nil {
			t.Error(err)
		}
	})
	if err := os.MkdirAll(filepath.Dir(compose), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(compose, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

// openSessionDaemon is a Docker that remembers what a session started. The containers exist once the
// test says so, and carry whatever definition the start wrote in its label override.
type openSessionDaemon struct {
	calls, overrides, definition, inspectDB, inspectMigrate, config string
	rt                                                              runtime.Runtime
}

func newOpenSessionDaemon(t *testing.T) *openSessionDaemon {
	t.Helper()
	dir := t.TempDir()
	d := &openSessionDaemon{calls: filepath.Join(dir, "calls"), overrides: filepath.Join(dir, "overrides"),
		definition: filepath.Join(dir, "definition"), inspectDB: filepath.Join(dir, "inspect-db"), inspectMigrate: filepath.Join(dir, "inspect-migrate"), config: filepath.Join(dir, "config")}
	d.resolve(t, migrateOneShot)
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + strconv.Quote(d.calls) + "\n" +
		"prev=\n" +
		"for arg in \"$@\"; do\n" +
		"  case \"$prev:$arg\" in -f:*override-labels*) cat \"$arg\" >> " + strconv.Quote(d.overrides) + " ;; esac\n" +
		"  prev=$arg\n" +
		"done\n" +
		"def=$(cat " + strconv.Quote(d.definition) + " 2>/dev/null)\n" +
		"case \"$*\" in\n" +
		"  *'config --services'*) printf '%s\\n' migrate db ;;\n" +
		"  *'config --format json'*) cat " + strconv.Quote(d.config) + " ;;\n" +
		"  'ps -q -a'*\"label=" + serviceDefinitionLabel + "=${def:-none}\"*) case \"$*\" in\n" +
		"    *'service=db'*) test -s " + strconv.Quote(d.inspectDB) + " && printf '%s\\n' " + strings.Repeat("a", 64) + " ;;\n" +
		"    *'service=migrate'*) test -s " + strconv.Quote(d.inspectMigrate) + " && printf '%s\\n' " + strings.Repeat("b", 64) + " ;;\n" +
		"  esac ;;\n" +
		"  'ps -q -a --no-trunc --filter label=" + composeProjectLabel + "='*) case \"$*\" in *'--filter'*'--filter'*) exit 0 ;; esac\n" +
		"    if test -s " + strconv.Quote(d.inspectDB) + "; then printf '%s\\n' " + strings.Repeat("a", 64) + "; fi\n" +
		"    if test -s " + strconv.Quote(d.inspectMigrate) + "; then printf '%s\\n' " + strings.Repeat("b", 64) + "; fi ;;\n" +
		"  'inspect --format'*" + strings.Repeat("a", 64) + "*" + strings.Repeat("b", 64) + "*) cat " + strconv.Quote(d.inspectDB) + "; echo; cat " + strconv.Quote(d.inspectMigrate) + " ;;\n" +
		"  'inspect --format'*" + strings.Repeat("a", 64) + "*) cat " + strconv.Quote(d.inspectDB) + " ;;\n" +
		"  'inspect --format'*" + strings.Repeat("b", 64) + "*) cat " + strconv.Quote(d.inspectMigrate) + " ;;\n" +
		"esac\n"
	shim := filepath.Join(dir, "rt")
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d.rt = runtime.Runtime{Name: shim}
	return d
}

// migrateOneShot is the file as Compose resolves it, with db waiting for migrate to finish.
const migrateOneShot = `{"services":{"db":{"expose":["5432"],"depends_on":{"migrate":{"condition":"service_completed_successfully","required":true}}},"migrate":{}}}`

func (d *openSessionDaemon) resolve(t *testing.T, config string) {
	t.Helper()
	if err := os.WriteFile(d.config, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (d *openSessionDaemon) forgetCalls(t *testing.T) {
	t.Helper()
	if err := os.Remove(d.calls); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func (d *openSessionDaemon) called(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(d.calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

type openSessionContainer struct {
	id, status string
	exit       int
	health     string
	hostPort   int
}

func (d *openSessionDaemon) write(t *testing.T, path, service string, compose string, composeProject string, c openSessionContainer, definition string) {
	t.Helper()
	ports := "{}"
	if c.hostPort != 0 {
		ports = fmt.Sprintf(`{"5432/tcp":[{"HostIp":"127.0.0.1","HostPort":"%d"}]}`, c.hostPort)
	}
	body := fmt.Sprintf(`{"ID":"%s","Labels":{"%s":"%s","%s":"%s","%s":"%s","%s":"False","%s":"%s"},"Status":"%s","ExitCode":%d,"Running":%t,"Paused":false,"Healthcheck":%t,"Health":"%s","Ports":%s,"Networks":{}}`,
		c.id, composeProjectLabel, composeProject, composeWorkingDirLabel, filepath.Dir(compose), composeServiceLabel, service, composeOneoffLabel, serviceDefinitionLabel, definition,
		c.status, c.exit, c.status == "running", c.health != "", c.health, ports)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The order of an open session in a project with services: its own box starts them and labels them
// with what it started from. A later box then joins beside it, under the shared lock the running box
// holds. It runs no `up`, so it cannot restart a service that box uses, and it does not wait.
func TestAnOpenSessionsLaterBoxJoinsWhatItsFirstBoxStarted(t *testing.T) {
	repo, compose := writeCompose(t, "services:\n  db:\n    image: postgres:18\n    expose: [5432]\n  migrate:\n    image: app:1\n")
	const owner = "supervisor-one"
	session := RunSpec{Image: "i", Repo: repo, Cmd: []string{"true"}, Network: true, Batch: true, Quiet: true, ActivitySource: owner, SupervisorID: owner}
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open", AutoUp: true}
	d := newOpenSessionDaemon(t)

	// The session's own box finds nothing, starts everything, and leaves its label on what it started.
	if code, err := Run(cfg, d.rt, session); err != nil || code != 0 {
		t.Fatalf("first box: Run = %d, %v", code, err)
	}
	if calls := d.called(t); !strings.Contains(calls, "up -d --wait") {
		t.Fatalf("the first box started no services:\n%s", calls)
	}
	overrides, err := os.ReadFile(d.overrides)
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile(strconv.Quote(serviceDefinitionLabel)+`: "([0-9a-f]{64})"`).FindAllStringSubmatch(string(overrides), -1)
	if len(found) != 2 || found[0][1] != found[1][1] {
		t.Fatalf("each service wants one definition label:\n%s", overrides)
	}
	definition := found[0][1]

	composeProject := ComposeProjectFor(repo, owner)
	running := openSessionContainer{id: strings.Repeat("a", 64), status: "running", health: "healthy",
		hostPort: projectHostPort(repo, owner)}
	finished := openSessionContainer{id: strings.Repeat("b", 64), status: "exited"}
	arrange := func(t *testing.T, db, migrate openSessionContainer) {
		t.Helper()
		if err := os.WriteFile(d.definition, []byte(definition), 0o600); err != nil {
			t.Fatal(err)
		}
		d.write(t, d.inspectDB, "db", compose, composeProject, db, definition)
		d.write(t, d.inspectMigrate, "migrate", compose, composeProject, migrate, definition)
		d.forgetCalls(t)
	}
	// The running box's hold: only a box that never asks for the exclusive side gets past it.
	release := holdLaunchLock(t, repo)
	defer release()

	t.Run("replaced checkout", func(t *testing.T) {
		arrange(t, running, finished)
		replaceServiceCheckout(t, repo, compose)
		if _, ok := stackRunning(t.Context(), d.rt, repo, compose, owner, false); ok {
			t.Fatal("joined services of the previous checkout")
		}
	})

	t.Run("beside the running box", func(t *testing.T) {
		arrange(t, running, finished)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		spec := session
		spec.Ctx = ctx
		if code, err := Run(cfg, d.rt, spec); err != nil || code != 0 {
			t.Fatalf("later box: Run = %d, %v", code, err)
		}
		calls := d.called(t)
		if n := strings.Count(calls, " config "); n != 1 {
			t.Errorf("a join resolved the Compose file %d times, want once:\n%s", n, calls)
		}
		if strings.Contains(calls, " up ") || strings.Contains(calls, "--force-recreate") {
			t.Fatalf("a later box touched the running services:\n%s", calls)
		}
		if !strings.Contains(calls, "COOP_SERVICE_DB_URL=") || !strings.Contains(calls, "COOP_FORWARD=") {
			t.Fatalf("a later box was not told where its service is:\n%s", calls)
		}
	})

	// A step that says it never restarts is as finished as one another service waits for.
	t.Run("beside a step that never restarts", func(t *testing.T) {
		arrange(t, running, finished)
		d.resolve(t, `{"services":{"db":{"expose":["5432"]},"migrate":{"restart":"no"}}}`)
		t.Cleanup(func() { d.resolve(t, migrateOneShot) })
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		spec := session
		spec.Ctx = ctx
		if code, err := Run(cfg, d.rt, spec); err != nil || code != 0 {
			t.Fatalf("later box: Run = %d, %v", code, err)
		}
		if calls := d.called(t); strings.Contains(calls, " up ") {
			t.Fatalf("a later box touched the running services:\n%s", calls)
		}
	})

	// Anything but what the session started has to go the whole way, and that way waits for the lock
	// the running box holds: it never reaches `up` while a box uses the services.
	stopped := finished
	stopped.exit = 137
	sick := running
	sick.health = "unhealthy"
	moved := running
	moved.hostPort++
	for _, tc := range []struct {
		name        string
		db, migrate openSessionContainer
		spec        RunSpec
		editFile    bool
		config      string
	}{
		{name: "a service that stopped cleanly", db: running, migrate: finished, spec: session,
			config: `{"services":{"db":{"expose":["5432"]},"migrate":{}}}`},
		{name: "a service waited on only until it starts", db: running, migrate: finished, spec: session,
			config: `{"services":{"db":{"expose":["5432"],"depends_on":{"migrate":{"condition":"service_started","required":true}}},"migrate":{}}}`},
		{name: "a service that restarts on failure", db: running, migrate: finished, spec: session,
			config: `{"services":{"db":{"expose":["5432"]},"migrate":{"restart":"on-failure"}}}`},
		{name: "a service that went down", db: stopped, migrate: finished, spec: session},
		{name: "a service that is not healthy", db: sick, migrate: finished, spec: session},
		{name: "a one-shot step that failed", db: running, migrate: stopped, spec: session},
		{name: "a port it did not get", db: moved, migrate: finished, spec: session},
		{name: "a file edited since", db: running, migrate: finished, spec: session, editFile: true},
		{name: "not a session", db: running, migrate: finished, spec: RunSpec{Image: "i", Repo: repo, Cmd: []string{"true"}, Network: true, Batch: true, Quiet: true, ActivitySource: owner}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			arrange(t, tc.db, tc.migrate)
			if tc.config != "" {
				d.resolve(t, tc.config)
				t.Cleanup(func() { d.resolve(t, migrateOneShot) })
			}
			if tc.editFile {
				original, err := os.ReadFile(compose)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.WriteFile(compose, original, 0o644) })
				if err := os.WriteFile(compose, append(original, "# edited\n"...), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			spec := tc.spec
			spec.Ctx = ctx
			if _, err := Run(cfg, d.rt, spec); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Run ended with %v, want it still waiting for the lock", err)
			}
			if calls := d.called(t); strings.Contains(calls, " up ") {
				t.Fatalf("services restarted under a running box:\n%s", calls)
			}
		})
	}
}

// A cold box that would join goes on, whoever else holds the lock: it needs only the shared side. Anything
// that would take the whole way still waits, and so does a box while someone holds the exclusive side.
func TestAColdBoxThatWouldJoinIsNotPutOnHold(t *testing.T) {
	repo, compose := writeCompose(t, "services:\n  db:\n    image: postgres:18\n    expose: [5432]\n  migrate:\n    image: app:1\n")
	const owner = "supervisor-one"
	spec := RunSpec{Repo: repo, Workdir: repo, Network: true, SupervisorID: owner}
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open", AutoUp: true, Network: true}
	d := newOpenSessionDaemon(t)
	data, err := os.ReadFile(compose)
	if err != nil {
		t.Fatal(err)
	}
	definition := testDockerDefinition(t, repo, compose, data, []string{"db", "migrate"})
	if err := os.WriteFile(d.definition, []byte(definition), 0o600); err != nil {
		t.Fatal(err)
	}
	composeProject := ComposeProjectFor(repo, owner)
	d.write(t, d.inspectDB, "db", compose, composeProject, openSessionContainer{id: strings.Repeat("a", 64), status: "running", health: "healthy", hostPort: projectHostPort(repo, owner)}, definition)
	d.write(t, d.inspectMigrate, "migrate", compose, composeProject, openSessionContainer{id: strings.Repeat("b", 64), status: "exited"}, definition)
	readiness := func() error { return EditorUnfilteredBoxReadiness(t.Context(), cfg, d.rt, spec) }

	// Another session's box runs, which a box that has to start services would have to wait for.
	recordHolder(t, repo, forkspace.ExecutionSpec{Kind: forkspace.ExecutionACP, SourceID: "another session", Role: forkspace.ExecutionRoleActive})
	exclusive, err := forkspace.LockServiceLaunch(t.Context(), repo, true)
	if err != nil {
		t.Fatal(err)
	}
	var busy *ServiceLaunchBusy
	if err := readiness(); !errors.As(err, &busy) {
		t.Fatalf("while someone starts services, readiness = %v", err)
	}
	exclusive()
	release := holdLaunchLock(t, repo)
	defer release()
	if err := readiness(); err != nil {
		t.Fatalf("a box that would join was put on hold: %v", err)
	}
	if err := EditorServiceLaunchBusy(runtime.Runtime{}, spec); !errors.As(err, &busy) {
		t.Fatalf("a box already waiting for the exclusive side was told %v", err)
	}
	original := slices.Clone(data)
	if err := os.WriteFile(compose, append(data, "# edited\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := readiness(); !errors.As(err, &busy) {
		t.Fatalf("a box that cannot join any more was told %v", err)
	}
	if err := os.WriteFile(compose, original, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Only a session's services carry the definition: on a loop's, a comment edited in the file would
// recreate every one of them at the next `up`.
func TestOnlyASessionsStartLabelsItsDefinition(t *testing.T) {
	repo, _ := writeCompose(t, "services:\n  db:\n    image: postgres:18\n")
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Egress: "open", AutoUp: true}
	d := newOpenSessionDaemon(t)
	spec := RunSpec{Image: "i", Repo: repo, Cmd: []string{"true"}, Network: true, Batch: true, Quiet: true, RunID: "loop-one"}
	if code, err := Run(cfg, d.rt, spec); err != nil || code != 0 {
		t.Fatalf("Run = %d, %v", code, err)
	}
	overrides, err := os.ReadFile(d.overrides)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(overrides), serviceDefinitionLabel) || !strings.Contains(string(overrides), LabelKey) {
		t.Fatalf("a loop's labels:\n%s", overrides)
	}
}

func projectHostPort(repo, owner string) int {
	return project.HostPortFor(servicePortScope(repo, owner), "db:5432")
}

// A session keeps its running stack while the host saves source. The same Compose
// bytes can require different mounts after a private file appears or a grant changes.
func TestServiceJoinFollowsPrivateFiles(t *testing.T) {
	pinHome(t)
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo, _ := gitrepo.NewCommitted(t)
	compose := filepath.Join(repo, "compose.yml")
	writeRepoFile(t, compose, "services:\n  db:\n    image: app:1\n    depends_on: [migrate]\n    volumes: [./src:/work:ro]\n  migrate:\n    image: app:1\n")
	writeRepoFile(t, filepath.Join(repo, ".gitignore"), "src/.zed/user.json\n")
	source := filepath.Join(repo, "src", "main")
	writeRepoFile(t, source, "one")
	const owner = "supervisor-one"
	projectName := ComposeProjectFor(repo, owner)
	session := RunSpec{Repo: repo, ActivitySource: owner, SupervisorID: owner}
	d := newOpenSessionDaemon(t)
	digests, err := composeServiceDigests(compose, repo, false, []string{"db"})
	if err != nil {
		t.Fatal(err)
	}
	grants := serviceGrants(servicePolicy(t, "db"))
	approval := &networkstate.Approval{Services: digests}
	db := openSessionContainer{id: strings.Repeat("a", 64), status: "running", health: "healthy", hostPort: projectHostPort(repo, owner)}
	migrate := openSessionContainer{id: strings.Repeat("b", 64), status: "exited"}
	filtered := &filteredDaemonFixture{composeServices: map[string]string{"db": db.id, "migrate": migrate.id},
		extraNetworks: []runtime.DockerNetwork{{Name: projectName + "_filtered", Internal: true, IsolatedGateway: true,
			Subnets: []netip.Prefix{netip.MustParsePrefix("172.31.0.0/16")}, Gateways: []netip.Addr{netip.MustParseAddr("172.31.0.1")}}}}
	start := func() {
		t.Helper()
		data, err := os.ReadFile(compose)
		if err != nil {
			t.Fatal(err)
		}
		def := testDockerDefinition(t, repo, compose, data, []string{"db", "migrate"})
		filtered.serviceDefinition = def
		if err := os.WriteFile(d.definition, []byte(def), 0600); err != nil {
			t.Fatal(err)
		}
		d.write(t, d.inspectDB, "db", compose, projectName, db, def)
		d.write(t, d.inspectMigrate, "migrate", compose, projectName, migrate, def)
	}
	check := func(step string, want bool) {
		t.Helper()
		_, open := stackRunning(t.Context(), d.rt, repo, compose, owner, false)
		joined := sessionServicesRunning(t.Context(), filtered, d.rt, session, compose, approval, grants) != nil
		if open != want || joined != want {
			t.Errorf("%s: open/filtered joined %t/%t, want %t", step, open, joined, want)
		}
	}
	const name = "src/.zed/user.json"
	share := func(allow bool) {
		t.Helper()
		if err := ReviewIgnoredFileShare(t.Context(), repo, name, allow, func() bool { return true }); err != nil {
			t.Fatal(err)
		}
	}
	start()
	writeRepoFile(t, source, "two")
	check("ordinary save", true)
	writeRepoFile(t, filepath.Join(repo, name), "personal")
	check("new private file", false)
	start()
	check("covered", true)
	share(true)
	check("grant", false)
	start()
	check("shared", true)
	_, _, _, joining, err := resolveServiceBindings(t.Context(), filtered, d.rt, session, compose, approval, grants, nil, nil)
	if err != nil || joining == nil || joining.joinedIDs == nil {
		t.Fatalf("initial join failed: %v", err)
	}
	share(false)
	check("revocation", false)
	if err := joining.check(t.Context(), filtered, "", ""); err == nil || !strings.Contains(err.Error(), "file access changed") {
		t.Fatalf("revoked while joining: %v", err)
	}
	start()
	writeRepoFile(t, filepath.Join(repo, ".gitignore"), "src/.zed/user.json\nsrc/.absent\n")
	check("new rule for a missing name", false)
	writeRepoFile(t, filepath.Join(repo, "src/.coopignore"), "missing\n")
	start()
	check("same policy", true)
	writeRepoFile(t, filepath.Join(repo, "src/.coopignore"), "other\n")
	check("changed policy bytes", false)
}

func TestSessionJoinsPinApprovedServiceImages(t *testing.T) {
	t.Setenv(ServiceStateRootEnv, t.TempDir())
	repo, compose := writeCompose(t, "services:\n  app:\n    image: app:1\n    volumes: [../tls.key:/key:ro]\n  db:\n    image: db:1\n")
	writeRepoFile(t, filepath.Join(repo, "tls.key"), "fixture")
	data, err := os.ReadFile(compose)
	if err != nil {
		t.Fatal(err)
	}
	canonical, rel, anchor, key, err := serviceApprovalScope(repo, compose, data, true)
	if err != nil {
		t.Fatal(err)
	}
	root, err := serviceApprovalRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	approve := func(image string) {
		t.Helper()
		err := writeServiceApproval(root, key, ServiceApproval{Version: serviceApprovalVersion, Anchor: anchor, Digest: composeDigest(data), File: rel, Workspace: canonical, Paths: []string{"tls.key"}, Images: map[string]string{"app": image}})
		if err != nil {
			t.Fatal(err)
		}
	}
	checkout := testServiceCheckout(t, repo)
	names := []string{"app"}
	approve("sha256:" + strings.Repeat("a", 64))
	plans := &shadowPlans{}
	before, err := checkout.dockerDefinition(plans, repo, compose, data, names)
	if err != nil {
		t.Fatal(err)
	}
	// Apple checks again at admission while Docker keeps mounts and pins
	// together for the lifetime of one launch plan.
	review := &ServiceStartReview{workspace: repo, file: compose, data: data, images: plans.approval(repo, compose, data).Images}
	ctx := context.WithValue(t.Context(), shadowPlansKey{}, plans)
	apple := runtime.Runtime{Name: "container"}
	if err := review.verify(ctx, apple, repo, compose, data); err != nil {
		t.Fatal(err)
	}
	approve("sha256:" + strings.Repeat("b", 64))
	if err := review.verify(ctx, apple, repo, compose, data); err == nil || !strings.Contains(err.Error(), "image approval changed") {
		t.Fatalf("Apple reused a stale approval: %v", err)
	}
	if current, err := checkout.dockerDefinition(plans, repo, compose, data, names); err != nil || current != before {
		t.Fatalf("one launch used two approvals: %v", err)
	}
	if testDockerDefinition(t, repo, compose, data, names) == before {
		t.Error("new launch accepted old image")
	}
	if db := []string{"db"}; testDockerDefinition(t, repo, compose, data, db) != checkout.definition(data, db) {
		t.Error("unrelated service required a restart")
	}
}

func TestServiceJoinFollowsOutsideWorktrees(t *testing.T) {
	pinHome(t)
	repo, git := gitSettingsProject(t)
	compose := filepath.Join(repo, "compose.yml")
	const data = "services:\n  app:\n    image: app:1\n    volumes: [.:/work]\n  db:\n    image: db:1\n    volumes: [./src:/src]\n"
	writeRepoFile(t, compose, data)
	writeRepoFile(t, filepath.Join(repo, "src/main"), "one")
	label := func(service string) string {
		return testDockerDefinition(t, repo, compose, []byte(data), []string{service})
	}
	app, db := label("app"), label("db")
	git("worktree", "add", "-q", "--detach", filepath.Join(repo, "scratch"))
	if label("app") != app {
		t.Error("in-project worktree restarted the service")
	}
	git("worktree", "add", "-q", "--detach", filepath.Join(t.TempDir(), "side"))
	current := label("app")
	if current == app || label("db") != db {
		t.Error("only the service with the Git mount needs the new rule")
	}
	writeRepoFile(t, filepath.Join(repo, ".git/worktrees/side/MERGE_MSG"), "message")
	if label("app") != current {
		t.Error("host operation restarted the service")
	}
}
