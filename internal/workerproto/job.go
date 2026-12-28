package workerproto

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/AndrewDryga/coop/internal/session"
)

// JobSpec is controller-owned execution authority, not an instruction embedded in task text.
// Version 2 of this document belongs to worker protocol v2. No source path, remote URL or
// credential is accepted here; the trusted host fetches verified source with a separate grant.
type JobSpec struct {
	WorkspaceInput     *BodyReference    `json:"workspace_input,omitempty"`
	ModelCredentials   string            `json:"model_credentials,omitempty"`
	Version            int               `json:"version"`
	JobRef             string            `json:"job_ref"`
	Source             *JobSource        `json:"source"`
	Companions         []JobCompanion    `json:"companions"`
	Targets            []string          `json:"targets"`
	Mode               string            `json:"mode"`
	RepositoryReadOnly bool              `json:"repository_read_only"`
	Egress             JobEgress         `json:"egress"`
	Limits             JobLimits         `json:"limits"`
	Environment        map[string]string `json:"environment"`
	Check              JobCheck          `json:"check"`
	Resources          JobResources      `json:"resources"`
	Runtime            *JobRuntime       `json:"runtime,omitempty"`
	Preset             *JobPreset        `json:"preset,omitempty"`
	// Secrets is controller authority for project secrets: each name's request lines, as box.secrets
	// spells them ("GET https://api.github.com/repos/o/r/**"). The values never travel in the job;
	// the create request carries them beside it, so the digest binds what they may be used for.
	Secrets map[string][]string `json:"secrets,omitempty"`
}

// JobRuntime is the narrow project setup a controller resolved at the frozen source. Empty
// paths select the shared toolchain or no services. Environment contains project defaults, below
// review overrides and controller-enforced values; repository policy cannot widen this grant.
type JobRuntime struct {
	ServiceMemoryBytes int64             `json:"service_memory_bytes,omitempty"`
	MaxServices        int               `json:"max_services,omitempty"`
	Version            int               `json:"version"`
	Dockerfile         string            `json:"dockerfile"`
	Compose            string            `json:"compose"`
	Environment        map[string]string `json:"environment"`
}

// The host-parent relay carries one runtime document. Bound encoded project defaults so every
// accepted job fits that relay even when JSON escaping expands its literal values.
const maxProjectEnvironmentBytes = 64 << 10

func (r JobRuntime) Validate() error {
	if r.ServiceMemoryBytes != 0 && (r.MaxServices < 1 || r.ServiceMemoryBytes < 6<<20 || r.ServiceMemoryBytes > 1<<40) {
		return errors.New("invalid project service memory limit")
	}
	if r.Version != 1 || r.MaxServices < 0 || r.MaxServices > 64 || r.MaxServices > 0 && r.Compose == "" || !validJobRuntimePath(r.Dockerfile) || !validJobRuntimePath(r.Compose) || !validJobEnvironment(r.Environment) {
		return errors.New("invalid job project runtime")
	}
	encoded, err := json.Marshal(r.Environment)
	if err != nil || len(encoded) > maxProjectEnvironmentBytes {
		return errors.New("project defaults exceed 64 KiB of encoded JSON")
	}
	return nil
}

func validJobRuntimePath(value string) bool {
	return value == "" || len(value) <= 1024 && validJobSubmodulePath(value)
}

type JobCheck struct {
	Argv        []string          `json:"argv"`
	Environment map[string]string `json:"environment"`
}

type JobResources struct {
	CPUMillis   int   `json:"cpu_millis"`
	MemoryBytes int64 `json:"memory_bytes"`
	PIDs        int   `json:"pids"`
}

type JobSource struct {
	RepositoryRef      string                `json:"repository_ref"`
	GitHubRepository   string                `json:"github_repository"`
	GitHubRepositoryID int64                 `json:"github_repository_id"`
	Binding            session.SourceBinding `json:"binding"`
	Submodules         []JobSubmodule        `json:"submodules"`
}

// IsDefault reports whether this job selected only the default branch.
func (s JobSource) IsDefault() bool {
	return s.Binding.Kind == session.SourceDefault
}

// RepositoryIdentity is the scope of a host-only GitHub credential. Exact
// commits and trees remain in the job; GitHub's token grants repository access.
type RepositoryIdentity struct {
	RepositoryRef      string `json:"repository_ref"`
	GitHubRepository   string `json:"github_repository"`
	GitHubRepositoryID int64  `json:"github_repository_id"`
}

