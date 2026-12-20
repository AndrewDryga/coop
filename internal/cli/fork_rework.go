package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkctl"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// `coop fork rework <name> "<feedback>"`: a person sends written feedback to a fork's agent and
// starts the fork's loop. A fork ready to merge reopens its newest task inside the fork, through the
// candidate rework a failed review uses (tasks.RequestForkCandidateChanges); a stopped fork's task in
// progress takes the feedback as it is (tasks.AddFeedbackToForkTask). The loop then starts as
// `coop fork <name> --loop -d` would, with the fork's saved agent and options.

const forkReworkUsage = `coop fork rework <name> "<feedback>" [--task <id>]... [--json]`

type forkReworkRequest struct {
	name, feedback string
	only           []string
	json           bool
}

func parseForkReworkArgs(args []string) (forkReworkRequest, error) {
	const command = "coop fork rework"
	var req forkReworkRequest
	var words []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--json" && req.json:
			return req, ui.RepeatedOption(arg, command)
		case arg == "--json":
			req.json = true
		case arg == "--task":
			if i+1 >= len(args) || args[i+1] == "" {
				return req, ui.MissingArgument("task ID after --task", command, forkReworkUsage)
			}
			i++
			req.only = append(req.only, args[i])
		case arg != "-" && strings.HasPrefix(arg, "-") && req.name == "":
			return req, ui.UnknownOptionAmong(arg, command, []string{"--task", "--json"})
		case req.name == "":
			req.name = arg
		default:
			words = append(words, arg)
		}
	}
	if req.name == "" {
		return req, ui.MissingArgument("fork name", command, forkReworkUsage)
	}
	req.feedback = strings.TrimSpace(strings.Join(words, " "))
	if req.feedback == "" {
		return req, ui.MissingArgument("feedback", command, forkReworkUsage)
	}
	if !tasks.ValidFeedback(req.feedback) {
		return req, &ui.UsageError{
			Headline: fmt.Sprintf("Invalid feedback for %q", command),
			Cause:    "Use " + tasks.FeedbackRule() + ".",
			Rows:     [][2]string{{"Usage:", forkReworkUsage}, {"Help:", ui.HelpCommand(command)}},
		}
	}
	return req, nil
}

func (a *app) forkRework(args []string) (int, error) {
	req, err := parseForkReworkArgs(args)
	if err != nil {
		return 2, err
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return 1, err
	}
	name := req.name
	if !forkspace.ValidName(name) {
		return 2, forkctl.NoSuchFork(name)
	}
	if _, refusal := forkctl.ForkWorkspace(repo, name); refusal != nil {
		return 2, refusal
	}
	identity, ok, err := forkspace.ReadGeneration(repo, name)
	if err != nil {
		return 1, err
	}
	refuse := func(cause string, rows ...[2]string) (int, error) {
		return 1, ui.CommandFailed("Could not send feedback to fork "+ui.SafeInline(name), cause, rows...)
	}
	if !ok {
		return refuse("It has never started.", [2]string{"Start it:", "coop fork " + name + " --loop -d"}, [2]string{"Or delete it:", "coop fork rm " + name})
	}
	state, words := a.forkctl().ForkState(repo, name)
	var sent []tasks.ForkFeedback
	kind, round := "", uint64(0)
	switch state {
	case "running", "active", "launch-wait", "parked":
		return refuse("It is in use: "+words+".", [2]string{"Stop it first:", "coop fork stop " + name})
	case "session":
		return refuse("It is " + words + ". End the session first.")
	case "changed", "conflict":
		return refuse("Its reviewed version no longer matches its branch.",
			[2]string{"Review it again:", "coop fork " + name + " --loop -d"}, [2]string{"Then rework it:", forkReworkUsage})
	case "ready":
		kind = forkspace.RequestReopened
		if status, ok, err := tasks.ReadForkCandidateRoundStatus(repo, identity); err == nil && ok {
			round = status.CurrentRound
		}
		var reopened []tasks.ProjectionResult
		sent, reopened, err = tasks.RequestForkCandidateChanges(repo, identity, req.feedback, req.only, time.Now())
		printForkTaskCopiesDiffer(name, reopened...)
		if err != nil && len(sent) == 0 {
			return refuse(ui.SafeInline(err.Error()) + ".")
		}
		if err != nil {
			ui.Warn("%s", ui.SafeInline(err.Error()))
		}
	case "idle", "failed":
		if code, err := refuseBlockedForkTask(repo, identity, name); err != nil {
			return code, err
		}
		kind = forkspace.RequestResumed
		one, err := tasks.AddFeedbackToForkTask(repo, identity, req.feedback, req.only, time.Now())
		if errors.Is(err, tasks.ErrForkFeedbackNoTask) {
			kind = forkspace.RequestAdded
			one, err = a.newForkReworkTask(repo, identity, req.feedback)
		}
		if err != nil {
			return refuse(ui.SafeInline(err.Error()) + ".")
		}
		sent = []tasks.ForkFeedback{one}
	default:
		return refuse("It is " + words + ".")
	}
	ids := make([]string, 0, len(sent))
	for _, task := range sent {
		ids = append(ids, task.TaskID)
	}
	// coop fork ls shows the request until the fork publishes its next reviewed round.
	if err := forkspace.WriteChangeRequest(repo, identity, kind, ids, round, time.Now()); err != nil {
		ui.Warn("coop fork ls will not show this request: %s", ui.SafeInline(err.Error()))
	}
	start := forkReworkStart(repo, name, kind, sent)
	if !req.json {
		ui.OK("Sent your feedback to fork %s", name)
		for _, task := range sent {
			ui.Note("  Task: %s, round %d", ui.SafeInline(task.Title), task.Round)
		}
		ui.Note("")
	}
	code, err := a.cmdFork(start)
	if err != nil || code != 0 {
		command := "coop fork " + shellWords(start)
		failure := ui.CommandFailed("Your feedback is saved, but fork "+ui.SafeInline(name)+" did not start", safeErrorText(err),
			[2]string{"Start the fork:", command})
		return 1, failure
	}
	if req.json {
		return 0, printForkRework(name, kind, sent, start)
	}
	return 0, nil
}

