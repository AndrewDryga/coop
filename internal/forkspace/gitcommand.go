package forkspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// gitStallLimit bounds a git command whose caller set no deadline. Git opens the index, refs and
// objects of a repository a box can write with blocking opens, and a FIFO a box puts at one holds
// git until something writes to it, which is never. The longest host git run, a clone or fsck of a
// large repository, finishes well inside it.
var gitStallLimit = 15 * time.Minute

// gitStalls holds the commands stopped at gitStallLimit, by command, until GitStalled reads them:
// only stopped ones, so it stays as small as the stalls are rare.
var gitStalls sync.Map

// GitStalled is err, or, for a cmd this package stopped at its time limit, a plain refusal naming
// the repository it was run in. Callers that report git's failure pass its error through it.
func GitStalled(cmd *exec.Cmd, err error) error {
	dir, stalled := gitStalls.LoadAndDelete(cmd)
	if !stalled || err == nil {
		return err
	}
	return fmt.Errorf("git did not finish in %s within %s, so co:op stopped it: a file in its .git may be a FIFO or on a disk that does not answer: %w", dir, gitStallLimit, err)
}

// GitOut runs `git -C dir <args>` under the trusted view of dir's repository and returns its
// trimmed stdout, or "" on error. Every repository Coop runs git against is box-writable, so the
// view is the default; a value Coop will execute or read a host file from comes from the trusted
// global scope (GlobalGitConfig), never the repository. It CONFLATES a failed read with an empty
// one — fine for display, wrong for a decision: read those with GitOutErr.
func GitOut(dir string, args ...string) string {
	out, _ := GitOutErr(dir, args...)
	return out
}

// WorkspaceChanges is what a fork workspace has changed since its base, as coop fork ls and coop
// tasks watch both show it: lines added and removed, counting uncommitted edits to tracked files.
// The base is the clone's origin/HEAD, the parent commit the fork was cut from, which a merge moves
// (SetWorkspaceBase). It counts from where HEAD meets that base, as coop fork merge does: a merge
// whose gate fails can put a task fork back on its reviewed commit after its rebase moved the base
// ahead, and the parent's newer commits are no removals of the fork's. Zero and zero when git cannot say.
// The count reads file contents, so a file whose index entry is only out of date adds nothing, and
// git need not rewrite the fork's index to drop it: coop fork rm may be deleting the fork right then.
func WorkspaceChanges(ws string) (ins, del int) {
	// One call answers for almost every fork. Git refuses it when the two share no commit, or meet in
	// several places, or it is older than 2.30; merge-base then names the commit to count from.
	if out, err := GitOutErr(ws, "-c", "diff.autoRefreshIndex=false", "diff", "--shortstat", "--merge-base", "origin/HEAD"); err == nil {
		return ParseShortstat(out)
	}
	base := GitOut(ws, "merge-base", "origin/HEAD", "HEAD")
	if base == "" {
		base = "origin/HEAD"
	}
	return ParseShortstat(GitOut(ws, "-c", "diff.autoRefreshIndex=false", "diff", "--shortstat", base))
}

// SetWorkspaceBase moves the commit WorkspaceChanges counts from. A clone leaves origin/HEAD at the
// parent's tip of the day the fork was made, and nothing else moves it: once a merge rebased the fork
// onto a newer parent and the parent took its work, the count held every parent commit since and all
// the merged work, as changes the fork never made. A merge calls it with the parent commit the fork
// now stands on after its rebase, and with the landed commit once the parent has the fork's work.
// The move is local: it asks the parent for nothing, and writes nothing there.
func SetWorkspaceBase(ws, commit string) error {
	if !ValidObjectID(commit) {
		return errors.New("invalid fork base commit")
	}
	// update-ref follows the symbolic origin/HEAD to the remote branch ref it names.
	return GitRefCommand(context.Background(), ws, "update-ref", "refs/remotes/origin/HEAD", commit).Run()
}

