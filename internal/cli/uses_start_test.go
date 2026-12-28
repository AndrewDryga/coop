package cli

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

func TestLogTailCountsBlankLinesAndEscapesOnlyRetainedOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	if err := os.WriteFile(path, []byte("older\nfirst\r\n\nlast\xff\n\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for n, want := range map[int]string{0: "", 1: "last?", 2: "\nlast?", 3: "first\\u000D\n\nlast?", 20: "older\nfirst\\u000D\n\nlast?"} {
		if got := logTail(path, n); got != want {
			t.Errorf("last %d lines = %q, want %q", n, got, want)
		}
	}
}

// approvedPair is usesPair with the consumer's dependencies approved and start: auto.
func approvedPair(t *testing.T, extra string) (consumer, producer string) {
	t.Helper()
	consumer, producer = usesPair(t, webUsesAPI+extra)
	review, err := box.ReviewUses(context.Background(), consumer, mustLoad(t, consumer))
	if err != nil {
		t.Fatal(err)
	}
	if err := review.Approve(); err != nil {
		t.Fatal(err)
	}
	return consumer, producer
}

// fakeProducer makes `coop up --serve` in the producer the shell script. started closes at the
// first start, so a test can open the producer's ports only once startUses has chosen to start it.
func fakeProducer(t *testing.T, script string) (dirs *[]string, started <-chan struct{}) {
	t.Helper()
	dirs = new([]string)
	start := make(chan struct{})
	var once sync.Once
	old := usesProducerCommand
	usesProducerCommand = func(path string) (*exec.Cmd, error) {
		*dirs = append(*dirs, path)
		once.Do(func() { close(start) })
		cmd := exec.Command("sh", "-c", script)
		cmd.Dir = path
		return cmd, nil
	}
	t.Cleanup(func() { usesProducerCommand = old })
	return dirs, start
}

// shortReadyWait sets the ready timeout, and the quiet period and upper bound past it.
func shortReadyWait(t *testing.T, timeout, quiet, limit time.Duration) {
	t.Helper()
	oldTimeout, oldQuiet, oldLimit, oldPoll := usesReadyTimeout, usesQuietPeriod, usesReadyLimit, usesReadyPoll
	usesReadyTimeout, usesQuietPeriod, usesReadyLimit, usesReadyPoll = timeout, quiet, limit, 20*time.Millisecond
	t.Cleanup(func() {
		usesReadyTimeout, usesQuietPeriod, usesReadyLimit, usesReadyPoll = oldTimeout, oldQuiet, oldLimit, oldPoll
	})
}

// killStarted kills every producer the consumer's coop up recorded, at the end of the test.
func killStarted(t *testing.T, consumer string) {
	t.Helper()
	t.Cleanup(func() {
		started, _ := box.StartedProducers(consumer)
		for _, s := range started {
			_ = syscall.Kill(-s.PID, syscall.SIGKILL)
		}
	})
}

// launched is a producer script's line that says its dev server started, as its box's start does.
const launched = `touch "$COOP_USES_LAUNCHED"; `

// listenAfterStart opens the producer's host ports as its dev server would, delay after the fake
// producer starts.
func listenAfterStart(t *testing.T, started <-chan struct{}, delay time.Duration, ports ...int) {
	t.Helper()
	go func() {
		select {
		case <-started:
		case <-t.Context().Done():
			return
		}
		select {
		case <-time.After(delay):
		case <-t.Context().Done():
			return
		}
		listen(t, ports...)
	}()
}

// listen opens the producer's host ports as its dev server would.
func listen(t *testing.T, ports ...int) {
	t.Helper()
	for _, port := range ports {
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			t.Errorf("listen on %d: %v", port, err)
			return
		}
		t.Cleanup(func() { l.Close() })
		go func() {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				conn.Close()
			}
		}()
	}
}

// A project whose only setup is its uses: dependencies has no services of its own: coop up starts
// the producers and succeeds, as immersive-web does with immersive-server. A project with neither
// still refuses (TestUpServeRunsWithoutServices).
func TestUpWithOnlyUsesStartsTheProducersAndSucceeds(t *testing.T) {
	consumer, producer, hostPorts := tcpPair(t)
	dirs, launch := fakeProducer(t, "exec sleep 30")
	shortReadyWait(t, 5*time.Second, 5*time.Second, 5*time.Second)
	listenAfterStart(t, launch, 0, hostPorts...)
	a := &app{cfg: &config.Config{RepoOverride: consumer}}
	var code int
	out := captureTerminal(t, func() { code, _ = a.cmdUp(nil) })
	if code != 0 || len(*dirs) != 1 || (*dirs)[0] != producer || strings.Contains(out, "No services are configured") {
		t.Fatalf("coop up with only uses: = %d, started in %v:\n%s", code, *dirs, out)
	}
}

