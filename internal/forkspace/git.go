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
)

// GitHardening are -c overrides applied to EVERY git command coop runs for effect on a working
// tree, because every repo coop touches is agent-writable: the box binds the repo (its .git
// included) read-write on a normal run, so an agent can plant hooks, replacement objects, or local
// config that changes what the host executes or considers to be Git history. We ignore replacement
// objects, turn hooks off, and blank every config knob that shells out. Verified host-exec vectors:
// .git/hooks/* (and core.hooksPath), core.fsmonitor, core.pager, diff.external, and a forced
// commit.gpgsign with a planted gpg.program; the rest are defense in depth. Signing on land is
// re-enabled with trusted values appended after these (git's last -c for a key wins; see
// TrustedSignArgs).
//
// A value coop reads then EXECUTES (or reads a host file from) — your editor, signing program,
// global excludesfile — must not come from the agent-writable repo at all: those use GlobalGitConfig
// to read your trusted global config, never these helpers.
//
// The residual GitHardening alone can't blank (driver names are arbitrary: an in-tree
// .gitattributes plus a filter/merge/diff driver in the repository's config) is closed by the
// trusted git view (gitview.go): host git never reads the repository's config at all.
// forkctl.PolicyScan stays the human-facing backstop for the .gitattributes.
//
// It lives here, with the clone that creates a fork, because this leaf is the lowest thing in the
// tree that runs git — internal/cli's own helpers build on this ONE list, so there is exactly one
// hardening set in the repo to audit.
var GitHardening = []string{
	"--no-replace-objects",
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.fsmonitor=",
	"-c", "core.sshCommand=",
	"-c", "core.pager=cat",
	"-c", "core.editor=true",
	"-c", "sequence.editor=true",
	"-c", "diff.external=",
	"-c", "core.alternateRefsCommand=",
	"-c", "uploadpack.packObjectsHook=",
	"-c", "protocol.ext.allow=never",
	"-c", "rebase.updateRefs=false",
	"-c", "commit.gpgsign=false",
	"-c", "gpg.program=false",
	"-c", "gpg.ssh.program=false",
	"-c", "gpg.x509.program=false",
}

// PersonGitArgs is the git command Coop prints for a person to run in dir, a repository an agent
// writes, such as a fork: GitHardening, so the hooks, fsmonitor, pager, editor and signing programs
// that repository's config names do not run on the host. A person's command cannot use the trusted
// view, so the filter and merge drivers that config names still run, and the advice says so.
//
// It also refuses every transport (personNoTransport). A command that never asks to fetch still
// fetches when the repository is a partial clone and lacks an object it reads, and that fetch runs
// the remote.<name>.uploadpack, core.gitProxy, core.askPass and credential.helper the config names.
func PersonGitArgs(dir string, args ...string) []string {
	return slices.Concat([]string{"git", "-C", dir}, GitHardening, personNoTransport, args)
}

// personNoTransport refuses every transport before a connection starts, for a command and every
// Git child it starts. protocol.<name>.allow outranks protocol.allow, and the repository's config
// can set it, so each transport Git has by name is refused too. Not in GitHardening: Coop's own
// fetches between its repositories need the file transport.
var personNoTransport = []string{
	"-c", "protocol.allow=never",
	"-c", "protocol.file.allow=never",
	"-c", "protocol.git.allow=never",
	"-c", "protocol.ssh.allow=never",
	"-c", "protocol.http.allow=never",
	"-c", "protocol.https.allow=never",
	"-c", "protocol.ftp.allow=never",
	"-c", "protocol.ftps.allow=never",
}

// GitCloneContext keeps local clone behavior for ordinary forks, but the
// parent must never lend a writable fork its loose objects or pack files.
func GitCloneContext(ctx context.Context, src, dst string) error {
	_, err := TrustedGitCommand(ctx, "", os.Environ(), "clone", "--quiet", "--no-hardlinks", "--", src, dst).Output()
	if ctx.Err() != nil {
		return errors.Join(ctx.Err(), err)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		// Git's diagnostic can include private paths. Keep the actionable
		// cause without copying the repository's text to the terminal.
		detail := strings.ToLower(string(exit.Stderr))
		if strings.Contains(detail, "no space left on device") || strings.Contains(detail, "disk quota exceeded") {
			return fmt.Errorf("not enough space for the fork's own Git objects. Free space in the fork folder and try again: %w", err)
		}
	}
	return err
}

