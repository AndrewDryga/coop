package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
)

// Posture sources, in the order admission resolves them. They are display
// labels for one decision, never a second precedence ladder.
const (
	AccessFromApproval = "remembered approval"
	AccessFromHost     = "COOP_EGRESS"
	AccessFromProject  = "project request"
	AccessFromDefault  = "built-in default"
)

// NetworkAccess is what a project may reach and what it is currently asking
// for. Reading it creates NOTHING — no authority root, no owner key, no
// approval — so a host that never ran a filtered box reports that fact instead
// of growing the state it would then describe.
type NetworkAccess struct {
	Mode   egress.Mode
	Source string
	// Widening is the warning every launch prints when COOP_EGRESS gives runs more access than
	// box.egress asks for, or "".
	Widening string
	// Approval is the remembered host-owned decision, nil when this project was
	// never approved. Requested and RequestedMode are the repo's current ask —
	// exactly what `coop approve` would write; Add and Remove are the rule
	// difference a human would review.
	Approval      *networkstate.Approval
	Requested     []egress.Rule
	RequestedMode egress.Mode
	Add           []egress.Rule
	Remove        []egress.Rule
	// Secrets is box.secrets in canonical lines, and ApprovedSecrets the lines of the approval a
	// review starts from, so a pending change to them is shown as the rules' is. OptionalSecrets
	// names the requested secrets a box starts without, and ApprovedOptional the approved ones.
	Secrets, ApprovedSecrets          map[string][]string
	OptionalSecrets, ApprovedOptional []string
	// Pending is why a launch would refuse right now — a request that is not
	// what was approved. Describing that is the point of this view, so it is
	// reported here rather than raised as an error nobody can act on. It is the
	// same check every launch and `coop init` make.
	Pending *networkstate.PendingApproval
	// Refused is why `coop approve` refuses the current request before saving anything, nil when it
	// would review it. No approval can settle a request it refuses, so Pending then says the reason
	// too, as a launch does.
	Refused error
}

// UsedSecrets is the approved secrets the project file still lists, with their approved lines: what
// a launch gives a box now. An approval keeps a secret the file dropped until `coop approve`
// narrows it, and a launch leaves that one out.
func (a NetworkAccess) UsedSecrets() map[string][]string {
	used := map[string][]string{}
	for name, lines := range a.ApprovedSecrets {
		if _, listed := a.Secrets[name]; listed {
			used[name] = lines
		}
	}
	return used
}

// ProjectNetworkAccess answers `coop net` for one project. It reads the same
// inputs admission does and resolves the mode through the same code, so the
// access shown is the access a launch would get. Host setup is not part of
// it: a launch performs that itself, so its state is machinery, not a decision.
func ProjectNetworkAccess(ctx context.Context, cfg *config.Config, repo string) (NetworkAccess, error) {
	if ctx == nil || cfg == nil {
		return NetworkAccess{}, errors.New("network access requires host configuration and a cancelable context")
	}
	canonical, p, root, exposed, input, err := networkProjectInputs(cfg, repo)
	if err != nil {
		return NetworkAccess{}, err
	}
	out := NetworkAccess{Requested: p.Box.EgressRules, Source: AccessFromDefault}
	preview, err := networkstate.PreviewAdmission(root, canonical, exposed, input)
	if err != nil {
		return NetworkAccess{}, err
	}
	out.Mode, out.Pending, out.Widening = preview.Mode, preview.Pending, widenedProjectEgress(input, preview.Mode)
	if out.Secrets, err = networkstate.CanonicalSecrets(input.Secrets.Requests()); err != nil {
		return NetworkAccess{}, err
	}
	out.OptionalSecrets = input.Secrets.Optional()
	out.Approval = preview.Approval
	out.Source, out.RequestedMode = postureSource(input, out.Approval), approvalMode(input, out.Approval)
	out.Add, out.Remove = NetworkRuleDiff(approvedEnvelope(out.Approval), out.Requested)
	if out.Approval != nil {
		out.ApprovedSecrets, out.ApprovedOptional = out.Approval.Secrets, out.Approval.OptionalSecrets
	}
	return out.withRefusal(p), nil
}

