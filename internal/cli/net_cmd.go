package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkreport"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/networkview"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"github.com/AndrewDryga/coop/internal/ui"
	"go.yaml.in/yaml/v3"
)

// The `coop net` reads answer from retained host evidence and nothing else: no
// container, no daemon probe, no DNS lookup, no policy change, and no directory
// created to report that nothing was found. Top-level `approve`, plus `setup` and `forget`,
// write, and `recover` — explicit, or coop's own bounded attempt before it
// reports an interrupted run's cleanup as incomplete — removes exactly what
// one dead run recorded.

const (
	// netEventMaxBytes bounds ONE rendered view or watch event — not the stream,
	// since a long watch on a busy run is honest work. It matches the retained
	// record envelope the evidence is read from, so an event over it means the
	// evidence is anomalous, not that the run was too busy.
	netEventMaxBytes = 4 << 20
	netWatchPoll     = time.Second
	// netRecentRuns is how many of a project's runs `coop net runs` shows by
	// default: the ones anybody asks about, not the whole history.
	netRecentRuns = 25
	// netWatchDeltaLines bounds what ONE poll may append. An agent can generate
	// arbitrarily many distinct refused names; a watch is not a firehose.
	netWatchDeltaLines = 5
)

// netCommands is the family in the order its help groups them: what a new run
// may reach, what recorded runs did, and the repair coop normally does itself.
var netCommands = []string{"settings", "check", "forget", "runs", "inspect", "blocked", "watch", "export", "setup", "recover"}

// cmdNet routes the restricted-networking family. Bare `coop net` is this
// project's access — what a new run may reach and why — not a listing: `runs`
// owns history.
func (a *app) cmdNet(args []string) (int, error) {
	if len(args) == 0 {
		return a.cmdNetAccess()
	}
	if len(args) == 1 && args[0] == "--json" {
		return a.netAccess(true)
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "settings":
		return a.cmdNetSettings(rest)
	case "setup":
		if err := rejectArgs("net setup", rest); err != nil {
			return 2, err
		}
		return a.cmdNetSetup()
	case "runs":
		return a.cmdNetRuns(rest)
	case "inspect", "watch":
		if verb == "watch" && slices.Contains(rest, "--all-projects") {
			return a.cmdNetWatchAll(rest)
		}
		return a.cmdNetRun(verb, rest)
	case "export":
		return a.cmdNetExport(rest)
	case "check", "blocked":
		return a.netDiagnostic(verb, rest)
	case "forget":
		return a.cmdNetForget(rest)
	case "recover":
		return a.cmdNetRecover(rest)
	default:
		if strings.HasPrefix(verb, "-") { // bare `coop net` takes only --json
			return 2, ui.UnknownOptionAmong(verb, "coop net", []string{"--json"})
		}
		return 2, ui.UnknownSubcommand("net", verb, netCommands)
	}
}

// cmdNetRecover settles the runs a dead supervisor left behind, on demand.
// What it changes is exactly one interrupted run's own resources: containers
// and volumes by recorded id and ownership labels, then a final
// `supervisor_lost` receipt. `coop net inspect` makes the same bounded attempt
// on its own before it reports a cleanup as incomplete.
func (a *app) cmdNetRecover(args []string) (int, error) {
	const command, usage = "coop net recover", "coop net recover [<run>]"
	ref := ""
	for _, arg := range args {
		switch {
		case strings.HasPrefix(arg, "-"):
			return 2, ui.UnknownOptionAmong(arg, command, nil)
		case ref != "":
			return 2, ui.UnexpectedArgument(arg, command, usage)
		default:
			ref = arg
		}
	}
	page, err := netExecutions()
	if err != nil {
		return 1, err
	}
	runID := ""
	if ref != "" {
		if runID, err = netResolveRun(page, ref, command); err != nil {
			return netRunExit(err), err
		}
	}
	// A run is owed a pass while its cleanup is pending or its receipt is unsealed:
	// a coop killed between its own cleanup and its seal leaves only the receipt.
	// Only the cleanup needs a container runtime; the record alone can seal.
	needsRuntime, owed, found := page.Incomplete, page.Incomplete, runID == ""
	for _, run := range page.Executions {
		if runID != "" && run.ID != runID {
			continue
		}
		found = true
		needsRuntime = needsRuntime || run.CleanupPending
		owed = owed || run.CleanupPending || !run.Final
	}
	if !found && !page.Incomplete {
		return 2, netUnknownRunErr(ref)
	}
	if !owed {
		ui.Note("No interrupted network runs need cleanup.")
		return 0, nil
	}
	if needsRuntime {
		if err := a.ensureRuntime(); err != nil {
			return -1, err
		}
	}
	results, err := recoverNetworkRuns(context.Background(), a.rt, runID)
	var unreadable *box.UnreadableNetworkRuns
	if err != nil && !errors.As(err, &unreadable) {
		return 1, err
	}
	if runID == "" {
		// A run whose own coop still owns it, here or on another computer, is that process's to
		// clean up, so an unnamed pass does not list it: it reports what it cleaned or could not.
		results = slices.DeleteFunc(results, func(result box.NetworkRecovery) bool { return result.Live })
	}
	if len(results) == 0 && unreadable == nil {
		ui.Note("No interrupted network runs need cleanup.")
		return 0, nil
	}
	code := 0
	p := ui.For(os.Stdout)
	for _, result := range results {
		if err := netRender(os.Stdout, func(b *bytes.Buffer) { writeNetRecovery(b, p, result) }); err != nil {
			return 1, err
		}
		if len(result.Failures) != 0 || len(result.Pending) != 0 {
			code = 1
		}
	}
	if unreadable != nil {
		// The runs it could read are settled; the ones it could not may still need cleanup, and only
		// the operator can find out what those files are.
		paths := make([]string, len(unreadable.Records))
		for i, path := range unreadable.Records {
			paths[i] = ui.SafeInline(tildeify(path))
		}
		ui.Warning("co:op could not read "+ui.Count(len(paths), "network run record"),
			"So it could not check whether those runs need cleanup:\n"+strings.Join(paths, "\n"),
			"Move each one out of that folder once you have checked it, then run coop net recover again.")
		code = 1
	}
	return code, nil
}

// writeNetRecovery reports what one pass settled. A live or unverifiable
// supervisor is not a failure — its cleanup is that process's job — and an
// external blocker names the one thing only the operator can do about it.
func writeNetRecovery(w io.Writer, p ui.Palette, result box.NetworkRecovery) {
	id := networkreport.ShortID(result.RunID)
	switch {
	case result.Elsewhere:
		fmt.Fprintf(w, "Network run %s was left alone.\n\n  %s\n", id,
			"It was started on another computer or container. The co:op there cleans it up.")
	case result.Live:
		fmt.Fprintf(w, "Network run %s was left alone.\n\n  %s\n", id,
			"Its supervising process is still running, or co:op could not verify that it stopped.")
	case result.Skipped != "":
		writeNetCleanupIncomplete(w, p, id, []string{sentence(netCleanupBlocker(result.Skipped))}, netCleanupRemedy(result.Skipped))
	case len(result.Failures) != 0:
		causes := make([]string, 0, len(result.Failures))
		for _, failure := range result.Failures {
			causes = append(causes, sentence(failure.Error()))
		}
		writeNetCleanupIncomplete(w, p, id, causes, "Full details: coop net inspect "+id+" --json")
	case len(result.Pending) != 0:
		writeNetCleanupIncomplete(w, p, id, netCleanupCauses(result), "Full details: coop net inspect "+id+" --json")
	case len(result.Removed) == 0:
		fmt.Fprintf(w, "Network run %s is already cleaned up.\n", id)
		if result.Sealed {
			fmt.Fprintln(w, "  Wrote its final record.")
		}
	default:
		fmt.Fprintf(w, "%s %s\n  %s\n", p.Green("✓"), p.Bold("Cleaned up network run "+id), netRemovedText(result))
		fmt.Fprintf(w, "\nView the record\n  %s\n", p.Cyan("coop net inspect "+id))
	}
}

// netCleanupCauses states what a partial pass actually did and what is left,
// each as its own fact: what was removed is past, what remains is present, and
// ownership coop could not prove is neither.
func netCleanupCauses(result box.NetworkRecovery) []string {
	var out []string
	if n := result.RemovedContainers; n != 0 {
		out = append(out, ui.Count(n, "temporary container")+" "+netWas(n)+" removed.")
	}
	if n := result.RemovedVolumes; n != 0 {
		out = append(out, ui.Count(n, "temporary volume")+" "+netWas(n)+" removed.")
	}
	// A create Docker may still finish holds back everything it could use, so it is the one cause.
	if result.StillCreating != "" {
		return append(out, "Docker may still be creating a temporary "+result.StillCreating+" for this run. A later cleanup removes it.")
	}
	if result.Unverified != "" {
		return append(out, "co:op could not verify ownership of a remaining "+result.Unverified+".")
	}
	if n := result.PendingContainers; n != 0 {
		out = append(out, netRemaining(n, "temporary container"))
	}
	if n := result.PendingVolumes; n != 0 {
		out = append(out, netRemaining(n, "temporary volume"))
	}
	return out
}