func TestStartUsesStartsAnAutoProducerAndWaitsForItsPorts(t *testing.T) {
	consumer, producer, hostPorts := tcpPair(t)
	dirs, launch := fakeProducer(t, "exec sleep 30")
	shortReadyWait(t, 5*time.Second, 5*time.Second, 5*time.Second)
	listenAfterStart(t, launch, 0, hostPorts...)
	if err := (&app{}).startUses(context.Background(), consumer, mustLoad(t, consumer)); err != nil {
		t.Fatal(err)
	}
	if len(*dirs) != 1 || (*dirs)[0] != producer {
		t.Fatalf("started in %v, want %s", *dirs, producer)
	}
	started, err := box.StartedProducers(consumer)
	if err != nil || len(started) != 1 || started[0].Path != producer || started[0].Start == "" || processidentity.StartToken(started[0].PID) != started[0].Start {
		t.Fatalf("recorded %+v, %v", started, err)
	}
	// Running already: a second coop up starts nothing.
	if err := (&app{}).startUses(context.Background(), consumer, mustLoad(t, consumer)); err != nil || len(*dirs) != 1 {
		t.Fatalf("second start = %v, started %d times", err, len(*dirs))
	}
	// coop down --with-deps stops it and runs coop down in its checkout.
	var downIn []string
	oldChild := serveChildCommand
	serveChildCommand = func(args ...string) (*exec.Cmd, error) {
		downIn = append(downIn, strings.Join(args, " "))
		return exec.Command("true"), nil
	}
	t.Cleanup(func() { serveChildCommand = oldChild })
	if err := (&app{}).stopStartedProducers(consumer); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for processidentity.StartToken(started[0].PID) == started[0].Start && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if processidentity.StartToken(started[0].PID) == started[0].Start {
		t.Error("coop down --with-deps left the producer running")
	}
	if left, _ := box.StartedProducers(consumer); len(left) != 0 || len(downIn) != 1 || downIn[0] != "down" {
		t.Errorf("after --with-deps: records %+v, children %v", left, downIn)
	}
}

// Without a terminal, the producer's output still shows
// while coop up waits: each new latest line of its log is a line of coop up's output, once.
func TestStartUsesPrintsTheProducersProgressWithoutATerminal(t *testing.T) {
	consumer, _, hostPorts := tcpPair(t)
	_, launch := fakeProducer(t, "echo 'Pulling images'; sleep 0.3; echo 'Building api'; exec sleep 30")
	shortReadyWait(t, 5*time.Second, 5*time.Second, 5*time.Second)
	listenAfterStart(t, launch, 900*time.Millisecond, hostPorts...)
	var err error
	out := captureStderr(t, func() { err = (&app{}).startUses(context.Background(), consumer, mustLoad(t, consumer)) })
	if err != nil {
		t.Fatal(err)
	}
	pulling, building := strings.Index(out, "  uses.api: Pulling images\n"), strings.Index(out, "  uses.api: Building api\n")
	if !strings.Contains(out, "Starting uses.api in ") || pulling < 0 || building < pulling || strings.Count(out, "Building api") != 1 {
		t.Fatalf("coop up without a terminal printed:\n%s", out)
	}
}

