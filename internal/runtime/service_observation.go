package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// ServicePortBinding is one host publication on a Compose-owned service container.
type ServicePortBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

// ServiceContainerObservation is the bounded, non-secret subset Coop needs to decide whether an
// already-created Compose service may be advertised to a new box. It deliberately omits the
// container environment, command, mounts and healthcheck logs.
type ServiceContainerObservation struct {
	ID          string
	StartedAt   string // Docker can restart a different run under the same container ID
	Status      string
	Completed   bool // it exited with status 0: how a one-shot step ends, and also how a service shut down cleanly ends
	Running     bool
	Paused      bool
	Healthcheck bool
	Health      string
	Ports       map[string][]ServicePortBinding
	Networks    map[string]bool
}

const serviceContainerFormat = `{"ID":{{json .Id}},"Labels":{{json .Config.Labels}},` +
	`"Status":{{json .State.Status}},"StartedAt":{{json .State.StartedAt}},"ExitCode":{{json .State.ExitCode}},"Running":{{json .State.Running}},"Paused":{{json .State.Paused}},` +
	`"Healthcheck":{{with index .Config "Healthcheck"}}{{with index . "Test"}}{{if eq (index . 0) "NONE"}}false{{else}}true{{end}}{{else}}false{{end}}{{else}}false{{end}},` +
	`"Health":{{with index .State "Health"}}{{json .Status}}{{else}}""{{end}},` +
	`"Ports":{{json .NetworkSettings.Ports}},"Networks":{{json .NetworkSettings.Networks}}}`

// serviceContainerRow is one container as serviceContainerFormat prints it.
type serviceContainerRow struct {
	ID          *string                          `json:"ID"`
	StartedAt   string                           `json:"StartedAt"`
	Labels      map[string]string                `json:"Labels"`
	Status      *string                          `json:"Status"`
	ExitCode    *int                             `json:"ExitCode"`
	Running     *bool                            `json:"Running"`
	Paused      *bool                            `json:"Paused"`
	Healthcheck *bool                            `json:"Healthcheck"`
	Health      *string                          `json:"Health"`
	Ports       *map[string][]ServicePortBinding `json:"Ports"`
	Networks    *map[string]json.RawMessage      `json:"Networks"`
}

const composeProjectLabel = "com.docker.compose.project"

// ServiceObserver is for one read-only pass. Docker lists and inspects a project's containers once,
// however many services the pass asks about, and Apple lists the whole installation even for one
// service. Take a new observation after any lifecycle change.
func (r Runtime) ServiceObserver(ctx context.Context) func(map[string]string) (ServiceContainerObservation, bool, error) {
	if !r.IsApple() {
		var project string
		var rows []serviceContainerRow
		var err error
		return func(labels map[string]string) (ServiceContainerObservation, bool, error) {
			wanted := labels[composeProjectLabel]
			if ctx == nil || wanted == "" || !validServiceLabels(labels) {
				return r.ObserveServiceContainer(ctx, labels)
			}
			if err := ctx.Err(); err != nil {
				return ServiceContainerObservation{}, false, err
			}
			if project != wanted {
				project = wanted
				rows, err = r.projectContainerRows(ctx, project)
			}
			if err != nil {
				// One container that left between the two calls fails the whole inspection, and says
				// nothing about the service asked for.
				return r.ObserveServiceContainer(ctx, labels)
			}
			var match *serviceContainerRow
			for i := range rows {
				if !carriesLabels(rows[i].Labels, labels) {
					continue
				}
				if match != nil {
					return ServiceContainerObservation{}, false, errServiceOwnership
				}
				match = &rows[i]
			}
			if match == nil {
				return ServiceContainerObservation{}, false, nil
			}
			observed, err := match.observation()
			return observed, err == nil, err
		}
	}
	rows, err := r.AppleResources(ctx, "container", true, nil)
	return func(labels map[string]string) (ServiceContainerObservation, bool, error) {
		if err != nil {
			return ServiceContainerObservation{}, false, err
		}
		if err := ctx.Err(); err != nil {
			return ServiceContainerObservation{}, false, err
		}
		return observeApple(rows, labels)
	}
}

var errServiceOwnership = errors.New("runtime service ownership is ambiguous or malformed")

func validServiceLabels(labels map[string]string) bool {
	for key, value := range labels {
		if !dockerToken(key, 128) || value == "" || len(value) > 4096 || strings.ContainsAny(value, "\x00\r\n") {
			return false
		}
	}
	return len(labels) > 0 && len(labels) <= 8
}

func carriesLabels(have, want map[string]string) bool {
	for key, value := range want {
		if have[key] != value {
			return false
		}
	}
	return true
}

