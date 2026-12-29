package cli

// `coop sessions connect` — the one command a person runs to put this machine's sessions at a
// remote controller's disposal. Two internals stay separate underneath: the LOCAL SERVICE owns
// session storage, its socket and its process lifetime; the CONNECTOR maps that
// service's owner-private Unix API onto one outbound mutual-TLS poll stream. This command wires
// them together without making anyone run two terminals, and it owns only what it started.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/sessionsvc"
	"github.com/AndrewDryga/coop/internal/shellword"
	"github.com/AndrewDryga/coop/internal/ui"
	"github.com/AndrewDryga/coop/internal/workerconnector"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

// sessionReadyWait bounds how long autostart waits for a service it started to accept sessions,
// and sessionReadyPoll how often it asks. Vars so a test can drive both without a real wait.
var (
	sessionReadyWait = 30 * time.Second
	sessionReadyPoll = 50 * time.Millisecond
)

type sessionConnectOptions struct {
	Controller string
	TokenFile  string
	State      string
	CAFile     string
}

func parseSessionConnectFlags(args []string) (sessionConnectOptions, error) {
	const command = "coop sessions connect"
	// Only the first connection needs the token, as the help says.
	const usage = command + " --controller <https-url> [--token-file <path>]"
	const example = command + " --controller https://controller.example.com --token-file /path/to/token"
	var options sessionConnectOptions
	for i := 0; i < len(args); i++ {
		var target *string
		switch args[i] {
		case "--controller":
			target = &options.Controller
		case "--token-file":
			target = &options.TokenFile
		case "--state":
			target = &options.State
		case "--ca-file":
			target = &options.CAFile
		default:
			return options, extraArgErr(args[i], command, usage, sessionFlags["connect"])
		}
		if *target != "" {
			return options, ui.RepeatedOption(args[i], command)
		}
		if i+1 == len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "-") {
			return options, ui.MissingOptionValue(args[i], command, example)
		}
		i++
		*target = args[i]
	}
	if options.Controller == "" {
		return options, ui.MissingArgument("--controller", command, usage)
	}
	// Refused here, before a local service starts. The address is not echoed: one with a user name
	// can carry a password.
	if workerconnector.CheckControlPlaneURL(options.Controller) != nil {
		return options, &ui.UsageError{
			Headline: fmt.Sprintf("Invalid value for %q in %q", "--controller", command),
			Cause:    "Use the controller's https:// address, such as https://controller.example.com.\nLeave out any path, query or user name.",
			Rows: [][2]string{
				{"Example:", example},
				{"Help:", ui.HelpCommand(command)},
			},
		}
	}
	for _, path := range []*string{&options.TokenFile, &options.CAFile} {
		if *path != "" {
			resolved, err := filepath.Abs(*path)
			if err != nil {
				return options, err
			}
			*path = resolved
		}
	}
	var err error
	options.State, err = sessionStatePath(options.State)
	return options, err
}

// tokenFileRefusal is the block for a token file the worker cannot use: the check it failed, and
// what fixes it, as a command when one does.
func tokenFileRefusal(err error) error {
	cause := "co:op found: " + err.Error() + "."
	var rows [][2]string
	var unusable *workerconnector.TokenFileError
	if errors.As(err, &unusable) {
		cause = sentence(unusable.Problem)
		if unusable.Advice != "" {
			cause += "\n" + unusable.Advice
		}
		if unusable.Shared {
			if word, ok := ui.ShellWord(unusable.Path); ok {
				rows = append(rows, [2]string{"Make it private:", "chmod 600 " + word})
			} else {
				cause += "\nMake it private with chmod 600."
			}
		}
	}
	rows = append(rows, [2]string{"Help:", ui.HelpCommand("coop sessions connect")})
	return ui.CommandFailed("Could not use the enrollment token file", cause, rows...)
}

