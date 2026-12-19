---
name: gui-git-controls-name-their-command
description: a desktop control that runs Git or coop on the repository says in plain words what it does and names the command it runs
scope: architecture
sources: [gui/src/views/review.rs, gui/src/views/checkout/composer.rs, gui/src/live.rs, gui/src/model.rs]
check: none
updated: 2026-12-19
---

# A Git control says what it does and names its command

A button or menu row of the desktop app (`gui/`) that runs Git, or a coop command that moves
commits, keeps its plain label and also names the command: as the note of a menu row
(`git pull --ff-only`) and as the last line of a button's tooltip ("Runs git push."). A person who
knows Git must be able to tell a fetch from a pull from a rebase without pressing the button.

A failure of such a command is one plain sentence with what to do next, not Git's own clipped
lines. `model::git_failure` maps the common cases; the copy button keeps all that Git printed.

**Why:** the owner, 2026-12-19, on the branch menu: "power users should be always able to
understand what button means? does it pull or what it does?", then "fix that for all git related
buttons", and on "cannot pull with rebase: You have unstaged changes": "can we make sure all our
error messages are formatted nicely?".

**How to apply:** a new control that runs `git` or `coop fork`/`coop sign` gets the command in its
menu note or tooltip in the same change. The command text is fixed words in the app, never built
from a project's or an agent's text. A new Git failure a person can hit gets a sentence in
`git_failure` and a line in its test.

## Changelog
- 2026-12-19 — written after the polish round. Swept `gui/src/views/review.rs` and the commit
  composer: the branch menu rows, Update from the remote, Sign, Push, Merge, Run checks, Stop loop
  and Commit now name their command. Not done: Undo, Stage, Discard and Delete name no command yet.
  The pull also passes `--no-rebase`, so a person's `pull.rebase` setting cannot turn Get the
  latest into a rebase.
- 2026-12-19 — the branch menu added the same day follows the rule: its rows name `git switch`,
  its Create button `git switch -c`, and its delete button and confirm card `git branch -d`.
