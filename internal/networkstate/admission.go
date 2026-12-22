package networkstate

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/prose"
)

// Admission separates presence from defaults and authority from requests. Only
// ProjectMode and Requests may originate in repository configuration. Existing
// sessions load their captured snapshot instead of calling Admit again.
type Admission struct {
	InvocationMode *egress.Mode
	HostPreference *egress.Mode
	ProjectMode    *egress.Mode
	Requests       []egress.Rule
	// Services is the reviewed identity of each Compose service Requests name and its startup
	// dependencies, keyed by name. Only Requests are network grants.
	Services map[string]string
	Operator []egress.Input
	Bundles  []egress.Bundle
	// Automatic is host-captured shared MCP connectivity. Like provider core
	// dependencies it neither selects filtered mode nor creates offline exceptions.
	Automatic          []egress.Input
	ExportDestinations bool
	// Secrets is box.secrets: the requests each saved secret may be used for. A request like the
	// rules, but one every online mode compares, since it limits the secret rather than the network.
	Secrets project.Secrets
	// SSH is box.ssh: the hosts the box may sign in to with a key from the person's SSH agent. Like
	// Secrets it limits a credential, so every online mode compares it.
	SSH []project.SSHHost
}

// AdmissionPreview separates two questions a launch answers at once: which
// posture these inputs resolve to, and whether the project's current request
// is exactly what was approved. A read-only posture view needs them
// apart — a pending request is exactly what it exists to show, so refusing to
// describe the project would hide the one fact the operator came for.
type AdmissionPreview struct {
	// Approval is the same decision used for Mode and Pending. Reading the
	// checkout's own record separately would miss an inherited policy.
	Approval *Approval
	Mode     egress.Mode
	// Default is true when no input chose Mode — no flag, remembered approval,
	// COOP_EGRESS, project mode or rule — so the built-in filtered default did.
	// A launch tells the person so; it grants nothing.
	Default bool
	// Pending is non-nil when the request needs review before a launch. It is
	// never a reason to widen anything: the launch path refuses on it before it
	// admits. Admit itself does not check it — it enforces a withdrawal, the
	// project directory and that the requests stay inside the approved envelope
	// — so a new caller must refuse on Pending too.
	Pending *PendingApproval
}

// PendingApproval is the ONE condition every launch refuses on and every view
// reports: the access set in .agent/project.yaml is not what a human approved.
// The one exception is a request that only adds to the approval (Additive): a
// launch then runs on the approval, and the views still report the request.
// Reason is a clause that reads after "cannot start because"; Cause is the same
// fact as a standalone sentence, for a view that states it on its own line.
// Neither carries the remedy, which is always the same — `coop approve`.
type PendingApproval struct {
	Reason string
	Cause  string
	// Additive says an approval exists and the request keeps all of it and only asks for more
	// (Admission.addsOnly). A launch then runs on the approval instead of refusing; a view still
	// reports the request as pending.
	Additive bool
}

func (p *PendingApproval) Error() string { return p.Reason }

// Sentence is the cause a view prints. A pending condition that never wrote one
// falls back to its own clause capitalized, so a new cause is readable before it
// is given its own sentence rather than silently blank.
func (p *PendingApproval) Sentence() string {
	switch {
	case p == nil:
		return ""
	case p.Cause != "":
		return p.Cause
	case p.Reason == "":
		return ""
	}
	text := prose.Start(p.Reason)
	if !strings.HasSuffix(text, ".") {
		text += "."
	}
	return text
}

