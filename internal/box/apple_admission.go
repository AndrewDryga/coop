package box

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/AndrewDryga/coop/internal/applevm"
	"github.com/AndrewDryga/coop/internal/boxlimit"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/fsfilter"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// Apple boots a dedicated kernel. The owner, pinned hooks and admission
// disappear together when that VM stops, including on client cancellation.
type appleAdmission struct {
	policy *appleGuestPolicy
	filesystemAdmission
	appleBoundary
	execution                  *appleExecution
	reviewVolumes              func(context.Context) error
	checkFolders               func() error // after the guest opened the service mounts
	dir                        string
	options                    []string
	initID                     string
	releaseInit, releaseClient func() error
}

// Sign-ins, commit message drafts and review repairs have no project folder.
// They still need the guest guard to enforce a restricted network policy.
func (spec RunSpec) appleNetworkOnly() bool {
	return spec.Login || spec.FormatCorrection
}

func appleGuardPlan(spec RunSpec, restricted bool, mounts []Mount) (bool, []Mount) {
	switch {
	case spec.GradeSnapshot:
		return false, nil
	case spec.appleNetworkOnly():
		return restricted, nil
	}
	return true, mounts
}

func prepareAppleGuest(ctx context.Context, rt runtime.Runtime, cfg *config.Config, parent string, mounts []Mount, progress func(string), rules string, scope snapshotScope, grants []string, taskViews ...string) (*appleAdmission, error) {
	boot, err := applevm.EnsureForLaunch(ctx, rt, cfg.LocalDir, progress)
	if err != nil {
		return nil, fmt.Errorf("prepare Apple Container protection: %w", err)
	}
	var sources, targets []string
	for _, m := range mounts {
		if m.Kind == Bind {
			sources = append(sources, m.Source)
			targets = append(targets, m.Target)
		}
	}
	if len(sources) == 0 && !scope.service {
		return nil, errors.New("missing Apple Container workload root")
	}
	if err = nonoverlappingFilesystemRoots(sources); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(parent, "apple-admission-")
	if err != nil {
		return nil, err
	}
	a := &appleAdmission{dir: dir}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(dir)
		}
	}()
	progress("Preparing Apple Container filesystem protection")
	var policies []fsfilter.Policy
	for i, root := range sources {
		profile, err := filesystemVolumeProfile(root, dir)
		if err != nil {
			return nil, err
		}
		allowed := grants
		if scope.service && targets[i] == runtime.AppleServiceSource {
			allowed = nil
		}
		snapshot, err := scope.remembered(ctx, root, profile, allowed, taskViews...)
		if err != nil {
			return nil, err
		}
		a.snapshots = append(a.snapshots, snapshot)
		policies = append(policies, snapshot.policy)
	}
	var filter bytes.Buffer
	if len(policies) > 0 {
		if err = fsfilter.WriteKernelPolicies(&filter, policies); err != nil {
			return nil, err
		}
	}
	pids := cfg.Pids
	if pids == "0" || pids == "unlimited" {
		pids = ""
	}
	var memory string
	if cfg.Memory != "" {
		n, ok := boxlimit.MemoryBytes(cfg.Memory)
		if !ok || n <= 0 {
			return nil, errors.New("invalid Apple memory limit")
		}
		memory = strconv.FormatInt(n, 10)
	}
	cpu, err := appleCPUQuota(cfg.CPUs)
	if err != nil {
		return nil, err
	}
	a.policy = &appleGuestPolicy{Targets: targets, Filter: filter.Bytes(), Pids: pids, Rules: rules, Memory: memory, CPU: cpu}
	alias := "coop-apple-init:" + newAppleLaunchID()
	a.releaseInit, err = pinAppleTag(ctx, rt, boot.Image, alias, boot.ImageID)
	if err != nil {
		return nil, err
	}
	a.initID = boot.ImageID
	a.options = []string{"--kernel", boot.Kernel, "--kernel-arg", "lsm=lockdown,capability,landlock,yama,apparmor,bpf", "--init-image", alias, "-v", dir + ":/run/coop-admission"}
	ok = true
	return a, nil
}

// The guest verifies the digest of this full request before applying any of it.
type appleGuestPolicy struct {
	Targets, Covers, PrivateFolders   []string
	Filter                            []byte
	Pids, Rules, Memory, CPU, Restart string
	Subpaths                          []runtime.AppleSubpath
	Ports                             []int
	ProxyPort                         int
	SSH, Direct, Observe              bool
}