// refuseBlockedForkTask refuses feedback for a fork whose task waits for a decision: the answer is
// the feedback.
func refuseBlockedForkTask(repo string, identity forkspace.Identity, name string) (int, error) {
	assignments, err := tasks.ForkAssignments(repo, identity)
	if err != nil {
		return 1, err
	}
	for _, assignment := range assignments {
		if assignment.Record.Fork.Phase == tasks.ForkAssignmentBlocked {
			id := ui.SafeInline(assignment.Item.ID)
			return 1, ui.CommandFailed("Could not send feedback to fork "+ui.SafeInline(name),
				"Its task "+id+" is blocked. Your answer to its decision is the feedback.",
				[2]string{"Answer it:", "coop tasks unblock " + id + ` "<answer>"`})
		}
	}
	return 0, nil
}

// forkReworkStart is the `coop fork` arguments that start the fork's loop for the request: the
// fork's continue note (its saved agent, queues, peers and network options) when it has one, else
// its saved agent with the defaults. The loop is limited to the request's task; a ready fork's
// rework takes nothing else already. --stop-after-review and an older --task list are dropped.
func forkReworkStart(repo, name, kind string, sent []tasks.ForkFeedback) []string {
	args := []string{name, "--loop", "-d"}
	if note := forkspace.ReadWorkerContinue(repo, name); note != "" {
		words := config.ShellSplit(note)
		if len(words) > 3 && words[0] == "coop" && words[1] == "fork" && words[2] == name {
			args = []string{name}
			for i := 3; i < len(words); i++ {
				switch words[i] {
				case "--stop-after-review":
				case "--task":
					i++
				default:
					args = append(args, words[i])
				}
			}
			if !slices.Contains(args, "-d") {
				args = append(args, "-d")
			}
		}
	}
	if kind != forkspace.RequestReopened {
		for _, task := range sent {
			args = append(args, "--task", task.TaskID)
		}
	}
	return args
}

func shellWords(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = shellWord(arg)
	}
	return strings.Join(quoted, " ")
}

func printForkRework(name, kind string, sent []tasks.ForkFeedback, start []string) error {
	type sentTask struct {
		ID    string `json:"id"`
		Round int    `json:"round"`
	}
	out := struct {
		Fork    string     `json:"fork"`
		Kind    string     `json:"kind"`
		Tasks   []sentTask `json:"tasks"`
		Started string     `json:"started"`
		Log     string     `json:"log"`
	}{Fork: name, Kind: kind, Started: "coop fork " + shellWords(start), Log: "coop fork logs " + shellWord(name) + " -f"}
	for _, task := range sent {
		out.Tasks = append(out.Tasks, sentTask{task.TaskID, task.Round})
	}
	body, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(body))
	return err
}

// newForkReworkTask makes a project task from the feedback in the first queue the fork's loop takes
// from and assigns it to the fork in one step (tasks.AssignNewForkTask).
func (a *app) newForkReworkTask(repo string, identity forkspace.Identity, feedback string) (tasks.ForkFeedback, error) {
	queues, err := forkCanonicalQueues(repo, continueQueues(repo, identity.Name))
	if err != nil {
		return tasks.ForkFeedback{}, err
	}
	ws := forkspace.Workspace(repo, identity.Name)
	head, err := forkspace.GitOutErr(ws, "rev-parse", "HEAD")
	if err != nil {
		return tasks.ForkFeedback{}, err
	}
	assignment, sent, err := tasks.AssignNewForkTask(queues, tasks.ForkAssignmentRequest{
		AuthorityRepo: repo, Fork: identity, WorkspaceRoot: ws, BaselineHead: head,
		LeaseOwner: tasks.TaskLeaseOwner{
			RunID: "fork-rework-" + identity.Name + "-" + string(identity.Generation), PID: os.Getpid(),
			Provider: "coop", Target: "coop fork rework",
		},
	}, repo, feedback, time.Now())
	printForkTaskCopiesDiffer(identity.Name, assignment.TaskCopiesDiffer...)
	if err != nil {
		return tasks.ForkFeedback{}, err
	}
	// The fork owns the task now; its loop resumes it under its own lease.
	return sent, assignment.Lease.Release()
}

// continueQueues is the --tasks queues of fork name's continue note, the ones its loop takes from.
func continueQueues(repo, name string) []string {
	words := config.ShellSplit(forkspace.ReadWorkerContinue(repo, name))
	var queues []string
	for i := 0; i+1 < len(words); i++ {
		if words[i] == "--tasks" || words[i] == "-t" {
			i++
			queues = append(queues, words[i])
		}
	}
	return queues
}

// noteForkRequestAnswered marks a person's open request answered once the fork published a reviewed
// round after it. Best effort: the round is published either way, and ls only shows the request.
func noteForkRequestAnswered(repo string, identity forkspace.Identity) {
	if err := forkspace.AnswerChangeRequest(repo, identity, time.Now()); err != nil {
		ui.Warn("coop fork ls may still show the request for changes as open: %s", ui.SafeInline(err.Error()))
	}
}
