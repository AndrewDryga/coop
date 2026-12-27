package networkstate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/networkview"
	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/randid"
)

const (
	// The kernel enforcer bounds its protected set the same way; this record
	// only stores what that launch already accepted.
	maxProtectedRanges = 256
	// ExecutionVersion is the run record format this coop writes and reads. It records only whether
	// each runtime resource is gone; whether one that is not exists is asked of the runtime by its
	// fixed name and labels.
	ExecutionVersion     = 2
	ExecutionPageSize    = 100
	ExecutionLockTimeout = 5 * time.Second
)

var (
	ErrExecutionConflict   = errors.New("network execution revision conflict; reread before retrying")
	ErrSnapshotStale       = errors.New("network snapshot is older than retained evidence; discard this observation")
	ErrEvidenceUnavailable = errors.New("network evidence is unavailable or expired")
)

// Supervisor is the coop process that runs an execution. Its pid means something only on the host
// and in the PID namespace it was read in, which Host names as the supervisor labels do (empty when
// that coop could not name its host).
type Supervisor struct {
	PID        int    `json:"pid"`
	StartToken string `json:"start_token"`
	Host       string `json:"host,omitempty"`
}

// Resource is one of a run's five runtime objects, named before it exists. State is "planned"
// until the run's supervisor or recovery sees it gone ("gone"); whether a planned one exists is
// asked of the runtime by its name and labels, which only coop sets. UnfinishedCreate is when a
// create of it went unanswered (RecordUnfinishedCreate): Docker may still finish that create, so
// for a while after it the resource's absence proves nothing.
type Resource struct {
	Role             string    `json:"role"`
	Kind             string    `json:"kind"`
	Name             string    `json:"name"`
	State            string    `json:"state"`
	UnfinishedCreate time.Time `json:"unfinished_create,omitzero"`
}

// Execution is OWNER-PRIVATE storage, never a public DTO. In particular Project,
// Supervisor and runtime identities must not pass through worker/session JSON.
type Execution struct {
	Version      int               `json:"version"`
	Revision     networkview.Count `json:"revision"`
	ID           string            `json:"id"`
	Epoch        string            `json:"epoch"`
	Project      string            `json:"project"`
	Scope        string            `json:"scope"`
	Supervisor   Supervisor        `json:"supervisor"`
	Runtime      string            `json:"runtime"`
	DaemonID     string            `json:"daemon_id"`
	Endpoint     string            `json:"endpoint"`
	GatewayImage string            `json:"gateway_image"`
	// LaunchAgent is the box's registered agent. A box can run other
	// processes too, so this is context, never proof of which made a request.
	LaunchAgent string `json:"launch_agent,omitempty"`
	ClientImage string `json:"client_image"`
	// ProjectImage is the image the WORKLOAD container ran, when a project's own
	// box Dockerfile was built on ClientImage and proven derived from it. Empty
	// means the workload ran the qualified client image itself. It is evidence,
	// never authority: ClientImage stays bound to the qualification either way.
	ProjectImage          string            `json:"project_image,omitempty"`
	QualificationID       string            `json:"qualification_id,omitempty"`
	QualificationContract string            `json:"qualification_contract"`
	Purpose               string            `json:"purpose"`
	WorkloadStarted       bool              `json:"workload_started,omitempty"`
	ReadySequence         networkview.Count `json:"ready_sequence,omitempty"`
	SessionID             string            `json:"session_id,omitempty"`
	AttemptID             string            `json:"attempt_id,omitempty"`
	BundleReferences      []string          `json:"bundle_references"`
	StartedAt             time.Time         `json:"started_at"`
	Resources             []Resource        `json:"resources"`
	// Protected is the host address inventory this run's kernel refused on top
	// of policy. Services are the addresses its launch bound to approved
	// `service:` rules, which name none; the kernel grants each bound one
	// before that refusal. Keeping both lets a later `why` say what the run
	// really enforced instead of re-deriving today's interfaces and containers.
	Protected             []netip.Prefix       `json:"protected,omitempty"`
	AppleLaunch           string               `json:"apple_launch,omitempty"`
	AppleProject          string               `json:"apple_project,omitempty"`
	Services              []ServiceAddress     `json:"services,omitempty"`
	Artifact              Artifact             `json:"artifact"`
	Snapshot              networkview.Snapshot `json:"snapshot"`
	ObserverAfterWorkload bool                 `json:"observer_after_workload"`
	Receipt               *networkview.Receipt `json:"receipt,omitempty"`
}

