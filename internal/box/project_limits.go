package box

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/AndrewDryga/coop/internal/boxlimit"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

// A project asks for ceilings. On a smaller machine, use the capacity
// it actually has. Explicit operator settings and controller grants are
// separate. Do this before sizing gate scratch or shared memory.
func fitProjectLimits(cfg *config.Config, b project.Box, spec RunSpec, capacity func(context.Context) runtime.Machine) *config.Config {
	cpus := b.CPUs != "" && !cfg.Explicit("COOP_CPUS")
	memory := b.Memory != "" && !cfg.Explicit("COOP_MEMORY")
	if !cpus && !memory {
		return cfg
	}
	ctx := spec.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	m := capacity(ctx)
	next := *cfg
	if n, err := strconv.ParseFloat(cfg.CPUs, 64); cpus && err == nil && m.CPUs > 0 && n > float64(m.CPUs) {
		next.CPUs = strconv.FormatFloat(float64(runtime.CPUBudgetMillis(m.CPUs))/1000, 'f', -1, 64)
		if !spec.Quiet && !spec.Batch {
			ui.Note("Using %s of %d CPUs to leave room for the host. The project requested %s.", next.CPUs, m.CPUs, cfg.CPUs)
		}
	}
	if n, ok := boxlimit.MemoryBytes(cfg.Memory); memory && ok && m.Memory > 0 && n > m.Memory {
		// A substitute for an impossible request should leave room for the
		// host. Use whole MiB so the limit survives guest page rounding.
		budget := runtime.MemoryBudget(m.Memory)
		if budget >= 1<<20 {
			budget = budget >> 20 << 20
		}
		next.Memory = strconv.FormatInt(budget, 10)
		if !spec.Quiet && !spec.Batch {
			ui.Note("Using %s of %s to leave memory for the host. The project requested %s.", ui.Bytes(uint64(budget)), ui.Bytes(uint64(m.Memory)), cfg.Memory)
		}
	}
	return &next
}

// Check the daemon's created container before starting it. Only compare limits
// Coop set. A runtime may supply defaults when an option was omitted.
func verifyDockerLimits(value runtime.DockerContainer, options []string) error {
	for i := 0; i < len(options); i++ {
		flag := options[i]
		switch flag {
		case "--init", "-i", "-t", "-it", "--read-only", "--no-healthcheck":
			continue
		}
		// Other options in runtime.validDockerCreateOptions take one
		// value, which can itself look like a flag.
		i++
		if i == len(options) {
			return errors.New("incomplete restricted workload option")
		}
		switch flag {
		case "--memory":
			if n, ok := boxlimit.MemoryBytes(options[i]); !ok || n != value.Memory {
				return errors.New("restricted workload memory limit differs from the plan")
			}
		case "--cpus":
			if n, ok := boxlimit.NanoCPUs(options[i]); !ok || n != value.NanoCpus {
				return errors.New("restricted workload --cpus differs from the plan")
			}
		case "--pids-limit":
			if n, err := strconv.ParseInt(options[i], 10, 64); err != nil || n <= 0 || n != value.PidsLimit {
				return errors.New("restricted workload --pids-limit differs from the plan")
			}
		case "--tmpfs":
			dest, constraints, ok := strings.Cut(options[i], ":")
			if dest == GateTmpPath && (!ok || constraints == "" || value.Tmpfs[dest] != constraints) {
				return errors.New("restricted workload gate scratch differs from the plan")
			}
		case "--shm-size":
			if value.ShmSize <= 0 || strconv.FormatInt(value.ShmSize, 10) != options[i] {
				return errors.New("restricted workload /dev/shm size differs from the plan")
			}
		}
	}
	return nil
}

// Controller jobs set limits on each service, independently of the box.
// Ordinary project services keep their own Compose settings.
func verifyControllerServiceLimits(ctx context.Context, value runtime.DockerContainer) error {
	cfg, _ := ctx.Value(controllerServicesKey{}).(*config.Config)
	if cfg == nil {
		return nil
	}
	// Compose can multiply a single-precision CPU count by 1e9 before
	// sending it to Docker. Accept only the exact or that converted value.
	n, ok := boxlimit.NanoCPUs(cfg.CPUs)
	if !ok || n <= 0 || value.NanoCpus != n && value.NanoCpus != int64(float32(float64(n)/1e9)*1e9) {
		return errors.New("controller service CPU limit differs from the plan")
	}
	if value.Memory <= 0 {
		return errors.New("controller service has no memory limit")
	}
	return verifyDockerLimits(value, []string{"--memory", cfg.Memory, "--pids-limit", cfg.Pids})
}