// savedIdentityRefusal is the block for a saved identity this worker cannot use, by what is wrong with
// it. None is replaced, with a token or without: the saved identity is the worker's only credential.
func savedIdentityRefusal(saved *workerconnector.SavedIdentityError, options sessionConnectOptions) error {
	help := [2]string{"Help:", ui.HelpCommand("coop sessions connect")}
	file := ui.SafeInline(saved.Path)
	switch {
	case saved.Controller != "":
		return ui.CommandFailed("The saved worker identity is for another controller",
			fmt.Sprintf("The identity in %s belongs to %s, not %s.\n",
				ui.SafeInline(filepath.Dir(saved.Path)), saved.Controller, options.Controller)+
				"Use that address for --controller, or a new --state folder with a new --token-file.", help)
	case !saved.Expired.IsZero():
		return ui.CommandFailed("The saved worker identity has expired",
			"Its certificate expired on "+saved.Expired.UTC().Format("2006-01-02 15:04 UTC")+".\n"+
				"co:op will not replace it, even with a new token.\n"+
				"If this machine's clock is right, ask the controller's operator how to recover this worker.", help)
	case saved.Mode != 0:
		cause := fmt.Sprintf("%s has mode %04o.", file, saved.Mode)
		rows := [][2]string{help}
		if word, ok := ui.ShellWord(saved.Path); ok {
			rows = [][2]string{{"Make it private:", "chmod 600 " + word}, help}
		} else {
			cause += "\nMake it private with chmod 600."
		}
		return ui.CommandFailed("The saved worker identity is open to other users", cause, rows...)
	}
	return ui.CommandFailed("The saved worker identity is damaged",
		file+" cannot be read as a worker identity.\n"+
			"co:op will not replace it, even with a new token.\n"+
			"Restore it from a backup, or ask the controller's operator how to recover this worker.", help)
}

// identityRefusal is the block for an identity this worker cannot get or use: a saved one it cannot
// use, a token the controller refused, or a certificate from an authority this machine does not
// trust. All stay that way however long the worker waits. Any other failure keeps its own text.
func identityRefusal(err error, options sessionConnectOptions) error {
	help := [2]string{"Help:", ui.HelpCommand("coop sessions connect")}
	var saved *workerconnector.SavedIdentityError
	var status *workerconnector.IdentityStatusError
	switch {
	case errors.As(err, &saved):
		return savedIdentityRefusal(saved, options)
	case errors.As(err, &status) && status.TokenRefused():
		leftBehind := ""
		if errors.As(err, new(afterLostAnswer)) {
			leftBehind = "An earlier try may have used this token and enrolled a worker before its answer was lost.\n" +
				"If the controller lists the worker the token was for, remove that worker there first.\n"
		}
		return ui.CommandFailed("The controller refused the enrollment token",
			fmt.Sprintf("It answered HTTP %d to the enrollment request.\n", status.Status)+leftBehind+
				"Get a new token from the controller and save it in the file you gave --token-file.", help)
	case workerconnector.ControllerCertificateUntrusted(err):
		store := "the system trust store"
		if options.CAFile != "" {
			store = ui.SafeInline(options.CAFile) // --ca-file replaces the system roots, so the file is the whole store
		}
		return ui.CommandFailed("This machine does not trust the controller's certificate",
			"The authority that signed it is not in "+store+".\n"+
				"If you trust that authority, give --ca-file its certificate file.", help)
	}
	return err
}

// firstConnectionRefusal refuses, before anything starts or is contacted, a connection that has to
// enroll but has no usable token: a state folder holding no saved identity enrolls, and enrolling
// needs one. A saved identity needs none, since enrolling removed the token, so a service restarting
// with the same flag or without it is fine.
func firstConnectionRefusal(state string, options sessionConnectOptions) error {
	if _, err := os.Lstat(filepath.Join(state, "identity.json")); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if options.TokenFile == "" {
		return noTokenRefusal(state, options)
	}
	if err := workerconnector.CheckEnrollmentTokenFile(options.TokenFile); err != nil {
		return tokenFileRefusal(err)
	}
	return nil
}

// noTokenRefusal is the block for a connection with no saved identity and no --token-file. It shows
// this command with a token file added, so it keeps the --state and --ca-file it was given: without
// them the command would enroll in another folder, or fail the certificate check. The address is
// one the transport already accepted, so it has no user name to leak.
func noTokenRefusal(state string, options sessionConnectOptions) error {
	command := "coop sessions connect --controller " + shellword.Quote(options.Controller)
	if options.CAFile != "" {
		command += " --ca-file " + shellword.Quote(options.CAFile)
	}
	if def, err := sessionStatePath(""); err != nil || state != def {
		command += " --state " + shellword.Quote(state)
	}
	return ui.CommandFailed("A first connection needs an enrollment token",
		"No worker identity is saved in "+ui.SafeInline(state)+".\n"+
			"Save the token the controller gave you in a file and pass it with --token-file.",
		[2]string{"Example:", command + " --token-file /path/to/token"},
		[2]string{"Help:", ui.HelpCommand("coop sessions connect")})
}