// GitClonePinnedContext copies an exact revision without checkout, hardlinks or
// source-side executable configuration. The caller owns the new destination; a failure after
// git made it removes it again, so a half-made copy is never adopted as a finished one.
func GitClonePinnedContext(ctx context.Context, src, dst, commit string) (err error) {
	if !ValidObjectID(commit) {
		return errors.New("invalid pinned clone commit")
	}
	env := pinnedTransferEnv()
	view, err := pinnedSourceView(ctx, src)
	if err != nil {
		return err
	}
	defer os.RemoveAll(view.dir)
	cmd := TrustedGitCommand(ctx, "", env, "clone", "--quiet", "--template=", "--no-local", "--no-checkout", "--", view.dir, dst)
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), err)
		}
		return err
	}
	defer func() {
		if err != nil {
			if cleanupErr := os.RemoveAll(dst); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("remove incomplete clone %s: %w", dst, cleanupErr))
			}
		}
	}()
	if err := GitFetchPinnedContext(ctx, src, dst, commit); err != nil {
		return err
	}
	configure := GitRefCommand(ctx, dst, "config", "remote.origin.url", src)
	configure.Env = env
	err = configure.Run()
	if ctx.Err() != nil {
		return errors.Join(ctx.Err(), err)
	}
	return err
}

// GitFetchPinnedContext imports exact objects from another local trusted view;
// no source drivers, lazy network fetch or recursive submodule commands run.
func GitFetchPinnedContext(ctx context.Context, src, dst, commit string) error {
	if !ValidObjectID(commit) {
		return errors.New("invalid pinned fetch commit")
	}
	view, err := pinnedSourceView(ctx, src)
	if err != nil {
		return err
	}
	defer os.RemoveAll(view.dir)
	command, err := GitCommandWithEnv(ctx, dst, pinnedTransferEnv(), "fetch", "--quiet", "--no-write-fetch-head", "--no-tags", "--recurse-submodules=no", "--", view.dir, commit)
	if err != nil {
		return err
	}
	_, err = gitCommandOutput(command, "fetch", "--no-tags", commit)
	return errors.Join(err, ctx.Err())
}

// GitCopyPinnedHistoryContext makes dst a new repository holding the requested roots' whole history
// from a local trusted source, in a pack of its own: no refs, remote, checkout, template,
// hardlink, alternate or source-side configuration. Git runs in dst and reads the source's
// objects through this one command's environment, keeping their stored form. A non-local clone
// searched every large object for deltas again and re-hashed all of them: one 6.2 GB history
// the worker had already verified took five of the six minutes a tenant's Work session spent
// before its agent could start, and this copy takes half a minute (2026-10-17). A shallow
// source, or one an alternate list cannot name, is cloned instead, and the clone's refs and
// remote go.
func GitCopyPinnedHistoryContext(ctx context.Context, src, dst, commit string, additional ...string) error {
	roots := append([]string{commit}, additional...)
	for _, root := range roots {
		if !ValidObjectID(root) || len(root) != len(commit) {
			return errors.New("invalid pinned history commit")
		}
	}
	view, err := pinnedSourceView(ctx, src)
	if err != nil {
		return err
	}
	defer os.RemoveAll(view.dir)
	objects := filepath.Join(view.commonDir, "objects")
	// Git splits an alternate list at the path separator, so a source whose path holds one
	// cannot be named there; it is cloned like a shallow one.
	if fileExists(filepath.Join(view.dir, "shallow")) || strings.ContainsRune(objects, filepath.ListSeparator) {
		return gitClonePinnedHistoryContext(ctx, src, dst, commit, additional...)
	}
	format := "sha1"
	if len(commit) == 64 {
		format = "sha256"
	}
	git := func(env []string, args ...string) *exec.Cmd {
		cmd := TrustedGitCommand(ctx, "", env, args...)
		return cmd
	}
	env := pinnedTransferEnv()
	if err := git(env, "init", "--quiet", "--template=", "--object-format="+format, "--", dst).Run(); err != nil {
		return errors.Join(ctx.Err(), fmt.Errorf("initialize pinned history: %w", err))
	}
	env = append(env, "GIT_DIR="+filepath.Join(dst, ".git"))
	// Without delta search (--window=0) each object keeps the form the source stores it in.
	// pack-objects writes its temporary files into the repository it runs in: dst, never src.
	pack := git(append(slices.Clip(env), "GIT_ALTERNATE_OBJECT_DIRECTORIES="+objects),
		"pack-objects", "--quiet", "--revs", "--window=0", "--delta-base-offset",
		filepath.Join(dst, ".git", "objects", "pack", "pack"))
	pack.Stdin = strings.NewReader(strings.Join(roots, "\n") + "\n")
	if err := pack.Run(); err != nil {
		return errors.Join(ctx.Err(), fmt.Errorf("copy pinned history: %w", err))
	}
	// The source is out of reach now: the history must be whole without it.
	if err := git(env, append([]string{"rev-list", "--quiet", "--objects"}, roots...)...).Run(); err != nil {
		return errors.Join(ctx.Err(), fmt.Errorf("verify pinned history: %w", err))
	}
	return nil
}

