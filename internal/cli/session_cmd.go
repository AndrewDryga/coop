package cli

// Command wiring for `coop sessions`: flag parsing, the CLI's path defaults, the serve loop (its
// caller, session_connect.go, owns signal handling), the doctor command that owns the terminal —
// and the Host adapters that hand internal/sessionsvc the two things a library cannot own for
// itself (the review gate built on this repo's merge image, and a warning line on the terminal).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkctl"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/sessionsvc"
	"github.com/AndrewDryga/coop/internal/ui"
	"github.com/AndrewDryga/coop/internal/workerconnector"
)

func defaultSessionStateRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home: %w", err)
	}
	// Sessions live under HOME whatever XDG_STATE_HOME says, so a test binary reaches the
	// developer's real ones unless the test pointed HOME at a temporary folder (t.TempDir).
	if err := config.CheckTestFolder("HOME", home); err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "coop", "sessions"), nil
}

func sessionSocketPath(state, socket string) (string, string, error) {
	state, err := sessionStatePath(state)
	if err != nil {
		return "", "", err
	}
	if socket == "" {
		socket = filepath.Join(state, "control.sock")
	}
	socket, err = filepath.Abs(filepath.Clean(socket))
	return state, socket, err
}

func sessionStatePath(state string) (string, error) {
	if state == "" {
		var err error
		state, err = defaultSessionStateRoot()
		if err != nil {
			return "", err
		}
	}
	state, err := filepath.Abs(filepath.Clean(state))
	if err != nil {
		return "", fmt.Errorf("resolve session state path: %w", err)
	}
	return state, nil
}

// sessionSyntax is what a sessions subcommand's refusals name: its path, its syntax line, and a
// concrete example for an option given without its value.
type sessionSyntax struct{ command, usage, example string }

var (
	sessionDoctorSyntax = sessionSyntax{"coop sessions doctor", "coop sessions doctor [--socket <path>] [--json]",
		"coop sessions doctor --socket /path/to/control.sock"}
	sessionCompactSyntax = sessionSyntax{"coop sessions compact", "coop sessions compact --backup <path> [--state <path>]",
		"coop sessions compact --backup /path/to/session-backup.sqlite --state /var/lib/coop/sessions"}
	sessionCheckSyntax = sessionSyntax{"coop sessions check", "coop sessions check [--state <path>]",
		"coop sessions check --state /var/lib/coop/sessions"}
	sessionQuiescenceSyntax = sessionSyntax{"coop sessions quiescence", "coop sessions quiescence [--state <path>] [--json]",
		"coop sessions quiescence --state /var/lib/coop/sessions"}
)

// value takes the value of args[i], one of the command's single-value options, refusing a missing
// value and a second copy of the option in the shared block.
func (s sessionSyntax) value(args []string, i int, current string) (string, error) {
	if i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "-") {
		return "", ui.MissingOptionValue(args[i], s.command, s.example)
	}
	if current != "" {
		return "", ui.RepeatedOption(args[i], s.command)
	}
	return args[i+1], nil
}

// refuse refuses an argument none of the command's options claimed, offering the nearest of the
// subcommand's own options for a typo.
func (s sessionSyntax) refuse(arg string) error {
	return extraArgErr(arg, s.command, s.usage, sessionFlags[strings.TrimPrefix(s.command, "coop sessions ")])
}

func parseSessionDoctorFlags(args []string) (socket string, jsonOutput bool, err error) {
	s := sessionDoctorSyntax
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--json":
			if jsonOutput {
				return "", false, ui.RepeatedOption(args[i], s.command)
			}
			jsonOutput = true
		case "--socket":
			if socket, err = s.value(args, i, socket); err != nil {
				return "", false, err
			}
			i++
		default:
			return "", false, s.refuse(args[i])
		}
	}
	return socket, jsonOutput, nil
}

func parseSessionCompactFlags(args []string) (state, backup string, err error) {
	s := sessionCompactSyntax
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--state":
			state, err = s.value(args, i, state)
		case "--backup":
			backup, err = s.value(args, i, backup)
		default:
			err = s.refuse(args[i])
		}
		if err != nil {
			return "", "", err
		}
		i++
	}
	if backup == "" {
		return "", "", ui.MissingArgument("--backup", s.command, s.usage)
	}
	return state, backup, nil
}

