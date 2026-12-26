package box

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/forkspace"
)

// prepareCommitMsgHook stamps the two trailers a box commit must carry, from git config values the
// box gitconfig sets (so the script itself is static): coop.trailer replaces the agent CLI's machine
// co-author line, so the commit is attributed to coop and the exact target whichever agent made it;
// coop.task stamps the assigned loop task's Coop-Task binding. Review rework leaves coop.task unset:
// the task's binding is already in history, so its one repair commit must stay unbound.
//
// The task stamp exists because a loop iteration's completion is REJECTED outright when its commit
// carries no parseable Coop-Task trailer: an agent that simply forgets one loses the whole
// iteration, and the trailer-less commit is then invisible to the informed-resume hint, leaving the
// retry on the blind path. Remembering should not be the agent's job.
//
// The two are INDEPENDENT — neither may gate the other, or a run that sets only one silently loses
// it. Both use addIfDifferent, so an agent that wrote the correct trailer itself gets no duplicate
// and --amend stays idempotent (a duplicate binding is itself a rejection cause). Runs even under
// `git commit --no-verify` (that skips commit-msg/pre-commit, NOT prepare-commit-msg), and leaves
// merge/squash messages and any HUMAN Co-authored-by line untouched.
const prepareCommitMsgHook = `#!/bin/sh
case "$2" in
	merge|squash) exit 0 ;;
esac
f="$1"
trailer=$(git config coop.trailer 2>/dev/null || true)
if [ -n "$trailer" ]; then
	# Drop machine co-author lines — the agent CLIs' and any prior coop one (so --amend stays
	# idempotent) — keyed off the vendor name or noreply domain on the Co-authored-by line; a human
	# co-author matches none of these and survives. grep exits 1 when it keeps no line (the message
	# was only machine lines): that is still a result; only an error (2) leaves the message as it was.
	tmp="$f.coop.$$"
	cp -p "$f" "$tmp" && { grep -viE '^Co-authored-by:.*(antigravity|claude|chatgpt|codex|gemini|grok|coop|noreply@(anthropic|openai|google|x\.ai|coop))' "$f" > "$tmp"; [ $? -le 1 ]; } && mv "$tmp" "$f"
	rm -f "$tmp"
fi
task=$(git config coop.task 2>/dev/null || true)
seed="Coop-Task: $task"
if [ -n "$trailer" ]; then
	seed="Co-authored-by: $trailer"
fi
if [ -n "$trailer$task" ]; then
	# Git counts a last paragraph that mixes trailers with other lines — "(cherry picked from commit
	# …)", or prose right above a Signed-off-by — as the trailer block and adds to it, and co:op's
	# audit refuses a Coop-Task in such a paragraph. Start a new paragraph with the first trailer
	# instead, so both parsers read the trailers below. Comments and a commit -v diff are not message.
	tmp="$f.coop.$$"
	cp -p "$f" "$tmp" && awk -v seed="$seed" '
		{ line[NR] = $0 }
		END {
			cut = NR + 1
			for (i = 1; i <= NR; i++) if (line[i] ~ /^# -+ >8 -+$/) { cut = i; break }
			end = 0
			for (i = cut - 1; i >= 1; i--) if (line[i] !~ /^#/ && line[i] !~ /^[ \t]*$/) { end = i; break }
			mixed = 0
			if (end > 0) {
				start = end
				while (start > 1 && line[start - 1] !~ /^[ \t]*$/) start--
				trailers = 0
				for (i = start; i <= end; i++) {
					if (line[i] ~ /^#/) continue
					if (line[i] ~ /^[ \t]/) { if (!trailers) mixed = 1; continue }
					if (index(line[i], ":") == 0) mixed = 1; else trailers = 1
				}
			}
			for (i = 1; i <= NR; i++) { print line[i]; if (mixed && i == end) { print ""; print seed } }
		}' "$f" > "$tmp" && mv "$tmp" "$f"
	rm -f "$tmp"
fi
if [ -n "$trailer" ]; then
	git interpret-trailers --if-exists addIfDifferent --trailer "Co-authored-by: $trailer" --in-place "$f"
fi
if [ -n "$task" ]; then
	git interpret-trailers --if-exists addIfDifferent --trailer "Coop-Task: $task" --in-place "$f"
fi
`

// The box has no ambient ~/.gitconfig of its own, so without this an agent would
// commit with no author and ignore none of the user's global gitignore patterns. We
// mount a curated global config + the user's global gitignore into every Homes run.
const (
	boxGitHooksName  = ".coop-git-hooks"
	boxGitIgnoreName = ".coop-gitignore"
)

// hostGitGlobal reads a value from the host's GLOBAL git config (~/.gitconfig), or
// "" if unset or git is unavailable.
func hostGitGlobal(args ...string) string { return forkspace.GlobalGitConfig(args...) }

// buildGitConfig renders a curated ~/.gitconfig for the box: the given identity
// (omitted when empty) plus signing turned off — the box holds no GPG/SSH key, so a
// global commit.gpgsign=true would make every agent commit fail.
func buildGitConfig(name, email string) string {
	var b strings.Builder
	if name != "" || email != "" {
		b.WriteString("[user]\n")
		if name != "" {
			b.WriteString("\tname = " + name + "\n")
		}
		if email != "" {
			b.WriteString("\temail = " + email + "\n")
		}
	}
	b.WriteString("[commit]\n\tgpgsign = false\n[tag]\n\tgpgsign = false\n")
	return b.String()
}