// withRefusal adds what `coop approve` would refuse in the request (Refused), and says it in place of
// a pending review, as pendingRefusal does for a launch.
func (a NetworkAccess) withRefusal(p *project.Project) NetworkAccess {
	a.Refused = approvalRefusal(p, a.RequestedMode)
	if a.Refused != nil && a.Pending != nil {
		additive := a.Pending.Additive // a launch still runs on the approval, whatever approve says of the request
		a.Pending = unapprovable(a.Refused)
		a.Pending.Additive = additive
	}
	return a
}

// approvalRefusal is why `coop approve` refuses a project's request before it saves anything, nil
// when it reviews it: a provider rule, a rule this release cannot enforce, alone or beside the
// others, or a serve port the gateway takes for itself. A launch would refuse each of them, and no
// approval changes that, so a launch and `coop net` name the refusal in place of sending a person
// to coop approve. mode is the access the review would approve (approvalMode).
func approvalRefusal(p *project.Project, mode egress.Mode) error {
	for _, rule := range p.Box.EgressRules {
		if rule.To.Provider != "" {
			return errors.New("this release has no optional provider features to approve — an agent's core endpoints are allowed automatically, so drop the provider rule")
		}
	}
	if err := checkSupportedRequests(networkstate.Admission{Requests: p.Box.EgressRules}); err != nil {
		return err
	}
	if mode != egress.Filtered {
		return nil
	}
	return checkFilteredServePorts(p.Serve.Ports, egress.TLSPorts(p.Box.EgressRules))
}

// unapprovable is the pending approval of a request `coop approve` refuses: only an edit to the file
// settles it, so it says approve's reason where a plain pending request says what changed since the last approval.
// It is still a pending approval, so a caller that waits for a person still waits.
func unapprovable(refused error) *networkstate.PendingApproval {
	return &networkstate.PendingApproval{
		Reason: "the network settings cannot be approved: " + refused.Error(),
		Cause:  "The network settings in " + project.File + " cannot be approved: " + refused.Error() + "."}
}

// priorApproval is the approval a review of this project starts from: nil when there is none, or no
// authority store yet. It creates nothing.
func priorApproval(root, canonical string, exposed []string) (*networkstate.Approval, error) {
	store, err := networkstate.OpenExisting(root, exposed)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	before, err := store.PriorApproval(canonical)
	return before, errors.Join(err, store.Close())
}

// postureSource names the input that decided the mode. It mirrors
// Admission.resolveMode's order exactly; a remembered approval outranks the
// repo precisely so deleting YAML cannot change what a human approved.
func postureSource(input networkstate.Admission, approval *networkstate.Approval) string {
	switch {
	case input.HostOffline():
		return AccessFromHost
	case approval != nil:
		return AccessFromApproval
	case input.HostPreference != nil:
		return AccessFromHost
	case input.ProjectMode != nil, len(input.Requests) != 0:
		return AccessFromProject
	default:
		return AccessFromDefault
	}
}

// ProjectNetworkApproval is a host-only review capability. It holds the exact
// before/after an operator is shown plus the digest that binds that view, so a
// decision can never be applied to a request that changed underneath it.
type ProjectNetworkApproval struct {
	store     *networkstate.Store
	project   string
	mode      egress.Mode
	requests  []egress.Rule
	services  map[string]string
	secrets   project.Secrets
	sshPlan   SSHPlan
	ssh       []networkstate.SSHGrant
	review    networkstate.ApprovalReview
	pending   *networkstate.PendingApproval
	unchanged bool
	used      bool
}

type projectNetworkReviewInputs struct {
	canonical string
	project   *project.Project
	root      string
	exposed   []string
	admission networkstate.Admission
	before    *networkstate.Approval
	pending   *networkstate.PendingApproval
	sshPlan   SSHPlan
	needs     bool
}