func runSessionConnect(cfg *config.Config, options sessionConnectOptions) (int, error) {
	state, socket, err := sessionSocketPath(options.State, "")
	if err != nil {
		return 1, err
	}
	transport, err := workerconnector.NewHTTPTransport(workerconnector.HTTPTransportConfig{
		BaseURL: options.Controller, CAFile: options.CAFile, EnrollmentTokenFile: options.TokenFile,
		IdentityFile: filepath.Join(state, "identity.json"),
	})
	if err != nil {
		return 1, err
	}
	// Only after the transport has accepted the address, which a refusal may repeat in its command.
	if err := firstConnectionRefusal(state, options); err != nil {
		return 1, err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	jobSources, err := workerconnector.NewJobSourceStager(transport, state)
	if err != nil {
		return 1, err
	}
	// Repository downloads run in the background, their Git children in process groups of their
	// own: a stop ends them and waits, so none outlives the worker.
	defer jobSources.Close()
	owned, err := startLocalSessionService(ctx, cfg, state, socket, jobSources.RefreshDefault, transport.PublishReview, transport)
	if err != nil {
		return 1, err
	}
	defer owned.stop()
	// Own the state root before enrollment can publish or replace a worker identity.
	ui.Note("Connecting to %s…", options.Controller)
	identity, err := waitForIdentity(ctx, transport.Identity, ui.Warn, time.After)
	if errors.Is(err, context.Canceled) {
		return 0, nil
	}
	if err != nil {
		return 1, identityRefusal(err, options)
	}
	ui.Pass("Worker identity ready: %s", identity.ID)
	privateAPI, err := workerconnector.NewUnixAPI(socket, workerconnector.LocalAPITimeout)
	if err != nil {
		return 1, err
	}
	executor, err := workerconnector.NewExecutor(workerconnector.ExecutorConfig{
		API: privateAPI, BodyTransport: transport, JobSourceStager: jobSources,
		JournalDir: connectorJournalDir(state), Now: time.Now, WorkerID: identity.ID,
	})
	if err != nil {
		return 1, err
	}
	sandbox := sha256.Sum256([]byte(cfg.BaseImage))
	// The free capacity is read for each poll, within a short limit, and a failure is reported.
	// Storage, account usage and capabilities stay off the poll path: a slow storage measurement or
	// provider read must not stall command starts, result delivery or lease renewal (see
	// workerconnector.LiveReports).
	reports := workerconnector.NewLiveReports(privateAPI)
	hello := func(ctx context.Context, clock time.Time) workerproto.WorkerHello {
		capacity := reports.Capacity(ctx, clock, func(err error) { ui.Warn("%v", err) })
		return workerproto.WorkerHello{
			ID: identity.ID, WorkspaceRef: identity.WorkspaceRef, ProtocolVersion: "2",
			// Go appends +dirty to locally built modules. The existing controller wire
			// grammar accepts '-' for the same suffix as our Makefile's git describe.
			BuildVersion: strings.ReplaceAll(resolveVersion(), "+", "-"), ClockAt: clock.UTC(), State: capacity.State,
			SandboxDigest: hex.EncodeToString(sandbox[:]),
			Capabilities:  reports.Capabilities(ctx),
			Storage:       reports.Storage(ctx),
			AccountUsage:  reports.AccountUsage(ctx),
			Capacity:      capacity,
		}
	}
	runner, err := workerconnector.NewConnector(workerconnector.ConnectorConfig{
		Executor: executor, Hello: hello, Now: time.Now, Transport: transport,
	})
	if err != nil {
		return 1, err
	}
	err = runner.Run(ctx, time.Second, func(err error) { ui.Warn("%v", err) })
	if errors.Is(err, context.Canceled) {
		return 0, nil
	}
	return 1, err
}

// waitForIdentity keeps a first connection going while the controller cannot be reached or is not
// ready to answer, as the connector does afterwards, so a worker can start before its controller or
// during its update. Everything else, such as a refused token or a certificate it does not trust,
// stops the command: waiting cannot fix those.
func waitForIdentity(ctx context.Context, identity func(context.Context) (workerconnector.WorkerIdentity, error),
	warn func(string, ...any), after func(time.Duration) <-chan time.Time) (workerconnector.WorkerIdentity, error) {
	wait := 2 * time.Second
	answerLost := false
	for {
		id, err := identity(ctx)
		var status *workerconnector.IdentityStatusError
		notReady := errors.As(err, &status) && status.Temporary()
		if err == nil || !notReady && !workerconnector.ControllerUnreachable(err) || ctx.Err() != nil {
			if err != nil && answerLost {
				err = afterLostAnswer{err}
			}
			return id, err
		}
		answerLost = answerLost || workerconnector.AnswerLost(err)
		problem := "Could not reach the controller"
		if notReady {
			problem = "The controller is not ready"
		}
		warn(problem+" (%s). Trying again in %s.", ui.SafeInline(err.Error()), wait)
		select {
		case <-ctx.Done():
			return id, ctx.Err()
		case <-after(wait):
		}
		wait = min(wait*2, 30*time.Second)
	}
}

// afterLostAnswer is a first connection that failed after an earlier try whose answer never came, so
// that try may have enrolled a worker.
type afterLostAnswer struct{ error }

func (e afterLostAnswer) Unwrap() error { return e.error }

// ownedSessionService is a local service THIS invocation started, and the only one it may stop.
type ownedSessionService struct {
	cancel context.CancelFunc
	done   <-chan error
}

func (o *ownedSessionService) stop() {
	o.cancel()
	<-o.done
}

// Each connection owns its private service and its controller credentials. A live service is
// never reused: it may belong to a different controller, and only its owner can stop it.
func startLocalSessionService(ctx context.Context, cfg *config.Config, state, socket string, refresh sessionsvc.SourceRefresher, publish sessionsvc.ReviewPublisher, transport *workerconnector.HTTPTransport) (*ownedSessionService, error) {
	if _, listening := sessionServiceReady(socket); listening {
		return nil, fmt.Errorf("a session connection is already listening at %s; stop that connection or choose a different --state directory", socket)
	}
	ui.Note("  Starting the local session service…")
	serviceCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan error, 1)
	listening := make(chan struct{})
	go func() {
		done <- serveLocalSession(serviceCtx, cfg, state, socket, refresh, publish, transport, func() { close(listening) })
	}()
	owned := &ownedSessionService{cancel: cancel, done: done}

	deadline := time.Now().Add(sessionReadyWait)
	ownsListener := false
	for {
		if ownsListener {
			if ready, _ := sessionServiceReady(socket); ready {
				ui.Pass("Local session service ready")
				return owned, nil
			}
		}
		select {
		case err := <-done: // it stopped before it was ready — its own error is the whole story
			cancel()
			if err == nil {
				return nil, errors.New("the local session service stopped before it was ready")
			}
			return nil, err
		case <-listening:
			ownsListener = true
			listening = nil
		case <-ctx.Done():
			owned.stop()
			return nil, ctx.Err()
		case <-time.After(sessionReadyPoll):
		}
		if time.Now().After(deadline) {
			owned.stop()
			return nil, fmt.Errorf("the local session service did not become ready within %s", sessionReadyWait)
		}
	}
}

// sessionServiceReady asks the service the same question `coop sessions doctor` asks, over the
// same socket: ready is a PROVED /readyz answer, and listening distinguishes a service that
// answered something from a socket nothing is serving.
func sessionServiceReady(socket string) (ready, listening bool) {
	client := sessionUnixHTTPClient(socket)
	var health sessionDoctorResult
	if err := sessionDoctorGet(client, "/healthz", &health); err != nil {
		return false, sessionSocketLive(socket)
	}
	var state sessionReadyDTO
	if err := sessionDoctorGet(client, "/readyz", &state); err != nil {
		return false, true
	}
	return state.Ready, true
}

// sessionSocketLive reports whether something is accepting on the socket. A socket file that
// refuses connections is a leftover, not a service; anything else — a permission error, a socket
// that accepts but speaks nonsense — is live and must not be disturbed.
func sessionSocketLive(socket string) bool {
	info, err := os.Lstat(socket)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return false
	}
	client := sessionUnixHTTPClient(socket)
	err = sessionDoctorGet(client, "/healthz", &struct{}{})
	return err == nil || !errors.Is(err, syscall.ECONNREFUSED)
}
