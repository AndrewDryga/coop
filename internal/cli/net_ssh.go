package cli

import (
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/networkreport"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A run that used SSH has its own log of what its SSH agent allowed and refused
// (sshagent.RunLog), beside the network state. A filtered run's log carries the run's ID, so the
// network views show it with the run; an open run has no network record at all, so its log is the
// whole of what `coop net` knows about it, and it is listed on its own.

// netSSHLogs reads every run's SSH log on this host and how many could not be read.
func netSSHLogs() ([]sshagent.RunLogFile, int, error) {
	dir, err := box.SSHRunLogDir()
	if err != nil {
		return nil, 0, err
	}
	return sshagent.RunLogs(dir)
}

// netSSHUsed says the run's box used its SSH agent at all: a log is opened for every run given
// SSH access, and one whose box never asked for anything has nothing to show.
func netSSHUsed(log sshagent.RunLogFile) bool {
	return len(log.Lines) != 0 || log.Lost != 0
}

// netSSHLogFor is the log of one run, if it used SSH.
func netSSHLogFor(logs []sshagent.RunLogFile, id string) *sshagent.RunLogFile {
	for i := range logs {
		if logs[i].Run == id && netSSHUsed(logs[i]) {
			return &logs[i]
		}
	}
	return nil
}

// netSSHByRun keeps the first used log for each run, as netSSHLogFor does for one run.
func netSSHByRun(logs []sshagent.RunLogFile) map[string]*sshagent.RunLogFile {
	byRun := make(map[string]*sshagent.RunLogFile, len(logs))
	for i, log := range logs {
		if netSSHUsed(log) && byRun[log.Run] == nil {
			byRun[log.Run] = &logs[i]
		}
	}
	return byRun
}

// netSSHOnly are the logs of runs that used SSH and have no network record here (open runs), of
// one project, or of every project when project is "". Newest first.
func netSSHOnly(logs []sshagent.RunLogFile, recorded []networkstate.ExecutionSummary, project string) []sshagent.RunLogFile {
	if len(logs) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(recorded))
	for _, run := range recorded {
		seen[run.ID] = true
	}
	matches := netProjectMatcher(project)
	var out []sshagent.RunLogFile
	for _, log := range logs {
		if !netSSHUsed(log) || seen[log.Run] {
			continue
		}
		if project != "" && !matches(log.Project) {
			continue
		}
		out = append(out, log)
	}
	slices.SortStableFunc(out, func(x, y sshagent.RunLogFile) int { return y.Started.Compare(x.Started) })
	return out
}

// netSSHRunMode is how a run listed from its SSH log alone reached the network: "open", or
// "filtered" for a filtered run whose network record is gone.
func netSSHRunMode(log sshagent.RunLogFile) string {
	if log.Mode == "filtered" {
		return "filtered"
	}
	return "open"
}

// netSSHOnlyRun is the run `coop net inspect` shows from its SSH log alone: the one a reference
// names when no recorded run does, or, with none named, this project's newest run when that is one
// without a network record. nil leaves the answer to the recorded runs.
func (a *app) netSSHOnlyRun(logs []sshagent.RunLogFile, page networkstate.ExecutionPage, ref, command string) (*sshagent.RunLogFile, error) {
	if len(logs) == 0 {
		return nil, nil
	}
	if ref != "" {
		if page.Incomplete || slices.ContainsFunc(page.Executions, func(run networkstate.ExecutionSummary) bool { return strings.HasPrefix(run.ID, ref) }) {
			return nil, nil // the recorded runs answer, or refuse to guess from a partial list
		}
		var matches []sshagent.RunLogFile
		for _, log := range netSSHOnly(logs, page.Executions, "") {
			if strings.HasPrefix(log.Run, ref) {
				matches = append(matches, log)
			}
		}
		switch len(matches) {
		case 0:
			return nil, nil
		case 1:
			return &matches[0], nil
		}
		prefixes := make([]string, 0, len(matches))
		for _, log := range matches {
			prefixes = append(prefixes, log.Run[:min(len(log.Run), len(ref)+networkreport.ShortIDLen)])
		}
		return nil, &ui.UsageError{
			Headline: fmt.Sprintf("Run ID %q matches %d runs", ref, len(matches)),
			Choices:  prefixes,
			Rows:     [][2]string{{"Usage:", command + " <run>"}, {"Help:", ui.HelpCommand(command)}},
		}
	}
	repo, err := netProject(a.cfg.RepoOverride)
	if err != nil {
		return nil, nil // the recorded runs' selection says why
	}
	project := netResolvedPath(repo)
	open := netSSHOnly(logs, page.Executions, project)
	if len(open) == 0 {
		return nil, nil
	}
	if runs := netFilterProject(page.Executions, project); len(runs) != 0 && !open[0].Started.After(runs[0].StartedAt) {
		return nil, nil
	}
	return &open[0], nil
}