// Test-only scheduling point for proving that marker transitions are decided under the
// cross-box launch lock. Production leaves it nil.
var afterNetworkReviewInputsLoaded func()

func loadProjectNetworkReviewInputs(cfg *config.Config, repo string) (projectNetworkReviewInputs, error) {
	return projectNetworkReviewFor(cfg, repo, nil)
}

func projectNetworkReviewFor(cfg *config.Config, repo string, proposed *project.Project) (projectNetworkReviewInputs, error) {
	canonical, p, root, exposed, input, err := networkProjectInputsFor(cfg, repo, proposed)
	if err != nil {
		return projectNetworkReviewInputs{}, err
	}
	before, err := priorApproval(root, canonical, exposed)
	if err != nil {
		return projectNetworkReviewInputs{}, err
	}
	// Refused before anything is saved, or even opened for writing: a launch would refuse it.
	if err := approvalRefusal(p, approvalMode(input, before)); err != nil {
		return projectNetworkReviewInputs{}, err
	}
	if input.HostOffline() { // a review is about what runs without COOP_EGRESS=offline may do
		input.HostPreference = nil
	}
	modeChanged := before != nil && approvalMode(input, before) != before.Posture
	// A mode change needs review whatever the preview finds, so there the preview only names the
	// cause the review shows: a preview error leaves that line out rather than stopping the review.
	preview, previewErr := networkstate.PreviewAdmission(root, canonical, exposed, input)
	if previewErr != nil && !modeChanged {
		return projectNetworkReviewInputs{}, previewErr
	}
	pending := preview.Pending
	// Adding the first service saves a local approval. Show the inherited
	// rules for review before the service offer can make them permanent.
	localReview := false
	if before == nil && preview.Approval != nil && len(preview.Approval.Envelope) != 0 && len(preview.Approval.Services) == 0 {
		services, err := ServicesRefusalUnder(cfg, repo, NetworkAccess{Mode: preview.Mode, Approval: preview.Approval})
		if err != nil {
			return projectNetworkReviewInputs{}, err
		}
		localReview = services != nil && len(services.Offer()) != 0
	}
	// An approved SSH key the agent no longer holds is a question too when one key can replace it.
	plan := projectSSHPlan(p, before)
	// A file that only dropped approved secrets starts runs without asking. The approval still holds
	// the dropped ones, so `coop approve` offers to take them out: until it does, putting one back
	// into the file as it was approved needs no new approval.
	droppedSecrets := before != nil && before.CoversSecrets(p.Box.Secrets) && !before.KeepsSecrets(p.Box.Secrets)
	return projectNetworkReviewInputs{canonical: canonical, project: p, root: root, exposed: exposed, admission: input,
		before: before, pending: pending, sshPlan: plan, needs: modeChanged || pending != nil || localReview || plan.Repicks() || droppedSecrets}, nil
}

// PreviewProjectNetwork is the review ReviewProjectNetworkContext would show, read from the same
// inputs without creating, locking or waiting for anything: the approval a yes would save and the
// one it would replace. It cannot be committed. `coop approve --json` prints it, and
// `coop approve --digest <digest> --yes` compares it before it reviews for real.
func PreviewProjectNetwork(cfg *config.Config, repo string) (*ProjectNetworkApproval, error) {
	return PreviewProjectNetworkEdit(cfg, repo, nil)
}