// ParseShortstat pulls insertion/deletion counts out of a `git diff --shortstat`
// line ("N files changed, I insertions(+), D deletions(-)").
func ParseShortstat(s string) (ins, del int) {
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		n := 0
		fmt.Sscanf(part, "%d", &n)
		switch {
		case strings.Contains(part, "insertion"):
			ins = n
		case strings.Contains(part, "deletion"):
			del = n
		}
	}
	return ins, del
}

// GitOutErr is GitOut for a read Coop acts on: a failure comes back as an error, so "git broke"
// cannot pass for "git said nothing".
func GitOutErr(dir string, args ...string) (string, error) {
	out, err := GitOutput(dir, args...)
	return strings.TrimSpace(out), err
}

// GitOutput is GitOutErr without the trim, for NUL-delimited paths and other exact-byte output.
// The error names the command and carries git's own stderr (os/exec caps that capture at 32 KB),
// because a caller surfacing it to a person has nothing else to explain the failure with.
func GitOutput(dir string, args ...string) (string, error) {
	return gitOutputWithEnv(dir, os.Environ(), args...)
}

// GitOutErrWithEnv is GitOutErr with a base environment of the caller's.
func GitOutErrWithEnv(dir string, env []string, args ...string) (string, error) {
	out, err := gitOutputWithEnv(dir, env, args...)
	return strings.TrimSpace(out), err
}

func gitOutputWithEnv(dir string, env []string, args ...string) (string, error) {
	cmd, err := GitCommandWithEnv(context.Background(), dir, env, args...)
	if err != nil {
		return "", err
	}
	return gitCommandOutput(cmd, args...)
}

// CheckoutEnv is the environment of a host Git command that writes files whose Git LFS payloads may be
// only in the repository's own store. Under a view Git LFS does not find that store, and its filter
// stops the command partway, so it leaves the pointers; HydrateLFSFiles then writes the payloads.
func CheckoutEnv() []string { return append(os.Environ(), "GIT_LFS_SKIP_SMUDGE=1") }

func gitCommandOutput(cmd *exec.Cmd, args ...string) (string, error) {
	out, err := cmd.Output()
	if err != nil {
		err = GitStalled(cmd, err)
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if detail := strings.TrimSpace(string(exitErr.Stderr)); detail != "" {
				return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, detail)
			}
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}

// GitRun runs `git -C dir <args>` under the trusted view, for effect.
func GitRun(dir string, args ...string) error {
	cmd, err := GitCommand(context.Background(), dir, args...)
	if err != nil {
		return err
	}
	return GitStalled(cmd, cmd.Run())
}

// TrustedGitCommand runs Git with metadata the caller already owns (a view or a
// private snapshot). It preserves that metadata's environment and index. Ordinary
// workspaces must use GitCommand instead: argv hardening alone cannot disable
// arbitrarily named drivers in box-written configuration.
//
// This is the shared submodule boundary. Git must never launch a child command
// under a submodule's own configuration. Inspect children through separate views.
func TrustedGitCommand(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	args, err := nonRecursiveGitArgs(args)
	full := append([]string{}, GitHardening...)
	if dir != "" {
		full = append(full, "-C", dir)
	}
	full = append(full, args...)
	cmd := boundedGitCommand(ctx, dir, full...)
	cmd.Env = env
	if err != nil {
		cmd.Err = err
	}
	return cmd
}

// boundedGitCommand is exec.CommandContext for git, stopped at gitStallLimit when ctx sets no
// deadline of its own; GitStalled then names dir in the error.
func boundedGitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	var stop context.CancelFunc
	if _, bounded := ctx.Deadline(); !bounded {
		ctx, stop = context.WithTimeout(ctx, gitStallLimit)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	if stop != nil {
		cmd.Cancel = func() error {
			stop()
			// A person at the terminal decides how long a command they see takes, a pager or a
			// signing prompt: it runs on, and its own exit status stands. Nobody is behind a pipe
			// or /dev/null that coop inherited, so an unattended loop's signing rebase is stopped.
			if inheritedTerminal(cmd.Stdin, os.Stdin) || inheritedTerminal(cmd.Stdout, os.Stdout) {
				return os.ErrProcessDone
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				gitStalls.Store(cmd, dir)
			}
			return cmd.Process.Kill()
		}
	}
	return cmd
}

