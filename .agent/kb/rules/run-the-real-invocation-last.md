---
name: run-the-real-invocation-last
description: a green gate is not proof a feature works — the last verification of a launch-path change is the user's own command, in a real repo, after the last commit
scope: agent-workflow
sources: [AGENTS.md, .agent/skills/work/SKILL.md, .agent/skills/sweep/SKILL.md]
check: none
updated: 2026-12-18
---

# The last thing you verify is the command the user types

A gate proves the tree is healthy. It does not prove the feature works, because every harness runs
a leaner shape than a person does: a smoke builds its own minimal config, a tagged suite drives an
internal seam, a unit test fakes the runtime. When a change touches a launch path, the final
verification is the real invocation — the command from the README or the help text, in a real
repository, with the operator's own environment (do not unset their `COOP_*` settings to make it
pass), run AFTER the last commit of the series rather than somewhere in the middle of it.

Three habits follow. Run it in a REAL TERMINAL: redirecting output changes the command, because a
terminal makes coop allocate a TTY and take a different path entirely. Re-run it after the *last*
commit, not the last one that touched the feature: a change three commits later can break the
launch while every suite still passes. And when a new path grows a bound the old path never had —
a deadline, a retry cap, a fixed timeout — treat that bound as a regression risk on its own and
ask what the ordinary path does instead.

**Why:** on 2026-09-10 restricted networking was reported as working on the strength of a green
`make check`, a green tagged runtime suite and a green `coop net setup`. The operator's next
`coop run --egress filtered --allow-domain example.com -- curl https://example.com` failed on a
15-second startup deadline that only the filtered path had, and they asked "did you even test your
work?". The setup smoke never hit it: it launches a private temp project with no homes,
credentials, MCP mounts or shadowed secrets, so its container starts in a fraction of the time a
real repo's mount set takes on a loaded machine.

**How to apply:** end the work with the user's command and paste its output in the report. If you
cannot run it — no credentials, no runtime, needs their machine — say exactly that instead of
reporting the suite as if it were the same thing.

For provider-launch releases, exercise every registered provider in interactive CLI mode using
the selected real account and a disposable real repository. Observe startup, a greeting, file
reading, a shell command, a file write/readback and a follow-up after lease renewal, then exit
normally. Inspect the terminal like a user and independently verify written files. A process
that starts, a one-turn smoke or scripted provider fixtures alone do not prove the ordinary CLI
works through a session. Keep upstream credential failures distinct from co:op defects and never
hide genuine provider policy or authentication errors to obtain a clean-looking screen.

## Changelog
- 2026-10-11 — user required basic multi-turn CLI proof for each provider before release. Swept
  all four adapters, scripted/live provider suites and work/sweep completion guidance. Scripted
  coverage remains useful but does not replace native interactive evidence; actual CLI testing
  found discovery/settings defects and session-time lease failures. `check: none` remains honest
  because observing real authenticated terminals is not an offline mechanical gate.
- 2026-09-10 — the same day, the redirected form hid a second and worse failure: in a terminal the
  attached Docker client was suspended by the kernel and the box never started (fixed in d8634c4).
  Added the real-terminal habit; a short `pty.fork` harness is enough when the shell has no tty.
- 2026-09-10 — created after the filtered-run failure above (fixed in 2340d85). Swept the sources:
  AGENTS.md's "Done means verified, not done-once" and work's "gate before moving on" both stop at
  the gate, and sweep's completion bar is the gate plus self-review; none of them names the real
  invocation, so this refines rather than repeats them. `check: none` — no command can tell that
  what you ran was the user's command.
