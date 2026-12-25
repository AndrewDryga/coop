package loop

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/ladder"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/testutil/nativeauth"
)

func target(provider, account string) agents.Target {
	return agents.Target{Provider: provider, Accounts: []string{account}}
}

// The frozen policy has to cover every rung the run may rotate onto — including
// a review stage running on a DIFFERENT provider than the work loop. A rung
// admission never saw would meet a mid-drain denial instead of a launch refusal.
func TestNetworkAdmissionSpecCoversEveryLadderRung(t *testing.T) {
	cfg := &config.Config{Homes: true, Cache: true}
	work := ladder.NewRotation([]agents.Target{target("claude", "work"), target("claude", "personal")})
	signoff := ladder.NewRotation([]agents.Target{target("codex", "work")})
	verify := ladder.NewRotation([]agents.Target{target("antigravity", "work")})

	spec := networkAdmissionSpec(cfg, "/repo", "img", "claude", nil, []agents.Target{target("grok", "work")}, work, signoff, nil, verify)

	if spec.Repo != "/repo" || spec.Image != "img" || spec.Agent != "claude" || !spec.Homes || !spec.Cache {
		t.Fatalf("admission spec = %+v, want the run's own repo/image/lead and mount toggles", spec)
	}
	var providers []string
	for _, peer := range spec.Peers {
		if !slices.Contains(providers, peer.Provider) {
			providers = append(providers, peer.Provider)
		}
	}
	slices.Sort(providers)
	if want := []string{"antigravity", "claude", "codex", "grok"}; !slices.Equal(providers, want) {
		t.Errorf("credential scope = %q, want every rung and peer %q", providers, want)
	}
}