// inheritedTerminal reports whether a command's stream is coop's own handle with a person at it.
func inheritedTerminal(stream any, own *os.File) bool {
	file, ok := stream.(*os.File)
	if !ok || file != own {
		return false
	}
	_, err := unix.IoctlGetTermios(int(own.Fd()), ioctlReadTermios)
	return err == nil
}

// GlobalGitConfig reads the host user's GLOBAL git config (`git config --global --includes <args>`),
// or "" when it is unset or cannot be read: the one scope an agent cannot write, for every value
// coop reads and then executes or opens. Git itself resolves the global file's [include] and
// [includeIf] entries, as it does for the person's own commands, so a dotfiles layout that keeps
// user.name, user.email or signing in an included file works; only files the global config names
// are read, never a repository's config. includeIf "gitdir:" and "onbranch:" never match here:
// git starts with a git dir that cannot exist, so there is no repository to compare. That same
// git dir keeps git from looking for a repository from coop's working folder, which may be a
// box's, where a FIFO at .git/HEAD would hold it; and git is stopped at gitStallLimit.
//
// One launch asks for the same few values several times, so an answer is kept while the files that
// give it hold the same bytes (globalGitConfigState). A change to them asks git again.
func GlobalGitConfig(args ...string) string {
	state, known := globalGitConfigState()
	key := strings.Join(args, "\x00")
	if known {
		if value, hit := globalConfigAnswers.get(state, key); hit {
			return value
		}
	}
	value, answered := readGlobalGitConfig(args)
	if known && answered {
		// Keep the answer only for the bytes git read: a file changed meanwhile has another state.
		if after, still := globalGitConfigState(); still && after == state {
			globalConfigAnswers.put(state, key, value)
		}
	}
	return value
}

// readGlobalGitConfig asks git. answered is false when git failed, not when the value is unset.
func readGlobalGitConfig(args []string) (value string, answered bool) {
	cmd := boundedGitCommand(context.Background(), "", append([]string{"config", "--global", "--includes"}, args...)...)
	cmd.Dir = "/"
	cmd.Env = append(withoutGitEnv(os.Environ()), "GIT_DIR="+noGitDir, "GIT_CEILING_DIRECTORIES=/")
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		return "", errors.As(err, &exit) && exit.ExitCode() == 1
	}
	return strings.TrimSpace(string(out)), true
}

// globalAnswers holds what git answered for one state of the global config.
type globalAnswers struct {
	sync.Mutex
	state  string
	values map[string]string
}

var globalConfigAnswers globalAnswers

func (a *globalAnswers) get(state, key string) (string, bool) {
	a.Lock()
	defer a.Unlock()
	if a.state != state {
		return "", false
	}
	value, ok := a.values[key]
	return value, ok
}

func (a *globalAnswers) put(state, key, value string) {
	a.Lock()
	defer a.Unlock()
	if a.values == nil || a.state != state {
		a.state, a.values = state, map[string]string{}
	}
	a.values[key] = value
}

// globalGitConfigState is everything a global config value comes from: the bytes of the files git
// reads for --global and the home folder that ~ stands for. ok is false when that is not all of it,
// as when a file may include others, so git is asked every time.
func globalGitConfigState() (state string, ok bool) {
	home := os.Getenv("HOME")
	if home == "" {
		return "", false
	}
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if xdg == "" {
		xdg = filepath.Join(home, ".config")
	}
	files := []string{filepath.Join(xdg, "git", "config"), filepath.Join(home, ".gitconfig")}
	if one, set := os.LookupEnv("GIT_CONFIG_GLOBAL"); set {
		files = []string{one}
	}
	parts := []string{home}
	for _, file := range files {
		if !filepath.IsAbs(file) {
			return "", false
		}
		body := "absent"
		if info, err := os.Stat(file); err == nil {
			if file != os.DevNull && (!info.Mode().IsRegular() || info.Size() > maxCachedConfig) {
				return "", false
			}
			data, err := os.ReadFile(file)
			if err != nil || bytes.Contains(bytes.ToLower(data), []byte("include")) {
				return "", false
			}
			body = "=" + string(data)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", false
		}
		parts = append(parts, file, body)
	}
	return strings.Join(parts, "\x00"), true
}