// ServiceAddress is the container address a launch bound to one approved
// `service:` rule: the binding the gateway renders as that rule's grant.
type ServiceAddress struct {
	Name    string     `json:"name"`
	RuleID  string     `json:"rule_id"`
	Address netip.Addr `json:"address"`
}

// PlannedExecutionID lets the worker bind a controller grant before it creates
// the gateway. Only this package generates execution identities.
type PlannedExecutionID struct{ value string }

func PlanExecutionID() PlannedExecutionID    { return PlannedExecutionID{randomExecutionID()} }
func (id PlannedExecutionID) String() string { return id.value }

type ExecutionSpec struct {
	PlannedID                                                             PlannedExecutionID `json:"-"`
	LaunchAgent                                                           string
	Host                                                                  string // the supervisor's host, as its labels name it
	Project, PolicyFingerprint, Runtime, DaemonID, Endpoint, GatewayImage string
	SessionID, AttemptID                                                  string
	JobDigest                                                             string
	QualificationID, ClientImage, ProjectImage                            string
	Protected                                                             []netip.Prefix
	AppleLaunch, AppleProject                                             string
	Services                                                              []ServiceAddress
}

// Evidence cannot create resources, grant authority, or replace live snapshots.
// Its root is opened without creating/regenerating an owner key. A run listing
// (ExecutionIndex) also rewrites the run index, best effort, signed with the
// existing owner key; without one it writes nothing. Inspection and
// exact-owned cleanup do not depend on the source project still existing.
// Besides a run's own artifacts it deletes only what retention lets go: finished
// runs' records and unused admitted policy snapshots.
type Evidence struct {
	files     *Store
	completed *CompletedRuns
}

// CompletedRuns belongs to one serial desktop recovery loop. Keep only summaries
// of settled records from the last pass. Every pass still lists and reads the
// private files, so replacement, corruption and deletion are visible immediately.
type CompletedRuns struct {
	runs map[string]completedRun
}

type completedRun struct {
	digest  [sha256.Size]byte
	summary ExecutionSummary
}

func (c *CompletedRuns) OpenEvidence(path string) (*Evidence, error) {
	e, err := OpenEvidence(path, nil)
	if err == nil {
		e.completed = c
	}
	return e, err
}

// Path is the store's folder, where the records a page names live.
func (e *Evidence) Path() string { return e.files.path }

// OpenEvidence opens the store to read run evidence. It creates no directory or key; the only
// file a read writes is the run index, best effort (ExecutionIndex).
func OpenEvidence(path string, exposed []string) (*Evidence, error) {
	files, err := openFiles(path, exposed, false)
	if err != nil {
		return nil, err
	}
	return &Evidence{files: files}, nil
}
func (e *Evidence) Close() error                           { return e.files.Close() }
func (e *Evidence) Execution(id string) (Execution, error) { return e.files.execution(id) }
func (s *Store) Execution(id string) (Execution, error)    { return s.execution(id) }

func randomExecutionID() string { return randid.Hex(16) }
func lowerHex(value string, size int) bool {
	if len(value) != size {
		return false
	}
	for _, char := range value {
		if char < '0' || char > '9' && char < 'a' || char > 'f' {
			return false
		}
	}
	return true
}

func (s *Store) CreateExecution(ctx context.Context, spec ExecutionSpec) (Execution, error) {
	return s.createExecution(ctx, spec, nil, false)
}

