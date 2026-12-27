package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	// usesReadyTimeout is how long a started producer's ports have to be ready once its dev server
	// runs, when neither the consumer's uses: entry nor the producer's port sets ready_timeout.
	usesReadyTimeout = 2 * time.Minute
	// usesQuietPeriod is how long a producer past its ready timeout may write nothing before coop up
	// gives up on it: a migration or a seed import writes as it goes, and a stuck start goes quiet.
	usesQuietPeriod = time.Minute
	// usesReadyLimit is how much longer than its ready timeout coop up waits for a producer that
	// keeps writing, counted from when it started the producer.
	usesReadyLimit = 15 * time.Minute
	// usesReadyPoll is the time between readiness checks.
	usesReadyPoll = 500 * time.Millisecond
	// usesLogTail is how many of a producer's last log lines a failed start prints.
	usesLogTail = 20
	// usesProducerCommand replaces producerUpCommand in tests; nil runs it.
	usesProducerCommand func(path string) (*exec.Cmd, error)
)

// usesLaunchedEnv names the file a producer's coop up --serve creates when its dev server's box
// starts (usesReportLaunch): a first start can spend minutes on the box and its services, and that
// must not count against its ready timeout.
const usesLaunchedEnv = "COOP_USES_LAUNCHED"

// usesReportLaunch makes the dev server of a producer coop up started tell it when it starts.
func usesReportLaunch(spec *box.RunSpec) {
	path := os.Getenv(usesLaunchedEnv)
	if path == "" {
		return
	}
	launch := spec.OnRuntimeLaunch
	spec.OnRuntimeLaunch = func() {
		if launch != nil {
			launch()
		}
		_ = os.WriteFile(path, nil, 0o600)
	}
}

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
	return cmd, nil
}

// startUses runs before coop up starts this project's services. It refuses dependencies nobody
// approved, starts each `start: auto` one that is not running with its own `coop up --serve` in its
// checkout, and waits until its ports are ready. A `start: never` dependency that is down is only
// reported. The producer's own coop up starts its dependencies in turn, so starts go depth-first.
func (a *app) startUses(ctx context.Context, repo string, p *project.Project) error {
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
	return a.startApprovedUses(ctx, repo, p, review, nil)
}

// reviewedRestarts is a reviewed start's answer to the restarts its review listed under restart_uses:
// the producers, and whether the yes carried --restart-uses. Without it none restarts, and each gets a
// note naming next, the reviewed form that restarts it.
type reviewedRestarts struct {
	producers map[string]box.StartedProducer
	restart   bool
	next      string
}

// startApprovedUses starts the dependencies review approved. A reviewed start (reviewed not nil) asks
// nothing; otherwise a person at a terminal is asked about each restart (offerRestart).
func (a *app) startApprovedUses(ctx context.Context, repo string, p *project.Project, review box.UsesReview, reviewed *reviewedRestarts) error {
	if cycle := box.StartCycle(ctx, repo, p); cycle != "" {
		return &ui.UsageError{ExitCode: 1,
			Headline: "uses: with start: auto forms a cycle: " + cycle,
			Cause:    "co:op can't start a project before the project that starts it.",
			Rows:     [][2]string{{"Set start: never on one of them in", project.File}}}
	}
	// An already-ready dependency can be silent. Only separate a block we actually printed.
	printed := false
	for _, use := range review.Uses {
		switch {
		case use.Missing():
			ui.Note("uses.%s: not on this computer; its variables are unset.", use.Name)
		case use.URL != "":
			continue
		case use.Running():
			offered, err := a.offerRestart(ctx, repo, use, reviewed)
			if err != nil {
				return err
			}
			if !offered {
				continue
			}
		case use.Start != project.StartAuto:
			ui.Note("uses.%s is not running. Start it: cd %s && coop up --serve", use.Name, ui.SafeInline(use.Path))
		default:
			if err := a.startProducer(ctx, repo, use); err != nil {
				return err
			}
		}
		printed = true
	}
	if printed {
		ui.Note("")
	}
	return nil
}

