---
name: doctor-report-accounting
description: how `coop doctor` counts — the 40 or 43 checks, the outcomes a row can have, and why a failed probe adds one failure plus the checks it was carrying
subsystem: doctor
sources: [internal/cli/doctor.go, internal/networkstate/unretained.go, internal/cli/doctor_report.go, internal/cli/doctor_checks.go, internal/cli/doctor_ssh.go, internal/box/ssh_doctor.go, internal/cli/doctor_test.go, internal/cli/approved_doctor_test.go, tools/gendocs/scenes.go, Makefile]
updated: 2026-12-28
---

`coop doctor` is the one command whose point IS the ledger: the person asked coop to perform
checks, so every check it performed is printed. (A passive inspection elsewhere shows facts, not a
list of successful lookups.)

The inventory is a table, not prose: `doctorSecretChecks`, `doctorKernelChecks`, `doctorHostChecks`,
`doctorCredentialChecks` and `doctorCloneChecks` in doctor_checks.go carry each check's stable id
and its two labels (held / did not hold). The probes emit `RESULT PASS|FAIL <id>`; the wording
lives only in the table, so a reworded label cannot change what was measured. 40 ordinary checks
on a real image, a Docker runtime and a readable process cap with mount protection; 43 when the
sandbox reports kernel protection, which adds the three `doctorKernelChecks` (approved 18q).

The `SSH access` section (doctor_ssh.go) carries three checks from one probe box: the box's
`ssh -V` is OpenSSH 8.9 or newer (older sends no session-bind, so the proxy refuses every sign-in),
`ssh-add -l` lists only the allowed key, and `ssh-add -D` is refused and recorded while doctor's
agent keeps both keys. The box gets the real helper channel through `RunSpec.SSHAgentProbe`: a
`sshagent.Proxy` over an in-process keyring holding two throwaway keys, so the person's agent is
never touched and no box.ssh, SSH files or SSH log are used. Not Docker → skipped with the reason;
the Alpine stand-in → skipped. After the checks, uncounted `doctorNote` rows add the person's side:
no agent, an unreachable one, one holding no keys, this project's box.ssh waiting for approval, or
an approved key the agent does not hold (`box.ProjectSSH`; offline config compares none).

Row outcomes (doctor_report.go), because the easy version lies:
- `doctorPass` / `doctorFail` — it ran.
- `doctorSkip` — deliberately not checked HERE (Alpine fallback, an unreadable limit).
- `doctorNotApplied` / `doctorDisabled` — this runtime does not apply the limit / somebody
  switched it off. Different statements, different verdict clauses.
- `doctorProbeFail` — the probe died: ONE failure plus `covers` checks counted as uncompleted, so
  the totals still add to 40 (or 43) instead of shrinking into something that reads clean.
- `doctorUnrun` — checks a failure elsewhere prevented; neither performed nor skipped.
- `doctorNote` — the abandoned-box survey, the leftover run folder count
  (`box.LeftoverRunFolders`) and the network store's files no retention rule removes, by kind
  (`networkstate.Evidence.UnretainedFiles`; it only counts, and any unreadable run record makes it
  a "Could not count" note), outside the tally entirely.
  The same goes for what stops every launch in the person's own project (`launchProblems`:
  project.yaml, a folder that holds co:op's settings, mcp.json) and a home disk with under 5 GB
  free (`reportDiskSpace`): doctor's checks run in doctor's own project, so they pass beside both.
