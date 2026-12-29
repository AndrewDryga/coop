package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/ui"
)

const approveUsage = "coop approve [--case-exposure] [--json | --digest <digest> --host-keys | --digest <digest> --yes [--share-folders] [--use-accounts] " +
	"[--use-agent-key <host:port>]... [--host-keys-digest <digest> [--trust-host-keys] [--trust-changed-key <host:port>]...] | " +
	"--host-files-digest <digest> --yes | --host-files-digest <digest> --no | --share-file <path> [--digest <digest> --yes [--secret]] | --unshare-file <path> [--digest <digest> --yes] | --reset-hidden-files [--yes]]"

// secretFlag is a program's word that the person saw the file is a private key or another secret.
const secretFlag = "--secret"

// resetHiddenFilesFlag replaces a damaged record of approved tracked files, and only a damaged one.
const resetHiddenFilesFlag = "--reset-hidden-files"

// approveOptions is every option of coop approve; approveValueOptions the ones that take a value.
var (
	approveOptions = []string{"--case-exposure", "--json", "--digest", "--yes", "--host-keys", "--host-keys-digest",
		"--trust-host-keys", "--trust-changed-key", "--use-agent-key", hostFilesDigestFlag, "--no", shareFoldersFlag, useAccountsFlag, secretFlag, "--share-file", "--unshare-file", resetHiddenFilesFlag}
	approveValueOptions = []string{"--digest", "--host-keys-digest", "--trust-changed-key", "--use-agent-key", hostFilesDigestFlag, "--share-file", "--unshare-file"}
)

