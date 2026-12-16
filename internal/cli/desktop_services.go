package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

const (
	desktopUpEnv          = "COOP_DESKTOP_UP"
	desktopCleanupCommand = "__desktop-services"
)

// A launch gets a private pipe, never a list of projects to take down. Every coop up
// in its tree reports its own process before starting its dependencies, so we can
// stop consumers first. A producer already running never joins this pipe.
type desktopStart struct {
	Repo, Runtime string
	PID           int
	Start         string
	Service       *box.StartedService
}

// The app alone holds the other end of life. The helper has to outlive both the
// app and a plain coop up, which exits as soon as its services are ready.
func desktopServicePipe(raw string) (*os.File, error) {
	if raw == "producer" {
		syscall.CloseOnExec(3)
		return os.NewFile(3, "desktop starts"), nil
	}
	var life, terminal int
	if _, err := fmt.Sscanf(raw, "%d,%d", &life, &terminal); err != nil || life < 3 || terminal < 3 || life == terminal {
		return nil, errors.New("invalid desktop service descriptors")
	}
	syscall.CloseOnExec(life)
	syscall.CloseOnExec(terminal)
	app := os.NewFile(uintptr(life), "desktop lifetime")
	master := os.NewFile(uintptr(terminal), "service terminal")
	defer app.Close()
	defer master.Close()
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	cmd, err := newServeChild(desktopCleanupCommand)
	if err == nil {
		cmd.Stdin = app
		cmd.ExtraFiles = []*os.File{master, r}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		err = cmd.Start()
	}
	if err != nil {
		w.Close()
		return nil, err
	}
	go func() { _ = cmd.Wait() }()
	return w, nil
}

func (a *app) registerDesktopStart(repo string) error {
	pid := os.Getpid()
	token := processidentity.StartToken(pid)
	if token == "" {
		return errors.New("cannot identify the desktop service process")
	}
	return json.NewEncoder(a.desktop).Encode(desktopStart{Repo: repo, Runtime: a.rt.Name, PID: pid, Start: token})
}

func (a *app) registerDesktopService(service box.StartedService) {
	if err := json.NewEncoder(a.desktop).Encode(desktopStart{Repo: service.Repo, Service: &service}); err != nil {
		ui.Warn("Could not register %s for cleanup on quit: %s", service.Name, safeErrorText(err))
	}
}

type desktopProject struct {
	desktopStart
	services []box.StartedService
}

// watchDesktopServices runs outside GPUI's short shutdown window. A second
// terminal master prevents SIGHUP from taking a shared foreground server down.
func watchDesktopServices() int {
	syscall.CloseOnExec(3)
	syscall.CloseOnExec(4)
	terminal := os.NewFile(3, "service terminal")
	defer terminal.Close()
	pipe := os.NewFile(4, "desktop starts")
	defer pipe.Close()
	return watchDesktopLaunch(os.Stdin, terminal, pipe)
}

func watchDesktopLaunch(lifetime, terminal, pipe io.Reader) int {
	events := make(chan desktopStart, 32)
	go func() {
		defer close(events)
		decoder := json.NewDecoder(pipe)
		for {
			var event desktopStart
			if decoder.Decode(&event) != nil {
				return
			}
			events <- event
		}
	}()
	quit := make(chan struct{})
	go func(done chan struct{}) {
		_, _ = io.Copy(io.Discard, lifetime)
		close(done)
	}(quit)
	var projects []*desktopProject
	var shuttingDown context.Context
	var drained chan struct{}
	var retry <-chan time.Time
	for {
		select {
		case event, ok := <-events:
			if !ok {
				events = nil
				// Every up command (including each producer) keeps its writer
				// until exit. A declined or failed start may leave nothing.
				if shuttingDown == nil && !slices.ContainsFunc(projects, func(p *desktopProject) bool { return len(p.services) != 0 }) {
					return 0
				}
			} else if filepath.IsAbs(event.Repo) {
				if event.Service == nil {
					projects = append(projects, &desktopProject{desktopStart: event})
				} else {
					for _, p := range projects {
						if p.Repo == event.Repo {
							p.services = append(p.services, *event.Service)
							break
						}
					}
				}
			}
		case <-quit:
			quit = nil
			// Drain the terminal until the foreground server exits, even
			// if another project is keeping that server alive.
			drained = make(chan struct{})
			go func() {
				_, _ = io.Copy(io.Discard, terminal)
				close(drained)
			}()
			var cancel context.CancelFunc
			shuttingDown, cancel = context.WithTimeout(context.Background(), 2*stopGrace)
			defer cancel()
		case <-retry:
		}
		if shuttingDown == nil {
			continue
		}
		pending := false
		for _, project := range projects {
			if !project.stop(shuttingDown) {
				pending = true
			}
		}
		if shuttingDown.Err() != nil || (!pending && events == nil) {
			<-drained
			return 0
		}
		// Other desktop launches can be stopping consumers at the same
		// time, and a startup interrupted by quit can still report services.
		retry = time.After(time.Second)
	}
}

// stop returns false while another consumer may still be finishing. Never
// infer ownership from a project name or run a project-wide down on quit.
func (p *desktopProject) stop(ctx context.Context) bool {
	if p.PID == 0 && len(p.services) == 0 {
		return true
	}
	rt, err := runtime.DetectContext(ctx, p.Runtime)
	if err != nil || !box.DesktopServicesIdle(ctx, rt, p.Repo, p.PID, p.Start) {
		return false
	}
	if p.PID != 0 {
		producer := box.StartedProducer{Path: p.Repo, Name: filepath.Base(p.Repo), PID: p.PID, Start: p.Start}
		if processidentity.Inspect(p.PID, p.Start) == processidentity.Match {
			a := app{rt: rt, rtSet: true}
			if a.stopProducer(producer) != nil {
				return false
			}
		}
		if !processidentity.Inspect(p.PID, p.Start).ProvesGone() {
			return false
		}
		if err := box.ForgetStoppedServe(producer); err != nil {
			return false
		}
		p.PID = 0
	}
	if len(p.services) > 0 {
		if err := box.StopStartedServices(ctx, rt, p.Repo, p.services); err != nil {
			return false
		}
		p.services = nil
	}
	return true
}
