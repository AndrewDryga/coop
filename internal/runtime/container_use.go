package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ListedContainer is a running container as one listing shows it: its full ID, its name, the ports
// it publishes on the host, and the values of the labels the caller named.
type ListedContainer struct {
	ID     string
	Name   string
	Ports  []string // as the runtime writes each: 0.0.0.0:8080->80/tcp
	Labels map[string]string
}

// RunningContainersLabeled lists, in one call, every running container that carries any of keys,
// with the values of names. A label filter cannot ask for one key OR another, so the whole running
// list is read and filtered here.
func (r Runtime) RunningContainersLabeled(ctx context.Context, keys []string, names ...string) ([]ListedContainer, error) {
	if r.kind() == runtimeAppleContainer {
		rows, err := r.appleContainers(ctx, false)
		if err != nil {
			return nil, err
		}
		var matches []ListedContainer
		for _, row := range rows {
			for _, key := range keys {
				if row.Labels[key] != "" {
					matches = append(matches, ListedContainer{ID: row.ID, Name: row.ID, Labels: appleLabels(row, names)})
					break
				}
			}
		}
		return matches, nil
	}
	fields := []string{"{{json .ID}}", "{{json .Names}}", "{{json .Ports}}"}
	for _, name := range names {
		fields = append(fields, `{{json (.Label "`+name+`")}}`)
	}
	args := []string{"ps", "--no-trunc", "--format", "[" + strings.Join(fields, ",") + "]"}
	out, err := contextCommand(ctx, r.Name, args...).Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("run: %s %s: %w", r.Name, strings.Join(args, " "), commandOutputError(err, nil))
	}
	var containers []ListedContainer
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var values []string
		if err := json.Unmarshal([]byte(line), &values); err != nil || len(values) != len(names)+3 || values[0] == "" {
			return nil, fmt.Errorf("unreadable container listing from %s ps", r.Name)
		}
		labels := map[string]string{}
		for i, name := range names {
			if values[i+3] != "" {
				labels[name] = values[i+3]
			}
		}
		kept := false
		for _, key := range keys {
			kept = kept || labels[key] != ""
		}
		if !kept {
			continue
		}
		container := ListedContainer{ID: values[0], Name: values[1], Labels: labels}
		for _, port := range strings.Split(values[2], ", ") {
			if strings.Contains(port, "->") { // an exposed port that is not published has no host side
				container.Ports = append(container.Ports, strings.TrimSpace(port))
			}
		}
		containers = append(containers, container)
	}
	return containers, nil
}

// ContainerUse is a container's share of the host's CPU, in percent of one core as the runtime
// reports it, and the memory it uses.
type ContainerUse struct {
	CPUPercent  float64
	MemoryBytes int64
}

// ContainersUse reads the resource use of the running containers ids, by full ID. A container the
// runtime does not report, or reports in a shape it cannot read, is left out. docker stats waits
// for two of its daemon's one-second samples, so a Docker that listens on a local socket is asked
// there instead (socketContainersUse), which takes a fifth of a second. docker stats still answers
// when the socket does not within socketUseTimeout, or knows none of ids: then it is not the daemon
// that listed them.
func (r Runtime) ContainersUse(ctx context.Context, ids []string) (map[string]ContainerUse, error) {
	if len(ids) == 0 {
		return map[string]ContainerUse{}, nil
	}
	if r.IsApple() {
		data, err := contextCommand(ctx, r.Name, "stats", "--no-stream", "--format", "json").Output()
		if err != nil {
			return nil, fmt.Errorf("read container use: %w", clientError(ctx, err))
		}
		var rows []struct {
			ID               string
			CPUUtilization   float64
			MemoryUsageBytes int64
		}
		if err := json.Unmarshal(data, &rows); err != nil {
			return nil, err
		}
		use := make(map[string]ContainerUse)
		for _, row := range rows {
			if slices.Contains(ids, row.ID) {
				use[row.ID] = ContainerUse{CPUPercent: 100 * row.CPUUtilization, MemoryBytes: row.MemoryUsageBytes}
			}
		}
		return use, nil
	}
	if endpoint, err := r.localDockerEndpoint(ctx); err == nil {
		// Its own deadline, so a socket that takes the connection and never answers leaves docker
		// stats the rest of ctx.
		socketCtx, cancel := context.WithTimeout(ctx, socketUseTimeout)
		use, err := socketContainersUse(socketCtx, endpoint, ids)
		cancel()
		if err == nil && len(use) > 0 {
			return use, nil
		}
	}
	return r.statsContainersUse(ctx, ids)
}

// localDockerEndpoint is the unix:// socket of the daemon the docker CLI talks to, found as a
// Docker binding finds it, or an error when the CLI talks to anything else.
func (r Runtime) localDockerEndpoint(ctx context.Context) (string, error) {
	if r.kind() != runtimeDocker {
		return "", errors.New("not a Docker runtime")
	}
	binary, err := exec.LookPath(r.Name)
	if err == nil {
		binary, err = filepath.Abs(binary)
	}
	if err != nil {
		return "", err
	}
	endpoint, err := discoverDockerEndpoint(ctx, binary, os.Environ())
	if err != nil {
		return "", err
	}
	if !validDockerEndpoint(endpoint) {
		return "", errors.New("the Docker endpoint is not a local socket")
	}
	return endpoint, nil
}

// useWindow is how far apart socketContainersUse samples a container's CPU time.
const useWindow = 200 * time.Millisecond

// socketUseTimeout bounds a whole socketContainersUse: both samples and the window between them.
// A variable so a test need not wait it out.
var socketUseTimeout = 2 * time.Second