// startProducer starts one producer in its own session, so it outlives this coop up and the
// terminal, with its output in its log file, and waits for its ports.
func (a *app) startProducer(ctx context.Context, consumer string, use box.ResolvedUse) error {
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
	launched := strings.TrimSuffix(logPath, ".log") + ".launched"
	if err := os.Remove(launched); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cmd.Env = append(cmd.Environ(), usesLaunchedEnv+"="+launched)
	if a.desktop != nil {
		// Only a new producer inherits the launch. Reusing a server never adopts it.
		cmd.ExtraFiles = append(cmd.ExtraFiles, a.desktop)
		cmd.Env = append(cmd.Env, desktopUpEnv+"=producer")
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devNull, logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	ui.Note("Starting uses.%s in %s…", use.Name, ui.SafeInline(use.Path))
	wait := producerWait{timeout: readyTimeout(use), begun: time.Now()}
	wait.output = wait.begun
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start uses.%s: %w", use.Name, err)
	}
	pid := cmd.Process.Pid
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	record := box.StartedProducer{Name: use.Name, Path: use.Path, PID: pid, Start: processidentity.StartToken(pid), StartedAt: wait.begun}
	if err := box.RecordStartedProducer(consumer, record); err != nil {
		ui.Note("uses.%s: co:op could not record that it started it, so coop down --with-deps won't stop it: %s", use.Name, safeErrorText(err))
	}
	status := newProducerStatus(use.Name)
	defer status.clear()
	failed := func(headline string) error {
		status.clear()
		return &ui.UsageError{ExitCode: 1,
			Headline: fmt.Sprintf("uses.%s: %s", use.Name, headline),
			Cause:    logTail(logPath, usesLogTail),
			Rows:     [][2]string{{"Its log:", logPath}, {"Start it yourself:", "cd " + ui.SafeInline(use.Path) + " && coop up --serve"}}}
	}
	var size int64
	for !portsReady(ctx, use.ReadyPorts()) {
		select {
		case <-exited:
			_ = box.ForgetStartedProducer(consumer, use.Path)
			return failed("its dev server stopped before it was ready")
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(usesReadyPoll):
		}
		now := time.Now()
		if _, err := os.Stat(launched); err == nil && wait.launched.IsZero() {
			wait.launched = now
		}
		if info, err := os.Stat(logPath); err == nil && info.Size() != size {
			size, wait.output = info.Size(), now
			status.show(lastLogLine(logPath))
		}
		if why := wait.over(now); why != "" {
			return failed(why)
		}
	}
	status.clear()
	ui.OK("uses.%s is ready", use.Name)
	return nil
}

// readyTimeout is how long a started producer has to be ready once its dev server runs: the
// consumer's ready_timeout, else the longest one its ready ports set, else usesReadyTimeout.
func readyTimeout(use box.ResolvedUse) time.Duration {
	if use.ReadyTimeout > 0 {
		return use.ReadyTimeout
	}
	var longest time.Duration
	for _, port := range use.ReadyPorts() {
		longest = max(longest, port.ReadyTimeout)
	}
	if longest > 0 {
		return longest
	}
	return usesReadyTimeout
}

// producerWait is how long coop up waits for a producer it started. The ready timeout counts from
// when the producer's dev server starts, not from when coop up started it. Past the timeout, the
// wait goes on while the producer keeps writing output, and ends once its output stops for
// usesQuietPeriod, or usesReadyLimit past the timeout however busy it is.
type producerWait struct {
	timeout  time.Duration
	begun    time.Time // when coop up started the producer
	launched time.Time // when its dev server started; zero until then
	output   time.Time // when its log last grew
}

// over is why the wait has ended at now, or "" while it goes on.
func (w producerWait) over(now time.Time) string {
	if limit := w.timeout + usesReadyLimit; now.Sub(w.begun) >= limit {
		return fmt.Sprintf("its dev server was not ready %s after co:op started it", ui.Duration(limit))
	}
	if w.launched.IsZero() || now.Sub(w.launched) < w.timeout || now.Sub(w.output) < usesQuietPeriod {
		return ""
	}
	return fmt.Sprintf("its dev server was not ready after %s and has written nothing for %s", ui.Duration(w.timeout), ui.Duration(now.Sub(w.output)))
}

// producerStatus shows a starting producer's latest log line on one line that a terminal updates in
// place. Pipes and line-oriented terminals keep the sampled lines in scrollback.
// Under a live region it shows nothing. The log file keeps every line.
type producerStatus struct {
	name   string
	region *ui.Region
	plain  bool
	last   string
}