func TestLoopAdmissionBrokersAKeyBesideSignedInTeammates(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), HomeInBox: "/home/node", Homes: true, Egress: "filtered"}
	if err := os.WriteFile(cfg.EnvFile(), []byte("ANTHROPIC_API_KEY=inert-provider-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	seed := func(provider, account string) {
		t.Helper()
		stage := t.TempDir()
		if err := os.Chmod(stage, 0700); err != nil {
			t.Fatal(err)
		}
		for name, data := range nativeauth.Files(t, provider, account) {
			if err := os.WriteFile(filepath.Join(stage, name), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := box.ImportNativeSignIn(t.Context(), cfg, provider, account, stage); err != nil {
			t.Fatal(err)
		}
	}
	work := ladder.NewRotation([]agents.Target{target("claude", "default")})
	spec := networkAdmissionSpec(cfg, "/repo", "img", "claude", nil, nil, work)
	if bundles, err := box.NetworkProviderBundles(t.Context(), cfg, spec); err != nil || len(bundles) != 0 {
		t.Fatalf("API-key origins escaped the broker: %#v, %v", bundles, err)
	}

	// Subscription peers use the same host-only boundary: no provider API is
	// granted directly to the workload, regardless of authentication family.
	seed("codex", "default")
	spec = networkAdmissionSpec(cfg, "/repo", "img", "claude", nil, []agents.Target{target("codex", "default")}, work)
	if bundles, err := box.NetworkProviderBundles(t.Context(), cfg, spec); err != nil || len(bundles) != 0 {
		t.Fatalf("signed-in peer origins escaped the broker: %#v, %v", bundles, err)
	}

	seed("claude", "personal")
	mixed := ladder.NewRotation([]agents.Target{target("claude", "default"), target("claude", "personal")})
	spec = networkAdmissionSpec(cfg, "/repo", "img", "claude", nil, nil, mixed)
	if bundles, err := box.NetworkProviderBundles(t.Context(), cfg, spec); err != nil || len(bundles) != 0 {
		t.Fatalf("mixed families did not retain one broker boundary: %#v, %v", bundles, err)
	}
	missing := ladder.NewRotation([]agents.Target{target("claude", "missing")})
	spec = networkAdmissionSpec(cfg, "/repo", "img", "claude", nil, nil, missing)
	if _, err := box.NetworkProviderBundles(t.Context(), cfg, spec); err == nil {
		t.Fatal("missing rotation account silently admitted")
	}
}

// The report arrives from inside the launch, while the live bar owns the
// terminal. Nothing may print there: the block belongs between iterations.
func TestNetworkLogPrintsBetweenIterationsNotDuringOne(t *testing.T) {
	log := newNetworkLog()
	report := box.NetworkReport{
		RunID: "run-1",
		Denials: []box.NetworkDenial{
			{Destination: "a.example", Name: "a.example", Basis: "dns", Count: 4},
			{Destination: "b.example", Name: "b.example", Basis: "tls", Count: 1},
		},
		Alerts: []string{"denial_burst (warning): open over 5000ms, threshold 20 denials"},
		Event:  "ev-9",
	}
	log.setStage("Task attempt 1")
	if during := captureStderr(t, func() { log.record(report) }); during != "" {
		t.Fatalf("recording a report printed %q while the bar was up", during)
	}
	out := captureStderr(t, log.finishIteration)
	for _, want := range []string{
		"⚠ Task attempt 1 could not reach 2 remote addresses",
		"a.example · DNS · blocked 4 times",
		"b.example · TLS · blocked 1 time",
		"The network filter raised an alert",
		"denial_burst (warning)",
		"Explain: coop net blocked a.example --run run-1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("iteration block %q is missing %q", out, want)
		}
	}
	// One pointer per block: the named lookup, never a second command beside it that opens the
	// same explanation by its evidence id.
	if n := strings.Count(out, "coop net blocked "); n != 1 || strings.Contains(out, "ev-9") {
		t.Errorf("iteration block offers %d lookups, want only the named one:\n%s", n, out)
	}
	if log.runID() != "run-1" {
		t.Errorf("stage telemetry run id = %q, want run-1", log.runID())
	}
	if again := captureStderr(t, log.finishIteration); again != "" {
		t.Errorf("a second drain reprinted %q", again)
	}
	if id := log.runID(); id != "" {
		t.Errorf("run id after an iteration with no filtered box = %q, want empty", id)
	}
}

// Nothing refused and no alert is the ordinary case in an overnight drain. It
// must cost zero lines — per iteration and at the close.
func TestNetworkLogIsSilentWhenNothingWasRefused(t *testing.T) {
	log := newNetworkLog()
	log.record(box.NetworkReport{RunID: "run-1", Allowed: "allowed: 3 connections, 0 B sent, 0 B received"})
	if out := captureStderr(t, log.finishIteration); out != "" {
		t.Errorf("a clean iteration printed %q", out)
	}
	if out := captureStderr(t, log.summary); out != "" {
		t.Errorf("a clean run printed a closing summary: %q", out)
	}
}

func TestNetworkLogSummaryRanksAndPointsAtTheReceipts(t *testing.T) {
	log := newNetworkLog()
	log.record(box.NetworkReport{RunID: "run-1", Denials: []box.NetworkDenial{
		{Destination: "a.example", Basis: "dns", Count: 2},
		{Destination: "b.example", Basis: "tls", Count: 9},
	}})
	log.finishIteration()
	log.record(box.NetworkReport{RunID: "run-2", Denials: []box.NetworkDenial{
		{Destination: "a.example", Basis: "dns", Count: 5},
		{Destination: "c.example", Basis: "dns", Count: 1},
		{Destination: "d.example", Basis: "dns", Count: 1},
	}, Alerts: []string{"denial_burst"}})
	log.finishIteration()

	out := captureStderr(t, log.summary)
	if !strings.Contains(out, "Traffic to 4 remote addresses was blocked across 2 network runs, with 1 alert") {
		t.Errorf("summary headline missing from %q", out)
	}
	// Ranked by count across the whole run, bounded to three, ties by first seen.
	for _, want := range []string{"b.example · blocked 9 times", "a.example · blocked 7 times", "c.example · blocked 1 time", "Run details: coop net runs"} {
		if !strings.Contains(out, want) {
			t.Errorf("summary %q is missing %q", out, want)
		}
	}
	if strings.Contains(out, "d.example") {
		t.Errorf("summary %q listed more than the top three", out)
	}
	if again := captureStderr(t, log.summary); again != "" {
		t.Errorf("the closing summary printed twice: %q", again)
	}
}

// The --debug-on-fail shell is a filtered box too: what it could not reach prints when the shell
// ends, under its own name, not after the next attempt under the failed attempt's name.
func TestDebugShellReportsItsOwnNetworkRefusals(t *testing.T) {
	c := New(&config.Config{Shell: "/bin/bash"}, runtime.Runtime{Name: "true"}, "test", Host{})
	c.net = newNetworkLog()
	c.net.setStage("Task attempt 1")
	c.boxRun = func(spec box.RunSpec) (int, error) {
		spec.OnNetworkReport(box.NetworkReport{RunID: "shell-run", Denials: []box.NetworkDenial{
			{Destination: "x.example", Name: "x.example", Basis: "dns", Count: 1},
		}})
		return 0, nil
	}
	out := captureStderr(t, func() { c.debugShell(t.Context(), t.TempDir(), "image", "claude", "", nil) })
	if !strings.Contains(out, "Debug shell could not reach 1 remote address") || strings.Contains(out, "Task attempt 1") {
		t.Errorf("debug shell network report = %q", out)
	}
}

// An alert needs no refusal (a large upload, many new connections), so a run with alerts alone
// says so instead of "Traffic to 0 remote addresses was blocked".
func TestNetworkLogSummaryWithAlertsOnly(t *testing.T) {
	log := newNetworkLog()
	log.record(box.NetworkReport{RunID: "run-1", Alerts: []string{"large_upload"}})
	log.finishIteration()
	out := captureStderr(t, log.summary)
	if !strings.Contains(out, "The network raised 1 alert across 1 network run") || strings.Contains(out, "0 remote addresses") {
		t.Errorf("alerts-only summary = %q", out)
	}
}

// A long line of distinct denied names is exactly what a hostile agent can
// produce, so the iteration line names a few and counts the rest.
func TestNetworkIterationLineStaysBounded(t *testing.T) {
	report := box.NetworkReport{RunID: "r", Omitted: 3}
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		report.Denials = append(report.Denials, box.NetworkDenial{Destination: name, Basis: "dns", Count: 1})
	}
	out := captureStderr(t, func() { printNetworkIteration(report, "Task attempt 7") })
	if !strings.Contains(out, "Task attempt 7 could not reach 8 remote addresses") {
		t.Errorf("block %q does not count the omitted destinations", out)
	}
	for _, want := range []string{"a · DNS", "b · DNS", "c · DNS", "… 5 more remote addresses"} {
		if !strings.Contains(out, want) {
			t.Errorf("block %q is missing %q", out, want)
		}
	}
	if strings.Contains(out, "d · DNS") {
		t.Errorf("block %q named more than three destinations", out)
	}
}