// PreviewProjectNetworkEdit reviews a proposed configuration without writing
// it. Only the preview accepts an edit. A real approval always reads disk.
func PreviewProjectNetworkEdit(cfg *config.Config, repo string, proposed *project.Project) (*ProjectNetworkApproval, error) {
	if cfg == nil {
		return nil, errors.New("network approval requires host configuration")
	}
	inputs, err := projectNetworkReviewFor(cfg, repo, proposed)
	if err != nil {
		return nil, err
	}
	if !inputs.needs {
		return &ProjectNetworkApproval{project: inputs.canonical, unchanged: true}, nil
	}
	mode := approvalMode(inputs.admission, inputs.before)
	after, err := networkstate.ProposedApproval(mode, inputs.project.Box.EgressRules, inputs.admission.Services,
		inputs.project.Box.Secrets, inputs.sshPlan.Settled())
	if err != nil {
		return nil, err
	}
	return &ProjectNetworkApproval{project: inputs.canonical, mode: mode, requests: inputs.project.Box.EgressRules,
		services: inputs.admission.Services, secrets: inputs.project.Box.Secrets, sshPlan: inputs.sshPlan, ssh: inputs.sshPlan.Settled(),
		review: networkstate.ApprovalReview{Before: inputs.before, After: after}, pending: inputs.pending}, nil
}

// ProjectNetworkReviewNeeded reports whether `coop approve` has a network question to ask about this
// project, from the same inputs its review loads: no means it would say nothing changed. A request it
// would refuse is that refusal. It writes nothing, so it needs no terminal.
func ProjectNetworkReviewNeeded(cfg *config.Config, repo string) (bool, error) {
	if cfg == nil {
		return false, errors.New("network approval requires host configuration")
	}
	inputs, err := loadProjectNetworkReviewInputs(cfg, repo)
	return inputs.needs, err
}

// ReviewProjectNetworkContext is ReviewProjectNetwork with cancellation for the transition lock.
// A first approval can legitimately wait for live sandbox mount windows; Ctrl-C must release that
// wait without creating a project marker or owner decision.
func ReviewProjectNetworkContext(ctx context.Context, cfg *config.Config, repo string) (_ *ProjectNetworkApproval, err error) {
	if ctx == nil {
		return nil, errors.New("network approval requires a cancelable context")
	}
	if cfg == nil {
		return nil, errors.New("network approval requires host configuration")
	}
	inputs, err := loadProjectNetworkReviewInputs(cfg, repo)
	if err != nil {
		return nil, err
	}
	if !inputs.needs {
		return &ProjectNetworkApproval{project: inputs.canonical, unchanged: true}, nil
	}
	if afterNetworkReviewInputsLoaded != nil {
		afterNetworkReviewInputsLoaded()
	}

	// Reusing an exact existing binding is read-only and does not need to interrupt running boxes.
	// A missing, replaced, or moved marker is a transition: make that decision from the validator,
	// not an unlocked path probe, then repeat the whole policy read under the exclusive launch lock.
	if existing, openErr := networkstate.OpenExisting(inputs.root, inputs.exposed); openErr == nil {
		before, reviewErr := existing.PriorApproval(inputs.canonical)
		if reviewErr == nil {
			mode := approvalMode(inputs.admission, before)
			var review networkstate.ApprovalReview
			var transition bool
			review, transition, reviewErr = existing.ReviewApprovalExisting(inputs.canonical, mode,
				inputs.project.Box.EgressRules, nil, inputs.admission.Services, inputs.project.Box.Secrets, inputs.sshPlan.Settled())
			if reviewErr == nil && !transition {
				return &ProjectNetworkApproval{store: existing, project: inputs.canonical, mode: mode,
					requests: inputs.project.Box.EgressRules, services: inputs.admission.Services,
					secrets: inputs.project.Box.Secrets, sshPlan: inputs.sshPlan, ssh: inputs.sshPlan.Settled(),
					review: review, pending: inputs.pending}, nil
			}
		}
		closeErr := existing.Close()
		if reviewErr != nil || closeErr != nil {
			return nil, errors.Join(reviewErr, closeErr)
		}
	} else if !errors.Is(openErr, fs.ErrNotExist) {
		return nil, openErr
	}

	unlockTransition, err := lockApprovalTransition(ctx, inputs.canonical)
	if err != nil {
		return nil, fmt.Errorf("wait for active boxes before anchoring network approval: %w", err)
	}
	defer unlockTransition()
	refreshed, err := loadProjectNetworkReviewInputs(cfg, repo)
	if err != nil {
		return nil, err
	}
	if refreshed.canonical != inputs.canonical {
		return nil, errors.New("project directory changed while active boxes were draining — run 'coop approve' again")
	}
	inputs = refreshed
	if !inputs.needs {
		return &ProjectNetworkApproval{project: inputs.canonical, unchanged: true}, nil
	}
	// Approve may create the authority root and its owner key, as a filtered
	// launch, a filtered build and setup do; reads and forget open it with
	// OpenExisting and never create it.
	if err := forkspace.ExcludeIfRepository(inputs.canonical, "/"+networkstate.ProjectApprovalMarker); err != nil {
		return nil, fmt.Errorf("exclude project approval marker: %w", err)
	}
	store, err := networkstate.Open(inputs.root, inputs.exposed)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, store.Close())
		}
	}()
	before, err := store.PriorApproval(inputs.canonical)
	if err != nil {
		return nil, err
	}
	mode := approvalMode(inputs.admission, before)
	review, err := store.ReviewApproval(inputs.canonical, mode, inputs.project.Box.EgressRules, nil, inputs.admission.Services,
		inputs.project.Box.Secrets, inputs.sshPlan.Settled())
	if err != nil {
		return nil, err
	}
	return &ProjectNetworkApproval{store: store, project: inputs.canonical, mode: mode, requests: inputs.project.Box.EgressRules,
		services: inputs.admission.Services, secrets: inputs.project.Box.Secrets, sshPlan: inputs.sshPlan, ssh: inputs.sshPlan.Settled(),
		review: review, pending: inputs.pending}, nil
}