// projectContainerRows is every container of a Compose project, stopped ones included, from one
// listing and one inspection of the same daemon.
func (r Runtime) projectContainerRows(ctx context.Context, project string) ([]serviceContainerRow, error) {
	output, verify, done, err := r.serviceReader(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	out, err := output(64<<10, "ps", "-q", "-a", "--no-trunc", "--filter", "label="+composeProjectLabel+"="+project)
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil, verify()
	}
	for _, id := range ids {
		if !dockerHexID(id) {
			return nil, errServiceOwnership
		}
	}
	out, err = output(min(len(ids)*256<<10, 4<<20), append([]string{"inspect", "--format", serviceContainerFormat}, ids...)...)
	if err != nil {
		return nil, err
	}
	rows := make([]serviceContainerRow, 0, len(ids))
	for line := range strings.Lines(strings.TrimSpace(string(out))) {
		var row serviceContainerRow
		if json.Unmarshal([]byte(line), &row) != nil || len(rows) == len(ids) || row.ID == nil || *row.ID != ids[len(rows)] ||
			row.Labels[composeProjectLabel] != project {
			return nil, errServiceInspection
		}
		rows = append(rows, row)
	}
	if len(rows) != len(ids) {
		return nil, errServiceInspection
	}
	return rows, verify()
}

// serviceReader is how a service observation asks Docker: output runs one bounded client call and
// verify says the same daemon still answers after the last of them. A runtime frozen by
// FreezeCompose asks that daemon through its socket, never the current Docker context.
func (r Runtime) serviceReader(ctx context.Context) (output func(limit int, args ...string) ([]byte, error), verify func() error, done func(), err error) {
	if r.composeEndpoint == "" {
		return func(limit int, args ...string) ([]byte, error) { return dockerOutput(ctx, r.Name, nil, limit, args...) },
			func() error { return nil }, func() {}, nil
	}
	docker, err := bindDocker(ctx, r, r.composeEndpoint, r.composeDaemon, false)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("bind the frozen Docker daemon: %w", err)
	}
	return func(limit int, args ...string) ([]byte, error) { return docker.output(ctx, limit, args...) },
		func() error { return docker.Verify(ctx) }, func() { _ = docker.Close() }, nil
}

// ObserveServiceContainer returns the one container carrying every exact ownership label. No
// match is a normal false result; duplicate, malformed or unavailable observations fail closed.
// Both runtime calls are time-bounded and retain at most the declared output cap. A runtime frozen by
// FreezeCompose fails unless the same daemon still answers once both calls are done.
func (r Runtime) ObserveServiceContainer(ctx context.Context, labels map[string]string) (ServiceContainerObservation, bool, error) {
	if r.IsApple() {
		return r.ServiceObserver(ctx)(labels)
	}
	if ctx == nil || !validServiceLabels(labels) {
		return ServiceContainerObservation{}, false, errors.New("invalid Compose service observation")
	}
	output, verify, done, err := r.serviceReader(ctx)
	if err != nil {
		return ServiceContainerObservation{}, false, err
	}
	defer done()
	args := []string{"ps", "-q", "-a", "--no-trunc"}
	for _, key := range slices.Sorted(maps.Keys(labels)) {
		args = append(args, "--filter", "label="+key+"="+labels[key])
	}
	out, err := output(64<<10, args...)
	if err != nil {
		return ServiceContainerObservation{}, false, errors.New("runtime service listing failed; availability is unknown")
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return ServiceContainerObservation{}, false, verify()
	}
	if len(ids) != 1 || !dockerHexID(ids[0]) {
		return ServiceContainerObservation{}, false, errServiceOwnership
	}
	out, err = output(256<<10, "inspect", "--format", serviceContainerFormat, ids[0])
	if err != nil {
		return ServiceContainerObservation{}, false, errors.New("runtime service inspection failed; availability is unknown")
	}
	var row serviceContainerRow
	if json.Unmarshal(out, &row) != nil || row.ID == nil || *row.ID != ids[0] {
		return ServiceContainerObservation{}, false, errServiceInspection
	}
	observed, err := row.observation()
	if err != nil {
		return ServiceContainerObservation{}, false, err
	}
	if !carriesLabels(row.Labels, labels) {
		return ServiceContainerObservation{}, false, errors.New("runtime service ownership changed during inspection")
	}
	if err := verify(); err != nil {
		return ServiceContainerObservation{}, false, err
	}
	return observed, true, nil
}

var errServiceInspection = errors.New("runtime service inspection was malformed")

// observation is the row as callers read it, once every field they decide on is there.
func (row serviceContainerRow) observation() (ServiceContainerObservation, error) {
	if row.ID == nil || row.Status == nil || row.Running == nil || row.Paused == nil || row.Healthcheck == nil ||
		row.Health == nil || row.Ports == nil || row.Networks == nil || row.Labels == nil ||
		len(row.Labels) > 256 || len(*row.Ports) > 256 || len(*row.Networks) > 256 {
		return ServiceContainerObservation{}, errServiceInspection
	}
	for _, bindings := range *row.Ports {
		if len(bindings) > 64 {
			return ServiceContainerObservation{}, errors.New("runtime service port inspection was malformed")
		}
	}
	networks := make(map[string]bool, len(*row.Networks))
	for name := range *row.Networks {
		if !dockerToken(name, 255) {
			return ServiceContainerObservation{}, errors.New("runtime service network inspection was malformed")
		}
		networks[name] = true
	}
	return ServiceContainerObservation{
		ID: *row.ID, StartedAt: row.StartedAt, Status: *row.Status, Running: *row.Running,
		Completed: *row.Status == "exited" && row.ExitCode != nil && *row.ExitCode == 0,
		Paused:    *row.Paused, Healthcheck: *row.Healthcheck, Health: *row.Health,
		Ports: *row.Ports, Networks: networks,
	}, nil
}