// Admission runs ONCE at the top of the run, and the capture it produced reaches
// every box the loop launches — the work iteration here, and the debug shell.
func TestEveryLoopLaunchCarriesTheRunsCapture(t *testing.T) {
	t.Setenv(tasks.TestLeaseAuthorityRootEnv, t.TempDir())
	repo := t.TempDir()
	root := filepath.Join(repo, tasksRoot)
	if err := os.MkdirAll(filepath.Join(root, stateTodo), 0o755); err != nil {
		t.Fatal(err)
	}
	capture := &box.CapturedEgress{Project: repo, Fingerprint: "fp"}
	var launched []box.RunSpec
	c := &Control{
		cfg: &config.Config{}, capture: capture, net: newNetworkLog(),
		boxRun: func(spec box.RunSpec) (int, error) { launched = append(launched, spec); return 0, nil },
	}
	if _, _, _, _, _, err := c.runIteration(context.Background(), repo, "img", "claude", "", []string{"true"},
		false, false, []string{root}, completionWindowWork, []string{"assigned"}, nil, false, io.Discard, nil, "work", "", nil); err != nil {
		t.Fatalf("iteration: %v", err)
	}
	c.debugShell(t.Context(), repo, "img", "claude", "", nil)
	if len(launched) != 2 {
		t.Fatalf("launched %d boxes, want the iteration and the debug shell", len(launched))
	}
	for i, spec := range launched {
		if spec.CapturedEgress != capture {
			t.Errorf("launch %d ran outside the run's frozen policy (%#v)", i, spec.CapturedEgress)
		}
		if spec.OnNetworkReport == nil {
			t.Errorf("launch %d cannot report what it was refused", i)
		}
		// The loop lists changed Git state for the work attempt it compares across. No other box
		// has a list from the loop, so each prints its own.
		if work := i == 0; spec.GitChangesByCaller != work {
			t.Errorf("launch %d: GitChangesByCaller = %v, want %v", i, spec.GitChangesByCaller, work)
		}
	}
}