// pendingApproval compares the exact request — the mode the project names, its
// normalized rules and the reviewed identity of each service — with the stored
// approval. It is the same comparison `coop approve` asks about, so a view
// that reports nothing pending and an approve that finds nothing to approve can
// never disagree. Without an approval only a widening needs a human: unrestricted
// access, or any rule at all. A project asking for filtered or offline access with
// no rules is inside what coop grants on its own.
//
// The mode the file names counts only where it would decide anything. With no
// approval, an explicit --egress or COOP_EGRESS outranks it, so under one the
// file's "open" is moot and refusing the run over it would protect nothing.
// An approval outranks COOP_EGRESS open or filtered, though, so a box.egress
// that is not the approved mode is pending with COOP_EGRESS set as without it;
// only a one-off --egress filtered leaves it moot.
// The same holds for the whole request under a one-off --egress open or
// offline: rules only add to filtered access, so that run does not use them.
// COOP_EGRESS open or filtered is not a one-off: a remembered approval outranks
// it, so approving the request still changes what later runs get. COOP_EGRESS
// offline uses no rules and outranks every approval, so it asks for nothing.
func (a Admission) pendingApproval(approval *Approval) (*PendingApproval, error) {
	rules, err := egress.NormalizeRules(a.Requests)
	if err != nil {
		return nil, err
	}
	if a.HostOffline() || a.InvocationMode != nil && *a.InvocationMode == egress.None {
		return nil, nil // an offline box reaches nothing, so neither rules, secrets nor SSH hosts decide anything
	}
	if a.InvocationMode != nil && *a.InvocationMode != egress.Filtered {
		return a.pendingUse(approval)
	}
	if approval == nil {
		overridden := a.InvocationMode != nil || a.HostPreference != nil
		if a.ProjectMode != nil && *a.ProjectMode == egress.Open && !overridden {
			return pendingBecause(openNotApproved), nil
		}
		if len(rules) != 0 {
			return pendingBecause(rulesNotApproved), nil
		}
		return a.pendingUse(nil)
	}
	// A project that names no mode keeps the one that was approved; rules alone
	// imply filtered, exactly as they do when a launch resolves the mode.
	mode := approval.Posture
	switch {
	case a.InvocationMode != nil:
	case a.ProjectMode != nil:
		mode = *a.ProjectMode
	case len(rules) != 0:
		mode = egress.Filtered
	}
	if a.ProjectMode != nil && mode != approval.Posture {
		return changedProjectMode(mode, a.HostPreference), nil
	}
	if mode != approval.Posture || !sameRules(rules, approval.Envelope) {
		return pendingBecause(rulesChanged), nil
	}
	if !maps.Equal(a.Services, approval.Services) {
		for name, digest := range approval.Services {
			if current, ok := a.Services[name]; ok && current != digest {
				return &PendingApproval{Reason: fmt.Sprintf("the Compose service %q changed since it was approved", name),
					Cause: fmt.Sprintf("The Compose service %q changed after its network access was approved.", name)}, nil
			}
		}
		// A service the rules name was added or dropped, or one it depends on: the rules are the same.
		return pendingBecause(servicesChanged), nil
	}
	return a.pendingUse(approval)
}

// pendingSecrets is pending when box.secrets asks for anything that was not approved: a new secret,
// a secret with other lines, or another optional mark. A file that only dropped approved secrets asks
// for less than the approval holds and needs no new one: a launch gives the box the secrets the file
// still lists (Approval.CoversSecrets), never the dropped ones.
func (a Admission) pendingSecrets(approval *Approval) (*PendingApproval, error) {
	if mode, err := a.resolveMode(approval); err == nil && mode == egress.None {
		return nil, nil // box.egress or an approval chose offline: the box reaches nothing
	}
	requested, err := CanonicalSecrets(a.Secrets.Requests())
	if err != nil {
		return nil, err
	}
	var approved map[string][]string
	var optional []string
	if approval != nil {
		approved, optional = approval.Secrets, approval.OptionalSecrets
	}
	if equalJSON(requested, approved) && slices.Equal(a.Secrets.Optional(), optional) {
		return nil, nil
	}
	if approval.CoversSecrets(a.Secrets) {
		return nil, nil
	}
	if approval == nil {
		return &PendingApproval{Reason: "API secret use is not approved yet", Cause: "API secret use is not approved yet."}, nil
	}
	return &PendingApproval{Reason: "API secret use changed since your last approval",
		Cause: "API secret use changed since your last approval."}, nil
}

// changedProjectMode is pending for a box.egress that is not the approved mode. A COOP_EGRESS open
// or filtered does not decide over an approval, so the refusal names it too: setting it does not
// settle the change.
func changedProjectMode(mode egress.Mode, host *egress.Mode) *PendingApproval {
	pending := pendingBecause(modeChangedTo + mode.Word() + sinceApproval)
	if host != nil {
		pending.Reason += ", and COOP_EGRESS=" + host.Word() + " does not override an approval"
		pending.Cause += " COOP_EGRESS=" + host.Word() + " does not override an approval."
	}
	return pending
}

// The network clauses of a pending reason. Each says what changed and whether it was approved; the
// project file is where a setting lives, never who asks. A fork's stop report reads them back
// through AwaitsNetworkApproval, so a new network clause belongs in both.
const (
	rulesNotApproved = "the network rules are not approved yet"
	rulesChanged     = "the network rules changed since your last approval"
	openNotApproved  = "unrestricted network access is not approved yet"
	servicesChanged  = "the Compose services changed since your last approval"
	modeChangedTo    = "the network mode changed to "
	sinceApproval    = " since your last approval"
)