// CreateAppleExecution binds a host proxy to the inspected Apple VM image
// qualified by setup. It has no detached controller, guard or IPC volumes.
func (s *Store) CreateAppleExecution(ctx context.Context, spec ExecutionSpec, baseTag, inputs string) (Execution, error) {
	if spec.Runtime != "container" || spec.ClientImage == "" || s.ApprovedProjectBuild("apple-smoke-"+baseTag, inputs) != spec.ClientImage {
		return Execution{}, errors.New("the Apple Container client has not passed network setup")
	}
	spec.QualificationID = strings.TrimPrefix(spec.ClientImage, "sha256:")
	return s.createExecution(ctx, spec, nil, true)
}

func executionRoles(rt string) []string {
	if rt == "container" {
		return []string{"agent"}
	}
	return []string{"controller", "guard", "agent", "ipc", "observations"}
}

func executionEndpoint(rt, endpoint string) bool {
	if rt == "container" {
		return filepath.IsAbs(endpoint) && filepath.Clean(endpoint) == endpoint && endpoint != "/" && !strings.ContainsAny(endpoint, "\x00\r\n")
	}
	return rt == "docker" && localEndpoint(endpoint)
}

func (s *Store) createExecution(ctx context.Context, spec ExecutionSpec, smoke *QualificationSmoke, apple bool) (Execution, error) {
	if err := s.authorityAvailable(); err != nil {
		return Execution{}, err
	}
	var policy egress.Snapshot
	var err error
	if spec.JobDigest != "" {
		policy, err = s.LoadJobSnapshot(JobSnapshotRef{JobDigest: spec.JobDigest, SessionID: spec.SessionID}, spec.PolicyFingerprint)
	} else {
		policy, err = s.LoadSnapshot(spec.Project, spec.PolicyFingerprint)
	}
	if err != nil {
		return Execution{}, err
	}
	if policy.Mode != egress.Filtered {
		return Execution{}, errors.New("gateway execution requires a filtered capture")
	}
	if err := policy.RequireSupported(); err != nil {
		return Execution{}, err
	}
	if !apple {
		var candidate CandidateSpec
		if smoke == nil {
			qualification, err := s.Qualification(spec.QualificationID)
			if err != nil {
				return Execution{}, err
			}
			if err := qualification.RequireLaunch(policy); err != nil {
				return Execution{}, err
			}
			candidate = qualification.Candidate
		} else {
			candidate = smoke.candidate
		}
		if spec.DaemonID != candidate.Runtime.DaemonID || spec.Endpoint != candidate.Runtime.Endpoint ||
			spec.GatewayImage != candidate.GatewayImage || spec.ClientImage != candidate.ClientImage ||
			// The preflight qualifies the client image itself, so it may never run a
			// project's layers on top of one.
			smoke != nil && spec.ProjectImage != "" {
			return Execution{}, errors.New("network execution differs from its exact candidate image pair or runtime")
		}
	}
	project, err := canonicalPath(spec.Project)
	if err != nil {
		return Execution{}, err
	}
	if (!apple && spec.Runtime != "docker") || spec.DaemonID == "" || len(spec.DaemonID) > 128 || !executionEndpoint(spec.Runtime, spec.Endpoint) || !strings.HasPrefix(spec.GatewayImage, "sha256:") || !lowerHex(strings.TrimPrefix(spec.GatewayImage, "sha256:"), 64) {
		return Execution{}, errors.New("network execution requires exact daemon and helper image identity")
	}
	id := spec.PlannedID.value
	if id == "" {
		id = randomExecutionID()
	}
	epoch := randomExecutionID()
	owner := Supervisor{PID: os.Getpid(), StartToken: processidentity.StartToken(os.Getpid()), Host: spec.Host}
	if !processidentity.Stable(owner.StartToken) {
		return Execution{}, errors.New("network supervisor identity unavailable")
	}
	now := time.Now().UTC()
	record := Execution{Version: ExecutionVersion, Revision: 1, ID: id, Epoch: epoch, Project: project, Scope: policy.Scope,
		Supervisor: owner, Runtime: spec.Runtime, DaemonID: spec.DaemonID, Endpoint: spec.Endpoint, GatewayImage: spec.GatewayImage, SessionID: spec.SessionID,
		LaunchAgent: spec.LaunchAgent, AttemptID: spec.AttemptID, StartedAt: now, Protected: slices.Clone(spec.Protected), Services: slices.Clone(spec.Services), AppleLaunch: spec.AppleLaunch, AppleProject: spec.AppleProject,
		Purpose:               "workload",
		ClientImage:           spec.ClientImage,
		ProjectImage:          spec.ProjectImage,
		QualificationID:       spec.QualificationID,
		QualificationContract: QualificationContract,
		Artifact:              Artifact{Name: "artifacts-" + id, State: "planned"},
		Snapshot: networkview.Snapshot{Version: networkview.Version, RunID: id, Epoch: epoch, Mode: policy.Mode,
			PolicyFingerprint: policy.Fingerprint, Availability: "starting", AsOf: now, Scope: "not-observed", Projection: "owner-local"}}
	if smoke != nil {
		record.Purpose = "qualification"
	}
	if apple {
		record.Artifact.State = "gone"
		record.QualificationContract = "apple-v1"
	}
	for _, role := range executionRoles(record.Runtime) {
		kind := "container"
		if role == "ipc" || role == "observations" {
			kind = "volume"
		}
		record.Resources = append(record.Resources, Resource{Role: role, Kind: kind, Name: "coop-net-" + id + "-" + role, State: "planned"})
	}
	for _, dependency := range policy.Dependencies {
		record.BundleReferences = append(record.BundleReferences, dependencyReference(dependency))
	}
	if err := validExecution(record); err != nil {
		return Execution{}, err
	}
	err = s.lockExecution(ctx, id, func() error {
		data, err := json.Marshal(record)
		if err != nil {
			return err
		}
		return s.publish("execution-"+id+".json", data, false)
	})
	if err == nil {
		s.indexExecution(record)
	}
	// Preserve the intended identity on an ambiguous fsync failure. The caller
	// can reread this ID; it must not create another runtime resource blindly.
	return record, err
}

