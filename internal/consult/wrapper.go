package consult

import (
	"sort"
	"strconv"
	"strings"

	agents "github.com/AndrewDryga/coop/internal/agent"
)

// ConsultWrapperPath is where coop mounts the coop-consult script inside the box — on
// PATH, so the lead invokes it as a bare `coop-consult`.
const ConsultWrapperPath = "/usr/local/bin/coop-consult"

const (
	consultPromptLimitBytes  = 512 << 10
	consultContextLimitBytes = 512 << 10
	// linuxArgumentLimitBytes is the size at which Linux refuses to start a program with an argument.
	linuxArgumentLimitBytes = 128 << 10
)

// ConsultWrapper renders the `coop-consult` script coop mounts into every consult-capable
// box. It gives the lead a uniform `coop-consult <peer> --fresh|--continue`
// interface over each registered peer's read-only consult command, hiding the per-agent
// session-id mechanics. Each adapter owns its fresh/resume commands and any stream prelude, so
// provider-specific continuity stays out of this registry-derived wrapper.
// Continuity lets a follow-up turn send only the delta; the first line printed reports
// whether the session continued or started fresh, so the lead can tell when a --continue
// fell back to fresh. The peer stays READ-ONLY throughout.
//
// The per-agent read-only flags come from each adapter's ConsultFresh and ConsultResume.
// The scripted consult matrix checks each executed fresh/resume argv independently.
func ConsultWrapper() string { return renderConsult(registeredConsults()) }

// consultInput is the narrow slice of an Agent the consult generator needs — so a drift
// test can pass a fake 4th agent without implementing the whole Agent interface. Every
// registered agent satisfies it.
type consultInput interface {
	Name() string
	ConsultFresh() string
	ConsultResume() string
	ShellPrelude() string
}

// registeredConsults returns every registered agent as a consultInput, sorted by name for
// a deterministic script.
func registeredConsults() []consultInput {
	names := agents.Names() // already sorted
	out := make([]consultInput, 0, len(names))
	for _, n := range names {
		a, _ := agents.Get(n) // Names is derived from the same registry.
		out = append(out, a)
	}
	return out
}

// caseArm renders one `<name>)\n<body indented one tab>\n\t;;` arm; body lines are
// indented uniformly (each fragment is flush-left).
func caseArm(name, body string) string {
	var b strings.Builder
	b.WriteString(name + ")\n")
	for _, line := range strings.Split(body, "\n") {
		if line == "" {
			b.WriteString("\n")
			continue
		}
		b.WriteString("\t" + line + "\n")
	}
	b.WriteString("\t;;\n")
	return b.String()
}

