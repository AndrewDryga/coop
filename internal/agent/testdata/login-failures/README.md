What the pinned provider clients print when their login is refused, captured 2026-09-19 in the
`coop-clients` image with no real credentials (none, or a fake key; Grok against the replay issuer),
in the structured output mode the loop and the role wrappers run them in. The Claude and Codex
`not-logged-in` and `rejected-key` captures were re-taken on 2026-11-21 from Claude Code 2.1.330 and
Codex 0.170.0 (no key, or a fake one, against the real API). `<provider>-<case>.stdout`
is the client's stdout, `.stderr` its stderr; a missing `.stderr` was empty. Claude reports it only on
stdout, in its JSON result. On 2026-12-12 Claude Code 2.1.346, Codex 0.176.1 and 0.177.3, and agy
1.5.30 printed the same rejected-key output as the versions before them, against a local listener,
offline. So did Claude Code 2.1.353, Codex 0.178.0 and agy 1.6.1 on 2026-12-19.
On 2026-12-26 the same offline check with Claude Code 2.1.358, Codex 0.180.0 and agy 1.6.5
confirmed that the rejected-key errors still match.

`codex-workspace-routing.stdout` retains only the final stable error events captured from
Codex 0.159.2 on 2026-10-01 with a closed synthetic ChatGPT credential. Reconnect counters,
timestamps, request IDs and model-list/refresh chatter are omitted; no real credentials were used.

`antigravity-rejected-key` is agy 1.5.24 refusing an invalid Gemini API key, reconstructed from the
2026-12-05 qualification run (no real credentials): `.stderr` holds the `error:` line agy logged for
that refusal and its `AGY_ERROR` line in the binary's own format; `.stdout` is the stream-json run
shape the qualification recorded (init, the echoed prompt, then a result whose status is not
SUCCESS and whose error carries the provider's message). Replace both with a byte capture from the
`coop-clients` image when one is taken.