func (s *Store) execution(id string) (Execution, error) {
	data, err := s.executionBytes(id)
	if err != nil {
		return Execution{}, err
	}
	return decodeExecution(id, data)
}

func (s *Store) executionBytes(id string) ([]byte, error) {
	if !lowerHex(id, 32) {
		return nil, ErrEvidenceUnavailable
	}
	data, err := s.read("execution-" + id + ".json")
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrEvidenceUnavailable
	}
	return data, err
}

func decodeExecution(id string, data []byte) (Execution, error) {
	var record Execution
	if err := json.Unmarshal(data, &record); err != nil {
		return Execution{}, err
	}
	if record.Version != ExecutionVersion {
		return Execution{}, fmt.Errorf("network run record execution-%s.json is version %d; this co:op reads version %d", id, record.Version, ExecutionVersion)
	}
	if record.ID != id {
		return Execution{}, errors.New("invalid network execution identity")
	}
	if err := validExecution(record); err != nil {
		return Execution{}, err
	}
	return record, nil
}

func validExecution(record Execution) error {
	if record.Version != ExecutionVersion || !lowerHex(record.ID, 32) || !lowerHex(record.Epoch, 32) || record.Revision == 0 ||
		!lowerHex(record.Scope, 64) || !filepath.IsAbs(record.Project) || filepath.Clean(record.Project) != record.Project ||
		record.Supervisor.PID <= 1 || !processidentity.Stable(record.Supervisor.StartToken) || record.StartedAt.IsZero() ||
		!safeRecordToken(record.DaemonID, 128) || !executionEndpoint(record.Runtime, record.Endpoint) || !strings.HasPrefix(record.GatewayImage, "sha256:") || !lowerHex(strings.TrimPrefix(record.GatewayImage, "sha256:"), 64) ||
		record.Snapshot.Version != networkview.Version || record.Snapshot.RunID != record.ID || record.Snapshot.Epoch != record.Epoch || record.Snapshot.Mode != egress.Filtered ||
		!lowerHex(record.Snapshot.PolicyFingerprint, 64) || len(record.Resources) != len(executionRoles(record.Runtime)) || len(record.BundleReferences) > egress.MaxGrants ||
		record.LaunchAgent != "" && !safeRecordToken(record.LaunchAgent, 128) ||
		record.SessionID != "" && !safeRecordToken(record.SessionID, 128) || record.AttemptID != "" && !safeRecordToken(record.AttemptID, 128) {
		return errors.New("invalid network execution identity")
	}
	if !imageDigest(record.ClientImage) || !safeRecordToken(record.QualificationContract, 128) {
		return errors.New("network execution lacks exact launch binding")
	}
	if record.ProjectImage != "" && (!imageDigest(record.ProjectImage) || record.ProjectImage == record.ClientImage || record.ProjectImage == record.GatewayImage) {
		return errors.New("network execution lacks exact launch binding")
	}
	if len(record.Protected) > maxProtectedRanges {
		return errors.New("invalid network execution protection envelope")
	}
	for _, prefix := range record.Protected {
		if !prefix.IsValid() || prefix != prefix.Masked() || prefix.Addr().Is4In6() {
			return errors.New("invalid network execution protection envelope")
		}
	}
	// The shape the gateway's launch check accepts: one IPv4 address outside the
	// fixed permanent denials for each approved rule.
	if record.AppleLaunch != "" || record.AppleProject != "" {
		if record.Runtime != "container" || !lowerHex(record.AppleLaunch, 32) || !safeRecordToken(record.AppleProject, 255) || len(record.Services) == 0 {
			return errors.New("invalid Apple service launch")
		}
	}
	if len(record.Services) > egress.MaxGrants {
		return errors.New("invalid network execution service binding")
	}
	for i, binding := range record.Services {
		if !safeRecordToken(binding.Name, 63) || !lowerHex(binding.RuleID, 32) || !binding.Address.Is4() || egress.Protected(binding.Address, nil) ||
			slices.ContainsFunc(record.Services[:i], func(prior ServiceAddress) bool { return prior.RuleID == binding.RuleID }) {
			return errors.New("invalid network execution service binding")
		}
	}
	if record.ReadySequence > record.Snapshot.Sequence {
		return errors.New("invalid network execution startup evidence")
	}
	switch record.Purpose {
	case "workload":
		if !lowerHex(record.QualificationID, 64) {
			return errors.New("invalid qualified workload binding")
		}
	case "qualification":
		if record.QualificationID != "" {
			return errors.New("invalid host preflight binding")
		}
	default:
		return errors.New("unknown network execution purpose")
	}
	if err := validArtifact(record); err != nil {
		return err
	}
	if record.Runtime == "container" && (record.QualificationContract != "apple-v1" || "sha256:"+record.QualificationID != record.ClientImage || record.Artifact.State != "gone" || record.Purpose != "workload") {
		return errors.New("invalid Apple execution binding")
	}
	for i, role := range executionRoles(record.Runtime) {
		resource := record.Resources[i]
		kind := "container"
		if i >= 3 {
			kind = "volume"
		}
		if resource.Role != role || resource.Kind != kind || resource.Name != "coop-net-"+record.ID+"-"+role ||
			resource.State != "planned" && resource.State != "gone" {
			return errors.New("invalid network resource")
		}
	}
	if receipt := record.Receipt; receipt != nil {
		copy := *receipt
		if receipt.ID != record.ID || receipt.Snapshot.RunID != record.ID || receipt.Snapshot.Epoch != record.Epoch ||
			receipt.Snapshot.PolicyFingerprint != record.Snapshot.PolicyFingerprint || receipt.Finality != "final" || receipt.EndedAt == nil ||
			copy.SealDigest() != nil || copy.Digest != receipt.Digest {
			return errors.New("invalid sealed network receipt")
		}
	}
	return nil
}