// Finalize only after the service, network and mount plans have settled.
func (a *appleAdmission) launchOptions() ([]string, error) {
	if a.policy == nil {
		return nil, errors.New("missing or already sealed Apple guest policy")
	}
	body, err := json.Marshal(a.policy)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(a.dir, "policy"), body, 0600); err != nil {
		return nil, err
	}
	a.policy = nil
	return append(a.options, "--kernel-arg", fmt.Sprintf("coop.policy=%x", sha256.Sum256(body))), nil
}

// The VM needs a whole number of CPUs, but its workload keeps the
// fractional ceiling, expressed in microseconds per 100 ms period.
func appleCPUQuota(cpus string) (string, error) {
	if cpus == "" {
		return "", nil
	}
	n, err := strconv.ParseFloat(cpus, 64)
	if err != nil || math.IsNaN(n) || n < 0.01 || n > 10000 {
		return "", errors.New("invalid Apple CPU limit")
	}
	return fmt.Sprintf("%.0f 100000", n*100000), nil
}

// The admission goroutine is joined before deferred cleanup. Retry a failed
// unpin at teardown without deleting a name that was already released.
func (a *appleAdmission) release() error {
	var errs []error
	for _, pin := range []*func() error{&a.releaseClient, &a.releaseInit} {
		if *pin == nil {
			continue
		}
		if err := (*pin)(); err != nil {
			errs = append(errs, err)
		} else {
			*pin = nil
		}
	}
	return errors.Join(errs...)
}

// Only the trusted init can see the control share. Recheck after the
// guest holds its O_PATH pins, before any code from the workload starts.
func (a *appleAdmission) admit(ctx context.Context, stopWorkload context.CancelFunc) (err error) {
	// Removal can queue behind a guest waiting for admission. Wake it
	// even during slow image release. The guest's deadline remains the
	// fallback if the share is unavailable.
	refuse := sync.OnceFunc(func() {
		_ = os.WriteFile(filepath.Join(a.dir, "cancel"), nil, 0600)
	})
	disarm := context.AfterFunc(ctx, refuse)
	defer func() {
		if err != nil {
			disarm()
			refuse() // also joins a cancellation in progress
		}
	}()

	poll := time.NewTicker(15 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-poll.C:
			_, err := os.Stat(filepath.Join(a.dir, "ready"))
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			// A protected VM can drop its tags during guard loading. Other
			// launches send only ready. Neither may admit with live tags.
			ready := err == nil
			if !ready {
				if a.releaseInit == nil {
					continue
				}
				if _, err := os.Stat(filepath.Join(a.dir, "booted")); err != nil {
					if os.IsNotExist(err) {
						continue
					}
					return err
				}
			}
			if err := a.release(); err != nil {
				return err
			}
			if !ready {
				continue
			}
			for _, s := range a.snapshots {
				if err := s.revalidateFull(); err != nil {
					return err
				}
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if a.checkFolders != nil {
				if err := a.checkFolders(); err != nil {
					return err
				}
			}
			if a.reviewVolumes != nil {
				if err := a.reviewVolumes(ctx); err != nil {
					return err
				}
			}
			if a.execution != nil {
				if err := a.execution.start(ctx, stopWorkload); err != nil {
					return err
				}
			}
			if !disarm() || ctx.Err() != nil {
				return ctx.Err()
			}
			return os.WriteFile(filepath.Join(a.dir, "admit"), nil, 0600)
		}
	}
}

func (a *appleAdmission) run(ctx context.Context, run func(context.Context) (int, error)) (int, error) {
	if a == nil {
		return run(ctx)
	}
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		err := a.admit(child, cancel)
		if err != nil {
			cancel()
		}
		done <- err
	}()
	code, err := run(child)
	cancel()
	if check := <-done; check != nil && ctx.Err() == nil {
		if errors.Is(check, context.Canceled) {
			check = errors.New("the Apple VM exited before filesystem admission")
			if refusal, _ := os.ReadFile(filepath.Join(a.dir, "refusal")); string(refusal) == "service_subpath" {
				check = errors.New("service path escapes its workspace or changed during admission")
			}
		}
		return -1, errors.Join(check, err)
	}
	return code, err
}

// VM allocation includes the guest kernel. Fractional limits are applied
// to the workload cgroup, since the Apple CLI allocates whole vCPUs.
func appleVMResources(memory, cpus string) []string {
	var args []string
	if memory != "" {
		if n, ok := boxlimit.MemoryBytes(memory); ok && n < 256<<20 {
			memory = "256M"
		}
		args = append(args, "--memory", memory)
	}
	if cpus != "" {
		if n, err := strconv.ParseFloat(cpus, 64); err == nil {
			cpus = fmt.Sprintf("%.0f", math.Ceil(n))
		}
		args = append(args, "--cpus", cpus)
	}
	return args
}