func (a *ProjectNetworkApproval) Before() *networkstate.Approval { return a.review.Before }
func (a *ProjectNetworkApproval) After() *networkstate.Approval  { return a.review.After }

// Project is the canonical project directory the review is for.
func (a *ProjectNetworkApproval) Project() string { return a.project }
func (a *ProjectNetworkApproval) Pending() *networkstate.PendingApproval {
	if a == nil {
		return nil
	}
	return a.pending
}

// Unchanged reports a request that is exactly what was approved already: there
// is no security question to ask, and nothing was written to find that out.
func (a *ProjectNetworkApproval) Unchanged() bool { return a != nil && a.unchanged }

// Commit writes the reviewed approval. The store rechecks the digest, so a
// request or a stored approval that moved during the prompt fails instead of
// remembering something nobody saw.
func (a *ProjectNetworkApproval) Commit(ctx context.Context) error {
	if a == nil || a.store == nil || a.used {
		return errors.New("this approval was already answered")
	}
	a.used = true
	return a.store.Approve(ctx, a.project, a.mode, a.requests, nil, a.services, a.secrets, a.ssh, a.review.Digest)
}

// SSHPlan is what the review resolved for box.ssh before anything was contacted.
func (a *ProjectNetworkApproval) SSHPlan() SSHPlan {
	if a == nil {
		return SSHPlan{}
	}
	return a.sshPlan
}

// SSHGrants is the box.ssh grants a Commit would store now.
func (a *ProjectNetworkApproval) SSHGrants() []networkstate.SSHGrant {
	if a == nil {
		return nil
	}
	return slices.Clone(a.ssh)
}

// UseSSH replaces the box.ssh grants with the ones the person settled after the review: host keys
// read from the servers and trusted, a re-picked client key. The rest of the review stays exactly
// what was shown; an approval stored in between makes it ErrApprovalChanged, so a yes never covers a
// change nobody saw.
func (a *ProjectNetworkApproval) UseSSH(grants []networkstate.SSHGrant) error {
	if a == nil || a.store == nil || a.used {
		return errors.New("this approval was already answered")
	}
	review, transition, err := a.store.ReviewApprovalExisting(a.project, a.mode, a.requests, nil, a.services, a.secrets, grants)
	if err != nil {
		return err
	}
	if transition || !sameJSON(review.Before, a.review.Before) {
		return networkstate.ErrApprovalChanged
	}
	a.review, a.ssh = review, slices.Clone(grants)
	return nil
}