func TestStartUsesFailuresNameTheFix(t *testing.T) {
	t.Run("not approved", func(t *testing.T) {
		consumer, _ := usesPair(t, webUsesAPI+"    start: auto\n")
		fakeProducer(t, "exit 0")
		err := (&app{}).startUses(context.Background(), consumer, mustLoad(t, consumer))
		if err == nil || !strings.Contains(err.Error(), "have not been approved") || !strings.Contains(err.Error(), "coop approve") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("the producer stops before it is ready", func(t *testing.T) {
		consumer, producer := approvedPair(t, "    start: auto\n")
		fakeProducer(t, "echo 'The network rules are not approved yet'; exit 1")
		shortReadyWait(t, 5*time.Second, 5*time.Second, 5*time.Second)
		err := (&app{}).startUses(context.Background(), consumer, mustLoad(t, consumer))
		if err == nil || !strings.Contains(err.Error(), "stopped before it was ready") || !strings.Contains(err.Error(), "are not approved yet") || !strings.Contains(err.Error(), "cd "+producer+" && coop up --serve") {
			t.Fatalf("err = %v", err)
		}
		if started, _ := box.StartedProducers(consumer); len(started) != 0 {
			t.Errorf("a producer that stopped stays recorded: %+v", started)
		}
	})
	t.Run("a quiet producer fails with its log", func(t *testing.T) {
		consumer, _ := approvedPair(t, "    start: auto\n")
		killStarted(t, consumer)
		fakeProducer(t, launched+"echo migrating; exec sleep 30")
		shortReadyWait(t, 100*time.Millisecond, 200*time.Millisecond, 5*time.Second)
		begun := time.Now()
		err := (&app{}).startUses(context.Background(), consumer, mustLoad(t, consumer))
		if err == nil || !strings.Contains(err.Error(), "has written nothing for") || !strings.Contains(err.Error(), "migrating") {
			t.Fatalf("err = %v", err)
		}
		if took := time.Since(begun); took > 2*time.Second {
			t.Errorf("a quiet producer failed after %s, not after its quiet period", took)
		}
	})
	t.Run("the upper bound ends a busy wait", func(t *testing.T) {
		consumer, _ := approvedPair(t, "    start: auto\n")
		killStarted(t, consumer)
		fakeProducer(t, launched+"while :; do echo migrating; sleep 0.05; done")
		shortReadyWait(t, 100*time.Millisecond, time.Second, 300*time.Millisecond)
		err := (&app{}).startUses(context.Background(), consumer, mustLoad(t, consumer))
		if err == nil || !strings.Contains(err.Error(), "after co:op started it") || !strings.Contains(err.Error(), "migrating") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("start: never is only reported", func(t *testing.T) {
		consumer, _ := approvedPair(t, "")
		dirs, _ := fakeProducer(t, "exit 1")
		if err := (&app{}).startUses(context.Background(), consumer, mustLoad(t, consumer)); err != nil || len(*dirs) != 0 {
			t.Fatalf("start: never = %v, started %v", err, *dirs)
		}
	})
	t.Run("a start cycle", func(t *testing.T) {
		consumer, producer := approvedPair(t, "    start: auto\n")
		git(t, consumer, "remote", "add", "origin", "https://github.com/acme/web")
		writeProjectYAML(t, producer, "serve:\n  ports: [{port: 5173, name: api}, 9000]\nprovides:\n  realm: dev\n  base: x\nuses:\n  web:\n    repo: github.com/acme/web\n    path: ../web\n    start: auto\n")
		review, _ := box.ReviewUses(context.Background(), consumer, mustLoad(t, consumer))
		_ = review.Approve()
		dirs, _ := fakeProducer(t, "exit 1")
		err := (&app{}).startUses(context.Background(), consumer, mustLoad(t, consumer))
		if err == nil || !strings.Contains(err.Error(), "forms a cycle: web → api → web") || len(*dirs) != 0 {
			t.Fatalf("cycle = %v, started %v", err, *dirs)
		}
	})
}

// coop down in the producer, which is what the desktop's Stop services runs there, stops the
// coop up --serve a consumer's coop up started for its uses: and drops the consumer's record. A
// session a person started in the producer has no record and keeps running.
func TestDownInTheProducerStopsTheServeUsesStarted(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	consumer, producer, hostPorts := tcpPair(t)
	_, launch := fakeProducer(t, "exec sleep 30")
	shortReadyWait(t, 5*time.Second, 5*time.Second, 5*time.Second)
	listenAfterStart(t, launch, 0, hostPorts...)
	if err := (&app{}).startUses(context.Background(), consumer, mustLoad(t, consumer)); err != nil {
		t.Fatal(err)
	}
	started, err := box.StartedProducers(consumer)
	if err != nil || len(started) != 1 {
		t.Fatalf("recorded %+v, %v", started, err)
	}
	person := exec.Command("sleep", "30")
	person.Dir = producer
	person.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := person.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = person.Wait() }()
	t.Cleanup(func() { _ = syscall.Kill(-person.Process.Pid, syscall.SIGKILL) })

	a := &app{cfg: &config.Config{RepoOverride: producer}, rt: composeShim{}.build(t), rtSet: true}
	var code int
	out := captureTerminal(t, func() { code, err = a.cmdDown(nil) })
	if code != 0 || err != nil {
		t.Fatalf("coop down in the producer = (%d, %v):\n%s", code, err, out)
	}
	deadline := time.Now().Add(2 * time.Second)
	for processidentity.StartToken(started[0].PID) == started[0].Start && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if processidentity.StartToken(started[0].PID) == started[0].Start {
		t.Errorf("coop down in the producer left the serve uses: started running:\n%s", out)
	}
	if left, _ := box.StartedProducers(consumer); len(left) != 0 {
		t.Errorf("the consumer still records %+v", left)
	}
	if !alive(person) {
		t.Error("coop down in the producer stopped a session a person started")
	}
	if !strings.Contains(out, "Stopping uses.api in ") {
		t.Errorf("coop down did not say what it stopped:\n%s", out)
	}
}

// A producer the record names but that is no longer the process coop up started is not signalled.
func TestStopStartedProducersSparesAReusedPID(t *testing.T) {
	consumer, producer := approvedPair(t, "")
	sleeper := exec.Command("sleep", "30")
	sleeper.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-sleeper.Process.Pid, syscall.SIGKILL); _ = sleeper.Wait() })
	if err := box.RecordStartedProducer(consumer, box.StartedProducer{Name: "api", Path: producer, PID: sleeper.Process.Pid, Start: "not-its-start"}); err != nil {
		t.Fatal(err)
	}
	oldChild := serveChildCommand
	serveChildCommand = func(...string) (*exec.Cmd, error) { return exec.Command("true"), nil }
	t.Cleanup(func() { serveChildCommand = oldChild })
	if err := (&app{}).stopStartedProducers(consumer); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(sleeper.Process.Pid, 0); err != nil {
		t.Errorf("a process with another start token was signalled: %v", err)
	}
}