// cmdApprove is the ONE verb that turns a repository's request into host
// authority. The mode and the rules it approves come from .agent/project.yaml
// and nowhere else — to change access, edit the file and review it again. A
// person answers at a terminal, where a pipe that answers "y" is refused. A host
// program answers with two commands instead: --json prints the review and its
// digest, and --digest <digest> --yes saves that review if it has not changed.
// A review that reads box.ssh host keys after the yes takes one more: --digest
// <digest> --host-keys reads them, and --yes saves them by their own digest.
func (a *app) cmdApprove(args []string) (int, error) {
	var caseExposure, asJSON, yes, no, hostKeys, shareFolders, useAccounts, secret, resetHidden bool
	var digest, hostKeysDigest, hostFilesDigest *string
	var shareFlag, sharePath string
	alone := func(name string) error {
		return &ui.UsageError{
			Headline: fmt.Sprintf("Use %q on its own in %q", name, "coop approve"),
			Cause:    "Give one path relative to the checkout.",
			Rows:     [][2]string{{"Usage:", "coop approve " + name + " <path>"}, {"From a program:", "coop approve " + name + " <path> --digest <digest> --yes"}},
		}
	}
	var ssh approveSSHFlags
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if name, value, n, ok, err := approveValueFlag(args, i); ok {
			if err != nil {
				return 2, ui.MissingOptionValue(name, "coop approve", approveUsage)
			}
			switch name {
			case "--share-file", "--unshare-file":
				if shareFlag != "" {
					return 2, alone(name)
				}
				shareFlag, sharePath = name, value
			case "--digest", "--host-keys-digest", hostFilesDigestFlag:
				target := &digest
				switch name {
				case "--host-keys-digest":
					target = &hostKeysDigest
				case hostFilesDigestFlag:
					target = &hostFilesDigest
				}
				if *target != nil {
					return 2, ui.RepeatedOption(name, "coop approve")
				}
				if !validApproveDigest(value) {
					return 2, ui.InvalidOptionValue(value, name, "coop approve",
						"Use the digest coop approve printed: 64 lowercase hexadecimal characters.", "coop approve --digest <digest> --yes")
				}
				*target = &value
			case "--trust-changed-key":
				ssh.trustChanged = append(ssh.trustChanged, value)
			case "--use-agent-key":
				ssh.useAgentKey = append(ssh.useAgentKey, value)
			}
			i += n - 1
			continue
		}
		var flag *bool
		switch arg {
		case useAccountsFlag:
			flag = &useAccounts
		case shareFoldersFlag:
			flag = &shareFolders
		case secretFlag:
			flag = &secret
		case resetHiddenFilesFlag:
			flag = &resetHidden
		case "--case-exposure":
			flag = &caseExposure
		case "--json":
			flag = &asJSON
		case "--yes":
			flag = &yes
		case "--no":
			flag = &no
		case "--host-keys":
			flag = &hostKeys
		case "--trust-host-keys":
			flag = &ssh.trust
		default:
			return 2, extraArgErr(arg, "coop approve", approveUsage, approveOptions)
		}
		if *flag {
			return 2, ui.RepeatedOption(arg, "coop approve")
		}
		*flag = true
	}
	switch {
	case secret && shareFlag != "--share-file":
		return 2, ui.OptionNeedsAnother(secretFlag, "--share-file", "coop approve")
	case secret && !yes:
		return 2, ui.OptionNeedsAnother(secretFlag, "--yes", "coop approve")
	}
	if resetHidden {
		if len(args) > 1 && !(len(args) == 2 && yes) {
			return 2, &ui.UsageError{
				Headline: fmt.Sprintf("Use %q on its own in %q", resetHiddenFilesFlag, "coop approve"),
				Rows:     [][2]string{{"Usage:", "coop approve " + resetHiddenFilesFlag}, {"From a program:", "coop approve " + resetHiddenFilesFlag + " --yes"}},
			}
		}
		if !yes && (!ui.IsTerminal(os.Stdin) || !ui.IsTerminal(os.Stderr)) {
			return 2, ui.OptionNeedsAnother(resetHiddenFilesFlag, "--yes", "coop approve")
		}
		repo, err := netApprovalProject(a.cfg.RepoOverride)
		if err != nil {
			return 1, err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return resetHiddenFiles(ctx, repo, func(s string) bool { return yes || confirmTerminalPrompt(ctx, s) })
	}
	if shareFlag != "" {
		// Beside the path only the digest a review showed and its yes, together, and secretFlag.
		others := caseExposure || asJSON || no || hostKeys || shareFolders || useAccounts || hostKeysDigest != nil ||
			hostFilesDigest != nil || ssh.trust || len(ssh.trustChanged) != 0 || len(ssh.useAgentKey) != 0
		if others || yes != (digest != nil) {
			return 2, alone(shareFlag)
		}
		if !yes && (!ui.IsTerminal(os.Stdin) || !ui.IsTerminal(os.Stderr)) {
			return 2, netTerminalOnly("coop approve "+shareFlag, [2]string{"From a program:", "coop approve --json"})
		}
		repo, err := netApprovalProject(a.cfg.RepoOverride)
		if err != nil {
			return 1, err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if yes {
			return approveSharedFile(ctx, repo, sharePath, *digest, shareFlag == "--share-file", secret, nil)
		}
		return approveSharedFile(ctx, repo, sharePath, "", shareFlag == "--share-file", false, func(s string) bool { return confirmTerminalPrompt(ctx, s) })
	}
	answered := hostKeysDigest != nil || ssh.trust || len(ssh.trustChanged) != 0 || len(ssh.useAgentKey) != 0
	switch {
	case useAccounts && !yes:
		return 2, ui.OptionNeedsAnother(useAccountsFlag, "--yes", "coop approve")
	case useAccounts && digest == nil:
		return 2, ui.OptionNeedsAnother(useAccountsFlag, "--digest", "coop approve")
	case shareFolders && !yes:
		return 2, ui.OptionNeedsAnother(shareFoldersFlag, "--yes", "coop approve")
	case shareFolders && digest == nil:
		return 2, ui.OptionNeedsAnother(shareFoldersFlag, "--digest", "coop approve")
	case hostFilesDigest != nil:
		// The host files review is answered on its own, by its own digest.
		for i, given := range []bool{asJSON, digest != nil, hostKeys, caseExposure} {
			if given {
				return 2, ui.ConflictingOptions(hostFilesDigestFlag, []string{"--json", "--digest", "--host-keys", "--case-exposure"}[i], "coop approve")
			}
		}
		switch {
		case answered:
			return 2, ui.ConflictingOptions(hostFilesDigestFlag, approveAnswerFlag(hostKeysDigest, ssh), "coop approve")
		case yes && no:
			return 2, ui.ConflictingOptions("--yes", "--no", "coop approve")
		case !yes && !no:
			return 2, ui.OptionNeedsAnother(hostFilesDigestFlag, "--yes", "coop approve")
		}
	case no:
		return 2, ui.OptionNeedsAnother("--no", hostFilesDigestFlag, "coop approve")
	case asJSON && yes:
		return 2, ui.ConflictingOptions("--json", "--yes", "coop approve")
	case asJSON && digest != nil:
		return 2, ui.ConflictingOptions("--json", "--digest", "coop approve")
	case hostKeys && yes:
		return 2, ui.ConflictingOptions("--host-keys", "--yes", "coop approve")
	case yes && digest == nil:
		return 2, ui.OptionNeedsAnother("--yes", "--digest", "coop approve")
	case hostKeys && digest == nil:
		return 2, ui.OptionNeedsAnother("--host-keys", "--digest", "coop approve")
	case digest != nil && !yes && !hostKeys:
		return 2, ui.OptionNeedsAnother("--digest", "--yes", "coop approve")
	case answered && !yes:
		return 2, ui.OptionNeedsAnother(approveAnswerFlag(hostKeysDigest, ssh), "--yes", "coop approve")
	case (ssh.trust || len(ssh.trustChanged) != 0) && hostKeysDigest == nil:
		return 2, ui.OptionNeedsAnother(approveAnswerFlag(nil, ssh), "--host-keys-digest", "coop approve")
	}
	if hostKeysDigest != nil {
		ssh.hostKeysDigest = *hostKeysDigest
	}
	if !asJSON && !yes && !no && !hostKeys && (!ui.IsTerminal(os.Stdin) || !ui.IsTerminal(os.Stderr)) {
		return a.approveWithoutTerminal(caseExposure)
	}
	repo, err := netApprovalProject(a.cfg.RepoOverride)
	if err != nil {
		return 1, err
	}
	if asJSON {
		return a.approveJSON(repo, caseExposure)
	}
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	if hostKeys {
		return a.approveHostKeys(ctx, repo, caseExposure, *digest)
	}
	if hostFilesDigest != nil {
		return a.answerHostFiles(ctx, repo, *hostFilesDigest, yes)
	}
	if yes {
		return a.approveWithDigest(ctx, repo, caseExposure, *digest, ssh, shareFolders, useAccounts)
	}
	return a.approveProject(ctx, repo, caseExposure, func(prompt string) bool {
		return confirmTerminalPrompt(ctx, prompt)
	})
}

// approveSharedFile answers for one hidden file: a tracked one that a built-in secret name hides is
// approved by its exact content, a Git-ignored one as a path. digest is the answer of a program,
// which only the first kind takes, with secret for a private key or another secret; without it confirm
// asks. A damaged record of the first kind is reset by withdrawing any file no other approval names.
func approveSharedFile(ctx context.Context, repo, name, digest string, share, secret bool, confirm func(string) bool) (int, error) {
	tracked := false
	var err error
	if share {
		tracked, err = box.IsTrackedHiddenFile(repo, name)
	} else {
		tracked = box.HasTrackedShare(repo, name) ||
			box.TrackedSharesDamaged(repo) && !slices.Contains(box.SharedHiddenFiles(repo), name)
	}
	if err != nil {
		return 1, err
	}
	if tracked {
		return approveTrackedFile(ctx, repo, name, digest, share, secret, confirm)
	}
	if digest != "" {
		return 1, errors.New("--digest answers only for a file coop approve --json lists under hidden_files, so nothing changed")
	}
	return approveIgnoredFile(ctx, repo, name, share, confirm)
}

func approveTrackedFile(ctx context.Context, repo, name, digest string, share, secret bool, confirm func(string) bool) (int, error) {
	accepted := false
	ask := func(prompt string) bool {
		accepted = digest != "" || confirm(prompt)
		return accepted
	}
	var err, refused error
	done := "Boxes and image builds can read this version. Open boxes keep what they started with."
	if share {
		err = box.ApproveTrackedFile(ctx, repo, name, digest, func(file box.HiddenFile) bool {
			prompt := fmt.Sprintf("Let new boxes and image builds read this version of %q in %q?", name, repo)
			if file.Secret {
				if digest != "" && !secret {
					refused = fmt.Errorf("%q is a private key or another secret, so --yes needs %s beside it", name, secretFlag)
					return false
				}
				prompt += " It is a private key or another secret."
			}
			return ask(prompt + " Boxes cannot change it. Another version is hidden until you approve it.")
		})
	} else {
		done = "Hidden from new boxes and image builds."
		question := fmt.Sprintf("Hide %q in %q from new boxes and image builds?", name, repo)
		if box.TrackedSharesDamaged(repo) {
			done, question = recordResetDone, damagedRecordQuestion(repo)
		}
		err = box.WithdrawTrackedFile(ctx, repo, name, digest, func() bool {
			return ask(question)
		})
	}
	if err := errors.Join(err, refused); err != nil {
		return 1, err
	}
	if accepted {
		ui.OK("%s", done)
	}
	return 0, nil
}

func resetHiddenFiles(ctx context.Context, repo string, confirm func(string) bool) (int, error) {
	accepted := false
	if err := box.ResetTrackedShares(ctx, repo, func() bool {
		accepted = confirm(damagedRecordQuestion(repo))
		return accepted
	}); err != nil {
		return 1, err
	}
	if accepted {
		ui.OK("%s", recordResetDone)
	}
	return 0, nil
}

const recordResetDone = "Every approval of a tracked hidden file in this checkout is gone."

func damagedRecordQuestion(repo string) string {
	return fmt.Sprintf("The record of approved hidden files in %q is damaged. Remove every approval in it?", repo)
}

// approveChangedFiles asks again about each approved file whose content changed.
func approveChangedFiles(ctx context.Context, repo string, confirm func(string) bool) (int, error) {
	for _, file := range box.ChangedTrackedFiles(repo) {
		ui.Note("%s changed after you approved it, so it is hidden.", ui.SafeInline(file.Path))
		if code, err := approveTrackedFile(ctx, repo, file.Path, "", true, false, confirm); err != nil {
			return code, err
		}
	}
	return 0, nil
}

func approveIgnoredFile(ctx context.Context, repo, value string, share bool, confirm func(string) bool) (int, error) {
	action := "Stop sharing"
	done := "Removed the sharing exception for new boxes."
	if share {
		action = "Allow new boxes to read and change"
		done = "Saved the sharing exception for new boxes."
	}
	accepted := false
	err := box.ReviewIgnoredFileShare(ctx, repo, value, share, func() bool {
		prompt := fmt.Sprintf("%s %q in %q?", action, value, repo)
		if share {
			prompt += " This includes future versions and new forks. Host tools may run edits before review."
		}
		accepted = confirm(prompt)
		return accepted
	})
	if err != nil {
		return 1, err
	}
	if accepted {
		ui.OK("%s", done)
	}
	return 0, nil
}

// approveValueFlag reads one of coop approve's options that take a value.
func approveValueFlag(args []string, i int) (name, value string, consumed int, ok bool, err error) {
	for _, name := range approveValueOptions {
		if value, consumed, ok, err := ui.FlagValue(args, i, name); ok {
			return name, value, consumed, ok, err
		}
	}
	return "", "", 0, false, nil
}

// approveAnswerFlag names the first answer given, for a refusal that says what it needs.
func approveAnswerFlag(hostKeysDigest *string, ssh approveSSHFlags) string {
	switch {
	case hostKeysDigest != nil:
		return "--host-keys-digest"
	case ssh.trust:
		return "--trust-host-keys"
	case len(ssh.trustChanged) != 0:
		return "--trust-changed-key"
	}
	return "--use-agent-key"
}

func (a *app) approveProject(ctx context.Context, repo string, caseExposure bool, confirm func(string) bool) (int, error) {
	usesCode, usesErr := approveUses(ctx, os.Stderr, repo, confirm)
	mcpCode, mcpErr := approveProjectMCP(os.Stderr, repo, a.cfg, confirm)
	accountCode, accountErr := approveAccountRequests(ctx, os.Stderr, a.cfg, repo, confirm)
	folderCode, folderErr := approvePrivateFolders(ctx, os.Stderr, repo, confirm)
	filesCode, filesErr := a.approveHostFiles(ctx, os.Stderr, repo, confirm)
	hiddenCode, hiddenErr := approveChangedFiles(ctx, repo, confirm)
	code, err := a.approveProjectAccess(ctx, repo, caseExposure, confirm)
	if err != nil || code != 0 {
		return code, errors.Join(err, usesErr, mcpErr, accountErr, folderErr, filesErr, hiddenErr)
	}
	return max(usesCode, mcpCode, accountCode, folderCode, filesCode, hiddenCode), errors.Join(usesErr, mcpErr, accountErr, folderErr, filesErr, hiddenErr)
}

func (a *app) approveProjectAccess(ctx context.Context, repo string, caseExposure bool, confirm func(string) bool) (int, error) {
	review, err := box.ReviewProjectNetworkContext(ctx, a.cfg, repo)
	if err != nil {
		return 1, err
	}
	// Future images and options can select mount protection even on an eBPF
	// runtime. Accepting that exposure is an explicit decision, never a side
	// effect of reviewing network access.
	var caseReview *box.CaseExposureReview
	if caseExposure {
		caseReview, err = box.ReviewCaseExposure(ctx, a.cfg, repo)
		if err != nil {
			return 1, errors.Join(err, review.Close())
		}
	}
	if review.Unchanged() && (caseReview == nil || len(caseReview.Pending) == 0) {
		// No security question has an answer that could change anything, so
		// none is asked and nothing is written — not even a fresher timestamp.
		// A box stuck on service rules nobody has asked for yet is the exception,
		// and that line alone would read as if nothing is wrong.
		services, err := box.ProjectServicesRefusal(ctx, a.cfg, repo)
		if err != nil {
			return 1, err
		}
		if services == nil {
			ui.Note("%s", netApproveUnchanged)
			if err := showApprovedAccess(ctx, a, repo); err != nil {
				return 1, err
			}
			if caseReview != nil {
				ui.Note("%s", netCaseExposureSettled(caseReview.Paths))
			}
			return 0, nil
		}
		return a.offerServiceRules(ctx, repo, services, confirm)
	}
	prompt, done := netApprovePrompt, netApproveApproved
	if review.Unchanged() {
		prompt, done = netCaseExposurePrompt, netCaseExposureApproved
	}
	ssh := projectSSHApproval(review, confirm)
	err = confirmProjectApproval(ctx, review, caseReview, ssh, os.Stderr, func() bool {
		return confirm(prompt)
	})
	code, err := reportApproval(errors.Join(err, review.Close()), done, approvedExcept(ssh.unsettled))
	if err != nil {
		return code, err
	}
	// What was approved may still leave the box stuck, and this is the moment to settle that too.
	services, err := box.ProjectServicesRefusal(ctx, a.cfg, repo)
	if err != nil || services == nil {
		return code, err
	}
	ui.Note("")
	return a.offerServiceRules(ctx, repo, services, confirm)
}

// approveWithoutTerminal is `coop approve` with nobody there to answer. It asks nothing and writes
// nothing. With nothing to approve it says so and succeeds, as a terminal run does, and a refusal is
// the one a terminal run prints. A real question fails, since nothing got settled, and names the
// program path. When only service rules hold the box up it says what they are: reading them needs no
// decision, and the person can act on them later.
func (a *app) approveWithoutTerminal(caseExposure bool) (int, error) {
	review := "coop approve --json"
	if caseExposure {
		review = "coop approve --case-exposure --json"
	}
	refused := netTerminalOnly("coop approve", [2]string{"From a program:", review})
	repo, err := netApprovalProject(a.cfg.RepoOverride)
	if err != nil {
		return 1, err
	}
	needed, err := box.ProjectNetworkReviewNeeded(a.cfg, repo)
	if err != nil {
		return 1, err
	}
	var paths, pending []string
	if caseExposure {
		if paths, pending, err = box.CaseExposures(a.cfg, repo); err != nil {
			return 1, err
		}
	}
	dependencies, err := a.reviewProjectDependencies(context.Background(), repo)
	if err != nil {
		return 1, err
	}
	if needed || len(pending) != 0 || len(dependencies.pending()) != 0 {
		return 1, refused
	}
	// A proposed host file a yes could apply is a question too.
	groups, err := box.ReviewApprovalGroups(a.cfg, repo)
	if err != nil {
		return 1, err
	}
	if slices.ContainsFunc(groups, func(r box.HostFilesReview) bool { return len(r.Applicable()) != 0 }) {
		return 1, refused
	}
	if dependencies.usesErr != nil {
		return 1, dependencies.usesErr
	}
	services, err := box.ProjectServicesRefusal(context.Background(), a.cfg, repo)
	if err != nil {
		return 1, err
	}
	if services != nil {
		return 1, services
	}
	ui.Note("%s", netApproveUnchanged)
	if err := showApprovedAccess(context.Background(), a, repo); err != nil {
		return 1, err
	}
	if caseExposure {
		ui.Note("%s", netCaseExposureSettled(paths))
	}
	return 0, nil
}

// showApprovedAccess follows "nothing to approve" with what the standing approval allows, so the
// person sees what they approved without a second command.
func showApprovedAccess(ctx context.Context, a *app, repo string) error {
	for _, name := range box.SharedHiddenFiles(repo) {
		ui.Note("Boxes can read and change %q. To remove this exception, use coop approve --unshare-file.", name)
	}
	for _, name := range box.ApprovedTrackedFiles(repo) {
		ui.Note("Boxes can read the approved version of %q. To hide it, use coop approve --unshare-file.", name)
	}
	access, err := box.ProjectNetworkAccess(ctx, a.cfg, repo)
	if err != nil {
		return err
	}
	writeApprovedAccess(os.Stderr, ui.For(os.Stderr), access)
	return nil
}

// netCaseExposureSettled answers `coop approve --case-exposure` when it has no file access to ask
// about, since that is what the person asked about.
func netCaseExposureSettled(paths []string) string {
	if len(paths) == 0 {
		return "No hidden file can be read under another letter case, so no file access needs approval."
	}
	return "The hidden files that can be read under another letter case are already approved."
}

// offerServiceRules settles a box stuck on missing service rules in one question. Coop knows the names
// and ports, so typing them decides nothing: the decision is this review, and yes both writes the rules
// and approves them. coop approve --json carries the same offer, with a digest that --yes takes back. A
// service with no stated port never gets a guessed one, so its rule stays the person's.
func (a *app) offerServiceRules(ctx context.Context, repo string, services *box.ServicesNeedRules, confirm func(string) bool) (int, error) {
	offer := services.Offer()
	if len(offer) == 0 {
		ui.Warning(services.Headline(), "", services.TerminalRemedy())
		return 0, nil
	}
	ui.Warning(services.Headline(), "", serviceRulesOfferText(offer, services.NoPort()))
	ui.Note("")
	confirmed := confirm(serviceRulesPrompt)
	if err := ctx.Err(); err != nil {
		return 1, err
	}
	if !confirmed {
		ui.Note("Nothing changed. This project's box stays blocked until its services have approved rules.")
		ui.Note("%s", services.TurnOff)
		return 0, nil
	}
	return a.addServiceRules(ctx, repo, services)
}

// addServiceRules writes the rules services offers to project.yaml and approves them, after a person
// said yes to that offer: at a terminal, or by its digest from coop approve --json.
func (a *app) addServiceRules(ctx context.Context, repo string, services *box.ServicesNeedRules) (int, error) {
	offer := services.Offer()
	rules := make([]scaffold.ServiceRule, 0, len(offer))
	for _, draft := range offer {
		rules = append(rules, scaffold.ServiceRule{Service: draft.Name, Ports: draft.Ports})
	}
	added, err := scaffold.AddApprovedServiceRules(repo, rules)
	if err != nil {
		return 1, fmt.Errorf("could not add the rules to %s, so nothing was approved: %w", project.File, err)
	}
	if len(added.Unplaced) != 0 {
		return 1, fmt.Errorf("%s has a layout co:op could not update safely, so nothing changed\n\n  %s", project.File, services.PasteRemedy())
	}
	review, err := box.ReviewProjectNetworkContext(ctx, a.cfg, repo)
	if err != nil {
		return 1, fmt.Errorf("the rules are in %s, but they were not approved: %w\n\n  Review them: coop approve", project.File, err)
	}
	if changed := review.BeyondOffer(services); len(changed) != 0 {
		// The answer covers what the question showed, so a yes never carries a later edit along.
		refused := ui.CommandFailed(ui.List(changed, "and")+" changed after that question, so nothing was approved",
			"The rules co:op added stay in "+project.File+".", [2]string{"Review it:", "coop approve"})
		return 1, errors.Join(refused, review.Discard(context.WithoutCancel(ctx)), review.Close())
	}
	return reportNetChange(errors.Join(review.Commit(ctx), review.Close()), serviceRulesApproved)
}

// serviceRulesOfferText names what a yes adds, and what it leaves for the person.
func serviceRulesOfferText(offer, noPort []box.ServiceDraft) string {
	width := 0
	for _, draft := range offer {
		width = max(width, len(draft.Name))
	}
	lines := []string{"co:op can add rules for these services to " + project.File + " and approve them:"}
	for _, draft := range offer {
		ports := make([]string, 0, len(draft.Ports))
		for _, port := range draft.Ports {
			ports = append(ports, strconv.Itoa(port))
		}
		lines = append(lines, fmt.Sprintf("    %-*s  TCP %s", width, draft.Name, strings.Join(ports, ", ")))
	}
	if len(noPort) != 0 {
		lines = append(lines, "", "  co:op cannot tell these services' ports. To use one, add its rule with the port it listens on, then run coop approve:")
		for _, draft := range noPort {
			lines = append(lines, draft.RuleText())
		}
	}
	return strings.Join(lines, "\n")
}

// reportNetChange finishes a confirmed approval change. One that was saved but could not reach
// running editor sessions is still a success — new runs use it, and only those sessions wait for a
// reconnect — so it gets its ✓ and a caution, never a ✗.
func reportNetChange(err error, done string) (int, error) {
	untold := errors.Is(err, networkstate.ErrSessionsNotTold)
	if err != nil && !untold {
		return 1, err
	}
	ui.OK("%s", done)
	if untold {
		ui.Warn("%s", netSessionsNotTold)
	}
	return 0, nil
}

// reportApproval is reportNetChange for `coop approve`, whose yes may leave box.ssh hosts out of
// the approval: then the closing line names them in place of the plain ✓.
func reportApproval(err error, done string, except []string) (int, error) {
	if len(except) == 0 || err != nil && !errors.Is(err, networkstate.ErrSessionsNotTold) {
		return reportNetChange(err, done)
	}
	for _, line := range except {
		ui.Warn("%s", line)
	}
	if err != nil {
		ui.Warn("%s", netSessionsNotTold)
	}
	return 0, nil
}

func confirmTerminalPrompt(ctx context.Context, prompt string) bool {
	if ctx.Err() != nil {
		return false
	}
	answered := make(chan bool, 1)
	go func() { answered <- ui.Confirm(prompt, false) }()
	select {
	case answer := <-answered:
		return answer
	case <-ctx.Done():
		return false
	}
}

// The question and the answer name everything a yes changes — new runs, and
// running editor sessions (coop acp), which move to new boxes under it — so the
// review above them can be the change and nothing else.
const (
	netApproveIntro     = "Review the requested project access."
	netApprovePrompt    = "Approve this access for new runs and running editor sessions?"
	netApproveApproved  = "Approved for new runs and running editor sessions"
	netApproveUnchanged = "No approval needed: this project's requested access has not changed."
	netSessionsNotTold  = "Running editor sessions keep their current network rules until you reconnect them."

	serviceRulesPrompt   = "Add these rules and approve them for new runs and running editor sessions?"
	serviceRulesApproved = "Rules added and approved for new runs and running editor sessions"

	netCaseExposurePrompt   = "Remember this file access for future runs and service starts using mount protection?"
	netCaseExposureApproved = "File access approved for future runs and service starts using mount protection"
)

// netTerminalOnly refuses a prompt nobody can answer: an unattended run answering "y" is not a
// person. rows come before Help:, such as the program path coop approve also has.
func netTerminalOnly(command string, rows ...[2]string) error {
	return &ui.UsageError{
		Headline: fmt.Sprintf("%q needs your confirmation in a terminal", command),
		Rows:     append(rows, [2]string{"Help:", ui.HelpCommand(command)}),
	}
}

// netApprovalReview is what the confirmation needs from a review: the exact
// before and after, and one commit that consumes it.
type netApprovalReview interface {
	Before() *networkstate.Approval
	After() *networkstate.Approval
	Pending() *networkstate.PendingApproval
	Commit(context.Context) error
	Discard(context.Context) error
}

func confirmProjectApproval(ctx context.Context, review netApprovalReview, cases *box.CaseExposureReview, ssh *sshApproval, out io.Writer, confirm func() bool) error {
	after := review.After()
	if after == nil && (cases == nil || len(cases.Pending) == 0) {
		return errors.New("there is nothing to approve for this project")
	}
	var b strings.Builder
	p := ui.For(os.Stderr)
	fmt.Fprintf(&b, "%s\n", netApproveIntro)
	if pending := review.Pending(); pending != nil && pending.Sentence() != "" {
		fmt.Fprintf(&b, "\nWhy approval is needed:\n  %s\n", pending.Sentence())
	}
	if after != nil {
		writeNetAccessChange(&b, p, review.Before(), after.Posture, after.Envelope)
		writeSecretsChange(&b, p, review.Before(), after, after.Posture)
		if ssh != nil {
			writeSSHChange(&b, p, ssh.plan)
		}
	}
	if cases != nil && len(cases.Pending) > 0 {
		fmt.Fprintln(&b, "\nFILE ACCESS WITH MOUNT PROTECTION")
		fmt.Fprintln(&b, "  These hidden files can be read under another letter case:")
		for _, path := range cases.Paths {
			fmt.Fprintf(&b, "    %s\n", ui.SafeInline(path))
		}
		fmt.Fprintln(&b, "  eBPF protection keeps them hidden without this approval.")
		fmt.Fprintln(&b, "  Approval covers these paths and their future contents for agents and services;")
		fmt.Fprintln(&b, "  new paths need approval again. Running boxes are unchanged.")
	}
	if _, err := io.WriteString(out, b.String()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	confirmed := confirm()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !confirmed {
		// A decline is not an interruption: leave no marker for the next review to misread.
		if err := review.Discard(context.WithoutCancel(ctx)); err != nil {
			return fmt.Errorf("cancelled — nothing was approved, but the pending marker could not be removed: %w", err)
		}
		return errors.New("cancelled — nothing was approved")
	}
	// Servers are contacted only now, after the yes: the project file, which the box can edit, chose
	// them. A host the person does not trust stays out of the approval, and so stays pending.
	if ssh != nil && after != nil {
		if err := ssh.settle(ctx, out, p); err != nil {
			if discardErr := review.Discard(context.WithoutCancel(ctx)); discardErr != nil {
				err = errors.Join(err, discardErr)
			}
			return fmt.Errorf("nothing was approved: %w", err)
		}
	}
	return commitProjectApproval(ctx, review, cases)
}

// commitProjectApproval saves an answered review: file access first, before the network generation
// wakes editor supervisors, then the network approval when the review has one.
func commitProjectApproval(ctx context.Context, review netApprovalReview, cases *box.CaseExposureReview) error {
	if cases != nil {
		if err := cases.Commit(ctx); err != nil {
			return fmt.Errorf("could not save file access approval: %w", err)
		}
	}
	if review.After() == nil {
		return nil
	}
	err := review.Commit(ctx)
	if err != nil && !errors.Is(err, networkstate.ErrSessionsNotTold) && cases != nil && len(cases.Pending) > 0 {
		return fmt.Errorf("file access was saved, but network approval failed: %w", err)
	}
	return err
}

// writeNetAccessChange is the review a person reads before approving: the
// access mode under NETWORK ACCESS — as a before/after pair when it changes,
// one line when it does not — and then the rules, each row's marker saying
// whether it is retained, added or removed. A section with nothing to say is not
// printed.
func writeNetAccessChange(w io.Writer, p ui.Palette, before *networkstate.Approval, mode egress.Mode, requested []egress.Rule) {
	var approved []egress.Rule
	var approvedMode egress.Mode
	if before != nil {
		approved, approvedMode = before.Envelope, before.Posture
	}
	fmt.Fprintf(w, "\n%s\n", p.Bold(p.Cyan("NETWORK ACCESS")))
	writeNetModeChange(w, p, approvedMode, mode)
	add, remove := box.NetworkRuleDiff(approved, requested)
	if rows := netRuleDiffRows(approved, add, remove, netRuleLabels{}); len(rows) != 0 {
		fmt.Fprintf(w, "\n%s%s\n", p.Bold(p.Cyan("NETWORK RULES")), netRuleLegend(p, rows))
		writeNetRuleRows(w, p, rows, 2)
		if slices.ContainsFunc(add, func(rule egress.Rule) bool {
			return (rule.Protocol == "tcp" || rule.Protocol == "udp") && (rule.To.CIDR != "" || rule.To.IP != "")
		}) {
			fmt.Fprintf(w, "  %s\n", netAddressRuleNote)
		}
	}
}

// writeSecretsChange shows, per secret, the requests its real value may be used for, marked like
// the rules: what stays, what is new and what is removed. A secret with nothing left is listed with
// its removed lines, so a narrowing reads as one too.
func writeSecretsChange(w io.Writer, p ui.Palette, before, after *networkstate.Approval, mode egress.Mode) {
	var approved map[string][]string
	var approvedOptional []string
	if before != nil {
		approved, approvedOptional = before.Secrets, before.OptionalSecrets
	}
	requested := after.Secrets
	names, sections := secretChangeRows(approved, requested, netRuleLabels{})
	if len(names) == 0 {
		return
	}
	fmt.Fprintf(w, "\n%s%s\n", p.Bold(p.Cyan("SECRETS")), netRuleLegend(p, slices.Concat(sections...)))
	writeSecretSections(w, p, names, sections, secretFlags{approved, requested, approvedOptional, after.OptionalSecrets}, 2)
	for _, note := range secretScopeNotes(after, mode) {
		fmt.Fprintln(w, "  "+note)
	}
}

// Explain the lines that will remain active once per review. Removed lines
// must not make the new grant sound broader than it is.
func secretScopeNotes(after *networkstate.Approval, mode egress.Mode) []string {
	var active, get, anyMethod, host, one, many bool
	for _, lines := range after.Secrets {
		for _, line := range lines {
			r, err := egress.ParseRequestLine(line)
			if err != nil {
				continue
			}
			active = true
			get = get || r.Method == "GET"
			anyMethod = anyMethod || r.Method == "ANY"
			host = host || strings.HasPrefix(r.Host, "*.")
			for segment := range strings.SplitSeq(r.Path, "/") {
				one = one || segment == "*"
				many = many || segment == "**"
			}
		}
	}
	if !active {
		return nil
	}
	methods := "A trailing slash is optional."
	if get {
		methods += " GET includes HEAD."
	}
	if anyMethod {
		methods += " ANY matches every method."
	}
	notes := []string{methods, "Query values may vary. The _method query parameter requires ANY on that host and path."}
	if host {
		notes = append(notes, "A leading *. matches one subdomain level.")
	}
	if one {
		notes = append(notes, "* matches one path segment.")
	}
	if many {
		notes = append(notes, "** matches zero or more path segments.")
	}
	if mode == egress.Filtered {
		if len(after.OptionalSecrets) != 0 {
			notes = append(notes, "Filtered runs also allow these requests without the secret, while the secret is saved.")
		} else {
			notes = append(notes, "Filtered runs also allow these requests without the secret.")
		}
	}
	return notes
}

// secretChangeRows is the secrets' diff in the rules' shape: the names in order, and for each its
// retained, added and removed lines. `coop approve` and a pending `coop net` both read it.
func secretChangeRows(approved, requested map[string][]string, labels netRuleLabels) ([]string, [][]netRuleRow) {
	names := slices.Sorted(maps.Keys(requested))
	for name := range approved {
		if _, ok := requested[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	sections := make([][]netRuleRow, len(names))
	for i, name := range names {
		was, now := approved[name], requested[name]
		for _, line := range was {
			row := netRuleRow{marker: " ", text: line, label: labels.retained}
			if !slices.Contains(now, line) {
				row.marker, row.label = "-", labels.removed
			}
			sections[i] = append(sections[i], row)
		}
		for _, line := range now {
			if !slices.Contains(was, line) {
				sections[i] = append(sections[i], netRuleRow{marker: "+", text: line, label: labels.added})
			}
		}
	}
	return names, sections
}

// secretFlags are the approved and requested secrets and which of each are optional.
type secretFlags struct {
	approved, requested                 map[string][]string
	approvedOptional, requestedOptional []string
}

// writeSecretSections prints each secret's name over its rows, indent spaces in. An optional secret
// says so, since a box starts without it, and a secret approved before whose flag changed says that
// too: its lines may be unchanged, and the flip alone is what approval is asked for.
func writeSecretSections(w io.Writer, p ui.Palette, names []string, sections [][]netRuleRow, flags secretFlags, indent int) {
	pad := strings.Repeat(" ", indent)
	for i, name := range names {
		verb := "may be used for"
		_, wasApproved := flags.approved[name]
		optional, wasOptional := slices.Contains(flags.requestedOptional, name), slices.Contains(flags.approvedOptional, name)
		switch {
		case len(flags.requested[name]) == 0:
			verb = "will no longer be used for"
		case wasApproved && optional && !wasOptional:
			verb = "(now optional) " + verb
		case wasApproved && !optional && wasOptional:
			verb = "(now required) " + verb
		case optional:
			verb = "(optional) " + verb
		}
		fmt.Fprintf(w, "%s%s %s:\n", pad, ui.SafeInline(name), verb)
		writeNetRuleRows(w, p, sections[i], indent+2)
	}
}

// netOpenWarning is the one red line an unrestricted request earns: it is an
// escalation, and a reader about to type y should see it without color too.
const netOpenWarning = "⚠ An agent can reach any destination; nothing will be blocked"

// netModeDescription is the access mode in the words every network view uses,
// so approve, the posture view and a withdrawal never describe the same mode
// three ways. The raw enum never reaches the screen.
func netModeDescription(mode egress.Mode) string {
	switch mode {
	case egress.Open:
		return "Unrestricted: nothing is blocked."
	case egress.None:
		return "Offline: network access is blocked."
	default:
		return "Filtered: only approved network traffic is allowed."
	}
}
