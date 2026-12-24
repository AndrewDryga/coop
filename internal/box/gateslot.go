package box

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/AndrewDryga/coop/internal/boxlimit"
	"github.com/AndrewDryga/coop/internal/config"
)

// IsolatedSlotsPath is a read-only bind containing only the project's two
// empty scheduling files. Sibling forks never mount one another's caches.
const IsolatedSlotsPath = "/coop/gate-slots"

func prepareIsolatedSlots(cfg *config.Config, pool string) (string, error) {
	local := cfg.LocalHome()
	if local == "" {
		local = cfg.ConfigDir
	}
	if !filepath.IsAbs(local) || filepath.Base(pool) != pool || !strings.HasPrefix(pool, "coop-cache-") {
		return "", fmt.Errorf("invalid project gate slot directory")
	}
	parent := filepath.Join(local, "gate-slots")
	if err := config.EnsurePrivateDir(parent); err != nil {
		return "", err
	}
	dir := filepath.Join(parent, pool)
	if err := os.Mkdir(dir, 0755); err != nil && !os.IsExist(err) {
		return "", err
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return "", fmt.Errorf("invalid gate slot folder %s", dir)
	}
	for i := range 2 {
		file, err := os.OpenFile(filepath.Join(dir, "slot-"+strconv.Itoa(i)), os.O_RDONLY|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0644)
		if err != nil {
			return "", err
		}
		info, err := file.Stat()
		file.Close()
		if err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
			return "", fmt.Errorf("invalid project gate slot %d", i)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		return "", fmt.Errorf("expected only the two gate slots in %s", dir)
	}
	return filepath.EvalSymlinks(dir)
}

// GateSlotPath is where coop mounts coop-gate-slot in every box, on PATH, so a project's full gate
// opts into its project's two gate slots with one word in front of it: `coop-gate-slot make check`.
const GateSlotPath = "/usr/local/bin/coop-gate-slot"

// SharedMemorySize returns Docker's --shm-size in bytes. Some runtimes otherwise
// size /dev/shm from the entire VM. Keep room for browsers without reserving
// memory. As with gate scratch, actual use counts towards the box limit.
func SharedMemorySize(memory string) string {
	size := int64(1 << 30)
	if limit, ok := boxlimit.MemoryBytes(memory); ok && limit > 0 {
		size = min(limit, max(64<<20, limit/4), 4<<30)
	}
	return strconv.FormatInt(size, 10)
}

// GateTmpPath is the folder a gate keeps its temp files in. A Docker box that carries coop-gate-slot
// mounts it as memory (gateTmpfs), because a box's /tmp sits on the runtime's disk: on OrbStack an
// fsync there takes several times what it takes on the host, with stalls of over a second, and Go's
// race tests sync many small files. coop-gate-slot gives each gate a folder of its own in it and
// points TMPDIR and GOTMPDIR there; the agent's own work and /tmp stay as they were.
const GateTmpPath = "/tmp/coop-gate"

// gateTmpfsOptions are that folder's mount options. Go runs its test binaries from there, so it
// allows programs; nothing else is granted.
const gateTmpfsOptions = "rw,exec,nosuid,nodev"

// gateTmpfs is the --tmpfs value for GateTmpPath. memory is the box's limit (COOP_MEMORY), empty for
// none. Files in a tmpfs count against that limit, so the folder may take a quarter of it, and never
// less than 512m, which a build needs. A box with no limit gets 4g: coop's own full gate peaked at
// 2.6 GiB there (2026-11-29), and its fork merge gate runs in this folder. A tmpfs holds memory
// only for the files in it, so the size is a cap, not a reservation.
func gateTmpfs(memory string) string {
	size := int64(4 << 30)
	if limit, ok := boxlimit.MemoryBytes(memory); ok && limit > 0 {
		size = max(limit/4, 512<<20)
	}
	unit, shift := "m", 20
	if size%(1<<30) == 0 {
		unit, shift = "g", 30
	}
	return GateTmpPath + ":" + gateTmpfsOptions + ",size=" + strconv.FormatInt(size>>shift, 10) + unit
}