func TestPortsReadyChecksTheHTTPPath(t *testing.T) {
	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(status)
	}))
	defer server.Close()
	port, _ := strconv.Atoi(server.URL[strings.LastIndexByte(server.URL, ':')+1:])
	ready := []box.UsePort{{ServePort: project.ServePort{Port: 80, Ready: "/health"}, HostPort: port}}
	for code, want := range map[int]bool{http.StatusOK: true, http.StatusFound: true, http.StatusServiceUnavailable: false} {
		status = code
		if got := portsReady(context.Background(), ready); got != want {
			t.Errorf("status %d: ready = %v, want %v", code, got, want)
		}
	}
	ready[0].Ready = "/missing"
	status = http.StatusOK
	if portsReady(context.Background(), ready) {
		t.Error("a 404 counts as ready")
	}
}

// tcpPair is approvedPair with start: auto and a producer whose ports are ready when they accept a
// connection, so listen can stand in for its dev server on hostPorts.
func tcpPair(t *testing.T) (consumer, producer string, hostPorts []int) {
	t.Helper()
	consumer, producer = approvedPair(t, "    start: auto\n")
	serve := freeServePorts(t, producer)
	hostPorts = []int{project.HostPort(producer, serve[0]), project.HostPort(producer, serve[1])}
	writeProjectYAML(t, producer, fmt.Sprintf("serve:\n  ports:\n    - {port: %d, name: api}\n    - %d\nprovides:\n  realm: dev\n  base: '{api.url}/v2'\n", serve[0], serve[1]))
	writeProjectYAML(t, consumer, strings.Replace(webUsesAPI, "{9000.port}", fmt.Sprintf("{%d.port}", serve[1]), 1)+"    start: auto\n")
	review, err := box.ReviewUses(context.Background(), consumer, mustLoad(t, consumer))
	if err != nil {
		t.Fatal(err)
	}
	if err := review.Approve(); err != nil {
		t.Fatal(err)
	}
	killStarted(t, consumer)
	return consumer, producer, hostPorts
}

// freeServePorts picks two serve ports whose host ports nothing listens on and that sit below
// 32768, under the ephemeral ranges of Linux and macOS, so no outgoing socket takes one mid-test.
// project.HostPort hashes into [20000, 60000), so a few tries find them.
func freeServePorts(t *testing.T, producer string) []int {
	t.Helper()
	var serve []int
	taken := map[int]bool{}
	for port := 1024; port < 65536 && len(serve) < 2; port++ {
		host := project.HostPort(producer, port)
		if host >= 32768 || taken[host] {
			continue
		}
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(host))
		if err != nil {
			continue
		}
		l.Close()
		serve, taken[host] = append(serve, port), true
	}
	if len(serve) < 2 {
		t.Fatal("no two serve ports map to free host ports below 32768")
	}
	return serve
}

func TestProducerWaitCountsFromTheDevServerAndFollowsItsOutput(t *testing.T) {
	oldQuiet, oldLimit := usesQuietPeriod, usesReadyLimit
	usesQuietPeriod, usesReadyLimit = time.Minute, 15*time.Minute
	t.Cleanup(func() { usesQuietPeriod, usesReadyLimit = oldQuiet, oldLimit })
	begun := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) time.Time { return begun.Add(d) }

	// Box setup: no ready timeout yet, however long it takes and however quiet it is.
	wait := producerWait{timeout: 2 * time.Minute, begun: begun, output: begun}
	if why := wait.over(at(10 * time.Minute)); why != "" {
		t.Errorf("before the dev server started: %q", why)
	}
	if why := wait.over(at(17 * time.Minute)); !strings.Contains(why, "not ready 17m after co:op started it") {
		t.Errorf("the upper bound before the dev server started: %q", why)
	}

	// The dev server started at 2m: its ready timeout runs to 4m.
	wait.launched = at(2 * time.Minute)
	if why := wait.over(at(3*time.Minute + 59*time.Second)); why != "" {
		t.Errorf("inside the ready timeout: %q", why)
	}
	if why := wait.over(at(4 * time.Minute)); !strings.Contains(why, "not ready after 2m and has written nothing for 4m") {
		t.Errorf("a quiet producer past its ready timeout: %q", why)
	}

	// Output keeps it going past the ready timeout, until it stops for the quiet period.
	wait.output = at(9 * time.Minute)
	if why := wait.over(at(9*time.Minute + 59*time.Second)); why != "" {
		t.Errorf("a producer that wrote 59s ago: %q", why)
	}
	if why := wait.over(at(10 * time.Minute)); !strings.Contains(why, "has written nothing for 1m") {
		t.Errorf("a producer quiet for the quiet period: %q", why)
	}

	// The upper bound holds however busy it is.
	wait.output = at(17 * time.Minute)
	if why := wait.over(at(17 * time.Minute)); !strings.Contains(why, "not ready 17m after co:op started it") {
		t.Errorf("a busy producer at the upper bound: %q", why)
	}
}

