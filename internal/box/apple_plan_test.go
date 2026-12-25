package box

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/runtime"
	"go.yaml.in/yaml/v3"
)

func TestAppleServicePlan(t *testing.T) {
	const body = "services:\n  app:\n    image: alpine\n    command: [sh, -c, 'echo hello']\n    depends_on: {db: {condition: service_healthy}}\n    environment: ['EMPTY=', 'ESC=$$literal']\n  db:\n    image: postgres\n    healthcheck: {test: [CMD, pg_isready]}\n"
	var doc composeDoc
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatal(err)
	}
	steps, err := appleSteps(doc, []string{"app"})
	if err != nil || len(steps) != 2 || steps[0].name != "db" || steps[1].name != "app" {
		t.Fatalf("dependency ordering: %v", err)
	}
	if !slices.Equal(steps[1].env, []string{"EMPTY=", "ESC=$literal"}) || !slices.Equal(steps[1].cmd, []string{"sh", "-c", "echo hello"}) {
		t.Fatal("lost literal assignments or command arguments")
	}
	db := doc.Services["db"]
	db.Healthcheck = nil
	doc.Services["db"] = db
	if _, err = appleSteps(doc, nil); err == nil {
		t.Fatal("missing required health probe")
	}
	db.DependsOn = []any{"app"}
	doc.Services["db"] = db
	if _, err = appleSteps(doc, nil); err == nil {
		t.Fatal("dependency cycle accepted")
	}
	for _, env := range []any{[]any{"PATH"}, []any{"FOO=x\nPATH=bad"}, map[string]any{"VAR": nil}} {
		if _, err := appleValues(env); err == nil {
			t.Fatal("implicit or injected environment accepted")
		}
	}
}

func TestAppleCompletionAndResourcePlan(t *testing.T) {
	var doc composeDoc
	if err := yaml.Unmarshal([]byte(`services:
  migrate:
    image: alpine
    command: ["sh","-c","exit 0"]
  web:
    image: alpine
    depends_on:
      migrate: {condition: service_completed_successfully}
`), &doc); err != nil {
		t.Fatal(err)
	}
	steps, err := appleSteps(doc, []string{"web"})
	if err != nil || len(steps) != 2 || steps[0].name != "migrate" || !steps[0].complete || steps[1].complete {
		t.Fatalf("one-shot plan: %+v %v", steps, err)
	}
	if got := appleVMResources("128m", "0.5"); !slices.Equal(got, []string{"--memory", "256M", "--cpus", "1"}) {
		t.Fatalf("VM envelope: %q", got)
	}
}

func TestAppleAliasesRespectPinnedHosts(t *testing.T) {
	for _, hosts := range []map[string]string{
		{"Localhost.": "10.0.0.2"},
		{"Agent.EXAMPLE": "10.0.0.2", "agent.example.": "127.0.0.1"},
	} {
		if _, err := appleHosts(t.TempDir(), hosts); err == nil {
			t.Fatal("ambiguous routing accepted")
		}
	}
}

func TestAppleVolumeReplacementWhileCreatingAnother(t *testing.T) {
	prior := runtime.NamedVolumeIdentity{Name: "a", CreatedAt: "first"}
	added := runtime.NamedVolumeIdentity{Name: "b", CreatedAt: "second"}
	before := ServiceVolumeBinding{DaemonID: "runtime", Objects: []runtime.NamedVolumeIdentity{prior}}
	after := ServiceVolumeBinding{DaemonID: "runtime", Objects: []runtime.NamedVolumeIdentity{added, prior}}
	if !preservesReviewedVolumes(before, after, []string{"b"}) {
		t.Fatal("new volume refused")
	}
	after.Objects[1].CreatedAt = "third"
	if preservesReviewedVolumes(before, after, []string{"b"}) {
		t.Fatal("existing volume replacement accepted")
	}
}

func TestAppleServiceLifecycle(t *testing.T) {
	for _, policy := range []string{"always", "unless-stopped", "on-failure", "on-failure:2", "no"} {
		p := appleStep{name: "web", service: serviceSpec{Image: "web", Restart: policy, StopGracePeriod: "1200ms"}}
		if err := p.plan(); err != nil || p.stopSeconds != 2 {
			t.Fatalf("restart %q: seconds=%d err=%v", policy, p.stopSeconds, err)
		}
	}
	for _, invalid := range []serviceSpec{
		{Restart: "forever"}, {Restart: "on-failure:-1"}, {Restart: "on-failure:"}, {StopGracePeriod: "-1s"}, {StopGracePeriod: "soon"},
	} {
		invalid.Image = "test"
		if err := (&appleStep{name: "db", service: invalid}).plan(); err == nil {
			t.Fatalf("accepted invalid service %+v", invalid)
		}
	}
}

