package cli

import (
	"context"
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

// statusContainerTimeout bounds the runtime calls; resource use alone takes about two seconds.
const statusContainerTimeout = 10 * time.Second

var statusContainerCache struct {
	sync.Mutex
	at     time.Time
	listed []runtime.ListedContainer
	use    map[string]runtime.ContainerUse
	err    error
}

// statusRuntimeMu serializes the runtime's detection: --all-projects reads projects side by side.
var statusRuntimeMu sync.Mutex

func (a *app) statusRuntime() (runtime.Runtime, error) {
	statusRuntimeMu.Lock()
	defer statusRuntimeMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), statusContainerTimeout)
	defer cancel()
	if err := a.ensureRuntimeContext(ctx); err != nil {
		return runtime.Runtime{}, err
	}
	return a.rt, nil
}

// statusContainersRead is one docker ps and one docker stats --no-stream, shared by every reader
// for statusContainerTTL. The stats are read only for coop's containers, and only when wanted.
func statusContainersRead(rt runtime.Runtime, wantUse bool) ([]runtime.ListedContainer, map[string]runtime.ContainerUse, error) {
	c := &statusContainerCache
	c.Lock()
	defer c.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), statusContainerTimeout)
	defer cancel()
	if time.Since(c.at) >= statusContainerTTL {
		c.at, c.use = time.Now(), nil
		c.listed, c.err = rt.RunningContainersLabeled(ctx, box.ContainerLabelKeys, box.ContainerLabelNames...)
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

// statusContainers fills each run's containers and the project's strays. It runs beside the rest
// of the read: resource use takes the runtime about two seconds. rt is a.statusRuntime()'s, found
// before, so this touches nothing of the app.
func statusContainers(rt runtime.Runtime, repo string, runs []statusRun) (map[string][]statusContainer, []statusStray, error) {
	listed, use, err := statusContainersRead(rt, len(runs) > 0)
	if err != nil {
		return nil, nil, err
	}
	workspaces := []string{repo}
	names, _ := forkspace.Names(repo)
	for _, name := range names {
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
	return out, stray, nil
}

func nonNil[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}
