package cli

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/tasks"
)

func TestEvalCompletionFollowsTheWorkflow(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := seedEvalResults(t, "20260921-results", true)
	if err := os.Mkdir(filepath.Join(filepath.Dir(dir), "starters"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := freshConfig(t)
	if err := os.MkdirAll(cfg.AgentProfileDir("codex", "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	a := &app{cfg: cfg}
	for _, words := range [][]string{{"eval", "inspect"}, {"eval", "compare"}, {"eval", "compare", "before"}} {
		got := a.completionCandidates(words)
		if !hasCand(got, "20260921-results") || hasCand(got, "starters") {
			t.Errorf("%v candidates = %v", words, got)
		}
	}
	for _, s := range []string{"core", "queue"} {
		if !hasCand(a.completionCandidates([]string{"eval", "run"}), s) {
			t.Errorf("suite missing: %s", s)
		}
	}
	for _, words := range [][]string{{"eval", "run", "core", "--timeout"}, {"eval", "run", "core", "--loop-config"}} {
		if got := a.completionCandidates(words); len(got) != 0 {
			t.Errorf("models offered as a flag value: %v", got)
		}
	}
	got := a.completionCandidates([]string{"eval", "run", "core", "--timeout", "35m"})
	if !hasCand(got, "codex") || !hasCand(got, "--dry-run") || hasCand(got, "--timeout") {
		t.Errorf("after interleaved flag: %v", got)
	}
	if got := a.completionCandidatesFor([]string{"eval", "run", "core"}, "codex@"); !hasCand(got, "codex@work") {
		t.Errorf("account target missing: %v", got)
	}
}

func TestIsolatedForkCompletionFollowsCreateParser(t *testing.T) {
	a := &app{cfg: &config.Config{RepoOverride: t.TempDir(), ConfigDir: t.TempDir()}}
	for _, words := range [][]string{{"fork", "work"}, {"fork", "work", "claude"}, {"fork", "work", "--loop", "claude"}} {
		if got := a.completionCandidates(words); !hasCand(got, "--isolated") {
			t.Errorf("%v missing isolated option: %v", words, got)
		}
	}
	for _, words := range [][]string{{"fork", "work", "--isolated"}, {"fork", "work", "--loop", "--isolated"}} {
		got := a.completionCandidates(words)
		if !hasCand(got, "claude") || hasCand(got, "--isolated") || hasCand(got, "acp") {
			t.Errorf("%v invalid target/option candidates: %v", words, got)
		}
	}
	for _, words := range [][]string{{"fork", "work", "claude", "--isolated"}, {"fork", "work", "acp", "claude"}, {"fork", "merge", "work"}, {"fork", "work", "--loop", "--tasks"}} {
		if got := a.completionCandidates(words); hasCand(got, "--isolated") {
			t.Errorf("%v offered duplicate or invalid isolated option: %v", words, got)
		}
	}
}

func hasCand(cands []string, want string) bool {
	return candCount(cands, want) > 0
}

func candCount(cands []string, want string) int {
	n := 0
	for _, c := range cands {
		if c == want {
			n++
		}
	}
	return n
}

// completionCandidates mirrors the dispatch: commands + agents at the top, then per-family verbs.
func TestCompletionCandidates(t *testing.T) {
	a := &app{cfg: &config.Config{RepoOverride: t.TempDir(), ConfigDir: t.TempDir()}}

	top := a.completionCandidates(nil)
	for _, w := range []string{"fork", "tasks", "loop", "approve", "claude", "grok", "completion"} {
		if !hasCand(top, w) {
			t.Errorf("top-level completion missing %q", w)
		}
	}
	// completion appears exactly once (topLevelCommands already carries it — no separate prepend).
	if n := candCount(top, "completion"); n != 1 {
		t.Errorf("completion should be offered exactly once, got %d", n)
	}
	if !hasCand(a.completionCandidates([]string{"approve"}), "--case-exposure") {
		t.Error("approve completion must offer explicit mount exposure review")
	}

	for _, w := range []string{"ls", "rm", "merge"} {
		if !hasCand(a.completionCandidates([]string{"fork"}), w) {
			t.Errorf("fork completion missing verb %q", w)
		}
	}
	if tk := a.completionCandidates([]string{"tasks"}); !hasCand(tk, "claim") || !hasCand(tk, "watch") {
		t.Errorf("tasks completion missing verbs: %v", tk)
	}
	if !hasCand(a.completionCandidates([]string{"login"}), "claude") {
		t.Error("login completion should offer agents")
	}
	if c := a.completionCandidates([]string{"completion"}); !hasCand(c, "bash") || !hasCand(c, "zsh") {
		t.Errorf("completion completion missing shells: %v", c)
	}
	if c := a.completionCandidates([]string{"sessions"}); !hasCand(c, "compact") {
		t.Errorf("sessions completion missing compact: %v", c)
	}
	if c := a.completionCandidates([]string{"sessions", "compact"}); !hasCand(c, "--state") || !hasCand(c, "--backup") {
		t.Errorf("sessions compact completion missing flags: %v", c)
	}

	loop := a.completionCandidatesFor([]string{"loop"}, "")
	for _, want := range []string{"claude", "claude:opus", "codex:gpt-5.5", "--peer", "--review-task", "--review-only", "--max-tasks", "--no-mcp"} {
		if !hasCand(loop, want) {
			t.Errorf("loop completion missing %q: %v", want, loop)
		}
	}
	if got := a.completionCandidatesFor([]string{"loop", "--max-tasks"}, ""); !hasCand(got, "1") || !hasCand(got, "3") {
		t.Errorf("max-tasks completion missing numeric values: %v", got)
	}

	if got := a.completionCandidatesFor(nil, "claude:"); !hasCand(got, "claude:opus") {
		t.Errorf("model-prefix completion missing claude:opus: %v", got)
	}
	if got := a.completionCandidatesFor([]string{"loop"}, "codex:gpt-5.5/"); !hasCand(got, "codex:gpt-5.5/high") {
		t.Errorf("effort-prefix completion missing codex:gpt-5.5/high: %v", got)
	}
	if got := a.completionCandidatesFor([]string{"loop"}, "grok:grok-4.5/"); !hasCand(got, "grok:grok-4.5/high") {
		t.Errorf("effort-prefix completion missing grok:grok-4.5/high: %v", got)
	}
	// Antigravity passes every level to agy, which judges it against the model family.
	if got := a.completionCandidatesFor([]string{"loop"}, "antigravity:gemini-3.8-flash/"); !hasCand(got, "antigravity:gemini-3.8-flash/high") ||
		!hasCand(got, "antigravity:gemini-3.8-flash/low") || !hasCand(got, "antigravity:gemini-3.8-flash/medium") {
		t.Errorf("antigravity completion must offer every effort level: %v", got)
	}

	for _, prev := range [][]string{{"fork", "work"}, {"fork", "work", "acp"}} {
		got := a.completionCandidatesFor(prev, "grok:")
		if !hasCand(got, "grok:grok-4.5") {
			t.Errorf("%q target completion missing grok:grok-4.5: %v", prev, got)
		}
	}
	if got := a.completionCandidatesFor([]string{"fork", "work"}, ""); !hasCand(got, "acp") {
		t.Errorf("fork target completion must offer ACP mode: %v", got)
	}
	if got := a.completionCandidatesFor([]string{"fork", "work", "acp"}, ""); !hasCand(got, "--peer") {
		t.Errorf("fork ACP target completion must offer peers: %v", got)
	}
	if got := a.completionCandidatesFor([]string{"fork", "work", "acp", "claude"}, ""); !hasCand(got, "--peer") {
		t.Errorf("fork ACP provider completion must offer peers: %v", got)
	}
	if got := a.completionCandidatesFor([]string{"fork", "work", "acp", "codex", "--peer"}, "grok:"); !hasCand(got, "grok:grok-4.5") {
		t.Errorf("fork ACP peer completion missing Grok target: %v", got)
	}
	for _, reserved := range []string{"ls", "acp"} {
		if got := a.completionCandidatesFor([]string{"fork", reserved}, ""); len(got) != 0 {
			t.Errorf("fork reserved word %q offered invalid trailing candidates: %v", reserved, got)
		}
	}
}

func TestCompletionTargetsAccountsAndPresets(t *testing.T) {
	t.Setenv("COOP_PRESETS_DIR", t.TempDir())
	repo, cfg := t.TempDir(), &config.Config{ConfigDir: t.TempDir(), BoxHome: t.TempDir()}
	cfg.RepoOverride = repo
	if err := os.MkdirAll(cfg.AgentProfileDir("claude", "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	presetDir := filepath.Join(repo, ".agent", "presets", "frontier")
	if err := os.MkdirAll(presetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(presetDir, "preset.yaml"), []byte("broken: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	globalPreset := filepath.Join(cfg.GlobalPresetsDir(), "review")
	if err := os.MkdirAll(globalPreset, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalPreset, "preset.yaml"), []byte("lead:\n  agent: claude:haiku\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	a := &app{cfg: cfg}
	for _, want := range []string{"init", "frontier", "review"} {
		if got := a.completionCandidates([]string{"presets"}); !hasCand(got, want) {
			t.Errorf("preset inspection completion missing %q: %v", want, got)
		}
	}
	if got := a.completionCandidates([]string{"presets", "frontier"}); len(got) != 0 {
		t.Errorf("preset inspection takes no trailing argument: %v", got)
	}
	if got := captureCompletionOutput(t, func() { _, _ = a.cmdComplete([]string{"presets", "fr"}, false) }); got != "frontier\n" {
		t.Errorf("preset inspection must filter the current word: %q", got)
	}
	got := a.completionCandidatesFor([]string{"loop"}, "claude:opus@")
	for _, want := range []string{"claude:opus@work", "frontier"} {
		if !hasCand(got, want) {
			t.Errorf("target completion missing %q: %v", want, got)
		}
	}
	if got := a.completionCandidatesFor([]string{"loop", "--peer"}, "claude:opus@"); hasCand(got, "claude:opus@work") {
		t.Errorf("peer completion must not offer account-pinned targets: %v", got)
	}
	if got := a.completionCandidatesFor([]string{"loop", "claude", "--peer"}, ""); !hasCand(got, "codex:gpt-5.5") {
		t.Errorf("peer completion after the loop target missing codex:gpt-5.5: %v", got)
	}
	if got := a.completionCandidatesFor([]string{"fork", "work"}, ""); !hasCand(got, "frontier") {
		t.Errorf("fork target completion missing preset: %v", got)
	}
}

func TestCredentialCompletionFollowsAccountCommand(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir(), BoxHome: t.TempDir(), RepoOverride: t.TempDir()}
	for _, dir := range []string{
		filepath.Join(cfg.ConfigDir, "codex", "credentials", "personal"),
		cfg.AgentProfileDir("codex", "work"),
		cfg.AgentProfileDir("claude", "other-provider"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	a := &app{cfg: cfg}
	accounts := a.completionCandidates([]string{"credentials", "codex"})
	if !hasCand(accounts, "personal") || !hasCand(accounts, "work") || hasCand(accounts, "other-provider") {
		t.Errorf("selected-provider canonical and legacy accounts = %v", accounts)
	}
	for _, tc := range []struct {
		words []string
		want  string
	}{
		{[]string{"credentials", "cod"}, "codex\n"},
		{[]string{"credentials", "codex", "p"}, "personal\n"},
		{[]string{"credentials", "codex", "w"}, "work\n"},
		{[]string{"credentials", "codex", "other"}, ""},
		{[]string{"credentials", "claude", "other"}, "other-provider\n"},
		{[]string{"credentials", "codex", "personal", ""}, "default\nrm\nexport\nimport\n"},
		{[]string{"credentials", "codex", "personal", "d"}, "default\n"},
		{[]string{"credentials", "codex", "personal", "r"}, "rm\n"},
		{[]string{"credentials", "unknown", ""}, ""},
		{[]string{"credentials", "codex", "missing", ""}, "import\n"},
		{[]string{"credentials", "codex", "personal", "default", ""}, ""},
		{[]string{"credentials", "codex", "personal", "rm", "--yes", ""}, ""},
		{[]string{"login", "cod"}, "codex\n"},
		{[]string{"models", "cod"}, "codex\n"},
	} {
		got := captureCompletionOutput(t, func() {
			if code, err := a.cmdComplete(tc.words, false); code != 0 || err != nil {
				t.Fatalf("cmdComplete(%q) = (%d, %v)", tc.words, code, err)
			}
		})
		if got != tc.want {
			t.Errorf("cmdComplete(%q) = %q, want %q", tc.words, got, tc.want)
		}
	}
}

func TestCompletionKeepsTheCurrentWord(t *testing.T) {
	a := &app{cfg: &config.Config{RepoOverride: t.TempDir(), ConfigDir: t.TempDir()}}

	for _, tc := range []struct {
		words []string
		want  string
	}{
		{[]string{"loop"}, "loop\n"},
		{[]string{"loop", ""}, "claude\n"},
	} {
		out := captureCompletionOutput(t, func() {
			if code, err := a.cmdComplete(tc.words, false); code != 0 || err != nil {
				t.Fatalf("cmdComplete(%q) = (%d, %v)", tc.words, code, err)
			}
		})
		if !strings.Contains(out, tc.want) || (len(tc.words) == 1 && out != tc.want) {
			t.Errorf("cmdComplete(%q) must complete the current word, want %q:\n%s", tc.words, tc.want, out)
		}
	}

	out := captureCompletionOutput(t, func() {
		if code, err := a.cmdComplete([]string{"lo"}, false); code != 0 || err != nil {
			t.Fatalf("cmdComplete(lo) = (%d, %v)", code, err)
		}
	})
	if !strings.Contains(out, "loop\n") {
		t.Errorf("partial top-level command did not complete loop:\n%s", out)
	}
}

func TestBashCompletionPreservesWordsAndCandidates(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable")
	}
	for _, cur := range []string{"", "cod"} {
		t.Run("current="+cur, func(t *testing.T) {
			// The backend rejects a merged "loop " argument and returns candidates whose spaces
			// and glob syntax must survive literally. macOS /bin/bash exercises Bash 3.2 here.
			script := `coop() {
  [ "$#" -eq 3 ] && [ "$1" = __complete ] && [ "$2" = loop ] && [ "$3" = "$current" ] || return 97
  printf '%s\n' 'codex' 'two words' '*'
}
`
			// Pass the current token as an argument, not interpolated shell source.
			script = "current=$1\n" + script + bashCompletion + `
COMP_WORDS=(coop loop "$current")
COMP_CWORD=2
_coop
printf '<%s>\n' "${COMPREPLY[@]}"
`
			cmd := exec.Command(bash, "--noprofile", "--norc", "-c", script, "completion-test", cur)
			cmd.Dir = t.TempDir()
			if err := os.WriteFile(filepath.Join(cmd.Dir, "would-expand"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + cmd.Dir}
			out, err := cmd.CombinedOutput()
			if err != nil || string(out) != "<codex>\n<two words>\n<*>\n" {
				t.Fatalf("generated Bash completion lost words/candidates: %v\n%s", err, out)
			}
		})
	}
}

func TestBashCompletionModelWordBreaks(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable")
	}
	for _, tc := range []struct {
		name, query, breaks, want string
		words                     []string
	}{
		{"joined partial", "codex:q", ":", "qualified", []string{"coop", "loop", "codex:q"}},
		{"split partial", "codex:q", ":", "qualified", []string{"coop", "loop", "codex", ":", "q"}},
		{"joined empty", "codex:", ":", "qualified", []string{"coop", "loop", "codex:"}},
		{"split empty", "codex:", ":", "qualified", []string{"coop", "loop", "codex", ":"}},
		{"custom word breaks", "codex:q", "", "codex:qualified", []string{"coop", "loop", "codex:q"}},
		{"joined account", "codex@q", "@", "@qualified", []string{"coop", "loop", "codex@q"}},
		{"split account", "codex@q", "@", "@qualified", []string{"coop", "loop", "codex", "@", "q"}},
		{"split empty account", "codex@", "@", "@qualified", []string{"coop", "loop", "codex", "@"}},
		{"model then account", "codex:m@q", ":@", "@qualified", []string{"coop", "loop", "codex", ":", "m", "@", "q"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := bashCompletion + `
query=$1
COMP_WORDBREAKS=$2
shift 2
COMP_WORDS=("$@")
COMP_CWORD=$((${#COMP_WORDS[@]}-1))
coop() {
  [ "$#" -eq 3 ] && [ "$1" = __complete ] && [ "$2" = loop ] && [ "$3" = "$query" ] || return 97
  case $query in
    *@*) printf '%s\n' "${query%@*}@qualified" ;;
    *) printf '%s\n' 'codex:qualified' ;;
  esac
}
_coop
printf '<%s>\n' "${COMPREPLY[@]}"
`
			args := append([]string{"--noprofile", "--norc", "-c", script, "completion-test", tc.query, tc.breaks}, tc.words...)
			cmd := exec.Command(bash, args...)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
			out, err := cmd.CombinedOutput()
			if err != nil || string(out) != "<"+tc.want+">\n" {
				t.Fatalf("generated Bash model completion: %v\n%s", err, out)
			}
		})
	}
}

func TestZshCompletionPreservesEmptyWord(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is not installed")
	}
	for _, tc := range []struct {
		name, words string
		current     int
		want        []string
	}{
		{"top-level empty", `words=(coop "")`, 2, []string{"__complete-zsh", ""}},
		{"fork empty after spaced name", `words=(coop fork "name with spaces" "")`, 4, []string{"__complete-zsh", "fork", "name with spaces", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := filepath.Join(dir, "completion.zsh")
			log := filepath.Join(dir, "argv")
			if err := os.WriteFile(script, []byte(zshCompletion), 0o600); err != nil {
				t.Fatal(err)
			}
			command := `compdef() { :; }; compadd() { :; }
coop() { printf '%s\0' "$@" > "$TEST_ARGV"; printf 'candidate\n'; }
source "$TEST_COMPLETION"
` + tc.words + fmt.Sprintf("\nCURRENT=%d\n_coop\n", tc.current)
			cmd := exec.Command(zsh, "-f", "-c", command)
			cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "TEST_ARGV=" + log, "TEST_COMPLETION=" + script}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("completion execution: %v\n%s", err, out)
			}
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			want := strings.Join(tc.want, "\x00") + "\x00"
			if string(data) != want {
				t.Fatalf("completion argv=%q, want %q", data, want)
			}
		})
	}
	for _, want := range []string{
		"# Source this file after compinit in ~/.zshrc.",
		"coop completion zsh > ~/.config/coop/completion.zsh",
		"compdef _coop coop", "alias coop='nocorrect coop'",
	} {
		if !strings.Contains(zshCompletion, want) {
			t.Fatalf("zsh integration missing %q", want)
		}
	}
}

// Homebrew installs completions/_coop into an fpath folder, where compinit autoloads the file as
// the body of _coop. The first Tab must complete there, and sourcing must still register it.
func TestZshCompletionWorksAutoloadedAndSourced(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is not installed")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "_coop"), []byte(zshCompletion), 0o600); err != nil {
		t.Fatal(err)
	}
	stubs := `compdef() { print -r -- "compdef $*"; }
compadd() { print -r -- "compadd $*"; }
coop() { print -r -- candidate; }
words=(coop ""); CURRENT=2
`
	for _, tc := range []struct{ name, load, want string }{
		{"autoloaded", `fpath=("$TEST_DIR" $fpath); autoload -Uz _coop; _coop`, "compadd -U -d shown -- candidate\n"},
		{"sourced", `source "$TEST_DIR/_coop"`, "compdef _coop coop\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(zsh, "-f", "-c", stubs+tc.load)
			cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "TEST_DIR=" + dir}
			out, err := cmd.CombinedOutput()
			if err != nil || string(out) != tc.want {
				t.Fatalf("output=%q err=%v, want %q", out, err, tc.want)
			}
		})
	}
}

func TestZshCompletionSuppressesOnlyCoopCorrection(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not available")
	}
	expect, err := exec.LookPath("expect")
	if err != nil {
		t.Skip("expect not available for interactive PTY regression")
	}

	root := t.TempDir()
	// The real collision: a Coop project holds a directory named after every agent it set up, so
	// CORRECT_ALL reads `coop claude` as a misspelled `.claude`.
	for _, dir := range []string{".claude", ".codex", ".grok"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	coopStub := `#!/bin/sh
if [ "${1:-}" = __complete-zsh ]; then
  printf 'codex\n'
  exit 0
fi
printf 'STUB:%s\n' "$*"
`
	otherStub := "#!/bin/sh\nprintf 'OTHER:%s\\n' \"$*\"\n"
	for name, body := range map[string]string{"coop": coopStub, "other": otherStub} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	completion := filepath.Join(root, "_coop")
	if err := os.WriteFile(completion, []byte(zshCompletion), 0o644); err != nil {
		t.Fatal(err)
	}

	expectScript := `set timeout 8
set root [lindex $argv 0]
set zsh [lindex $argv 1]
set completion [lindex $argv 2]
set env(PATH) "$root/bin:$env(PATH)"
set env(HOME) $root
cd $root

proc start_shell {zsh setup} {
  global spawn_id
  spawn $zsh -f -i
  send -- "$setup\r"
}

# Prove the fixture reproduces the reported correction before installing co:op's integration.
start_shell $zsh "setopt correct_all"
foreach agent {claude codex grok} {
  send -- "coop $agent\r"
  expect {
    -re "correct '$agent' to '\\.$agent'" { send -- "n\r" }
    timeout { puts stderr "baseline did not reproduce Zsh correction for $agent"; exit 10 }
  }
  expect -re "STUB:$agent"
}
send -- "exit\r"
expect eof

# Source the generated integration after compinit, exercise dynamic completion, and execute.
start_shell $zsh "setopt correct_all; autoload -Uz compinit; compinit -u -d $root/.zcompdump; source $completion"
send -- "coop loop cod\t"
expect -re {coop loop codex}
send -- "\r"
expect {
  -re {correct 'codex' to '.codex'} { puts stderr "coop argument correction was not suppressed"; exit 11 }
  -re {STUB:loop codex} {}
  timeout { puts stderr "completed coop command did not reach the stub"; exit 12 }
}

# Every agent argument now reaches the shim with no correction prompt in the way.
foreach agent {claude codex grok} {
  send -- "coop $agent\r"
  expect {
    -re "correct '$agent' to '\\.$agent'" { puts stderr "coop $agent was still corrected"; exit 14 }
    -re "STUB:$agent" {}
    timeout { puts stderr "coop $agent did not reach the stub"; exit 15 }
  }
}

# The alias is command-local: correction remains active for another command.
send -- "other codex\r"
expect {
  -re {correct 'codex' to '.codex'} { send -- "n\r" }
  timeout { puts stderr "coop integration disabled correction globally"; exit 13 }
}
expect -re {OTHER:codex}
send -- "exit\r"
expect eof
`
	script := filepath.Join(root, "correction.exp")
	if err := os.WriteFile(script, []byte(expectScript), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(expect, script, root, zsh, completion)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("interactive Zsh correction regression: %v\n%s", err, out)
	}
}

func captureCompletionOutput(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	fn()
	_ = w.Close()
	os.Stdout = old
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// Completion offers every option a command's parser accepts, read from the same list the parser
// names in its refusals, so a new option cannot be left out of completion.
func TestCompletionOffersEveryCommandOption(t *testing.T) {
	t.Setenv("COOP_PRESETS_DIR", t.TempDir())
	a := &app{cfg: &config.Config{RepoOverride: t.TempDir()}}
	for _, c := range []struct {
		prev []string
		want []string
	}{
		{[]string{"loop"}, loopOptions},
		{[]string{"loop", "claude"}, loopOptions},
		{[]string{"acp"}, acpOptions},
		{[]string{"acp", "claude"}, acpOptions},
		{[]string{"fork", "work", "acp"}, acpOptions},
		{[]string{"fork", "work", "acp", "claude"}, acpOptions},
		{[]string{"run"}, runOptions},
		{[]string{"shell"}, runOptions},
		{[]string{"shell"}, []string{"--list-checkouts", "--publish-checkout", "--discard-checkout"}},
		{[]string{"shell", "--discard-checkout", "id"}, []string{"--yes", "-y"}},
		{[]string{"update"}, updateOptions},
		{[]string{"net", "check"}, netDiagnosticFlags},
	} {
		got := a.completionCandidates(c.prev)
		for _, want := range c.want {
			if !hasCand(got, want) {
				t.Errorf("%q completion missing %s: %v", c.prev, want, got)
			}
		}
	}
	for _, prev := range [][]string{{"loop", "--egress"}, {"acp", "--egress"}, {"run", "--egress"}} {
		if got := a.completionCandidates(prev); !hasCand(got, "filtered") {
			t.Errorf("%q completion missing the egress modes: %v", prev, got)
		}
	}
	for _, prev := range [][]string{{"shell", "--list-checkouts"}, {"shell", "--discard-checkout"}, {"shell", "--discard-checkout", "id", "--yes"}, {"shell", "--publish-checkout", "id"}} {
		if got := a.completionCandidates(prev); len(got) != 0 {
			t.Errorf("%q offered %v", prev, got)
		}
	}
	for _, prev := range [][]string{{"run"}, {"shell", "--offline"}} {
		if got := a.completionCandidates(prev); hasCand(got, "--discard-checkout") {
			t.Errorf("%q offered %v", prev, got)
		}
	}
	if got := a.completionCandidates([]string{"run", "--", "make"}); len(got) != 0 {
		t.Errorf("completion after run's -- offers coop options to the box command: %v", got)
	}
}

// Completion offers the forks coop fork ls lists: a folder that holds only empty folders counts as a
// fork that is gone, and a folder that holds a file is a fork. coop fork rm also offers a fork whose
// folder is gone or empty while its generation record stays, which coop fork ls shows as partly
// removed with that command; a folder of empty folders with no generation record it does not.
func TestCompletionLeavesOutAFolderOfEmptyFolders(t *testing.T) {
	repo := t.TempDir()
	writeTaskFile(t, filepath.Join(forkspace.Workspace(repo, "kept"), "README.md"), "fork\n")
	for _, name := range []string{"kept", "partway", "missing"} {
		if err := os.MkdirAll(forkspace.Workspace(repo, name), 0o755); err != nil {
			t.Fatal(err)
		}
		unlock, err := forkspace.LockState(repo, name)
		if err != nil {
			t.Fatal(err)
		}
		_, err = forkspace.EnsureGenerationLocked(repo, name)
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		if name == "kept" {
			continue
		}
		if err := os.RemoveAll(forkspace.Workspace(repo, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"shell", "partway"} {
		if err := os.MkdirAll(filepath.Join(forkspace.Workspace(repo, name), ".git", "objects"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	a := &app{cfg: &config.Config{RepoOverride: repo, ConfigDir: t.TempDir()}}
	for _, tc := range []struct {
		prev []string
		want []string
	}{
		{[]string{"fork", "rm"}, []string{"kept", "missing", "partway"}},
		{[]string{"fork", "logs"}, []string{"kept"}},
		{[]string{"fork", "merge"}, []string{"kept"}},
	} {
		if got := a.completionCandidates(tc.prev); !slices.Equal(got, tc.want) {
			t.Errorf("%q completion = %v, want %v", tc.prev, got, tc.want)
		}
	}
	if got := a.completionCandidates([]string{"fork"}); !hasCand(got, "kept") || hasCand(got, "shell") || hasCand(got, "partway") || hasCand(got, "missing") {
		t.Errorf("fork completion = %v, want the fork and no folder that is gone", got)
	}
}

// `coop tasks claim <TAB>` offers the queue's task ids (a local read).
func TestCompletionTaskIDs(t *testing.T) {
	repo := t.TempDir()
	writeTaskFile(t, filepath.Join(repo, tasksRoot, stateTodo, "2026-01-01-wire-auth", "task.md"), "# x\n")
	a := &app{cfg: &config.Config{RepoOverride: repo, TasksFiles: []string{tasksRoot}}}
	for _, verb := range []string{"claim", "block", "park"} {
		if ids := a.completionCandidates([]string{"tasks", verb}); !hasCand(ids, "2026-01-01-wire-auth") {
			t.Errorf("tasks %s completion should offer task ids, got %v", verb, ids)
		}
	}
	writeTaskFile(t, filepath.Join(forkspace.Workspace(repo, "perf"), "README.md"), "fork\n")
	// The logs commands offer the options not given yet, and a fork's name until one is given.
	for _, c := range []struct {
		prev       []string
		want, skip []string
	}{
		{[]string{"loop", "logs"}, []string{"--follow", "--task"}, []string{"perf"}},
		{[]string{"loop", "logs", "-f"}, []string{"--task"}, []string{"--follow"}},
		{[]string{"loop", "logs", "--task", "x"}, []string{"--follow"}, []string{"--task"}},
		{[]string{"fork", "logs", "perf"}, []string{"--follow", "--task"}, []string{"perf"}},
		{[]string{"fork", "logs", "--follow"}, []string{"perf", "--task"}, []string{"--follow"}},
		{[]string{"fork", "logs", "--task=x"}, []string{"perf", "--follow"}, []string{"--task"}},
		{[]string{"fork", "logs", "--task", "x", "perf"}, []string{"--follow"}, []string{"perf", "--task"}},
	} {
		got := a.completionCandidates(c.prev)
		for _, want := range c.want {
			if !hasCand(got, want) {
				t.Errorf("%q completion should offer %s, got %v", c.prev, want, got)
			}
		}
		for _, skip := range c.skip {
			if hasCand(got, skip) {
				t.Errorf("%q completion should not offer %s, got %v", c.prev, skip, got)
			}
		}
	}
	for _, prev := range [][]string{{"loop", "logs", "--task"}, {"fork", "logs", "perf", "--task"}, {"fork", "logs", "--task"}} {
		if ids := a.completionCandidates(prev); !hasCand(ids, "2026-01-01-wire-auth") || hasCand(ids, "perf") {
			t.Errorf("%q completion should offer task ids only, got %v", prev, ids)
		}
	}
	// a non-id verb does not offer ids.
	if ids := a.completionCandidates([]string{"tasks", "lint"}); hasCand(ids, "2026-01-01-wire-auth") {
		t.Error("tasks lint takes no id — should not offer task ids")
	}
}

// In a monorepo, a queue that cannot be read (here one id sits in two states) hides only its own
// tasks and ideas from completion, not every other queue's.
func TestCompletionSkipsOnlyTheUnreadableQueue(t *testing.T) {
	repo := t.TempDir()
	broken, good := filepath.Join("api", tasksRoot), filepath.Join("web", tasksRoot)
	for _, state := range []string{stateTodo, stateInProgress} {
		writeTaskFile(t, filepath.Join(repo, broken, state, "2026-01-01-twice", "task.md"), "# x\n")
	}
	writeTaskFile(t, filepath.Join(repo, broken, "xx_backlog"), "a file where the drawer belongs\n")
	writeTaskFile(t, filepath.Join(repo, good, stateTodo, "2026-01-02-fine", "task.md"), "# x\n")
	writeTaskFile(t, filepath.Join(repo, good, "xx_backlog", "2026-01-03-idea", "task.md"), "# x\n")
	a := &app{cfg: &config.Config{RepoOverride: repo, TasksFiles: []string{broken, good}}}
	if ids := a.completionCandidates([]string{"tasks", "claim"}); !slices.Equal(ids, []string{"2026-01-02-fine"}) {
		t.Errorf("tasks claim completion = %v, want the readable queue's task", ids)
	}
	if ids := a.completionCandidates([]string{"backlog", "promote"}); !slices.Equal(ids, []string{"2026-01-03-idea"}) {
		t.Errorf("backlog promote completion = %v, want the readable queue's idea", ids)
	}
}

// coop prompt says nothing on an error, so in a monorepo a queue that cannot be read must hide only
// its own tasks from the counts.
func TestPromptCountsTheReadableQueues(t *testing.T) {
	repo := t.TempDir()
	broken, good, other := filepath.Join("api", tasksRoot), filepath.Join("web", tasksRoot), filepath.Join("docs", tasksRoot)
	for _, state := range []string{stateTodo, stateInProgress} {
		writeTaskFile(t, filepath.Join(repo, broken, state, "2026-01-01-twice", "task.md"), "# x\n")
	}
	writeTaskFile(t, filepath.Join(repo, good, stateTodo, "2026-01-02-fine", "task.md"), "# x\n")
	writeTaskFile(t, filepath.Join(repo, good, stateBlocked, "2026-01-03-stuck", "task.md"), "# x\n")
	writeTaskFile(t, filepath.Join(repo, other, stateTodo, "2026-01-04-too", "task.md"), "# x\n")
	a := &app{cfg: &config.Config{RepoOverride: repo, TasksFiles: []string{broken, good, other}}}
	var code int
	var err error
	out := captureStdout(t, func() { code, err = a.cmdPrompt(nil) })
	if code != 0 || err != nil || !strings.Contains(out, "2 todo") || !strings.Contains(out, "1 blocked") {
		t.Errorf("prompt = %q (%d, %v), want the readable queues' 2 todo and 1 blocked", out, code, err)
	}
}

// claim refuses blocked and done tasks, so its completion offers only the work it can take; other
// id verbs keep every task.
func TestCompletionClaimOffersOnlyClaimableTasks(t *testing.T) {
	repo := t.TempDir()
	ids := map[string]string{stateTodo: "2026-01-01-ready", stateInProgress: "2026-01-02-resume", stateBlocked: "2026-01-03-waiting", stateDone: "2026-01-04-shipped"}
	for state, id := range ids {
		writeTaskFile(t, filepath.Join(repo, tasksRoot, state, id, "task.md"), "# x\n")
	}
	a := &app{cfg: &config.Config{RepoOverride: repo, TasksFiles: []string{tasksRoot}}}
	claim := a.completionCandidates([]string{"tasks", "claim"})
	for _, id := range []string{"2026-01-01-ready", "2026-01-02-resume"} {
		if !hasCand(claim, id) {
			t.Errorf("tasks claim completion lost %s: %v", id, claim)
		}
	}
	for _, id := range []string{"2026-01-03-waiting", "2026-01-04-shipped"} {
		if hasCand(claim, id) {
			t.Errorf("tasks claim completion offers %s, which claim refuses: %v", id, claim)
		}
	}
	// resume acts on the same two states.
	if resume := a.completionCandidates([]string{"tasks", "resume"}); !slices.Equal(resume, claim) {
		t.Errorf("tasks resume completion = %v, want claim's %v", resume, claim)
	}
	if verbs := a.completionCandidates([]string{"tasks"}); !hasCand(verbs, "resume") {
		t.Errorf("tasks completion lacks resume: %v", verbs)
	}
	if path := a.completionCandidates([]string{"tasks", "path"}); len(path) != len(ids) {
		t.Errorf("tasks path completion = %v, want every task", path)
	}
}

// A TAB lists done tasks from their folders: an archived task.md that cannot be read hides no id.
func TestCompletionReadsNoArchivedTask(t *testing.T) {
	repo := t.TempDir()
	writeTaskFile(t, filepath.Join(repo, tasksRoot, stateTodo, "2026-01-01-ready", "task.md"), "# x\n")
	locked := filepath.Join(repo, tasksRoot, stateDone, "2026-01-02-shipped", "task.md")
	writeTaskFile(t, locked, "# x\n")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o644) })
	if _, err := tasks.ReadTaskTree(filepath.Join(repo, tasksRoot)); err == nil {
		t.Skip("this user can read a mode-0 file, so the test cannot tell a read")
	}
	a := &app{cfg: &config.Config{RepoOverride: repo, TasksFiles: []string{tasksRoot}}}
	if got := a.completionCandidates([]string{"tasks", "path"}); !slices.Equal(got, []string{"2026-01-01-ready", "2026-01-02-shipped"}) {
		t.Errorf("tasks path completion = %v, want both ids", got)
	}
}

// Each task command completes the tasks it can act on, so `coop tasks unblock <TAB>` over a
// 1,300-task archive offers the one blocked task; any part of an id completes when no id starts
// with it, and a word in no id completes nothing.
func TestCompletionTaskIDsByStateAndPart(t *testing.T) {
	repo := t.TempDir()
	ids := map[string]string{stateTodo: "2026-01-01-ready", stateInProgress: "2026-01-02-resume", stateBlocked: "2026-01-03-waiting", stateDone: "2026-01-04-shipped"}
	for state, id := range ids {
		writeTaskFile(t, filepath.Join(repo, tasksRoot, state, id, "task.md"), "# x\n")
	}
	for i := range 1300 {
		writeTaskFile(t, filepath.Join(repo, tasksRoot, stateDone, fmt.Sprintf("2025-01-01-old-%04d", i), "task.md"), "# x\n")
	}
	a := &app{cfg: &config.Config{RepoOverride: repo, TasksFiles: []string{tasksRoot}}}
	for verb, want := range map[string][]string{
		"unblock": {ids[stateBlocked]},
		"release": {ids[stateTodo], ids[stateInProgress]},
		"lease":   {ids[stateInProgress]},
		"park":    {ids[stateTodo], ids[stateBlocked]},
	} {
		if got := a.completionCandidates([]string{"tasks", verb}); !slices.Equal(got, want) {
			t.Errorf("tasks %s completion = %v, want %v", verb, got, want)
		}
	}
	// done also closes a todo task and finishes a stopped close, but needs a blocked task answered;
	// block and rm take a task in any state.
	for verb, n := range map[string]int{"done": 1303, "block": 1304, "rm": 1304} {
		got := a.completionCandidates([]string{"tasks", verb})
		if len(got) != n || (verb == "done" && hasCand(got, ids[stateBlocked])) {
			t.Errorf("tasks %s completion offers %d ids, want %d", verb, len(got), n)
		}
	}
	for cur, want := range map[string]string{
		"WAIT":       ids[stateBlocked] + "\n", // any part, in any letter case
		"2026-01-03": ids[stateBlocked] + "\n", // a prefix as before
		"nothing":    "",
	} {
		out := captureStdout(t, func() { _, _ = a.cmdComplete([]string{"tasks", "unblock", cur}, false) })
		if out != want {
			t.Errorf("coop __complete tasks unblock %s = %q, want %q", cur, out, want)
		}
	}
	// A word that starts some candidates never pulls in the ones that only hold it.
	if got := completionMatches([]string{"ab", "xab", "abc"}, "ab"); !slices.Equal(got, []string{"ab", "abc"}) {
		t.Errorf("completionMatches = %v, want the prefixed ones only", got)
	}
}

// zsh lists a task's title beside its id: `coop __complete-zsh` follows each titled id with a tab
// and that line, the ids aligned. Bash's `coop __complete` prints the ids alone, as before. A title
// is never matched, and an archived task, whose task.md completion does not read, has no title.
func TestCompletionListsTaskTitlesForZsh(t *testing.T) {
	repo := t.TempDir()
	writeTaskFile(t, filepath.Join(repo, tasksRoot, stateTodo, "2026-01-01-fix-login", "task.md"),
		"---\ntitle: Fix login: a:b $(touch pwned) `id` %F{red}\n---\n")
	writeTaskFile(t, filepath.Join(repo, tasksRoot, stateTodo, "2026-01-02-other-login-work", "task.md"), "# Other work\n")
	writeTaskFile(t, filepath.Join(repo, tasksRoot, stateDone, "2026-01-03-old-login", "task.md"), "# Old\n")
	writeTaskFile(t, filepath.Join(repo, tasksRoot, stateTodo, "2026-01-04-docs", "task.md"), "# Mentions login\n")
	a := &app{cfg: &config.Config{RepoOverride: repo, TasksFiles: []string{tasksRoot}}}
	complete := func(titled bool, words ...string) string {
		return captureStdout(t, func() { _, _ = a.cmdComplete(words, titled) })
	}
	want := "2026-01-01-fix-login\t2026-01-01-fix-login         -- Fix login: a:b $(touch pwned) `id` %F{red}\n" +
		"2026-01-02-other-login-work\t2026-01-02-other-login-work  -- Other work\n" +
		"2026-01-03-old-login\n"
	if got := complete(true, "tasks", "path", "login"); got != want {
		t.Errorf("coop __complete-zsh tasks path login =\n%q\nwant\n%q", got, want)
	}
	if got := complete(false, "tasks", "path", "login"); got != "2026-01-01-fix-login\n2026-01-02-other-login-work\n2026-01-03-old-login\n" {
		t.Errorf("coop __complete tasks path login = %q, want the ids alone", got)
	}
	if got := complete(true, "tasks", ""); strings.Contains(got, "\t") {
		t.Errorf("coop __complete-zsh tasks lists verbs with titles: %q", got)
	}
	// A tab or a line break in a title would split zsh's lines: each becomes a space.
	a.noteCompletionTitle(tasks.Item{ID: "x", Title: "one\ttwo\nthree\r\x1b[31mred"})
	if got := a.completionTitles["x"]; got != "one two three [31mred" {
		t.Errorf("title = %q, want its control characters replaced", got)
	}
	// A right-to-left override or a zero-width space would change how the line reads: both go.
	a.noteCompletionTitle(tasks.Item{ID: "y", Title: "safe\u202etxt.exe\u200b end"})
	if got := a.completionTitles["y"]; got != "safetxt.exe end" {
		t.Errorf("title = %q, want its format characters dropped", got)
	}
	// A long title is cut to 80 characters, the last one "…".
	a.noteCompletionTitle(tasks.Item{ID: "z", Title: strings.Repeat("é", 100)})
	if got := a.completionTitles["z"]; got != strings.Repeat("é", 79)+"…" {
		t.Errorf("title = %q, want 79 characters and an ellipsis", got)
	}
	a.noteCompletionTitle(tasks.Item{ID: "w", Title: strings.Repeat("a", 80)})
	if got := a.completionTitles["w"]; got != strings.Repeat("a", 80) {
		t.Errorf("an 80-character title = %q, want it whole", got)
	}
}

// In a real interactive zsh, one part-of-id match replaces the word with the id; several keep the
// word and list each id with its title. A title is listed as written and never runs.
func TestZshCompletionListsTitlesAndPartMatches(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh not available")
	}
	expect, err := exec.LookPath("expect")
	if err != nil {
		t.Skip("expect not available for interactive PTY regression")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	coopStub := `#!/bin/sh
[ "${1:-}" = __complete-zsh ] || exit 1
eval "last=\${$#}"
tab=$(printf '\t')
case $last in
docs) printf '2026-01-04-docs%s2026-01-04-docs  -- Docs\n' "$tab" ;;
login)
  printf '2026-01-01-fix-login%s2026-01-01-fix-login         -- Fix: a:b $(touch %s/pwned) ; touch %s/pwned2\n' "$tab" "$PWNED" "$PWNED"
  printf '2026-01-02-other-login-work%s2026-01-02-other-login-work  -- Other work\n' "$tab" ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "coop"), []byte(coopStub), 0o755); err != nil {
		t.Fatal(err)
	}
	completion := filepath.Join(root, "_coop")
	if err := os.WriteFile(completion, []byte(zshCompletion), 0o644); err != nil {
		t.Fatal(err)
	}
	expectScript := `set timeout 8
set root [lindex $argv 0]
set zsh [lindex $argv 1]
set env(PATH) "$root/bin:$env(PATH)"
set env(HOME) $root
set env(PWNED) $root
# A bare "% " also matches Zsh's end-of-line marker while it is still
# cancelling the previous input. Only the expanded prompt has one percent.
proc prompt {} {
  expect {
    -exact "ready% " {}
    timeout { puts stderr "Zsh did not show the completion prompt"; exit 9 }
    eof { puts stderr "Zsh closed before the completion prompt"; exit 9 }
  }
}
set env(TERM) dumb
spawn $zsh -f -i
send -- "PS1='ready%% '; autoload -Uz compinit; compinit -u -d $root/.zcompdump; source $root/_coop\r"
prompt
send -- "coop tasks claim docs\t"
expect {
  -re {2026-01-04-docs $} {}
  timeout { puts stderr "one part match did not complete"; exit 10 }
}
send -- "\003"
prompt
send -- "coop tasks claim login\t"
expect {
  -re {2026-01-01-fix-login +-- Fix: a:b \$\(touch [^\r\n]*\r?\n2026-01-02-other-login-work  -- Other work} {}
  timeout { puts stderr "part matches were not listed with titles"; exit 11 }
}
expect {
  -re {% coop tasks claim login} {}
  timeout { puts stderr "the typed word was not kept"; exit 12 }
}
# AUTO_MENU: the next Tab starts menu completion over the same matches, and the one after cycles.
send -- "\t"
expect {
  -re {\x08+2026-01-01-fix-login} {}
  timeout { puts stderr "the second Tab did not start menu completion"; exit 13 }
}
send -- "\t"
expect {
  -re {2-other-login-work} {}
  timeout { puts stderr "the third Tab did not cycle"; exit 14 }
}
send -- "\003"
prompt
send -- "exit\r"
expect eof
# The menu select style still opens the selection menu, the chosen row highlighted.
set env(TERM) xterm
spawn $zsh -f -i
send -- "PS1='ready%% '; autoload -Uz compinit; compinit -u -d $root/.zcompdump; source $root/_coop; zmodload zsh/complist; zstyle ':completion:*' menu select\r"
prompt
send -- "coop tasks claim login\t"
expect {
  -re {Other work} {}
  timeout { puts stderr "menu select shell did not list"; exit 16 }
}
send -- "\t"
send -- "\t"
expect {
  -re {\x1b\[7m2026-01-02-other-login-work} {}
  timeout { puts stderr "menu select did not open"; exit 15 }
}
close
`
	script := filepath.Join(root, "titles.exp")
	if err := os.WriteFile(script, []byte(expectScript), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(expect, script, root, zsh).CombinedOutput(); err != nil {
		t.Fatalf("interactive Zsh titles and part matches: %v\n%s", err, out)
	}
	for _, name := range []string{"pwned", "pwned2"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("a listed title ran a command: %v", err)
		}
	}
}

// Completion offers each sessions subcommand's flags exactly as its parser accepts them, and nothing
// for a subcommand that doesn't exist (serve and policies once lingered here after they were gone).
func TestSessionsCompletionMatchesTheParsers(t *testing.T) {
	a := &app{}
	parse := map[string]func([]string) error{
		"fleet":      parseFleetArgs,
		"connect":    func(args []string) error { _, err := parseSessionConnectFlags(args); return err },
		"doctor":     func(args []string) error { _, _, err := parseSessionDoctorFlags(args); return err },
		"inspect":    func(args []string) error { _, err := parseInspectFlags(args); return err },
		"check":      func(args []string) error { _, err := parseSessionCheckFlags(args); return err },
		"quiescence": func(args []string) error { _, _, err := parseSessionQuiescenceFlags(args); return err },
		"compact":    func(args []string) error { _, _, err := parseSessionCompactFlags(args); return err },
	}
	unknown := func(err error) bool { return err != nil && strings.Contains(strings.ToLower(err.Error()), "unknown") }
	for _, sub := range sessionCommands {
		check, ok := parse[sub]
		if !ok {
			t.Fatalf("no parser registered for sessions %s", sub)
		}
		if !unknown(check([]string{"--bogus"})) {
			t.Fatalf("sessions %s accepted --bogus, so this test cannot tell a stale flag", sub)
		}
		flags := a.completionCandidates([]string{"sessions", sub})
		if len(flags) == 0 {
			t.Errorf("sessions %s completes no flags", sub)
		}
		for _, flag := range flags {
			args := []string{flag}
			if flag != "--json" {
				args = append(args, "/tmp/value")
			}
			if err := check(args); unknown(err) {
				t.Errorf("completion offers sessions %s %s, which its parser rejects: %v", sub, flag, err)
			}
		}
	}
}

// completionCandidates returns the possible values for the word after prev (the already-typed args
// after `coop`). It mirrors the dispatch: top-level commands + agents first, then per-family verbs and
// the local dynamic values (fork names, task ids, profiles).
func (a *app) completionCandidates(prev []string) []string {
	return a.completionCandidatesFor(prev, "")
}