// ConfigFile runs `git config --file path --no-includes <args>` and returns its output: Git reads
// or edits that one file and nothing else. No repository is looked for, no include is followed and
// the person's global and system config stay out, so the file's own contents can name nothing that
// runs. path must be a file the host owns: a caller copies a box-written file before it reads it.
func ConfigFile(path string, args ...string) ([]byte, error) {
	return configFileCommand(context.Background(), path, args...).Output()
}

// Reading "-" keeps already bounded bytes off disk. Pin the working folder
// and disable discovery even when Coop starts inside another repository.
func configFileCommand(ctx context.Context, path string, args ...string) *exec.Cmd {
	cmd := boundedGitCommand(ctx, "", append([]string{"config", "--file", path, "--no-includes"}, args...)...)
	cmd.Dir = "/"
	cmd.Env = append(withoutGitEnv(os.Environ()), "GIT_DIR="+noGitDir, "GIT_CEILING_DIRECTORIES=/",
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	return cmd
}

// GlobalGitignorePath is the user's global ignore file as Git finds it: core.excludesfile from the
// GLOBAL config (~ expanded), else Git's default $XDG_CONFIG_HOME/git/ignore or ~/.config/git/ignore,
// which needs no setting. "" when there is no place to look. Forks and boxes both carry it.
func GlobalGitignorePath() string {
	if path := GlobalGitConfig("--path", "core.excludesfile"); path != "" {
		return path
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "git", "ignore")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "git", "ignore")
}