// A run that never admitted (open egress) launches with a nil capture and a hook that is safe to
// call.
func TestLoopWithoutFilteredEgressLaunchesUnchanged(t *testing.T) {
	var spec box.RunSpec
	c := &Control{cfg: &config.Config{}, reuseServices: true, boxRun: func(s box.RunSpec) (int, error) { spec = s; return 0, nil }}
	if _, err := c.runBox(box.RunSpec{Image: "img"}); err != nil {
		t.Fatal(err)
	}
	if spec.CapturedEgress != nil {
		t.Errorf("an open run carried a capture: %#v", spec.CapturedEgress)
	}
	if !spec.ReuseServices {
		t.Error("the loop did not pass its unchanged service setup to the work box")
	}
	spec.OnNetworkReport(box.NetworkReport{RunID: "r"}) // a nil log must not panic
}

// A review format repair mounts no project, so it runs under the capture that reaches no service.
func TestLoopRepairsAReviewUnderItsOwnCapture(t *testing.T) {
	run, repair := &box.CapturedEgress{Project: "run"}, &box.CapturedEgress{Project: "repair"}
	for _, tc := range []struct {
		name          string
		repairCapture *box.CapturedEgress
		spec          box.RunSpec
		want          *box.CapturedEgress
	}{
		{"work", repair, box.RunSpec{}, run},
		{"review", repair, box.RunSpec{Review: true}, run},
		{"repair", repair, box.RunSpec{Review: true, FormatCorrection: true}, repair},
		{"repair without service rules", nil, box.RunSpec{Review: true, FormatCorrection: true}, run},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got *box.CapturedEgress
			c := &Control{cfg: &config.Config{}, capture: run, repairCapture: tc.repairCapture,
				boxRun: func(s box.RunSpec) (int, error) { got = s.CapturedEgress; return 0, nil }}
			if _, err := c.runBox(tc.spec); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("launched under %#v, want %#v", got, tc.want)
			}
		})
	}
}

// Only a run whose rules reach a service admits the repair's own capture, and a failure stops the run.
func TestAdmitRepairOnlyForServiceRules(t *testing.T) {
	repair, broken := &box.CapturedEgress{Project: "repair"}, errors.New("unreadable")
	for _, tc := range []struct {
		name     string
		services bool
		err      error
		want     *box.CapturedEgress
		admitted int
	}{
		{"service rules", true, nil, repair, 1},
		{"no service rules", false, nil, nil, 0},
		{"rules that do not read", false, broken, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			admitted := 0
			got, err := admitRepair(func() (bool, error) { return tc.services, tc.err },
				func() (*box.CapturedEgress, error) { admitted++; return repair, nil })
			if got != tc.want || !errors.Is(err, tc.err) || admitted != tc.admitted {
				t.Fatalf("got %#v, %v after %d admissions; want %#v, %v after %d", got, err, admitted, tc.want, tc.err, tc.admitted)
			}
		})
	}
	var open *box.CapturedEgress
	if services, err := open.GrantsServices(); services || err != nil {
		t.Fatalf("an open run reaches services: %v, %v", services, err)
	}
}