// StopObservedService stops only the launch that was observed. Keep the
// container, its networks and all volumes for the next start.
func (r Runtime) StopObservedService(ctx context.Context, labels map[string]string, id, startedAt string) error {
	if !dockerHexID(id) || r.composeDaemon == "" {
		return errors.New("missing service instance or runtime identity")
	}
	current, found, err := r.ObserveServiceContainer(ctx, labels)
	if err != nil || !found || !current.Running || current.ID != id || current.StartedAt != startedAt {
		return err
	}
	if r.AppleReady() {
		row, err := r.appleInstance(ctx, labels, id)
		if err != nil {
			return err
		}
		if _, err := contextCommand(ctx, r.Name, "stop", row.ID).Output(); err != nil {
			return fmt.Errorf("stop %s: %w", row.ID, clientError(ctx, err))
		}
		return nil
	}
	if r.composeEndpoint == "" || startedAt == "" {
		return errors.New("missing Docker service start identity")
	}
	_, err = r.serviceOutput(ctx, "stop", id)
	return err
}

// FailedService is one Compose service container that ended a start badly: it exited with a
// nonzero status or its healthcheck failed. Output is the end of what it printed, as the service
// wrote it: untrusted text the caller must make safe before showing it.
type FailedService struct {
	Service   string
	ExitCode  int
	Unhealthy bool
	Output    []byte
}

const failedServiceFormat = `{"Service":{{json (index .Config.Labels "com.docker.compose.service")}},` +
	`"Status":{{json .State.Status}},"ExitCode":{{json .State.ExitCode}},` +
	`"Health":{{with index .State "Health"}}{{json .Status}}{{else}}""{{end}}}`

// FailedServices lists the project's service containers that exited with a nonzero status or
// report unhealthy, each with the last tail lines it printed. A failed start reads them before its
// cleanup can remove them, so coop up can name the service from the Compose file and show why it
// stopped. unready names the services still starting or restarting, and those created but never
// started, whose dependencies did not get ready. Every call is bounded; a runtime frozen by
// FreezeCompose asks that daemon.
func (r Runtime) FailedServices(ctx context.Context, project string, tail int) (failed []FailedService, unready []string, err error) {
	if r.kind() == runtimeAppleContainer {
		return nil, nil, errors.New("compose service observation is unsupported by Apple container")
	}
	if ctx == nil || !dockerToken(project, 256) || tail < 1 || tail > 200 {
		return nil, nil, errors.New("invalid failed-service observation")
	}
	output := func(limit int, combined bool, args ...string) ([]byte, error) {
		return dockerCommandOutput(ctx, r.Name, nil, dockerControlTimeout, limit, combined, args...)
	}
	if r.composeEndpoint != "" {
		docker, err := bindDocker(ctx, r, r.composeEndpoint, r.composeDaemon, false)
		if err != nil {
			return nil, nil, fmt.Errorf("bind the frozen Docker daemon: %w", err)
		}
		defer docker.Close()
		output = func(limit int, combined bool, args ...string) ([]byte, error) {
			return dockerCommandOutput(ctx, docker.binary, docker.env, dockerControlTimeout, limit, combined,
				append([]string{"--config", docker.clientConfig, "--host", docker.endpoint}, args...)...)
		}
	}
	out, err := output(64<<10, false, "ps", "-q", "-a", "--no-trunc", "--filter", "label="+composeProjectLabel+"="+project)
	if err != nil {
		return nil, nil, errors.New("runtime service listing failed")
	}
	for i, id := range strings.Fields(string(out)) {
		if i == 32 || !dockerHexID(id) {
			break
		}
		data, err := output(16<<10, false, "inspect", "--format", failedServiceFormat, id)
		var state struct {
			Service, Status, Health string
			ExitCode                int
		}
		if err != nil || json.Unmarshal(data, &state) != nil || state.Service == "" {
			continue // removed since the listing, or not a Compose service: nothing to name
		}
		if state.Health == "starting" || state.Status == "restarting" || state.Status == "created" {
			unready = append(unready, state.Service)
			continue
		}
		exited := (state.Status == "exited" || state.Status == "dead") && state.ExitCode != 0
		if !exited && state.Health != "unhealthy" {
			continue
		}
		logs, _ := output(64<<10, true, "logs", "--tail", strconv.Itoa(tail), id)
		failed = append(failed, FailedService{Service: state.Service, ExitCode: state.ExitCode, Unhealthy: !exited, Output: logs})
	}
	sort.Slice(failed, func(i, j int) bool { return failed[i].Service < failed[j].Service })
	sort.Strings(unready)
	return failed, unready, nil
}
