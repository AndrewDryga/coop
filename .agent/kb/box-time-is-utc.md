---
name: box-time-is-utc
description: boxes run UTC; the host TZ is forwarded unless box.env, agents/env or a job sets TZ, and rate-limit reset prose parses back in the same zone
subsystem: box
sources: [internal/box/run.go, internal/ladder/limit.go, internal/loop/iteration.go, internal/acpctl/host.go, internal/sessionsvc/job.go]
updated: 2026-12-28
---
The box image's clock is UTC. coop forwards the HOST's timezone into every box as `-e TZ=...`
(`internal/box/run.go`, via `hostTimezone()`), so agents render clock times on your wall clock. A `TZ`
in the env file the box gets (`box.env`, `agents/env`, a controller job's) wins: no `-e TZ` is passed.

Why it matters: a rate-limit message often carries its reset time as PROSE ("try again at 4:28 PM"),
and coop parses that back (`ladder.ParseResetTime`, `internal/ladder/limit.go`) to schedule how long
to wait. A stated zone wins: `(UTC)`, `(GMT)` and `(Z)` read as UTC, a slash-qualified IANA name
such as `(America/Merida)` as that zone, and a short abbreviation such as `(PST)` is refused (zero,
so the caller backs off). Only a time with no zone is read in the location of the `now` it is handed.
Loops and the ACP control pass `box.Timezone(cfg, repo)`, the zone that repo's boxes run in. If the
two differed, the parsed wait would land HOURS off. A remote session's box is a controller job's: it
gets neither `box.env` nor `agents/env`, so the sessions service passes `box.JobTimezone` (the job's
`TZ`, else its project runtime's) through `sessionBoxNow`. If you touch
either the TZ forwarding or the reset-time parser, keep them on the same clock. See
[[sign-in-again-is-actionable]] for the OAuth `expiresAt` clock that rides the same wall time.

## Changelog
- 2026-12-28 — remote sessions read a reset in their job's zone.
- 2026-12-28 — a TZ in box.env or agents/env wins over the host's, and the parser reads in the box's zone.
- 2026-11-17 — described the parser's zone rules: a stated UTC or IANA zone wins, a short abbreviation is refused, time.Local applies only with no zone (audit K1-6; checked ParseResetTime in internal/ladder/limit.go).
- 2026-08-09 — re-verified against the sources; the parser moved verbatim from
  `internal/cli/ratelimit.go` to `internal/ladder/limit.go` (`ParseResetTime`) with the ladder
  extraction. Same `time.Local` anchor, same trap.
- 2026-07-12 — created: box clock is UTC, host TZ forwarded as `-e TZ`; must stay on the same clock as ratelimit.go's `time.Local` reset-time parser.
- 2026-08-10 — the loop half this card's `time.Local` note points at moved again, from
  `internal/cli/ratelimit.go` to `internal/loop/ratelimit.go` (`sleepForLimitAt`'s
  `resetAt.Local().Format`) with the loop-engine extraction. The reset-prose parse itself is still
  `internal/ladder/limit.go`; both re-verified, formatting unchanged.
- 2026-10-17 — link follows the credentials card's rename to sign-in-again-is-actionable.