func parseSessionCheckFlags(args []string) (state string, err error) {
	s := sessionCheckSyntax
	for i := 0; i < len(args); i++ {
		if args[i] != "--state" {
			return "", s.refuse(args[i])
		}
		if state, err = s.value(args, i, state); err != nil {
			return "", err
		}
		i++
	}
	return state, nil
}

func parseSessionQuiescenceFlags(args []string) (state string, jsonOutput bool, err error) {
	s := sessionQuiescenceSyntax
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--json":
			if jsonOutput {
				return "", false, ui.RepeatedOption(args[i], s.command)
			}
			jsonOutput = true
		case "--state":
			if state, err = s.value(args, i, state); err != nil {
				return "", false, err
			}
			i++
		default:
			return "", false, s.refuse(args[i])
		}
	}
	return state, jsonOutput, nil
}

func runSessionQuiescence(state string, jsonOutput bool) (int, error) {
	state, err := sessionStatePath(state)
	if err != nil {
		return 1, err // no home folder, or a path it could not resolve: the command could not run
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	snapshot, err := session.ReadQuiescence(ctx, state)
	if err != nil {
		return 1, quiescenceFailure(state, err)
	}
	if jsonOutput {
		if err := json.NewEncoder(os.Stdout).Encode(snapshot); err != nil {
			return 1, err
		}
	} else if snapshot.Idle {
		ui.Note("No queued or running work remains in the session store.")
	} else {
		ui.Note("Work remains: %s, %s, %s.", ui.Count(snapshot.ActiveTurns, "turn"), ui.Count(snapshot.ActiveOperations, "operation"), ui.Count(snapshot.ActiveSessions, "active session"))
	}
	if !snapshot.Idle {
		return 3, nil
	}
	return 0, nil
}

// quiescenceFailure explains a store quiescence could not read. It reads the store's own files and
// creates none, so a missing one is named rather than shown as the system call that failed.
func quiescenceFailure(state string, err error) error {
	const headline = "Could not read session work"
	var missing *os.PathError
	if errors.As(err, &missing) && errors.Is(err, os.ErrNotExist) {
		return ui.CommandFailed(headline,
			"There is no "+filepath.Base(missing.Path)+" in "+ui.SafeInline(state)+".\n"+
				"This command reads the session database, with a running service's WAL and index files.",
			[2]string{"", "Check the --state path."})
	}
	return ui.CommandFailed(headline, sentence(sessionsvc.BoundedDetail(err.Error())))
}

// sessionCommands are the `coop sessions` subcommands — the one list the dispatch below, the
// unknown-subcommand correction, the help router and shell completion all read.
var sessionCommands = []string{"connect", "doctor", "check", "quiescence", "compact", "fleet"}

// sessionFlags are each subcommand's flags as its parser accepts them; shell completion reads them,
// and TestSessionsCompletionMatchesTheParsers holds the two together.
var sessionFlags = map[string][]string{
	"connect":    {"--controller", "--token-file", "--state", "--ca-file"},
	"doctor":     {"--socket", "--json"},
	"check":      {"--state"},
	"quiescence": {"--state", "--json"},
	"compact":    {"--state", "--backup"},
}

func (a *app) cmdSessions(args []string) (int, error) {
	if len(args) == 0 {
		return groupHelp("sessions")
	}
	switch args[0] {
	case "fleet":
		return runFleet(args[1:])
	case "connect":
		path, err := parseSessionConnectFlags(args[1:])
		if err != nil {
			return 2, err
		}
		return runSessionConnect(a.cfg, path)
	case "doctor":
		socket, jsonOutput, err := parseSessionDoctorFlags(args[1:])
		if err != nil {
			return 2, err
		}
		return runSessionDoctor(socket, jsonOutput)
	case "quiescence":
		state, jsonOutput, err := parseSessionQuiescenceFlags(args[1:])
		if err != nil {
			return 2, err
		}
		return runSessionQuiescence(state, jsonOutput)
	case "check":
		state, err := parseSessionCheckFlags(args[1:])
		if err != nil {
			return 2, err
		}
		return runSessionCheck(state)
	case "compact":
		state, backup, err := parseSessionCompactFlags(args[1:])
		if err != nil {
			return 2, err
		}
		return runSessionCompact(state, backup)
	default:
		if strings.HasPrefix(args[0], "-") { // an option, never a command's name
			return 2, unknownOptionErr(args[0], "coop sessions", nil)
		}
		return 2, unknownSubcommandErr("sessions", args[0], sessionCommands)
	}
}

func runSessionCompact(state, backup string) (int, error) {
	state, err := sessionStatePath(state)
	if err != nil {
		return 1, err // no home folder, or a path it could not resolve: the command could not run
	}
	backup, err = filepath.Abs(filepath.Clean(backup))
	if err != nil {
		return 1, ui.CommandFailed("Cannot resolve the session backup path", safeErrorText(err))
	}
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	result, err := sessionsvc.CompactSessionState(ctx, state, backup)
	if err != nil {
		return 1, sessionCompactFailure(result, err)
	}
	// Two separate facts, each labeled rather than printed as an unexplained arrow: the logical
	// receipt bytes the rewrite saved, and the allocated database bytes VACUUM reclaimed. Zero
	// legacy receipts is not "nothing happened" — the backup was still made and verified.
	rows := [][2]string{}
	if result.CompactedOperations > 0 {
		ui.OK("Session data compacted")
		rows = append(rows,
			[2]string{"Retry records", fmt.Sprintf("%d compacted", result.CompactedOperations)},
			[2]string{"Record data", byteChange(result.ResultBytesBefore, result.ResultBytesAfter)})
	} else {
		ui.Note("No older retry records needed compaction.")
	}
	rows = append(rows,
		[2]string{"Database", byteChange(result.DatabaseBytesBefore, result.DatabaseBytesAfter)},
		[2]string{"Backup", result.BackupPath + " · " + ui.Bytes(uint64(result.BackupBytes))})
	ui.Note("")
	for _, row := range rows {
		ui.Note("  %s  %s", padRight(row[0], sessionLabelWidth(rows)), row[1])
	}
	ui.Note("")
	ui.Warn("The backup contains private session data")
	ui.Note("  Keep it protected until you no longer need it for recovery.")
	return 0, nil
}

func sessionLabelWidth(rows [][2]string) int {
	w := 0
	for _, row := range rows {
		if n := utf8.RuneCountInString(row[0]); n > w {
			w = n
		}
	}
	return w
}

func byteChange(before, after int64) string {
	return ui.Bytes(uint64(before)) + " → " + ui.Bytes(uint64(after))
}

// sessionCompactFailure says which STAGE failed, from what the run actually proved. A verified
// backup exists only once BackupPath is set (backupSQLiteDatabase removes its own incomplete
// output), and only ErrCompactionUnfinished proves the receipt rewrite committed — a partial
// count does not. Everything else keeps the bounded cause it came with.
func sessionCompactFailure(result sessionsvc.CompactionResult, err error) error {
	detail := sessionsvc.BoundedDetail(err.Error())
	switch {
	case errors.Is(err, sessionsvc.ErrCompactionUnfinished):
		// The marker's own sentence is the stage, which the headline already carries; what a
		// person still needs is the bounded reason under it.
		detail = strings.TrimPrefix(strings.TrimPrefix(detail, sessionsvc.ErrCompactionUnfinished.Error()), "\n")
		return ui.CommandFailed("Could not finish compacting session data",
			"Retry records were compacted, but database space could not be reclaimed.\n"+strings.TrimLeft(detail, ": "),
			[2]string{"Backup:", result.BackupPath})
	case strings.Contains(detail, "another session daemon owns this state root"):
		return ui.CommandFailed("Could not compact session data",
			"The session service is using this data directory.",
			[2]string{"", "Stop the service, then run the command again."})
	case errors.Is(err, fs.ErrExist):
		return ui.CommandFailed("Could not compact session data", "The backup file already exists.\n"+detail,
			[2]string{"", "Choose a new backup path."})
	case strings.Contains(detail, "inspect backup directory"):
		return ui.CommandFailed("Could not compact session data", "The backup file's folder does not exist.\n"+detail,
			[2]string{"", "Create the folder, or choose another backup path."})
	case strings.Contains(detail, "inspect existing session"):
		return ui.CommandFailed("Could not compact session data", "There is no session data at this path.\n"+detail,
			[2]string{"", "Check the --state path."})
	case errors.Is(err, sessionsvc.ErrBackupInsideState):
		// Refused before any backup started: nothing was verified, or failed to verify.
		return ui.CommandFailed("Could not compact session data", "The backup file is inside the session-data directory.",
			[2]string{"", "Choose a backup path outside it."})
	case result.BackupPath == "":
		// Nothing was retained: backupSQLiteDatabase deletes its output when it cannot verify it.
		return ui.CommandFailed("Could not compact session data",
			"The session backup could not be verified.\n"+detail)
	default:
		return ui.CommandFailed("Could not compact session data",
			"The session database could not be prepared for compaction.\n"+detail,
			[2]string{"Backup:", result.BackupPath})
	}
}

// The statuses `coop sessions check` adds to 0 (usable as it is), 1 (could not check) and 2
// (invalid arguments), so an upgrade script can tell a one-way conversion from a refusal.
const (
	sessionCheckConverts = 3
	sessionCheckRefused  = 4
)

// connectorJournalDir is where a worker connection keeps its command journal under the state root.
func connectorJournalDir(state string) string { return filepath.Join(state, "connector") }

// runSessionCheck says what this build would do with a stopped worker's session data before an
// upgrade lets it open them, and changes nothing there.
func runSessionCheck(state string) (int, error) {
	state, err := sessionStatePath(state)
	if err != nil {
		return 1, err // no home folder, or a path it could not resolve: the command could not run
	}
	// Holding the root keeps a service from starting and converting the store during the read.
	release, err := session.HoldStateRoot(state)
	if errors.Is(err, session.ErrStoreInUse) {
		return 1, ui.CommandFailed("Could not check session data",
			"The session service is using this data directory.",
			[2]string{"", "Stop the service, then run the command again."})
	}
	if err != nil {
		return 1, ui.CommandFailed("Could not check session data", sentence(sessionsvc.BoundedDetail(err.Error())))
	}
	defer release()
	store, err := session.CheckStore(state)
	if errors.Is(err, session.ErrNoStateRoot) || errors.Is(err, session.ErrNoSessionData) {
		return 1, ui.CommandFailed("Could not check session data", "There is no session data at "+state+".",
			[2]string{"", "Check the --state path. A worker that has never run has nothing to check."})
	}
	var records []workerconnector.RecordCheck
	var rebuildable, heldCaches, heldPrimaries int
	if err == nil {
		records, err = workerconnector.CheckJournal(connectorJournalDir(state))
	}
	if err == nil {
		var snapshots sessionsvc.CompanionSnapshotCheck
		snapshots, err = sessionsvc.CheckCompanionSnapshots(state)
		rebuildable, heldCaches = snapshots.Rebuildable, snapshots.Held
		records = append(records, workerconnector.RecordCheck{Noun: "companion snapshot receipt",
			Version: snapshots.Version, Current: snapshots.Current, Newer: snapshots.Newer,
			Older: snapshots.Older, Damaged: snapshots.Damaged})
	}
	if err != nil {
		return 1, ui.CommandFailed("Could not check session data", sentence(sessionsvc.BoundedDetail(err.Error())))
	}
	primary, err := sessionsvc.CheckPrimarySnapshots(state)
	heldPrimaries = primary.Held
	records = append(records, workerconnector.RecordCheck{Noun: "primary snapshot receipt",
		Version: primary.Version, Current: primary.Current, Newer: primary.Newer,
		Older: primary.Older, Damaged: primary.Damaged})
	if err != nil {
		return 1, ui.CommandFailed("Could not check session data", sentence(sessionsvc.BoundedDetail(err.Error())))
	}
	code, err := reportSessionCheck(state, store, records)
	if err == nil && rebuildable > 0 {
		ui.Note("  %s will be rebuilt from authorized sources; copied bytes stay preserved.", ui.Count(rebuildable, "copied cache"))
	}
	if err == nil && heldCaches > 0 {
		ui.Note("  %s preserved; included in disk usage.", ui.Count(heldCaches, "held cache"))
	}
	if err == nil && heldPrimaries > 0 {
		ui.Note("  %s will be quarantined; files and history stay on disk.", ui.Count(heldPrimaries, "copied read-only workspace"))
	}
	return code, err
}

func reportSessionCheck(state string, store session.StoreCheck, records []workerconnector.RecordCheck) (int, error) {
	var refusals, damaged []string
	newer, current := store.Status == session.StoreTooNew, 0
	if store.Refusal != nil {
		refusals = append(refusals, sentence(store.Refusal.Error()))
	}
	for _, kind := range records {
		current += kind.Current
		if kind.Newer > 0 {
			newer = true
			refusals = append(refusals, fmt.Sprintf("Found %s from a newer coop build (this build reads version %d).",
				ui.Count(kind.Newer, kind.Noun), kind.Version))
		}
		if kind.Older > 0 {
			refusals = append(refusals, fmt.Sprintf("Found %s older than this build reads (version %d).",
				ui.Count(kind.Older, kind.Noun), kind.Version))
		}
		damaged = append(damaged, kind.Damaged...)
	}
	if len(refusals) > 0 {
		var rows [][2]string
		if newer {
			rows = append(rows, [2]string{"", "Use a newer coop build, such as the one that wrote this data."})
		}
		return sessionCheckRefused, ui.CommandFailed("This build can't use the session data", strings.Join(refusals, "\n"), rows...)
	}
	if len(damaged) > 0 {
		cause := "This build can't read " + ui.Count(len(damaged), "worker record") + ":"
		for i, record := range damaged {
			if i == 3 {
				cause += fmt.Sprintf("\n%d more", len(damaged)-i)
				break
			}
			cause += "\n" + sessionsvc.BoundedDetail(record)
		}
		return 1, ui.CommandFailed("Could not check session data", cause)
	}
	if store.Status == session.StoreEmpty && current == 0 {
		ui.OK("No session data yet")
		ui.Note("  This build will create it in %s.", state)
		return 0, nil
	}
	schema := strconv.Itoa(store.Version)
	switch store.Status {
	case session.StoreEmpty:
		schema = "none yet"
	case session.StoreConverts:
		schema = fmt.Sprintf("%d → %d", store.Version, session.SchemaVersion)
	}
	rows := [][2]string{{"Data", state}, {"Session schema", schema}}
	if current > 0 {
		rows = append(rows, [2]string{"Worker records", strconv.Itoa(current)})
	}
	if store.Status == session.StoreConverts {
		ui.Warn("This build will convert the session data")
	} else {
		ui.OK("This build can use the session data as it is")
	}
	for _, row := range rows {
		ui.Note("  %s  %s", padRight(row[0], sessionLabelWidth(rows)), row[1])
	}
	if store.Status != session.StoreConverts {
		return 0, nil
	}
	ui.Note("")
	ui.Note("  co:op builds with an older session schema can't open it afterwards.")
	ui.Note("  To keep a way back, back up the data directory while the service is stopped.")
	return sessionCheckConverts, nil
}

// serveLocalSession is the private API owned by the controller connection.
func serveLocalSession(ctx context.Context, cfg *config.Config, state, socket string, refresh sessionsvc.SourceRefresher, publish sessionsvc.ReviewPublisher, transport *workerconnector.HTTPTransport, listening func()) error {
	var models sessionsvc.ModelAccess
	var input sessionsvc.WorkspaceInputFetcher
	if transport != nil {
		models = transport
		input = transport.FetchWorkspaceInput
	}

	if err := sessionsvc.EnsureAncestors(filepath.Dir(state)); err != nil {
		return err
	}
	serviceConfig := sessionsvc.Config{
		ModelAccess: models,
		StateRoot:   state, SourceConfig: cfg, Executable: os.Args[0],
		SourceRefresher:       refresh,
		WorkspaceInputFetcher: input,
		ReviewPublisher:       publish,
		Host:                  sessionHost(), Logger: slog.New(slog.NewJSONHandler(os.Stderr, nil)),
		PublicationJournalPruner: func(settled func(string) (bool, error)) (int, error) {
			return workerconnector.PrunePublicationProgress(state, time.Now(), settled)
		},
	}
	service, err := sessionsvc.NewService(serviceConfig)
	if err != nil {
		return err
	}
	defer service.Stop()
	if err := workerconnector.ReclaimInterruptedTransfers(state); err != nil {
		return err
	}
	if err := service.Start(ctx); err != nil {
		return err
	}
	listener, cleanup, err := sessionsvc.ListenSocket(state, socket)
	if err != nil {
		return err
	}
	defer cleanup()
	server := &http.Server{Handler: sessionsvc.NewHTTPHandler(service)}
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	if listening != nil {
		listening()
	}
	select {
	case err := <-serveDone:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), sessionsvc.DefaultStopTimeout)
		shutdownErr := server.Shutdown(shutdownCtx)
		cancel()
		if shutdownErr != nil {
			_ = server.Close()
			<-serveDone
			return shutdownErr
		}
		if err := <-serveDone; err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

// sessionHost is everything the sessions service takes from the host that owns the terminal and
// the merge policy. Each field is one existing cli function, forwarded.
func sessionHost() sessionsvc.Host {
	return sessionsvc.Host{
		ReviewGateFactory: defaultSessionReviewGate,
		Warnf:             ui.Warn,
	}
}

// sessionReviewGateHost is the fork host a daemon's review gate runs on: the service's runtime,
// detected on demand, and a settle every filtered gate repeats — quietly, and never answered once
// for the process, because the daemon outlives any single answer.
func sessionReviewGateHost(cfg *config.Config, rt runtime.Runtime) forkctl.Host {
	ensureRuntime := func() (runtime.Runtime, error) {
		if rt.Name != "" {
			return rt, nil
		}
		return runtime.Detect(cfg.RuntimeName)
	}
	return forkctl.Host{
		EnsureRuntime:      ensureRuntime,
		SettleFilteredRuns: func(gateRuntime runtime.Runtime) { settleNetworkRuns(gateRuntime) },
		// An upgrade's new base is built as a launch builds it, with diagnostics in this review.
		EnsureBaseImage: func(output io.Writer) error {
			gateRuntime, err := ensureRuntime()
			if err != nil {
				return err
			}
			if _, _, ok := box.ManagedBaseRepair(gateRuntime, cfg); !ok {
				return nil
			}
			if output == nil {
				output = os.Stderr
			}
			return box.BuildManagedBase(context.Background(), gateRuntime, cfg, resolveVersion(), output)
		},
	}
}

// defaultSessionReviewGate runs the worker-owned gate command against the disposable candidate.
// Unlike a local fork merge, its box uses the saved controller-job network posture and omits
// project and ambient launch settings. The runtime is detected on demand by the control plane.
func defaultSessionReviewGate(cfg *config.Config, rt runtime.Runtime) sessionsvc.ReviewGate {
	return sessionsvc.ReviewGateFunc(func(ctx context.Context, request sessionsvc.ReviewGateRequest) (sessionsvc.ReviewGateResult, error) {
		if err := ctx.Err(); err != nil {
			return sessionsvc.ReviewGateResult{}, err
		}
		fc := forkctl.New(cfg, rt, sessionReviewGateHost(cfg, rt))
		run, err := fc.ReviewControllerJob(ctx, request)
		if err != nil {
			return sessionsvc.ReviewGateResult{
				Configured: true, Command: run.Command,
				StartupError: sessionsvc.SanitizeReviewText(err.Error(), sessionsvc.MaxReviewErrorBytes),
			}, nil
		}
		if !run.Configured {
			return sessionsvc.ReviewGateResult{}, nil
		}
		return sessionsvc.ReviewGateResult{Configured: true, Passed: run.Passed(), Command: run.Command, ExitCode: run.ExitCode}, nil
	})
}

// sessionReadyDTO decodes /readyz. The service owns the endpoint's shape; the doctor is a client
// of it like any other, so it reads the field it needs rather than importing the server's struct.
type sessionReadyDTO struct {
	Ready bool `json:"ready"`
}

type sessionDoctorResult struct {
	Socket  string `json:"socket"`
	Healthy bool   `json:"healthy"`
	Ready   bool   `json:"ready"`
	Error   string `json:"error,omitempty"`
}

func runSessionDoctor(socket string, jsonOutput bool) (int, error) {
	socketGiven := socket != "" // a named socket keeps its own remedy; the default's is the default service
	_, socket, err := sessionSocketPath("", socket)
	if err != nil {
		return 1, err // no home folder, or a path it could not resolve: the command could not run
	}
	result := sessionDoctorResult{Socket: socket}
	client := sessionUnixHTTPClient(socket)
	healthErr := sessionDoctorGet(client, "/healthz", &result)
	if healthErr == nil {
		result.Healthy = true
	}
	var ready sessionReadyDTO
	readyErr := sessionDoctorGet(client, "/readyz", &ready)
	if readyErr == nil {
		result.Ready = ready.Ready
	}
	if healthErr != nil {
		result.Error = sessionsvc.BoundedDetail(healthErr.Error())
	}
	if readyErr != nil {
		if result.Error != "" {
			result.Error += "; "
		}
		result.Error += sessionsvc.BoundedDetail(readyErr.Error())
	}
	if result.Error == "" && !result.Ready {
		result.Error = "session service is not ready"
	}
	if jsonOutput { // the machine projection is unchanged, with no human header or footer around it
		if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
			return 1, err
		}
		if result.Error != "" || !result.Healthy || !result.Ready {
			return 1, nil
		}
		return 0, nil
	}
	if result.Error == "" && result.Healthy && result.Ready {
		ui.OK("Session service is ready")
		ui.Note("  %s", result.Socket)
		return 0, nil
	}
	return 1, sessionDoctorFailure(result, socketGiven, healthErr)
}