func TestReadyTimeoutPrefersTheConsumer(t *testing.T) {
	old := usesReadyTimeout
	usesReadyTimeout = 2 * time.Minute
	t.Cleanup(func() { usesReadyTimeout = old })
	ports := []box.UsePort{
		{ServePort: project.ServePort{Port: 80, ReadyTimeout: 5 * time.Minute}},
		{ServePort: project.ServePort{Port: 81, ReadyTimeout: 8 * time.Minute}},
		{ServePort: project.ServePort{Port: 82}},
	}
	for _, c := range []struct {
		consumer time.Duration
		ports    []box.UsePort
		want     time.Duration
	}{
		{0, nil, 2 * time.Minute},
		{0, ports[2:], 2 * time.Minute},
		{0, ports, 8 * time.Minute},
		{3 * time.Minute, ports, 3 * time.Minute},
		{3 * time.Minute, nil, 3 * time.Minute},
	} {
		use := box.ResolvedUse{Use: project.Use{ReadyTimeout: c.consumer}, Ports: c.ports}
		if got := readyTimeout(use); got != c.want {
			t.Errorf("consumer %s, ports %+v: %s, want %s", c.consumer, c.ports, got, c.want)
		}
	}
}

func TestStartUsesCountsFromTheDevServerStart(t *testing.T) {
	consumer, _, hostPorts := tcpPair(t)
	// Box setup takes 400ms, longer than the ready timeout, and writes nothing.
	_, started := fakeProducer(t, "sleep 0.4; "+launched+"exec sleep 30")
	shortReadyWait(t, 300*time.Millisecond, 100*time.Millisecond, 5*time.Second)
	listenAfterStart(t, started, 550*time.Millisecond, hostPorts...)
	if err := (&app{}).startUses(context.Background(), consumer, mustLoad(t, consumer)); err != nil {
		t.Fatalf("a producer whose box took longer than its ready timeout: %v", err)
	}
}

func TestStartUsesWaitsForABusyProducer(t *testing.T) {
	consumer, _, hostPorts := tcpPair(t)
	_, started := fakeProducer(t, launched+"while :; do echo migrating; sleep 0.05; done")
	shortReadyWait(t, 100*time.Millisecond, 200*time.Millisecond, 5*time.Second)
	listenAfterStart(t, started, 700*time.Millisecond, hostPorts...)
	if err := (&app{}).startUses(context.Background(), consumer, mustLoad(t, consumer)); err != nil {
		t.Fatalf("a producer that keeps writing past its ready timeout: %v", err)
	}
}

func TestLastLogLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log")
	for body, want := range map[string]string{
		"":                                   "",
		"one\ntwo\n\n  \n":                   "two",
		"pulling 10%\rpulling 50%\r\n":       "pulling 50%",
		strings.Repeat("x", 9000) + "\nlast": "last",
		"bell \a here\n":                     `bell \u0007 here`,
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := lastLogLine(path); got != want {
			t.Errorf("lastLogLine(%.20q) = %q, want %q", body, got, want)
		}
	}
}

func TestUsesReportLaunchWritesTheFileAtTheLaunch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "launched")
	spec := box.RunSpec{}
	usesReportLaunch(&spec)
	if spec.OnRuntimeLaunch != nil {
		t.Fatal("a run no consumer started reports its launch")
	}
	t.Setenv(usesLaunchedEnv, path)
	earlier := false
	spec.OnRuntimeLaunch = func() { earlier = true }
	usesReportLaunch(&spec)
	if _, err := os.Stat(path); err == nil {
		t.Fatal("the file exists before the launch")
	}
	spec.OnRuntimeLaunch()
	if _, err := os.Stat(path); err != nil || !earlier {
		t.Errorf("after the launch: %v, the earlier hook ran: %v", err, earlier)
	}
}