// IsGateTmpfs reports whether value is the --tmpfs value a box with that memory limit gets, size
// included. A filtered box may ask for no other tmpfs.
func IsGateTmpfs(value, memory string) bool { return value == gateTmpfs(memory) }

// GateSlotScript runs a command under a project slot. Ordinary boxes use
// ~/.cache. Isolated forks and their checks share a second pool through
// IsolatedSlotsPath, without sharing their writable caches.
// Each of the two slots is one file, held for the whole gate; coop's own make check takes the same files through
// tools/gateslot, which must keep the same count. The kernel drops a flock when its holder dies, so
// a killed gate frees its slot. Apple VMs use appleGateScript and two host-side locks instead,
// since VirtioFS does not propagate guest locks across VMs.
//
// The gate starts only once it holds a slot, so the wait never counts against its own timeouts. It
// runs with the lock descriptor closed, so a server it leaves running cannot keep the slot. Without
// flock or a writable slot folder the helper runs the gate without a slot: the slots spare the host,
// and a missing one must not fail a project's checks.
//
// The gate runs with COOP_GATE_SLOT_HELD set, and a gate started inside it, such as coop's own make
// check under the fork merge gate, runs at once in the outer gate's slot. Waiting for a second slot
// there would let two merges, each holding one, wait for each other forever. tools/gateslot sets and
// reads the same variable.
//
// A gate with no TMPDIR gets a temp folder of its own, made inside GateTmpPath when the box has that
// folder and the helper can write to it, and removed when the gate ends. TMPDIR is set to it, and so
// is GOTMPDIR unless the gate set one. A gate that already has a TMPDIR keeps it, and Go's temp
// folder, which follows it, so a project that points its temp files at a bigger disk is left alone.
// Where the box has no such folder, such as a runtime that mounts no memory folder, the gate keeps
// the temp folder it had. A gate killed before it can clean up leaves its folder, so each gate starts
// by removing unlocked folders more than four hours old.
func GateSlotScript() string { return gateSlotScript }

func requiresGateRelay(spec RunSpec) bool {
	return len(spec.Cmd) > 0 && filepath.Base(spec.Cmd[0]) == filepath.Base(GateSlotPath)
}

// DockerGateSlotScript keeps the host lease for the whole lifetime of the
// existing shell helper, including its wait for older boxes' file locks.
func DockerGateSlotScript() string {
	client := strings.Replace(appleGateScript, "#!/usr/local/bin/node", "#!/usr/bin/env node", 1)
	return strings.Replace(client, "'use strict';", "'use strict';\nconst dockerGate = "+strconv.Quote(gateSlotScript)+";", 1)
}