func newProducerStatus(name string) *producerStatus {
	if ui.LiveActive() {
		return &producerStatus{}
	}
	if !ui.IsTerminal(os.Stderr) || os.Getenv("TERM") == "dumb" {
		return &producerStatus{name: name, plain: true}
	}
	return &producerStatus{name: name, region: ui.NewRegion(os.Stderr, func() int { return ui.TermWidth(os.Stderr) })}
}

func (s *producerStatus) show(line string) {
	if line == "" || line == s.last {
		return
	}
	s.last = line
	switch {
	case s.region != nil:
		s.region.Update("", []string{"  uses." + s.name + ": " + line})
	case s.plain:
		ui.Note("  uses.%s: %s", s.name, line)
	}
}

func (s *producerStatus) clear() {
	if s.region != nil {
		s.region.Clear()
	}
}

// lastLogLine is the last line of a log with text on it, read from its end so a long log costs
// the same as a short one.
func lastLogLine(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	const tail = 4096
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	buf := make([]byte, min(tail, info.Size()))
	if _, err := f.ReadAt(buf, info.Size()-int64(len(buf))); err != nil && !errors.Is(err, io.EOF) {
		return ""
	}
	lines := strings.Split(string(bytes.ToValidUTF8(buf, []byte("?"))), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		// A progress bar redraws its line with carriage returns: what shows is the last of them.
		line := lines[i]
		if cr := strings.LastIndexByte(strings.TrimRight(line, "\r"), '\r'); cr >= 0 {
			line = line[cr+1:]
		}
		if line = strings.TrimSpace(line); line != "" {
			return ui.SafeInline(line)
		}
	}
	return ""
}

// offerRestart offers to restart a running producer this project's coop up started before coop
// approve changed the ports the project uses from it: until it starts again it has no network or
// route for them, and requests on those ports find nothing. A producer someone else started is not
// Coop's to restart. A reviewed start (reviewed not nil) asks nothing: its review listed the restarts.
func (a *app) offerRestart(ctx context.Context, consumer string, use box.ResolvedUse, reviewed *reviewedRestarts) (offered bool, err error) {
	if reviewed != nil {
		return a.restartReviewed(ctx, consumer, use, reviewed)
	}
	producer, due, err := restartDue(consumer, use)
	if err != nil || !due {
		return false, err
	}
	if !ui.CanAsk() {
		ui.Note("uses.%s has been running since before coop approve changed its ports. Restart it: coop down --with-deps && coop up", use.Name)
		return true, nil
	}
	ui.Note("uses.%s has been running since before coop approve changed its ports.", use.Name)
	if !ui.Confirm("Restart uses."+use.Name+"?", false) {
		return true, nil
	}
	if err := a.stopProducer(producer); err != nil {
		return true, err
	}
	return true, a.startProducer(ctx, consumer, use)
}

// restartReviewed restarts a running producer the reviewed start's restart_uses named, without asking,
// when the yes carried --restart-uses, the answer to the question offerRestart asks.
func (a *app) restartReviewed(ctx context.Context, consumer string, use box.ResolvedUse, reviewed *reviewedRestarts) (bool, error) {
	producer, ok := reviewed.producers[use.Name]
	if !ok {
		return false, nil
	}
	if !reviewed.restart {
		ui.Note("uses.%s has been running since before coop approve changed its ports. Restart it: %s", use.Name, reviewed.next)
		return true, nil
	}
	ui.Note("uses.%s has been running since before coop approve changed its ports; restarting it.", use.Name)
	if err := a.stopProducer(producer); err != nil {
		return true, err
	}
	return true, a.startProducer(ctx, consumer, use)
}

// restartDue is the producer to restart for use: one this project's coop up started, still that
// process, that has run since before coop approve changed the ports this project uses from it.
func restartDue(consumer string, use box.ResolvedUse) (box.StartedProducer, bool, error) {
	approved, err := box.PortsApprovedAt(consumer, use.Name)
	if err != nil || approved.IsZero() {
		return box.StartedProducer{}, false, err
	}
	started, err := box.StartedProducers(consumer)
	if err != nil {
		return box.StartedProducer{}, false, err
	}
	i := slices.IndexFunc(started, func(s box.StartedProducer) bool { return s.Path == use.Path })
	if i < 0 || !startedByUp(started[i]) || started[i].StartedAt.IsZero() || !started[i].StartedAt.Before(approved) {
		return box.StartedProducer{}, false, nil
	}
	return started[i], true, nil
}

