package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/networkreport"
	"github.com/AndrewDryga/coop/internal/networkstate"
	containerruntime "github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"github.com/AndrewDryga/coop/internal/ui"
)

const (
	netTestOpenRun   = "0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a"
	netTestOtherOpen = "0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b"
	netTestHostKey   = "SHA256:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU"
)

// netWriteSSHLog writes one run's SSH log where a launch writes it, each line stamped from at.
func netWriteSSHLog(t *testing.T, run, project, mode string, at time.Time, lines ...sshagent.LogLine) {
	t.Helper()
	dir, err := box.SSHRunLogDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	for i, line := range lines {
		line.V, line.Run, line.Project, line.Mode = 1, run, project, mode
		if line.Kind != sshagent.KindLost {
			line.At = at.Add(time.Duration(i) * time.Second).UTC().Format(time.RFC3339)
		}
		data, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(append(data, '\n'))
	}
	if err := os.WriteFile(filepath.Join(dir, run+".jsonl"), b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func netSSHSign(host, user, key string) sshagent.LogLine {
	return sshagent.LogLine{Kind: sshagent.KindSign, Allowed: true, Host: host, Port: 22, User: user, Key: key}
}

func netSSHRefused(kind, reason, host string) sshagent.LogLine {
	line := sshagent.LogLine{Kind: kind, Reason: reason, Host: host}
	if host != "" {
		line.Port = 22
	}
	return line
}

// Every refusal the SSH agent records reads as a sentence in `coop net inspect`, never as its code.
func TestNetSSHExplainsEveryRefusalInWords(t *testing.T) {
	for _, reason := range []string{
		sshagent.ReasonFrameInvalid, sshagent.ReasonRequestRefused, sshagent.ReasonChangeRefused, sshagent.ReasonLockRefused,
		sshagent.ReasonExtensionRefused, sshagent.ReasonAgentUnavailable, sshagent.ReasonAgentRefused, sshagent.ReasonConnectionSpent,
		sshagent.ReasonConnectionLimit, sshagent.ReasonBindRepeated, sshagent.ReasonBindReplayed, sshagent.ReasonBindLimit,
		sshagent.ReasonForwardingRefused, sshagent.ReasonBindSignature, sshagent.ReasonHostKeyUnknown, sshagent.ReasonSignUnbound,
		sshagent.ReasonSignNotUserAuth, sshagent.ReasonSignSession, sshagent.ReasonSignHostKey, sshagent.ReasonSignKey,
		sshagent.ReasonKeyNotAllowed, sshagent.ReasonUserNotApproved,
	} {
		line := netSSHRefused(sshagent.KindSign, reason, "github.com")
		var b bytes.Buffer
		writeNetSSH(&b, ui.Palette{}, sshagent.RunLogFile{Lines: []sshagent.LogLine{line}})
		want := networkstate.DiagnosticReason(reason)
		if got := b.String(); !networkstate.KnownReason(reason) || !strings.Contains(got, "\n        "+want+"\n") || strings.Contains(got, reason) {
			t.Errorf("%s reads:\n%s", reason, got)
		}
	}
}

// A run's SSH section: refusals first, each with why, then the sign-ins counted by server, user and
// key, then what the log did not keep.
func TestNetSSHSectionPutsRefusalsFirst(t *testing.T) {
	spent := netSSHRefused(sshagent.KindSign, sshagent.ReasonConnectionSpent, "")
	spent.Cause = sshagent.ReasonBindReplayed
	unknown := netSSHRefused(sshagent.KindBind, sshagent.ReasonHostKeyUnknown, "")
	unknown.HostKey = netTestHostKey
	change := sshagent.LogLine{Kind: sshagent.KindRequest, Reason: sshagent.ReasonChangeRefused, Request: "remove_all_identities"}
	log := sshagent.RunLogFile{Lost: 3, Lines: []sshagent.LogLine{
		{Kind: sshagent.KindList, Allowed: true, Count: 1},
		netSSHSign("github.com", "git", "SHA256:mine"),
		change, unknown, spent, change,
		netSSHSign("github.com", "git", "SHA256:mine"),
		netSSHSign("deploy.example.com", "deploy", "SHA256:mine"),
	}}
	var b bytes.Buffer
	writeNetSSH(&b, ui.Palette{}, log)
	want := "\n" +
		"  SSH\n" +
		"    ⚠ 4 requests refused\n" +
		"      request remove_all_identities ×2\n" +
		"        co:op's SSH agent refused to add or remove keys: a box may not change your SSH agent.\n" +
		"      unknown server (host key " + netTestHostKey + ") · session binding\n" +
		"        The server presented host key " + netTestHostKey + ", which no approved box.ssh host has. If its owner changed keys, set host_key: under box.ssh to the new fingerprint, then run coop approve.\n" +
		"      sign-in\n" +
		"        co:op's SSH agent refused this because the connection's session binding was refused earlier. co:op's SSH agent refused a session binding it had already seen, as a forwarded or replayed connection sends.\n" +
		"    3 sign-ins\n" +
		"      github.com:22 · sign-in as git · key SHA256:mine ×2\n" +
		"      deploy.example.com:22 · sign-in as deploy · key SHA256:mine\n" +
		"    ⚠ 3 more decisions were not recorded\n"
	if got := b.String(); got != want {
		t.Errorf("SSH section:\n%s\nwant:\n%s", got, want)
	}
	if counts := netSSHCount(log); counts.Signed != 3 || counts.Refused != 4 || counts.text() != "SSH 3 sign-ins, 4 refused, 3 not recorded" {
		t.Errorf("counts = %+v %q", counts, counts.text())
	}
}

func TestNetListedRunsKeepsFirstUsedLogAndExcludesOtherRecordedRuns(t *testing.T) {
	recorded := []networkstate.ExecutionSummary{{ID: "here"}, {ID: "elsewhere"}}
	logs := []sshagent.RunLogFile{
		{Run: "here"}, {Run: "here", Lost: 1}, {Run: "here", Lost: 2},
		{Run: "elsewhere", Lost: 3}, {Run: "open", Lost: 4},
	}
	runs := netListedRuns(recorded[:1], logs, recorded, "")
	if len(runs) != 2 || runs[0].ID != "here" || runs[0].SSH == nil || runs[0].SSH.lost != 1 || runs[1].ID != "open" {
		t.Fatalf("listed runs with tied times = %+v", runs)
	}
}

// `coop net runs` adds what a run's SSH agent did to its row, and lists this project's open runs that
// used SSH from their logs alone. A log whose box never asked for anything, and another project's
// run, are not listed.
func TestNetRunsListsSSHActivityAndOpenRuns(t *testing.T) {
	store := netHostFixture(t)
	project, elsewhere := netFixtureProject(t), netFixtureProject(t)
	recorded := netSealRun(t, store, netRecordRun(t, store, project))
	later := time.Now().Add(time.Hour)
	netWriteSSHLog(t, recorded.ID, project, "filtered", recorded.StartedAt,
		netSSHSign("github.com", "git", "SHA256:mine"), netSSHSign("github.com", "git", "SHA256:mine"),
		netSSHRefused(sshagent.KindSign, sshagent.ReasonUserNotApproved, "github.com"))
	netWriteSSHLog(t, netTestOpenRun, project, "open", later, netSSHSign("deploy.example.com", "deploy", "SHA256:mine"))
	netWriteSSHLog(t, netTestOtherOpen, elsewhere, "open", later, netSSHSign("github.com", "git", "SHA256:mine"))
	netWriteSSHLog(t, strings.Repeat("0c", 16), project, "open", later)
	a := &app{cfg: &config.Config{RepoOverride: project}}
	out := captureStdout(t, func() {
		if code, err := a.cmdNetRuns(nil); code != 0 || err != nil {
			t.Fatalf("coop net runs = (%d, %v)", code, err)
		}
	})
	open := "  " + networkreport.ShortID(netTestOpenRun) + "  "
	if !strings.Contains(out, open) || !strings.Contains(out, "open · SSH 1 sign-in\n") ||
		!strings.Contains(out, " · SSH 2 sign-ins, 1 refused") || strings.Index(out, open) > strings.Index(out, networkreport.ShortID(recorded.ID)) {
		t.Errorf("listing:\n%s", out)
	}
	for _, absent := range []string{networkreport.ShortID(netTestOtherOpen), "0c0c0c0c"} {
		if strings.Contains(out, absent) {
			t.Errorf("listed %s:\n%s", absent, out)
		}
	}
	var listing netListingJSON
	if err := json.Unmarshal([]byte(captureStdout(t, func() {
		if code, err := a.cmdNetRuns([]string{"--json"}); code != 0 || err != nil {
			t.Fatalf("coop net runs --json = (%d, %v)", code, err)
		}
	})), &listing); err != nil {
		t.Fatal(err)
	}
	if len(listing.Runs) != 2 || listing.Runs[0].ID != netTestOpenRun || listing.Runs[0].Mode != "open" ||
		listing.Runs[0].SSH == nil || listing.Runs[0].SSH.Signed != 1 || listing.Runs[1].Mode != "" ||
		listing.Runs[1].SSH == nil || listing.Runs[1].SSH.Signed != 2 || listing.Runs[1].SSH.Refused != 1 {
		t.Errorf("listing --json = %+v", listing.Runs)
	}
	all := captureStdout(t, func() {
		if code, err := a.cmdNetRuns([]string{"--all-projects"}); code != 0 || err != nil {
			t.Fatalf("coop net runs --all-projects = (%d, %v)", code, err)
		}
	})
	if !strings.Contains(all, networkreport.ShortID(netTestOtherOpen)) || strings.Contains(all, "0c0c0c0c") {
		t.Errorf("--all-projects left out another project's open run, or listed one that never used SSH:\n%s", all)
	}
}

// `coop net inspect` shows a recorded run's SSH section after its network exceptions, and an open
// run from its SSH log alone: by prefix, or as this project's newest run.
func TestNetInspectShowsSSHAndOpenRuns(t *testing.T) {
	store := netHostFixture(t)
	project := netFixtureProject(t)
	recorded := netSealRun(t, store, netRecordRun(t, store, project))
	netWriteSSHLog(t, recorded.ID, project, "filtered", recorded.StartedAt,
		netSSHSign("github.com", "git", "SHA256:mine"), netSSHRefused(sshagent.KindSign, sshagent.ReasonKeyNotAllowed, "github.com"))
	a := &app{cfg: &config.Config{RepoOverride: project}, rt: containerruntime.Runtime{Name: "fixture-runtime"}, rtSet: true} // inspect tries the run's cleanup once
	inspect := func(t *testing.T, args ...string) string {
		t.Helper()
		return captureStdout(t, func() {
			if code, err := a.cmdNetRun("inspect", args); code != 0 || err != nil {
				t.Fatalf("coop net inspect %v = (%d, %v)", args, code, err)
			}
		})
	}
	got := inspect(t, recorded.ID[:8])
	section := "\n  SSH\n    ⚠ 1 request refused\n      github.com:22 · sign-in\n        " +
		networkstate.DiagnosticReason(sshagent.ReasonKeyNotAllowed) + "\n    1 sign-in\n      github.com:22 · sign-in as git · key SHA256:mine\n"
	if !strings.Contains(got, section+"\nFull details: coop net inspect "+recorded.ID+" --json\n") {
		t.Errorf("inspect:\n%s\nwant the section:\n%s", got, section)
	}
	var withSSH struct {
		ID  string     `json:"id"`
		SSH netSSHJSON `json:"ssh"`
	}
	if err := json.Unmarshal([]byte(inspect(t, recorded.ID[:8], "--json")), &withSSH); err != nil {
		t.Fatal(err)
	}
	if withSSH.SSH.Signed != 1 || withSSH.SSH.Refused != 1 || len(withSSH.SSH.Events) != 2 ||
		withSSH.SSH.Events[1].Reason != sshagent.ReasonKeyNotAllowed || withSSH.SSH.Events[1].Message != networkstate.DiagnosticReason(sshagent.ReasonKeyNotAllowed) {
		t.Errorf("inspect --json ssh = %+v", withSSH.SSH)
	}

	netWriteSSHLog(t, netTestOpenRun, project, "open", time.Now().Add(time.Hour), netSSHSign("deploy.example.com", "deploy", "SHA256:mine"))
	want := "Open run " + netTestOpenRun + "\n\n  SSH\n    1 sign-in\n      deploy.example.com:22 · sign-in as deploy · key SHA256:mine\n" +
		"\nFull details: coop net inspect " + netTestOpenRun + " --json\n"
	for _, args := range [][]string{{netTestOpenRun[:6]}, nil} {
		if got := inspect(t, args...); got != want {
			t.Errorf("inspect %v:\n%s\nwant:\n%s", args, got, want)
		}
	}
	var open netSSHRunJSON
	if err := json.Unmarshal([]byte(inspect(t, netTestOpenRun[:6], "--json")), &open); err != nil {
		t.Fatal(err)
	}
	if open.ID != netTestOpenRun || open.Mode != "open" || open.SSH == nil || open.SSH.Signed != 1 {
		t.Errorf("inspect --json of an open run = %+v", open)
	}
	if strings.Contains(inspect(t, netTestOpenRun[:6], "--json"), project) {
		t.Error("inspect --json published the project's path")
	}
}

// `coop net blocked` finds the SSH agent's refusals of a host, beside the gateway's own refusal of
// it in the same run, and a server with no host by the host key it offered.
func TestNetBlockedFindsSSHRefusals(t *testing.T) {
	store := netHostFixture(t)
	project := netFixtureProject(t)
	at := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	port := 22
	denial := netDenial("d1", 1, "ssh_denied", "ssh_host_unapproved", "deploy.example.com", at)
	denial.Port = &port
	recorded := netSealRun(t, store, netRecordRun(t, store, project), denial)
	netWriteSSHLog(t, recorded.ID, project, "filtered", recorded.StartedAt,
		netSSHRefused(sshagent.KindSign, sshagent.ReasonUserNotApproved, "deploy.example.com, deploy2.example.com"))
	unknown := netSSHRefused(sshagent.KindBind, sshagent.ReasonHostKeyUnknown, "")
	unknown.HostKey = netTestHostKey
	netWriteSSHLog(t, netTestOpenRun, project, "open", time.Now().Add(time.Hour),
		unknown, netSSHRefused(sshagent.KindSign, sshagent.ReasonAgentRefused, "github.com"), netSSHRefused(sshagent.KindSign, sshagent.ReasonAgentRefused, "github.com"))
	a := &app{cfg: &config.Config{RepoOverride: project}}
	blocked := func(t *testing.T, code int, args ...string) string {
		t.Helper()
		return captureStdout(t, func() {
			if got, err := a.netDiagnostic("blocked", args); got != code || err != nil {
				t.Fatalf("coop net blocked %v = (%d, %v)", args, got, err)
			}
		})
	}

	got := blocked(t, 0, "deploy.example.com")
	if !strings.Contains(got, "box.ssh does not list it") || !strings.Contains(got, "\nco:op's SSH agent also refused this host:\n"+
		"  SSH sign-in · 1 attempt\n    "+networkstate.DiagnosticReason(sshagent.ReasonUserNotApproved)+"\n") {
		t.Errorf("blocked beside the gateway:\n%s", got)
	}
	got = blocked(t, 0, "deploy2.example.com")
	if !strings.HasPrefix(got, "deploy2.example.com:22 was blocked\n") || !strings.Contains(got, networkstate.DiagnosticReason(sshagent.ReasonUserNotApproved)) {
		t.Errorf("blocked, a server sharing the key:\n%s", got)
	}
	got = blocked(t, 0, "github.com")
	want := "github.com:22 was blocked\n  Run " + networkreport.ShortID(netTestOpenRun) + " · "
	if !strings.HasPrefix(got, want) || !strings.HasSuffix(got, " · sign-in\n\n"+networkstate.DiagnosticReason(sshagent.ReasonAgentRefused)+" It happened 2 times.\n") {
		t.Errorf("blocked in an open run:\n%s", got)
	}
	got = blocked(t, 0, netTestHostKey)
	if !strings.HasPrefix(got, "unknown server (host key "+netTestHostKey+") was blocked\n") || !strings.Contains(got, "set host_key: under box.ssh") {
		t.Errorf("blocked by host key:\n%s", got)
	}
	var explanation netExplanation
	if err := json.Unmarshal([]byte(blocked(t, 0, netTestHostKey, "--json")), &explanation); err != nil {
		t.Fatal(err)
	}
	if explanation.RunID != netTestOpenRun || len(explanation.SSH) != 1 || explanation.SSH[0].HostKey != netTestHostKey ||
		explanation.SSH[0].Reason != sshagent.ReasonHostKeyUnknown || len(explanation.Causes) != 0 {
		t.Errorf("blocked --json by host key = %+v", explanation)
	}
	other := "SHA256:" + strings.Repeat("A", 43)
	if got := blocked(t, 1, other); got != "No recorded block for the server with host key "+other+" in this project's runs.\n" {
		t.Errorf("an unseen host key:\n%s", got)
	}
	if got := blocked(t, 1, "github.com", "--run", recorded.ID[:8]); !strings.Contains(got, "No recorded block for github.com in run") {
		t.Errorf("--run keeps to its run:\n%s", got)
	}
	if code, err := a.netDiagnostic("blocked", []string{"SHA256:short"}); code != 2 || err == nil {
		t.Errorf("a malformed host key = (%d, %v)", code, err)
	}
}

// A host that only ever ran open boxes has SSH logs and no network state: blocked still answers.
func TestNetBlockedReadsSSHLogsWithoutNetworkState(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	project := netFixtureProject(t)
	netWriteSSHLog(t, netTestOpenRun, project, "open", time.Now(), netSSHRefused(sshagent.KindSign, sshagent.ReasonKeyNotAllowed, "github.com"))
	a := &app{cfg: &config.Config{RepoOverride: project}}
	got := captureStdout(t, func() {
		if code, err := a.netDiagnostic("blocked", []string{"github.com"}); code != 0 || err != nil {
			t.Fatalf("coop net blocked = (%d, %v)", code, err)
		}
	})
	if !strings.HasPrefix(got, "github.com:22 was blocked\n") {
		t.Errorf("blocked with only SSH logs:\n%s", got)
	}
}
