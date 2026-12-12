package cli

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/project"
)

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

// fakeProducer makes `coop up --serve` in the producer the shell script.
func fakeProducer(t *testing.T, script string) *[]string {
	t.Helper()
	var dirs []string
	old := usesProducerCommand
	usesProducerCommand = func(path string) (*exec.Cmd, error) {
		dirs = append(dirs, path)
		cmd := exec.Command("sh", "-c", script)
		cmd.Dir = path
		return cmd, nil
	}
	t.Cleanup(func() { usesProducerCommand = old })
	return &dirs
}

func shortReadyWait(t *testing.T, timeout time.Duration) {
	t.Helper()
	oldTimeout, oldPoll := usesReadyTimeout, usesReadyPoll
	usesReadyTimeout, usesReadyPoll = timeout, 20*time.Millisecond
	t.Cleanup(func() { usesReadyTimeout, usesReadyPoll = oldTimeout, oldPoll })
}

// listen opens the producer's host ports as its dev server would, after delay.
func listen(t *testing.T, delay time.Duration, ports ...int) {
	t.Helper()
	go func() {
		time.Sleep(delay)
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
	}()
}

func TestStartUsesStartsAnAutoProducerAndWaitsForItsPorts(t *testing.T) {
	consumer, producer := approvedPair(t, "    start: auto\n")
	// The api port's ready: /health needs HTTP; the test serves plain TCP, so ready is tcp here.
	writeProjectYAML(t, producer, "serve:\n  ports:\n    - {port: 5173, name: api}\n    - 9000\nprovides:\n  realm: dev\n  base: '{api.url}/v2'\n")
	review, _ := box.ReviewUses(context.Background(), consumer, mustLoad(t, consumer))
	if err := review.Approve(); err != nil {
		t.Fatal(err)
	}
	dirs := fakeProducer(t, "exec sleep 30")
	shortReadyWait(t, 5*time.Second)
	listen(t, 200*time.Millisecond, project.HostPort(producer, 5173), project.HostPort(producer, 9000))
	if err := startUses(context.Background(), consumer, mustLoad(t, consumer)); err != nil {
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
	if err := startUses(context.Background(), consumer, mustLoad(t, consumer)); err != nil || len(*dirs) != 1 {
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

func TestStartUsesFailuresNameTheFix(t *testing.T) {
	t.Run("not approved", func(t *testing.T) {
		consumer, _ := usesPair(t, webUsesAPI+"    start: auto\n")
		fakeProducer(t, "exit 0")
		err := startUses(context.Background(), consumer, mustLoad(t, consumer))
		if err == nil || !strings.Contains(err.Error(), "have not been approved") || !strings.Contains(err.Error(), "coop approve") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("the producer stops before it is ready", func(t *testing.T) {
		consumer, producer := approvedPair(t, "    start: auto\n")
		fakeProducer(t, "echo 'This project asks for network access that has not been approved'; exit 1")
		shortReadyWait(t, 5*time.Second)
		err := startUses(context.Background(), consumer, mustLoad(t, consumer))
		if err == nil || !strings.Contains(err.Error(), "stopped before it was ready") || !strings.Contains(err.Error(), "has not been approved") || !strings.Contains(err.Error(), "cd "+producer+" && coop up --serve") {
			t.Fatalf("err = %v", err)
		}
		if started, _ := box.StartedProducers(consumer); len(started) != 0 {
			t.Errorf("a producer that stopped stays recorded: %+v", started)
		}
	})
	t.Run("readiness times out", func(t *testing.T) {
		consumer, _ := approvedPair(t, "    start: auto\n")
		fakeProducer(t, "echo starting; exec sleep 30")
		shortReadyWait(t, 300*time.Millisecond)
		err := startUses(context.Background(), consumer, mustLoad(t, consumer))
		if err == nil || !strings.Contains(err.Error(), "was not ready after 300ms") || !strings.Contains(err.Error(), "starting") {
			t.Fatalf("err = %v", err)
		}
		started, _ := box.StartedProducers(consumer)
		for _, s := range started {
			_ = syscall.Kill(-s.PID, syscall.SIGKILL)
		}
	})
	t.Run("start: never is only reported", func(t *testing.T) {
		consumer, _ := approvedPair(t, "")
		dirs := fakeProducer(t, "exit 1")
		if err := startUses(context.Background(), consumer, mustLoad(t, consumer)); err != nil || len(*dirs) != 0 {
			t.Fatalf("start: never = %v, started %v", err, *dirs)
		}
	})
	t.Run("a start cycle", func(t *testing.T) {
		consumer, producer := approvedPair(t, "    start: auto\n")
		git(t, consumer, "remote", "add", "origin", "https://github.com/acme/web")
		writeProjectYAML(t, producer, "serve:\n  ports: [{port: 5173, name: api}, 9000]\nprovides:\n  realm: dev\n  base: x\nuses:\n  web:\n    repo: github.com/acme/web\n    path: ../web\n    start: auto\n")
		review, _ := box.ReviewUses(context.Background(), consumer, mustLoad(t, consumer))
		_ = review.Approve()
		dirs := fakeProducer(t, "exit 1")
		err := startUses(context.Background(), consumer, mustLoad(t, consumer))
		if err == nil || !strings.Contains(err.Error(), "forms a cycle: web → api → web") || len(*dirs) != 0 {
			t.Fatalf("cycle = %v, started %v", err, *dirs)
		}
	})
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