func localEndpoint(value string) bool {
	u, err := url.Parse(value)
	return len(value) <= 4096 && err == nil && u.Scheme == "unix" && u.Host == "" && u.User == nil && u.Opaque == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" &&
		filepath.IsAbs(u.Path) && filepath.Clean(u.Path) == u.Path && u.Path != "/" && !strings.ContainsAny(u.Path, "\x00\r\n")
}

func safeRecordToken(value string, limit int) bool {
	if value == "" || len(value) > limit {
		return false
	}
	for _, char := range value {
		if char < 33 || char > 126 {
			return false
		}
	}
	return true
}

// Locks are striped across 64 stable inodes, never unlinked by retention. This
// bounds lock files without an ever-growing inode set or split-lock GC race.
// Only bounded read/CAS/publish work holds a lock; runtime calls never do.
func (s *Store) lockExecution(ctx context.Context, id string, operation func() error) error {
	if !lowerHex(id, 32) {
		return ErrEvidenceUnavailable
	}
	return s.lockRecord(ctx, "execution", id, operation)
}

// Approval review uses a separate bounded stripe set, so a human prompt never
// holds an execution lock and publication cannot race another approval writer.
func (s *Store) lockRecord(ctx context.Context, kind, id string, operation func() error) error {
	if (kind != "execution" && kind != "approval") || (!lowerHex(id, 32) && !lowerHex(id, 64)) {
		return errors.New("invalid network record lock")
	}
	if ctx == nil {
		return errors.New("network record lock requires context")
	}
	ctx, cancel := context.WithTimeout(ctx, ExecutionLockTimeout)
	defer cancel()
	value, _ := hex.DecodeString(id[:2])
	return s.lockFile(ctx, fmt.Sprintf("%s-lock-%02x", kind, value[0]%64), operation)
}

