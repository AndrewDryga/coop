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
	// A previous daemon may have reduced either ceiling. Refit each
	// dimension from the project request once its owner reports capacity.
	// Keep the previous limit for an unknown dimension.
	if cpus && m.CPUs > 0 {
		next.CPUs = b.CPUs
	}
	if memory && m.Memory > 0 {
		next.Memory = b.Memory
	}
	if n, err := strconv.ParseFloat(next.CPUs, 64); cpus && err == nil && m.CPUs > 0 && n > float64(m.CPUs) {
		next.CPUs = strconv.FormatFloat(float64(runtime.CPUBudgetMillis(m.CPUs))/1000, 'f', -1, 64)
	}
	if n, ok := boxlimit.MemoryBytes(next.Memory); memory && ok && m.Memory > 0 && n > m.Memory {
		// A substitute for an impossible request should leave room for the
		// host. Use whole MiB so the limit survives guest page rounding.
		budget := runtime.MemoryBudget(m.Memory)
		if budget >= 1<<20 {
			budget = budget >> 20 << 20
		}
		next.Memory = strconv.FormatInt(budget, 10)
	}
	return &next
}

// Report once, after binding. The first capacity estimate may have
// reduced a request the actual Docker daemon can run unchanged.
func noticeProjectLimits(cfg *config.Config, b project.Box, spec RunSpec) {
	if spec.Quiet || spec.Batch {
		return
	}
	if b.CPUs != "" && !cfg.Explicit("COOP_CPUS") && cfg.CPUs != b.CPUs {
		ui.Note("Using %s CPUs to leave room for the host. The project requested %s.", cfg.CPUs, b.CPUs)
	}
	if b.Memory != "" && !cfg.Explicit("COOP_MEMORY") && cfg.Memory != b.Memory {
		if n, ok := boxlimit.MemoryBytes(cfg.Memory); ok {
			ui.Note("Using %s to leave memory for the host. The project requested %s.", ui.Bytes(uint64(n)), b.Memory)
		}
	}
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