func (r RepositoryIdentity) Validate() error {
	if reference(r.RepositoryRef, 256, "repository ref") != nil ||
		!validGitHubRepository(r.GitHubRepository) || r.GitHubRepositoryID <= 0 {
		return errors.New("invalid repository identity")
	}
	return nil
}

// FirstDownloadKey names the staged-source directory where a worker keeps a repository's first
// download, its whole history, which later stagings of the repository start from. A worker's
// cleanup keeps it.
func (r RepositoryIdentity) FirstDownloadKey() string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("coop-first-download\x00%s\x00%s\x00%d",
		r.RepositoryRef, r.GitHubRepository, r.GitHubRepositoryID)))
	return hex.EncodeToString(sum[:])
}

// ErrSourceGrantRefused is a controller's 403 to a job source grant: it refuses read access to the
// repository for good, so asking again for the same job cannot succeed.
var ErrSourceGrantRefused = errors.New("the controller refused read access to the job's repository")

func (s JobSource) RepositoryIdentity() RepositoryIdentity {
	return RepositoryIdentity{s.RepositoryRef, s.GitHubRepository, s.GitHubRepositoryID}
}

func (s JobSubmodule) RepositoryIdentity() RepositoryIdentity {
	return RepositoryIdentity{s.RepositoryRef, s.GitHubRepository, s.GitHubRepositoryID}
}

type JobSubmodule struct {
	Path               string         `json:"path"`
	RepositoryRef      string         `json:"repository_ref"`
	GitHubRepository   string         `json:"github_repository"`
	GitHubRepositoryID int64          `json:"github_repository_id"`
	Commit             string         `json:"commit"`
	Tree               string         `json:"tree"`
	Submodules         []JobSubmodule `json:"submodules"`
}

type JobCompanion struct {
	Name   string    `json:"name"`
	Source JobSource `json:"source"`
}

type JobEgress struct {
	Mode               string    `json:"mode"`
	Rules              []JobRule `json:"rules"`
	ExportDestinations bool      `json:"export_destinations"`
}

type JobRule struct {
	To       JobDestination `json:"to"`
	Protocol string         `json:"protocol,omitempty"`
	Ports    []int          `json:"ports,omitempty"`
	Types    []string       `json:"types,omitempty"`
	Codes    []int          `json:"codes,omitempty"`
}

type JobDestination struct {
	Domain   string   `json:"domain,omitempty"`
	IP       string   `json:"ip,omitempty"`
	CIDR     string   `json:"cidr,omitempty"`
	Provider string   `json:"provider,omitempty"`
	Features []string `json:"features,omitempty"`
}

type JobLimits struct {
	MaxTurns          int   `json:"max_turns"`
	MaxQueuedTurns    int   `json:"max_queued_turns"`
	MaxQueuedBytes    int   `json:"max_queued_bytes"`
	TurnTimeoutMS     int64 `json:"turn_timeout_ms"`
	WarmIdleTimeoutMS int64 `json:"warm_idle_timeout_ms"`
	MaxPatchBytes     int   `json:"max_patch_bytes"`
}

const (
	maxJobDocumentBytes = 256 << 10
)

var gitCommitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// DecodeJobSpec refuses unknown fields at every level before any job can be journaled.
func DecodeJobSpec(document []byte) (JobSpec, error) {
	if len(document) == 0 || len(document) > maxJobDocumentBytes {
		return JobSpec{}, errors.New("job specification is empty or oversized")
	}
	if err := rejectDuplicateJobKeys(document); err != nil {
		return JobSpec{}, err
	}
	if err := requireJobFields(document); err != nil {
		return JobSpec{}, err
	}
	var spec JobSpec
	if err := decodeStrict(document, &spec); err != nil {
		return JobSpec{}, fmt.Errorf("decode job specification: %w", err)
	}
	if err := spec.Validate(); err != nil {
		return JobSpec{}, err
	}
	canonical, err := spec.CanonicalDocument()
	if err != nil {
		return JobSpec{}, err
	}
	var supplied, normalized map[string]any
	if err := json.Unmarshal(document, &supplied); err != nil {
		return JobSpec{}, err
	}
	if err := json.Unmarshal(canonical, &normalized); err != nil || !reflect.DeepEqual(supplied, normalized) {
		return JobSpec{}, errors.New("job specification has fields that change when normalized")
	}
	return spec, nil
}

