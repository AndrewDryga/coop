package preset

import (
	"strconv"
	"strings"

	agents "github.com/AndrewDryga/coop/internal/agent"
)

// DelegateWrapperPath is where coop mounts the coop-delegate script inside the box —
// on PATH, beside coop-consult, so the lead invokes it as a bare `coop-delegate`.
const DelegateWrapperPath = "/usr/local/bin/coop-delegate"

// DelegateDepthEnv marks a provider process launched by coop-delegate. The wrapper rejects another
// delegate call while it is set, bounding write-capable delegation to one level.
const DelegateDepthEnv = "COOP_DELEGATE_DEPTH"

const (
	delegateStreamLimitBytes = 1 << 20
	delegatePromptLimitBytes = 96 << 10
	delegateSnapshotBlocks   = 64 << 10
)

// EnvKey renders a role name as the env-var infix the wrapper resolves:
// role "fast" → COOP_DELEGATE_FAST_TARGETS / _CONTRACT.
func EnvKey(role string) string {
	return strings.ToUpper(strings.ReplaceAll(role, "-", "_"))
}

// delegateArm renders one `<name>) <body> ;;` write-capable dispatch arm.
func delegateArm(name, body string) string {
	return name + ") run_delegate_with_usage " + name + " " + body + " ;;\n"
}

// DelegateWrapper is the `coop-delegate` script coop mounts when a preset declares a
// mode: delegate role. It runs the role's configured agent WRITE-CAPABLE against the
// shared worktree, with the role's contract prepended to the prompt, and enforces the
// guarantees the host can't watch from outside the box:
//   - commit: never — HEAD, refs, and reflogs are recorded before and after; if the
//     delegate mutates history, the wrapper exits non-zero and leaves the evidence. Another
//     linked worktree's HEAD and checked-out branch are left out: its commits are not the
//     delegate's.
//   - concurrent: never — a kernel flock serializes delegate runs; a second call waits
//     for the bounded lock deadline.
//   - one level — a delegate child receives COOP_DELEGATE_DEPTH=1, and another wrapper
//     invocation fails before reading input or acquiring the serialization lock.
//
// The role's target ladder/contract come from COOP_DELEGATE_<ROLE>_* env vars exported
// by host coop (see box.Run), so the wrapper needs no YAML parser in the box. These
// are coordination guarantees for leads that route through the wrapper — not an OS
// permission layer.
//
// The per-agent write-capable dispatch comes from each adapter's DelegateExec, so adding
// a provider needs no edit here.
func DelegateWrapper() string { return renderDelegate(registeredDelegates()) }

// delegateInput is the narrow slice of an Agent the delegate generator needs — so a drift
// test can pass a fake future agent without the whole Agent interface.
type delegateInput interface {
	Name() string
	DelegateExec() string
	UsagePrelude() string
}

func registeredDelegates() []delegateInput {
	names := agents.Names() // sorted → deterministic script
	out := make([]delegateInput, 0, len(names))
	for _, n := range names {
		if a, ok := agents.Get(n); ok {
			out = append(out, a)
		}
	}
	return out
}

func renderDelegate(as []delegateInput) string {
	var arms strings.Builder
	names := make([]string, 0, len(as))
	for _, a := range as {
		names = append(names, a.Name())
		arms.WriteString(delegateArm(a.Name(), a.DelegateExec()))
	}
	wrapper := strings.NewReplacer(
		"@@STREAM_LIMIT@@", strconv.Itoa(delegateStreamLimitBytes),
		"@@PROMPT_LIMIT@@", strconv.Itoa(delegatePromptLimitBytes),
		"@@SNAPSHOT_BLOCKS@@", strconv.Itoa(delegateSnapshotBlocks),
		"@@PRELUDES@@", delegatePreludes(as),
	).Replace(delegateWrapperTmpl)
	wrapper = strings.Replace(wrapper, "@@RATE_LIMIT@@\n", agents.ShellRateLimitDetector(), 1)
	wrapper = strings.Replace(wrapper, "@@ROLE_HEALTH@@\n", agents.RoleHealthShell(), 1)
	wrapper = strings.Replace(wrapper, "@@AGENTS@@\n", strings.Join(names, "|")+") ;;\n", 1)
	return strings.Replace(wrapper, "@@ARMS@@\n", arms.String(), 1)
}