func TestApproveRecordsWhenTheUsedPortsChanged(t *testing.T) {
	consumer, _ := approvedPair(t, "    start: auto\n")
	first, err := box.PortsApprovedAt(consumer, "api")
	if err != nil || first.IsZero() {
		t.Fatalf("a first approval: %v, %v", first, err)
	}
	approve := func() time.Time {
		t.Helper()
		review, err := box.ReviewUses(context.Background(), consumer, mustLoad(t, consumer))
		if err != nil {
			t.Fatal(err)
		}
		if err := review.Approve(); err != nil {
			t.Fatal(err)
		}
		at, err := box.PortsApprovedAt(consumer, "api")
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	time.Sleep(10 * time.Millisecond)
	writeProjectYAML(t, consumer, strings.Replace(webUsesAPI, "    path: ../api\n", "    path: ../api\n    start: auto\n    in_loops: private\n", 1))
	if again := approve(); !again.Equal(first) {
		t.Errorf("a change that keeps the ports moved the time: %v, then %v", first, again)
	}
	writeProjectYAML(t, consumer, strings.Replace(webUsesAPI, "      PORT: '{9000.port}'\n", "", 1))
	if changed := approve(); !changed.After(first) {
		t.Errorf("a change of ports kept the time: %v, then %v", first, changed)
	}
}

// runningProducer is a process standing in for a producer that has run since an hour ago, with its
// hostPorts open. record says whether coop up recorded it as one it started.
func runningProducer(t *testing.T, consumer, producer string, hostPorts []int, record bool, startedAt time.Time) *exec.Cmd {
	t.Helper()
	sleeper := exec.Command("sleep", "30")
	sleeper.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = sleeper.Wait() }()
	t.Cleanup(func() { _ = syscall.Kill(-sleeper.Process.Pid, syscall.SIGKILL) })
	if record {
		pid := sleeper.Process.Pid
		if err := box.RecordStartedProducer(consumer, box.StartedProducer{Name: "api", Path: producer, PID: pid, Start: processidentity.StartToken(pid), StartedAt: startedAt}); err != nil {
			t.Fatal(err)
		}
	}
	listen(t, hostPorts...)
	return sleeper
}

func alive(cmd *exec.Cmd) bool {
	return processidentity.StartToken(cmd.Process.Pid) != "" && syscall.Kill(cmd.Process.Pid, 0) == nil
}

func TestStartUsesOffersToRestartAProducerOlderThanItsApproval(t *testing.T) {
	hourAgo := time.Now().Add(-time.Hour)
	answer := func(t *testing.T, text string) {
		t.Helper()
		t.Cleanup(ui.AnswerConfirmationsFrom(strings.NewReader(text)))
	}
	t.Run("yes restarts the producer coop up started", func(t *testing.T) {
		consumer, producer, hostPorts := tcpPair(t)
		old := runningProducer(t, consumer, producer, hostPorts, true, hourAgo)
		dirs, _ := fakeProducer(t, "exec sleep 30")
		shortReadyWait(t, 5*time.Second, 5*time.Second, 5*time.Second)
		answer(t, "y\n")
		out := captureStderr(t, func() {
			if err := (&app{}).startUses(context.Background(), consumer, mustLoad(t, consumer)); err != nil {
				t.Fatal(err)
			}
		})
		if !strings.Contains(out, "uses.api has been running since before coop approve changed its ports.") || !strings.Contains(out, "Restart uses.api? [y/N]") {
			t.Errorf("output:\n%s", out)
		}
		deadline := time.Now().Add(2 * time.Second)
		for alive(old) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if alive(old) || len(*dirs) != 1 {
			t.Fatalf("old producer alive = %v, started %v", alive(old), *dirs)
		}
		if started, _ := box.StartedProducers(consumer); len(started) != 1 || started[0].PID == old.Process.Pid {
			t.Errorf("records after the restart: %+v", started)
		}
	})
	t.Run("no keeps it", func(t *testing.T) {
		consumer, producer, hostPorts := tcpPair(t)
		old := runningProducer(t, consumer, producer, hostPorts, true, hourAgo)
		dirs, _ := fakeProducer(t, "exec sleep 30")
		answer(t, "\n")
		if err := (&app{}).startUses(context.Background(), consumer, mustLoad(t, consumer)); err != nil || len(*dirs) != 0 || !alive(old) {
			t.Fatalf("err = %v, started %v, alive %v", err, *dirs, alive(old))
		}
	})
	t.Run("without a terminal it prints the command and restarts nothing", func(t *testing.T) {
		consumer, producer, hostPorts := tcpPair(t)
		old := runningProducer(t, consumer, producer, hostPorts, true, hourAgo)
		dirs, _ := fakeProducer(t, "exec sleep 30")
		devNull, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { devNull.Close() })
		stdin := os.Stdin
		os.Stdin = devNull
		t.Cleanup(func() { os.Stdin = stdin })
		out := captureStderr(t, func() {
			if err := (&app{}).startUses(context.Background(), consumer, mustLoad(t, consumer)); err != nil {
				t.Fatal(err)
			}
		})
		if want := "uses.api has been running since before coop approve changed its ports. Restart it: coop down --with-deps && coop up"; !strings.Contains(out, want) {
			t.Errorf("output:\n%s\nwant %q", out, want)
		}
		if len(*dirs) != 0 || !alive(old) {
			t.Errorf("started %v, old producer alive %v", *dirs, alive(old))
		}
	})
	for _, c := range []struct {
		name      string
		record    bool
		startedAt time.Time
		token     string
	}{
		{"a producer someone else started is not offered", false, hourAgo, ""},
		{"a recorded PID that is another process now is not offered", true, hourAgo, "not-its-start"},
		{"a producer started after the approval is not offered", true, time.Now().Add(time.Minute), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			consumer, producer, hostPorts := tcpPair(t)
			old := runningProducer(t, consumer, producer, hostPorts, c.record, c.startedAt)
			if c.token != "" {
				if err := box.RecordStartedProducer(consumer, box.StartedProducer{Name: "api", Path: producer, PID: old.Process.Pid, Start: c.token, StartedAt: c.startedAt}); err != nil {
					t.Fatal(err)
				}
			}
			dirs, _ := fakeProducer(t, "exec sleep 30")
			answer(t, "y\n")
			out := captureStderr(t, func() {
				if err := (&app{}).startUses(context.Background(), consumer, mustLoad(t, consumer)); err != nil {
					t.Fatal(err)
				}
			})
			if len(*dirs) != 0 || !alive(old) || strings.Contains(out, "Restart") {
				t.Errorf("started %v, old producer alive %v, output:\n%s", *dirs, alive(old), out)
			}
		})
	}
}

