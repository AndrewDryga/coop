package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/ui"
)

var (
	// usesReadyTimeout bounds the wait for a started producer's ports.
	usesReadyTimeout = 120 * time.Second
	// usesReadyPoll is the time between readiness checks.
	usesReadyPoll = 500 * time.Millisecond
	// usesLogTail is how many of a producer's last log lines a failed start prints.
	usesLogTail = 20
	// usesProducerCommand replaces producerUpCommand in tests; nil runs it.
	usesProducerCommand func(path string) (*exec.Cmd, error)
)

// producerUpCommand is `coop up --serve` in the producer's checkout, or the test stand-in.
func producerUpCommand(path string) (*exec.Cmd, error) {
	if usesProducerCommand != nil {
		return usesProducerCommand(path)
	}
	cmd, err := serveChildCmd("up", "--serve")
	if err != nil {
		return nil, err
	}
	cmd.Dir = path
	cmd.Env = append(os.Environ(), "COOP_REPO="+path)
	return cmd, nil
}

// startUses runs before coop up starts this project's services. It refuses dependencies nobody
// approved, starts each `start: auto` one that is not running with its own `coop up --serve` in its
// checkout, and waits until its ports are ready. A `start: never` dependency that is down is only
// reported. The producer's own coop up starts its dependencies in turn, so starts go depth-first.
func startUses(ctx context.Context, repo string, p *project.Project) error {
	if len(p.Uses) == 0 {
		return nil
	}
	review, err := box.ReviewUses(ctx, repo, p)
	if err != nil {
		return err
	}
	if review.Pending() {
		return box.UsesNotApproved()
	}
	if cycle := box.StartCycle(ctx, repo, p); cycle != "" {
		return &ui.UsageError{ExitCode: 1,
			Headline: "uses: with start: auto forms a cycle: " + cycle,
			Cause:    "Coop can't start a project before the project that starts it.",
			Rows:     [][2]string{{"Set start: never on one of them in", project.File}}}
	}
	for _, use := range review.Uses {
		switch {
		case use.Missing():
			ui.Note("uses.%s: not on this computer; its variables are unset.", use.Name)
		case use.URL != "" || use.Running():
		case use.Start != project.StartAuto:
			ui.Note("uses.%s is not running. Start it: cd %s && coop up --serve", use.Name, ui.SafeInline(use.Path))
		default:
			if err := startProducer(ctx, repo, use); err != nil {
				return err
			}
		}
	}
	return nil
}

// startProducer starts one producer in its own session, so it outlives this coop up and the
// terminal, with its output in its log file, and waits for its ports.
func startProducer(ctx context.Context, consumer string, use box.ResolvedUse) error {
	logPath, err := box.UsesLog(use.Path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return err
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	cmd, err := producerUpCommand(use.Path)
	if err != nil {
		return err
	}
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	defer devNull.Close()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devNull, logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	ui.Note("Starting uses.%s in %s…", use.Name, ui.SafeInline(use.Path))
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start uses.%s: %w", use.Name, err)
	}
	pid := cmd.Process.Pid
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	if err := box.RecordStartedProducer(consumer, box.StartedProducer{Name: use.Name, Path: use.Path, PID: pid, Start: processidentity.StartToken(pid)}); err != nil {
		ui.Note("uses.%s: Coop could not record that it started it, so coop down --with-deps won't stop it: %s", use.Name, safeErrorText(err))
	}
	failed := func(headline string) error {
		return &ui.UsageError{ExitCode: 1,
			Headline: fmt.Sprintf("uses.%s: %s", use.Name, headline),
			Cause:    logTail(logPath, usesLogTail),
			Rows:     [][2]string{{"Its log:", logPath}, {"Start it yourself:", "cd " + ui.SafeInline(use.Path) + " && coop up --serve"}}}
	}
	deadline := time.Now().Add(usesReadyTimeout)
	for !portsReady(ctx, use.ReadyPorts()) {
		select {
		case <-exited:
			_ = box.ForgetStartedProducer(consumer, use.Path)
			return failed("its dev server stopped before it was ready")
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(usesReadyPoll):
		}
		if time.Now().After(deadline) {
			return failed(fmt.Sprintf("its dev server was not ready after %s", usesReadyTimeout))
		}
	}
	ui.OK("uses.%s is ready", use.Name)
	return nil
}

// portsReady is whether every port is ready: it accepts a connection, and for an HTTP ready path,
// answers it with a 2xx or 3xx status.
func portsReady(ctx context.Context, ports []box.UsePort) bool {
	for _, port := range ports {
		address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port.HostPort))
		if port.Ready == "" || port.Ready == "tcp" {
			conn, err := net.DialTimeout("tcp", address, time.Second)
			if err != nil {
				return false
			}
			_ = conn.Close()
			continue
		}
		scheme := "http"
		if port.URLScheme() == "https" || port.URLScheme() == "wss" {
			scheme = "https"
		}
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+address+port.Ready, nil)
		if err != nil {
			cancel()
			return false
		}
		// The producer's own dev server on this computer's loopback, often with a development
		// certificate: readiness checks that it answers, not who it is.
		client := &http.Client{
			Transport:     &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, //nolint:gosec // loopback readiness only
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		resp, err := client.Do(req)
		cancel()
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 400 {
			return false
		}
	}
	return true
}

// logTail is the last lines of a log, for a failure that names why.
func logTail(path string, lines int) string {
	body, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	all := strings.Split(strings.TrimRight(string(bytes.ToValidUTF8(body, []byte("?"))), "\n"), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	for i, line := range all {
		all[i] = ui.SafeInline(line)
	}
	return strings.Join(all, "\n")
}

// stopStartedProducers is coop down --with-deps: it stops each producer this project's coop up
// started and is still the process it started, then runs coop down in its checkout. A producer
// someone else started, or that this project uses but did not start, keeps running.
func (a *app) stopStartedProducers(repo string) error {
	started, err := box.StartedProducers(repo)
	if err != nil {
		return err
	}
	var errs []error
	for _, producer := range started {
		if producer.PID > 0 && processidentity.StartToken(producer.PID) == producer.Start && producer.Start != "" {
			ui.Note("Stopping uses.%s in %s…", producer.Name, ui.SafeInline(producer.Path))
			_ = syscall.Kill(-producer.PID, syscall.SIGINT)
			deadline := time.Now().Add(stopGrace)
			for processidentity.StartToken(producer.PID) == producer.Start && time.Now().Before(deadline) {
				time.Sleep(100 * time.Millisecond)
			}
			if processidentity.StartToken(producer.PID) == producer.Start {
				_ = syscall.Kill(-producer.PID, syscall.SIGKILL)
				// Killed, it could not remove its box: the box's execution record names what to remove.
				observations, _ := forkspace.Executions(producer.Path)
				for _, observation := range observations {
					if observation.Record.PID == producer.PID {
						if _, err := a.stopBox(producer.Path, observation, true); err != nil {
							errs = append(errs, err)
						}
					}
				}
			}
		}
		down, err := serveChildCmd("down")
		if err != nil {
			errs = append(errs, err)
			continue
		}
		down.Dir = producer.Path
		down.Env = append(os.Environ(), "COOP_REPO="+producer.Path)
		down.Stdout, down.Stderr = os.Stderr, os.Stderr
		if err := down.Run(); err != nil {
			errs = append(errs, fmt.Errorf("uses.%s: Coop could not stop the services in %s: %w", producer.Name, producer.Path, err))
			continue
		}
		if err := box.ForgetStartedProducer(repo, producer.Path); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