// pendingBecause is a pending approval for one clause, with its sentence.
func pendingBecause(reason string) *PendingApproval {
	cause := strings.TrimPrefix(reason, "the ")
	return &PendingApproval{Reason: reason, Cause: strings.ToUpper(cause[:1]) + cause[1:] + "."}
}

// AwaitsNetworkApproval reports whether a launch refusal names network access that waits for coop
// approve: the rules, unrestricted access, a changed mode or the Compose services the rules name.
func AwaitsNetworkApproval(text string) bool {
	for _, clause := range []string{rulesNotApproved, rulesChanged, openNotApproved, servicesChanged} {
		if strings.Contains(text, clause) {
			return true
		}
	}
	_, after, ok := strings.Cut(text, modeChangedTo)
	return ok && strings.Contains(after, sinceApproval)
}

// sameRules is set equality over canonical rules; both sides are normalized, so
// the JSON of a rule is its identity.
func sameRules(a, b []egress.Rule) bool {
	if len(a) != len(b) {
		return false
	}
	for _, rule := range a {
		if !slices.ContainsFunc(b, func(other egress.Rule) bool { return equalJSON(rule, other) }) {
			return false
		}
	}
	return true
}

// PreviewAdmission performs no publication and returns no authority handle. It
// lets ordinary launches inspect volume exposure before a first owner key is
// created. The caller must still Admit, and refuse if preparation changes mode.
// It writes nothing.
func PreviewAdmission(path, project string, exposed []string, input Admission) (AdmissionPreview, error) {
	if err := CheckPathExposure(path, exposed); err != nil {
		return AdmissionPreview{}, err
	}
	store, err := openFiles(path, exposed, false)
	if errors.Is(err, os.ErrNotExist) {
		return input.previewWithoutStore(project)
	}
	if err != nil {
		return AdmissionPreview{}, err
	}
	defer store.Close()
	if err := store.loadKey(false); err != nil {
		return AdmissionPreview{}, err
	}
	if store.key == nil {
		return input.previewWithoutStore(project)
	}
	return store.admissionPreview(project, input)
}

// previewWithoutStore is the preview of a project on a computer whose store holds no owner key, so
// it holds no approval either. A marker Coop made for an earlier store is a re-enrollment, as it is
// for a store with a key (checkDirectory): the launch waits for `coop approve` in every mode.
func (a Admission) previewWithoutStore(project string) (AdmissionPreview, error) {
	stale, err := orphanedProjectMarker(project)
	if err != nil {
		return AdmissionPreview{}, err
	}
	preview, err := a.preview(nil, false)
	if err == nil && stale && preview.Pending == nil {
		preview.Pending = markerWithoutApproval()
	}
	return preview, err
}

// orphanedProjectMarker says whether the project holds a marker that outlived the store it names, as
// after ~/.local/state/coop was deleted: true for one that grants nothing and that `coop approve`
// replaces (staleOwnMarker), false for a project with no marker. Anything else in the marker's place
// is not known to be Coop's own leftover, and a person looks at it first. Nothing is written here.
func orphanedProjectMarker(project string) (bool, error) {
	_, err := os.Lstat(filepath.Join(project, ProjectApprovalMarker))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect project network approval marker: %w", err)
	}
	if staleOwnMarker(project) {
		return true, nil
	}
	return false, errors.New("this project has a network approval marker but co:op's private authority store is missing, as after its state folder was deleted; " + markerRecovery)
}

// admissionPreview is preparation only: it lets the host resolve posture before
// deriving any filtered dependency. Admit rereads approval and performs the
// actual authorization once those dependencies exist.
func (s *Store) admissionPreview(project string, input Admission) (AdmissionPreview, error) {
	policy, err := s.admissionPolicy(project, input)
	if err != nil {
		return AdmissionPreview{}, err
	}
	preview, err := input.preview(policy.approval, policy.withdrawn)
	if err != nil {
		return AdmissionPreview{}, err
	}
	// A replaced project directory is exactly the pending review this view
	// exists to report: describing it beats failing the read nobody can act on.
	if policy.drift != nil {
		preview.Pending = policy.drift
	}
	return preview, nil
}