// SetupLockTimeout bounds how long a launch waits for another process's host
// setup: a first client-image build takes minutes, and waiting for it is cheaper
// than building the same images beside it.
const SetupLockTimeout = 30 * time.Minute

// LockSetup serializes host qualification across processes. Two first launches
// that both find no current proof must not build and prove the same image pair
// at once: the second waits, then proves against images the first left behind.
func (s *Store) LockSetup(ctx context.Context, operation func() error) error {
	if ctx == nil {
		return errors.New("network setup lock requires context")
	}
	ctx, cancel := context.WithTimeout(ctx, SetupLockTimeout)
	defer cancel()
	return s.lockFile(ctx, "setup-lock", operation)
}

// lockFile holds an exclusive flock on one private file under the store root
// for the duration of operation, waiting until ctx expires. Nothing unlinks
// these files, so the flock on the inode the name answers is the exclusion.
func (s *Store) lockFile(ctx context.Context, name string, operation func() error) error {
	return s.lockFileMode(ctx, name, true, operation)
}

// errLockBusy is a lock tried once without waiting that another process holds.
var errLockBusy = errors.New("network lock is busy")

// lockFileMode is lockFile; without wait it tries the lock once and returns errLockBusy.
func (s *Store) lockFileMode(ctx context.Context, name string, wait bool, operation func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := s.root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	// Make simultaneous first creators race on exclusive publication. Reopen
	// only a confirmed existing inode; never retry a failed create as authority.
	flags := unix.O_RDWR | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	fd, err := unix.Openat(int(dir.Fd()), name, flags|unix.O_CREAT|unix.O_EXCL, 0o600)
	if errors.Is(err, unix.EEXIST) {
		fd, err = unix.Openat(int(dir.Fd()), name, flags, 0)
	}
	if err != nil {
		return fmt.Errorf("open network lock %s: %w", name, err)
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return fmt.Errorf("acquire network lock %s: %w", name, err)
		}
		if !wait {
			return errLockBusy
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	defer unix.Flock(fd, unix.LOCK_UN)
	if err := ctx.Err(); err != nil {
		return err
	}
	return operation()
}

func (s *Store) mutateExecution(ctx context.Context, id string, revision networkview.Count, operation func(*Execution) (bool, error)) (Execution, error) {
	var record Execution
	err := s.lockExecution(ctx, id, func() error {
		var err error
		record, err = s.execution(id)
		if err != nil {
			return err
		}
		if record.Revision != revision {
			return ErrExecutionConflict
		}
		changed, err := operation(&record)
		if err != nil {
			return err
		}
		return s.writeExecution(&record, changed)
	})
	return record, err
}

// The caller holds the execution stripe across every bounded filesystem step.
func (s *Store) writeExecution(record *Execution, changed bool) error {
	if !changed {
		return nil
	}
	if !networkview.Add(&record.Revision, 1) {
		return errors.New("network execution revision exhausted")
	}
	if err := validExecution(*record); err != nil {
		return err
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return s.publish("execution-"+record.ID+".json", data, true)
}

type ExecutionPage struct {
	Executions []ExecutionSummary
	Next       string
	Incomplete bool
	Unreadable int
	// UnreadableNames are the files the page counts as Unreadable, in the store's folder, so an
	// operator can find each one.
	UnreadableNames []string
}

type ExecutionSummary struct {
	ID, Epoch, Project, SessionID, AttemptID string
	// Scope is the policy scope the run enforced. A controller job's names its exact session
	// (jobScopeOf), so two sessions that share an id never share it.
	Scope string
	// PolicyFingerprint names the snapshot this run enforced; snapshot retention
	// keeps every snapshot a listed run names.
	PolicyFingerprint string
	// QualificationID names the setup record the run launched on; setup-record
	// retention keeps every one an unsealed run names.
	QualificationID string
	StartedAt       time.Time
	// EndedAt is when the receipt was sealed; zero until Final.
	EndedAt               time.Time
	Final, CleanupPending bool
}

// summarize is the listing's view of one record. Retention judges a run by the
// same summary, so the listing and the removal can never disagree about it.
func summarize(record Execution) ExecutionSummary {
	summary := ExecutionSummary{ID: record.ID, Epoch: record.Epoch, Project: record.Project, SessionID: record.SessionID, AttemptID: record.AttemptID,
		Scope: record.Scope, PolicyFingerprint: record.Snapshot.PolicyFingerprint, QualificationID: record.QualificationID,
		StartedAt: record.StartedAt, Final: record.Receipt != nil, CleanupPending: inspectedCleanup(record) != "complete"}
	if record.Receipt != nil {
		summary.EndedAt = *record.Receipt.EndedAt
	}
	return summary
}

// Owner inspection is deliberately explicit about incompleteness. A caller must
// not infer that no live execution exists from a page with unreadable records.
// It reads the whole directory: retention keeps it small, and a scan cut short
// would hide runs, cleanup-pending ones included.
func (e *Evidence) Executions(after string) (ExecutionPage, error) {
	return e.executions(after, ExecutionPageSize)
}

// ExecutionInventory validates all retained records with one directory scan.
// Recovery needs the complete census, including every unreadable record.
func (e *Evidence) ExecutionInventory() (ExecutionPage, error) {
	return e.executions("", 0)
}

// ExecutionIDs lists the ids of the retained run records, sorted, without reading any record: a
// watch polls it to see a run start.
func (e *Evidence) ExecutionIDs() ([]string, error) {
	ids, _, err := e.executionNames()
	return ids, err
}

// VisitExecutions reads retained records one at a time for local history.
// Return the number of unreadable records, including malformed file names.
func (e *Evidence) VisitExecutions(visit func(Execution)) (int, error) {
	ids, invalid, err := e.executionNames()
	if err != nil {
		return 0, err
	}
	unreadable := len(invalid)
	for _, id := range ids {
		record, err := e.Execution(id)
		if err == nil {
			visit(record)
		} else if !errors.Is(err, ErrEvidenceUnavailable) {
			// Retention can remove a record after the directory was read.
			unreadable++
		}
	}
	return unreadable, nil
}

// executionNames lists the run records' ids, sorted, and the names in the run records' pattern that
// name no run.
func (e *Evidence) executionNames() (ids, invalid []string, err error) {
	dir, err := e.files.root.Open(".")
	if err != nil {
		return nil, nil, err
	}
	defer dir.Close()
	for {
		names, err := dir.Readdirnames(100)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, nil, err
		}
		for _, name := range names {
			if !strings.HasPrefix(name, "execution-") || !strings.HasSuffix(name, ".json") {
				continue
			}
			if id := strings.TrimSuffix(strings.TrimPrefix(name, "execution-"), ".json"); lowerHex(id, 32) {
				ids = append(ids, id)
			} else {
				invalid = append(invalid, name)
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	slices.Sort(ids)
	return ids, invalid, nil
}

func (e *Evidence) executions(after string, limit int) (ExecutionPage, error) {
	if after != "" && !lowerHex(after, 32) {
		return ExecutionPage{}, errors.New("invalid network execution cursor")
	}
	all, invalid, err := e.executionNames()
	if err != nil {
		return ExecutionPage{}, err
	}
	var page ExecutionPage
	// Every page lists the whole folder, so only the first counts a name no run has.
	if after == "" && len(invalid) != 0 {
		page.Incomplete, page.Unreadable, page.UnreadableNames = true, len(invalid), invalid
	}
	var ids []string
	for _, id := range all {
		if id > after {
			ids = append(ids, id)
		}
	}
	if limit > 0 && len(ids) > limit {
		ids, page.Next = ids[:limit], ids[limit-1]
	}
	read := e.files.summaries(ids, e.completed)
	page.Executions = read.Executions
	page.Incomplete = page.Incomplete || read.Incomplete
	page.Unreadable += read.Unreadable
	page.UnreadableNames = append(page.UnreadableNames, read.UnreadableNames...)
	return page, nil
}

// summaries reads and validates the named records. Recovery reads every retained record, so the
// reads are bounded in number, retain no full snapshot, and keep the order given.
func (s *Store) summaries(ids []string, cache *CompletedRuns) ExecutionPage {
	results := make([]struct {
		completedRun
		err error
	}, len(ids))
	workers := min(4, len(ids))
	var reads sync.WaitGroup
	for worker := range workers {
		reads.Go(func() {
			for i := worker; i < len(ids); i += workers {
				id := ids[i]
				data, err := s.executionBytes(id)
				if err != nil {
					results[i].err = err
					continue
				}
				if cache != nil {
					results[i].digest = sha256.Sum256(data)
					if prev, ok := cache.runs[id]; ok && prev.digest == results[i].digest {
						results[i].summary = prev.summary
						continue
					}
				}
				record, err := decodeExecution(id, data)
				results[i].err = err
				if err == nil {
					results[i].summary = summarize(record)
				}
			}
		})
	}
	reads.Wait()
	const maxCompleted = 2048
	if cache != nil {
		cache.runs = make(map[string]completedRun, min(maxCompleted, len(ids)))
	}
	var page ExecutionPage
	for i, result := range results {
		if errors.Is(result.err, ErrEvidenceUnavailable) {
			// Only retention removes a record, and only a finished one. Gone
			// since the directory was read is gone, not unreadable.
			continue
		}
		if result.err != nil {
			page.Incomplete, page.Unreadable = true, page.Unreadable+1
			page.UnreadableNames = append(page.UnreadableNames, "execution-"+ids[i]+".json")
			continue
		}
		page.Executions = append(page.Executions, result.summary)
		if cache != nil && result.summary.Final && !result.summary.CleanupPending && len(cache.runs) < maxCompleted {
			cache.runs[ids[i]] = result.completedRun
		}
	}
	return page
}