// netSSHCounts is what a run's SSH agent did, in the units the run listing shows.
type netSSHCounts struct {
	Signed  int `json:"signed"`
	Refused int `json:"refused"`
	lost    int
}

func netSSHCount(log sshagent.RunLogFile) netSSHCounts {
	counts := netSSHCounts{lost: log.Lost}
	for _, line := range log.Lines {
		switch {
		case line.Kind == sshagent.KindSign && line.Allowed:
			counts.Signed++
		case !line.Allowed:
			counts.Refused++
		}
	}
	return counts
}

// text is the run listing's SSH words: "SSH 2 sign-ins, 1 refused". Decisions the log did not keep
// are said, so a full log never reads as the whole story.
func (c netSSHCounts) text() string {
	parts := []string{ui.Count(c.Signed, "sign-in")}
	if c.Refused != 0 {
		parts = append(parts, strconv.Itoa(c.Refused)+" refused")
	}
	if c.lost != 0 {
		parts = append(parts, strconv.Itoa(c.lost)+" not recorded")
	}
	return "SSH " + strings.Join(parts, ", ")
}

// ------------------------------------------------------------------ text ----

// netSSHWhere is the server a decision was about, host:port, or the host alone when the grants it
// matched differ in port; "" when the decision named none.
func netSSHWhere(line sshagent.LogLine) string {
	switch {
	case line.Host == "":
		return ""
	case line.Port == 0:
		return ui.SafeInline(line.Host)
	}
	return networkreport.HostPort(ui.SafeInline(line.Host), strconv.Itoa(line.Port))
}

// netSSHWhat is what the box asked for, without the server: "sign-in as git · key SHA256:…".
func netSSHWhat(line sshagent.LogLine) string {
	var parts []string
	switch line.Kind {
	case sshagent.KindBind:
		parts = append(parts, "session binding")
	case sshagent.KindSign:
		what := "sign-in"
		if line.User != "" {
			what += " as " + ui.SafeInline(line.User)
		}
		parts = append(parts, what)
	case sshagent.KindRequest:
		if line.Extension != "" {
			parts = append(parts, "extension "+ui.SafeInline(line.Extension))
		} else {
			parts = append(parts, "request "+ui.SafeInline(line.Request))
		}
	case sshagent.KindList:
		parts = append(parts, "key list")
	case sshagent.KindConnection:
		parts = append(parts, "connection")
	default:
		parts = append(parts, ui.SafeInline(line.Kind))
	}
	if line.Key != "" {
		parts = append(parts, "key "+ui.SafeInline(line.Key))
	}
	return strings.Join(parts, " · ")
}

// netSSHLabel is one decision's row: the server, else the server's unknown host key, then what was
// asked for.
func netSSHLabel(line sshagent.LogLine) string {
	where := netSSHWhere(line)
	if where == "" && line.HostKey != "" && line.Reason == sshagent.ReasonHostKeyUnknown {
		where = netSSHUnknownServer(line.HostKey)
	}
	if where == "" {
		return netSSHWhat(line)
	}
	return where + " · " + netSSHWhat(line)
}