func gitClonePinnedHistoryContext(ctx context.Context, src, dst, commit string, additional ...string) error {
	if err := GitClonePinnedContext(ctx, src, dst, commit); err != nil {
		return err
	}
	for _, root := range additional {
		if err := GitFetchPinnedContext(ctx, src, dst, root); err != nil {
			return err
		}
	}
	if err := GitRefCommand(ctx, dst, "remote", "remove", "origin").Run(); err != nil {
		return fmt.Errorf("remove pinned history transport: %w", err)
	}
	refs, err := GitRefCommand(ctx, dst, "for-each-ref", "--format=delete %(refname)").Output()
	if err != nil {
		return fmt.Errorf("enumerate pinned history refs: %w", err)
	}
	prune := GitRefCommand(ctx, dst, "update-ref", "--stdin")
	prune.Stdin = bytes.NewReader(refs)
	if err := prune.Run(); err != nil {
		return fmt.Errorf("remove pinned history refs: %w", err)
	}
	return nil
}

func pinnedTransferEnv() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_ALLOW_PROTOCOL=file", "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0", "GIT_LFS_SKIP_SMUDGE=1"}
}

func pinnedSourceView(ctx context.Context, repository string) (*gitView, error) {
	// A cached operational view may reconcile HEAD back to its source. A transport
	// only observes that source, including when an interrupted rebase owns the cache.
	view, err := fsckGitView(ctx, repository)
	if err != nil {
		return nil, fmt.Errorf("open trusted source snapshot: %w", err)
	}
	return view, nil
}

// gitCheckoutNewBranchContext creates a branch at the freshly cloned HEAD without
// checking out files or asking Git to inspect any populated submodule.
func gitCheckoutNewBranchContext(ctx context.Context, repo, branch string) error {
	if err := GitRefCommand(ctx, repo, "branch", branch, "HEAD").Run(); err != nil {
		return err
	}
	return GitRefCommand(ctx, repo, "symbolic-ref", "HEAD", "refs/heads/"+branch).Run()
}

func gitOutputContext(ctx context.Context, dir string, args ...string) (string, error) {
	cmd, err := GitCommand(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", errors.Join(ctx.Err(), err)
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// gitConfigContext reads one key of the repository's OWN config, on the real git dir: the value
// is data coop reads, never something it executes (those come from GlobalGitConfig), and the view
// only carries the allowlisted operational subset.
func gitConfigContext(ctx context.Context, dir, key string) (string, bool, error) {
	raw, err := GitRefCommand(ctx, dir, "config", "--get", key).Output()
	out := strings.TrimSpace(string(raw))
	if err == nil {
		return out, true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return "", false, nil
	}
	return "", false, err
}

// ResignReflogMessage is the reflog message of Coop's host re-signing update, which replaces
// commits with signed copies of the same trees; a review reads it back to map the old ids.
const ResignReflogMessage = "coop: re-sign commits"

// WantsSigning reports whether you sign commits (commit.gpgsign=true in your git
// config), so a fork's unsigned box commits can be signed with your key on land.
func WantsSigning() bool {
	// Read from your GLOBAL config, never the agent-writable repo: a poisoned repo could otherwise
	// force signing on so its planted gpg.program runs — and your signing preference is global anyway.
	return GlobalGitConfig("--bool", "--get", "commit.gpgsign") == "true"
}

// TrustedSignArgs returns the -c flags to sign the rebased commits with the host's key, every
// value read from your GLOBAL git config so neither the fork NOR the agent-writable parent repo can
// point gpg.program at a planted binary. They are appended after GitHardening — which turns signing
// off by default — so these re-enable it with vetted values. The program key tracks gpg.format
// (openpgp/ssh/x509).
func TrustedSignArgs() []string {
	// Blank identity selection first so an agent-writable local config cannot choose a key or
	// execute gpg.ssh.defaultKeyCommand. Trusted global values, when present, are appended last.
	args := []string{
		"-c", "commit.gpgsign=true",
		"-c", "user.signingkey=",
		"-c", "gpg.ssh.defaultKeyCommand=",
	}
	format := GlobalGitConfig("--get", "gpg.format")
	progKey, def := "gpg.program", "gpg"
	switch format {
	case "ssh":
		progKey, def = "gpg.ssh.program", "ssh-keygen"
	case "x509":
		progKey, def = "gpg.x509.program", "gpgsm"
	}
	if format != "" {
		args = append(args, "-c", "gpg.format="+format)
	}
	prog := GlobalGitConfig("--get", progKey)
	if prog == "" {
		prog = def // git's built-in default — set explicitly so the hardening's "=false" loses
	}
	args = append(args, "-c", progKey+"="+prog)
	if key := GlobalGitConfig("--get", "user.signingkey"); key != "" {
		args = append(args, "-c", "user.signingkey="+key)
	} else if format == "ssh" {
		if command := GlobalGitConfig("--get", "gpg.ssh.defaultKeyCommand"); command != "" {
			args = append(args, "-c", "gpg.ssh.defaultKeyCommand="+command)
		}
	}
	return args
}
