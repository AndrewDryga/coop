package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/forkspace"
	"github.com/AndrewDryga/coop/internal/ui"
)

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// nearestCommand suggests the candidate closest to a mistyped command (ui.Nearest). A word of one
// or two runes gets no suggestion, which the caller's "run it in the box" hint covers.
func nearestCommand(input string, candidates []string) (string, bool) {
	return ui.Nearest(input, candidates)
}

// rejectArgs returns the shared extra-argument refusal when a command that takes no arguments is
// given some, so a stray token fails clearly instead of being silently ignored. It names the FIRST
// extra token, not every one. (A `help`/`--help` arg is intercepted earlier, so it never reaches
// here.) cmd is the command path without "coop" — "version", "doctor".
func rejectArgs(cmd string, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return extraArgErr(args[0], "coop "+cmd, "coop "+cmd, nil)
}

// extraArgErr refuses a token its command did not take, by the one rule every command shares
// (ui.ExtraArgument): a token that starts with "-" is an unknown option, any other an unexpected
// argument shown with usage, the syntax line of the command's own help page.
func extraArgErr(arg, command, usage string, options []string) error {
	return ui.ExtraArgument(arg, command, usage, options)
}

// gitOutputBytes is forkspace.GitOutErr for NUL-separated or whitespace-significant output: the raw bytes,
// untrimmed, from the same trusted-view command.
func gitOutputBytes(dir string, args ...string) ([]byte, error) {
	cmd, err := forkspace.GitCommand(context.Background(), dir, args...)
	if err != nil {
		return nil, err
	}
	out, err := cmd.Output()
	return out, forkspace.GitStalled(cmd, err)
}

// gitSignOut runs a hardened git command that signs (commit-tree -S) with env as its environment,
// wiring Stdin so a TTY pinentry still works, and returns its trimmed stdout. Its stderr is captured
// to silence benign chatter and replayed to stderr only on failure, or if GIT_TRACE is set.
func gitSignOut(ctx context.Context, stderr io.Writer, dir string, env []string, args ...string) (string, error) {
	cmd, err := forkspace.GitCommandWithEnv(ctx, dir, env, args...)
	if err != nil {
		return "", err
	}
	cmd.WaitDelay = time.Second // a signing helper git left behind must not hold a cancelled pass open
	cmd.Stdin = os.Stdin
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	out, err := cmd.Output()
	trace := strings.TrimSpace(os.Getenv("GIT_TRACE"))
	if err != nil || (trace != "" && trace != "0" && !strings.EqualFold(trace, "false")) {
		_, _ = stderr.Write(diagnostics.Bytes())
	}
	return strings.TrimSpace(string(out)), err
}