func netSSHUnknownServer(hostKey string) string {
	return "unknown server (host key " + ui.SafeInline(hostKey) + ")"
}

// netSSHSentence is why one decision was refused, in plain words. An unknown server names the key it
// offered, and a spent connection says why its binding was refused in the first place.
func netSSHSentence(line sshagent.LogLine) string {
	switch {
	case line.Reason == sshagent.ReasonHostKeyUnknown && line.HostKey != "":
		return "The server presented host key " + ui.SafeInline(line.HostKey) + ", which no approved box.ssh host has. " +
			"If its owner changed keys, set host_key: under box.ssh to the new fingerprint, then run coop approve."
	case line.Reason == sshagent.ReasonConnectionSpent && line.Cause != "":
		return networkstate.DiagnosticReason(line.Reason) + " " + networkstate.DiagnosticReason(line.Cause)
	}
	return networkstate.DiagnosticReason(line.Reason)
}

// netSSHGroup is identical decisions of one run, counted.
type netSSHGroup struct {
	line   sshagent.LogLine // the newest
	label  string
	reason string
	count  int
}

// netSSHGroups groups a run's decisions: refusals by what was asked and why, sign-ins by server,
// user and key. Both in the order each first happened.
func netSSHGroups(lines []sshagent.LogLine) (refused, signed []*netSSHGroup) {
	index := map[string]*netSSHGroup{}
	for _, line := range lines {
		var key string
		switch {
		case !line.Allowed:
			key = "refused " + netSSHLabel(line) + " " + line.Reason + " " + line.Cause
		case line.Kind == sshagent.KindSign:
			key = "signed " + netSSHLabel(line)
		default:
			continue // a key list or a binding that worked is the way to a sign-in, not one
		}
		group := index[key]
		if group == nil {
			group = &netSSHGroup{label: netSSHLabel(line), reason: line.Reason}
			index[key] = group
			if line.Allowed {
				signed = append(signed, group)
			} else {
				refused = append(refused, group)
			}
		}
		group.line = line
		group.count++
	}
	return refused, signed
}

func netTimes(row string, count int) string {
	if count > 1 {
		return row + " ×" + strconv.Itoa(count)
	}
	return row
}

// writeNetSSH is a run's SSH section: what its SSH agent refused, each with why, then the sign-ins
// it signed, counted by server, user and key.
func writeNetSSH(w io.Writer, p ui.Palette, log sshagent.RunLogFile) {
	refused, signed := netSSHGroups(log.Lines)
	fmt.Fprintf(w, "\n  %s\n", "SSH")
	if len(refused) != 0 {
		total := 0
		for _, group := range refused {
			total += group.count
		}
		fmt.Fprintf(w, "    %s %s\n", p.Yellow("⚠"), p.Yellow(ui.Count(total, "request")+" refused"))
		for _, group := range refused {
			fmt.Fprintf(w, "      %s\n        %s\n", netTimes(group.label, group.count), netSSHSentence(group.line))
		}
	}
	total := 0
	for _, group := range signed {
		total += group.count
	}
	switch {
	case total != 0:
		fmt.Fprintf(w, "    %s\n", ui.Count(total, "sign-in"))
		for _, group := range signed {
			fmt.Fprintf(w, "      %s\n", netTimes(group.label, group.count))
		}
	case len(refused) == 0:
		fmt.Fprintln(w, "    no sign-ins")
	}
	if log.Lost != 0 {
		fmt.Fprintf(w, "    %s %s\n", p.Yellow("⚠"), p.Yellow(ui.Count(log.Lost, "more decision was", "more decisions were")+" not recorded"))
	}
	if log.Unreadable != 0 {
		fmt.Fprintf(w, "    %s %s\n", p.Yellow("⚠"), p.Yellow(ui.Count(log.Unreadable, "line", "lines")+" of the SSH log could not be read"))
	}
}