// preludes collects every agent's ShellPrelude (deduped, in order) — helper functions the
// case arms rely on, emitted once before the dispatch (codex's codex_text filter).
func preludes(as []consultInput) string {
	seen := map[string]bool{}
	var out []string
	for _, a := range as {
		if p := a.ShellPrelude(); p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return strings.Join(out, "\n")
}

func renderConsult(as []consultInput) string {
	names := make([]string, len(as))
	var fresh, resume strings.Builder
	for i, a := range as {
		names[i] = a.Name()
		fresh.WriteString(caseArm(a.Name(), a.ConsultFresh()))
		resume.WriteString(caseArm(a.Name(), a.ConsultResume()))
	}
	sort.Strings(names)
	peerAlt := strings.Join(names, " | ")
	peerList := strings.Join(names, "|")
	// The guidance's examples name a target this run actually has, so an agent never copies one
	// that does not exist here. A run with no peers or roles keeps the slot readable.
	example := "<peer|role>"
	if len(names) > 0 {
		example = names[0]
	}

	var b strings.Builder
	b.WriteString(`#!/bin/sh
# coop-consult — ask a peer or preset role for read-only advice
# Generated and mounted by coop; do not edit.
#
# Usage:
#   coop-consult <peer|role> --fresh [<prompt>]
#   coop-consult <peer|role> --continue [<prompt>]
#
# OPTIONS
#   --fresh     start a new conversation
#   --continue  continue the previous conversation
#
# EXAMPLES
#   coop-consult ` + example + ` --fresh "Review this plan."
#   coop-consult ` + example + ` --continue "Does the revised plan address your concern?"
#
#   Omit the prompt argument to read it from stdin.
#   Use a peer or role configured for this run: ` + peerList + `.
#
# LIMITS
#   COOP_CONSULT_TIMEOUT sets the timeout in whole seconds; 0 means unlimited.
#   COOP_CONSULT_STREAM_LIMIT sets the output limit in bytes; 0 means unlimited.
#
# A preset CONSULT ROLE is addressed by its ROLE name. Its COOP_CONSULT_<ROLE>_TARGETS value is an ordered fallback ladder; each target
# remains READ-ONLY. --fresh starts at rung one. --continue resumes the successful rung and, if
# that provider is now rate limited, starts the next provider fresh. A rung that fails for another
# reason is retried once fresh before the next rung.
# Nothing is bounded by default: a working model is left to work, because killing one costs the
# whole answer AND the retry that follows. A consult that outlives the provider that asked is reaped
# by the box's descendant drain (descendantTimeout in internal/box/supervisor/main.go) as soon as
# the provider exits, so it never holds a finished box open.

# Mark this whole tree, this shell included, as coop's OWN. The box's descendant drain reads the
# marker from /proc/<pid>/environ to tell a stranded consult apart from agent background work: once
# the provider that asked is gone, nobody can read the answer, so the drain reaps it instead of
# reporting a handoff that reruns a finished task. /proc holds only the environment a process was
# started with, so a variable this shell exported itself would hide the shell, still waiting on its
# peer, as agent work; start again with the marker already in place. See internal/box/supervisor.
if [ "${COOP_CONSULT_OWNED-}" != 1 ]; then
	COOP_CONSULT_OWNED=1
	export COOP_CONSULT_OWNED
	exec /bin/sh "$0" "$@"
fi
set -u
umask 077
# A peer is its own client, so it runs on the PATH the box started with (coop-entry), not the
# lead's: Codex prepends its vendored rg, which another client may refuse as untrusted.
PATH=${COOP_BOX_PATH:-$PATH}

consult_prompt_limit=` + strconv.Itoa(consultPromptLimitBytes) + `
consult_argument_limit=` + strconv.Itoa(linuxArgumentLimitBytes) + `
consult_context_limit=` + strconv.Itoa(consultContextLimitBytes) + `

die() { echo "coop-consult: $1" >&2; exit 2; }
[ "$#" -ge 2 ] || die "usage: coop-consult <peer|role> (--fresh|--continue) [<prompt>]"
name=$1
mode=$2
shift 2
# Validate the target up front, before it is used in the state path below — a bogus name
# would otherwise build a stray/traversed /tmp path and make --continue's line lie.
case "$name" in
'' | *[!a-z0-9-]*) die "invalid consult target: $name (letters, digits, dashes)" ;;
esac
case "$mode" in
--fresh | --continue) ;;
*) die "mode must be --fresh or --continue" ;;
esac
fresh_retry="coop-consult $name --fresh \"<full prompt>\""
continue_retry="coop-consult $name --continue \"<delta>\""
key=$(printf '%s' "$name" | tr 'a-z-' 'A-Z_')
# 0 (the default) means UNLIMITED: a consult runs until it answers. A clock here cannot tell a long
# review from a wedged one, and killing a working peer costs its answer AND the task restart that
# follows — measured, a bounded critic "terminated without a usable answer" on a security review the
# lead had asked for. Set COOP_CONSULT_TIMEOUT to whole seconds to opt back into a bound.
consult_timeout=${COOP_CONSULT_TIMEOUT:-0}
case "$consult_timeout" in '' | *[!0-9]*) die "COOP_CONSULT_TIMEOUT must be whole seconds (0 = unlimited)" ;; esac
[ "$consult_timeout" -le 86400 ] || die "COOP_CONSULT_TIMEOUT must be 0 (unlimited) or within 1..86400 seconds"

# Unlimited by default. A capped reply was WORSE than no cap: the advisor ran to completion, the
# answer blew the cap, and the whole thing was discarded — so the run paid for the full consult,
# got nothing, and paid again for the narrowed retry. If a model works, take its answer.
consult_stream_limit=${COOP_CONSULT_STREAM_LIMIT:-0}
case "$consult_stream_limit" in '' | *[!0-9]*) die "COOP_CONSULT_STREAM_LIMIT must be whole bytes (0 = unlimited)" ;; esac

# Every file below is the wrapper's own, in the box's temporary folder. It runs as its caller, inside
# the box, so it does not check them for links or modes another box process planted: anything that
# can plant one can run the peer itself.
state_dir=${TMPDIR:-/tmp}/coop-consult-state
mkdir -p "$state_dir" || die "cannot create state directory: $state_dir"
chmod 700 "$state_dir" || die "cannot secure state directory: $state_dir"
statefile="$state_dir/${key}.state"
lockfile="$state_dir/${key}.lock"
attempt_dir=${TMPDIR:-/tmp}/coop-consult-${key}-$$
mkdir "$attempt_dir" || die "cannot create attempt directory: $attempt_dir"
contextfile=$attempt_dir/context
: >"$contextfile" || die "cannot create attempt context"
chmod 600 "$contextfile" || die "cannot secure attempt context"
active_run_pid=
active_run_group=0
output_pid=
diagnostics_pid=
provider_capture_pid=
	lock_owned=0
	lockdir=
	candidate_telemetry_raw=

new_id() {
	if [ -r /proc/sys/kernel/random/uuid ]; then
		cat /proc/sys/kernel/random/uuid
	else
		od -An -tx1 -N16 /dev/urandom | tr -d ' \n' |
			sed 's/\(........\)\(....\)\(....\)\(....\)\(............\)/\1-\2-\3-\4-\5/'
	fi
}

terminate_pid() {
	pid=$1
	[ -n "$pid" ] || return 0
	kill "$pid" 2>/dev/null || :
	wait "$pid" 2>/dev/null || :
}

# Stop a drain — and the reader inside it. A capture is a shell wrapped around the cat (or dd) that
# is blocked on the FIFO, so signalling the shell alone leaves that reader running: it survives the
# signal its owner received, is reparented out of the tree, and stays in the box's process group
# with no owner. The child it is blocked in is named the portable way, through ps; any short-lived
# helper caught alongside it is already on its way out. Best effort where ps is missing: then this
# only signals the shell.
terminate_capture() {
	pid=$1
	[ -n "$pid" ] || return 0
	# The reader first, so the capture shell's own wait returns and it leaves on its own; the
	# signal to the shell below is only the backstop for a reader that was already gone.
	for reader in $(ps -A -o pid= -o ppid= 2>/dev/null | awk -v parent="$pid" '$2 == parent { print $1 }'); do
		kill "$reader" 2>/dev/null || :
	done
	terminate_pid "$pid"
}

# Reached from the EXIT/signal cleanup trap.
# shellcheck disable=SC2329
terminate_active_run() {
	[ -n "$active_run_pid" ] || return 0
	if [ "$active_run_group" -eq 1 ]; then
		kill -TERM "-$active_run_pid" 2>/dev/null || :
		sleep 1
		kill -KILL "-$active_run_pid" 2>/dev/null || :
	else
		kill "$active_run_pid" 2>/dev/null || :
	fi
	wait "$active_run_pid" 2>/dev/null || :
	active_run_pid=
	active_run_group=0
}

# Trap entrypoint, not a direct shell call.
# shellcheck disable=SC2329
cleanup() {
	trap - EXIT INT TERM
	terminate_capture "$output_pid"
	terminate_capture "$diagnostics_pid"
	terminate_capture "$provider_capture_pid"
	terminate_active_run
	if [ "$lock_owned" -eq 1 ] && [ -n "$lockdir" ]; then rmdir "$lockdir" 2>/dev/null || :; fi
	rm -rf "$attempt_dir"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

publish_state() {
	published_id=$1
	next_context=$2
	next_state=$attempt_dir/pending-state
	{
		printf 'COOP-CONSULT-STATE 1\n'
		printf 'target=%s\n' "$target"
		printf 'rung=%s\n' "$index"
		printf 'id=%s\n\n' "$published_id"
		cat "$next_context"
	} >"$next_state" || return 1
	chmod 600 "$next_state" || return 1
	mv "$next_state" "$statefile"
}

clear_failed_resume() {
	[ "$dispatch" = resume ] || return 0
	publish_state "" "$contextfile" || die "cannot clear uncertain continuation session"
}

`)
	b.WriteString(agents.RoleHealthShell())
	b.WriteString(`
# A preset consult role carries its own target ladder/persona via COOP_CONSULT_<ROLE>_*;
# otherwise the name IS the peer agent.
eval "targets=\${COOP_CONSULT_${key}_TARGETS:-}"
eval "persona=\${COOP_CONSULT_${key}_CONTRACT:-}"
if [ -n "$targets" ]; then
	role=$name
    coop_peer_begin "$role"
else
	targets=$name
	persona=
	role=
fi
if [ "$#" -gt 0 ]; then
	question=$*
else
	question_file=$attempt_dir/question
	head -c $((consult_prompt_limit + 1)) >"$question_file" || die "cannot read consult question"
	question_file_bytes=$(wc -c <"$question_file" | tr -d '[:space:]')
	[ "$question_file_bytes" -le "$consult_prompt_limit" ] || die "question exceeds ${consult_prompt_limit} bytes; send a smaller self-contained prompt"
	question=$(cat "$question_file")
fi
question_bytes=$(printf '%s' "$question" | wc -c | tr -d '[:space:]')
[ "$question_bytes" -le "$consult_prompt_limit" ] || die "question exceeds ${consult_prompt_limit} bytes; send a smaller self-contained prompt"
# The question is captured above. Detach stdin: a peer that reads it would block forever on an
# inherited open pipe (the governor backgrounds these consults). run() gives a peer its own.
exec </dev/null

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
	*:*) peer=${head%%:*}; model=${head#*:} ;;
	*) peer=$head ;;
	esac
}

resolve_defaults() {
	peerkey=$(printf '%s' "$peer" | tr 'a-z-' 'A-Z_')
	# Role targets already carry their provider default when co:op configured one. A remaining
	# blank means that provider's own CLI default, never an unrelated ad-hoc peer override.
	if [ -z "$role" ] && [ -z "$model" ]; then eval "model=\${COOP_PEER_MODEL_${peerkey}:-}"; fi
	if [ -z "$role" ] && [ -z "$effort" ]; then eval "effort=\${COOP_PEER_EFFORT_${peerkey}:-}"; fi
}

load_rung() {
	wanted=$1
	n=0
	set -f
	# shellcheck disable=SC2086
	set -- $targets
	for candidate do
		n=$((n + 1))
		if [ "$n" -eq "$wanted" ]; then load_target "$candidate"; return 0; fi
	done
	return 1
}

# Split only host-validated target tokens. Validate every fallback before the first
# provider runs so a malformed or out-of-scope later rung cannot surprise the lead.
set -f
# shellcheck disable=SC2086
set -- $targets
total=$#
[ "$total" -gt 0 ] || die "consult role $name has an empty target ladder"
available_targets=
for target do
	case "$target" in '' | *[!a-zA-Z0-9._:@/-]*) die "invalid target token in $name ladder" ;; esac
	load_target "$target"
	case "$peer" in
` + peerAlt + `) ;;
	*) die "unknown peer in $name ladder: $peer (expected ` + peerList + `)" ;;
	esac
	if [ -n "$role" ]; then scope="${COOP_PRIMARY:-} ${COOP_PEERS:-}"; else scope=${COOP_PEERS:-}; fi
	case " $scope " in
*" $peer "*) available_targets="$available_targets $target" ;;
		*)
			if [ -n "$role" ]; then
				echo "[coop-consult $name: skipping $target — credential is outside this run; ask the operator to run 'coop login $peer' and relaunch, or remove this preset rung]" >&2
			else
				die "peer not in this run's credential scope: $peer; ask the operator to relaunch co:op with '--peer $peer'"
			fi
		;;
	esac
done
targets=${available_targets# }
# shellcheck disable=SC2086
set -- $targets
total=$#
[ "$total" -gt 0 ] || die "consult role $name has no target with mounted credentials"

# Serialize one target's complete continuation transaction. Each admitted fallback can consume one
# provider timeout plus its termination grace. co:op's image provides flock, whose kernel-held lock
# is released even after SIGKILL/OOM. The mkdir fallback keeps custom images usable, but an unclean
# kill there fails closed until its private lock directory is removed.
# Derived from the per-attempt bound, so an unlimited consult waits for the lock indefinitely too:
# a shorter wait would kill the SECOND consult for the first one legitimately taking its time.
lock_limit=$(((consult_timeout + 35) * total + 5))
[ "$consult_timeout" -eq 0 ] && lock_limit=0
if command -v flock >/dev/null 2>&1; then
	exec 8<>"$lockfile" || die "cannot open continuation lock: $lockfile"
	if [ "$lock_limit" -eq 0 ]; then
		flock 8 || die "cannot take the continuation lock for $name"
	else
		flock -w "$lock_limit" 8 || die "timed out waiting for another $name consult to finish"
	fi
else
	lockdir=$lockfile.d
	lock_wait=0
	while ! mkdir "$lockdir" 2>/dev/null; do
		lock_wait=$((lock_wait + 1))
		[ "$lock_limit" -eq 0 ] || [ "$lock_wait" -le "$lock_limit" ] || die "timed out waiting for another $name consult to finish; remove $lockdir after confirming no consult is running"
		sleep 1
	done
	lock_owned=1
fi

resume_id=
saved_rung=
saved_target=
if [ "$mode" = --fresh ]; then
	rm -f "$statefile" || die "cannot clear prior continuation state"
else
	if [ -f "$statefile" ]; then
		state_bytes=$(wc -c <"$statefile" | tr -d '[:space:]')
		[ "$state_bytes" -le $((consult_context_limit + 2048)) ] || die "saved continuation record is too large; retry with: $fresh_retry"
		header_lines=$(head -n 5 "$statefile" | wc -l | tr -d '[:space:]')
		[ "$header_lines" = 5 ] || die "saved continuation record is incomplete; retry with: $fresh_retry"
		[ "$(sed -n '1p' "$statefile")" = "COOP-CONSULT-STATE 1" ] || die "saved continuation record has an unknown version; retry with: $fresh_retry"
		target_line=$(sed -n '2p' "$statefile")
		rung_line=$(sed -n '3p' "$statefile")
		id_line=$(sed -n '4p' "$statefile")
		[ -z "$(sed -n '5p' "$statefile")" ] || die "saved continuation record has an invalid header; retry with: $fresh_retry"
		case "$target_line" in target=*) saved_target=${target_line#target=} ;; *) die "saved continuation target is invalid; retry with: $fresh_retry" ;; esac
		case "$rung_line" in rung=*) saved_rung=${rung_line#rung=} ;; *) die "saved continuation rung is invalid; retry with: $fresh_retry" ;; esac
		case "$id_line" in id=*) resume_id=${id_line#id=} ;; *) die "saved continuation session is invalid; retry with: $fresh_retry" ;; esac
		case "$saved_target" in '' | *[!a-zA-Z0-9._:@/-]*) die "saved continuation target is invalid; retry with: $fresh_retry" ;; esac
		case "$saved_rung" in '' | *[!0-9]*) die "saved continuation rung is invalid; retry with: $fresh_retry" ;; esac
		case "$resume_id" in *[!a-zA-Z0-9._:-]*) die "saved continuation session is invalid; retry with: $fresh_retry" ;; esac
		[ "$(printf '%s' "$resume_id" | wc -c | tr -d '[:space:]')" -le 512 ] || die "saved continuation session is invalid; retry with: $fresh_retry"
		tail -n +6 "$statefile" >"$contextfile" || die "cannot load saved transcript"
		chmod 600 "$contextfile" || die "cannot secure saved transcript"
		context_bytes=$(wc -c <"$contextfile" | tr -d '[:space:]')
		[ "$context_bytes" -le "$consult_context_limit" ] || die "saved transcript exceeds ${consult_context_limit} bytes; retry with: $fresh_retry"
	fi
fi
`)
	b.WriteString(agents.ShellRateLimitDetector())
	if p := preludes(as); p != "" {
		b.WriteString(p + "\n")
	}
	b.WriteString(`
publish_candidate_telemetry() {
	[ -n "$candidate_telemetry_raw" ] && [ -f "$candidate_telemetry_raw" ] || return 0
	if command -v "${peer}_peer_row" >/dev/null 2>&1; then
		"${peer}_peer_row" "${role:-$name}" "$model" <"$candidate_telemetry_raw" || true
	fi
	candidate_telemetry_raw=
}

publish_role_health() {
	coop_role_health "${role:-$name}" consult "$peer" "$model" "$target" "$1" "$2" "$3" "$4"
}

# Consults are UNBOUNDED by default: a peer that is still working is still working, and cutting it
# off loses its answer and costs the task restart that follows. COOP_CONSULT_TIMEOUT opts into a
# bound; then the -k grace terminates a peer that ignores SIGTERM (GNU timeout exits 124/137).
run() {
	active_run_group=0
	# Unlimited (the default): exec the peer directly, with no timeout wrapper to cut it off.
	if [ "$consult_timeout" -eq 0 ]; then
		if command -v setsid >/dev/null 2>&1; then
			setsid "$@" <"$peer_stdin" 8>&- &
			active_run_group=1
		else
			"$@" <"$peer_stdin" 8>&- &
		fi
	elif command -v setsid >/dev/null 2>&1; then
		setsid timeout -k 30 "$consult_timeout" "$@" <"$peer_stdin" 8>&- &
		active_run_group=1
	else
		timeout -k 30 "$consult_timeout" "$@" <"$peer_stdin" 8>&- &
	fi
	active_run_pid=$!
	run_pid=$active_run_pid
	wait "$run_pid"
	st=$?
	# A CLI that exits while leaving a writer behind would otherwise hold the capture FIFOs open
	# forever. In the Linux box, setsid gives the whole native command a group we can reap.
	if [ "$active_run_group" -eq 1 ] && kill -0 "-$run_pid" 2>/dev/null; then
		kill -TERM "-$run_pid" 2>/dev/null || :
		sleep 1
		kill -KILL "-$run_pid" 2>/dev/null || :
		st=125
		echo "[$peer: provider left a background process behind — terminated; retry with: $fresh_retry]" >&2
	fi
	active_run_pid=
	active_run_group=0
	return "$st"
}

# Drain one producer into a spool. Unlimited by default: take the whole stream.
# With COOP_CONSULT_STREAM_LIMIT set, spool to that fixed size instead so a provider cannot fill
# the box disk — the one-byte read after the cap distinguishes exact-size EOF from overflow;
# overflow is marked, the rest is drained to /dev/null, and no partial reply is accepted later.
bounded_capture() {
	destination=$1
	overflow=$2
	chunk=$3
	: >"$destination"
	rm -f "$overflow" "$chunk"
	if [ "$consult_stream_limit" -eq 0 ]; then
		cat >>"$destination" || return 1
		return 0
	fi
	total=0
	while [ "$total" -lt "$consult_stream_limit" ]; do
		remaining=$((consult_stream_limit - total))
		block=65536
		if [ "$remaining" -lt "$block" ]; then block=$remaining; fi
		dd bs="$block" count=1 of="$chunk" 2>/dev/null || return 1
		got=$(wc -c <"$chunk" | tr -d '[:space:]')
		case "$got" in '' | *[!0-9]*) got=0 ;; esac
		[ "$got" -gt 0 ] || break
		cat "$chunk" >>"$destination" || return 1
		total=$((total + got))
	done
	if [ "$total" -ge "$consult_stream_limit" ]; then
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

start_capture() {
	destination=$1
	overflow=$2
	chunk=$3
	pipe=$4
	status_file=$5
	{
		bounded_capture "$destination" "$overflow" "$chunk"
		printf '%s\n' "$?" >"$status_file"
	} <"$pipe" 8>&- &
	capture_pid=$!
}

# By the time this is called the peer has been waited on and the wrapper has closed its own end of
# the pipe, so every writer COOP owns is gone and the reader cannot block on our account — it has
# EOF waiting for it. A short budget would only be a deadline on a drain merely slow to be scheduled,
# and on a loaded machine would throw away replies the peer already produced. What is worth bounding
# is a writer left OUTSIDE the peer's launch group — a host with no setsid, or a child that detached
# itself — which run() has nothing to reap. That is rare, and generous is the right size for it; a
# run that hits it can wait this out twice, once per capture, before it gives up.
capture_drain_limit=600 # tenths of a second: 60s
await_capture() {
	pid=$1
	status_file=$2
	pipe=$3
	waits=0
	while [ ! -f "$status_file" ]; do
		waits=$((waits + 1))
		if [ "$waits" -gt "$capture_drain_limit" ]; then
			terminate_capture "$pid"
			capture_status=1
			return 0
		fi
		# macOS can lose that EOF: when the last writer closes just as the reader goes back to read()
		# for more, the kernel's wakeup finds nobody asleep yet and the reader then sleeps on a FIFO
		# with no writer left, so a peer that answered and exited 0 sat out the whole budget above.
		# Opening the FIFO read-write never blocks, and closing it is a fresh last close that hands
		# the reader its EOF. It cannot fake one: while a real writer is still open, ours is not last.
		# true rather than the colon builtin: a redirect that fails on a special builtin ends a dash script.
		[ -p "$pipe" ] && true <>"$pipe"
		sleep 0.1
	done
	wait "$pid" 2>/dev/null || :
	capture_status=$(cat "$status_file" 2>/dev/null || printf 1)
	case "$capture_status" in '' | *[!0-9]*) capture_status=1 ;; esac
}

dispatch_fresh() {
	id=$(new_id)
	case "$peer" in
` + indentArms(fresh.String(), "\t") + `	*) return 2 ;;
	esac
}

dispatch_resume() {
	id=$resume_id
	case "$peer" in
` + indentArms(resume.String(), "\t") + `	*) return 2 ;;
	esac
}

run_attempt() {
	dispatch=$1
	provider_capture_failed=0
	out=$attempt_dir/output-$index
	diagnostics=$attempt_dir/diagnostics-$index
	reply_overflow=$attempt_dir/reply-overflow-$index
	diagnostics_overflow=$attempt_dir/diagnostics-overflow-$index
	output_capture_status_file=$attempt_dir/output-capture-status-$index
	diagnostics_capture_status_file=$attempt_dir/diagnostics-capture-status-$index
	output_pipe=$attempt_dir/output-pipe-$index
	diagnostics_pipe=$attempt_dir/diagnostics-pipe-$index
	candidate_idfile=$attempt_dir/candidate-id-$index
	rm -f "$candidate_idfile" "$reply_overflow" "$diagnostics_overflow" "$output_capture_status_file" "$diagnostics_capture_status_file"
	# A prompt Linux refuses as one argument goes to the peer in a file, by name or as peer_stdin. It
	# sits in the attempt's private folder and goes with it.
	peer_stdin=/dev/null
	prompt_file=
	if [ "$prompt_bytes" -ge "$consult_argument_limit" ]; then
		prompt_file=$attempt_dir/prompt-$index
		printf '%s' "$prompt" >"$prompt_file" || die "cannot write the consult prompt"
	fi
	mkfifo "$output_pipe" || die "cannot create bounded output pipe"
	mkfifo "$diagnostics_pipe" || die "cannot create bounded diagnostics pipe"
	start_capture "$out" "$reply_overflow" "$attempt_dir/reply-chunk-$index" "$output_pipe" "$output_capture_status_file"
	output_pid=$capture_pid
	start_capture "$diagnostics" "$diagnostics_overflow" "$attempt_dir/diagnostics-chunk-$index" "$diagnostics_pipe" "$diagnostics_capture_status_file"
	diagnostics_pid=$capture_pid
	# Preserve the provider's real status outside its adapter subshell while both output streams
	# are independently drained into bounded spools. The provider launch in run() closes FD 8
	# directly: closing it as a redirection on this shell function makes dash save the descriptor
	# on a hidden restore FD that a capture child can inherit and keep locked after wrapper death.
	if [ "$dispatch" = resume ]; then
		dispatch_resume >"$output_pipe" 2>"$diagnostics_pipe"
	else
		dispatch_fresh >"$output_pipe" 2>"$diagnostics_pipe"
	fi
	attempt_status=$?
	await_capture "$output_pid" "$output_capture_status_file" "$output_pipe"
	output_capture_status=$capture_status
	output_pid=
	await_capture "$diagnostics_pid" "$diagnostics_capture_status_file" "$diagnostics_pipe"
	diagnostics_capture_status=$capture_status
	diagnostics_pid=
	rm -f "$output_pipe" "$diagnostics_pipe"
	case "$attempt_status" in '' | *[!0-9]*) attempt_status=1 ;; esac
	attempt_capture_status=0
	if [ "$output_capture_status" -ne 0 ] || [ "$diagnostics_capture_status" -ne 0 ] || [ "$provider_capture_failed" -ne 0 ]; then attempt_capture_status=1; fi
}

build_prompt() {
	delivery=$1
	prompt=$question
	if [ "$delivery" = fresh ] && [ "$mode" = --continue ] && [ -s "$contextfile" ]; then
		context_bytes=$(wc -c <"$contextfile" | tr -d '[:space:]')
		[ "$context_bytes" -le "$consult_context_limit" ] || die "saved transcript exceeds ${consult_context_limit} bytes; retry with: $fresh_retry"
		prompt=$(printf '%s\n\n' 'Continue this consult from the saved transcript:'; cat "$contextfile"; printf '\n\nCurrent follow-up:\n%s' "$question")
	fi
	# A role's persona is prepended on every provider, including a fresh fallback.
	if [ -n "$persona" ] && [ -r "$persona" ]; then
		persona_bytes=$(wc -c <"$persona" | tr -d '[:space:]')
		[ "$persona_bytes" -le "$consult_prompt_limit" ] || die "persona exceeds ${consult_prompt_limit} bytes: $persona"
		prompt=$(cat "$persona"; printf '\n\n---\n\nYour question:\n\n%s' "$prompt")
	fi
	prompt_bytes=$(printf '%s' "$prompt" | wc -c | tr -d '[:space:]')
	[ "$prompt_bytes" -le "$consult_prompt_limit" ] || die "constructed prompt exceeds ${consult_prompt_limit} bytes; retry with a smaller prompt: $fresh_retry"
	# An adapter whose client cuts a long prompt names the size it still sends whole.
	peer_prompt_limit=$consult_prompt_limit
	eval "peer_prompt_limit=\${${peer}_prompt_limit:-$consult_prompt_limit}"
}

record_turn() {
	next_context=$attempt_dir/context-$index
	if [ "$mode" = --fresh ] || [ ! -f "$contextfile" ]; then
		: >"$next_context"
	else
		cat "$contextfile" >"$next_context" || return 1
		printf '\n\n---\n\n' >>"$next_context"
	fi
	{
		printf 'Question:\n%s\n\nReply:\n' "$question"
		cat "$out"
	} >>"$next_context"
	next_context_bytes=$(wc -c <"$next_context" | tr -d '[:space:]')
	[ "$next_context_bytes" -le "$consult_context_limit" ] || return 1
	chmod 600 "$next_context" || return 1
	mv "$next_context" "$contextfile"
}

start=1
dispatch=fresh
if [ "$mode" = --continue ] && [ -n "$saved_rung" ]; then
	start=$saved_rung
	case "$saved_target $targets" in
		*@*) load_rung "$start" && [ "$target" = "$saved_target" ] ||
			die "saved target changed; retry with: $fresh_retry" ;;
	esac
fi
if [ "$start" -lt 1 ] || [ "$start" -gt "$total" ] || [ -z "$saved_target" ]; then
	start=1
	resume_id=
	saved_target=
fi
if [ "$mode" = --continue ] && [ -n "$resume_id" ]; then
	load_rung "$start" || die "cannot resolve saved rung $start for $name"
	if [ "$target" = "$saved_target" ]; then
		dispatch=resume
	else
		start=1
		resume_id=
		saved_target=
	fi
fi

index=$start
retried_target=
while [ "$index" -le "$total" ]; do
	load_rung "$index" || die "cannot resolve rung $index for $name"
	resolve_defaults
	if coop_role_quarantined "$target"; then
		echo "[$peer: skipping $target — this exact target already failed permanently in this run]" >&2
		if [ "$index" -ge "$total" ]; then exit 1; fi
		index=$((index + 1))
		dispatch=fresh
		continue
	fi
	build_prompt "$dispatch"
	if [ "$prompt_bytes" -gt "$peer_prompt_limit" ]; then
		# Nothing was sent, so a resumable session and the saved transcript stay as they are.
		if [ "$dispatch" = resume ] || [ "$index" -ge "$total" ]; then
			die "the prompt is $prompt_bytes bytes and $peer takes at most $peer_prompt_limit; retry with a smaller prompt: $fresh_retry"
		fi
		echo "[$peer: the prompt is $prompt_bytes bytes and $peer takes at most $peer_prompt_limit — trying fallback $((index + 1))/$total]" >&2
		index=$((index + 1))
		dispatch=fresh
		continue
	fi
	attempts_on_target=1
	[ "$retried_target" = "$target" ] && attempts_on_target=2
	if [ "$dispatch" = resume ]; then
		echo "[$peer: resuming on $target — the native session should recall the earlier consult]"
	elif [ "$mode" = --continue ] && [ "$index" -eq "$start" ]; then
		if [ -s "$contextfile" ]; then
			echo "[$peer: --continue had no live session — started FRESH from the saved transcript]"
		else
			echo "[$peer: --continue had no live session — started FRESH, resend full context]"
		fi
	elif [ "$index" -eq 1 ]; then
		echo "[$peer: fresh session]"
	else
		echo "[$peer: starting fallback $index/$total fresh on $target]"
	fi

	run_attempt "$dispatch"
	st=$attempt_status
	if [ "$attempt_capture_status" -ne 0 ]; then
		rm -f "$candidate_idfile"
		clear_failed_resume
		publish_role_health failed "$attempts_on_target" false "failed to capture provider output safely"
		echo "[$peer: failed to capture provider output safely — retry with: $fresh_retry]" >&2
		exit 1
	fi
	# Only a timed run can time out: with no bound, 137 is a peer killed some other way (the OOM
	# killer in a memory-limited box), which takes the ordinary failure path below.
	if [ "$consult_timeout" -gt 0 ] && { [ "$st" -eq 124 ] || [ "$st" -eq 137 ]; }; then
		rm -f "$candidate_idfile"
		clear_failed_resume
		publish_role_health failed "$attempts_on_target" false "no reply within ${consult_timeout}s"
		echo "[$peer: no reply within ${consult_timeout}s (COOP_CONSULT_TIMEOUT) — skipped; synthesize without it]" >&2
		exit "$st"
	fi
	if [ -f "$reply_overflow" ] || [ -f "$diagnostics_overflow" ]; then
		rm -f "$candidate_idfile"
		clear_failed_resume
		publish_role_health failed "$attempts_on_target" false "provider output exceeded its bound"
		if [ -f "$reply_overflow" ] && [ -f "$diagnostics_overflow" ]; then
			echo "[$peer: reply and diagnostic streams each exceeded ${consult_stream_limit} bytes — no partial output was accepted; retry with: $fresh_retry]" >&2
		elif [ -f "$reply_overflow" ]; then
			echo "[$peer: reply exceeded ${consult_stream_limit} bytes — narrow the question and retry with: $fresh_retry]" >&2
		else
			echo "[$peer: provider diagnostics exceeded ${consult_stream_limit} bytes — no partial diagnostics were printed; check or upgrade the provider CLI, then retry with: $fresh_retry]" >&2
		fi
		exit 1
	fi
	# Diagnostics are never advisor output. A failed command's stdout may still carry native
	# error events, so show that on stderr too; successful reply stdout is released below.
	cat "$diagnostics" >&2
	if [ "$st" -ne 0 ] && [ -s "$out" ]; then cat "$out" >&2; fi
	if [ "$st" -eq 0 ]; then
		if ! grep -q '[^[:space:]]' "$out"; then
			rm -f "$candidate_idfile"
			clear_failed_resume
			publish_role_health failed "$attempts_on_target" false "provider returned no usable reply"
			echo "[$peer: provider returned no usable reply — retry with: $fresh_retry; if it repeats, check the provider diagnostics]" >&2
			exit 1
		fi
			if ! record_turn; then
				publish_candidate_telemetry
				publish_role_health success "$attempts_on_target" false ""
				cat "$out"
			rm -f "$candidate_idfile" "$statefile"
			echo "[$peer: reply delivered, but continuity exceeded ${consult_context_limit} bytes — next request must use: $fresh_retry]" >&2
			exit 0
		fi
		published_id=$resume_id
		missing_session=0
		if [ "$dispatch" = fresh ]; then
			if [ -f "$candidate_idfile" ]; then
				candidate_bytes=$(wc -c <"$candidate_idfile" | tr -d '[:space:]')
				[ "$candidate_bytes" -ge 1 ] && [ "$candidate_bytes" -le 512 ] || die "provider returned an invalid session id"
				published_id=$(cat "$candidate_idfile")
				case "$published_id" in *[!a-zA-Z0-9._:-]*) die "provider returned an invalid session id" ;; esac
			else
				published_id=
				missing_session=1
			fi
		fi
			publish_state "$published_id" "$contextfile" || die "cannot atomically publish successful consult continuation"
			rm -f "$candidate_idfile"
			publish_candidate_telemetry
			publish_role_health success "$attempts_on_target" false ""
			cat "$out"
		if [ "$missing_session" -eq 1 ]; then
			echo "[$peer: reply delivered without a resumable session id — $continue_retry will restart fresh from the saved transcript]" >&2
		fi
		exit 0
	fi
	# A failed resume leaves the native session uncertain. Preserve only the last valid
	# transcript; the next --continue will start fresh from it instead of retrying forever.
	rm -f "$candidate_idfile"
	clear_failed_resume
	if [ "$dispatch" = resume ]; then
		echo "[$peer: resume failed; uncertain native session cleared and saved transcript retained]" >&2
	fi
	if ! coop_rate_limited "$out" && ! coop_rate_limited "$diagnostics"; then
		failure_cause=$(coop_failure_cause "$diagnostics" "$out")
		if coop_failure_permanent "$st" "$peer" "$diagnostics" "$attempt_dir/$peer-raw-$index"; then
			publish_role_health failed "$attempts_on_target" true "$failure_cause"
			if [ "$index" -lt "$total" ]; then
				echo "[$peer: $target failed permanently — trying fallback $((index + 1))/$total]" >&2
				index=$((index + 1))
				dispatch=fresh
				continue
			fi
			exit "$st"
		fi
		if [ "$dispatch" != resume ] && [ "$retried_target" != "$target" ]; then
			retried_target=$target
			dispatch=fresh
			echo "[$peer: $target failed — retrying this target once]" >&2
			continue
		fi
		publish_role_health failed "$attempts_on_target" false "$failure_cause"
		if [ "$dispatch" != resume ] && [ "$index" -lt "$total" ]; then
			echo "[$peer: $target failed after $attempts_on_target attempts — trying fallback $((index + 1))/$total]" >&2
			index=$((index + 1))
			dispatch=fresh
			continue
		fi
		exit "$st"
	fi
	if [ "$dispatch" = resume ] && [ ! -s "$contextfile" ]; then
		publish_role_health failed "$attempts_on_target" false "rate limited without a saved transcript"
		echo "[$peer: rate limited, but no saved transcript can seed a fresh fallback; retry with: $fresh_retry]" >&2
		exit "$st"
	fi
	if [ "$index" -ge "$total" ]; then
		publish_role_health failed "$attempts_on_target" false "rate limit exhausted the target ladder"
		if [ -n "$role" ]; then
			if [ "$total" -eq 1 ]; then
				echo "[$peer: rate limited; role $name exhausted its only target]" >&2
			else
				echo "[$peer: rate limited; role $name exhausted all $total targets]" >&2
			fi
		else
			echo "[$peer: rate limited; direct peer has no fallback target]" >&2
		fi
		exit "$st"
	fi
	echo "[$peer: $target rate limited — trying fallback $((index + 1))/$total]" >&2
	publish_role_health failed "$attempts_on_target" false "rate limited"
	index=$((index + 1))
	dispatch=fresh
done

exit 2
`)
	return b.String()
}

// indentArms prefixes every non-empty line of a rendered case-arm block with pad.
func indentArms(arms, pad string) string {
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimRight(arms, "\n"), "\n") {
		if line == "" {
			b.WriteString("\n")
			continue
		}
		b.WriteString(pad + line + "\n")
	}
	return b.String()
}