// sessionDoctorFailure names the ACTUAL reason the service could not be used. "Nothing is
// listening" is claimed only for a socket that refused the connection — a permission error, an
// unreadable socket or a malformed response each keeps its own cause. A service that answered but
// is not ready is a different failure from one that is not there. When the user named the socket,
// the remedy stays with THAT service: `coop sessions connect` alone would listen somewhere else.
// connect always needs --controller, so the remedy names it: a hint without it only fails again.
func sessionDoctorFailure(result sessionDoctorResult, socketGiven bool, healthErr error) error {
	start := [2]string{"", "Run coop sessions connect --controller <url> to start it."}
	if socketGiven {
		// coop sessions connect listens at <state>/control.sock, so it can start only a socket of
		// that name; any other path belongs to a service started some other way.
		state := filepath.Dir(result.Socket)
		if filepath.Base(result.Socket) == "control.sock" {
			start = [2]string{"", "Run coop sessions connect --controller <url> --state " + state + " to start the service that listens there."}
		} else {
			start = [2]string{"", "Start the service that listens at " + result.Socket +
				". coop sessions connect listens only at <state>/control.sock."}
		}
	}
	switch {
	case healthErr == nil && !result.Ready:
		return ui.CommandFailed("Session service is not ready",
			"The service responded but cannot accept sessions yet.",
			[2]string{"", "Check the output of coop sessions connect."})
	case errors.Is(healthErr, syscall.ENOENT) || errors.Is(healthErr, syscall.ECONNREFUSED):
		return ui.CommandFailed("Session service is unavailable",
			"No service is listening at "+result.Socket+".", start)
	default:
		return ui.CommandFailed("Session service is unavailable", result.Error, start)
	}
}

func sessionUnixHTTPClient(socket string) *http.Client {
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}
	return &http.Client{Transport: transport, Timeout: 5 * time.Second}
}

func sessionDoctorGet(client *http.Client, path string, value any) error {
	request, err := http.NewRequest(http.MethodGet, "http://unix"+path, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("connect to session socket: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("session endpoint returned HTTP %d", response.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<10)).Decode(value); err != nil {
		return fmt.Errorf("decode session endpoint: %w", err)
	}
	return nil
}