func nonRecursiveGitArgs(args []string) ([]string, error) {
	// Only these global options are used by host callers. In particular, callers
	// cannot relocate the repository or inject a different command through -C.
	i := 0
	for i < len(args) && args[i] == "-c" {
		if i+1 >= len(args) {
			return nil, fmt.Errorf("missing Git configuration value")
		}
		if !callerGitSetting(args[i+1]) {
			return nil, fmt.Errorf("host Git setting %q is not one a caller may pass", args[i+1])
		}
		i += 2
	}
	if i == len(args) {
		return nil, fmt.Errorf("missing Git command")
	}
	verb := args[i]
	var flags []string
	switch verb {
	case "status", "diff", "diff-files", "diff-index", "diff-tree", "show", "log", "difftool":
		ignore := "dirty" // compare gitlink HEADs without asking a child's status
		for _, arg := range args[i+1:] {
			if arg == "--" {
				break
			}
			if arg == "--ignore-submodules=all" {
				ignore = "all" // callers deliberately omitting gitlinks retain that contract
			}
		}
		flags = append(flags, "--ignore-submodules="+ignore)
		if verb != "status" {
			flags = append(flags, "--submodule=short")
			if verb != "difftool" {
				flags = append(flags, "--no-ext-diff", "--no-textconv")
			}
		}
	case "push":
		// Publication transfers reviewed objects/refs only. Never visit children,
		// even when caller or repository configuration requests recursive pushes.
		flags = append(flags, "--recurse-submodules=no")
	case "var":
		if len(args[i:]) != 2 || args[i+1] != "GIT_COMMITTER_IDENT" {
			return nil, fmt.Errorf("host Git var requires a reviewed identity query")
		}
	case "lfs":
		// Fetch reads committed pointers. Publication supplies explicit object IDs
		// on stdin; it must not turn into a ref/worktree scan. Env is diagnostic only.
		lfs := args[i+1:]
		if len(lfs) == 0 {
			return nil, fmt.Errorf("missing host Git LFS command")
		}
		switch lfs[0] {
		case "fetch":
		case "env":
			if len(lfs) != 1 {
				return nil, fmt.Errorf("host Git LFS env takes no arguments")
			}
		case "push":
			if len(lfs) != 4 || lfs[1] != "--object-id" || lfs[2] == "" || strings.HasPrefix(lfs[2], "-") || lfs[3] != "--stdin" {
				return nil, fmt.Errorf("host Git LFS push requires explicit object IDs on stdin")
			}
		default:
			return nil, fmt.Errorf("host Git LFS command %q has no safety policy", lfs[0])
		}
	case "merge-file":
		if !slices.Equal(args[i+1:], []string{"-p", "project", "base", "editor"}) {
			return nil, fmt.Errorf("host Git merge-file requires the three private save copies and output on stdout")
		}
	case "checkout-index":
		if !slices.Equal(args[i+1:], []string{"--stdin", "-z"}) {
			return nil, fmt.Errorf("host Git checkout-index requires a non-overwriting checkout of the private index")
		}
	case "sparse-checkout":
		if !slices.Equal(args[i+1:], []string{"reapply"}) {
			return nil, fmt.Errorf("host Git sparse-checkout may only reapply the patterns it has")
		}
	case "add", "submodule":
		return nil, fmt.Errorf("host git %s can enter box-written submodule configuration; use explicit index plumbing or a child view", verb)
	case "rebase", "reset", "checkout", "read-tree", "update-index", "merge", "clean",
		"fetch", "clone", "init", "config", "ls-remote", "rev-parse", "rev-list", "merge-base", "ls-files",
		"ls-tree", "cat-file", "hash-object", "write-tree", "commit-tree", "update-ref",
		"symbolic-ref", "check-ref-format", "for-each-ref", "show-ref", "branch", "remote", "worktree",
		"pack-objects", "index-pack", "fsck", "check-attr", "check-ignore", "count-objects", "merge-tree":
		// These commands do not recurse with submodule.recurse/fetch recursion off.
		// Rebase's internal clean-tree checks explicitly override submodule ignore config.
	default:
		return nil, fmt.Errorf("host Git command %q has no submodule safety policy", verb)
	}
	out := append([]string{}, args[:i]...)
	// Last global values win, including over caller -c flags. They also reach
	// Git's own subprocesses (rebase, difftool and transport helpers).
	out = append(out, gitViewHardening...)
	out = append(out, "-c", "diff.submodule=short", "-c", "fetch.recurseSubmodules=false", "-c", "push.recurseSubmodules=no")
	if verb == "merge-tree" {
		// A merge follows attributes to merge drivers and filters. Only
		// Git's built-in merge may run: see MergeTrees for the rest.
		out = append(out, "-c", "core.attributesFile=/dev/null", "-c", "merge.renormalize=false")
	}
	out = append(out, verb)
	options := true
	for _, arg := range args[i+1:] {
		if arg == "--" {
			out = append(out, flags...)
			flags = nil
			options = false
		}
		if options && (verb == "rebase" || verb == "merge") && (arg == "-s" || strings.HasPrefix(arg, "-s") && !strings.HasPrefix(arg, "--") || verb == "rebase" && strings.HasPrefix(arg, "-x")) {
			return nil, fmt.Errorf("host Git strategy or execution option %q is not allowed", arg)
		}
		if options && strings.HasPrefix(arg, "--") {
			key, _, _ := strings.Cut(arg, "=")
			// Reject abbreviations as well as full recursive/inline options. Git
			// accepts unique prefixes; checking only the full spelling is unsafe.
			if len(key) > 2 && (strings.HasPrefix("--recurse-submodules", key) || strings.HasPrefix("--recursive", key) || strings.HasPrefix("--recurse-submodules-default", key)) && arg != "--recurse-submodules=no" {
				return nil, fmt.Errorf("recursive host Git option %q is not allowed", arg)
			}
			if (verb == "rebase" || verb == "merge") && len(key) > 2 && (strings.HasPrefix("--strategy", key) || verb == "rebase" && strings.HasPrefix("--exec", key)) {
				return nil, fmt.Errorf("host Git strategy or execution option %q is not allowed", arg)
			}
			if len(key) > 2 && strings.HasPrefix("--ignore-submodules", key) {
				if arg != "--ignore-submodules=all" && arg != "--ignore-submodules=dirty" && !(verb == "update-index" && arg == "--ignore-submodules") {
					return nil, fmt.Errorf("unsafe host Git submodule option %q", arg)
				}
			}
			if len(key) > 2 && strings.HasPrefix("--submodule", key) && arg != "--submodule=short" {
				return nil, fmt.Errorf("unsafe host Git submodule format %q", arg)
			}
		}
		out = append(out, arg)
	}
	return append(out, flags...), nil
}