func TestAppleComposeOptions(t *testing.T) {
	var doc composeDoc
	if err := yaml.Unmarshal([]byte(`services:
  web:
    image: web
    depends_on:
      db: {condition: service_healthy, restart: true}
      extra: {condition: service_started, required: false}
  db:
    image: db
    healthcheck: {test: [CMD, ready], start_period: 20s, start_interval: 2s}
  extra:
    image: extra
    profiles: [opt]
`), &doc); err != nil {
		t.Fatal(err)
	}
	steps, err := appleSteps(doc, nil)
	if err != nil || len(steps) != 2 {
		t.Fatalf("optional profile: %v %v", steps, err)
	}
	db, web := steps[0], steps[1]
	if db.delay(0) != 2*time.Second || db.delay(19*time.Second) != time.Second || db.delay(20*time.Second) != 30*time.Second {
		t.Fatal("bad startup cadence")
	}
	if len(web.deps) != 1 || !web.deps["db"].Required || !web.deps["db"].Restart {
		t.Fatal(web.deps)
	}
	a := appleStack{instances: map[string]string{"db": "first"}, hosts: map[string]string{"db": "10.0.0.2"}}
	before := a.stepHash(web, "web")
	a.instances["db"] = "second"
	if a.stepHash(web, "web") == before {
		t.Fatal("same-IP replacement was ignored")
	}
	web.deps["db"] = appleDependency{Condition: "service_healthy", Required: true}
	before = a.stepHash(web, "web")
	a.instances["db"] = "third"
	if a.stepHash(web, "web") != before {
		t.Fatal("unexpected restart")
	}
	a.hosts["db"] = "10.0.0.3"
	if a.stepHash(web, "web") == before {
		t.Fatal("stale static address")
	}
	steps, err = appleSteps(doc, []string{"web", "extra"})
	if err != nil || len(steps) != 3 {
		t.Fatalf("explicit selection: %v %v", steps, err)
	}
	delete(doc.Services, "extra")
	if _, err := appleSteps(doc, nil); err == nil {
		t.Fatal("undeclared optional dependency")
	}
	for key, value := range map[string]any{"restart": "true", "required": 0, "typo": true} {
		if _, err := appleEdge(map[string]any{"condition": "service_started", key: value}); err == nil {
			t.Fatalf("accepted %s", key)
		}
	}
	for _, duration := range []string{"no", "0s", "-3s"} {
		if err := db.health(map[string]any{"test": "true", "start_interval": duration}); err == nil {
			t.Fatal(duration)
		}
	}
}

func TestAppleServiceSourceShares(t *testing.T) {
	host, private := realPath(t, t.TempDir()), realPath(t, t.TempDir())
	putHostFile(t, host, "src/main", "source", 0644)
	putHostFile(t, host, "data", "seed", 0644)
	putHostFile(t, private, "tree/src/main", "source", 0644)
	stack := appleStack{workspace: host, file: filepath.Join(host, "compose.yml"), dir: t.TempDir(), view: &serviceView{dir: private}}
	if err := yaml.Unmarshal([]byte("services:\n  app:\n    image: alpine\n    volumes: ['./src:/app', './data:/seed:ro']\n"), &stack.doc); err != nil {
		t.Fatal(err)
	}
	step := appleStep{name: "app", service: stack.doc.Services["app"]}
	var entries []runtime.AppleSubpath
	args, binds, err := stack.mounts(t.Context(), step, &entries)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || !entries[0].Private || entries[0].ReadOnly || entries[1].Private || !entries[1].ReadOnly ||
		len(binds) != 2 || binds[0].Source != stack.view.workspace() || binds[1].Source != host ||
		!slices.Contains(args, stack.view.workspace()+":"+runtime.AppleServiceSource) || !slices.Contains(args, host+":"+runtime.AppleWorkspace+":ro") {
		t.Fatalf("entries %+v roots %+v args %q", entries, binds, args)
	}
	if !appleReservedTarget(runtime.AppleServiceSource+"/src") || !appleReservedTarget("/run") {
		t.Fatal("workspace target not reserved")
	}
	got, err := stack.protection("app", nil)
	if err != nil || got == "" {
		t.Fatalf("protection: %v", err)
	}
	stack.view.Policy = "changed"
	if next, err := stack.protection("app", nil); err != nil || next == got {
		t.Fatalf("source permission changes must renew admission: %v", err)
	}
	if _, err := stack.protection("app", &appleAdmission{}); err == nil {
		t.Fatal("missing admission accepted")
	}
}