// netRemaining says one leftover resource is still in use — "A temporary
// volume", not "1 temporary volume", because this is prose, not a count.
func netRemaining(n int, noun string) string {
	if n == 1 {
		return "A " + noun + " is still in use."
	}
	return ui.Count(n, noun) + " are still in use."
}

func netWas(n int) string {
	if n == 1 {
		return "was"
	}
	return "were"
}

// writeNetCleanupIncomplete is the one shape an unfinished cleanup takes: the
// warning, the actual causes six spaces in, and the single action that follows.
func writeNetCleanupIncomplete(w io.Writer, p ui.Palette, id string, causes []string, action string) {
	fmt.Fprintf(w, "%s %s\n\n", p.Yellow("⚠"), p.Yellow("Cleanup incomplete for network run "+id))
	for _, cause := range causes {
		fmt.Fprintf(w, "      %s\n", cause)
	}
	fmt.Fprintf(w, "\n  %s\n", action)
}

// netCleanupRemedy is what the operator can do about an external blocker. The
// recovery layer reports the daemon it could not use; everything else is coop's
// own retry, which it performs without being asked.
func netCleanupRemedy(skipped string) string {
	switch {
	case strings.Contains(skipped, "different daemon"):
		return "Reconnect to the original Docker daemon."
	case strings.Contains(skipped, "unavailable"), strings.Contains(skipped, "not available"):
		return "Start Docker; co:op will retry automatically."
	}
	return netRetryRemedy + "."
}

// netRemovedText counts what this pass actually removed. Separate kind counts
// are used only where the record resolved each resource to a kind; otherwise
// they are counted together rather than guessed apart.
func netRemovedText(result box.NetworkRecovery) string {
	containers, volumes := result.RemovedContainers, result.RemovedVolumes
	switch {
	case containers+volumes != len(result.Removed):
		return "Removed " + ui.Count(len(result.Removed), "temporary container and volume", "temporary containers and volumes") + "."
	case volumes == 0:
		return "Removed " + ui.Count(containers, "temporary container") + "."
	case containers == 0:
		return "Removed " + ui.Count(volumes, "temporary volume") + "."
	}
	return "Removed " + ui.Count(containers, "temporary container") + " and " + ui.Count(volumes, "temporary volume") + "."
}