// The desktop does a read-only review before starting a project's services.
// A uses-only checkout needs neither a local Compose file nor a Docker daemon.
func TestUpReviewsOnlyUsesBeforeStarting(t *testing.T) {
	consumer, producer, ports := tcpPair(t)
	dirs, launch := fakeProducer(t, "exec sleep 30")
	shortReadyWait(t, 5*time.Second, 5*time.Second, 5*time.Second)
	a := &app{cfg: &config.Config{RepoOverride: consumer}}
	doc := upReview(t, a)
	if doc.Compose != "" || !validApproveDigest(doc.Digest) || !validApproveDigest(doc.UsesSHA256) || len(*dirs) != 0 {
		t.Fatalf("review = %+v, started %v", doc, *dirs)
	}
	for _, args := range [][]string{
		{"--digest", strings.Repeat("0", 64), "--yes"},
		{"--digest", doc.Digest, "--yes", "--allow-secret-files"},
	} {
		if code, out := upStart(t, a, args...); code != 1 || len(*dirs) != 0 {
			t.Fatalf("coop up %v = %d, started %v: %s", args, code, *dirs, out)
		}
	}
	listenAfterStart(t, launch, 0, ports...)
	for range 2 {
		if code, out := upStart(t, a, "--digest", doc.Digest, "--yes"); code != 0 || len(*dirs) != 1 || (*dirs)[0] != producer {
			t.Fatalf("reviewed coop up = %d, started %v: %s", code, *dirs, out)
		}
	}
}

func TestUpReviewRequiresTheSameApprovedDependencies(t *testing.T) {
	consumer, _ := approvedPair(t, "    start: auto\n")
	dirs, _ := fakeProducer(t, "exit 1")
	a := &app{cfg: &config.Config{RepoOverride: consumer}}
	doc := upReview(t, a)
	writeProjectYAML(t, consumer, webUsesAPI+"    start: never\n")
	if code, _ := upStart(t, a, "--json"); code != 1 {
		t.Fatal("review accepted an unapproved change")
	}
	review, err := box.ReviewUses(context.Background(), consumer, mustLoad(t, consumer))
	if err != nil {
		t.Fatal(err)
	}
	if err := review.Approve(); err != nil {
		t.Fatal(err)
	}
	if code, out := upStart(t, a, "--digest", doc.Digest, "--yes"); code != 1 || len(*dirs) != 0 || !strings.Contains(out, "review changed") {
		t.Fatalf("stale review = %d, started %v: %s", code, *dirs, out)
	}
}