// sampleReaders bounds how many stats requests sampleContainers has open at once: each is a
// connection to the daemon, and a host can run hundreds of containers.
const sampleReaders = 8

// socketContainersUse reads each container's stats from the daemon at endpoint twice, useWindow
// apart, and works the figures out as docker stats does. It fails only when the daemon does not
// answer; a container it does not report is left out.
func socketContainersUse(ctx context.Context, endpoint string, ids []string) (map[string]ContainerUse, error) {
	before, err := sampleContainers(ctx, endpoint, ids)
	if err != nil {
		return nil, err
	}
	select {
	case <-time.After(useWindow):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	after, err := sampleContainers(ctx, endpoint, ids)
	if err != nil {
		return nil, err
	}
	use := map[string]ContainerUse{}
	for id, now := range after {
		if then, ok := before[id]; ok {
			use[id] = ContainerUse{CPUPercent: cpuPercent(then, now), MemoryBytes: now.memoryUsed()}
		}
	}
	return use, nil
}

// containerSample is the part of the Docker API's stats of one container that docker stats reads.
type containerSample struct {
	CPU struct {
		Usage struct {
			Total  uint64   `json:"total_usage"`
			PerCPU []uint64 `json:"percpu_usage"`
		} `json:"cpu_usage"`
		System uint64 `json:"system_cpu_usage"`
		Online uint32 `json:"online_cpus"`
	} `json:"cpu_stats"`
	Memory struct {
		Usage uint64            `json:"usage"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
}

// sampleContainers reads the stats of every container in ids, sampleReaders at a time, each as the
// daemon has it now (one-shot), not after its next sample. A container answered with anything but
// its stats is left out; a request the daemon did not answer fails the whole sample.
func sampleContainers(ctx context.Context, endpoint string, ids []string) (map[string]containerSample, error) {
	samples := make([]*containerSample, len(ids))
	errs := make([]error, len(ids))
	slots := make(chan struct{}, sampleReaders)
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			response, err := socketRequest(ctx, endpoint, http.MethodGet, "/containers/"+url.PathEscape(id)+"/stats?stream=false&one-shot=true")
			if err != nil {
				errs[i] = err
				return
			}
			defer response.Body.Close()
			var sample containerSample
			if response.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&sample) == nil {
				samples[i] = &sample
			}
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	out := map[string]containerSample{}
	for i, sample := range samples {
		if sample != nil {
			out[ids[i]] = *sample
		}
	}
	return out, nil
}

// cpuPercent is docker stats' CPU figure between two samples: the container's share of all the
// host's CPU time over the window, times the host's CPUs, so one busy core reads 100. Rounded to
// hundredths, as docker stats prints it.
func cpuPercent(before, after containerSample) float64 {
	cpus := float64(after.CPU.Online)
	if cpus == 0 {
		cpus = float64(len(after.CPU.Usage.PerCPU))
	}
	used := float64(after.CPU.Usage.Total) - float64(before.CPU.Usage.Total)
	system := float64(after.CPU.System) - float64(before.CPU.System)
	if used <= 0 || system <= 0 {
		return 0
	}
	return math.Round(used/system*cpus*100*100) / 100
}

// memoryUsed is docker stats' memory figure: the usage less the inactive file cache, which cgroup
// v1 calls total_inactive_file and v2 inactive_file.
func (s containerSample) memoryUsed() int64 {
	usage := s.Memory.Usage
	if cache, v1 := s.Memory.Stats["total_inactive_file"]; v1 && cache < usage {
		return int64(usage - cache)
	}
	if cache := s.Memory.Stats["inactive_file"]; cache < usage {
		return int64(usage - cache)
	}
	return int64(usage)
}

// statsContainersUse is ContainersUse through docker stats, in one call.
func (r Runtime) statsContainersUse(ctx context.Context, ids []string) (map[string]ContainerUse, error) {
	use := map[string]ContainerUse{}
	args := append([]string{"stats", "--no-stream", "--no-trunc", "--format", "[{{json .ID}},{{json .CPUPerc}},{{json .MemUsage}}]"}, ids...)
	out, err := contextCommand(ctx, r.Name, args...).Output()
	if err != nil && len(out) == 0 { // a container gone since the listing fails the call but not the rest
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("run: %s stats: %w", r.Name, commandOutputError(err, nil))
	}
	for _, line := range strings.Split(string(out), "\n") {
		var values []string
		if json.Unmarshal([]byte(line), &values) != nil || len(values) != 3 {
			continue
		}
		cpu, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(values[1]), "%"), 64)
		if err != nil {
			continue
		}
		used, _, _ := strings.Cut(values[2], "/")
		memory, ok := parseByteSize(used)
		if !ok {
			continue
		}
		use[values[0]] = ContainerUse{CPUPercent: cpu, MemoryBytes: memory}
	}
	return use, nil
}

// parseByteSize reads a size as docker stats writes one: "71.2MiB", "512kB", "0B".
func parseByteSize(text string) (int64, bool) {
	text = strings.TrimSpace(text)
	units := []struct {
		suffix string
		scale  float64
	}{
		{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40},
		{"kB", 1e3}, {"KB", 1e3}, {"MB", 1e6}, {"GB", 1e9}, {"TB", 1e12}, {"B", 1},
	}
	for _, unit := range units {
		if number, ok := strings.CutSuffix(text, unit.suffix); ok {
			value, err := strconv.ParseFloat(strings.TrimSpace(number), 64)
			if err != nil || value < 0 {
				return 0, false
			}
			return int64(value * unit.scale), true
		}
	}
	return 0, false
}