// cmdNetSetup qualifies this host now. A filtered launch does the same on its
// own when it has to; this is for paying the cost ahead of an unattended run,
// or for rechecking a host after a Docker or coop upgrade.
func (a *app) cmdNetSetup() (int, error) {
	if err := a.ensureRuntime(); err != nil {
		return -1, err
	}
	if err := a.rt.EnsureDaemon(); err != nil {
		return -1, err
	}
	err := withNetSetupSignals(func(ctx context.Context) error {
		_, err := box.SetupNetwork(ctx, a.cfg, a.rt, os.Stderr, os.Stderr)
		return err
	})
	if errors.Is(err, box.ErrNetworkSetupFailed) {
		return 1, nil // the transcript already named the failed check and the verdict
	}
	if errors.Is(err, context.Canceled) {
		// A stop is no verdict on the host, so no transcript names one.
		ui.Note("\nSetup stopped. No setup was saved.")
		return interruptedStatus, nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

func withNetSetupSignals(setup func(context.Context) error) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return setup(ctx)
}

// ---------------------------------------------------------------- access ----

func (a *app) cmdNetAccess() (int, error) { return a.netAccess(false) }

// netAccess is coop net, as text or, for a program, as JSON (printNetAccessJSON).
func (a *app) netAccess(asJSON bool) (int, error) {
	repo, err := netProject(a.cfg.RepoOverride)
	if err != nil {
		return 1, err
	}
	ctx := context.Background()
	access, err := box.ProjectNetworkAccess(ctx, a.cfg, repo)
	if err != nil {
		return 1, err
	}
	// A box stuck on service rules nobody asked for yet is refused at every launch, so this view says
	// so too. Under a pending request, the review comes first.
	var services *box.ServicesNeedRules
	if access.Pending == nil || access.Pending.Additive {
		if services, err = box.ProjectServicesRefusal(ctx, a.cfg, repo); err != nil {
			return 1, err
		}
	}
	missing := box.ServiceFilesMissingUnder(a.cfg, repo, access)
	if asJSON {
		return 0, printNetAccessJSON(repo, access, services, missing)
	}
	p := ui.For(os.Stdout)
	return 0, netRender(os.Stdout, func(b *bytes.Buffer) { writeNetAccess(b, p, access, services, missing) })
}

// netPendingNotice is what `coop init` adds after its scaffold, and only when
// this project's network request is actually pending — the same read-only check
// every launch makes, so a fresh or unchanged project costs zero lines. It
// needs no Docker and no store: a host that never ran a filtered box has
// nothing to compare against and stays silent. Like init's other closing blocks,
// whatever it prints starts after a blank line.
func (a *app) netPendingNotice(repo string) {
	access, err := box.ProjectNetworkAccess(context.Background(), a.cfg, repo)
	if err != nil {
		ui.Note("")
		// The error can quote project.yaml or the Compose file, and a box can write both, so it is
		// shown escaped. yaml lists one problem a line: each keeps a line of its own, escaped by
		// itself, so a newline inside a key a box chose cannot start a line of its own.
		var problems *yaml.TypeError
		if errors.As(err, &problems) {
			head, _, _ := strings.Cut(err.Error(), "\n")
			ui.Warn("this project's network access could not be checked: %s", ui.SafeInline(head))
			for _, problem := range problems.Errors {
				ui.Note("  %s", ui.SafeInline(problem))
			}
			return
		}
		ui.Warn("this project's network access could not be checked: %s", ui.SafeInline(err.Error()))
		return
	}
	if access.Pending == nil {
		return
	}
	headline, remedy := netPendingWords(access)
	ui.Note("")
	ui.Warn("%s", headline)
	ui.Note("  %s", access.Pending.Sentence())
	ui.Note("  %s", remedy)
}

// The pending block's two fixed lines: a request nobody approved is the one
// thing that stops a new run, and one command settles it. A request coop approve
// refuses is settled by an edit first, so it gets the second pair.
const (
	netPendingHeadline = "New runs need your approval"
	netPendingReview   = "Review changes: coop approve"
	netRefusedHeadline = "New runs cannot start"
	netRefusedFix      = "Change " + project.File + ", then review it: coop approve"
	// A request that only adds to the approval stops nothing: new runs start without what it adds.
	netOnApprovalHeadline = "New runs use your last approval"
)

// netPendingWords is the headline and the remedy of a pending request.
func netPendingWords(access box.NetworkAccess) (string, string) {
	headline, remedy := netPendingHeadline, netPendingReview
	if access.Refused != nil {
		headline, remedy = netRefusedHeadline, netRefusedFix
	}
	if access.Pending != nil && access.Pending.Additive {
		headline = netOnApprovalHeadline
	}
	return headline, remedy
}

// writeNetAccess answers the one question a person arrives with: what can a
// new run reach, and why. A pending request REPLACES that answer — describing a
// policy no run can start under would be a fiction — and otherwise the view is
// the mode in plain words, the warning a launch prints when COOP_EGRESS widens
// the project's mode, the approved network rules when there are any, and where
// to read more. No project header, no path, no setup or run history: a
// launch sets the host up itself, and `coop net runs` owns history.
func writeNetAccess(w io.Writer, p ui.Palette, access box.NetworkAccess, services *box.ServicesNeedRules, missing []box.MissingServiceFile) {
	if access.Pending != nil {
		writeNetPending(w, p, access)
		return
	}
	fmt.Fprintln(w, netModeExplanation(access.Mode, access.Source))
	if access.Widening != "" {
		fmt.Fprintf(w, "%s %s\n", p.Yellow("⚠"), access.Widening)
	}
	writeApprovedAccess(w, p, access)
	if services != nil {
		fmt.Fprintf(w, "\n%s %s\n\n  %s\n", p.Yellow("⚠"), p.Yellow(services.Headline()), services.TerminalRemedy())
	}
	if len(missing) != 0 {
		files := &box.ServiceFilesMissing{Missing: missing}
		fmt.Fprintln(w)
		for _, row := range files.Rows() {
			fmt.Fprintf(w, "%s %s\n", p.Yellow("⚠"), row)
		}
		fmt.Fprintf(w, "\n  %s.\n", files.Create())
	}
	fmt.Fprintf(w, "\nFor more details see:\n  %s\n", p.Cyan("coop help net"))
}

// writeApprovedAccess lists what this project's approval allows a new run beyond its agent's
// provider: network rules, API secret requests and SSH hosts. coop net and an unchanged coop approve
// show the same list.
func writeApprovedAccess(w io.Writer, p ui.Palette, access box.NetworkAccess) {
	if access.Approval == nil {
		return
	}
	// A provider bundle is included automatically, so it is never listed here as
	// something this project asked for.
	if access.Mode == egress.Filtered && len(access.Approval.Envelope) != 0 {
		fmt.Fprintf(w, "\n%s\n", p.Bold(p.Cyan("APPROVED NETWORK RULES")))
		for _, rule := range access.Approval.Envelope {
			fmt.Fprintf(w, "  %s\n", networkreport.RuleText(rule))
		}
	}
	// A secret the project file dropped is not given to a box, so it is not listed as access.
	if used := access.UsedSecrets(); len(used) != 0 {
		fmt.Fprintf(w, "\n%s\n", p.Bold(p.Cyan("APPROVED SECRETS")))
		for _, name := range slices.Sorted(maps.Keys(used)) {
			fmt.Fprintf(w, "  %s\n", ui.SafeInline(name))
			for _, line := range used[name] {
				fmt.Fprintf(w, "    %s\n", ui.SafeInline(line))
			}
		}
	}
	if len(access.Approval.SSH) != 0 {
		fmt.Fprintf(w, "\n%s\n", p.Bold(p.Cyan("APPROVED SSH")))
		for _, grant := range access.Approval.SSH {
			fmt.Fprintf(w, "  %s\n", sshHostLine(grant))
			fmt.Fprintf(w, "    key %s · %d %s pinned\n", grant.UseKey, len(grant.HostKeys), plural(len(grant.HostKeys), "host key"))
		}
	}
}

// writeNetPending is the same condition a launch refuses on, said where the
// operator can act. It leads with the blocker, states the actual cause the
// admission check returned, then shows what the review would change: a mode
// change in the approve command's own words — with the red warning an
// unrestricted request earns — and the rule diff.
func writeNetPending(w io.Writer, p ui.Palette, access box.NetworkAccess) {
	headline, remedy := netPendingWords(access)
	fmt.Fprintf(w, "%s %s\n", p.Yellow("⚠"), p.Yellow(headline))
	fmt.Fprintf(w, "\n      %s\n", access.Pending.Sentence())
	var approved []egress.Rule
	var approvedMode egress.Mode
	if access.Approval != nil {
		approved, approvedMode = access.Approval.Envelope, access.Approval.Posture
	}
	if access.RequestedMode != approvedMode && (access.Approval != nil || access.RequestedMode == egress.Open) {
		fmt.Fprintln(w)
		writeNetModeChange(w, p, approvedMode, access.RequestedMode)
	}
	if rows := netRuleDiffRows(approved, access.Add, access.Remove, netAccessLabels); len(rows) != 0 {
		fmt.Fprintf(w, "\n  %s\n", "Access:")
		writeNetRuleRows(w, p, rows, 2)
	}
	// box.secrets is part of the same request, so its lines are shown the way the rules are.
	if names, sections := secretChangeRows(access.ApprovedSecrets, access.Secrets, netAccessLabels); len(names) != 0 {
		fmt.Fprintf(w, "\n  %s\n", "Secrets:")
		flags := secretFlags{access.ApprovedSecrets, access.Secrets, access.ApprovedOptional, access.OptionalSecrets}
		writeSecretSections(w, p, names, sections, flags, 4) // each secret sits under the heading
	}
	fmt.Fprintf(w, "\n  %s\n", p.Cyan(remedy))
}

// netModeExplanation is what a new run may reach, and why, in one sentence. The project file is
// named only where it actually selected the mode; every other source keeps its own truthful cause,
// so a host setting, a stored approval or coop's default is never attributed to a file that did not
// decide it. The cause is said as the place a person would go to change it.
func netModeExplanation(mode egress.Mode, source string) string {
	if mode == egress.Filtered {
		reach := "your agent's provider and approved traffic"
		switch source {
		case box.AccessFromApproval:
			return "New runs reach only your agent's provider and the traffic this project approved."
		case box.AccessFromHost:
			return "COOP_EGRESS limits new runs to " + reach + "."
		case box.AccessFromProject:
			return ".agent/project.yaml limits new runs to " + reach + "."
		}
		return "By default, new runs reach only " + reach + "."
	}
	state := "new runs have unrestricted network access."
	if mode == egress.None {
		state = "new runs are offline: an agent cannot reach its provider."
	}
	switch source {
	case box.AccessFromApproval:
		return "As this project approved, " + state
	case box.AccessFromHost:
		return "As COOP_EGRESS sets, " + state
	case box.AccessFromProject:
		return "As set in .agent/project.yaml, " + state
	}
	return "By default, " + state
}

// netModeChange writes the access mode as a diff when it changes: what it was,
// what it becomes, and the red warning an unrestricted request earns. The words
// are the shared mode descriptions, so approve and the access view agree.
func writeNetModeChange(w io.Writer, p ui.Palette, before, after egress.Mode) {
	if before != "" && before != after {
		fmt.Fprintf(w, "  %s\n", p.Dim("- "+netModeDescription(before)))
		fmt.Fprintf(w, "  %s\n", p.Yellow("+ "+netModeDescription(after)))
	} else {
		// Nothing to diff against: the mode is stated once, with no marker.
		fmt.Fprintf(w, "  %s\n", netModeDescription(after))
	}
	if after == egress.Open {
		fmt.Fprintf(w, "  %s\n", p.Red(netOpenWarning))
	}
}

// netRuleLabels is what each row of a rule diff is called. The access view
// labels its rows because a pending request is not access yet: a "+" row there
// is only requested. The approval prompt passes none — its rows are the decision
// itself, and the heading's legend explains the markers (netRuleLegend).
type netRuleLabels struct{ retained, added, removed string }

var netAccessLabels = netRuleLabels{retained: "approved", added: "requested", removed: "removed"}

type netRuleRow struct{ marker, text, label string }

// netRuleDiffRows is the one shape a rule review takes: what stays, what is
// being added, what is being removed — in that order, because that is the order
// the question is asked. Within a group rows sort by the rule text, so the same
// request always reads the same.
func netRuleDiffRows(approved, add, remove []egress.Rule, labels netRuleLabels) []netRuleRow {
	group := func(rules []egress.Rule, marker, label string, skip func(egress.Rule) bool) []netRuleRow {
		var rows []netRuleRow
		for _, rule := range rules {
			if skip != nil && skip(rule) {
				continue
			}
			rows = append(rows, netRuleRow{marker: marker, text: networkreport.RuleText(rule), label: label})
		}
		slices.SortStableFunc(rows, func(x, y netRuleRow) int { return strings.Compare(x.text, y.text) })
		return rows
	}
	retained := group(approved, " ", labels.retained, func(rule egress.Rule) bool {
		return slices.ContainsFunc(remove, func(r egress.Rule) bool { return networkreport.RuleText(r) == networkreport.RuleText(rule) })
	})
	rows := append(retained, group(add, "+", labels.added, nil)...)
	return append(rows, group(remove, "-", labels.removed, nil)...)
}

// writeNetRuleRows prints a rule diff with every label starting past the widest
// rule, measured on PLAIN text so color never shifts the column; a row without a
// label ends at its rule. Additions are yellow because they expand access,
// removals dim because they reduce it — never green for a new grant, and the
// markers carry the meaning without color.
func writeNetRuleRows(w io.Writer, p ui.Palette, rows []netRuleRow, indent int) {
	width := 0
	for _, r := range rows {
		width = max(width, utf8.RuneCountInString(r.text))
	}
	pad := strings.Repeat(" ", indent)
	for _, r := range rows {
		line := pad + r.marker + " " + r.text
		if r.label != "" {
			line = pad + r.marker + " " + ui.PadRight(r.text, width+2) + r.label
		}
		switch r.marker {
		case "+":
			line = p.Yellow(line)
		case "-":
			line = p.Dim(line)
		}
		fmt.Fprintln(w, line)
	}
}

// netRuleLegend explains, once, the markers rows without labels carry — only
// those that appear — so their meaning never depends on color.
func netRuleLegend(p ui.Palette, rows []netRuleRow) string {
	var keys []string
	if slices.ContainsFunc(rows, func(r netRuleRow) bool { return r.marker == "+" }) {
		keys = append(keys, "+ new")
	}
	if slices.ContainsFunc(rows, func(r netRuleRow) bool { return r.marker == "-" }) {
		keys = append(keys, "- removed")
	}
	if len(keys) == 0 {
		return ""
	}
	return " " + p.Dim("("+strings.Join(keys, ", ")+")")
}

// ------------------------------------------------------------------ runs ----

type netRunsOptions struct{ all, allProjects, json bool }

func parseNetRunsFlags(args []string) (netRunsOptions, error) {
	var opts netRunsOptions
	for _, arg := range args {
		switch arg {
		case "--all":
			opts.all = true
		case "--all-projects":
			opts.allProjects = true
		case "--json":
			opts.json = true
		default:
			return opts, extraArgErr(arg, "coop net runs", "coop net runs [--all | --all-projects] [--json]", []string{"--all", "--all-projects", "--json"})
		}
	}
	if opts.all && opts.allProjects {
		return opts, ui.ConflictingOptions("--all", "--all-projects", "coop net runs")
	}
	return opts, nil
}

// netRun is one recorded run as the listing shows it: the retained summary plus
// what that run actually did, read from its own evidence, and whether it is
// still running.
type netRun struct {
	networkstate.ExecutionSummary
	Outcome string
	Live    bool
	// SSH is what the run's SSH agent did, when the run used one. A run with no network record
	// here (an open run) is listed from its SSH log alone, and sshMode is how that run reached the
	// network: "open", or "filtered" for a run whose record is gone.
	SSH     *netSSHCounts
	sshMode string
}

func (a *app) cmdNetRuns(args []string) (int, error) {
	opts, err := parseNetRunsFlags(args)
	if err != nil {
		return 2, err
	}
	index, err := netRunIndex()
	if err != nil {
		return 1, err
	}
	logs, unreadable, err := netSSHLogs()
	if err != nil {
		return 1, err
	}
	page := networkstate.ExecutionPage{Incomplete: index.Incomplete, Unreadable: index.Unreadable + unreadable}
	// Rows start as the index names each run; only the rows shown have their record read.
	recorded := make([]networkstate.ExecutionSummary, 0, len(index.Runs))
	for _, run := range index.Runs {
		recorded = append(recorded, networkstate.ExecutionSummary{ID: run.ID, Project: run.Project, StartedAt: run.StartedAt})
	}
	summaries, project := recorded, ""
	if !opts.allProjects {
		repo, err := netProject(a.cfg.RepoOverride)
		if err != nil {
			return 1, err
		}
		project = netResolvedPath(repo)
		summaries = netFilterProject(summaries, project)
	}
	listed := netListedRuns(summaries, logs, recorded, project)
	var total int
	if opts.allProjects && !opts.json {
		// The text view shows each project's newest runs, so only those have their records read.
		groups := netGroupByProject(listed)
		for i, runs := range groups {
			head, rest, err := netConfirmNewest(runs, netRecentRuns, &page)
			if err != nil {
				return 1, err
			}
			if err := netRunOutcomes(head, true); err != nil {
				return 1, err
			}
			// rest is unread: writeNetRuns counts it in "Showing 25 of N" and never prints it, as
			// head holds 25 rows whenever rest holds any.
			groups[i] = append(head, rest...)
		}
		listed = slices.Concat(groups...)
		total = len(listed)
	} else {
		limit := len(listed) // --all, and --json across projects, show every run
		if !opts.all && !opts.allProjects {
			limit = netRecentRuns
		}
		head, rest, err := netConfirmNewest(listed, limit, &page)
		if err != nil {
			return 1, err
		}
		listed, total = head, len(head)+len(rest)
		if err := netRunOutcomes(listed, !opts.json); err != nil { // the JSON listing carries no ACTIVITY
			return 1, err
		}
	}
	if opts.json {
		return 0, netWriteJSON(os.Stdout, netListingDTO(listed, total, page, opts.allProjects))
	}
	p, now := ui.For(os.Stdout), time.Now()
	return 0, netRender(os.Stdout, func(b *bytes.Buffer) { writeNetRuns(b, p, now, listed, total, opts, page) })
}

// writeNetRuns is the bounded history: one row per run, newest first, with the
// short id every run command accepts. The cross-project view labels each
// project by name and path so no run is unattributed; the project view is one
// table, and says so when it is showing only the newest of more.
func writeNetRuns(w io.Writer, p ui.Palette, now time.Time, runs []netRun, total int, opts netRunsOptions, page networkstate.ExecutionPage) {
	// A listing that could not be read whole says so as part of the answer, so
	// the rows above are never read as the complete history.
	defer func() {
		if page.Incomplete {
			fmt.Fprintf(w, "\n%s %s\n", p.Yellow("⚠"), p.Yellow("Some records could not be listed"))
		}
		if page.Unreadable > 0 {
			fmt.Fprintf(w, "\n%s %s\n", p.Yellow("⚠"), p.Yellow(ui.Count(page.Unreadable, "record")+" could not be read"))
		}
	}()
	if opts.allProjects {
		fmt.Fprintf(w, "%s\n", p.Bold(p.Cyan("Network runs on this host")))
		if len(runs) == 0 {
			fmt.Fprintln(w, "\nNo network runs recorded on this host yet.")
			return
		}
		for _, project := range netGroupByProject(runs) {
			path := project[0].Project
			fmt.Fprintf(w, "\n%s\n  %s\n", p.Bold(filepath.Base(path)), p.Dim(path))
			writeNetRunRows(w, p, now, project[:min(len(project), netRecentRuns)], false)
			if len(project) > netRecentRuns {
				// The path above is where `coop net runs --all` lists the rest.
				fmt.Fprintf(w, "  %s\n", p.Dim(fmt.Sprintf("Showing %d of %d · coop net runs --all", netRecentRuns, len(project))))
			}
		}
		return
	}
	fmt.Fprintf(w, "%s\n", p.Bold(p.Cyan("Recent network runs")))
	if len(runs) == 0 {
		fmt.Fprintln(w, "\nNo network runs recorded for this project yet.")
		return
	}
	fmt.Fprintln(w)
	writeNetRunRows(w, p, now, runs, true)
	if total > len(runs) {
		fmt.Fprintf(w, "\n%s\n", p.Dim(fmt.Sprintf("Showing %d of %d · coop net runs --all", len(runs), total)))
	}
}

// netGroupByProject splits runs, newest first, into one group per project, in the order each
// project's newest run appears. Each group is its own copy.
func netGroupByProject(runs []netRun) [][]netRun {
	var order []string
	byProject := map[string][]netRun{}
	for _, run := range runs {
		if _, seen := byProject[run.Project]; !seen {
			order = append(order, run.Project)
		}
		byProject[run.Project] = append(byProject[run.Project], run)
	}
	groups := make([][]netRun, 0, len(order))
	for _, path := range order {
		groups = append(groups, byProject[path])
	}
	return groups
}

// writeNetRunRows prints the run table. Columns are padded on PLAIN text before
// anything is styled, so the ACTIVITY column holds with color on or off.
func writeNetRunRows(w io.Writer, p ui.Palette, now time.Time, runs []netRun, header bool) {
	width := 0
	for _, run := range runs {
		width = max(width, utf8.RuneCountInString(networkreport.When(now, run.StartedAt)))
	}
	if header {
		fmt.Fprintf(w, "  %s%s%s\n", ui.PadRight("RUN", networkreport.ShortIDLen+2), ui.PadRight("WHEN", width+2), "ACTIVITY")
	}
	for _, run := range runs {
		line := "  " + p.Bold(p.Cyan(networkreport.ShortID(run.ID))) + "  " + ui.PadRight(networkreport.When(now, run.StartedAt), width+2) + run.Outcome
		if run.SSH != nil {
			line += " · " + run.SSH.text()
		}
		if run.sshMode != "" {
			// Its SSH log is all Coop records of such a run: no receipt or cleanup is owed.
			fmt.Fprintln(w, line)
			continue
		}
		// A finished run says only what it did, and a running one that it is
		// live: its final record and cleanup are still to come. The EXCEPTIONS —
		// no receipt, cleanup still owed — earn a word for any other run, and
		// neither claims the run is alive.
		var flags []string
		if !run.Final && !run.Live {
			flags = append(flags, "final record missing")
		}
		if run.CleanupPending && !run.Live {
			flags = append(flags, "cleanup pending")
		}
		switch {
		case run.Live:
			line += " · " + p.Green("live")
		case len(flags) != 0:
			line += " · " + p.Yellow(strings.Join(flags, " · "))
		}
		fmt.Fprintln(w, line)
	}
}

// netRunOutcome is what got through and what did not, from that run's own
// retained evidence. The two counts are different units and are never added
// together; a measured zero says so in words, an unmeasured one says which
// measurement is missing, and a truncated denial list is stated as the lower
// bound it is rather than printed as a total.
func netRunOutcome(inspection networkstate.Inspection) string {
	observed := inspection.Observed
	if observed.Sequence == 0 {
		return netActivityUnknown
	}
	allowed := "connection count unknown"
	if counters := observed.Counters; counters != nil && counters.Connections != nil {
		allowed = networkreport.ConnectionCount(counters.Connections)
		switch {
		case *counters.Connections == 0 && networkreport.RawTraffic(observed):
			allowed = "raw traffic only"
		case *counters.Connections == 0:
			allowed = "no external connections"
		}
	}
	blocked, gateway := 0, 0
	for _, denial := range observed.Denials {
		if networkreport.LocalRefusal(denial) {
			gateway++
			continue
		}
		blocked++
	}
	if blocked != 0 {
		if observed.Loss.DetailTruncated {
			return allowed + " · at least " + ui.Count(blocked, "blocked attempt")
		}
		return allowed + " · " + strconv.Itoa(blocked) + " blocked"
	}
	if counters := observed.Counters; counters != nil && counters.DeniedPackets != nil && *counters.DeniedPackets != 0 {
		return allowed + " · " + networkreport.Plural(uint64(*counters.DeniedPackets), "packet") + " blocked"
	}
	if gateway != 0 {
		// Nowhere to go and nothing to allow: say what it was, not "blocked".
		return allowed + " · " + ui.Count(gateway, "request") + " refused at the gateway"
	}
	return allowed
}

// netActivityUnknown is a row for a run whose evidence says nothing about what
// it did — not a run that did nothing.
const netActivityUnknown = "activity unknown"

type netRunJSON struct {
	ID             string    `json:"id"`
	Epoch          string    `json:"gateway_epoch"`
	SessionID      string    `json:"session_id,omitempty"`
	AttemptID      string    `json:"attempt_id,omitempty"`
	StartedAt      time.Time `json:"started_at"`
	Final          bool      `json:"final"`
	CleanupPending bool      `json:"cleanup_pending"`
	Live           bool      `json:"live"`
	ProjectName    string    `json:"project_name,omitempty"`
	ProjectPath    string    `json:"project_path,omitempty"`
	// Mode is "open" for a run listed from its SSH log alone, which has no network record.
	Mode string        `json:"mode,omitempty"`
	SSH  *netSSHCounts `json:"ssh,omitempty"`
}

type netListingJSON struct {
	Version int          `json:"version"`
	Runs    []netRunJSON `json:"runs"`
	// Total is how many runs the listing covers; More says Runs holds only the newest of them.
	Total      int  `json:"total"`
	More       bool `json:"more"`
	Incomplete bool `json:"incomplete"`
	Unreadable int  `json:"unreadable"`
}

// netListingDTO is an ALLOWLIST. networkstate.ExecutionSummary is owner-private
// storage — it carries the project path — so every published field is named
// here on purpose and a field added to the record never appears by growing into
// a serialized type. The project is named only in the listing of every project,
// as the text view names it there.
func netListingDTO(runs []netRun, total int, page networkstate.ExecutionPage, withProject bool) netListingJSON {
	out := netListingJSON{Version: networkview.Version, Runs: []netRunJSON{}, Total: total, More: total > len(runs),
		Incomplete: page.Incomplete, Unreadable: page.Unreadable}
	for _, run := range runs {
		row := netRunJSON{ID: run.ID, Epoch: run.Epoch, SessionID: run.SessionID, AttemptID: run.AttemptID,
			StartedAt: run.StartedAt.UTC(), Final: run.Final, CleanupPending: run.CleanupPending, Live: run.Live, SSH: run.SSH}
		row.Mode = run.sshMode
		if withProject {
			row.ProjectName, row.ProjectPath = filepath.Base(run.Project), run.Project
		}
		out.Runs = append(out.Runs, row)
	}
	return out
}

// netRunIndex lists every retained run's project and start time from the store's run index,
// reading only the records it does not name yet.
func netRunIndex() (networkstate.ExecutionIndexPage, error) {
	evidence, err := openNetEvidence()
	if errors.Is(err, fs.ErrNotExist) {
		return networkstate.ExecutionIndexPage{}, nil // an accurate empty listing, and no directory created to say so
	}
	if err != nil {
		return networkstate.ExecutionIndexPage{}, err
	}
	defer evidence.Close()
	return evidence.ExecutionIndex()
}

// netConfirmNewest reads the records of the first runs until n of them are confirmed or none are
// left, and returns those and the runs after them, unread. No row is shown from the index alone: a
// run whose record is gone, unreadable or disagrees with the index gives its place to the next.
func netConfirmNewest(runs []netRun, n int, page *networkstate.ExecutionPage) (confirmed, rest []netRun, err error) {
	for len(runs) > 0 && len(confirmed) < n {
		batch := runs[:min(len(runs), n-len(confirmed))]
		runs = runs[len(batch):]
		records, err := netReadRecords(batch, page)
		if err != nil {
			return nil, nil, err
		}
		confirmed = append(confirmed, netWithRecords(batch, records)...)
	}
	return confirmed, runs, nil
}

// netReadRecords reads and validates the records of the listed runs, counting into page each one
// that could not be read or disagrees with the index. A run listed from its SSH log alone has no
// record.
func netReadRecords(runs []netRun, page *networkstate.ExecutionPage) (map[string]networkstate.ExecutionSummary, error) {
	var indexed []networkstate.IndexedExecution
	for _, run := range runs {
		if run.sshMode == "" {
			indexed = append(indexed, networkstate.IndexedExecution{ID: run.ID, Project: run.Project, StartedAt: run.StartedAt})
		}
	}
	if len(indexed) == 0 {
		return nil, nil
	}
	evidence, err := openNetEvidence()
	if err != nil {
		return nil, err
	}
	defer evidence.Close()
	read := evidence.ConfirmExecutions(indexed)
	page.Incomplete = page.Incomplete || read.Incomplete
	page.Unreadable += read.Unreadable
	records := make(map[string]networkstate.ExecutionSummary, len(read.Executions))
	for _, summary := range read.Executions {
		records[summary.ID] = summary
	}
	return records, nil
}

// netWithRecords gives each listed run its record's summary. A run whose record is gone or
// unreadable is dropped, and so is one whose record says otherwise than the index about whose run
// it is or when it started: the index chose the rows, but only a record is evidence.
func netWithRecords(runs []netRun, records map[string]networkstate.ExecutionSummary) []netRun {
	out := make([]netRun, 0, len(runs))
	for _, run := range runs {
		if run.sshMode == "" {
			record, ok := records[run.ID]
			if !ok || record.Project != run.Project || !record.StartedAt.Equal(run.StartedAt) {
				continue
			}
			run.ExecutionSummary = record
		}
		out = append(out, run)
	}
	return out
}

// netExecutions reads every retained run, newest first: the store's own order is that of random ids.
func netExecutions() (networkstate.ExecutionPage, error) {
	evidence, err := openNetEvidence()
	if errors.Is(err, fs.ErrNotExist) {
		return networkstate.ExecutionPage{}, nil // an accurate empty page, and no directory created to say so
	}
	if err != nil {
		return networkstate.ExecutionPage{}, err
	}
	defer evidence.Close()
	return netExecutionsOf(evidence)
}

func netExecutionsOf(evidence *networkstate.Evidence) (networkstate.ExecutionPage, error) {
	all, err := evidence.ExecutionInventory()
	if err != nil {
		return networkstate.ExecutionPage{}, err
	}
	slices.SortStableFunc(all.Executions, func(x, y networkstate.ExecutionSummary) int {
		return y.StartedAt.Compare(x.StartedAt)
	})
	return all, nil
}

// netRunOutcomes reads each run's own evidence for what got through and what
// did not. A record that cannot be projected still belongs in the list; it just
// carries no outcome, which is not the same as a run that saw no traffic. A run
// with no final record is live the way `coop net inspect` says so: it is being
// observed now, or its supervisor is still running here.
//
// Without outcomes, a finished run is not read at all: only an unfinished one needs its record, to
// tell whether it is still live. A run listed from its SSH log alone has no record to read.
func netRunOutcomes(runs []netRun, outcomes bool) error {
	if !slices.ContainsFunc(runs, func(run netRun) bool { return run.sshMode == "" }) {
		return nil
	}
	evidence, err := openNetEvidence()
	if err != nil {
		return err
	}
	defer evidence.Close()
	for i := range runs {
		run := &runs[i]
		if run.sshMode != "" || run.Final && !outcomes {
			continue
		}
		if inspection, err := evidence.Inspect(run.ID, time.Now(), true); err == nil {
			run.Outcome = netRunOutcome(inspection)
			run.Live = !run.Final && networkreport.RunLive(inspection)
		}
		if !run.Final && !run.Live {
			if record, err := evidence.Execution(run.ID); err == nil {
				run.Live = box.NetworkSupervisorRunning(record.Supervisor)
			}
		}
	}
	return nil
}

// netListedRuns are the rows of the run listing, newest first: each recorded run, with what its SSH
// agent did when it used one, and each run of the project that used SSH with no network record here.
func netListedRuns(summaries []networkstate.ExecutionSummary, logs []sshagent.RunLogFile, recorded []networkstate.ExecutionSummary, project string) []netRun {
	byRun := netSSHByRun(logs)
	runs := make([]netRun, 0, len(summaries))
	for _, summary := range summaries {
		run := netRun{ExecutionSummary: summary, Outcome: netActivityUnknown}
		if log := byRun[summary.ID]; log != nil {
			counts := netSSHCount(*log)
			run.SSH = &counts
		}
		runs = append(runs, run)
	}
	for _, log := range netSSHOnly(logs, recorded, project) {
		counts, mode := netSSHCount(log), netSSHRunMode(log)
		outcome := mode
		if mode == "filtered" {
			outcome = "filtered · network record missing"
		}
		runs = append(runs, netRun{ExecutionSummary: networkstate.ExecutionSummary{ID: log.Run, Project: log.Project, StartedAt: log.Started},
			Outcome: outcome, SSH: &counts, sshMode: mode})
	}
	slices.SortStableFunc(runs, func(x, y netRun) int { return y.StartedAt.Compare(x.StartedAt) })
	return runs
}

// netFilterProject keeps the runs recorded for one project. Both sides resolve
// through symlinks so /var and /private/var are one project; a project whose
// tree was removed still matches by its cleaned absolute path, because deleting
// a checkout does not delete its evidence.
func netFilterProject(runs []networkstate.ExecutionSummary, project string) []networkstate.ExecutionSummary {
	var out []networkstate.ExecutionSummary
	matches := netProjectMatcher(project)
	for _, run := range runs {
		if matches(run.Project) {
			out = append(out, run)
		}
	}
	return out
}

// Thousands of network runs and SSH logs name a few dozen projects.
func netProjectMatcher(project string) func(string) bool {
	resolved := netResolvedPath(project)
	matches := map[string]bool{project: true}
	return func(path string) bool {
		match, seen := matches[path]
		if !seen {
			match = netResolvedPath(path) == resolved
			matches[path] = match
		}
		return match
	}
}

func netResolvedPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(path)
}