func TestUpComposeReviewAlsoBindsTheProducers(t *testing.T) {
	consumer, _ := approvedPair(t, "    start: never\n")
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	compose := filepath.Join(consumer, ".agent", "compose.yml")
	if err := os.WriteFile(compose, []byte("services:\n  web:\n    image: nginx:1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := upApp(consumer, composeShim{services: []string{"web"}}, t)
	dirs, _ := fakeProducer(t, "exit 1")
	doc := upReview(t, a)
	if doc.Compose == "" || doc.UsesSHA256 == "" {
		t.Fatalf("mixed review = %+v", doc)
	}
	if code, out := upStart(t, a, "--digest", doc.Digest, "--yes"); code != 0 {
		t.Fatalf("approved start = %d: %s", code, out)
	}
	writeProjectYAML(t, consumer, webUsesAPI+"    start: auto\n")
	review, err := box.ReviewUses(context.Background(), consumer, mustLoad(t, consumer))
	if err != nil {
		t.Fatal(err)
	}
	if err := review.Approve(); err != nil {
		t.Fatal(err)
	}
	refused := func() {
		t.Helper()
		if code, out := upStart(t, a, "--digest", doc.Digest, "--yes"); code != 1 || !strings.Contains(out, "review changed") || len(*dirs) > 0 || strings.Contains(out, "[Compose output]") {
			t.Fatalf("stale mixed review = %d, started %v: %s", code, *dirs, out)
		}
	}
	refused()
	// A producer can take minutes to start. The final Compose lock must
	// also refuse when its environment now comes from a different grant.
	if _, _, lock, code, _ := a.lockServicesStart(t.Context(), consumer, mustLoad(t, consumer), upReviewScope{usesSHA256: doc.UsesSHA256}); code != 1 || lock != nil {
		if lock != nil {
			lock.Release()
		}
		t.Fatalf("accepted changed dependencies after waiting for a producer, code %d", code)
	}
	writeProjectYAML(t, consumer, "uses: {}\n")
	refused()
}

// A dependency can change its health check without acquiring access to
// another port. A changed port needs fresh approval even under the same name.
func TestUpReviewKeepsReadinessLiveAndBindsTheProducerPort(t *testing.T) {
	consumer, producer := approvedPair(t, "    start: auto\n")
	dirs, _ := fakeProducer(t, "exit 1")
	a := &app{cfg: &config.Config{RepoOverride: consumer}}
	doc := upReview(t, a)
	file := filepath.Join(producer, ".agent", "project.yaml")
	body, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "ready: /health") || !strings.Contains(string(body), "port: 5173") {
		t.Fatal("fixture lost the named port or health check")
	}
	updated := strings.Replace(string(body), "ready: /health", "ready: /status", 1)
	writeProjectYAML(t, producer, updated)
	if current := upReview(t, a); current.Digest != doc.Digest || current.UsesSHA256 == "" {
		t.Fatalf("a new health path changed the approved ports: %+v", current)
	}
	writeProjectYAML(t, producer, strings.Replace(updated, "port: 5173", "port: 5174", 1))
	review, err := box.ReviewUses(t.Context(), consumer, mustLoad(t, consumer))
	if err != nil || !review.Pending() {
		t.Fatalf("changed port did not require approval: %v", err)
	}
	if code, out := upStart(t, a, "--digest", doc.Digest, "--yes"); code != 1 || len(*dirs) != 0 {
		t.Fatalf("changed dependency port: exit %d, started %v, output %s", code, *dirs, out)
	}
	if err := review.Approve(); err != nil {
		t.Fatal(err)
	}
	if code, out := upStart(t, a, "--digest", doc.Digest, "--yes"); code != 1 || len(*dirs) != 0 || !strings.Contains(out, "review changed") {
		t.Fatalf("stale review after approval = %d, started %v: %s", code, *dirs, out)
	}
}

// Stopping the services and stopping what coop up started can both fail. The first failure draws
// its own block, and the second is still shown.
func TestDownShowsBothFailures(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := box.RecordStartedProducer(repo, box.StartedProducer{Name: "api", Path: t.TempDir(), PID: 1, Start: "token", StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	records, err := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "coop", "uses", "*.json"))
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %v, %v", records, err)
	}
	if err := os.WriteFile(records[0], []byte("not JSON"), 0o600); err != nil {
		t.Fatal(err)
	}
	stopped := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(stopped, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}, rt: runtime.Runtime{Name: stopped}, rtSet: true}
	var code int
	out := captureStderr(t, func() { code = reportExit(a.cmdDown([]string{"--with-deps"})) })
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	for _, want := range []string{"Could not stop services", "dependencies (" + records[0] + ") can't be read"} {
		if strings.Count(out, want) != 1 {
			t.Errorf("%q is not shown once:\n%s", want, out)
		}
	}
}

// In a folder co:op refuses as a project, coop down --with-deps says why once.
func TestDownWithDepsReportsARefusedFolderOnce(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(home)
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir()}, rt: runtime.Runtime{Name: "true"}, rtSet: true}
	code, err := a.cmdDown([]string{"--with-deps"})
	if _, want := box.ResolveRepo(""); want == nil || err == nil || code == 0 || err.Error() != want.Error() {
		t.Errorf("coop down --with-deps = (%d, %v), want only %v", code, err, want)
	}
}
