package box

import (
	"context"
	"errors"
	"strconv"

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

// The native broker can bind a different Docker daemon after the
// project policy was applied. Reuse its inventory without a new probe.
func (s *RunSpec) bindNativeLimits(ctx context.Context, cfg *config.Config, b project.Box, gate *projectGate, machine runtime.Machine) *config.Config {
	capacity := func(context.Context) runtime.Machine { return machine }
	cfg = fitProjectLimits(cfg, b, *s, capacity)
	if s.gateTmpfs != "" {
		size := gateTmpfsBytes(cfg.Memory, machine.Memory)
		s.gateTmpfs = gateTmpfsOption(size)
		if gate != nil {
			gate.planScratch(ctx, size, capacity)
		}
	}
	return cfg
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
	return value.CheckLimits([]string{"--memory", cfg.Memory, "--pids-limit", cfg.Pids})
}