// gitConfigForBox is buildGitConfig with the host user's global identity, plus the optional coop
// co-author hook, global ignore file, and trailer used inside the box. credentialSecret names the
// API secret whose decoy git sends to github.com (gitHubCredential), or is empty.
func gitConfigForBox(coAuthor, hooksPath, excludesPath, assignedTask string, gitRewrites map[string]string, credentialSecret string) string {
	var b strings.Builder
	b.WriteString(buildGitConfig(hostGitGlobal("user.name"), hostGitGlobal("user.email")))
	if hooksPath != "" || excludesPath != "" {
		b.WriteString("[core]\n")
		if hooksPath != "" {
			b.WriteString("\thooksPath = " + hooksPath + "\n")
		}
		if excludesPath != "" {
			b.WriteString("\texcludesFile = " + excludesPath + "\n")
		}
	}
	// A brokered download's repository, sent to Coop's listener instead of the host the box may not
	// reach. ONE exact url each, so every other repository — including another on the same host —
	// is untouched, and this stays Coop's own configuration, never the operator's.
	for _, repository := range slices.Sorted(maps.Keys(gitRewrites)) {
		b.WriteString("[url \"" + gitRewrites[repository] + "\"]\n\tinsteadOf = " + repository + "\n")
	}
	if credentialSecret != "" {
		b.WriteString(gitHubCredentialSection(credentialSecret))
	}
	if coAuthor != "" || assignedTask != "" {
		b.WriteString("[coop]\n")
		if coAuthor != "" {
			b.WriteString("\ttrailer = " + coAuthor + "\n")
		}
		if assignedTask != "" {
			b.WriteString("\ttask = " + assignedTask + "\n")
		}
	}
	return b.String()
}

// gitHubCredentialSection answers git's credential request for github.com with the box's decoy of
// secret, which the broker swaps inside Basic auth on an approved line: the real token never enters
// the box, and no file is needed. The empty helper first drops any helper an image configured.
// git applies insteadOf before it asks, so a rewritten repository never matches this section.
// secret is a POSIX environment name (project.CheckSecretName), so it is safe in the script.
func gitHubCredentialSection(secret string) string {
	return "[credential \"https://github.com\"]\n\thelper =\n" +
		"\thelper = \"!f() { test \\\"$1\\\" = get || exit 0; echo username=x-access-token; echo \\\"password=$" + secret + "\\\"; }; f\"\n"
}

// boxCommitTrailer is the coop co-author line for a box's commits — attributing coop and the exact
// target that ran (provider:model@account). Empty for a raw/maintenance run (no agent session, no
// attributed commits). The committing agent is the run's lead.
func boxCommitTrailer(cfg *config.Config, spec RunSpec) string {
	agent := runPrimary(spec)
	if agent == "" {
		return ""
	}
	desc := agent
	if m := cfg.ModelFor(agent); m != "" {
		desc += ":" + m
	}
	if p := cfg.ActiveProfile(agent); p != "" {
		desc += "@" + p
	}
	return "coop (" + desc + ") <noreply@coop.dev>"
}

// gitHookDir writes the coop prepare-commit-msg hook (executable) into a fresh temp dir under
// parent, for mounting as the box's core.hooksPath. Empty parent means the system temp dir; a
// filtered run passes the execution's private artifact directory so exact-owned cleanup covers
// every generated mount. The caller cleans it up (tmpDirs).
func gitHookDir(parent string) (string, error) {
	dir, err := os.MkdirTemp(parent, "coop-githooks-")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "prepare-commit-msg"), []byte(prepareCommitMsgHook), 0o755); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// hostGlobalGitignore returns the content of the user's global gitignore
// (forkspace.GlobalGitignorePath: core.excludesfile, else Git's default file), or "" if there is none.
func hostGlobalGitignore() string {
	path := forkspace.GlobalGitignorePath()
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}

// Only Git inside the box sees the image's system settings, the curated
// global file and the launcher's private checkout settings together.
func gitIdentityCommand(spec RunSpec, base string) []string {
	if !spec.Homes || spec.Login || spec.FormatCorrection || len(spec.Cmd) == 0 {
		return spec.Cmd
	}
	if fs := spec.filesystem; fs != nil && fs.workloadExecution != nil {
		if entry := fs.workloadExecution.Entrypoint; len(entry) != 0 && entry[0] != "/usr/local/bin/coop-entry" {
			return spec.Cmd
		}
	} else if !IsManagedBase(spec.Image) && !(IsToolchainImage(spec.Image) && IsManagedBase(base)) {
		// With no image metadata, a custom entrypoint may interpret argv itself.
		return spec.Cmd
	}
	return append([]string{"/bin/sh", "-c", gitIdentityCheck, "coop-git-author"}, spec.Cmd...)
}

// An unreadable config or a slow include is inconclusive. Never delay
// the workload indefinitely, consume its input or print a setting's value.
const gitIdentityCheck = `
check_author() (
	value=$(timeout -k 1 1 git config --get "$1" </dev/null 2>/dev/null)
	case $? in
		0) case $value in *[![:space:]]*) return ;; esac ;;
		1) ;;
		*) return ;;
	esac
	printf '  ⚠ Git has no %s in this checkout. Run git config --local %s "%s"\n' "$1" "$1" "$2" >&2
)
check_author user.name "Your Name"
check_author user.email "you@example.com"
exec "$@"
`
