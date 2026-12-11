package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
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
		return nil, errors.New("label inspection is unsupported by Apple container")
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

// ContainersUse reads the resource use of the running containers ids in one call, by full ID. A
// container the runtime does not report, or reports in a shape it cannot read, is left out. The
// runtime samples twice to report CPU, so the call takes about two seconds.
func (r Runtime) ContainersUse(ctx context.Context, ids []string) (map[string]ContainerUse, error) {
	if r.kind() == runtimeAppleContainer {
		return nil, errors.New("resource use is unsupported by Apple container")
	}
	use := map[string]ContainerUse{}
	if len(ids) == 0 {
		return use, nil
	}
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