func delegatePreludes(as []delegateInput) string {
	seen := map[string]bool{}
	var out []string
	for _, a := range as {
		if prelude := a.UsagePrelude(); prelude != "" && !seen[prelude] {
			seen[prelude] = true
			out = append(out, prelude)
		}
	}
	return strings.Join(out, "\n")
}

const delegateWrapperTmpl = `#!/bin/sh
# coop-delegate — give a preset role a task that may edit files
# Generated and mounted by coop from the active preset; do not edit.
#
# Usage:
#   coop-delegate <role> [<prompt>]
#
# EXAMPLE
#   coop-delegate <role> "Add tests for the changed parser."
#
#   Omit the prompt argument to read it from stdin.
#   The role must use mode: delegate in the active preset.
#
# AFTER THE TASK
#   Review the changes, run the project's checks, and commit them yourself.
#   Delegates do not commit and run one at a time.
#
# LIMITS
#   COOP_DELEGATE_TIMEOUT sets the timeout in whole seconds, from 1 to 86400.
#
# A role target ladder advances only after a proven non-zero rate-limit failure, and only while the
# Git/filesystem snapshot and Git history remain unchanged.
set -u
umask 077
# A delegate is its own client, so it runs on the PATH the box started with (coop-entry), not the
# lead's: Codex prepends its vendored rg, which another client may refuse as untrusted.
PATH=${COOP_BOX_PATH:-$PATH}
delegate_stream_limit=@@STREAM_LIMIT@@
delegate_prompt_limit=@@PROMPT_LIMIT@@
delegate_snapshot_blocks=@@SNAPSHOT_BLOCKS@@
delegate_timeout=${COOP_DELEGATE_TIMEOUT:-1800}
case "$delegate_timeout" in '' | *[!0-9]*) echo "coop-delegate: COOP_DELEGATE_TIMEOUT must be whole seconds" >&2; exit 2 ;; esac
[ "$delegate_timeout" -ge 1 ] && [ "$delegate_timeout" -le 86400 ] || {
	echo "coop-delegate: COOP_DELEGATE_TIMEOUT must be within 1..86400 seconds" >&2
	exit 2
}

die() { echo "coop-delegate: $1" >&2; exit 2; }
case "${COOP_DELEGATE_DEPTH:-0}" in
'' | 0) ;;
*) die "recursive delegation is not allowed — return the work to the lead" ;;
esac
COOP_DELEGATE_DEPTH=1
export COOP_DELEGATE_DEPTH
[ "$#" -ge 1 ] || die "usage: coop-delegate <role> [<prompt>]"
role=$1
shift
case "$role" in
'' | *[!a-z0-9-]*) die "invalid role name: $role" ;;
esac
key=$(printf '%s' "$role" | tr 'a-z-' 'A-Z_')
eval "targets=\${COOP_DELEGATE_${key}_TARGETS:-}"
eval "contract=\${COOP_DELEGATE_${key}_CONTRACT:-}"
[ -n "$targets" ] || die "unknown delegate role: $role (delegate roles come from the preset's mode: delegate entries)"

@@ROLE_HEALTH@@
coop_peer_begin "$role"
attempt_dir=${TMPDIR:-/tmp}/coop-delegate-${key}-$$
mkdir "$attempt_dir" || die "cannot create attempt directory: $attempt_dir"
active_pid_file=$attempt_dir/active-pid

terminate_active() {
	[ -f "$active_pid_file" ] || return 0
	pid=$(cat "$active_pid_file" 2>/dev/null || :)
	case "$pid" in '' | *[!0-9]*) rm -f "$active_pid_file"; return 0 ;; esac
	kill -TERM "-$pid" 2>/dev/null || :
	sleep 1
	kill -KILL "-$pid" 2>/dev/null || :
	rm -f "$active_pid_file"
}

cleanup() {
	trap - EXIT INT TERM
	terminate_active
	rm -rf "$attempt_dir"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

question_file=$attempt_dir/question
if [ "$#" -gt 0 ]; then
	printf '%s' "$*" >"$question_file" || die "cannot capture delegate prompt"
else
	head -c $((delegate_prompt_limit + 1)) >"$question_file" || die "cannot read delegate prompt"
fi
question_bytes=$(wc -c <"$question_file" | tr -d '[:space:]')
case "$question_bytes" in '' | *[!0-9]*) die "cannot measure delegate prompt" ;; esac
[ "$question_bytes" -le "$delegate_prompt_limit" ] || die "prompt exceeds ${delegate_prompt_limit} bytes; send a smaller self-contained task"
[ "$question_bytes" -gt 0 ] || die "empty prompt — pass it as an argument or on stdin"

prompt_file=$attempt_dir/prompt
if [ -n "$contract" ]; then
	[ -r "$contract" ] || die "delegate contract is unreadable: $contract"
	contract_file=$attempt_dir/contract
	head -c $((delegate_prompt_limit + 1)) "$contract" >"$contract_file" || die "cannot read delegate contract"
	contract_bytes=$(wc -c <"$contract_file" | tr -d '[:space:]')
	case "$contract_bytes" in '' | *[!0-9]*) die "cannot measure delegate contract" ;; esac
	[ "$contract_bytes" -le "$delegate_prompt_limit" ] || die "delegate contract exceeds ${delegate_prompt_limit} bytes"
	{
		cat "$contract_file"
		printf '\n\n---\n\nYour task:\n\n'
		cat "$question_file"
	} >"$prompt_file" || die "cannot construct delegate prompt"
else
	cp "$question_file" "$prompt_file" || die "cannot construct delegate prompt"
fi
prompt_bytes=$(wc -c <"$prompt_file" | tr -d '[:space:]')
case "$prompt_bytes" in '' | *[!0-9]*) die "cannot measure constructed delegate prompt" ;; esac
[ "$prompt_bytes" -le "$delegate_prompt_limit" ] || die "constructed prompt exceeds ${delegate_prompt_limit} bytes; shorten the role contract or task"
prompt=$(cat "$prompt_file")
# The prompt is captured; detach stdin so a backgrounded delegate cannot block on it.
exec </dev/null

@@RATE_LIMIT@@
@@PRELUDES@@

load_target() {
	target=$1
	client=${target%%@*}
	COOP_CODEX_SLOT=
	if [ "$client" != "$target" ]; then COOP_CODEX_SLOT=${target##*@}; fi
	export COOP_CODEX_SLOT
	effort=
	case "$client" in
	*/*) effort=${client##*/} ;;
	esac
	head=${client%%/*}
	model=
	case "$head" in
	*:*) agent=${head%%:*}; model=${head#*:} ;;
	*) agent=$head ;;
	esac
}

# A tracked file this box hides reads as modified although nothing changed it. co:op names those
# paths in COOP_HIDDEN_TRACKED, one on a line, and the status leaves out exactly them: any other
# line still stops a fallback, and so does a status that fails.
tree_status() {
	(
		set -- ':(top)'
		while IFS= read -r hidden; do
			[ -z "$hidden" ] || set -- "$@" ":(top,exclude,literal)$hidden"
		done <<COOP_HIDDEN_TRACKED_LIST
${COOP_HIDDEN_TRACKED:-}
COOP_HIDDEN_TRACKED_LIST
		git status --porcelain --untracked-files=all -- "$@"
	)
}

# .agent/runs is co:op's run ledger, which this wrapper and the run itself append to while a delegate
# works: bookkeeping, never the delegate's change, so it must not stop a fallback.
#
# A tracked file the box hides cannot be read in some boxes, and no delegate can change it, so
# the paths co:op names in COOP_HIDDEN_TRACKED are left out. A name tar would read as a pattern is
# kept: where it cannot be read the snapshot fails, and the fallback stops.
snapshot_tree() {
	(
		ulimit -f "$delegate_snapshot_blocks" || exit 1
		snapshot=$1
		set -- --exclude='./.git' --exclude='./.git/*' --exclude='./.agent/runs' --exclude='./.agent/runs/*'
		while IFS= read -r hidden; do
			case $hidden in
			'' | *[*?[\\]*) ;;
			*) set -- "$@" "--exclude=./$hidden" ;;
			esac
		done <<COOP_HIDDEN_TRACKED_LIST
${COOP_HIDDEN_TRACKED:-}
COOP_HIDDEN_TRACKED_LIST
		timeout -k 30 30 tar "$@" -cf "$snapshot" . 2>/dev/null
	)
}

# Linked worktrees of one repository share its refs and reflogs, so a commit in another worktree
# while the delegate works shows up here too: in that worktree's HEAD reflog (worktrees/<id>/HEAD,
# or main-worktree/HEAD from a linked one) and in the branch it has checked out. Nothing here can
# tell who moved those, so both are left out: a delegate that commits in another worktree, or moves
# a branch checked out there with update-ref, is no longer caught. This worktree's HEAD and branch,
# every other ref, and their reflogs are still compared. The reflog is read before the refs, so a
# worktree added between the two reads is left out of both. Another worktree that switches branch,
# or detaches for a rebase or bisect, during the run still refuses the delegate.
snapshot_history() {
	own_branch=$(git symbolic-ref -q HEAD 2>/dev/null)
	case $? in 0 | 1) ;; *) return 1 ;; esac
	git reflog --all --format='%H %gD %gs' >"$1-all-reflog" 2>/dev/null || return 1
	git for-each-ref --sort=refname \
		--format='%(if)%(worktreepath)%(then)+%(else)-%(end) %(refname) %(objectname) %(*objectname)' \
		>"$1-all-refs" 2>/dev/null || return 1
	awk -v own="$own_branch" '$1 == "-" || $2 == own { print substr($0, 3) }' "$1-all-refs" >"$1-refs" || return 1
	awk -v own="$own_branch" '$1 == "+" && $2 != own { print $2 }' "$1-all-refs" >"$1-elsewhere" || return 1
	awk -v elsewhere="$1-elsewhere" '
		BEGIN { while ((getline ref <elsewhere) > 0) skip[ref] = 1 }
		{ ref = substr($2, 1, index($2, "@{") - 1) }
		ref ~ /^(main-worktree|worktrees)\// || (ref in skip) { next }
		{ print }
	' "$1-all-reflog" >"$1-reflog"
}

lock_file_safe() {
	f=$1
	[ ! -L "$f" ] && [ -f "$f" ] || die "unsafe delegate lock: $f"
	links=$(stat -c %h "$f" 2>/dev/null || stat -f %l "$f" 2>/dev/null || :)
	case "$links" in 1) ;; *) die "delegate lock must have one hardlink: $f" ;; esac
	permissions=$(stat -c %a "$f" 2>/dev/null || stat -f %Lp "$f" 2>/dev/null || :)
	case "$permissions" in 600) ;; *) die "delegate lock must be mode 0600: $f" ;; esac
}

run_delegate() {
	setsid timeout -k 30 "$delegate_timeout" "$@" &
	pid=$!
	if ! printf '%s\n' "$pid" >"$active_pid_file"; then
		kill -TERM "-$pid" 2>/dev/null || :
		sleep 1
		kill -KILL "-$pid" 2>/dev/null || :
		wait "$pid" 2>/dev/null || :
		return 125
	fi
	wait "$pid"
	st=$?
	# A provider that exits while leaving a writer behind would otherwise hold output open and let
	# work continue after the serialization lock is released.
	if kill -0 "-$pid" 2>/dev/null; then
		kill -TERM "-$pid" 2>/dev/null || :
		sleep 1
		kill -KILL "-$pid" 2>/dev/null || :
		st=125
		echo "[coop-delegate $role: $target left a background process behind — terminated]" >&2
	fi
	rm -f "$active_pid_file"
	return "$st"
}

bounded_capture() {
	destination=$1
	overflow=$2
	chunk=$3
	: >"$destination"
	rm -f "$overflow" "$chunk"
	total=0
	while [ "$total" -lt "$delegate_stream_limit" ]; do
		remaining=$((delegate_stream_limit - total))
		block=65536
		if [ "$remaining" -lt "$block" ]; then block=$remaining; fi
		dd bs="$block" count=1 of="$chunk" 2>/dev/null || return 1
		got=$(wc -c <"$chunk" | tr -d '[:space:]')
		case "$got" in '' | *[!0-9]*) got=0 ;; esac
		[ "$got" -gt 0 ] || break
		cat "$chunk" >>"$destination" || return 1
		cat "$chunk" || return 1
		total=$((total + got))
	done
	if [ "$total" -ge "$delegate_stream_limit" ]; then
		dd bs=1 count=1 of="$chunk" 2>/dev/null || return 1
		got=$(wc -c <"$chunk" | tr -d '[:space:]')
		case "$got" in '' | *[!0-9]*) got=0 ;; esac
		if [ "$got" -gt 0 ]; then
			: >"$overflow" || return 1
			cat >/dev/null || return 1
		fi
	fi
	rm -f "$chunk" || return 1
}

# By now the provider pipeline has ended, so every writer the wrapper owns has closed the capture's
# FIFO and the reader is owed its EOF. macOS can lose it: when the last writer closes just as the
# reader goes back to read() for more, the kernel's wakeup finds nobody asleep yet, and the reader
# then sleeps on a FIFO with no writer left, so a provider that answered and exited 0 could hang the
# delegate. Opening the FIFO read-write never blocks, and closing it is a fresh last close that hands
# the reader its EOF. It cannot fake one: while a real writer is still open, ours is not last, so
# output from a writer outside the provider's process group is still waited for, without a bound.
# The loop follows the capture process, as the plain wait did, so a capture that dies without a
# status cannot keep it spinning. true rather than the colon builtin: a redirect that fails on a
# special builtin ends a dash script.
await_capture() {
	capture_pid=$1
	capture_pipe=$2
	while kill -0 "$capture_pid" 2>/dev/null; do
		[ -p "$capture_pipe" ] && true <>"$capture_pipe"
		sleep 0.1
	done
	wait "$capture_pid" 2>/dev/null || :
}

run_delegate_with_usage() {
	provider=$1
	shift
	raw=$attempt_dir/provider-stdout-$index
	decoded=$attempt_dir/provider-decoded-$index
	diagnostics=$attempt_dir/provider-stderr-$index
	diagnostics_overflow=$attempt_dir/provider-stderr-overflow-$index
	raw_capture_status=$attempt_dir/provider-stdout-capture-status-$index
	diagnostics_capture_status=$attempt_dir/provider-stderr-capture-status-$index
	provider_status=$attempt_dir/provider-status-$index
	decode_status=$attempt_dir/provider-decode-status-$index
	raw_pipe=$attempt_dir/provider-stdout-pipe-$index
	diagnostics_pipe=$attempt_dir/provider-stderr-pipe-$index
	mkfifo "$raw_pipe" "$diagnostics_pipe" || return 1
	{
		cat >"$raw"
		printf '%s\n' "$?" >"$raw_capture_status"
	} <"$raw_pipe" &
	raw_capture_pid=$!
	{
		bounded_capture "$diagnostics" "$diagnostics_overflow" "$attempt_dir/provider-stderr-chunk-$index"
		printf '%s\n' "$?" >"$diagnostics_capture_status"
	} <"$diagnostics_pipe" &
	diagnostics_capture_pid=$!
	{
		run_delegate "$@"
		printf '%s\n' "$?" >"$provider_status"
	} 2>"$diagnostics_pipe" | tee "$raw_pipe" | {
		if command -v "${provider}_delegate_text" >/dev/null 2>&1; then
			"${provider}_delegate_text" 2>/dev/null
			decode_result=$?
			# Keep tee's reader open when a malformed stream makes the decoder quit early.
			# Otherwise later provider output can be lost from the raw fallback too.
			if [ "$decode_result" -ne 0 ]; then cat >/dev/null; fi
			printf '%s\n' "$decode_result" >"$decode_status"
		else
			cat
			printf '%s\n' "$?" >"$decode_status"
		fi
	} | tee "$decoded"
	await_capture "$raw_capture_pid" "$raw_pipe"
	await_capture "$diagnostics_capture_pid" "$diagnostics_pipe"
	rm -f "$raw_pipe" "$diagnostics_pipe"
	st=$(cat "$provider_status" 2>/dev/null || printf 1)
	decoded_ok=$(cat "$decode_status" 2>/dev/null || printf 1)
	raw_captured=$(cat "$raw_capture_status" 2>/dev/null || printf 1)
	diagnostics_captured=$(cat "$diagnostics_capture_status" 2>/dev/null || printf 1)
	case "$st:$decoded_ok:$raw_captured:$diagnostics_captured" in
	*[!0-9:]*) st=1; decoded_ok=1; raw_captured=1; diagnostics_captured=1 ;;
	esac
	if [ "$raw_captured" -ne 0 ] || [ "$diagnostics_captured" -ne 0 ]; then
		echo "[coop-delegate $role: failed to capture bounded provider output]" >&2
		return 1
	fi
	# A client's JSON events carry every command's output, so a long task passes the limit without
	# saying much. The limit is for what the lead reads: the decoded reply, bounded by the caller, and
	# stdout that decoded to nothing, which would be shown as it is.
	raw_bytes=$(wc -c <"$raw" | tr -d '[:space:]')
	if [ -f "$diagnostics_overflow" ] ||
		{ { [ "$decoded_ok" -ne 0 ] || [ ! -s "$decoded" ]; } && [ "$raw_bytes" -gt "$delegate_stream_limit" ]; }; then
		: >"$overflow"
		echo "[coop-delegate $role: provider output exceeded ${delegate_stream_limit} bytes]" >&2
		return 1
	fi
	if [ "$st" -ne 0 ]; then
		return "$st"
	fi
	if [ "$decoded_ok" -ne 0 ] || [ ! -s "$decoded" ]; then
		# Unknown adapters still emit ordinary text. A malformed native stream remains visible
		# for diagnosis, even if the decoder printed only part of it; neither gets guessed usage.
		cat "$raw"
		return 0
	fi
	if command -v "${provider}_text" >/dev/null 2>&1 && "${provider}_text" <"$raw" >/dev/null 2>&1 &&
		command -v "${provider}_peer_row" >/dev/null 2>&1; then
		"${provider}_peer_row" "$role" "$model" delegate "$target" <"$raw" || true
	fi
}

# Split only host-validated target tokens. Their grammar forbids whitespace and globs.
set -f
# shellcheck disable=SC2086
set -- $targets
total=$#
[ "$total" -gt 0 ] || die "delegate role $role has an empty target ladder"
available_targets=
for target do
	load_target "$target"
	case "$agent" in
@@AGENTS@@
	*) die "role $role names unknown agent: $agent" ;;
	esac
	case " ${COOP_PRIMARY:-} ${COOP_PEERS:-} " in
*" $agent "*) available_targets="$available_targets $target" ;;
	*) echo "[coop-delegate $role: skipping $target — provider credentials are not mounted]" >&2 ;;
	esac
done
targets=${available_targets# }
# shellcheck disable=SC2086
set -- $targets
total=$#
[ "$total" -gt 0 ] || die "delegate role $role has no target with mounted credentials"

# concurrent: never. The co:op image guarantees util-linux flock, whose kernel ownership cannot
# strand later delegates after an unclean process exit. A custom image missing it fails loudly.
command -v flock >/dev/null 2>&1 || die "flock is required for crash-safe delegate serialization"
command -v setsid >/dev/null 2>&1 || die "setsid is required for bounded delegate process cleanup"
command -v timeout >/dev/null 2>&1 || die "timeout is required for bounded delegate execution"
lock=${COOP_DELEGATE_LOCK:-${TMPDIR:-/tmp}/coop-delegate.lock}
[ ! -L "$lock" ] || die "unsafe delegate lock: $lock"
if [ ! -e "$lock" ]; then (set -C; : >"$lock") 2>/dev/null || :; fi
lock_file_safe "$lock"
exec 8<>"$lock" || die "cannot open delegate lock: $lock"
lock_file_safe "$lock"
# fstat on the descriptor, never a /dev/fd lookup, which macOS fails now and then under load.
lock_path_identity=$(stat -c 'gnu:%d:%i' "$lock" 2>/dev/null || stat -f 'bsd:%i' "$lock" 2>/dev/null || :)
lock_fd_identity=$(stat -c 'gnu:%d:%i' - <&8 2>/dev/null || stat -f 'bsd:%i' <&8 2>/dev/null || :)
[ -n "$lock_path_identity" ] && [ "$lock_path_identity" = "$lock_fd_identity" ] || die "delegate lock changed while opening: $lock"
lock_limit=$(((delegate_timeout + 35) * total + 5))
flock -w "$lock_limit" 8 || die "timed out waiting for another delegate to finish"

before=$(git rev-parse --verify 'HEAD^{commit}' 2>/dev/null) || die "cannot verify Git HEAD before delegate dispatch"
log_updates=$(git config --bool core.logAllRefUpdates 2>/dev/null || :)
[ "$log_updates" != false ] || die "Git reflogs are disabled; commit: never cannot be verified"
reflog_head=$(git rev-parse --verify 'HEAD@{0}^{commit}' 2>/dev/null) || die "cannot verify the Git HEAD reflog before delegate dispatch"
[ "$reflog_head" = "$before" ] || die "Git HEAD and its reflog disagree before delegate dispatch"
snapshot_history "$attempt_dir/before" || die "cannot verify Git refs and reflogs before delegate dispatch"
baseline_state=unknown
if [ "$total" -gt 1 ]; then
	if baseline_status=$(tree_status 2>/dev/null); then
		if [ -n "$baseline_status" ]; then
			baseline_state=dirty
		elif snapshot_tree "$attempt_dir/tree-before.tar"; then
			baseline_state=clean
		fi
	fi
fi

index=0
for target do
	index=$((index + 1))
	load_target "$target"
	if coop_role_quarantined "$target"; then
		echo "[coop-delegate $role: skipping $target — this exact target already failed permanently in this run]" >&2
		continue
	fi
	out=$attempt_dir/output-$index
	status=$attempt_dir/status-$index
	overflow=$attempt_dir/output-overflow-$index
	capture_status=$attempt_dir/capture-status-$index
	chunk=$attempt_dir/output-chunk-$index
	# The provider arm runs in a child so an adapter exit cannot skip recording
	# its status. The bounded drain keeps initial output live and preserves it for proof. The
	# provider subtree retains flock FD 8 until all writers exit; the capture child closes it.
	{
		(
			case "$agent" in
@@ARMS@@
			*) exit 2 ;;
			esac
		)
		printf '%s\n' "$?" >"$status"
	} 2>&1 | {
		bounded_capture "$out" "$overflow" "$chunk"
		printf '%s\n' "$?" >"$capture_status"
	} 8>&-
	st=$(cat "$status" 2>/dev/null || printf 1)
	case "$st" in '' | *[!0-9]*) st=1 ;; esac
	captured=$(cat "$capture_status" 2>/dev/null || printf 1)
	case "$captured" in '' | *[!0-9]*) captured=1 ;; esac
	after=$(git rev-parse --verify 'HEAD^{commit}' 2>/dev/null) || {
		echo "coop-delegate: $role changed or removed Git HEAD despite commit: never — inspect the repository and own the history" >&2
		exit 3
	}
	if ! snapshot_history "$attempt_dir/after"; then
		echo "coop-delegate: $role left Git history unverifiable despite commit: never — inspect the repository and own the history" >&2
		exit 3
	fi

	if [ "$before" != "$after" ]; then
		echo "coop-delegate: $role COMMITTED ($before -> $after) despite commit: never — inspect 'git log', decide what to keep, and own the history" >&2
		exit 3
	fi
	if ! cmp -s "$attempt_dir/before-refs" "$attempt_dir/after-refs" ||
		! cmp -s "$attempt_dir/before-reflog" "$attempt_dir/after-reflog"; then
		echo "coop-delegate: $role changed Git history or refs despite commit: never — inspect 'git log' and 'git reflog', decide what to keep, and own the history" >&2
		exit 3
	fi
	if [ "$captured" -ne 0 ]; then
		coop_role_health "$role" delegate "$agent" "$model" "$target" failed 1 false "failed to capture bounded provider output"
		echo "[coop-delegate $role: failed to capture bounded provider output — fallback stopped]" >&2
		exit 1
	fi
	if [ -f "$overflow" ]; then
		coop_role_health "$role" delegate "$agent" "$model" "$target" failed 1 false "provider output exceeded its bound"
		echo "[coop-delegate $role: output exceeded ${delegate_stream_limit} bytes — partial output was shown and fallback stopped]" >&2
		exit 1
	fi
	if [ "$st" -eq 0 ]; then
		coop_role_health "$role" delegate "$agent" "$model" "$target" success 1 false ""
		# The delegate's own reply is above; this line only reports that the command returned,
		# on the agent that actually ran. It claims nothing about what changed or whether it
		# passed — the lead's review/gate/commit duties are in the generated contract, not
		# repeated after every invocation.
		echo "[coop-delegate $role: finished on $target]"
		exit 0
	fi
	failure_cause=$(coop_failure_cause "$out")
	# A target that could not start, or whose login its provider refused, fails the same way on
	# every call: it is recorded as permanently failed, so later calls in this run skip it, and
	# handed on like a rate limit. A refused login is read from the client's own error, never from
	# the reply, which may quote anything (see coop_client_errors).
	permanent=false
	case "$st" in 126|127) permanent=true ;; esac
	if coop_login_rejected "$agent" "$attempt_dir/provider-stderr-$index" "$attempt_dir/provider-stdout-$index"; then
		permanent=true
	fi
	coop_role_health "$role" delegate "$agent" "$model" "$target" failed 1 "$permanent" "$failure_cause"
	case "$st" in
	124|125|137)
		echo "[coop-delegate $role: bounded execution failed on $target (exit $st) — fallback stopped]" >&2
		exit "$st"
		;;
	esac
	if [ "$permanent" = true ]; then
		why="failed permanently"
	elif coop_rate_limited "$out"; then
		why="was rate limited"
	else
		why=
	fi
	if [ -z "$why" ] || [ "$index" -ge "$total" ]; then
		echo "[coop-delegate $role: FAILED on $target (exit $st) — read its output above before retrying]" >&2
		exit "$st"
	fi
	if [ "$baseline_state" = dirty ]; then
		echo "[coop-delegate $role: $target $why, but fallback is unsafe because the worktree was already dirty; inspect it before retrying]" >&2
		exit "$st"
	fi
	if [ "$baseline_state" != clean ]; then
		echo "[coop-delegate $role: $target $why, but fallback stopped because the initial Git status or filesystem snapshot could not be verified (snapshot size/time bounds apply)]" >&2
		exit "$st"
	fi
	if ! post_status=$(tree_status 2>/dev/null); then
		echo "[coop-delegate $role: $target $why, but fallback stopped because Git status failed]" >&2
		exit "$st"
	fi
	if [ -n "$post_status" ]; then
		echo "[coop-delegate $role: $target $why after changing the worktree; fallback stopped — inspect 'git diff' before retrying]" >&2
		exit "$st"
	fi
	if ! snapshot_tree "$attempt_dir/tree-after.tar"; then
		echo "[coop-delegate $role: $target $why, but fallback stopped because the final Git/filesystem snapshot exceeded its size/time bound or could not be read]" >&2
		exit "$st"
	fi
	if ! cmp -s "$attempt_dir/tree-before.tar" "$attempt_dir/tree-after.tar"; then
		echo "[coop-delegate $role: $target $why after changing ignored files; fallback stopped — inspect the worktree before retrying]" >&2
		exit "$st"
	fi
	echo "[coop-delegate $role: $target ${why#was } — trying fallback $((index + 1))/$total]" >&2
done
# Only a skipped last target ends the loop: nothing ran this call, so it must not read as done.
echo "[coop-delegate $role: no usable target left — the remaining targets already failed permanently in this run]" >&2
exit 1
`
