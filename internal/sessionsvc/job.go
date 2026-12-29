package sessionsvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/session"
	"github.com/AndrewDryga/coop/internal/workerproto"
)

func (s *Service) sessionExecution(ctx context.Context, bound session.Session) (executionConfig, error) {
	if pending, err := s.store.HasPendingWorkspaceRestore(ctx, bound.ID, ""); err != nil || pending {
		return executionConfig{}, errors.Join(err, errors.New("workspace restore must finish before execution"))
	}
	job, err := sessionJobSpec(bound)
	if err != nil {
		return executionConfig{}, err
	}
	if job.WorkspaceInput != nil && bound.WorkspaceTask == nil {
		return executionConfig{}, errors.New("initialize the submitted workspace before execution")
	}
	policy, err := s.resolveJobExecution(ctx, job)
	if err != nil {
		return executionConfig{}, err
	}
	if job.JobRef != bound.JobRef || policy.Repository != bound.Repository ||
		job.Mode != bound.Mode || policy.RepositoryReadOnly != bound.RepositoryReadOnly ||
		policy.OmitEnv == bound.ProjectEnv || policy.OmitMCP == bound.ProjectMCP ||
		policy.MaxQueuedTurns != bound.MaxQueuedTurns || policy.MaxQueuedBytes != bound.MaxQueuedBytes ||
		policy.TurnTimeout != bound.TurnTimeout || policy.MaxPatchBytes != bound.MaxPatchBytes ||
		string(policy.Egress.Mode) != bound.NetworkMode {
		return executionConfig{}, errors.New("session no longer matches its frozen job authority")
	}
	var source *session.SourceBinding
	base := ""
	if job.Source != nil {
		source, base = &job.Source.Binding, job.Source.Binding.BaseCommit
	} else {
		base = emptyJobCommit
	}
	if !reflect.DeepEqual(source, bound.Source) || base != bound.BaseCommit || len(bound.Companions) != len(job.Companions) {
		return executionConfig{}, errors.New("session sources no longer match its frozen job authority")
	}
	for i, companion := range bound.Companions {
		expected := job.Companions[i]
		workspace, err := sessionCompanionWorkspace(s.store.Root(), bound.ID, expected.Name)
		if err != nil || companion.Name != expected.Name || companion.Repository != policy.Companions[i].Repository ||
			companion.Workspace != workspace || companion.BaseCommit != expected.Source.Binding.SelectedCommit {
			return executionConfig{}, errors.New("session companion no longer matches its frozen job authority")
		}
	}
	found := false
	for _, target := range policy.Targets {
		found = found || target.String() == bound.Target
	}
	if !found {
		return executionConfig{}, errors.New("session target is outside its frozen job authority")
	}
	return policy, nil
}

func sessionJobSpec(bound session.Session) (workerproto.JobSpec, error) {
	if bound.JobDigest == "" || len(bound.JobDocument) == 0 {
		return workerproto.JobSpec{}, errors.New("session has no durable job authority")
	}
	job, err := workerproto.DecodeJobSpec(bound.JobDocument)
	if err != nil {
		return workerproto.JobSpec{}, fmt.Errorf("decode session job authority: %w", err)
	}
	digest, err := job.Digest()
	if err != nil || digest != bound.JobDigest {
		return workerproto.JobSpec{}, errors.New("session job authority digest is invalid")
	}
	return job, nil
}

// sessionBoxNow is the present time in the zone the session's box runs in, where its agent states a
// usage limit's reset.
func sessionBoxNow(bound session.Session) time.Time {
	job, err := sessionJobSpec(bound)
	if err != nil {
		return time.Now() // no box starts for such a session
	}
	return time.Now().In(box.JobTimezone(job.Environment, job.Runtime))
}

// sessionHasProjectRuntime is a custody check, not admission: historical documents keep their
// cleanup path without being decoded through a newer execution contract.
func sessionHasProjectRuntime(bound session.Session) bool {
	return sessionHasJobField(bound, "runtime")
}

func sessionHasJobField(bound session.Session, field string) bool {
	var document map[string]json.RawMessage
	if json.Unmarshal(bound.JobDocument, &document) != nil {
		return false
	}
	value := document[field]
	return len(value) != 0 && string(value) != "null"
}

// controllerRuntimeChildEnvironment carries only validated, persisted job authority to the
// host child. Its source repository is worker-private; the writable workspace is never a
// source of new runtime authority, and the COOP_ variable never enters the agent box.
func controllerRuntimeChildEnvironment(bound session.Session) ([]string, error) {
	job, err := sessionJobSpec(bound)
	if err != nil {
		return nil, err
	}
	encoded, err := box.EncodeControllerRuntime(bound.JobDigest, bound.Repository, job.Runtime)
	if err != nil {
		return nil, err
	}
	if encoded == "" {
		return nil, nil
	}
	return []string{box.ControllerRuntimeEnv + "=" + encoded}, nil
}