- `doctorInfo` — neutral context, also uncounted: the filesystem backend (`filesystemRow`, with a
  mount fallback's cause on the line under it) and the `Settings folder` section that says when
  co:op's settings sync through Dropbox or another service. Selection is not a successful isolation
  check and does not earn a warning icon.

Layout ([[report-blocks-stand-apart]]): `doctorRow.print` reports whether a row ended in a block
(a reason, remedy or closing sentence), and `doctorReport.print` puts a blank line before the next
row in that section. Context prints right under its line with no blank lines. Host notes (settings
folder, box survey, leftover run folders) are sections added after the checks; only the
stand-in's warning sits between the header and the first section. `assertDoctorLayout` checks every approved report.

`doctorSections` opens the seven sections in print order, and both `cmdDoctor` and the approved-report
fixtures go through it — a check cannot land in one section for a real run and another for the
transcript that is supposed to prove it. Rendering is a pure function of the measurements, which is
why `internal/cli/testdata/approved/18*.txt` pins every report without a container runtime.

A fallback run that performed what it could still exits 0; it just never claims full isolation.

The synthetic project in `buildFixture` is mounted for a probe that may run as a different UID.
It explicitly sets root/subdirectory traversal and seeded-file read modes after creation;
`MkdirAll` and `WriteFile` alone inherit the caller's umask and can leave a private-umask
fixture unreadable inside the box.

Secret checks read actual bytes: denial and empty mount shadows both pass. The directory check
also reads its known child, so hiding names alone cannot pass. Exact public file reads and a public
directory listing must succeed; missing tools or blanket read denial cannot produce a clean report.
The host-side regression runs that same shell probe, so its `cat` and `ls` readers both belong
in `TEST_HOST_PROGRAMS`. Omitting `ls` made all three normal visibility cases fail only in
minimal-PATH CI; the broken-readers case must keep proving the positive controls fail closed.

Credential fixtures start owner-private (0700 directories, 0600 files); the selected provider has
valid inert OAuth and identity input with distant expiry, imported through fresh host sign-in
before launch. Ordinary launch projects only a public broker selector. The in-box probe requires readable native
state, rejects host canary bytes (read errors fail closed), and checks peer directories are absent.
Offline runs deliberately have no broker selector. On Linux, the Alpine
fallback credential probe runs as the fixture owner's UID/GID: root without DAC_OVERRIDE cannot
traverse a foreign-owned private bind. A real image keeps its configured USER so doctor still
detects incompatible image ownership. Docker Desktop has a different host UID mapping.

The offline check requests networking under the offline policy. It reads
the Linux `IFF_UP` bit for each interface. Docker Desktop can list dormant
tunnels and a bonding control file even in an isolated box. Only loopback
may be up. An incomplete read cannot earn a pass.

## Changelog

- 2026-12-28 — added the launch problem and low disk notes, outside the tally.
- 2026-12-25 — Checked LinuxKit offline results against interface flags and covered a live tunnel and a failed read.
- 2026-12-14 — a host note counts the network store's files no retention rule removes, by kind
  (task 2026-12-14-report-network-store-files-no-retention-rule-cov).
- 2026-11-30 — added the `SSH access` section (three checks, 40/43 totals, approved 18y–18z2) and its
  uncounted host notes (box.ssh task, slice 7).
- 2026-11-30 — the owner called a real run messy. Rows after a block now start after a blank line,
  the filesystem line's cause sits under it, the settings-sync note moved from above the checks to
  its own `Settings folder` section (approved 18v, 18w), and the stand-in is no longer also named
  by an `Image:` line.
- 2026-11-17 — named the fifth table (`doctorKernelChecks`) and the 40-check total under kernel
  protection; the card said 37 always (audit find C1-13).
- 2026-11-03 — added the leftover run folder note (approved 18p), host hygiene outside the tally.
- 2026-11-02 — added the doctor probe's required `ls` reader to the minimal test PATH;
  reproduced the existing visibility regression before fixing the host-tool inventory.
- 2026-11-01 — removed empty-decoy metadata assumptions for BPF denial, retained public/negative
  controls and the 37-check total, and added uncounted backend/fallback context. The user approved
  doctor/docs polish; updated the directory label and matching approved transcripts together.
- 2026-10-09 — reproduced stale legacy fixtures failing native custody checks. Updated fixture,
  broker/grant and Grok isolation checks, offline behavior and approved report totals; retained
  real-image USER and added independent fixture/probe refusal regressions.
- 2026-09-30 — exact-source release CI exposed the Alpine fallback's Linux owner mismatch;
  scoped probe argv and its regression preserve real-image USER and private credential modes.
- 2026-09-25 — a private-umask Ubuntu gate exposed doctor fixture files/subdirectories masked
  to owner-only despite a world-traversable root. Explicit fixture modes and nested-directory
  regression restore a readable non-owner probe without changing report semantics.
- 2026-09-17 — Podman removed as a runtime; the hardened-runtime count is Docker's.
- 2026-09-11: created with the check tables, the row outcomes and the counting rule. Verified
  against doctor.go, doctor_report.go and the approved 18a–18k fixtures.