// writeNetSSHRun is `coop net inspect` for a run that has only its SSH log: an open run.
func writeNetSSHRun(w io.Writer, p ui.Palette, log sshagent.RunLogFile) {
	heading := "Open run " + log.Run
	if log.Mode == "filtered" {
		heading = "Network run " + log.Run
	}
	fmt.Fprintf(w, "%s\n", p.Bold(p.Cyan(heading)))
	if log.Mode == "filtered" {
		fmt.Fprintf(w, "\n%s %s\n", p.Yellow("⚠"), p.Yellow("The run's network record is missing; only its SSH log is left"))
	}
	writeNetSSH(w, p, log)
	fmt.Fprintf(w, "\n%s\n", p.Dim("Full details: coop net inspect "+log.Run+" --json"))
}

// ------------------------------------------------------------------ JSON ----

// netSSHJSON is a run's SSH log as `coop net inspect --json` publishes it. An ALLOWLIST, like the
// listing's: the log's project path stays on the host.
type netSSHJSON struct {
	Signed     int               `json:"signed"`
	Refused    int               `json:"refused"`
	Lost       int               `json:"lost,omitempty"`
	Unreadable int               `json:"unreadable,omitempty"`
	Events     []netSSHEventJSON `json:"events"`
}

type netSSHEventJSON struct {
	At        string `json:"at"`
	Conn      int    `json:"conn,omitempty"`
	Kind      string `json:"kind"`
	Allowed   bool   `json:"allowed"`
	Reason    string `json:"reason,omitempty"`
	Message   string `json:"message,omitempty"`
	Cause     string `json:"cause,omitempty"`
	Request   string `json:"request,omitempty"`
	Extension string `json:"extension,omitempty"`
	Host      string `json:"host,omitempty"`
	Port      int    `json:"port,omitempty"`
	User      string `json:"user,omitempty"`
	Key       string `json:"key,omitempty"`
	HostKey   string `json:"host_key,omitempty"`
	Count     int    `json:"count,omitempty"`
}

func netSSHDTO(log sshagent.RunLogFile) *netSSHJSON {
	counts := netSSHCount(log)
	out := &netSSHJSON{Signed: counts.Signed, Refused: counts.Refused, Lost: log.Lost, Unreadable: log.Unreadable,
		Events: make([]netSSHEventJSON, 0, len(log.Lines))}
	for _, line := range log.Lines {
		event := netSSHEventJSON{At: line.At, Conn: line.Conn, Kind: line.Kind, Allowed: line.Allowed, Reason: line.Reason,
			Cause: line.Cause, Request: line.Request, Extension: line.Extension, Host: line.Host, Port: line.Port, User: line.User,
			Key: line.Key, HostKey: line.HostKey, Count: line.Count}
		if !line.Allowed && line.Reason != "" {
			event.Message = netSSHSentence(line)
		}
		out.Events = append(out.Events, event)
	}
	return out
}

// netSSHRunJSON is `coop net inspect --json` for a run that has only its SSH log.
type netSSHRunJSON struct {
	Version int         `json:"version"`
	ID      string      `json:"id"`
	Mode    string      `json:"mode"`
	SSH     *netSSHJSON `json:"ssh"`
}

// netInspectionJSON is a network run's inspection with its SSH log beside it, when it has one.
type netInspectionJSON struct {
	networkstate.Inspection
	SSH *netSSHJSON `json:"ssh,omitempty"`
}

// --------------------------------------------------------------- blocked ----

// netSSHCause is one reason a run's SSH agent refused a server, with how often.
type netSSHCause struct {
	Count   int       `json:"count"`
	Kind    string    `json:"kind"`
	Reason  string    `json:"reason"`
	Message string    `json:"message"`
	Cause   string    `json:"cause,omitempty"`
	Host    string    `json:"host,omitempty"`
	Port    int       `json:"port,omitempty"`
	User    string    `json:"user,omitempty"`
	Key     string    `json:"key,omitempty"`
	HostKey string    `json:"host_key,omitempty"`
	At      time.Time `json:"at"`
	label   string
}