// The loop admits before its first box and never again: a run whose admission
// fails stops there, having launched nothing.
func TestLoopRefusesAnUnqualifiedNetworkBeforeAnyBox(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	writeTaskFile(t, filepath.Join(repo, tasksRoot, stateTodo, "2026-01-01-x", "task.md"), "# x\n")
	writeTaskFile(t, filepath.Join(repo, ".agent", "project.yaml"), "box:\n  egress: filtered\n")
	cfg := &config.Config{RepoOverride: repo, ConfigDir: t.TempDir(), Homes: true}
	profileDir := cfg.AgentProfileDir("claude", "default")
	writeTaskFile(t, filepath.Join(profileDir, ".credentials.json"),
		`{"claudeAiOauth":{"accessToken":"access","expiresAt":4102444800000,"scopes":["user:inference"]}}`)
	c := New(cfg, runtime.Runtime{Name: "true"}, "test", Host{})
	c.boxRun = func(box.RunSpec) (int, error) {
		t.Error("a box launched under a network the host never qualified")
		return 0, nil
	}

	code, err := c.Run(RunSpec{Repo: repo, Image: "img", Agent: "claude", Queues: []string{tasksRoot}, Sink: io.Discard})
	if code != 1 || err == nil {
		t.Fatalf("unadmitted filtered loop = (%d, %v), want a refusal", code, err)
	}
	// A filtered launch needs the qualified gateway; this fixture's runtime cannot
	// serve it, so admission refuses at the runtime preflight and names Docker.
	if !strings.Contains(err.Error(), "filtered networking needs Docker or Apple Container") {
		t.Errorf("refusal %q does not name the real reason", err)
	}
}

// A refusal at Coop's OWN gateway is not a place the box could not reach, and the
// loop must not say it was: the iteration block a human watches has to agree with
// `coop net inspect`, which reports those separately. And a refusal whose name the
// evidence never had earns no lookup command — one built from "name withheld"
// cannot run.
func TestNetworkLogSeparatesCoopsOwnGatewayAndOffersNoUnrunnableLookup(t *testing.T) {
	log := newNetworkLog()
	log.setStage("Task attempt 2")
	report := box.NetworkReport{RunID: "run-2", Gateway: 5,
		Denials: []box.NetworkDenial{{Destination: "name withheld", Basis: "tls", Count: 2}}}
	log.record(report)
	out := captureStderr(t, log.finishIteration)
	for _, want := range []string{
		"⚠ Task attempt 2 could not reach 1 remote address",
		"⚠ co:op's own gateway refused 5 requests from inside the box",
		"No destination was recorded, so no rule would have allowed these.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("iteration block %q is missing %q", out, want)
		}
	}
	if strings.Contains(out, "could not reach 6") || strings.Contains(out, "name withheld · TLS · blocked 2 times\n  Explain") {
		t.Errorf("the gateway's own refusals were counted as somewhere the box could not reach:\n%s", out)
	}
	if strings.Contains(out, "Explain:") {
		t.Errorf("the block offers a lookup with no name to look up:\n%s", out)
	}
	// With no name to look up, the retained evidence id is the one pointer the block offers.
	withheld := newNetworkLog()
	withheld.setStage("Task attempt 4")
	withheld.record(box.NetworkReport{RunID: "run-4", Event: "ev-4",
		Denials: []box.NetworkDenial{{Destination: "name withheld", Basis: "tls", Count: 1}}})
	if got := captureStderr(t, withheld.finishIteration); !strings.Contains(got, "To see why: coop net blocked ev-4 --run run-4") {
		t.Errorf("a block whose refusal has no name offers no pointer at all:\n%s", got)
	}
	// A report that is ONLY the gateway's own refusals still prints — and still is
	// not traffic.
	quiet := newNetworkLog()
	quiet.setStage("Task attempt 3")
	quiet.record(box.NetworkReport{RunID: "run-3", Gateway: 1})
	only := captureStderr(t, quiet.finishIteration)
	if !strings.Contains(only, "⚠ co:op's own gateway refused 1 request from inside the box") {
		t.Errorf("a gateway-only iteration said nothing:\n%s", only)
	}
	if strings.Contains(only, "could not reach") {
		t.Errorf("a gateway-only iteration claimed the box could not reach something:\n%s", only)
	}
}

