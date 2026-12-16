package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/processidentity"
)

func TestDesktopInterruptedComposeRecordsPartialStart(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	repo := serviceProject(t)
	file := filepath.Join(repo, ".agent", "compose.yml")
	mark := filepath.Join(t.TempDir(), "started")
	id := strings.Repeat("b", 64)
	rt := composeShim{services: []string{"db"}, arms: `
  *" up "*) : > '` + mark + `'; echo starting; exec sleep 30 ;;
  *"ps -q -a"*) if test -f '` + mark + `'; then echo '` + id + `'; fi ;;
  *"inspect --format"*) echo '{"ID":"` + id + `","Labels":{"com.docker.compose.project":"` + box.ComposeProject(repo) + `","com.docker.compose.service":"db","com.docker.compose.project.working_dir":"` + filepath.Dir(file) + `","com.docker.compose.oneoff":"False"},"Status":"running","StartedAt":"new","Running":true,"Paused":false,"Healthcheck":false,"Health":"","Ports":{},"Networks":{}}' ;;
`}.build(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var seen []box.StartedService
	start, err := box.LockComposeStart(box.TrackServiceStarts(ctx, func(s box.StartedService) { seen = append(seen, s) }), rt, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer start.Release()
	review, err := start.Review(file, false)
	if err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	go func() {
		var b [1]byte
		if _, err := r.Read(b[:]); err == nil {
			cancel()
		}
		_, _ = io.Copy(io.Discard, r)
	}()
	if _, err := start.Up(file, review, w, io.Discard); err == nil || ctx.Err() == nil {
		t.Fatalf("expected an interrupted Compose start, got %v (context %v)", err, ctx.Err())
	}
	if len(seen) != 1 || seen[0].ID != id || seen[0].StartedAt != "new" {
		t.Fatalf("partial start was lost: %+v", seen)
	}
}

func TestDesktopQuitStopsOnlyTheRegisteredServer(t *testing.T) {
	consumer, repo := approvedPair(t, "    start: auto\n")
	owned := runningProducer(t, consumer, repo, nil, true, time.Now())
	other := runningProducer(t, consumer, repo, nil, false, time.Now())
	rt := recordingRuntime(t, filepath.Join(t.TempDir(), "runtime.log"))
	pid := owned.Process.Pid
	launch := desktopStart{Repo: repo, Runtime: rt.Name, PID: pid, Start: processidentity.StartToken(pid)}
	life, quit := io.Pipe()
	events, writer := io.Pipe()
	defer quit.Close()
	defer writer.Close()
	done := make(chan int, 1)
	go func() { done <- watchDesktopLaunch(life, strings.NewReader(""), events) }()
	if err := json.NewEncoder(writer).Encode(launch); err != nil {
		t.Fatal(err)
	}
	if !alive(owned) {
		t.Fatal("the launch stopped while the app was open")
	}
	quit.Close()
	deadline := time.Now().Add(5 * time.Second)
	for alive(owned) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	writer.Close()
	select {
	case code := <-done:
		if code != 0 || alive(owned) || !alive(other) {
			t.Fatalf("exit %d, started here alive %t, independent alive %t", code, alive(owned), alive(other))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("desktop cleanup did not finish")
	}
	if left, err := box.StartedProducers(consumer); err != nil || len(left) != 0 {
		t.Fatalf("stale dependency owner: %+v, %v", left, err)
	}
}

func TestDesktopQuitKeepsSharedOrReplacedServer(t *testing.T) {
	consumer, repo := approvedPair(t, "    start: auto\n")
	server := runningProducer(t, consumer, repo, nil, true, time.Now())
	rt := recordingRuntime(t, filepath.Join(t.TempDir(), "runtime.log"))
	pid := server.Process.Pid
	p := desktopProject{desktopStart: desktopStart{Repo: repo, Runtime: rt.Name, PID: pid, Start: processidentity.StartToken(pid)}}
	for _, path := range []string{consumer, repo} {
		run, err := forkspace.BeginExecution(path, forkspace.ExecutionSpec{Kind: forkspace.ExecutionLocalLoop, Workspace: path})
		if err != nil {
			t.Fatal(err)
		}
		if p.stop(t.Context()) || !alive(server) {
			t.Fatalf("ignored a live box in %s", path)
		}
		if err := forkspace.EndExecution(path, run); err != nil {
			t.Fatal(err)
		}
	}
	p.Start = "not-the-registered-start"
	p.stop(t.Context())
	if !alive(server) {
		t.Fatal("stopped a process with a different start token")
	}
	if left, err := box.StartedProducers(consumer); err != nil || len(left) != 1 {
		t.Fatalf("dropped the replacement's record: %+v, %v", left, err)
	}
}

func TestDesktopQuitSkipsRestartedComposeService(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := initRepo(t)
	log := filepath.Join(t.TempDir(), "docker.log")
	id := strings.Repeat("a", 64)
	project := box.ComposeProject(repo)
	rt := composeShim{log: log, arms: `
  *"ps -q -a"*) echo '` + id + `' ;;
  *"inspect --format"*) echo '{"ID":"` + id + `","Labels":{"com.docker.compose.project":"` + project + `","com.docker.compose.service":"db","com.docker.compose.project.working_dir":"` + repo + `","com.docker.compose.oneoff":"False"},"Status":"running","StartedAt":"later","Running":true,"Paused":false,"Healthcheck":false,"Health":"","Ports":{},"Networks":{}}' ;;
`}.build(t)
	bound, err := rt.FreezeCompose(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	endpoint, daemon := bound.ComposeBinding()
	start := box.StartedService{Repo: repo, Directory: repo, Name: "db", ID: id, StartedAt: "earlier", Endpoint: endpoint, Daemon: daemon}
	for _, when := range []string{"earlier", "later"} {
		start.StartedAt = when
		if err := box.StopStartedServices(t.Context(), rt, repo, []box.StartedService{start}); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(log)
		if err != nil || strings.Contains(string(data), " stop "+id) != (when == "later") || strings.Contains(string(data), " down ") {
			t.Fatalf("cleanup for %s: %s, %v", when, data, err)
		}
	}
}
