---
name: shell-completion-current-word
description: Shell completion replaces the current word, and Bash 3.2 needs IFS kept away from the COMP_WORDS slice
subsystem: cli
sources: [internal/cli/completion.go, internal/cli/completion_test.go, internal/cli/profiles.go, internal/box/profiles.go, internal/cli/approved_runtime_output_test.go, internal/cli/testdata/approved/75-completion-bash.txt, internal/cli/testdata/approved/75-completion-zsh.txt]
updated: 2026-12-18
---

`coop __complete` receives every word after `coop` through the word being edited, including an
empty final word after a space. Its output replaces that current word. `coop loop<Tab>` therefore
returns `loop`; only `coop loop <Tab>` returns targets and flags. Returning next-slot candidates
for an exact current command makes Zsh reject them instead of inserting a space.

The Bash script must not set function-wide IFS before expanding the `COMP_WORDS` slice. Bash 3.2
(the macOS system shell) merges those arguments under newline-only IFS, so the backend receives
`loop ` as one word. IFS belongs on `read` while collecting each output line into a quoted array
element. That also preserves spaces and literal glob characters in a candidate. Completion is
best-effort, so a lookup failure produces no candidates rather than blocking the shell.

`coop credentials <provider> <account> <action>` has its own positional completion: registered
providers, that provider's `box.EffectiveProfiles` names, then `default` or `rm` for an existing
account. Unknown providers/accounts and extra arguments offer nothing. Do not merge this with
the provider-only `login`/`models` branch: working `codex@<account>` target completion does not
prove the separate credentials command works. Canonical stored accounts and legacy names share
the existing lookup; only names are emitted, never grant contents or another provider's accounts.

Bash also treats `:` as a Readline word break by default. Bash 3.2 keeps `codex:model` together
in COMP_WORDS; Bash 5 splits it into three entries. Rejoin those entries for the backend, then
return only the suffix Readline is replacing. Otherwise model completion either yields nothing
or duplicates the provider prefix (`codex:codex:model`). Do not change global COMP_WORDBREAKS:
that would alter other commands' completion, and users may have deliberately customized it.

`TestBashCompletionPreservesWordsAndCandidates` executes the generated script against a strict
backend, not a handwritten replica. Backend tests pin exact-word versus next-slot semantics;
the existing Zsh PTY regression separately covers its command-local correction suppression.

The complete emitted script is also pinned by `TestApprovedCompletionScripts`, including its
executable body, in `testdata/approved/75-completion-bash.txt`. A reviewed behavior change must
update that transcript as well; a behavioral test pass alone does not prove the CLI gate passes.
Review the full mismatch, not only its reported first differing line, and retain the byte-exact
assertion. Update the approved transcript in the same commit as a script-output change.

The two scripts call different hidden commands. Bash calls `coop __complete`, which prints bare
candidates. Zsh calls `coop __complete-zsh`, which follows a titled task or backlog id with a tab
and the line zsh lists for it (`<id>  -- <title>`); control characters in a title become spaces
so a title cannot split the line protocol. A tab, not a colon, separates the two parts because
target candidates such as `claude:opus` already contain colons. co:op has already matched the
word, including by any part of a task id, so the zsh script passes `compadd -U` to stop zsh from
filtering by prefix again. When several part matches share less than the typed word, it empties
`compstate[insert]`, but only when it is `unambiguous` or `automenu-unambiguous`: otherwise zsh
replaces `login` with the shorter common prefix `2026-12-0`, and the next Tab matches by that
prefix and loses the filter. Emptying it on every call (any value) stops AUTO_MENU from cycling
on the second Tab; mapping `automenu-unambiguous` to `automenu` starts the menu on the first Tab
and drops the typed word. Emptied, Tab 1 lists, Tab 2 starts menu completion or `menu select`,
as stock zsh does. Format characters (Cf) are dropped from titles and titles are cut to 80
characters.

## Changelog
- 2026-12-15 — zsh lists task titles beside ids and offers part-of-id matches through
  `__complete-zsh`, `compadd -U -d` and the kept word; Bash script and output unchanged. The
  owner approved the new `75-completion-zsh.txt`. Verified through a PTY in zsh 5.9 and 5.9.2.
- 2026-10-11 — actual Zsh Tab reproduced omitted credentials account/action positions while
  target-account completion worked. Split that command only; regression covers canonical/legacy
  names, prefixes, provider isolation, valid actions and invalid/extra-token denial. Static shell
  scripts remain byte-identical, so their approved transcripts require no regeneration.
- 2026-09-28 — replaced process jargon with the actionable transcript-update rule; rechecked the
  script and approved fixture paths. The earlier fix changed the expected executable body, not only
  its header, and did not relax an output assertion.
- 2026-09-22 — repaired the omitted approved transcript; its exact-output check expected the old
  executable body, not just an older header.
- 2026-09-21 — reproduced empty and partial completion failures on Bash 3.2 and removed backend
  exact-command auto-advancement. The same script is also exercised on Linux Bash during audit.
  Actual typed model completion exposed both colon shapes on Bash 3.2 and 5.2; covered local
  rejoining and prefix trimming without global shell changes.
- 2026-11-17 — Bash also breaks words at `@`: the script now rejoins and trims around `@` as it does around `:` (Bash 3.2 rewrote `claude@w` to `claudeclaude@work`, Bash 4+ offered nothing). Verified through a PTY in Bash 3.2.57 and 5.3.20.
