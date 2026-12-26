package box

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/testutil/gitrepo"
)

func TestBoxCommitTrailer(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	// A raw run (no agent) makes no attributed commits → no trailer.
	if got := boxCommitTrailer(cfg, RunSpec{}); got != "" {
		t.Errorf("no-agent run should have no trailer, got %q", got)
	}
	// Provider + resolved model + account → the full attribution.
	cfg.SetActiveModel("codex", "gpt-5.6-luna")
	cfg.SetActiveProfile("codex", "personal")
	got := boxCommitTrailer(cfg, RunSpec{Agent: "codex"})
	if want := "coop (codex:gpt-5.6-luna@personal) <noreply@coop.dev>"; got != want {
		t.Errorf("trailer = %q, want %q", got, want)
	}
	// A declared consult lead is the committing agent, even if a lower-level caller supplied Agent.
	if got := boxCommitTrailer(cfg, RunSpec{Agent: "claude", ConsultLead: "codex"}); !strings.Contains(got, "(codex:") {
		t.Errorf("consult trailer should attribute the lead, got %q", got)
	}
}

func TestPrepareCommitMsgHook(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir, err := gitHookDir("")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	repo := t.TempDir()
	env := append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "noglobal"),
		"GIT_CONFIG_SYSTEM="+filepath.Join(t.TempDir(), "nosystem"))
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = repo, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	git("config", "user.name", "Box")
	git("config", "user.email", "box@example.com")
	git("config", "core.hooksPath", dir)
	git("config", "coop.trailer", "coop (codex:gpt-5.6-luna@personal) <noreply@coop.dev>")
	commit := func(args ...string) string {
		if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte(strings.Join(args, "|")), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git(append([]string{"commit", "-q"}, args...)...)
		cmd := exec.Command("git", "log", "-1", "--format=%B")
		cmd.Dir, cmd.Env = repo, env
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}

	// (1) The agent's machine co-author line is REPLACED by coop's.
	msg := commit("-m", "did work\n\nCo-Authored-By: Claude <noreply@anthropic.com>")
	if strings.Contains(msg, "noreply@anthropic.com") {
		t.Errorf("agent co-author not stripped:\n%s", msg)
	}
	if !strings.Contains(msg, "coop (codex:gpt-5.6-luna@personal)") {
		t.Errorf("coop trailer missing:\n%s", msg)
	}
	// (2) A HUMAN co-author survives alongside coop's.
	msg = commit("-m", "pair work\n\nCo-Authored-By: Jane Dev <jane@example.com>")
	if !strings.Contains(msg, "jane@example.com") {
		t.Errorf("human co-author wrongly stripped:\n%s", msg)
	}
	if !strings.Contains(msg, "coop (codex:") {
		t.Errorf("coop trailer missing when a human co-author is present:\n%s", msg)
	}
	// (3) A message with no trailer gains exactly one coop line, and --amend keeps it to one.
	msg = commit("-m", "plain work")
	if n := strings.Count(msg, "coop (codex:"); n != 1 {
		t.Errorf("want exactly one coop trailer, got %d:\n%s", n, msg)
	}
	git("commit", "-q", "--amend", "--no-edit")
	cmd := exec.Command("git", "log", "-1", "--format=%B")
	cmd.Dir, cmd.Env = repo, env
	out, _ := cmd.Output()
	if n := strings.Count(string(out), "coop (codex:"); n != 1 {
		t.Errorf("amend should stay idempotent (one coop trailer), got %d:\n%s", n, out)
	}
	// The host-created message can be private while the box uses a different umask.
	// The hook must not replace it with a more broadly readable temporary file.
	messagePath := filepath.Join(repo, ".git", "COMMIT_EDITMSG")
	if err := os.Chmod(messagePath, 0o600); err != nil {
		t.Fatal(err)
	}
	boxCommit := exec.Command("sh", "-c", "umask 022; exec git commit -q --allow-empty -m 'private message'")
	boxCommit.Dir, boxCommit.Env = repo, env
	if out, err := boxCommit.CombinedOutput(); err != nil {
		t.Fatalf("box commit: %v\n%s", err, out)
	}
	messageInfo, err := os.Stat(messagePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := messageInfo.Mode().Perm(); got != 0o600 {
		t.Errorf("box commit changed private COMMIT_EDITMSG mode from 0600 to %04o", got)
	}
	// (4) A merge/squash message source is left untouched.
	mf := filepath.Join(t.TempDir(), "MERGE_MSG")
	if err := os.WriteFile(mf, []byte("Merge branch 'x'\n\nCo-Authored-By: Claude <noreply@anthropic.com>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hook := exec.Command("sh", filepath.Join(dir, "prepare-commit-msg"), mf, "merge")
	hook.Dir, hook.Env = repo, env
	if out, err := hook.CombinedOutput(); err != nil {
		t.Fatalf("hook on a merge source errored: %v\n%s", err, out)
	}
	if data, _ := os.ReadFile(mf); !strings.Contains(string(data), "noreply@anthropic.com") || strings.Contains(string(data), "coop (") {
		t.Errorf("merge message must be left untouched:\n%s", data)
	}
	// (5) A message of only machine lines loses them, and the hook leaves no temp file behind.
	only := filepath.Join(t.TempDir(), "COMMIT_EDITMSG")
	if err := os.WriteFile(only, []byte("Co-Authored-By: Claude <noreply@anthropic.com>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hook = exec.Command("sh", filepath.Join(dir, "prepare-commit-msg"), only)
	hook.Dir, hook.Env = repo, env
	if out, err := hook.CombinedOutput(); err != nil {
		t.Fatalf("hook on a machine-only message errored: %v\n%s", err, out)
	}
	if data, _ := os.ReadFile(only); strings.Contains(string(data), "noreply@anthropic.com") {
		t.Errorf("a machine-only message kept its machine line:\n%s", data)
	}
	if left, _ := filepath.Glob(only + ".coop.*"); len(left) != 0 {
		t.Errorf("the hook left its temp file: %v", left)
	}
}

func TestBuildGitConfig(t *testing.T) {
	// Signing is always disabled — the box holds no GPG/SSH key.
	if !strings.Contains(buildGitConfig("", ""), "gpgsign = false") {
		t.Error("buildGitConfig must always disable gpgsign")
	}
	// Identity is included when present.
	gc := buildGitConfig("Ada Lovelace", "ada@example.com")
	if !strings.Contains(gc, "name = Ada Lovelace") || !strings.Contains(gc, "email = ada@example.com") {
		t.Errorf("buildGitConfig identity missing:\n%s", gc)
	}
	// No [user] block when there is no identity to write.
	if strings.Contains(buildGitConfig("", ""), "[user]") {
		t.Error("buildGitConfig should omit [user] when no identity is set")
	}
}

func TestGitConfigForBoxUsesDirectHomeMounts(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "global"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "system"))
	gc := gitConfigForBox(
		"coop (claude) <noreply@coop.dev>",
		"/home/node/"+boxGitHooksName,
		"/home/node/"+boxGitIgnoreName,
		"2026-01-01-some-task",
		nil,
		"",
	)
	if strings.Count(gc, "[coop]\n") != 1 {
		t.Fatalf("git config must have one coop block:\n%s", gc)
	}
	// Nothing assigned (interactive, raw, ACP) must stamp no task, or every commit outside a loop
	// iteration would claim a task it does not own.
	if bare := gitConfigForBox("coop (claude) <noreply@coop.dev>", "", "", "", nil, ""); strings.Contains(bare, "task =") {
		t.Errorf("unassigned run wrote a task key:\n%s", bare)
	}
	if strings.Count(gc, "[core]\n") != 1 {
		t.Fatalf("git config must have one core block:\n%s", gc)
	}
	// A brokered download's repository is sent to Coop's listener — that ONE url, so every other
	// repository (including another on the same host) is fetched exactly as before.
	brokered := gitConfigForBox("", "", "", "", map[string]string{
		"https://github.com/openai/plugins.git": "http://127.0.0.1:15581/openai/plugins.git",
	}, "")
	if want := "[url \"http://127.0.0.1:15581/openai/plugins.git\"]\n\tinsteadOf = https://github.com/openai/plugins.git\n"; !strings.Contains(brokered, want) {
		t.Fatalf("git config does not rewrite the brokered repository:\n%s", brokered)
	}
	if strings.Contains(gc, "insteadOf") {
		t.Fatalf("a run with no brokered download rewrote a repository:\n%s", gc)
	}
	for _, want := range []string{
		"hooksPath = /home/node/.coop-git-hooks",
		"excludesFile = /home/node/.coop-gitignore",
		"trailer = coop (claude) <noreply@coop.dev>",
		"task = 2026-01-01-some-task",
	} {
		if !strings.Contains(gc, want) {
			t.Errorf("git config missing %q:\n%s", want, gc)
		}
	}
}

func TestGitConfigForBoxPreservesGlobalIgnoreBehavior(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "empty-global"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "empty-system"))
	ignore := filepath.Join(t.TempDir(), boxGitIgnoreName)
	if err := os.WriteFile(ignore, []byte("coop-generated.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(global, []byte(gitConfigForBox("", "", ignore, "", nil, "")), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)

	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "coop-generated.txt"), []byte("ignored\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("check-ignore", "--quiet", "coop-generated.txt")
}

// With core.excludesfile unset, Git reads $XDG_CONFIG_HOME/git/ignore (else ~/.config/git/ignore);
// the box gets those patterns too.
func TestHostGlobalGitignoreFallsBackToGitsDefaultFile(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "empty-global"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "empty-system"))
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if got := hostGlobalGitignore(); got != "" {
		t.Fatalf("no ignore file anywhere = %q, want none", got)
	}
	if err := os.MkdirAll(filepath.Join(xdg, "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xdg, "git", "ignore"), []byte(".DS_Store\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := hostGlobalGitignore(); got != ".DS_Store\n" {
		t.Fatalf("Git's default global ignore file = %q, want its patterns", got)
	}
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".config", "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".config", "git", "ignore"), []byte("*.swp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := hostGlobalGitignore(); got != "*.swp\n" {
		t.Fatalf("~/.config/git/ignore = %q, want its patterns", got)
	}
}

// gitCredentialFill runs `git credential fill` the way the box's git asks for a credential: the
// generated config as the global one, under an image config that sets a helper of its own, with
// only env as the environment. It returns what git printed; prompts are off, so a request no helper
// answers fails instead of waiting.
func gitCredentialFill(t *testing.T, gitConfig string, env []string, request string) string {
	t.Helper()
	dir := t.TempDir()
	global, system := filepath.Join(dir, "gitconfig"), filepath.Join(dir, "system")
	if err := os.WriteFile(global, []byte(gitConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(system, []byte("[credential]\n\thelper = \"!f() { echo username=image; echo password=from-the-image; }; f\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "credential", "fill")
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "GIT_CONFIG_GLOBAL=" + global, "GIT_CONFIG_SYSTEM=" + system,
		"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "SSH_ASKPASS="}, env...)
	cmd.Stdin = strings.NewReader(request)
	out, _ := cmd.Output()
	return string(out)
}

// The credential section hands git the decoy for github.com only: an image's helper is dropped,
// another host gets nothing, and a repository rewritten to Coop's download route (git asks for the
// rewritten URL) never sees the decoy.
func TestGitConfigForBoxCredentialHelper(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "global"))
	t.Setenv("GIT_CONFIG_SYSTEM", filepath.Join(t.TempDir(), "system"))
	rewrites := map[string]string{"https://github.com/openai/plugins.git": "http://127.0.0.1:15581/openai/plugins.git"}
	if gc := gitConfigForBox("", "", "", "", rewrites, ""); strings.Contains(gc, "[credential") {
		t.Fatalf("a run with no git secret wrote a credential section:\n%s", gc)
	}
	gc := gitConfigForBox("", "", "", "", rewrites, "GH_TOKEN")
	want := "[credential \"https://github.com\"]\n\thelper =\n" +
		"\thelper = \"!f() { test \\\"$1\\\" = get || exit 0; echo username=x-access-token; echo \\\"password=$GH_TOKEN\\\"; }; f\"\n"
	if !strings.Contains(gc, want) || !strings.Contains(gc, "insteadOf = https://github.com/openai/plugins.git\n") {
		t.Fatalf("git config =\n%s\nwant the credential section\n%s", gc, want)
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	const decoy = "coop_decoy_GH_TOKEN_0123456789abcdef"
	env := []string{"GH_TOKEN=" + decoy}
	if out := gitCredentialFill(t, gc, env, "protocol=https\nhost=github.com\npath=acme/app.git\n"); !strings.HasSuffix(out, "\nusername=x-access-token\npassword="+decoy+"\n") ||
		strings.Contains(out, "from-the-image") {
		t.Fatalf("github.com got %q; want x-access-token and the decoy", out)
	}
	for _, request := range []string{
		"url=http://127.0.0.1:15581/openai/plugins.git\n",
		"protocol=https\nhost=gitlab.com\n",
		"protocol=https\nhost=api.github.com\n",
		"protocol=http\nhost=github.com\n",
	} {
		if out := gitCredentialFill(t, gc, env, request); strings.Contains(out, decoy) {
			t.Errorf("%q got the decoy: %q", request, out)
		}
	}
	// Without the section the image's helper would answer; with it, git asks only Coop's.
	if out := gitCredentialFill(t, gitConfigForBox("", "", "", "", nil, ""), env, "protocol=https\nhost=github.com\n"); !strings.Contains(out, "password=from-the-image") {
		t.Fatalf("the image helper stand-in did not answer without co:op's section: %q", out)
	}
}

// A loop iteration's completion is REJECTED when its commit carries no parseable Coop-Task
// trailer, so an agent that forgets one loses the whole iteration — and the trailer-less commit is
// invisible to the informed-resume hint, leaving the retry on the blind path. The hook stamps the
// assigned id so remembering is not the agent's job.
func TestPrepareCommitMsgHookStampsAssignedTask(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir, err := gitHookDir("")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	repo := t.TempDir()
	env := append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "noglobal"),
		"GIT_CONFIG_SYSTEM="+filepath.Join(t.TempDir(), "nosystem"))
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = repo, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	body := func() string {
		cmd := exec.Command("git", "log", "-1", "--format=%B")
		cmd.Dir, cmd.Env = repo, env
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		// The native loop verifier checks this scratch file as well as the commit.
		// Cover ordinary commits and repeated --amend with the real generated hook.
		scratch, err := os.ReadFile(filepath.Join(repo, ".git", "COMMIT_EDITMSG"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(scratch)) != strings.TrimSpace(string(out)) {
			t.Fatal("generated commit hook left a message different from HEAD")
		}
		return string(out)
	}
	commit := func(args ...string) string {
		if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte(strings.Join(args, "|")), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git(append([]string{"commit", "-q"}, args...)...)
		return body()
	}
	git("init", "-q")
	git("config", "user.name", "Box")
	git("config", "user.email", "box@example.com")
	git("config", "core.hooksPath", dir)

	// (1) Nothing assigned: stamp nothing. Interactive, raw and ACP runs must not claim a task.
	if msg := commit("-m", "unassigned work"); strings.Contains(msg, "Coop-Task:") {
		t.Errorf("unassigned run stamped a task trailer:\n%s", msg)
	}

	const id = "2026-01-01-some-assigned-task"
	git("config", "coop.task", id)

	// (2) The agent forgot it — the exact failure this exists for.
	msg := commit("-m", "agent forgot the trailer")
	if !strings.Contains(msg, "Coop-Task: "+id) {
		t.Errorf("assigned task not stamped:\n%s", msg)
	}

	// (3) The agent wrote it correctly: exactly one, not two.
	msg = commit("-m", "agent remembered\n\nCoop-Task: "+id)
	if got := strings.Count(msg, "Coop-Task: "+id); got != 1 {
		t.Errorf("trailer stamped %d times, want exactly 1:\n%s", got, msg)
	}

	// (4) Amend stays idempotent — the recovery recipe amends, and a duplicate binding is itself a
	// rejection cause.
	git("commit", "-q", "--amend", "--only", "--no-edit")
	git("commit", "-q", "--amend", "--only", "--no-edit")
	if got := strings.Count(body(), "Coop-Task: "+id); got != 1 {
		t.Errorf("after two amends trailer count = %d, want 1:\n%s", got, body())
	}

	// (5) The co-author trailer still works alongside it.
	git("config", "coop.trailer", "coop (claude) <noreply@coop.dev>")
	msg = commit("-m", "both trailers")
	if !strings.Contains(msg, "Coop-Task: "+id) || !strings.Contains(msg, "coop (claude)") {
		t.Errorf("both trailers must land:\n%s", msg)
	}
}

// `git cherry-pick -x` ends a message with "(cherry picked from commit …)", and prose can sit right
// above a Signed-off-by. Git takes such a mixed last paragraph as the trailer block and would add
// Coop-Task into it, where Coop's audit refuses the binding. The hook starts a new paragraph, so
// git's own trailer parser and the audit's raw grammar (every line of the last paragraph a
// trailer) both read exactly one Coop-Task.
func TestPrepareCommitMsgHookKeepsTheBindingOutOfAMixedParagraph(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir, err := gitHookDir("")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	repo := t.TempDir()
	env := append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+filepath.Join(t.TempDir(), "noglobal"),
		"GIT_CONFIG_SYSTEM="+filepath.Join(t.TempDir(), "nosystem"))
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = repo, env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	git("symbolic-ref", "HEAD", "refs/heads/main")
	git("config", "user.name", "Box")
	git("config", "user.email", "box@example.com")
	write("base.txt", "base\n")
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	git("checkout", "-q", "-b", "side")
	write("picked.txt", "picked\n")
	git("add", "-A")
	git("commit", "-q", "-m", "Unbound work\n\nIt came from another branch.")
	picked := strings.TrimSpace(git("rev-parse", "HEAD"))
	git("checkout", "-q", "main")
	git("config", "core.hooksPath", dir)
	const id = "2026-01-01-some-assigned-task"
	git("config", "coop.task", id)
	bound := func(how string) {
		t.Helper()
		msg := git("log", "-1", "--format=%B")
		if got := strings.TrimSpace(git("log", "-1", "--format=%(trailers:key=Coop-Task,valueonly)")); got != id {
			t.Errorf("%s: git reads Coop-Task %q, want %q:\n%s", how, got, id, msg)
		}
		paragraphs := strings.Split(strings.TrimSpace(msg), "\n\n")
		for _, line := range strings.Split(paragraphs[len(paragraphs)-1], "\n") {
			if !strings.Contains(line, ":") {
				t.Errorf("%s: the last paragraph holds %q, which the audit's raw grammar refuses:\n%s", how, line, msg)
			}
		}
		if n := strings.Count(msg, "Coop-Task: "+id); n != 1 {
			t.Errorf("%s: %d Coop-Task lines, want 1:\n%s", how, n, msg)
		}
	}

	git("cherry-pick", "-x", picked)
	if msg := git("log", "-1", "--format=%B"); !strings.Contains(msg, "(cherry picked from commit "+picked+")") {
		t.Fatalf("cherry-pick -x did not record its source:\n%s", msg)
	}
	bound("cherry-pick -x")

	git("config", "coop.trailer", "coop (claude) <noreply@coop.dev>")
	write("signed.txt", "signed\n")
	git("add", "-A")
	git("commit", "-q", "-m", "Signed work\n\nProse right above the sign-off.\nSigned-off-by: Box <box@example.com>")
	bound("prose and Signed-off-by")
	if msg := git("log", "-1", "--format=%B"); !strings.Contains(msg, "Co-authored-by: coop (claude)") {
		t.Errorf("the co-author trailer did not land:\n%s", msg)
	}
	git("commit", "-q", "--amend", "--no-edit")
	bound("amend")

	// An editor's message carries comments and, under commit -v, a diff below the scissors line;
	// neither is message, so the new paragraph goes right after the last message line.
	edited := filepath.Join(t.TempDir(), "COMMIT_EDITMSG")
	const scissors = "# ------------------------ >8 ------------------------\n"
	if err := os.WriteFile(edited, []byte("Picked\n\n(cherry picked from commit "+picked+")\n\n# Please enter the commit message.\n"+
		scissors+"# Do not modify or remove the line above.\ndiff --git a/x b/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hook := exec.Command("sh", filepath.Join(dir, "prepare-commit-msg"), edited)
	hook.Dir, hook.Env = repo, env
	if out, err := hook.CombinedOutput(); err != nil {
		t.Fatalf("hook on an edited message: %v\n%s", err, out)
	}
	data, err := os.ReadFile(edited)
	if err != nil {
		t.Fatal(err)
	}
	want := "Picked\n\n(cherry picked from commit " + picked + ")\n\nCo-authored-by: coop (claude) <noreply@coop.dev>\nCoop-Task: " + id + "\n\n# Please enter the commit message.\n" + scissors
	if !strings.HasPrefix(string(data), want) || !strings.HasSuffix(string(data), "diff --git a/x b/x\n") {
		t.Errorf("edited message =\n%s\nwant it to start\n%s", data, want)
	}
}

// The host checkout has an author throughout. What matters is the
// effective identity after the guest launcher selects its private config.
func TestGitIdentityCommand(t *testing.T) {
	repo, _ := gitSettingsProject(t)
	settings := prepared(t, repo)
	defer settings.remove()
	launcher := launcherBin(t)
	if _, err := exec.LookPath("timeout"); err != nil {
		// The Linux image has coreutils. A stock Mac does not.
		if err := os.WriteFile(filepath.Join(launcher, "timeout"), []byte("#!/bin/sh\nshift 3\nexec \"$@\"\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	tmp := t.TempDir()
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	common := filepath.Join(settings.dir, ".git")
	global, system := filepath.Join(tmp, "global"), filepath.Join(tmp, "system")
	write(filepath.Join(tmp, "included"), buildGitConfig("Included", "included@local"))
	full := buildGitConfig("Private", "private@local")
	const name = "  ⚠ Git has no user.name in this checkout. Run git config --local user.name \"Your Name\"\n"
	const email = "  ⚠ Git has no user.email in this checkout. Run git config --local user.email \"you@example.com\"\n"
	for _, tc := range []struct{ label, local, global, system, want string }{
		{"local", full, "", "", ""},
		{"global", "", full, "", ""},
		{"system", "", "", full, ""},
		{"mixed", buildGitConfig("Local", ""), buildGitConfig("", "global@local"), "", ""},
		{"include", "", "[include]\n path = included\n", "", ""},
		{"neither", "", "", "", name + email},
		{"email missing", buildGitConfig("Local", ""), "", "", email},
		{"name missing", "", buildGitConfig("", "global@local"), "", name},
		{"empty override", "[user]\n name =\n", full, "", name},
		{"invalid", "[invalid", "", "", ""},
	} {
		t.Run(tc.label, func(t *testing.T) {
			write(filepath.Join(common, "config"), tc.local)
			write(global, tc.global)
			write(system, tc.system)
			args := gitIdentityCommand(RunSpec{Image: managedBaseImage(strings.Repeat("a", 32)), Homes: true, Cmd: []string{"sh", "-c", `read -r line; printf '%s:%s:%s' "$1" "$line" "$value"; exit 7`, "cmd", "a $ b"}}, "")
			cmd := exec.CommandContext(t.Context(), args[0], args[1:]...)
			cmd.Dir = repo
			cmd.Env = append(gitrepo.Environ(), "value=kept", "PATH="+launcher+":"+os.Getenv("PATH"), "GIT_CONFIG_GLOBAL="+global, "GIT_CONFIG_SYSTEM="+system, "GIT_CONFIG_NOSYSTEM=0", "COOP_GIT_PROJECT="+repo+"/.git", "COOP_GIT_COMMON="+common, "COOP_GIT_EXEC="+filepath.Join(settings.dir, "exec"))
			cmd.Stdin = strings.NewReader("input\n")
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err == nil || cmd.ProcessState.ExitCode() != 7 || string(out) != "a $ b:input:kept" || stderr.String() != tc.want {
				t.Fatalf("got %q, %q, %v, want warning %q", out, stderr.String(), err, tc.want)
			}
		})
	}
}

func TestGitIdentityLeavesOtherLaunchesAlone(t *testing.T) {
	custom := &filesystemAdmission{workloadExecution: &runtime.DockerImageExecution{Entrypoint: []string{"/custom"}}}
	image := managedBaseImage(strings.Repeat("a", 32))
	for _, spec := range []RunSpec{
		{Image: image, Cmd: []string{"sh"}},
		{Image: image, Homes: true},
		{Image: image, Homes: true, Login: true, Cmd: []string{"login"}},
		{Image: image, Homes: true, filesystem: custom, Cmd: []string{"arg"}},
		{Image: "unknown", Homes: true, Cmd: []string{"arg"}},
	} {
		if !slices.Equal(gitIdentityCommand(spec, ""), spec.Cmd) {
			t.Fatalf("wrapped %v", spec.Cmd)
		}
	}
}
