---
name: acp-trace-redaction
description: redact MCP env/header value spans before trace truncation without changing the forwarded wire
subsystem: acp
sources: [internal/acpproxy/trace.go, internal/acpproxy/trace_mcp.go, internal/acpproxy/trace_mcp_test.go, internal/acpproxy/proxy.go, internal/secretscan/tool_inputs.go]
updated: 2026-12-24
---

`forwardClientControlled` traces editor and replay frames before parsing or MCP projection.
`traceLine` therefore calls `redactTraceMCP` on its logging copy before applying the line cap.
Every `params.mcpServers[*].env[*].value` and `.headers[*].value` becomes `[REDACTED]`.
For a top-level JSON-RPC batch, the same paths are visited in every member before any protocol
refusal; ordinary members and separators remain intact.
The logging copy also masks structured `input_values` using the session activity filter.
A tool result may carry JSON in a string, for example a text block or a serialized argument.
Parse JSON fragments even when a timestamp, log label or trailing prose surrounds them.
Skip log labels and bound speculative fragment parses to 256 per string. Cover tool
titles before saving and when replaying legacy permission events. Bound decoded candidates to four
layers and 8 MiB. Beyond that, omit the candidate string. Only changed strings are
re-encoded. Duplicate fields, number spelling and surrounding whitespace survive.
The forwarded input is never modified. Decoded keys match escaped spellings as well.

A trace can start mid-turn. Record the sizes of streamed text and terminal data
instead of their payloads. One frame can hold the key and a later frame just
the secret. Keep metadata, including the terminal ID, visible. The fast path
recognizes the same case variants as the field decoder and defers to it on
Unicode escapes. Malformed candidate
JSON is logged as a fixed omission marker rather than falling back to raw secrets. This is not a
general secret scrubber: prompts, tool results, URLs and command arguments still need care when
sharing traces. Existing trace files are not rewritten by this change.

## Changelog
- 2026-12-24 — Keep message, thought and terminal fragments out of traces even across a split field.
- 2026-12-24 — Preserve public text around inline JSON and scrub title copies on replay.
- 2026-12-24 — Cover quoted structured inputs in MCP text results and clipped arguments.
- 2026-12-23 — Shared the structured input filter with session activity. The filter runs before trace truncation.
- 2026-11-29 — reproduced batch-array leakage; extended the existing span traversal by one root
  array level and pinned mixed members, duplicate ancestors, malformed batches and truncation.
  Token decoding keeps JSON numbers, so a large primitive member cannot cause frame omission.
- 2026-11-28 — reproduced environment/header leakage and pinned redaction, escaped/duplicate keys,
  truncation ordering, input immutability and preservation of unrelated JSON bytes.