// resolveJobExecution converts authenticated controller authority to the service's execution snapshot.
// Source paths are derived from the private state root, never taken from the job document.
func (s *Service) resolveJobExecution(ctx context.Context, job workerproto.JobSpec) (executionConfig, error) {
	if err := job.Validate(); err != nil {
		return executionConfig{}, err
	}
	if err := validateJobEnvironmentOwnership(job, s.sourceCfg.HomeInBox); err != nil {
		return executionConfig{}, err
	}
	if s.rt.Name != "" {
		if _, err := AdmitJobResources(s.sourceCfg, s.rt, job.Resources); err != nil {
			return executionConfig{}, err
		}
	}
	policy := executionConfig{
		ControllerModels: job.ModelCredentials == "controller",
		OmitEnv:          true, OmitMCP: true,
		RepositoryReadOnly: job.RepositoryReadOnly,
		Egress:             executionNetwork{Mode: egress.Mode(job.Egress.Mode), ExportDestinations: job.Egress.ExportDestinations},
		Environment:        job.Environment, Check: job.Check, Resources: job.Resources, Runtime: job.Runtime,
		MaxTurns: job.Limits.MaxTurns, MaxQueuedTurns: job.Limits.MaxQueuedTurns,
		MaxQueuedBytes: job.Limits.MaxQueuedBytes, TurnTimeout: time.Duration(job.Limits.TurnTimeoutMS) * time.Millisecond,
		WarmIdleTimeout: time.Duration(job.Limits.WarmIdleTimeoutMS) * time.Millisecond,
		MaxPatchBytes:   job.Limits.MaxPatchBytes,
	}
	targets, err := jobTargets(job)
	if err != nil {
		return executionConfig{}, err
	}
	policy.Targets = targets
	if job.Preset != nil {
		policy.Preset, err = job.Preset.Recipe(job.Targets, job.RepositoryReadOnly)
		if err != nil {
			return executionConfig{}, err
		}
	}
	rules, err := jobEgressRules(job)
	if err != nil {
		return executionConfig{}, err
	}
	policy.Egress.Rules = rules
	if job.Source != nil {
		policy.Repository, err = stagedJobRepository(s.store.Root(), *job.Source)
	} else {
		policy.Repository, err = emptyJobRepository(ctx, s.store.Root())
	}
	if err != nil {
		return executionConfig{}, err
	}
	for _, companion := range job.Companions {
		repository, err := stagedJobRepository(s.store.Root(), companion.Source)
		if err != nil {
			return executionConfig{}, fmt.Errorf("job companion %s: %w", companion.Name, err)
		}
		policy.Companions = append(policy.Companions, executionCompanion{Name: companion.Name, Repository: repository})
	}
	return policy, nil
}

func validateJobEnvironmentOwnership(job workerproto.JobSpec, homeInBox string) error {
	for _, name := range agents.Names() {
		agent, ok := agents.Get(name)
		if !ok {
			continue
		}
		keys := append(agent.CredentialEnvKeys(), agent.ModelEnv(), agent.EffortEnv())
		for _, entry := range agent.BoxEnv(homeInBox) {
			key, _, _ := strings.Cut(entry, "=")
			keys = append(keys, key)
		}
		for _, key := range keys {
			if key == "" {
				continue
			}
			if _, present := job.Environment[key]; present {
				return fmt.Errorf("job environment cannot set provider-owned variable %s", key)
			}
			if _, present := job.Check.Environment[key]; present {
				return fmt.Errorf("job check environment cannot set provider-owned variable %s", key)
			}
			if job.Runtime != nil {
				if _, present := job.Runtime.Environment[key]; present {
					return fmt.Errorf("job runtime environment cannot set provider-owned variable %s", key)
				}
			}
		}
	}
	return nil
}

func jobTargets(job workerproto.JobSpec) ([]agents.Target, error) {
	targets := make([]agents.Target, 0, len(job.Targets))
	for _, target := range job.Targets {
		parsed, err := agents.ParseTarget(target)
		if err != nil || len(parsed.Accounts) > 1 || parsed.String() != target {
			return nil, fmt.Errorf("invalid job target %q", target)
		}
		targets = append(targets, parsed)
	}
	return targets, nil
}

func jobEgressRules(job workerproto.JobSpec) ([]egress.Rule, error) {
	rules := make([]egress.Rule, 0, len(job.Egress.Rules))
	for _, rule := range job.Egress.Rules {
		rules = append(rules, egress.Rule{
			To: egress.Destination{
				Domain: rule.To.Domain, IP: rule.To.IP, CIDR: rule.To.CIDR,
				Provider: rule.To.Provider, Features: rule.To.Features,
			},
			Protocol: rule.Protocol, Ports: rule.Ports, Types: rule.Types, Codes: rule.Codes,
		})
	}
	normalized, err := egress.NormalizeRules(rules)
	if err != nil {
		return nil, fmt.Errorf("job egress rules are invalid: %w", err) // names the rule and what is wrong with it
	}
	if len(rules) != 0 && !reflect.DeepEqual(normalized, rules) {
		return nil, noncanonicalJobEgressRule(rules)
	}
	for index, rule := range normalized {
		if rule.To.Provider == "" {
			if err := egress.SupportedRule(rule); err != nil {
				return nil, fmt.Errorf("unsupported job egress rule %d: %w", index+1, err)
			}
		}
	}
	if len(normalized) == 0 {
		return nil, nil
	}
	return normalized, nil
}