// Discard is the answer "no" to a review: a first review leaves nothing behind, so the next one
// reads like it.
func (a *ProjectNetworkApproval) Discard(ctx context.Context) error {
	if a == nil || a.store == nil || a.used {
		return nil
	}
	return a.store.DiscardUnapprovedReview(ctx, a.project)
}

// BeyondOffer names what a Commit of this review would save that offer did not show a person, such as
// box.secrets, or nil when it saves the approval the review starts from with only the offered rules
// added, over the service definitions offer pinned. The rules are written after the person answers,
// and a box can edit the project's files while the question waits, so a yes covers only the offer and
// never a later edit. Every field of the saved approval is compared.
func (a *ProjectNetworkApproval) BeyondOffer(offer *ServicesNeedRules) []string {
	if a == nil || a.store == nil || offer == nil || a.review.After == nil {
		return []string{"This project's files"}
	}
	before, after := a.review.Before, a.review.After
	if before == nil { // a first approval starts from nothing, under the identity this review made
		before = &networkstate.Approval{Version: after.Version, ProjectID: after.ProjectID, ProjectAnchor: after.ProjectAnchor,
			Posture: egress.Filtered}
	}
	var changed []string
	if after.Posture != egress.Filtered || after.Posture != before.Posture {
		changed = append(changed, "box.egress")
	}
	// Features come from the rules alone, so a change to them is a change to box.egress_rules.
	if !offeredRulesOnly(before.Envelope, after.Envelope, offer.Offer()) || !sameJSON(before.Features, after.Features) {
		changed = append(changed, "box.egress_rules")
	}
	if !sameJSON(before.Secrets, after.Secrets) || !slices.Equal(before.OptionalSecrets, after.OptionalSecrets) {
		changed = append(changed, "box.secrets")
	}
	if !sameJSON(before.SSH, after.SSH) {
		changed = append(changed, "box.ssh")
	}
	// Before has no service rules, or there would be no offer, so the definitions saved are offer's. A
	// dependency's name is whatever the Compose file says, so it is quoted.
	var services []string
	for name, digest := range after.Services {
		if shown, ok := offer.digests[name]; !ok || shown != digest {
			services = append(services, name)
		}
	}
	for name := range offer.digests {
		if _, ok := after.Services[name]; !ok {
			services = append(services, name)
		}
	}
	slices.Sort(services)
	for _, name := range services {
		changed = append(changed, "Compose service "+strconv.Quote(name))
	}
	if after.Version != before.Version || after.ProjectID != before.ProjectID || after.ProjectAnchor != before.ProjectAnchor {
		changed = append(changed, networkstate.ProjectApprovalMarker)
	}
	return changed
}

// offeredRulesOnly reports whether after is before with the offered service rules added and nothing
// else, compared in the canonical form an approval stores.
func offeredRulesOnly(before, after []egress.Rule, offered []ServiceDraft) bool {
	rules := make([]egress.Rule, 0, len(offered))
	for _, draft := range offered {
		rules = append(rules, egress.Rule{To: egress.Destination{Service: draft.Name}, Protocol: "tcp", Ports: draft.Ports})
	}
	want, err := egress.NormalizeRules(rules)
	if err != nil {
		return false
	}
	add, remove := NetworkRuleDiff(before, after)
	extra, missing := NetworkRuleDiff(want, add)
	return len(remove) == 0 && len(extra) == 0 && len(missing) == 0
}

func (a *ProjectNetworkApproval) Close() error {
	if a == nil || a.store == nil {
		return nil
	}
	store := a.store
	a.store = nil
	return store.Close()
}

// approvalMode is the access the repo's request asks about: the mode it names,
// else filtered when it names rules, and a project with no opinion keeps the
// access already remembered. It mirrors the pending check's own derivation.
func approvalMode(input networkstate.Admission, before *networkstate.Approval) egress.Mode {
	switch {
	case input.ProjectMode != nil:
		return *input.ProjectMode
	case len(input.Requests) != 0:
		return egress.Filtered
	case before != nil:
		return before.Posture
	case input.HostPreference != nil:
		// A first approval that only box.secrets asked for keeps the mode COOP_EGRESS gives these runs:
		// a remembered filtered posture would outrank it from then on.
		return *input.HostPreference
	default:
		return egress.Filtered
	}
}