// usesRestarts is every restart a start of review's dependencies would offer, in review order: the
// names a reviewed start's restart_uses lists, and the producers it restarts. The map is never nil.
func usesRestarts(consumer string, review box.UsesReview) ([]string, map[string]box.StartedProducer, error) {
	var names []string
	restarts := map[string]box.StartedProducer{}
	for _, use := range review.Uses {
		if use.Missing() || use.URL != "" || !use.Running() {
			continue
		}
		producer, due, err := restartDue(consumer, use)
		if err != nil {
			return nil, nil, err
		}
		if due {
			names = append(names, use.Name)
			restarts[use.Name] = producer
		}
	}
	return names, restarts, nil
}

// usesStarts is every dependency a start of review's dependencies starts, in review order: a start:
// auto checkout that is not running, as startApprovedUses decides. Each entry is the dependency's
// grant, which the review's uses_sha256 binds, since a start refuses dependencies that differ from
// the approved ones.
func usesStarts(review box.UsesReview) []upStartUseJSON {
	var starts []upStartUseJSON
	for _, use := range review.Uses {
		if use.Missing() || use.URL != "" || use.Start != project.StartAuto || use.Running() {
			continue
		}
		grant := use.Grant()
		starts = append(starts, upStartUseJSON{Name: grant.Name, Path: grant.Location, Ports: grant.Ports})
	}
	return starts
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
	body = bytes.TrimRight(body, "\n")
	start := len(body)
	for n := 0; n < lines && start > 0; n++ {
		start = bytes.LastIndexByte(body[:start-1], '\n') + 1
	}
	all := strings.Split(strings.ToValidUTF8(string(body[start:]), "?"), "\n")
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
		if err := a.stopProducer(producer); err != nil {
			errs = append(errs, err)
		}
		down, err := serveChildCmd("down")
		if err != nil {
			errs = append(errs, err)
			continue
		}
		down.Dir = producer.Path
		down.Stdout, down.Stderr = os.Stderr, os.Stderr
		if err := down.Run(); err != nil {
			errs = append(errs, fmt.Errorf("uses.%s: co:op could not stop the services in %s: %w", producer.Name, producer.Path, err))
			continue
		}
		if err := box.ForgetStartedProducer(repo, producer.Path); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// stopServesStartedForUses is coop down in a producer, and so the desktop's Stop services: it stops
// each coop up --serve that a consumer's coop up started in this checkout, as stopProducer does
// for --with-deps, and drops the consumer's record of it. A dev server or command session a person
// started has no record and keeps running.
func (a *app) stopServesStartedForUses(repo string) error {
	started, err := box.StartedServes(repo)
	if err != nil {
		return err
	}
	var errs []error
	for _, serve := range started {
		if err := a.stopProducer(serve.StartedProducer); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := box.ForgetStartedProducer(serve.Consumer, repo); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// startedByUp is whether the recorded producer is still the process coop up started, not one whose
// PID the system has since given to another.
func startedByUp(producer box.StartedProducer) bool {
	return producer.PID > 0 && producer.Start != "" && processidentity.StartToken(producer.PID) == producer.Start
}

// stopProducer stops a producer coop up started while it is still that process: an interrupt to its
// session, then after stopGrace a kill and the removal of the box the killed process left.
func (a *app) stopProducer(producer box.StartedProducer) error {
	if !startedByUp(producer) {
		return nil
	}
	ui.Note("Stopping uses.%s in %s…", producer.Name, ui.SafeInline(producer.Path))
	_ = syscall.Kill(-producer.PID, syscall.SIGINT)
	deadline := time.Now().Add(stopGrace)
	for startedByUp(producer) && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if !startedByUp(producer) {
		return nil
	}
	_ = syscall.Kill(-producer.PID, syscall.SIGKILL)
	// Killed, it could not remove its box: the box's execution record names what to remove.
	var errs []error
	observations, _ := forkspace.Executions(producer.Path)
	for _, observation := range observations {
		if observation.Record.PID == producer.PID {
			if _, err := a.stopBox(producer.Path, observation, true); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
