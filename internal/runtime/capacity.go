package runtime

import (
	"context"
	"os/exec"
	goruntime "runtime"
	"strconv"
	"strings"
	"time"
)

// Machine describes total capacity reported by the selected runtime. It
// grants no reservation. Unknown dimensions stay zero.
type Machine struct {
	ID     string
	CPUs   int
	Memory int64
}

// CPUBudgetMillis leaves the same fraction as MemoryBudget, including
// on one-core machines where an integer CPU count could reserve nothing.
func CPUBudgetMillis(cpus int) int64 {
	return int64(cpus) * 750
}

// MemoryBudget leaves one quarter for the OS, image builds and the worker.
// It is a ceiling for admission, not a measurement of currently free memory.
func MemoryBudget(total int64) int64 {
	return total - total/4
}

// Capacity uses the same daemon selection as the launch. A failed probe
// must not replace a remote or unknown runtime's limits with host values.
func (r Runtime) Capacity(ctx context.Context) Machine {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if r.AppleReady() {
		id, _, err := r.AppleIdentity(ctx)
		if err != nil {
			return Machine{}
		}
		m := Machine{ID: id, CPUs: goruntime.NumCPU()}
		if output, err := exec.CommandContext(ctx, "/usr/sbin/sysctl", "-n", "hw.memsize").Output(); err == nil {
			if n, err := strconv.ParseInt(strings.TrimSpace(string(output)), 10, 64); err == nil {
				m.Memory = n
			}
		}
		return m
	}
	if !r.IsDocker() {
		return Machine{}
	}
	daemon, err := InspectDocker(ctx, r)
	if err != nil {
		return Machine{}
	}
	defer daemon.Close()
	return daemon.Capacity(ctx)
}

// Capacity reuses a qualified launch's existing inventory without querying
// a second daemon or consulting the ambient Docker context again.
func (d *Docker) Capacity(context.Context) Machine {
	info := d.Info()
	return Machine{ID: info.ID, CPUs: info.NCPU, Memory: info.MemTotal}
}