// Coop's credential broker refuses a provider request that overlaps a slow read of the agent's
// sign-in, and the provider stays allowed. The block says so in plain words, apart from the
// addresses the box could not reach, and offers no command for it. A real block beside it keeps
// today's wording, lookup and pointer, and only the real block reaches the closing tally.
func TestNetworkLogSaysASlowSignInReadIsNotABlockedAddress(t *testing.T) {
	const held = "co:op briefly refused provider requests while the host was slow to read the agent's sign-in"
	log := newNetworkLog()
	log.setStage("Task attempt 1")
	log.record(box.NetworkReport{RunID: "run-1", Denials: []box.NetworkDenial{
		{Destination: "chatgpt.com", Name: "chatgpt.com", Basis: "admission", Count: 4, SlowSignIn: true},
		{Destination: "api.anthropic.com", Name: "api.anthropic.com", Basis: "admission", Count: 1, SlowSignIn: true},
	}})
	out := captureStderr(t, log.finishIteration)
	for _, want := range []string{"⚠ Task attempt 1: " + held, "chatgpt.com · 4 requests", "api.anthropic.com · 1 request"} {
		if !strings.Contains(out, want) {
			t.Errorf("iteration block %q is missing %q", out, want)
		}
	}
	for _, unwanted := range []string{"could not reach", "blocked", "coop net"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("a slow sign-in read was reported as a block (%q):\n%s", unwanted, out)
		}
	}
	if closing := captureStderr(t, log.summary); closing != "" {
		t.Errorf("a run whose only refusals were slow sign-in reads printed a closing tally: %q", closing)
	}

	log.setStage("Task attempt 2")
	log.record(box.NetworkReport{RunID: "run-2", Event: "ev-2", Denials: []box.NetworkDenial{
		{Destination: "chatgpt.com", Name: "chatgpt.com", Basis: "admission", Count: 3, SlowSignIn: true},
		{Destination: "b.example", Name: "b.example", Basis: "tls", Count: 2},
	}})
	mixed := captureStderr(t, log.finishIteration)
	for _, want := range []string{
		"⚠ Task attempt 2 could not reach 1 remote address",
		"b.example · TLS · blocked 2 times",
		"Explain: coop net blocked b.example --run run-2",
		"⚠ Task attempt 2: " + held,
		"chatgpt.com · 3 requests",
	} {
		if !strings.Contains(mixed, want) {
			t.Errorf("iteration block %q is missing %q", mixed, want)
		}
	}
	if strings.Contains(mixed, "chatgpt.com · admission") || strings.Contains(mixed, "coop net blocked chatgpt.com") {
		t.Errorf("the slow sign-in read was listed with the real block:\n%s", mixed)
	}
	// It prints last, so the real block's commands never sit under it as if they were its own.
	if i := strings.Index(mixed, held); i >= 0 && (strings.Contains(mixed[i:], "coop net") || strings.Contains(mixed[i:], "b.example")) {
		t.Errorf("a command or the real block follows the slow sign-in read:\n%s", mixed)
	}
	closing := captureStderr(t, log.summary)
	if !strings.Contains(closing, "Traffic to 1 remote address was blocked across 2 network runs") ||
		!strings.Contains(closing, "b.example · blocked 2 times") || strings.Contains(closing, "chatgpt.com") {
		t.Errorf("closing tally = %q, want only the real block", closing)
	}
}

// A packet the filter counted has no destination, so the block prints the report's own words for it
// and never a raw-socket term.
func TestNetworkIterationPrintsThePacketTally(t *testing.T) {
	out := captureStderr(t, func() {
		printNetworkIteration(box.NetworkReport{RunID: "r", RawPackets: 4, Raw: "4 packets were blocked", RawAdvice: "Check its own error."}, "Task attempt 7")
	})
	for _, want := range []string{"Task attempt 7: 4 packets were blocked", "Check its own error."} {
		if !strings.Contains(out, want) {
			t.Errorf("block %q is missing %q", out, want)
		}
	}
	if strings.Contains(out, "raw") {
		t.Errorf("block %q still talks about raw packets", out)
	}
}

func (c *Control) runBox(spec box.RunSpec) (int, error) {
	return c.runAttemptBox(spec, iterationRecovery{})
}