// callerGitSettings are the -c settings a host caller may pass, each with the values it may take.
// None defines a driver or program that a box-written file can select: the signing values and the
// difftool come from the host's global config, and the rest turn a feature off or name a fixed
// value. A filter.<name>.clean, diff.<name>.textconv or merge.<name>.driver from a caller would
// define a command that a box-written .gitattributes runs.
var callerGitSettings = map[string]func(string) bool{
	// Signing (TrustedSignArgs): the key, format and program from the host's global config.
	"commit.gpgsign": isGitValue("true"), "user.signingkey": anyGitValue,
	"gpg.format":  isGitValue("openpgp", "ssh", "x509"),
	"gpg.program": anyGitValue, "gpg.ssh.program": anyGitValue, "gpg.x509.program": anyGitValue,
	"gpg.ssh.defaultkeycommand": anyGitValue,
	// The difftool the host's global diff.tool names; difftool.<tool>.cmd is matched below.
	"diff.tool": anyGitValue,
	// Attributes, and identity, which is data that runs nothing.
	"core.attributesfile": isGitValue(os.DevNull), "user.useconfigonly": isGitValue("true"),
	"user.name": anyGitValue, "user.email": anyGitValue,
	// A merge's update of the project's files, from the settings SparseCheckout read as data.
	"core.sparsecheckout": isGitValue("true"), "core.sparsecheckoutcone": isGitValue("true", "false"),
	"index.sparse": isGitValue("true", "false"),
	// A diff of the work tree that leaves the index as it found it (WorkspaceChanges).
	"diff.autorefreshindex": isGitValue("false"),
	// A patch whose text a program reads keeps one shape (the review JSON's diff).
	"diff.suppressblankempty": isGitValue("false"), "log.showsignature": isGitValue("false"),
	// Transport: the worker's own endpoints, and LFS features turned off.
	"http.followredirects": isGitValue("false"),
	"lfs.url":              anyGitValue, "lfs.pushurl": anyGitValue, "remote.origin.lfsurl": anyGitValue,
	"lfs.basictransfersonly": isGitValue("true"), "lfs.standalonetransferagent": isGitValue(""),
	"lfs.remote.autodetect": isGitValue("false"), "lfs.remote.searchall": isGitValue("false"),
	"lfs.transfer.enablehrefrewrite": isGitValue("false"), "lfs.skipdownloaderrors": isGitValue("false"),
	"lfs.fetchrecentalways": isGitValue("false"),
}

func anyGitValue(string) bool { return true }

func isGitValue(values ...string) func(string) bool {
	return func(value string) bool { return slices.Contains(values, value) }
}

// callerGitSetting reports whether a caller may pass setting, a "key=value" for -c.
func callerGitSetting(setting string) bool {
	key, value, ok := strings.Cut(setting, "=")
	if !ok {
		return false // a bare key means true; no reviewed setting is spelled that way
	}
	lower := strings.ToLower(key)
	if strings.HasPrefix(lower, "difftool.") && strings.HasSuffix(lower, ".cmd") && len(lower) > len("difftool..cmd") {
		return true // the host's global difftool.<tool>.cmd
	}
	valid := callerGitSettings[lower]
	return valid != nil && valid(value)
}