// noncanonicalJobEgressRule names the first rule that keeps a valid list out of canonical form and
// says what the canonical form wants of it: its own normalized spelling, a single copy, or its place
// in the byte order of the rules' compact JSON.
func noncanonicalJobEgressRule(rules []egress.Rule) error {
	keys := make([]string, len(rules))
	for index, rule := range rules {
		single, err := egress.NormalizeRules([]egress.Rule{rule})
		if err != nil || len(single) != 1 {
			return fmt.Errorf("job egress rule %d is not canonical", index+1)
		}
		if !reflect.DeepEqual(single[0], rule) {
			written, _ := json.Marshal(single[0])
			return fmt.Errorf("job egress rule %d is not canonical; write it as %s", index+1, written)
		}
		written, _ := json.Marshal(rule)
		keys[index] = string(written)
		for earlier := range index {
			if keys[earlier] == keys[index] {
				return fmt.Errorf("job egress rule %d repeats rule %d; list each rule once", index+1, earlier+1)
			}
		}
		if index > 0 && keys[index] < keys[index-1] {
			return fmt.Errorf("job egress rule %d is out of order: rules are sorted by the bytes of their compact JSON, so it goes before rule %d", index+1, index)
		}
	}
	return errors.New("job egress rules are not canonical")
}

// refuseJobProviderRules refuses a provider selector when a job is created. This release has no
// optional provider features, so such a rule grants nothing, or fails at launch as if the worker's
// network were broken. A project's own provider rule is refused in the same words
// (box.approvalRefusal). Only creation refuses it, so a session saved with one still runs.
func refuseJobProviderRules(job workerproto.JobSpec) error {
	for index, rule := range job.Egress.Rules {
		if rule.To.Provider != "" {
			return fmt.Errorf("job egress rule %d: this release has no optional provider features to approve — an agent's core endpoints are allowed automatically, so drop the provider rule", index+1)
		}
	}
	return nil
}

// The connector publishes this receipt only after fetching the frozen source.
func stagedJobRepository(stateRoot string, source workerproto.JobSource) (string, error) {
	key, err := source.StagingKey()
	if err != nil {
		return "", err
	}
	directory := filepath.Join(stateRoot, "job-sources", key)
	for _, path := range []string{directory, filepath.Join(directory, "repository")} {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("job source is not staged in private worker state")
		}
	}
	receipt := filepath.Join(directory, "source.json")
	info, err := os.Lstat(receipt)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > 256<<10 {
		return "", errors.New("job source receipt is missing or changed")
	}
	document, err := os.ReadFile(receipt)
	var recorded workerproto.JobSource
	if err != nil || len(document) > 256<<10 || json.Unmarshal(document, &recorded) != nil || !reflect.DeepEqual(recorded, source) {
		return "", errors.New("job source receipt does not match the requested source")
	}
	// The connector verified the copy's commit, tree and submodules when it published it, in
	// private worker state no box can reach; the receipt names that copy.
	return filepath.Join(directory, "repository"), nil
}

func jobRepositoryFreshness(job workerproto.JobSpec, createdAt time.Time) []session.RepositoryFreshnessReceipt {
	receipt := func(name string, source workerproto.JobSource, selected bool) session.RepositoryFreshnessReceipt {
		binding := source.Binding
		requested, resolved := binding.DefaultRef, binding.DefaultCommit
		if selected {
			requested, resolved = binding.SelectedCommit, binding.SelectedCommit
			if binding.SelectedRef != nil {
				requested = *binding.SelectedRef
			}
		}
		return session.RepositoryFreshnessReceipt{
			Version: 2, Name: name, RequestedRevision: requested, ResolvedRevision: resolved,
			FetchedAt: binding.ResolvedAt, RemoteIdentity: binding.RemoteIdentity,
			StaleBaseStatus: "not_applicable",
		}
	}
	primary := session.RepositoryFreshnessReceipt{
		Version: 2, Name: "primary", RequestedRevision: "HEAD", ResolvedRevision: emptyJobCommit,
		WorkspaceBaseRevision: emptyJobCommit, FetchedAt: createdAt, RemoteIdentity: "local",
		StaleBaseStatus: "not_applicable",
	}
	if job.Source != nil {
		primary = receipt("primary", *job.Source, false)
		primary.WorkspaceBaseRevision = job.Source.Binding.BaseCommit
	}
	result := []session.RepositoryFreshnessReceipt{primary}
	if job.Source != nil && job.Source.Binding.Kind != session.SourceDefault {
		result = append(result, receipt(sessionSourceLabel, *job.Source, true))
	}
	for _, companion := range job.Companions {
		result = append(result, receipt(companion.Name, companion.Source, true))
	}
	return result
}