const gateSlotScript = `#!/bin/sh
# coop-gate-slot — run a full gate once it holds one of this project's two gate slots.
#
#   coop-gate-slot make check
#
# Boxes share two slots per pool. A third gate waits for one of
# the first two to finish, and its command starts only then. A gate inside a gate runs at once, in
# the outer gate's slot. A gate with no TMPDIR keeps its temp files in a folder of its own in
# /tmp/coop-gate, which is memory where the runtime allows it: a box's /tmp is on a disk where every
# fsync is slow.
[ "${1-}" != "--" ] || shift
[ "$#" -gt 0 ] || { echo "usage: coop-gate-slot [--] <command> [<args>...]" >&2; exit 2; }
tmp=/tmp/coop-gate
run=
locked=
if [ -z "${COOP_GATE_TOOL_TMP-}" ] && [ -z "${TMPDIR-}" ] && [ -d "$tmp" ] && [ -w "$tmp" ]; then
	if ! command -v flock >/dev/null 2>&1; then
		# Never expose an unlocked, live folder to another gate's cleanup.
		run=$(mktemp -d "$tmp/unlocked.XXXXXX" 2>/dev/null) || run=
	else
		# A long gate can go hours without touching its top directory. Match tools/gateslot:
		# hold the directory lock until exit, and reclaim only unlocked leftovers.
		find "$tmp" -maxdepth 1 -type d -name 'run.*' -mmin +240 -exec sh -c '
			for old do
				(flock -n 7 && rm -rf "$old") 7<"$old"
			done
		' sh {} + 2>/dev/null
		if run=$(mktemp -d "$tmp/run.XXXXXX" 2>/dev/null); then
			exec 7<"$run"
			if flock -n 7; then
				locked=1
			else
				exec 7<&-
				rmdir "$run" 2>/dev/null
				run=
			fi
		else
			run=
		fi
	fi
	if [ -n "$run" ]; then
		# A trap on TERM or INT would hold the signal until the gate ends.
		trap 'rm -rf "$run"' EXIT
		export TMPDIR="$run" GOTMPDIR="${GOTMPDIR:-$run}"
	fi
fi
# With a folder to remove, the gate runs under this script, which removes it after. Without one the
# gate takes this script's place.
run_gate() {
	if [ -n "$locked" ]; then "$@" 7<&-; else "$@"; fi
}
launch() { [ -n "$run" ] || exec "$@"; run_gate "$@"; exit $?; }
[ -z "${COOP_GATE_SLOT_HELD-}" ] || launch "$@"
dir="$HOME/.cache/coop-gate/slots"
if [ -d /coop/gate-slots ]; then dir=/coop/gate-slots; fi
if ! command -v flock >/dev/null 2>&1 || ! mkdir -p "$dir" 2>/dev/null; then
	echo "coop-gate-slot: no gate slot is available here (flock or $dir is missing); running the gate without one" >&2
	launch "$@"
fi
start=$(date +%s) || exit 1
# Same acquisition budget as tools/gateslot and the Apple helper.
deadline=${COOP_HOST_GATE_DEADLINE:-$((start + 5400))}
unset COOP_HOST_GATE_DEADLINE
# Keep the next available slot for one waiter. Lock the directory itself,
# shared even when mounted read-only. Release it before the command runs.
exec 8<"$dir" || exit 1
turn=
retry=
told=
while :; do
	now=$(date +%s) || exit 1
	if [ "$now" -ge "$deadline" ]; then
		echo "coop-gate-slot: no free slot after 90 minutes. The gate did not start. Check running gates and retry." >&2
		exit 1
	fi
	if [ -z "$turn" ]; then
		if flock -n 8; then
			turn=1
		elif [ "$?" -eq 1 ]; then
			if [ -z "$retry" ]; then
				retry=1
				sleep 0.05 8<&-
				continue
			fi
			if [ -z "$told" ]; then
				echo "Waiting for another gate to finish: a gate is ahead of this one (slots in $dir)" >&2
				told=1
			fi
			sleep 1 8<&-
			continue
		else
			echo "coop-gate-slot: could not lock the gate slot folder $dir" >&2
			exit 1
		fi
	fi
	for slot in 0 1; do
		file="$dir/slot-$slot"
		if [ -L "$file" ] || { [ -e "$file" ] && [ ! -f "$file" ]; }; then
			echo "coop-gate-slot: expected a regular file at $file" >&2
			exit 1
		fi
		[ -e "$file" ] || : >>"$file" || exit 1
		exec 9<"$file" || exit 1
		if flock -n 9; then
			exec 8<&-
			now=$(date +%s) || exit 1
			if [ "$now" -ge "$deadline" ]; then
				echo "coop-gate-slot: slot granted too late. The gate did not start. Retry." >&2
				exit 1
			fi
			[ -z "$told" ] || echo "Got a gate slot after $(($(date +%s) - start))s" >&2
			export COOP_GATE_SLOT_HELD=1
			run_gate "$@" 9<&-
			exit $?
		fi
		exec 9<&-
	done
	if [ -z "$told" ]; then
		echo "Waiting for another gate to finish: 2 already running in this project (slots in $dir)" >&2
		told=1
	fi
	sleep 1 8<&-
done
`
