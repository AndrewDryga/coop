package box

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// StartedService identifies one newly running checkout service on the daemon
// that started it. A name alone would also match a later manual restart.
type StartedService struct {
	Repo, Directory, Name string
	Endpoint, Daemon      string
	ID, StartedAt         string
}

func (s StartedService) labels() map[string]string {
	return map[string]string{
		composeProjectLabel:    ComposeProject(s.Repo),
		composeWorkingDirLabel: s.Directory,
		composeServiceLabel:    s.Name,
		composeOneoffLabel:     "False",
	}
}

type trackServiceStartsKey struct{}

// TrackServiceStarts is for desktop coop up only. A serve box's private
// services already follow that box's lifetime.
func TrackServiceStarts(ctx context.Context, report func(StartedService)) context.Context {
	return context.WithValue(ctx, trackServiceStartsKey{}, report)
}

// Both observations run under the Compose start lock, against its frozen
// daemon. Even a partially failed up can have left running services behind.
func trackServiceStarts(ctx context.Context, rt runtime.Runtime, repo, file string, names []string) func() {
	report, _ := ctx.Value(trackServiceStartsKey{}).(func(StartedService))
	if report == nil || len(names) == 0 {
		return func() {}
	}
	endpoint, daemon := rt.ComposeBinding()
	beforeStart := rt.ServiceObserver(ctx)
	var candidates []StartedService
	for _, name := range names {
		service := StartedService{Repo: repo, Directory: filepath.Dir(file), Name: name, Endpoint: endpoint, Daemon: daemon}
		before, found, err := beforeStart(service.labels())
		if err == nil && (!found || before.Status == "exited" || before.Status == "stopped" || before.Status == "created") {
			candidates = append(candidates, service)
		}
	}
	if len(candidates) == 0 {
		return func() {}
	}
	return func() {
		observe, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		afterStart := rt.ServiceObserver(observe)
		for _, service := range candidates {
			after, found, err := afterStart(service.labels())
			if err == nil && found && after.Running {
				service.ID, service.StartedAt = after.ID, after.StartedAt
				report(service)
			}
		}
	}
}

// Only a provably idle checkout can release a dependency. A foreign or
// unverifiable execution can be a consumer too.
func desktopCheckoutIdle(repo string, exceptPID int, exceptStart string) bool {
	authority, _, err := forkspace.ResolveProjectBinding(repo)
	if err != nil {
		return false
	}
	runs, problems := forkspace.Executions(authority)
	return len(problems) == 0 && !slices.ContainsFunc(runs, func(run forkspace.ExecutionObservation) bool {
		return !run.Stale && (run.Record.PID != exceptPID || run.Record.Token != exceptStart)
	})
}

// DesktopServicesIdle checks every approved consumer, including other runs in
// the checkout that originally started this dependency and Compose-only users.
func DesktopServicesIdle(ctx context.Context, rt runtime.Runtime, repo string, pid int, start string) bool {
	if !desktopCheckoutIdle(repo, pid, start) {
		return false
	}
	consumers, err := readUsesConsumers(repo, true)
	if err != nil {
		return false
	}
	for path := range consumerPaths(consumers) {
		if path == repo {
			continue
		}
		if !desktopCheckoutIdle(path, 0, "") {
			return false
		}
		if running, err := DevelopmentServicesRunning(ctx, rt, path); err != nil || running {
			return false
		}
	}
	return ctx.Err() == nil
}

// StopStartedServices never runs Compose down or reads a possibly edited
// project file. Recheck the same instance under the same checkout's start lock.
func StopStartedServices(ctx context.Context, rt runtime.Runtime, repo string, services []StartedService) error {
	unlock, err := forkspace.LockServiceStart(ctx, repo, ComposeProject(repo), true)
	if err != nil {
		return err
	}
	defer unlock()
	if !DesktopServicesIdle(ctx, rt, repo, 0, "") {
		return errors.New("services may still be in use")
	}
	bound, err := rt.FreezeCompose(ctx)
	if err != nil {
		return err
	}
	endpoint, daemon := bound.ComposeBinding()
	var errs []error
	for _, service := range slices.Backward(services) {
		if service.Repo != repo || service.Endpoint != endpoint || service.Daemon != daemon {
			continue
		}
		if err := bound.StopObservedService(ctx, service.labels(), service.ID, service.StartedAt); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
