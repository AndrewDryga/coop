---
name: docs-one-word-per-thing
description: one term for each thing across the README, docs, help text and messages; the table of terms to use and the words they replace
scope: docs
sources: [README.md, docs, MIGRATING.md, CONTRIBUTING.md, internal/cli/help.go, site/docs.html, gui/src, internal/product_name_test.go]
check: "go test ./internal -run TestSentencesWriteTheNameCoOp"
updated: 2026-12-18
---

# Use one word for each thing, on every page

A reader who meets "decoy" on one page and "fake value" on the next has to work out that they are
the same thing, and a careful reader stops trusting both pages. Take the term from this table,
define it where a page first uses it, and use it the same way after that.

| Use | Not |
|---|---|
| co:op (in every sentence, also at the start of one, in the CLI's messages too) | Coop, Co:op, COOP |
| the box | the sandbox container, the VM |
| sandbox (what co:op builds for a project: the image its boxes start from); the box (one running copy) | project image, sandbox image, sandbox container |
| target, written `<agent>[:<model>][/<effort>][+fast][@<account>]` | spec, selector, agent string, `provider[:model]` |
| account (the sign-in you label `work` or `personal`) | profile |
| credentials (the keys and tokens co:op keeps for an account) | secrets (those are the project's), auth material |
| provider folder (an agent's settings, memory and history for one repo) | agent home |
| provider broker (adds an account's credentials outside the box) | credential broker |
| co:op's client image (the fixed image a filtered run is built on) | locked image, client base, pinned base |
| preset; lead; role (native, consult, delegate) | team file, recipe |
| failover; fallback list | rotation, automatic rotation |
| peer (`--peer`) | second-opinion agent |
| task; task queue; subtask | ticket, job (jobs are for remote sessions) |
| loop; step (a section of `.agent/loop.yaml`); final review | stage; signoff (except the `signoff` key) |
| loop recipe (the `.agent/loop.yaml` an evaluation tests) | loop config file |
| worker (the agent on one task, or a remote session's machine) | used without saying which |
| fork; isolated fork | clone (except to define a fork), worktree |
| filtered, open, offline (network modes) | restricted, sandboxed network |
| network access (the setting; the open mode allows unrestricted network access) | internet access (its rules also reach private addresses, subnets and project services); "the internet" stays where a sentence means the public internet |
| final record (of a run's network); network report (what `coop net inspect` prints) | receipt |
| fake value | decoy, stand-in, placeholder token |
| Git-ignored | gitignored, untracked (a different thing) |
| editor session | ACP server, IDE session |
| remote session; worker; controller | agent server |
| project services | sidecars, supporting services |
| MCP servers | MCPs, tools servers |
| unattended | on its own, headless |
| the context window | context, memory (memory means the agent's memory files) |
| dry run | preview (the review API's patch preview keeps its name) |
| 95% range | bound, confidence interval |
| the overview (`site/docs.html`); a guide (the first-run pages) | "the guide" for the overview |
| feedback (what a person writes when they reopen a task or rework a fork) | review comments, notes |

**Why:** on 2026-12-01 the owner read `site/docs.html` line by line and stopped at each second word
for one thing. About `claude:opus/xhigh`: "We should define a term how we call things like this and
use it consistently" (it is a target). About "decoy", after two earlier corrections: the box gets a
fake value. The docs pass that followed found the same thing under five labels on one page (the
client image) and four notations for a target.

**How to apply:**
- Before you write a new word for something, grep the docs and `internal/cli/help.go` for what it
  is already called.
- The CLI, its templates and the docs: `go test ./internal -run TestSentencesWriteTheNameCoOp`
  fails on the capital spelling in a Go string literal under `internal/`, `cmd/` or `tools/`, in a
  template or skill co:op writes, on a docs page or in the CHANGELOG's Unreleased section. Data
  another program reads keeps it and is listed in the test's `nameIsData` with why: the Git
  identity "Coop <coop@localhost>", provider labels, the broker certificate's name. A wire format
  (`Coop-Task:`, `X-Coop-*`) and a released CHANGELOG entry stay as they are. Code that upper-cases
  a sentence's first letter uses `prose.Start`, which leaves co:op lower case, so a Go error that
  names the product as its subject writes "co:op will not edit …", never "coop will not edit …"
  (which used to print as "Coop"). The test covers the capital spelling of this row only; the
  lower-case subject and the rest of the table ride on review.
- The docs use the word the CLI prints. When the table and a CLI message differ, change the message
  (queue a task) and do not document two words.
- Another tool's own term stays: Docker's "named volume", a Git worktree, an AppArmor or Seatbelt
  profile, an evaluation's runtime profile, a JSON field or config key such as `signoff`.
- A new term goes into this table in the same commit that introduces it.
- The desktop app (`gui/`): the menu bar, the window title, the About sheet and every sentence the
  app writes (status, error, notice, tooltip, empty state, prompts it writes for agents) name the
  tool co:op, all lower case, also at the start of a sentence ("co:op saved nothing."). A command
  or a file name stays in its exact form (`coop up`), and text quoted from coop's own output stays
  as coop prints it, which writes co:op too since 2026-12-18. The gui test
  `the_apps_sentences_write_co_op_in_lower_case` fails on "Coop" in a string literal and on a
  sentence that starts with lower-case "coop <verb>"; a line opts out with `// name:` and why.

## Changelog
- 2026-12-18 — added "network access" for the setting (task 2026-12-18-say-network-access-not-internet-access-in-the-cl). Swept internal/, docs and gui/src:
  14 producer lines and their tests, transcripts, docs and the app's demo fixture now say network
  access; "the internet" stays where it means the public internet (a private network's missing
  route, an open box connecting directly, fetching images).
- 2026-12-18 — the CLI and the docs write co:op (task
  2026-12-18-write-co-op-instead-of-coop-in-the-coop-cli-s-ow). Converted 1,346 "Coop" in Go
  string literals (internal/, cmd/, tools/, root tests), the approved CLI transcripts, templates,
  skills, install.sh, the docs and generated pages, AGENTS.md and 119 kb cards; 17 literals stay
  as data (Git identities, provider labels, the certificate name, the fixed empty commit). The
  "Set up Coop" commit subject is now "Set up co:op". Twelve first-letter upper-casers use
  `prose.Start`. Added the check.
- 2026-12-18 — the owner's term for what setup builds is "sandbox"; "the box" is one running copy
  (task 2026-12-18-rewrite-the-desktop-app-s-texts-in-simple-englis). The desktop app's setup
  pages keep "sandbox" and "co:op's client image"; the gui test
  `the_apps_text_keeps_to_its_words` fails on "project image", "sandbox image" and "Internet
  access" (the setting is "Network access"). Swept `gui/src`: none left outside a `// words:` line.
- 2026-12-18 — the owner's correction: the app writes co:op, never Coop (task
  2026-12-18-write-the-app-s-name-the-same-way-in-every-sente, reopened). Swept the string
  literals in `gui/src`: 228 "Coop" became "co:op" (sentences, tests and self-test checks that pin
  them, the task title the app files); 17 stay with a `// name:` reason (coop's own notices and
  JSON in fixtures, the commit subject "Set up Coop", a folder path, the Git author name). The gui
  test now also fails on "Coop".
- 2026-12-18 — added the desktop app's spelling (task
  2026-12-18-write-the-app-s-name-the-same-way-in-every-sente). Swept the string literals in
  `gui/src`: about 113 already wrote "Coop"; 58 lines with a lower-case sentence about the tool now
  write "Coop" (status lines, notices, tooltips, errors, the Boxes "Coop's helpers" row, the tests
  that pin them);
  of 9 "co:op" literals, 2 were message sentences ("Applies after Coop restarts.", the test
  notification's title) and 7 name the product (menus, window title, app identity, help, Quit
  button, diagnostics). Commands, file names and "the coop command" / "Could not run coop" (the
  program) stay lower case. Added the gui test that fails on the lower-case form.
- 2026-12-12 — added "feedback" for what `coop tasks reopen` takes (task
  2026-12-09-send-a-person-s-review-comments-to-an-agent-reop). Swept docs/ and help.go: no other
  word names it yet.
- 2026-12-01 — created from the owner's pass over `site/docs.html` and the docs pass after it (task
  `2026-12-01-polish-every-docs-page-to-the-owner-s-standard`). Swept README.md, docs/*.md,
  MIGRATING.md, CONTRIBUTING.md and `internal/cli/help.go` for every word in the right-hand column
  and fixed each hit, then had an independent reviewer read all pages against each other, which
  found eight more mixed terms (fixed in 2213e9c5). Frozen headings keep old words
  where other pages link to their anchors ("Isolated-write forks", two MIGRATING headings with
  "by name").
- 2026-12-01 — the last mixed terms are fixed: CLI messages say "filtered networking" and
  "fake value" (7f25b418), and the `loop.yaml` template, `coop help eval ls` and the overview's
  `.agent/` table say "steps" (task `2026-12-01-say-step-not-stage-for-the-sections-of-agent-loo`).
  Four Docker errors that are not only about the filtered mode now name no mode at all.
