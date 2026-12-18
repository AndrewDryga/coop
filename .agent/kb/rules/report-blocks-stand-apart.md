---
name: report-blocks-stand-apart
description: "in a sectioned report a reason or remedy block is its own paragraph, context sits right under its line, and side notes get their own section after the results"
scope: cli-output
sources: [internal/cli/doctor_report.go, internal/cli/doctor.go, internal/cli/approved_doctor_test.go, internal/ui/section.go]
check: "go test ./internal/cli -run TestApprovedDoctorReports"
updated: 2026-12-18
---

# Keep a report's blocks apart: one paragraph per block, context under its line, side notes last

In a report made of sections and rows (`coop doctor`):

- A row with a block under it (a reason after a blank line, a remedy, a closing sentence) is its own
  paragraph. If another row follows in the same section, a blank line comes first; the next `✓`
  never sits directly under the block's last line.
- Context that explains a line, such as why the sandbox used mount protection, sits directly under
  that line, two spaces further in, with no blank lines. It is not a finding, so it does not get
  the finding's blank-line block.
- A note about something other than the command's subject (where co:op's settings sync) goes in its
  own section after the results, never between the header and the first section.
- Name a thing once. The Alpine stand-in is named by its warning, not also by an `Image:` line.
- Never two blank lines in a row, and a column-zero line always follows a blank line.

**Why:** on 2026-11-30 the owner pasted a `coop doctor` run and said "I think this output is messy".
The filesystem line's reason sat eight spaces in after a blank line and ran straight into
`✓ .env is hidden`. The Dropbox note was glued under the warning's `Run coop build` line and
followed by two blank lines. `Image: alpine` repeated the warning below it. The approved transcript
for a root image (18f) had the same run-in: the remedy line, then `✓ Linux capabilities are
removed`.

**How to apply:** render rows through `doctorRow.print`, which says whether a row ended in a block;
`doctorReport.print` adds the blank line when another row follows. Add context as a `doctorInfo`
row (its reason and details print right under it). Put host notes in a section of their own, added
to the report after the checks. `assertDoctorLayout` in `approved_doctor_test.go` checks every
approved doctor report for a row under a block, two blank lines and a glued column-zero line.

See also [[command-output-tiers]] (blank lines between sections, six-space causes) and
[[inspection-reports-exceptions-only]] (a qualification prints the checks it proved).

## Changelog
- 2026-11-30 — created from the owner's correction. Fixed doctor's row spacing, the filesystem
  line, the settings-sync note (now the `Settings folder` section) and the stand-in's `Image:`
  line; approved 18b, 18f, 18q–18s updated, 18v, 18w and 18x (the kernel line's AppArmor note)
  added. Swept every `testdata/**/*.txt` transcript in the repository with the same
  row-under-block and double-blank checks: 0 other hits. A mutation that restored the old spacing
  failed the check on 18b and 18f. One sibling is queued
  (2026-11-30-say-why-filesystem-protection-used-mounts): when no specific cause applies, the
  mounts line's reason only repeats the label.