// ------------------------------------------------------------- identity ----

// netResolveRun turns the run a human typed into the one full id it names. A
// full id passes through; a shorter hex prefix must match exactly one recorded
// run — a collision is refused with the prefixes that would settle it, never
// guessed. --json keeps full ids, so automation is never asked to guess either.
// command is the full path the refusal names, so the Usage row is the one the
// reader actually typed.
func netResolveRun(page networkstate.ExecutionPage, ref, command string) (string, error) {
	if netEvidenceID(ref) {
		return ref, nil
	}
	if page.Incomplete {
		return "", netIncompleteInventoryErr(command)
	}
	if ref == "" || len(ref) > 32 || strings.Trim(ref, "0123456789abcdef") != "" {
		return "", netUnknownRunErr(ref)
	}
	var matches []string
	for _, run := range page.Executions {
		if strings.HasPrefix(run.ID, ref) {
			matches = append(matches, run.ID)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return "", netUnknownRunErr(ref)
	}
	prefixes := make([]string, 0, len(matches))
	for _, id := range matches {
		prefixes = append(prefixes, netUniquePrefix(id, page.Executions))
	}
	return "", &ui.UsageError{
		Headline: fmt.Sprintf("Run ID %q matches %d runs", ref, len(matches)),
		Choices:  prefixes,
		Rows:     [][2]string{{"Usage:", command + " <run>"}, {"Help:", ui.HelpCommand(command)}},
	}
}

// netUnknownRunErr refuses a run nobody recorded here. The action is the ONE
// listing that would show a run from any project, since a run named from
// elsewhere is the usual reason a project-scoped search finds nothing.
func netUnknownRunErr(ref string) error {
	return netUnknownRun{&ui.UsageError{
		Headline: fmt.Sprintf("No network run matches %q", ref),
		Rows:     [][2]string{{"Runs:", "coop net runs --all-projects"}},
	}}
}

type netUnknownRun struct{ *ui.UsageError }

func (e netUnknownRun) Unwrap() error { return e.UsageError }

// netRunExit is the exit code of a command that got no run to work on: 2 for a run ID nobody
// recorded, as for any other unknown name, and 1 for the rest.
func netRunExit(err error) int {
	if errors.As(err, new(netUnknownRun)) {
		return 2
	}
	return 1
}

// netIncompleteInventoryErr refuses to pick a run from a list that could not be
// read whole: a prefix that looks unique in half an inventory is not unique.
func netIncompleteInventoryErr(command string) error {
	return &ui.UsageError{
		Headline: "Could not select a network run",
		Cause:    "Some records could not be read. Use a full run ID.",
		Rows:     [][2]string{{"Help:", ui.HelpCommand(command)}},
	}
}

// netUniquePrefix is the shortest display prefix that names this run alone
// among the recorded ones, never shorter than the ordinary short id.
func netUniquePrefix(id string, runs []networkstate.ExecutionSummary) string {
	for n := networkreport.ShortIDLen; n < len(id); n++ {
		prefix := id[:n]
		unique := !slices.ContainsFunc(runs, func(run networkstate.ExecutionSummary) bool {
			return run.ID != id && strings.HasPrefix(run.ID, prefix)
		})
		if unique {
			return prefix
		}
	}
	return id
}

// netSelectRun picks the run a verb acts on when none was named: the newest
// recorded for this project, or for a watch the one that is still active. It
// never picks across projects and never picks among several active runs.
func (a *app) netSelectRun(verb string, page networkstate.ExecutionPage, ref string) (string, error) {
	command := "coop net " + verb
	if ref != "" {
		return netResolveRun(page, ref, command)
	}
	repo, err := netProject(a.cfg.RepoOverride)
	if err != nil {
		return "", err
	}
	if page.Incomplete {
		return "", netIncompleteInventoryErr(command)
	}
	runs := netFilterProject(page.Executions, netResolvedPath(repo))
	if verb == "watch" {
		// "Unfinished" is the honest word: a missing receipt does not prove the
		// supervisor is alive, so this never claims a run is active.
		var unfinished, prefixes []string
		for _, run := range runs {
			if !run.Final {
				unfinished = append(unfinished, run.ID)
				prefixes = append(prefixes, netUniquePrefix(run.ID, page.Executions))
			}
		}
		switch len(unfinished) {
		case 0:
			return "", &ui.UsageError{
				Headline: "No unfinished network run for this project",
				Rows:     [][2]string{{"Latest report:", "coop net inspect"}},
			}
		case 1:
			return unfinished[0], nil
		}
		return "", &ui.UsageError{
			Headline: "Choose a network run to watch",
			Choices:  prefixes,
			Rows:     [][2]string{{"Usage:", command + " <run>"}, {"Help:", ui.HelpCommand(command)}},
		}
	}
	if len(runs) == 0 {
		return "", &ui.UsageError{
			Headline: "No network run recorded for this project yet",
			Rows:     [][2]string{{"Runs:", "coop net runs --all-projects"}},
		}
	}
	return runs[0].ID, nil
}

// ------------------------------------------------------------- single run ---

type netRunOptions struct {
	json bool
	id   string
}

func parseNetRunArgs(verb string, args []string) (netRunOptions, error) {
	var opts netRunOptions
	command, options := "coop net "+verb, []string{"--json"}
	if verb == "watch" {
		options = append(options, "--all-projects")
	}
	for _, arg := range args {
		switch {
		case arg == "--json":
			opts.json = true
		case strings.HasPrefix(arg, "-"):
			return opts, ui.UnknownOptionAmong(arg, command, options)
		case opts.id != "":
			return opts, ui.UnexpectedArgument(arg, command, command+" [<run>] [--json]")
		default:
			opts.id = arg
		}
	}
	return opts, nil
}

func (a *app) cmdNetRun(verb string, args []string) (int, error) {
	opts, err := parseNetRunArgs(verb, args)
	if err != nil {
		return 2, err
	}
	var logs []sshagent.RunLogFile
	if verb == "inspect" {
		if logs, _, err = netSSHLogs(); err != nil {
			return 1, err
		}
	}
	// A host that recorded no run has no store, and an empty page.
	var page networkstate.ExecutionPage
	evidence, err := openNetEvidence()
	recorded := !errors.Is(err, fs.ErrNotExist)
	if recorded {
		if err != nil {
			return 1, err
		}
		defer evidence.Close()
		if page, err = netExecutionsOf(evidence); err != nil {
			return 1, err
		}
	}
	// An open run has no network record, only its SSH log, so inspect looks there first.
	if verb == "inspect" {
		open, err := a.netSSHOnlyRun(logs, page, opts.id, "coop net inspect")
		if err != nil {
			return 1, err
		}
		if open != nil {
			if opts.json {
				return 0, netWriteJSON(os.Stdout, netSSHRunJSON{Version: networkview.Version, ID: open.Run, Mode: netSSHRunMode(*open), SSH: netSSHDTO(*open)})
			}
			p := ui.For(os.Stdout)
			return 0, netRender(os.Stdout, func(b *bytes.Buffer) { writeNetSSHRun(b, p, *open) })
		}
	}
	if !recorded {
		err := netNoRunRecordedErr(opts.id)
		return netRunExit(err), err
	}
	id, err := a.netSelectRun(verb, page, opts.id)
	if err != nil {
		return netRunExit(err), err
	}
	if verb == "watch" {
		return netWatch(evidence, id, opts.json)
	}
	// The local operator view: this is the host, not an outbound export, so
	// destination names are not withheld from the person who ran the box.
	inspection, err := evidence.Inspect(id, time.Now(), true)
	if err != nil {
		err = netRunErr(id, err)
		return netRunExit(err), err
	}
	log := netSSHLogFor(logs, id)
	if opts.json {
		if log != nil {
			return 0, netWriteJSON(os.Stdout, netInspectionJSON{Inspection: inspection, SSH: netSSHDTO(*log)})
		}
		return 0, netWriteJSON(os.Stdout, inspection)
	}
	p := ui.For(os.Stdout)
	view := networkreport.View{ID: id}
	if log != nil {
		view.Appendix = func(w io.Writer) { writeNetSSH(w, p, *log) }
	}
	// A run still owed its cleanup or its final record that nothing is observing
	// is what recovery exists for. Coop tries once itself, then reads the run
	// again, so a dead supervisor's leftovers are reported only when something
	// external kept coop from settling them. Recovery proves the supervisor gone
	// before it touches anything; a live one keeps its run.
	if (inspection.Cleanup == "pending" || inspection.Receipt == nil) && !networkreport.RunLive(inspection) {
		view.Cleanup = a.netSettleCleanup(id, inspection.Cleanup == "pending")
		if again, err := evidence.Inspect(id, time.Now(), true); err == nil {
			inspection = again
		}
	}
	return 0, netRender(os.Stdout, func(b *bytes.Buffer) { networkreport.WriteRun(b, p, view, inspection) })
}

// netSettleCleanup is coop's one bounded recovery attempt for a run. It goes
// through the same ownership-checked path as `coop net recover` — a departed
// supervisor, the exact daemon the run used, removals by recorded id — and
// reports what it learned in the operator's terms. Only cleanup needs a
// container runtime: a run owed just its final record is sealed from the record.
// There is no retry loop here: the next inspect, loop or fork start makes the
// next attempt.
func (a *app) netSettleCleanup(id string, needsRuntime bool) networkreport.Cleanup {
	if needsRuntime {
		if err := a.ensureRuntime(); err != nil {
			return networkreport.Cleanup{Blocker: err.Error(), Remedy: "co:op will retry automatically once a container runtime is available"}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), orphanSweepTimeout)
	defer cancel()
	results, err := box.RecoverNetworkRuns(ctx, a.rt, id)
	if err != nil {
		return networkreport.Cleanup{Blocker: err.Error(), Remedy: "co:op will retry automatically"}
	}
	for _, result := range results {
		if result.RunID == id {
			return netCleanupOf(result)
		}
	}
	return networkreport.Cleanup{}
}

// netCleanupOf translates a recovery result. A live supervisor means cleanup is
// that process's job and nothing is owed yet; anything else that stopped the
// attempt is named as it is, with the one thing only the operator can do.
func netCleanupOf(result box.NetworkRecovery) networkreport.Cleanup {
	switch {
	case result.Live:
		return networkreport.Cleanup{Expected: true}
	case result.Skipped != "":
		// A daemon that is stopped, and a daemon replaced by another at the
		// recorded endpoint, are both "that daemon is not there"; the blocker
		// says which, and the remedy is the one thing only the operator can do.
		return networkreport.Cleanup{Blocker: netCleanupBlocker(result.Skipped), Remedy: strings.TrimSuffix(netCleanupRemedy(result.Skipped), ".")}
	case len(result.Failures) != 0:
		return networkreport.Cleanup{Blocker: result.Failures[0].Error(), Remedy: netRetryRemedy}
	case len(result.Pending) != 0:
		return networkreport.Cleanup{Blocker: strings.TrimSuffix(strings.Join(netCleanupCauses(result), " "), "."), Remedy: netRetryRemedy}
	}
	return networkreport.Cleanup{}
}

const netRetryRemedy = "co:op will retry automatically"

// netCleanupBlocker states an external blocker in the operator's words. The
// recovery layer's text names the runtime it could not use; this is the one
// place those become the sentence a report prints.
func netCleanupBlocker(skipped string) string {
	switch {
	case strings.Contains(skipped, "different daemon"):
		return "Docker is connected to a different daemon than this run used"
	case strings.Contains(skipped, "unavailable"), strings.Contains(skipped, "not available"):
		return "Docker is unavailable"
	}
	return skipped
}

func netRunErr(id string, err error) error {
	if errors.Is(err, networkstate.ErrEvidenceUnavailable) || errors.Is(err, fs.ErrNotExist) {
		return netUnknownRunErr(id) // a full ID from another project is listed only with --all-projects
	}
	return fmt.Errorf("network run %q: %w", id, err)
}

// ---------------------------------------------------------------- export ----

// cmdNetExport writes the sealed record as the shareable JSON artifact. Its
// default projection is the redacted one: even a blocked name can encode a
// secret. --include-addresses is the operator saying, on their own machine,
// that they want the remote hostnames and IP addresses in it.
func (a *app) cmdNetExport(args []string) (int, error) {
	const command, usage = "coop net export", "coop net export <run> [--include-addresses]"
	ref, include := "", false
	for _, arg := range args {
		switch {
		case arg == "--include-addresses":
			include = true
		case strings.HasPrefix(arg, "-"):
			return 2, ui.UnknownOptionAmong(arg, command, []string{"--include-addresses"})
		case ref != "":
			return 2, ui.UnexpectedArgument(arg, command, usage)
		default:
			ref = arg
		}
	}
	if ref == "" {
		return 2, ui.MissingArgument("run", command, usage)
	}
	evidence, err := openNetRunEvidence(ref)
	if err != nil {
		return netRunExit(err), err
	}
	defer evidence.Close()
	page, err := netExecutionsOf(evidence)
	if err != nil {
		return 1, err
	}
	id, err := netResolveRun(page, ref, command)
	if err != nil {
		return netRunExit(err), err
	}
	inspection, err := evidence.Inspect(id, time.Now(), include)
	if err != nil {
		err = netRunErr(id, err)
		return netRunExit(err), err
	}
	if inspection.Receipt == nil {
		short := networkreport.ShortID(id)
		return 1, &ui.UsageError{
			Headline: "Network run " + short + " has no final record yet",
			Rows:     [][2]string{{"Current report:", "coop net inspect " + short}},
		}
	}
	return 0, netWriteJSON(os.Stdout, inspection.Receipt)
}

// ----------------------------------------------------------------- watch ----

// netWatch follows one run until its receipt is sealed. The human view APPENDS
// what newly happened and never repaints; --json emits one bounded NDJSON
// snapshot per change, each carrying its own freshness and loss.
func netWatch(evidence *networkstate.Evidence, id string, asJSON bool) (int, error) {
	// Cancellation is a context, not a state change: Ctrl-C stops reading and
	// leaves the evidence and the run exactly as they were.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, gone := untilReaderGone(ctx)
	defer gone()
	ticker := time.NewTicker(netWatchPoll)
	defer ticker.Stop()
	return runNetWatch(netWatchDeps{
		ctx: ctx, tick: ticker.C, now: time.Now, out: os.Stdout, json: asJSON, id: id, palette: ui.For(os.Stdout),
		read: func(now time.Time) (networkstate.Inspection, error) { return evidence.Inspect(id, now, true) },
	})
}

// netWatchDeps are the loop's seams — the clock, the tick channel, the cancel
// context and the one read — so the state machine is testable by pushing ticks
// instead of sleeping, with no runtime and no evidence root.
type netWatchDeps struct {
	ctx     context.Context
	tick    <-chan time.Time
	now     func() time.Time
	read    func(now time.Time) (networkstate.Inspection, error)
	out     io.Writer
	json    bool
	id      string
	palette ui.Palette
}

func runNetWatch(d netWatchDeps) (int, error) {
	previous, err := d.read(d.now())
	if err != nil {
		err = netRunErr(d.id, err)
		return netRunExit(err), err
	}
	if err := netWatchEmit(d, nil, previous); err != nil {
		return netWatchFailure(err)
	}
	if previous.Receipt != nil {
		return 0, nil
	}
	for {
		select {
		case <-d.ctx.Done():
			return 0, nil
		case <-d.tick:
			current, err := d.read(d.now())
			if err != nil {
				return 1, netRunErr(d.id, err)
			}
			// A terminal snapshot is not the end: cleanup and sealing may still
			// be in flight, so the watch reads on until the receipt exists.
			final := current.Receipt != nil
			if netEvidenceChanged(previous, current) || final {
				before := previous
				if err := netWatchEmit(d, &before, current); err != nil {
					return netWatchFailure(err)
				}
			}
			previous = current
			if final {
				return 0, nil
			}
		}
	}
}

// netWatchEmit writes one step of the stream. The human stream opens with the
// heading and whatever the run already did, appends only what is new on every
// later change, and closes with the shared run projection exactly once — no
// heartbeat, no status ledger, no repeated report.
func netWatchEmit(d netWatchDeps, previous *networkstate.Inspection, current networkstate.Inspection) error {
	if d.json {
		data, err := json.Marshal(current)
		if err != nil {
			return err
		}
		data = append(data, '\n')
		if err := netEventBound(len(data), true); err != nil {
			return err
		}
		return netWriteAll(d.out, data)
	}
	var b bytes.Buffer
	short := networkreport.ShortID(d.id)
	switch {
	case current.Receipt != nil:
		if previous != nil {
			fmt.Fprintln(&b)
		}
		networkreport.WriteRun(&b, d.palette, networkreport.View{ID: short}, current)
	case previous == nil:
		fmt.Fprintf(&b, "%s\n", d.palette.Bold(d.palette.Cyan("Network run "+short)))
		fmt.Fprintf(&b, "%s\n\n", "Press Ctrl-C to stop watching.")
		netWatchAppend(&b, d.palette, current.ReadAt, netWatchDelta(networkstate.Inspection{}, current, short))
	default:
		netWatchAppend(&b, d.palette, current.ReadAt, netWatchDelta(*previous, current, networkreport.ShortID(d.id)))
	}
	if err := netEventBound(b.Len(), false); err != nil {
		return err
	}
	return netWriteAll(d.out, b.Bytes())
}

// netWatchAppend stamps lines in the reader's zone, like the other coop net
// views, so a watched event and the run listing agree on the clock.
func netWatchAppend(b *bytes.Buffer, p ui.Palette, at time.Time, lines []string) {
	stamp := p.Dim(at.Local().Format("15:04:05"))
	for _, line := range lines {
		fmt.Fprintf(b, "%s  %s\n", stamp, line)
	}
}

// netWatchDelta names what appeared since the last poll: connections the
// workload opened, attempts that were blocked, alerts that fired. Repeats of
// one destination in one poll are ONE counted line, and each kind is bounded.
func netWatchDelta(previous, current networkstate.Inspection, id string) []string {
	seen := map[string]bool{}
	for _, c := range previous.Observed.Connections {
		seen[c.ID] = true
	}
	var lines []string
	fresh := networkview.Snapshot{}
	for _, c := range current.Observed.Connections {
		if !seen[c.ID] && networkreport.WorkloadNamed(c) {
			fresh.Connections = append(fresh.Connections, c)
		}
	}
	var opened []string
	for _, group := range networkreport.WorkloadDestinations(fresh) {
		count := 0
		for _, peer := range group.Peers {
			count += peer.Connections
		}
		line := "Allowed " + group.Label()
		if count > 1 {
			line += " · " + ui.Count(count, "connection")
		}
		opened = append(opened, line)
	}
	lines = append(lines, netWatchBound(opened, "More events recorded", id)...)
	for _, denial := range previous.Observed.Denials {
		seen[denial.ID] = true
	}
	for _, denial := range current.Observed.Denials {
		if !seen[denial.ID] {
			fresh.Denials = append(fresh.Denials, denial)
		}
	}
	var blocked []string
	local := 0
	remote := fresh.Denials[:0:0]
	for _, denial := range fresh.Denials {
		if networkreport.LocalRefusal(denial) {
			local++
			continue
		}
		remote = append(remote, denial)
	}
	for _, group := range networkreport.RefusalGroups(remote) {
		line := "Blocked " + group.Label
		if group.Count > 1 {
			line += " · " + ui.Count(group.Count, "attempt")
		}
		blocked = append(blocked, line)
	}
	if local != 0 {
		blocked = append(blocked, "Refused at co:op's own gateway · "+ui.Count(local, "request"))
	}
	lines = append(lines, netWatchBound(blocked, "More events recorded", id)...)
	for _, alert := range previous.Observed.Alerts {
		seen[alert.ID] = true
	}
	for _, alert := range current.Observed.Alerts {
		if !seen[alert.ID] {
			lines = append(lines, "Alert: "+networkreport.AlertText(alert))
		}
	}
	return lines
}

// netWatchBound caps what one poll may append. The overflow line points at the
// full record rather than claiming the list continues below: the detail itself
// may already be truncated, so "the whole list" would be a promise.
func netWatchBound(lines []string, more, id string) []string {
	if len(lines) <= netWatchDeltaLines {
		return lines
	}
	return append(lines[:netWatchDeltaLines], more+" — coop net inspect "+id)
}

// netWatchFailure ends the watch on a failed update. A closed pipe means the
// reader walked away: that ends promptly and successfully, since nothing on the
// host was left half-done.
func netWatchFailure(err error) (int, error) {
	if errors.Is(err, syscall.EPIPE) || errors.Is(err, os.ErrClosed) {
		return 0, nil
	}
	return 1, err
}

// netEvidenceChanged reports whether a poll carries new evidence. The reader's
// own ReadAt is excluded: a poll that only advanced the clock is not a change,
// so an idle run stays quiet.
func netEvidenceChanged(previous, current networkstate.Inspection) bool {
	return !netSameInspection(previous, current)
}

func netSameInspection(a, b networkstate.Inspection) bool {
	a.ReadAt, b.ReadAt = time.Time{}, time.Time{}
	left, leftErr := json.Marshal(a)
	right, rightErr := json.Marshal(b)
	if leftErr != nil || rightErr != nil {
		return false // an unencodable read is never "unchanged"; the emit path reports it
	}
	return bytes.Equal(left, right)
}

// ---------------------------------------------------------------- shared ----

// openNetEvidence opens the host's retained evidence read-only. The path is
// DERIVED, never created: a host that never ran a filtered box has no evidence
// root, and a query must not make one to report that it found nothing.
func openNetEvidence() (*networkstate.Evidence, error) {
	path, err := box.NetworkStatePath()
	if err != nil {
		return nil, err
	}
	return networkstate.OpenEvidence(path, nil)
}

func openNetRunEvidence(ref string) (*networkstate.Evidence, error) {
	evidence, err := openNetEvidence()
	if errors.Is(err, fs.ErrNotExist) {
		return nil, netNoRunRecordedErr(ref)
	}
	return evidence, err
}

// netNoRunRecordedErr answers a run asked for on a host that has recorded none.
func netNoRunRecordedErr(ref string) error {
	if ref != "" {
		return netUnknownRunErr(ref)
	}
	return errors.New("no filtered run has been recorded on this host yet — start one with 'coop shell --egress filtered'")
}

// netProject is the project a view reads: the one `coop run` uses here (box.ResolveRepo), so a
// run started in a folder outside Git is listed, checked and inspected from that same folder.
func netProject(override string) (string, error) {
	return box.ResolveRepo(override)
}

// netApprovalProject is the project an approval binds or forgets: the override, resolved as
// every other command resolves it so an approval binds the project a launch
// uses, else the repository box.FindRepo finds, never git's answer, which
// follows a box-written core.worktree. Outside a project there is no scope to
// guess, and guessing the cwd would bind an approval to whatever directory the
// shell happened to be in.
func netApprovalProject(override string) (string, error) {
	if override != "" {
		return box.ResolveRepo(override)
	}
	repo, ok, err := box.FindRepo()
	if err != nil {
		return "", err
	}
	if !ok {
		return "", ui.CommandFailed("Not inside a project", "Run this inside a project.",
			[2]string{"Every run:", "coop net runs --all-projects"})
	}
	return repo, nil
}

// netRender renders a bounded human view and performs ONE checked write: a
// one-shot query that could not reach its reader must fail, not print a partial
// block and claim success.
func netRender(w io.Writer, render func(*bytes.Buffer)) error {
	var b bytes.Buffer
	render(&b)
	if err := netEventBound(b.Len(), false); err != nil {
		return err
	}
	return netWriteAll(w, b.Bytes())
}

func netWriteJSON(w io.Writer, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := netEventBound(len(data), true); err != nil {
		return err
	}
	return netWriteAll(w, data)
}

func netWriteAll(w io.Writer, data []byte) error {
	n, err := w.Write(data)
	if err != nil {
		return err
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	return nil
}

// netEventBound refuses a view over the size limit. The text view points at --json; the JSON view
// already is that, so it only states the size.
func netEventBound(size int, isJSON bool) error {
	if size <= netEventMaxBytes {
		return nil
	}
	if isJSON {
		return fmt.Errorf("this view is %d bytes, over the %d-byte limit", size, netEventMaxBytes)
	}
	return fmt.Errorf("this view is %d bytes, over the %d-byte limit — read it with --json instead", size, netEventMaxBytes)
}

func netPortList(ports []int) string {
	out := make([]string, 0, len(ports))
	for _, port := range ports {
		out = append(out, strconv.Itoa(port))
	}
	return strings.Join(out, ", ")
}