func (a Admission) preview(approval *Approval, withdrawn bool) (AdmissionPreview, error) {
	mode, err := a.resolveMode(approval)
	if err != nil {
		return AdmissionPreview{}, err
	}
	pending, err := a.pendingApproval(approval)
	if err != nil {
		return AdmissionPreview{}, err
	}
	if pending == nil {
		pending = withdrawalBarrier(withdrawn, mode)
	} else if !withdrawn && a.addsOnly(approval) {
		marked := *pending
		marked.Additive = true
		pending = &marked
	}
	return AdmissionPreview{Approval: approval, Mode: mode, Default: a.defaulted(approval), Pending: pending}, nil
}

// Admit is the shared new-run authority boundary. A concurrent approval change
// applies to subsequent captures.
func (s *Store) Admit(project string, input Admission) (egress.Snapshot, error) {
	id, mode, operator, err := s.authorized(project, input)
	if err != nil {
		return egress.Snapshot{}, err
	}
	return s.capture(project, id, mode, input.Requests, operator, input.Bundles, input.ExportDestinations)
}

// authorized assembles Admit's input. Read one approval for both posture and envelope checks:
// rereading between them could combine two different operator decisions.
func (s *Store) authorized(project string, input Admission) (string, egress.Mode, []egress.Input, error) {
	policy, err := s.admissionPolicy(project, input)
	if err != nil {
		return "", "", nil, err
	}
	if policy.drift != nil {
		return "", "", nil, policy.drift
	}
	mode, err := input.resolveMode(policy.approval)
	if err != nil {
		return "", "", nil, err
	}
	// The withdrawal barrier is enforced HERE too, not only in the preview: a
	// caller that admits without previewing must not be the one path that walks
	// through a withdrawal back into the built-in default.
	if barrier := withdrawalBarrier(policy.withdrawn, mode); barrier != nil {
		return "", "", nil, barrier
	}
	if err := s.checkBundles(input.Bundles); err != nil {
		return "", "", nil, err
	}
	if err := s.checkRequests(policy.approval, input.Requests, input.Bundles); err != nil {
		return "", "", nil, err
	}
	operator := append([]egress.Input{}, input.Operator...)
	if mode == egress.Filtered {
		operator = append(operator, input.Automatic...)
	}
	return policy.id, mode, operator, nil
}

// HostOffline reports a COOP_EGRESS=offline that decides this run: only a flag can outrank it.
func (a Admission) HostOffline() bool {
	return a.InvocationMode == nil && a.HostPreference != nil && *a.HostPreference == egress.None
}

func (a Admission) resolveMode(approval *Approval) (egress.Mode, error) {
	for _, field := range []struct {
		name  string
		value *egress.Mode
	}{{"invocation", a.InvocationMode}, {"host preference", a.HostPreference}, {"project request", a.ProjectMode}} {
		if field.value != nil {
			if _, err := egress.ParseMode(string(*field.value)); err != nil {
				return "", fmt.Errorf("network %s: %w", field.name, err)
			}
		}
	}
	var remembered *egress.Mode
	if approval != nil {
		if _, err := egress.ParseMode(string(approval.Posture)); err != nil {
			return "", err
		}
		remembered = &approval.Posture
	}
	// Nothing chose: the built-in default is filtered, so a box reaches its providers and what a
	// human approved, inside a project or not. Rules need filtered, which the default already is.
	// Rules never change a mode somebody chose. Under another mode the project's rules are either
	// set aside (a one-off --egress) or a request still waiting for a human (pendingApproval), and
	// the launcher refuses its own rule flags by name; Compile refuses rules outside filtered too.
	mode := egress.Filtered
	// COOP_EGRESS=offline is a promise that nothing leaves the box, so no saved approval can widen it.
	// A remembered approval still outranks the other COOP_EGRESS values, and only a flag typed for this
	// run outranks offline.
	if a.HostOffline() {
		return egress.None, nil
	}
	for _, value := range []*egress.Mode{a.InvocationMode, remembered, a.HostPreference, a.ProjectMode} {
		if value != nil {
			mode = *value
			break
		}
	}
	return mode, nil
}

// defaulted reports that resolveMode's built-in default decided: no input chose a mode, and no
// rule asked for filtered either.
func (a Admission) defaulted(approval *Approval) bool {
	return a.InvocationMode == nil && approval == nil && a.HostPreference == nil && a.ProjectMode == nil && !a.hasRules()
}

func (a Admission) hasRules() bool {
	if len(a.Requests) != 0 {
		return true
	}
	for _, input := range a.Operator {
		if len(input.Rules) != 0 {
			return true
		}
	}
	return false
}
