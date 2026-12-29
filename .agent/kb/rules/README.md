# .agent/kb/rules — the taste knowledge base

NORMATIVE constraints a change must obey: "do X, not Y." The normative floor of the one knowledge
tree: a card in `kb/` proper is DESCRIPTIVE ("here's how X actually works, and the trap"), a rule
here is a verdict you can fail a review against. A rule may link up to a card for background.

Every rule here started as a correction from the human. That's the intake: a correction becomes a
rule the same day, and the rule outlives the conversation that produced it.

## Reading protocol
Read this INDEX at boot; open a rule ONLY when your change touches its scope. Never bulk-load the
whole directory into a prompt — the index is the routing table, rules are pulled on demand (like
skills and kb cards). The exception is a deliberate full audit (`/review-board`), which reads every
rule against a diff on purpose.

## The check field — a rule wants to stop being prose
`check:` names the command that FAILS when the rule is violated, or `none` when only review catches
it. This is the graduation ladder made visible: a rule with `check: none` is one nobody has
mechanized yet, and

    grep -L 'check: none' .agent/kb/rules/*.md    # rules that gate themselves
    grep -l 'check: none' .agent/kb/rules/*.md    # rules still riding on review

is the honest scoreboard. When a rule becomes mechanically checkable, write the test or the make
target, put its command in `check:`, and say so in the changelog. Never name a command here that
doesn't exist or doesn't actually fail on a violation — a `check:` you can't run is worse than
`none`, because it claims a gate that isn't there.

`make rules-check` holds you to that, so the field takes one of three shapes: `none`, `make
<target>`, or `go test <pkg> -run <Test>` — the last also as a quoted alternation,
`go test ./internal/cli -run 'TestForkApprovalSnapshot|TestForkApprovalSnapshotCopiesUsesAndMCP'`, when two
test families gate one rule. Quote the alternation (the shell would eat a bare bar) and expect every
alternative to be checked against real test functions.

## Validate a rule when you write it
A new rule is a claim about the whole tree, not just the diff that provoked it. Before committing it:

1. **Sweep for existing violations** — run its `check:`, or grep/read the surfaces in `sources:`.
2. **Record what you found** in the changelog: `swept N files, 0 violations` or `3 pre-existing
   violations → fixed here / queued as <task-id>`. A rule that has never been run against the tree
   is a hypothesis.
3. **A rule that fires everywhere or nowhere is wrong.** Hundreds of hits means it's describing a
   convention the codebase doesn't hold — narrow it or drop it. Zero hits, ever, on a rule that
   isn't preventive means it may be describing a problem that no longer exists.

Fixing the violations is usually a SEPARATE task ([[small-work-to-the-queue]]) — the rule commit
carries the rule, not a tree-wide refactor.

## You maintain this KB — directly
No inbox, no human gate. The discipline that replaces it is the metadata: every rule states when it
was last `updated`, what `scope` it governs, the `sources` it constrains, and whether a `check`
gates it — so staleness is obvious at a glance. When you pass through a scope, check its rules
against their `sources`; if one has drifted, re-verify and bump it (with a changelog line) or DELETE
it. A rule that contradicts the code is worse than no rule: it will be obeyed.

## Rule format
One rule per file: frontmatter, the rule, why it exists (cite the correction — that's the evidence),
how to apply it, and a changelog.

```
---
name: <kebab-case-slug>              # = the filename
description: <one line — judged for relevance straight from this index>
scope: <cli-grammar | cli-output | docs | box | loop | scaffold | security | architecture | agent-workflow>
sources: [internal/cli/help.go, …]   # the code/prose this governs — check drift against it
check: make align                    # command that fails on a violation, or `none`
updated: <YYYY-MM-DD>                # last edit
---

# <the rule as an imperative sentence>

<the constraint, then:>

**Why:** <the correction or incident that produced it — quote the human where you can>

**How to apply:** <the specific moves; link siblings with [[name]]>

## Changelog
- <YYYY-MM-DD> — created / what changed (and what you swept it against)
```

## Index

**CLI grammar** — the words the CLI accepts
- [list-verb-ls](list-verb-ls.md) — listing subcommands are `ls`, the only spelling (no `list` alias in v3)
- [destructive-verb-rm](destructive-verb-rm.md) — destructive subcommands are `rm`, the only spelling (no `remove` alias in v3)
- [credentials-not-profiles](credentials-not-profiles.md) — a stored account is publicly a "credential"; "profile" is retired, not aliased
- [offline-not-none](offline-not-none.md) — the no-network mode is publicly "offline" on the flag, in COOP_EGRESS and in project.yaml; "none" is internal only and refused
- [usage-placeholder-style](usage-placeholder-style.md) — usage metavariables use angle brackets and stable names; optionality stays outside the placeholder
- [bare-subcommand-shows-help](bare-subcommand-shows-help.md) — a bare group prints help or its default view, never an empty-token error
- [bare-flag-routes-to-default-view](bare-flag-routes-to-default-view.md) — a leading flag where a subcommand goes routes to the group's default listing
- [menus-offer-only-accepted-tokens](menus-offer-only-accepted-tokens.md) — an interactive menu shows only the tokens the parser accepts, and names an unknown answer instead of dropping it
- [acp-connects-before-selection](acp-connects-before-selection.md) — coop acp and coop fork <name> acp connect without a target so the editor can expose its live selectors

**CLI output** — what the terminal shows
- [usage-leads-with-limits](usage-leads-with-limits.md) — quota bars first, estimate last; account details hold coverage facts, no blanket footers
- [cli-text-is-plain-english](cli-text-is-plain-english.md) — plain CLI and website copy that preserves facts, commands and safety details
- [say-what-changed-not-who-asks](say-what-changed-not-who-asks.md) — a file or project never "requests" or "asks for" anything; say what changed and whether it is approved
- [installer-output-is-spaced-and-actionable](installer-output-is-spaced-and-actionable.md) — installer progress and shell instructions use readable blocks, with separate start/help examples
- [selectors-need-a-real-choice](selectors-need-a-real-choice.md) — hide already-selected singleton dropdowns while retaining native state
- [acp-thread-messages-are-structured](acp-thread-messages-are-structured.md) — a thread message has its title alone on a line, short paragraphs, and each command to run as a fenced code block
- [acp-waits-and-switches-are-visible](acp-waits-and-switches-are-visible.md) — announce automatic quota fallback and every newly queued account wait
- [login-guidance-at-provider-start](login-guidance-at-provider-start.md) — put sign-in guidance below Starting and separate success from shutdown
- [help-output-style](help-output-style.md) — UPPERCASE help headings, aligned command rows, practical prose and numbered how-tos
- [example-names-read-as-names](example-names-read-as-names.md) — an example fork name in help is never a co:op command, fork verb or provider name
- [command-output-tiers](command-output-tiers.md) — unprefixed human output, truthful progress, useful results, and readable consequences
- [loop-output-is-task-centered](loop-output-is-task-centered.md) — grouped loop setup, dim task banners, real queue counts and canonical per-attempt targets
- [task-watch-shows-work-not-workspace-ownership](task-watch-shows-work-not-workspace-ownership.md) — tasks watch renders task-affecting activity, never an idle workspace reservation by itself
- [no-color-in-width-fields](no-color-in-width-fields.md) — pad plain text to the column width, then style; never style inside `%-16s`
- [entity-blocks-with-labeled-fields](entity-blocks-with-labeled-fields.md) — useful facts first; compact comparison tables, labeled permission and role details
- [tag-exceptions-not-every-row](tag-exceptions-not-every-row.md) — tag only the exceptional row; explain the scheme once in a dim caption
- [inspection-reports-exceptions-only](inspection-reports-exceptions-only.md) — an inspection leads with what happened and prints exceptions only; a qualification prints the checks it proved
- [report-blocks-stand-apart](report-blocks-stand-apart.md) — in a sectioned report a reason or remedy block is its own paragraph, context sits right under its line, and side notes get their own section after the results
- [list-output-echoes-source](list-output-echoes-source.md) — list output echoes the canonical shape and separates grouped sections with whitespace
- [spinner-frames-animate-one-object](spinner-frames-animate-one-object.md) — spinner frames are successive states of one recognizable object
- [nonzero-progress-segments-stay-visible](nonzero-progress-segments-stay-visible.md) — a positive live or blocked count always gets at least one bar cell

**Docs**
- [public-walkthroughs-have-reader-proof](public-walkthroughs-have-reader-proof.md) — public walkthroughs need a coherent worked path, observable checkpoints and adversarial reader review
- [public-release-notes-are-product-focused](public-release-notes-are-product-focused.md) — record actual published releases, product changes and user actions, not failed attempts or internal decisions
- [align-trailing-comments](align-trailing-comments.md) — trailing `#` comments in an example line up in one column
- [docs-bold-sparingly](docs-bold-sparingly.md) — bold marks structure, never mid-sentence emphasis, never inline code
- [docs-say-it-once](docs-say-it-once.md) — write for a capable reader; say each thing once in the sentence you would write to a colleague, with no over-explaining or twisted wording
- [owner-copy-is-verbatim](owner-copy-is-verbatim.md) — build with the owner's exact words; suggest other wording as a question, and never swap it in because the owner said "go" to a bundle
- [docs-layout-three-quiet-columns](docs-layout-three-quiet-columns.md) — docs pages use three columns across the whole page; the menu and the page's contents never share one, side columns stay quiet, the article keeps its width and type
- [docs-one-word-per-thing](docs-one-word-per-thing.md) — one term for each thing across the README, docs, help text and messages; the table of terms to use and the words they replace
- [docs-pages-live-in-one-menu](docs-pages-live-in-one-menu.md) — every public docs page has one entry in the one menu, and published docs are linked on the site, never as a detour to GitHub
- [docs-describe-the-current-product](docs-describe-the-current-product.md) — README and guides describe the product as it is today; what only older releases need stays in code, MIGRATING.md or CHANGELOG.md
- [readme-shots-use-current-app](readme-shots-use-current-app.md) — capture the README gallery with the current Mac build and check for drift before release
- [site-external-links-nofollow](site-external-links-nofollow.md) — every link off coop.dryga.com opens in a new tab with rel="nofollow noopener"; the site generator (tools/gendocs) adds both, never the page by hand
- [site-ryker-product-link](site-ryker-product-link.md) — website Ryker links point to https://ryker.emisar.dev
- [site-emisar-production-pitch](site-emisar-production-pitch.md) — connect unattended sandbox work to controlled access to real production environments when promoting Emisar
- [site-product-cards-match-page](site-product-cards-match-page.md) — feature Emisar on sandbox and Ryker on orchestrator with original brand artwork and a useful example
- [case-figures-outside-case-blocks](case-figures-outside-case-blocks.md) — a homepage figure sits above or below its case's block, never inside it; a chapter gives every case a figure or none
- [coop-logo-stays-minimal](coop-logo-stays-minimal.md) — preserve the approved Contained entrance geometry and co:op amber/cyan palette across brand surfaces
- [site-stories-use-mobile-cards](site-stories-use-mobile-cards.md) — mobile landing stories pair their pinned animation with readable sticky cards

**The box**
- [task-history-keeps-boxes-usable](task-history-keeps-boxes-usable.md) — archived notes leave room for live work when opening a box
- [acp-saves-follow-working-files](acp-saves-follow-working-files.md) — keep ordinary editor saves live while protecting the user's staged work
- [boxes-share-one-folder](boxes-share-one-folder.md) — a box's private checkout follows the project by itself; finished work is never left waiting for a person
- [update-prepares-the-effective-project-image](update-prepares-the-effective-project-image.md) — updates use installed definitions and effective mode; missing project builds are handled before slow setup
- [box-logins-device-code](box-logins-device-code.md) — boxed agent logins use device-code/paste flows; browser OAuth hangs in a container
- [box-toolchain-on-login-path](box-toolchain-on-login-path.md) — a box toolchain goes on the login PATH too, not just `ENV PATH`
- [isolate-state-dont-serialize](isolate-state-dont-serialize.md) — when shared state breaks concurrency, isolate the state; never lock the users of it

**The loop**
- [loop-completion-refusals-keep-work-moving](loop-completion-refusals-keep-work-moving.md) — immediate completion feedback and bounded safe repair keep unattended work moving without weakening acceptance
- [workers-run-tests-reviewers-request](workers-run-tests-reviewers-request.md) — loop workers execute verification once; reviewers inspect the handoff and request missing checks through rework
- [provider-reset-timezones-preserve-iana](provider-reset-timezones-preserve-iana.md) — preserve exact provider reset zones; parse safe IANA names and reject ambiguous abbreviations

**Scaffolding**
- [scaffold-fits-the-repo](scaffold-fits-the-repo.md) — `coop init` generates for the detected stack and stays neutral when it detects nothing
- [scaffold-config-reads-well](scaffold-config-reads-well.md) — scaffolded config leads every field with its comment and works as-is

**Security**
- [forks-snapshot-parent-approvals](forks-snapshot-parent-approvals.md) — creation-only snapshots preserve approved inputs with fresh fork identities; later parent grants never carry over
- [linked-worktree-network-approval](linked-worktree-network-approval.md) — reuse the main checkout’s network approval only for a verified Git worktree with the same policy
- [case-exposure-has-persistent-approval](case-exposure-has-persistent-approval.md) — require explicit coop approve --case-exposure for mount-fallback file access without granting future paths or policy writes
- [restricted-project-builds-are-explicit](restricted-project-builds-are-explicit.md) — only a person approves new project build files; restricted launches rebuild by themselves only the exact files already approved
- [eval-oracles-outside-agent-authority](eval-oracles-outside-agent-authority.md) — hidden eval material stays outside mounts, Git history, images, caches and every candidate tool path
- [ignored-hidden-paths](ignored-hidden-paths.md) — keep tracked editor settings writable for Git review and isolate ignored hidden paths without opening their siblings
- [project-edits-request-access](project-edits-request-access.md) — one host approval grants requested access; check before execution and enforce agent/service permissions without approving ordinary edits
- [coopignore-read-only-in-boxes](coopignore-read-only-in-boxes.md) — keep .coopignore readable but read-only in every box, with ordinary host editing and no policy-approval workflow
- [hidden-files-are-not-scanner-exceptions](hidden-files-are-not-scanner-exceptions.md) — .coopignore hides files from agents; only exact reviewed .coopsecretsignore findings dismiss scanner warnings
- [filtered-service-startup-is-approved](filtered-service-startup-is-approved.md) — filtered auto-start runs only reviewed services and dependencies, without widening network grants or touching unrelated services
- [filtered-services-share-network-restrictions](filtered-services-share-network-restrictions.md) — agent-controlled services obey network restrictions while ordinary code and image updates stay live; elevated host-data grants pin the image
- [destructive-confirm-gate](destructive-confirm-gate.md) — every unrecoverable delete routes through the one shared `ui.DestroyGate`
- [renew-before-access-only-projection](renew-before-access-only-projection.md) — refreshable credentials renew in one canonical host authority before and during brokered runs
- [ryker-remote-model-custody](ryker-remote-model-custody.md) — Ryker keeps raw model credentials and grants remote workers temporary proxy access
- [network-authority-is-proven-not-passed](network-authority-is-proven-not-passed.md) — a filtered child proves owner-private authority; controller grants are admitted once, never passed to the child
- [provider-bundles-carry-function-not-chatter](provider-bundles-carry-function-not-chatter.md) — a provider bundle grants what the client needs to function; its update/telemetry chatter is switched off in the box, never granted and never hidden
- [run-teammates-share-credential-boundary](run-teammates-share-credential-boundary.md) — protect credentials at the run boundary; teammates share selected routes, while mutually untrusted agents use separate boxes
- [secret-scan-literals-not-refs](secret-scan-literals-not-refs.md) — the scanner flags literal credentials and never references to them; precision is the product

**Architecture**
- [usage-history-covers-requested-window](usage-history-covers-requested-window.md) — lifetime scan budgets must not omit recent token use; caches preserve request accounting
- [replacements-remove-old-paths](replacements-remove-old-paths.md) — simplification removes obsolete configuration, adapters and callers in the same change
- [model-is-the-rotation-axis](model-is-the-rotation-axis.md) — every rotation and fallback surface uses the same target grammar; accounts are part of a target, never a second axis
- [acp-empty-thread-reopen](acp-empty-thread-reopen.md) — a missing transcript for a known empty editor thread starts a session under the same editor ID
- [loop-failover-profiles](loop-failover-profiles.md) — loop, editor ACP, and remote sessions share target rotation but keep distinct continuation semantics
- [agents-are-one-file](agents-are-one-file.md) — a coding agent is one self-registering file in `internal/agent`, never a switch elsewhere
- [internal-import-dag](internal-import-dag.md) — a new internal import edge is an architecture decision — the allowlist test and this card move in the same commit
- [transport-bounds-do-not-abort-valid-work](transport-bounds-do-not-abort-valid-work.md) — bound retained state and single payloads, never the cumulative volume of valid work
- [controller-can-read-job-output](controller-can-read-job-output.md) — controllers can read complete job check output automatically; bounded responses never leave only a tail
- [repository-refresh-bounds-stalls-not-catch-up](repository-refresh-bounds-stalls-not-catch-up.md) — bound a stalled repository refresh without treating a normal catch-up fetch like one remote lookup
- [structured-output-is-runtime-enforced](structured-output-is-runtime-enforced.md) — a structured-output schema is durable execution control, validated before completion, never prompt-only advice
- [design-for-shared-checkout-not-forks](design-for-shared-checkout-not-forks.md) — outside agents and `coop loop` share one checkout; forks are optional, never the assumed context of a design
- [host-git-submodule-boundary](host-git-submodule-boundary.md) — explicit per-child deletion checks and exact review of dynamic Git constructors
- [hermetic-git-tests](hermetic-git-tests.md) — a test that runs git pins `GIT_CONFIG_GLOBAL` *and* `GIT_CONFIG_SYSTEM`; identity envs alone still let the host's config in
- [test-binaries-isolate-coop-state](test-binaries-isolate-coop-state.md) — every test binary that links config, forkspace or tasks runs under `teststate.Isolate`; a test never points co:op at the developer's real folders
- [one-upgrade-for-old-state](one-upgrade-for-old-state.md) — co:op reads one version of each on-disk format and refuses any other in plain words, the session store on workers included; coop sessions check answers for a worker before a swap

**Agent workflow** — how an agent works here, not what it ships
- [delegate-routine-work](delegate-routine-work.md) — choose preset roles around the work and keep large inputs with the model doing it
- [route-within-model-access](route-within-model-access.md) — keep preset work within the account's confirmed access, including helpers and fallbacks
- [live-provider-evidence-is-optional](live-provider-evidence-is-optional.md) — live provider suites run on demand; no gate, release or committed report depends on them
- [eval-spend-gates-follow-account-billing](eval-spend-gates-follow-account-billing.md) — eval spending gates follow selected account billing; included subscription allowance needs no new spending prerequisite
- [full-product-audits-use-every-feature](full-product-audits-use-every-feature.md) — a full audit manually exercises each advertised supported feature on claimed platforms and labels unrun paths honestly
- [audit-findings-need-practical-impact](audit-findings-need-practical-impact.md) — check what co:op already does and show the practical difference each recommendation would make
- [design-for-real-requirements](design-for-real-requirements.md) — justify complexity with real impact and make design changes required by current behavior
- [batch-delegated-editorial-decisions](batch-delegated-editorial-decisions.md) — finish delegated editorial work in coherent batches; ask only about material choices
- [blocked-decisions-are-plain-and-long-term](blocked-decisions-are-plain-and-long-term.md) — a decision.md says in plain English why it is blocked and what to decide, and recommends the option best for the product long term
- [batch-slow-gates-when-requested](batch-slow-gates-when-requested.md) — validation matches the changed surface; unrelated slow suites run only when the requested outcome needs them
- [requested-outcome-controls-stopping](requested-outcome-controls-stopping.md) — full implementation requests continue past verified slices through the requested final acceptance criteria
- [run-the-real-invocation-last](run-the-real-invocation-last.md) — a green gate is not proof a feature works; the last check is the user’s own command, in a real repo, after the last commit
- [cleanup-keeps-working-features](cleanup-keeps-working-features.md) — a cleanup removes only what nothing can reach or run; a feature that works today stays unless the owner names it for removal
- [fix-the-bug-not-the-feature](fix-the-bug-not-the-feature.md) — root-cause the misbehavior; deleting the feature is never the fix without the human
- [gate-is-one-recipe](gate-is-one-recipe.md) — Make owns the broad check union and its CI partitions, never a second workflow check list
- [small-work-to-the-queue](small-work-to-the-queue.md) — ready work goes to `00_todo/`; only the genuinely large or unscoped goes to the backlog
- [task-folders-keep-evidence-not-bulk](task-folders-keep-evidence-not-bulk.md) — a task folder keeps evidence, never rebuildable bulk (record commit, sha256 and build command); scratch goes in `tmp/`; only the layout sits at the queue root
- [static-bounded-supervision](static-bounded-supervision.md) — supervised long commands keep output static and only a bounded excerpt in context
- [read-a-mutation-result-whole](read-a-mutation-result-whole.md) — a state-changing command's result is read whole, or its effect checked, before it is ever re-run
- [agent-instructions-use-in-box-capabilities](agent-instructions-use-in-box-capabilities.md) — agent-facing instructions name in-box capabilities, never host-side lifecycle commands
- [shell-guards-fail-closed](shell-guards-fail-closed.md) — a shell guard checks every command's status and fails CLOSED on ambiguity; a script that fails open says so in its header
- [every-list-stays-reachable](every-list-stays-reachable.md) — every list in the desktop app and the CLI reaches every item, and its work grows with what is shown, not with project size
- [gui-problems-use-the-notice](gui-problems-use-the-notice.md) — in the desktop app a caution or an error uses the notice component, never a bare sentence between other elements
- [gui-confirm-by-what-is-lost](gui-confirm-by-what-is-lost.md) — a desktop action confirms by what it loses: the shared confirm card, a second press within 6 seconds, or nothing for what can be restored
- [desktop-motion](desktop-motion.md) — keep activity labels steady and indicators smooth without faster window polling
- [desktop-chat-actions](desktop-chat-actions.md) — keep completed chat actions closed across restarts and leave failed attempts retryable
- [desktop-turn-progress](desktop-turn-progress.md) — save streamed replies, time active tools and bound Stop to its own turn
- [gui-reuse-existing-surfaces](gui-reuse-existing-surfaces.md) — reuse desktop controls, add no panel or row an existing element can carry, and give detailed investigations a navigable page
- [gui-clipped-labels](gui-clipped-labels.md) — reveal the full text of shortened desktop labels on hover
- [gui-draw-only-what-the-person-can-use](gui-draw-only-what-the-person-can-use.md) — no line that only says nothing is wrong and no note the person cannot act on; an empty state shows nothing or the next step
- [gui-actions-run-in-the-app](gui-actions-run-in-the-app.md) — a button acts in the app; a terminal only after a failure that needs one or on request; background work is listed in the bottom bar, not opened as a tab
- [gui-actions-are-small-buttons-on-their-thing](gui-actions-are-small-buttons-on-their-thing.md) — an action is a small button on what it changes, a way back a small button at the left, the owed answer the panel's main control, a status line's action a quiet dashed link
- [gui-one-icon-one-meaning](gui-one-icon-one-meaning.md) — one icon has one meaning and one meaning has one icon; the table of fixed glyphs
- [gui-colors-keep-one-meaning](gui-colors-keep-one-meaning.md) — cyan working, green finished, yellow waits for the person, amber the main button and selected tab, red only on failure and the destructive button
- [gui-controls-keep-their-place](gui-controls-keep-their-place.md) — a control that cannot be used now stays in its place, dim, with its reason on hover; one that can never work is not drawn
- [gui-rare-detail-on-hover](gui-rare-detail-on-hover.md) — rarely needed detail shows on hover (and Tab) of the line that sums it up, not as rows on the page
- [gui-times-read-as-time-ago](gui-times-read-as-time-ago.md) — a time on a card is time ago with the full date on hover, through `ui::ago`
- [gui-rows-leave-out-the-chosen-scope](gui-rows-leave-out-the-chosen-scope.md) — a card or row does not repeat the chosen project's name; one shared rule decides
- [gui-a-gesture-moves-one-area](gui-a-gesture-moves-one-area.md) — a wheel or gesture moves only the area under the pointer; a pinch zooms what can zoom
- [gui-placeholders-are-the-apps-words](gui-placeholders-are-the-apps-words.md) — a field's placeholder is the app's own fixed words, never text read from a file, an agent or a command
- [desktop-package-build](desktop-package-build.md) — verify the packaged desktop build when changing feature-gated GUI code
- [desktop-selection-scope](desktop-selection-scope.md) — keep Git actions and commit drafts within the reviewed selection
- [project-conversation-scope](project-conversation-scope.md) — keep a project conversation and its actions inside that project
- [desktop-starts-selected-project](desktop-starts-selected-project.md) — start the selected dev server even when a dependency is already running, and group published ports by owner
- [desktop-approvals-are-native](desktop-approvals-are-native.md) — the desktop app answers every approval in its own panel from coop's JSON review and digest, never in its console
- [gui-destinations-read-as-addresses](gui-destinations-read-as-addresses.md) — the desktop app writes a network destination as protocol, host and port (tls://example.com:443, TLS, TCP), never in softened words such as "secure web"
- [gui-say-each-fact-once](gui-say-each-fact-once.md) — the desktop app shows a fact once on a page: no notice, count or line that repeats what a row next to it already says
- [gui-git-controls-name-their-command](gui-git-controls-name-their-command.md) — a desktop control that runs Git or coop on the repository says in plain words what it does and names the command it runs
- [gui-a-fix-covers-every-state](gui-a-fix-covers-every-state.md) — a design fix agreed for one state of a desktop view is applied in every state of that view in the same change
- [gui-numbers-carry-no-doubt-signs](gui-numbers-carry-no-doubt-signs.md) — the desktop app shows the number it has: no "≥" and no "incomplete" wording beside a count or a cost
- [gui-unasked-network-calls-reach-known-addresses](gui-unasked-network-calls-reach-known-addresses.md) — a network call the desktop app starts on its own goes only to an address a press of the person's has reached before
- [gui-type-roles](gui-type-roles.md) — desktop text keeps its role's style: size and line height together from theme.rs, three shipped weights, Menlo only for what a person copies or types, even figures, real punctuation in the app's own words
