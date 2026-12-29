package cli

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// statusContainer is one container coop started for a running box.
type statusContainer struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Role           string   `json:"role"` // box, service, files, task-tools, gateway, ssh
	PublishedPorts []string `json:"published_ports"`
	// Resource use, when the runtime reported it.
	CPUPercent  *float64 `json:"cpu_percent,omitempty"`
	MemoryBytes *int64   `json:"memory_bytes,omitempty"`
}

// statusStray is a container coop started whose box is gone, with the labels that say whose it was.
type statusStray struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	Role           string            `json:"role"`
	PublishedPorts []string          `json:"published_ports"`
	Labels         map[string]string `json:"labels"`
}

// statusContainerTTL is how long one runtime listing and its resource use serve every reader:
// --all-projects reads several projects at once, and a watch rereads often.
const statusContainerTTL = time.Second

// statusContainerTimeout bounds the runtime calls; docker stats alone takes about two seconds when
// Docker has no local socket to read resource use from.
const statusContainerTimeout = 10 * time.Second

var statusContainerCache struct {
	sync.Mutex
	at     time.Time
	engine string
	listed []runtime.ListedContainer
	use    map[string]runtime.ContainerUse
	err    error
}

// A watch can outlive a runtime restart. Share a probe (including a failed
// one) across projects for one refresh, without changing a running command.
type statusRuntimeProbe struct {
	at  time.Time
	rt  runtime.Runtime
	err error
}

var statusRuntimeMu sync.Mutex

func (a *app) statusRuntime() (runtime.Runtime, error) {
	if a.rtSet {
		return a.rt, nil
	}
	statusRuntimeMu.Lock()
	defer statusRuntimeMu.Unlock()
	if time.Since(a.statusProbe.at) >= 4*time.Second {
		ctx, cancel := context.WithTimeout(context.Background(), statusContainerTimeout)
		defer cancel()
		rt, err := runtime.DetectContext(ctx, a.cfg.RuntimeName)
		a.statusProbe = statusRuntimeProbe{at: time.Now(), rt: rt, err: err}
	}
	return a.statusProbe.rt, a.statusProbe.err
}

// statusContainersRead is one docker ps and one reading of resource use, shared by every reader for
// statusContainerTTL. The use is read only for coop's containers, and only when wanted.
func statusContainersRead(rt runtime.Runtime, wantUse bool) ([]runtime.ListedContainer, map[string]runtime.ContainerUse, error) {
	c := &statusContainerCache
	c.Lock()
	defer c.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), statusContainerTimeout)
	defer cancel()
	if c.engine != rt.Name || time.Since(c.at) >= statusContainerTTL {
		c.listed, c.err = rt.RunningContainersLabeled(ctx, box.ContainerLabelKeys, box.ContainerLabelNames...)
		c.at, c.engine, c.use = time.Now(), rt.Name, nil
	}
	// A reader with no run asks for no use. One with a run that comes next adds the use to the
	// same listing instead of listing again.
	if c.err == nil && wantUse && c.use == nil {
		ids := make([]string, len(c.listed))
		for i, listed := range c.listed {
			ids[i] = listed.ID
		}
		// Resource use is a reading, not the containers: without it they are still listed.
		c.use, _ = rt.ContainersUse(ctx, ids)
		if c.use == nil {
			c.use = map[string]runtime.ContainerUse{}
		}
	}
	return c.listed, c.use, c.err
}

// statusContainers sorts a statusContainersRead listing into each run's containers and the
// project's strays.
func statusContainers(repo string, runs []statusRun, listed []runtime.ListedContainer, use map[string]runtime.ContainerUse) (map[string][]statusContainer, []statusStray) {
	workspaces := []string{repo}
	folders, _ := forkspace.WorkspaceFolders(repo)
	for _, name := range folders {
		workspaces = append(workspaces, forkspace.Workspace(repo, name))
	}
	ids := make([]string, len(runs))
	for i, run := range runs {
		ids[i] = run.ID
	}
	byRun, strays := box.SortContainers(workspaces, ids, listed)
	out := map[string][]statusContainer{}
	for run, containers := range byRun {
		for _, c := range containers {
			entry := statusContainer{ID: c.ID, Name: c.Name, Role: c.Role, PublishedPorts: nonNil(c.Ports)}
			if u, ok := use[c.ID]; ok {
				cpu, memory := u.CPUPercent, u.MemoryBytes
				entry.CPUPercent, entry.MemoryBytes = &cpu, &memory
			}
			out[run] = append(out[run], entry)
		}
	}
	stray := []statusStray{}
	for _, c := range strays {
		stray = append(stray, statusStray{ID: c.ID, Name: c.Name, Role: c.Role, PublishedPorts: nonNil(c.Ports), Labels: c.Labels})
	}
	return out, stray
}

// publishesHostPort reports whether entry, one published port as the runtime lists it, publishes host:
// 127.0.0.1:8080->80/tcp, or a range for neighboring ports, 127.0.0.1:8080-8081->80-81/tcp.
func publishesHostPort(entry string, host int) bool {
	address, _, _ := strings.Cut(entry, "->")
	first, last, ranged := strings.Cut(address[strings.LastIndexByte(address, ':')+1:], "-")
	if !ranged {
		last = first
	}
	low, lowErr := strconv.Atoi(first)
	high, highErr := strconv.Atoi(last)
	return lowErr == nil && highErr == nil && low <= host && host <= high
}

func nonNil[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}