// networkProjectInputs resolves the one canonical project identity, its
// configuration and the admission inputs both the access view and the approval
// review are built from, so neither can read a different project than a launch.
func networkProjectInputs(cfg *config.Config, repo string) (string, *project.Project, string, []string, networkstate.Admission, error) {
	return networkProjectInputsFor(cfg, repo, nil)
}

func networkProjectInputsFor(cfg *config.Config, repo string, p *project.Project) (string, *project.Project, string, []string, networkstate.Admission, error) {
	fail := func(err error) (string, *project.Project, string, []string, networkstate.Admission, error) {
		return "", nil, "", nil, networkstate.Admission{}, err
	}
	canonical, err := canonicalProjectDir(repo)
	if err != nil {
		return fail(err)
	}
	if p == nil {
		p, err = project.Load(repo)
		if err != nil {
			return fail(err)
		}
	}
	root, err := NetworkStatePath()
	if err != nil {
		return fail(err)
	}
	exposed, err := networkExposureRoots(cfg, RunSpec{Repo: repo})
	if err != nil {
		return fail(err)
	}
	input, err := networkAdmissionInput(cfg, p, NetworkAdmission{}, exposed)
	if err != nil {
		return fail(err)
	}
	if input.Services, err = requestedServiceDigests(repo, p, false); err != nil {
		return fail(err)
	}
	return canonical, p, root, exposed, input, nil
}

// requestedServiceDigests is the reviewed identity of every Compose service the
// project's rules name and its required dependencies. Dependencies are pinned
// for startup but do not become direct network grants.
func requestedServiceDigests(repo string, p *project.Project, repoReadOnly bool) (map[string]string, error) {
	return composeServiceDigests(ComposeFileAt(repo, p.ComposeRel()), repo, repoReadOnly, requestedServices(p.Box.EgressRules))
}

// requestedServices is every Compose service this request names, sorted, once.
func requestedServices(rules []egress.Rule) []string {
	var out []string
	for _, rule := range rules {
		if name := rule.To.Service; name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func checkApprovedServicesData(approval *networkstate.Approval, data []byte) error {
	if approval == nil || len(approval.Services) == 0 {
		return nil
	}
	names := make([]string, 0, len(approval.Services))
	for name := range approval.Services {
		names = append(names, name)
	}
	slices.Sort(names)
	digests, err := composeServiceDigestsData(data, names)
	if err != nil {
		return err
	}
	for _, name := range names {
		if digests[name] != approval.Services[name] {
			return fmt.Errorf("the Compose service %q changed since it was approved — review it with 'coop approve'", name)
		}
	}
	return nil
}

func approvedEnvelope(approval *networkstate.Approval) []egress.Rule {
	if approval == nil {
		return nil
	}
	return approval.Envelope
}

// NetworkRuleDiff is a plain set difference over canonical rules: what the repo
// now asks for that is not approved, and what is approved that it no longer
// asks for. There is no ordering, precedence or merge here.
func NetworkRuleDiff(approved, requested []egress.Rule) (add, remove []egress.Rule) {
	key := func(rules []egress.Rule) []string {
		out := make([]string, 0, len(rules))
		for _, rule := range rules {
			data, _ := json.Marshal(rule)
			out = append(out, string(data))
		}
		return out
	}
	approvedKeys, requestedKeys := key(approved), key(requested)
	for i, k := range requestedKeys {
		if !slices.Contains(approvedKeys, k) {
			add = append(add, requested[i])
		}
	}
	for i, k := range approvedKeys {
		if !slices.Contains(requestedKeys, k) {
			remove = append(remove, approved[i])
		}
	}
	return add, remove
}