// netSSHCauses are one run's refused bindings and sign-ins for host (on port, unless 0), or, for a
// host key fingerprint, for the server that offered it, grouped by what differed.
func netSSHCauses(log *sshagent.RunLogFile, host string, port int, hostKey string) []netSSHCause {
	if log == nil {
		return nil
	}
	var matching []sshagent.LogLine
	for _, line := range log.Lines {
		if line.Allowed || line.Kind != sshagent.KindBind && line.Kind != sshagent.KindSign {
			continue
		}
		if hostKey != "" && line.HostKey == hostKey ||
			hostKey == "" && netSSHNames(line, host) && (port == 0 || line.Port == 0 || line.Port == port) {
			matching = append(matching, line)
		}
	}
	refused, _ := netSSHGroups(matching)
	out := make([]netSSHCause, 0, len(refused))
	for _, group := range refused {
		line := group.line
		at, _ := time.Parse(time.RFC3339, line.At)
		out = append(out, netSSHCause{Count: group.count, Kind: line.Kind, Reason: line.Reason, Message: netSSHSentence(line),
			Cause: line.Cause, Host: line.Host, Port: line.Port, User: line.User, Key: line.Key, HostKey: line.HostKey, At: at,
			label: netSSHWhat(line)})
	}
	return out
}

// netSSHNames says a decision was about host. One about a key every server sharing it is pinned to
// names each of them, comma-separated, as sshagent records it.
func netSSHNames(line sshagent.LogLine, host string) bool {
	return slices.Contains(strings.Split(line.Host, ", "), host)
}

// writeNetSSHBlocked explains a server's SSH refusals in one run, as writeNetExplanation explains the
// gateway's: the server, the run and when, then each cause in plain words.
func writeNetSSHBlocked(w io.Writer, p ui.Palette, now time.Time, runID, host, hostKey string, causes []netSSHCause) {
	newest := causes[0]
	for _, cause := range causes {
		if cause.At.After(newest.At) {
			newest = cause
		}
	}
	// The host asked about, not the decision's: one decision may name every server sharing a key.
	port := newest.Port
	if slices.ContainsFunc(causes, func(c netSSHCause) bool { return c.Port != port }) {
		port = 0
	}
	title := netSSHWhere(sshagent.LogLine{Host: host, Port: port})
	if hostKey != "" {
		title = netSSHUnknownServer(hostKey)
	}
	fmt.Fprintf(w, "%s\n", p.Bold(p.Cyan(title+" was blocked")))
	detail := "Run " + networkreport.ShortID(runID) + " · " + networkreport.WhenAt(now, newest.At)
	if len(causes) == 1 {
		detail += " · " + newest.label
	}
	fmt.Fprintf(w, "  %s\n", p.Dim(detail))
	if len(causes) == 1 {
		line := newest.Message
		if newest.Count > 1 {
			line += " It happened " + strconv.Itoa(newest.Count) + " times."
		}
		fmt.Fprintf(w, "\n%s\n", line)
		return
	}
	fmt.Fprintln(w)
	for _, cause := range causes {
		fmt.Fprintf(w, "  SSH %s · %s\n    %s\n", cause.label, ui.Count(cause.Count, "attempt"), cause.Message)
	}
}

// writeNetSSHAlso adds a run's SSH refusals under the gateway's explanation of the same host.
func writeNetSSHAlso(w io.Writer, causes []netSSHCause) {
	fmt.Fprintln(w, "\nco:op's SSH agent also refused this host:")
	for _, cause := range causes {
		fmt.Fprintf(w, "  SSH %s · %s\n    %s\n", cause.label, ui.Count(cause.Count, "attempt"), cause.Message)
	}
}