// Real metadata is only for operations that cannot use a view. Keep this list
// separate from the worktree policy: a safe argv does not make local drivers safe.
func refOnlyGitArgs(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("missing ref-only Git command")
	}
	if refOnlyShape(args) {
		return nil
	}
	return fmt.Errorf("git %v needs a trusted worktree view", args)
}

// refOnlyShape reports whether args is one of the exact ref-only calls host code makes. A verb is
// not enough: `remote update` fetches with the box-written config's credential helpers, and
// `config --global` writes the host's own configuration.
func refOnlyShape(args []string) bool {
	plain := func(values ...string) bool {
		for _, value := range values {
			if value == "" || strings.HasPrefix(value, "-") {
				return false
			}
		}
		return true
	}
	switch args[0] {
	case "config": // the fork's identity and signing values, the clone's origin and its removal, or a read
		writable := []string{"user.name", "user.email", "user.signingkey", "gpg.format", "remote.origin.url"}
		return len(args) == 3 && slices.Contains(writable, args[1]) ||
			len(args) == 3 && args[1] == "--get" && plain(args[2]) ||
			slices.Equal(args, []string{"config", "--remove-section", "remote.origin"})
	case "rev-parse":
		return len(args) == 4 && args[1] == "--path-format=absolute" && args[2] == "--git-path" && plain(args[3]) ||
			slices.Equal(args, []string{"rev-parse", "--path-format=absolute", "--git-common-dir"})
	case "update-ref":
		rest := args[1:]
		if slices.Equal(rest, []string{"--stdin"}) {
			return true
		}
		if len(rest) > 2 && rest[0] == "-m" {
			rest = rest[2:]
		}
		if len(rest) > 0 && rest[0] == "--no-deref" {
			if len(rest) == 4 && rest[1] == "-d" {
				return strings.HasPrefix(rest[2], "refs/heads/review/") && ValidObjectID(rest[3])
			}
			rest = rest[1:]
		}
		return (len(rest) == 2 || len(rest) == 3) && plain(rest...)
	case "symbolic-ref":
		return len(args) == 3 && plain(args[2]) && (args[1] == "HEAD" && strings.HasPrefix(args[2], "refs/heads/") ||
			args[1] == "refs/remotes/origin/HEAD" && strings.HasPrefix(args[2], "refs/remotes/origin/"))
	case "for-each-ref":
		return len(args) == 2 && strings.HasPrefix(args[1], "--format=")
	case "branch":
		return len(args) == 4 && args[1] == "-q" && args[2] == "-D" && plain(args[3]) ||
			len(args) == 3 && plain(args[1]) && args[2] == "HEAD"
	case "remote":
		return len(args) == 3 && args[1] == "remove" && plain(args[2])
	case "init":
		return slices.Equal(args, []string{"init", "--bare", "--quiet"}) ||
			slices.Equal(args, []string{"init", "--bare", "--quiet", "--object-format=sha256"}) ||
			slices.Equal(args, []string{"init", "--quiet", "--template=", "--object-format=sha1", "--initial-branch=main"})
	case "cat-file":
		return len(args) == 3 && args[1] == "-e"
	case "hash-object":
		return len(args) == 5 && args[1] == "-w" && args[2] == "-t" && (args[3] == "tree" || args[3] == "commit" || args[3] == "blob") && args[4] == "--stdin"
	case "worktree":
		return slices.Equal(args, []string{"worktree", "list", "--porcelain", "-z"}) ||
			len(args) == 7 && slices.Equal(args[1:5], []string{"add", "--no-checkout", "--detach", "--quiet"}) && plain(args[5], args[6]) ||
			len(args) == 4 && args[1] == "remove" && args[2] == "--force" && plain(args[3]) ||
			len(args) == 5 && slices.Equal(args[1:4], []string{"remove", "--force", "--"}) && args[4] != ""
	}
	return false
}
