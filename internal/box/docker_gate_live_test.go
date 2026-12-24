//go:build boxruntimee2e

package box

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

// One cached launch borrows both slots and queues a third command. A
// task-equipped sibling must get the next opening even though it arrived last.
func TestDockerGateSiblingProgress(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	rt, err := runtime.Detect(os.Getenv("COOP_RUNTIME"))
	if err != nil {
		t.Fatal(err)
	}
	if !rt.IsDocker() {
		t.Skip("Docker helper channel")
	}
	cfg := &config.Config{ConfigDir: t.TempDir(), LocalDir: t.TempDir(), HomeInBox: "/home/node", Egress: "none", Cache: true, BaseImage: ManagedBaseRepository}
	PrepareRuntimeState(t, rt, cfg)
	ResolveBaseImage(cfg)
	if !ImageExists(rt, cfg.BaseImage) {
		t.Fatalf("build %s first", cfg.BaseImage)
	}
	repo, _ := gitrepo.NewCommitted(t)
	repo, err = filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	spec := RunSpec{Ctx: ctx, Image: cfg.BaseImage, Repo: repo, Workdir: "/workspace", Cache: true, Batch: true, Quiet: true}
	cache, _, err := projectCacheVolume(spec)
	if err != nil || rt.Silent("volume", "inspect", cache) {
		t.Fatalf("expected a new test cache: %v", err)
	}
	t.Cleanup(func() {
		if rt.Silent("volume", "inspect", cache) {
			if err := rt.RemoveVolume(context.Background(), cache); err != nil {
				t.Error(err)
			}
		}
	})
	docker, err := runtime.InspectDocker(ctx, rt)
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	channel := NewTaskChannelVolume()
	launch := func(server TaskToolServer, cmd string) <-chan error {
		done := make(chan error, 1)
		s, c := spec, *cfg
		s.TaskTools = server
		if server != nil {
			s.TaskChannelVolume = channel
		}
		s.Cmd = []string{"sh", "-ec", cmd}
		var output strings.Builder
		s.Stdout, s.Stderr = &output, &output
		go func() {
			code, err := Run(&c, rt, s)
			if err != nil || code != 0 {
				done <- fmt.Errorf("gate launch %d: %v %.700s", code, err, output.String())
			} else {
				done <- nil
			}
		}()
		return done
	}
	wait := func(path string, done <-chan error) {
		t.Helper()
		for {
			if _, err := os.Stat(filepath.Join(repo, path)); err == nil {
				return
			}
			select {
			case err := <-done:
				t.Fatalf("launch ended before %s: %v", path, err)
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", path)
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	first := launch(nil, `
test -S /coop/tasks/gate.sock
test ! -e /coop/tasks/mcp.sock
# Stop the outer helper while its child is running. The child must
# receive the signal before the lease can be used again.
coop-gate-slot sh -ec 'trap "touch /tmp/terminated; exit 0" TERM; touch /tmp/started; while :; do sleep 1; done' &
outer=$!
until test -f /tmp/started; do kill -0 "$outer"; sleep .1; done
kill -TERM "$outer"
wait "$outer" || :
test -f /tmp/terminated
coop-gate-slot coop-gate-slot sh -ec 'trap "" TERM; echo $$ > /tmp/nested; exec sleep 60' &
outer=$!
until test -s /tmp/nested; do kill -0 "$outer"; sleep .1; done
kill -TERM "$outer"
wait "$outer" || :
if kill -0 "$(cat /tmp/nested)" 2>/dev/null; then exit 4; fi
for marker in first second; do
 coop-gate-slot sh -ec 'touch "$1"; until test -f "release-$1"; do sleep .1; done' gate "$marker" &
done
until test -f first && test -f second; do sleep .1; done
coop-gate-slot sh -ec 'test -e sibling; touch last' 2>/tmp/queued &
third=$!
until grep -q Waiting /tmp/queued; do kill -0 "$third"; sleep .1; done
touch queued
wait "$third"
wait
`)
	wait("queued", first)
	second := launch(echoServer{}, `
test -S /coop/tasks/gate.sock
test -S /coop/tasks/mcp.sock
coop-gate-slot -- coop-gate-slot sh -ec 'test "$COOP_GATE_SLOT_HELD" = 1; test ! -e last; touch sibling; exit 17' 2>/tmp/queued &
cmd=$!
until grep -q Waiting /tmp/queued; do kill -0 "$cmd"; sleep .1; done
printf 'one\nstill here\n' | socat STDIO UNIX-CONNECT:/coop/tasks/mcp.sock | grep 'still here'
# The relay accepts an entire 4 MiB line while a gate lease waits.
node -e 'process.stdout.write("x".repeat(4*1024*1024)+"\n")' |
 socat -t 5 STDIO UNIX-CONNECT:/coop/tasks/mcp.sock |
 node -e 'const input = require("fs").readFileSync(0, "utf8"); if (JSON.parse(input).echo !== "x".repeat(4*1024*1024)) process.exit(1)'
touch relay-ready
until test -f relay-checked; do sleep .1; done
touch release-first
code=0
wait "$cmd" || code=$?
test "$code" = 17
touch release-second
`)
	wait("relay-ready", second)
	helper, present, err := docker.InspectContainer(ctx, runtime.DockerRef{Name: channel, Labels: map[string]string{LabelKey: LabelTaskChannel}})
	if err != nil || !present || !helper.State.Running {
		t.Errorf("task relay unavailable: present=%t err=%v", present, err)
	} else if helper.Memory != 512<<20 || helper.PidsLimit != 64 || !helper.ReadonlyRootfs || !strings.Contains(helper.Tmpfs["/tmp"], "size=16m") {
		t.Errorf("relay limits memory=%d pids=%d readonly=%t tmp=%q", helper.Memory, helper.PidsLimit, helper.ReadonlyRootfs, helper.Tmpfs["/tmp"])
	}
	if err := os.WriteFile(filepath.Join(repo, "relay-checked"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, done := range []<-chan error{second, first} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, "last")); err != nil {
		t.Fatal(err)
	}
	t.Log("two idle slots, later sibling first, 4 MiB task reply under relay limits, nested gate exit 17, original waiter resumed")
}
