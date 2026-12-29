package cli

import (
	"context"
	"fmt"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/ui"
)

// `coop up --serve`: this project's services, then its dev server. The dev server is serve.command in
// .agent/project.yaml, which an agent can edit, so it only ever runs inside a box, and through the
// same launch as `coop run -- <command>`: the box gets serve.ports at their stable host ports, the
// COOP_SERVE_URL_* variables, the project's network posture and its approvals, and prints the URLs.
// The services outlive every box, so stopping the dev server leaves them running.
//
// Only an open box uses the services coop up starts. A filtered box starts the services its approved
// rules name on its own private network, which turns the host URLs coop up would print off, and an
// offline box reaches none, so for those the launch alone decides which services run.

// serveStart is a dev server's start as coop up checked it before starting anything: the command's
// words, and the review's serve object, whose Services says whether coop up starts the services.
type serveStart struct {
	argv   []string
	review upServeJSON
}

// prepareServe checks what the dev server needs before anything starts, and reads the project's
// networking once, for the review and the start alike.
func (a *app) prepareServe(repo string, p *project.Project, watch bool) (*serveStart, int, error) {
	argv, err := serveCommand(p)
	if err != nil {
		return nil, 1, err
	}
	// The checks `coop run` gets in dispatch: a box never starts in the home folder or Coop's own.
	if _, err := box.ResolveBoxRepo(a.cfg); err != nil {
		return nil, -1, err
	}
	access, err := box.ProjectNetworkAccess(context.Background(), a.cfg, repo)
	if err != nil {
		return nil, 1, err
	}
	// Every start of a watch would refuse until a person approves, so say it once rather than at each restart.
	if watch && access.Pending != nil && !access.Pending.Additive {
		return nil, 1, reported("The network rules are waiting for approval", access.Pending.Sentence(),
			"Run coop approve, then run coop up --serve --watch again.")
	}
	return &serveStart{argv: argv, review: upServeJSON{Command: p.Serve.Command, Watch: watch,
		Egress: access.Mode.Word(), Services: access.Mode == egress.Open}}, 0, nil
}

// upServe starts the services, then runs the dev server until it stops, or under watch until Ctrl-C.
// answers are a reviewed start's, whose review covered this dev server; nil asks at a terminal.
func (a *app) upServe(repo string, p *project.Project, server *serveStart, answers *upAnswers) (int, error) {
	if server.review.Watch {
		return a.upServeWatch(repo, p, server.argv, server.review.Services, answers)
	}
	if server.review.Services {
		if code, err := a.upServices(repo, p, true, answers); code != 0 || err != nil {
			return code, err
		}
	}
	devServerHeading(p.Serve.Command)
	return serveLaunch(a, server.argv)
}

func devServerHeading(command string) {
	ui.Heading("Dev server")
	ui.Note("  %s", ui.SafeInline(command))
	ui.Note("")
}

// serveLaunch is the launch the dev server gets: coop run's. Tests replace it.
var serveLaunch = func(a *app, argv []string) (int, error) {
	return a.runInBoxMode(argv, "", nil, false, box.DevServerLabel)
}

// serveCommand is serve.command as the words `coop run --` takes, split the way gate: is.
func serveCommand(p *project.Project) ([]string, error) {
	argv := config.ShellSplit(p.Serve.Command)
	if len(argv) == 0 {
		return nil, reported("No dev server is configured",
			fmt.Sprintf("serve.command is not set in %s.", project.File),
			"Add the command that starts the dev server under serve:, then run coop up --serve again.")
	}
	return argv, nil
}