// A missing boolean or zero-valued limit must not inherit a worker default. Refuse absent
// authority before decoding into Go values, where omission and an explicit zero look identical.
func requireJobFields(document []byte) error {
	object := func(raw []byte, required []string, optional ...string) (map[string]json.RawMessage, error) {
		var value map[string]json.RawMessage
		if err := json.Unmarshal(raw, &value); err != nil || value == nil {
			return nil, errors.New("job specification contains a non-object")
		}
		for _, field := range required {
			member, ok := value[field]
			if !ok || bytes.Equal(bytes.TrimSpace(member), []byte("null")) {
				return nil, fmt.Errorf("job specification is missing %s", field)
			}
		}
		for field := range value {
			if !slices.Contains(required, field) && !slices.Contains(optional, field) {
				return nil, fmt.Errorf("job specification contains unknown field %s", field)
			}
		}
		return value, nil
	}
	root, err := object(document, []string{"version", "job_ref", "companions", "targets", "mode",
		"repository_read_only", "egress", "limits", "environment", "check", "resources"}, "source", "runtime", "preset", "model_credentials", "workspace_input")
	if err != nil {
		return err
	}
	if raw, ok := root["workspace_input"]; ok {
		if _, err := object(raw, []string{"sha256", "byte_size"}); err != nil {
			return fmt.Errorf("job workspace input: %w", err)
		}
	}
	if raw, ok := root["preset"]; ok {
		preset, err := object(raw, []string{"version", "name", "lead_prompt", "roles"})
		if err != nil {
			return fmt.Errorf("job preset: %w", err)
		}
		var roles []json.RawMessage
		if err := json.Unmarshal(preset["roles"], &roles); err != nil || roles == nil {
			return errors.New("job preset roles must be an array")
		}
		for _, role := range roles {
			if _, err := object(role, []string{"name", "mode", "when", "targets", "prompt"}); err != nil {
				return fmt.Errorf("job preset role: %w", err)
			}
		}
	}
	if raw, ok := root["runtime"]; ok {
		runtime, err := object(raw, []string{"version", "dockerfile", "compose", "environment"}, "max_services", "service_memory_bytes")
		if err != nil {
			return fmt.Errorf("job runtime: %w", err)
		}
		if value, present := runtime["service_memory_bytes"]; present {
			var limit int64
			if json.Unmarshal(value, &limit) != nil || limit <= 0 {
				return errors.New("invalid project service memory")
			}
		}
	}
	if _, ok := root["source"]; !ok {
		return errors.New("job specification is missing source")
	}
	var checkSubmodules func([]byte, int) error
	checkSubmodules = func(raw []byte, depth int) error {
		var modules []json.RawMessage
		if depth > 16 || json.Unmarshal(raw, &modules) != nil || modules == nil {
			return errors.New("invalid job submodule array or nesting")
		}
		for _, raw := range modules {
			module, err := object(raw, []string{"path", "repository_ref", "github_repository", "github_repository_id", "commit", "tree", "submodules"})
			if err != nil {
				return err
			}
			if err := checkSubmodules(module["submodules"], depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	checkSource := func(raw []byte) error {
		source, err := object(raw, []string{"repository_ref", "github_repository", "github_repository_id", "binding", "submodules"})
		if err != nil {
			return err
		}
		binding, err := object(source["binding"], []string{"version", "kind", "requested", "remote_identity", "default_ref", "default_commit", "selected_commit", "base_commit", "admitted_tree", "resolved_at"}, "selected_ref", "pull_request_number", "pull_request_expected_head")
		if err != nil {
			return err
		}
		// Exact commits have no advertised ref; the field is required but nullable.
		if _, ok := binding["selected_ref"]; !ok {
			return errors.New("job specification is missing selected_ref")
		}
		if _, err := object(binding["requested"], []string{"kind"}, "name", "number", "sha", "expected_head_commit"); err != nil {
			return err
		}
		return checkSubmodules(source["submodules"], 0)
	}
	if !bytes.Equal(bytes.TrimSpace(root["source"]), []byte("null")) {
		if err := checkSource(root["source"]); err != nil {
			return err
		}
	}
	var companions []json.RawMessage
	if err := json.Unmarshal(root["companions"], &companions); err != nil {
		return fmt.Errorf("decode job companions: %w", err)
	}
	for _, raw := range companions {
		companion, err := object(raw, []string{"name", "source"})
		if err != nil {
			return err
		}
		if err := checkSource(companion["source"]); err != nil {
			return err
		}
	}
	egress, err := object(root["egress"], []string{"mode", "rules", "export_destinations"})
	if err != nil {
		return err
	}
	var rules []json.RawMessage
	if err := json.Unmarshal(egress["rules"], &rules); err != nil {
		return fmt.Errorf("decode job egress rules: %w", err)
	}
	for _, raw := range rules {
		rule, err := object(raw, []string{"to"}, "protocol", "ports", "types", "codes")
		if err != nil {
			return err
		}
		if _, err := object(rule["to"], nil, "domain", "ip", "cidr", "provider", "features"); err != nil {
			return err
		}
	}
	_, err = object(root["limits"], []string{"max_turns", "max_queued_turns", "max_queued_bytes",
		"turn_timeout_ms", "warm_idle_timeout_ms", "max_patch_bytes"})
	if err != nil {
		return err
	}
	var environment map[string]string
	if err := json.Unmarshal(root["environment"], &environment); err != nil || environment == nil {
		return errors.New("job environment must be an object")
	}
	check, err := object(root["check"], []string{"argv", "environment"})
	if err != nil {
		return err
	}
	var argv []string
	if err := json.Unmarshal(check["argv"], &argv); err != nil || argv == nil {
		return errors.New("job check argv must be an array")
	}
	var checkEnvironment map[string]string
	if err := json.Unmarshal(check["environment"], &checkEnvironment); err != nil || checkEnvironment == nil {
		return errors.New("job check environment must be an object")
	}
	_, err = object(root["resources"], []string{"cpu_millis", "memory_bytes", "pids"})
	return err
}

func rejectDuplicateJobKeys(document []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(document))
	var walk func() error
	walk = func() error {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := make(map[string]bool)
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok || seen[name] {
					return errors.New("job specification has a duplicate or invalid key")
				}
				seen[name] = true
				if err := walk(); err != nil {
					return err
				}
			}
		case '[':
			for decoder.More() {
				if err := walk(); err != nil {
					return err
				}
			}
		default:
			return errors.New("job specification has invalid JSON nesting")
		}
		_, err = decoder.Token()
		return err
	}
	if err := walk(); err != nil {
		return fmt.Errorf("decode job specification: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("job specification has trailing data")
	}
	return nil
}

func (s JobSpec) Validate() error {
	if s.WorkspaceInput != nil && (s.WorkspaceInput.Validate() != nil || s.Source == nil || s.RepositoryReadOnly) {
		return errors.New("workspace input requires an exact writable source and a valid content reference")
	}
	if s.ModelCredentials != "" && s.ModelCredentials != "controller" {
		return errors.New("invalid model credential authority")
	}
	if s.Version != 2 || reference(s.JobRef, 256, "job ref") != nil {
		return errors.New("invalid job version or reference")
	}
	switch s.Mode {
	case "normal":
	case "readonly", "bare":
		// Named so a controller still sending them learns why; nothing runs them as normal.
		return fmt.Errorf("job mode %q was removed; send mode \"normal\", with repository_read_only true for a read-only repository", s.Mode)
	default:
		return errors.New("invalid job mode")
	}
	if s.Companions == nil || s.Egress.Rules == nil || len(s.Targets) == 0 || len(s.Targets) > 4 {
		return errors.New("job target ladder must contain 1..4 targets")
	}
	for _, target := range s.Targets {
		if len(target) == 0 || len(target) > 256 {
			return errors.New("invalid job target")
		}
	}
	if s.Preset != nil {
		if _, err := s.Preset.Recipe(s.Targets, s.RepositoryReadOnly); err != nil {
			return err
		}
	}
	if s.Source != nil {
		if err := s.Source.validate(); err != nil {
			return err
		}
	}
	if s.Runtime != nil && (s.Source == nil || s.RepositoryReadOnly || s.Runtime.Validate() != nil || s.Runtime.ServiceMemoryBytes > s.Resources.MemoryBytes) {
		return errors.New("job project runtime requires a writable source and valid setup")
	}
	if len(s.Companions) > 32 {
		return errors.New("job has too many companion repositories")
	}
	seen := make(map[string]bool, len(s.Companions))
	for _, companion := range s.Companions {
		if reference(companion.Name, 256, "companion name") != nil || seen[companion.Name] {
			return errors.New("invalid or duplicate job companion")
		}
		seen[companion.Name] = true
		if err := companion.Source.validate(); err != nil {
			return err
		}
	}
	if err := s.Egress.validate(); err != nil {
		return err
	}
	if err := validJobSecrets(s.Secrets, s.Egress.Mode); err != nil {
		return err
	}
	if !s.Limits.valid() || !s.Resources.Valid() ||
		!validJobEnvironment(s.Environment) || !validJobEnvironment(s.Check.Environment) ||
		!validJobCheck(s.Check) {
		return errors.New("invalid job limits, environment, check or resources")
	}
	return nil
}

func validJobEnvironment(values map[string]string) bool {
	if values == nil || len(values) > 64 {
		return false
	}
	for key, value := range values {
		if key == "" || len(key) > 128 || strings.HasPrefix(key, "COOP_") ||
			!(key[0] == '_' || key[0] >= 'A' && key[0] <= 'Z' || key[0] >= 'a' && key[0] <= 'z') ||
			len(value) > 8192 || !utf8.ValidString(value) || strings.ContainsAny(value, "\x00\r\n") ||
			strings.TrimSpace(value) != value {
			return false
		}
		for _, char := range key[1:] {
			if !(char == '_' || char >= 'A' && char <= 'Z' || char >= 'a' && char <= 'z' || char >= '0' && char <= '9') {
				return false
			}
		}
	}
	return true
}

func validJobCheck(check JobCheck) bool {
	if check.Argv == nil || len(check.Argv) > 64 || len(check.Argv) == 0 && len(check.Environment) != 0 {
		return false
	}
	for index, arg := range check.Argv {
		if index == 0 && arg == "" || len(arg) > 8192 || !utf8.ValidString(arg) || strings.IndexByte(arg, 0) >= 0 {
			return false
		}
	}
	return true
}

// MachineRequest reserves the box once and all allowed services. A job without a
// separate service cap still grants each container the full box allowance.
func (s JobSpec) MachineRequest(machine MachineCapacity) JobResources {
	request := s.Resources
	if s.Runtime == nil || s.Runtime.Compose == "" {
		return request
	}
	count := s.Runtime.MaxServices
	if count == 0 {
		// Previously frozen jobs without a portable count occupy the whole machine.
		request.CPUMillis = int(machine.CPUMillis)
		request.MemoryBytes = machine.MemoryBytes
		return request
	}
	service := s.Runtime.ServiceMemoryBytes
	if service == 0 {
		service = request.MemoryBytes
	}
	request.CPUMillis *= 1 + count
	request.MemoryBytes += int64(count) * service
	return request
}

func (r JobResources) Valid() bool {
	return r.CPUMillis >= 10 && r.CPUMillis <= 128_000 &&
		r.MemoryBytes >= 6<<20 && r.MemoryBytes <= 1<<40 &&
		r.PIDs > 0 && r.PIDs <= 65_536
}

func (s JobSource) validate() error {
	if s.RepositoryIdentity().Validate() != nil ||
		validateJobSubmodules(s.Submodules, 0) != nil ||
		s.Binding.RemoteIdentity != "origin" || !gitCommitPattern.MatchString(s.Binding.AdmittedTree) ||
		session.ValidateSourceBinding(s.Binding) != nil {
		return errors.New("invalid job source identity")
	}
	return nil
}

func validateJobSubmodules(modules []JobSubmodule, depth int) error {
	if modules == nil || len(modules) > 1024 || depth > 16 {
		return errors.New("invalid submodule manifest size or nesting")
	}
	seen := make(map[string]bool, len(modules))
	for _, module := range modules {
		if !validJobSubmodulePath(module.Path) || seen[module.Path] ||
			module.RepositoryIdentity().Validate() != nil ||
			!gitCommitPattern.MatchString(module.Commit) || !gitCommitPattern.MatchString(module.Tree) {
			return errors.New("invalid submodule identity or path")
		}
		seen[module.Path] = true
		if err := validateJobSubmodules(module.Submodules, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func validJobSubmodulePath(value string) bool {
	if value == "" || len(value) > 4096 || !utf8.ValidString(value) ||
		strings.ContainsAny(value, "\\") || strings.IndexFunc(value, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

func validGitHubRepository(value string) bool {
	parts := strings.Split(value, "/")
	if len(parts) != 2 {
		return false
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || len(part) > 100 {
			return false
		}
		for _, char := range part {
			if !((char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
				(char >= '0' && char <= '9') || char == '-' || char == '_' || char == '.') {
				return false
			}
		}
	}
	return true
}

// StagingKey names one private source slot by the complete descriptor.
func (s JobSource) StagingKey() (string, error) {
	if err := s.validate(); err != nil {
		return "", err
	}
	document, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(document)
	return hex.EncodeToString(sum[:]), nil
}

// validate names the rule and what is wrong with it: the controller wrote the rules, and a bare
// "invalid" left it guessing which one.
func (e JobEgress) validate() error {
	if !slices.Contains([]string{"open", "none", "filtered"}, e.Mode) {
		return errors.New("job egress mode must be open, none or filtered")
	}
	if len(e.Rules) > 128 {
		return errors.New("job egress rules exceed 128 entries")
	}
	if e.Mode != "filtered" && len(e.Rules) != 0 {
		return fmt.Errorf("job egress rules need mode filtered, not %s", e.Mode)
	}
	if e.Mode != "filtered" && e.ExportDestinations {
		return fmt.Errorf("job egress export_destinations needs mode filtered, not %s", e.Mode)
	}
	for index, rule := range e.Rules {
		selectors := 0
		for _, value := range []string{rule.To.Domain, rule.To.IP, rule.To.CIDR, rule.To.Provider} {
			if value != "" {
				selectors++
			}
		}
		if selectors != 1 {
			return fmt.Errorf("job egress rule %d: to must name exactly one domain, cidr or provider", index+1)
		}
		if len(rule.To.Features) > 128 || len(rule.Ports) > 128 || len(rule.Types) > 128 || len(rule.Codes) > 128 {
			return fmt.Errorf("job egress rule %d: features, ports, types and codes take at most 128 entries each", index+1)
		}
	}
	return nil
}

func (l JobLimits) valid() bool {
	return l.MaxTurns > 0 && l.MaxTurns <= 10_000 &&
		l.MaxQueuedTurns > 0 && l.MaxQueuedTurns <= 1_000 &&
		l.MaxQueuedBytes > 0 && l.MaxQueuedBytes <= 64<<20 &&
		l.TurnTimeoutMS > 0 && l.TurnTimeoutMS <= 86_400_000 &&
		l.WarmIdleTimeoutMS >= 0 && l.WarmIdleTimeoutMS <= 3_600_000 &&
		l.MaxPatchBytes > 0 && l.MaxPatchBytes <= 1<<20
}

// CanonicalDocument is the exact authority the session journal and database retain. It uses
// sorted-key Go JSON; Ryker must match Go's HTML and separator escaping when digesting it.
func (s JobSpec) CanonicalDocument() ([]byte, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	document, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	var value map[string]any
	if err := json.Unmarshal(document, &value); err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

// ControllerToolsDigest validates the private binding for one worker relay.
// The box and the session daemon must identify the same endpoint and token.
func ControllerToolsDigest(endpoint, token string) (string, error) {
	binding := &session.ControllerTools{Endpoint: endpoint, Token: token}
	if err := session.ValidateControllerTools(binding); err != nil {
		return "", err
	}
	return session.ControllerToolsDigest(binding), nil
}

// Digest identifies one complete immutable job, independent of its incoming JSON key order.
func (s JobSpec) Digest() (string, error) {
	canonical, err := s.CanonicalDocument()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// validJobSecrets checks a job's secrets by shape; the worker parses each request line before a
// session uses it. An offline job reaches nothing, so it may name none.
func validJobSecrets(secrets map[string][]string, mode string) error {
	if len(secrets) == 0 {
		return nil
	}
	if mode == "none" {
		return errors.New("job secrets need network access")
	}
	if len(secrets) > 16 {
		return errors.New("job names more than 16 secrets")
	}
	for name, lines := range secrets {
		if !validSecretName(name) {
			return fmt.Errorf("job secret %q must be a POSIX environment name of at most 64 characters outside COOP_", name)
		}
		if len(lines) == 0 || len(lines) > 64 {
			return fmt.Errorf("job secret %s needs 1..64 request lines", name)
		}
		for _, line := range lines {
			if line == "" || len(line) > 512 || strings.ContainsAny(line, "\x00\r\n") {
				return fmt.Errorf("job secret %s has an invalid request line", name)
			}
		}
	}
	return nil
}

func validSecretName(name string) bool {
	if name == "" || len(name) > 64 || name[0] >= '0' && name[0] <= '9' || strings.HasPrefix(name, "COOP_") {
		return false
	}
	return strings.Trim(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_") == ""
}
