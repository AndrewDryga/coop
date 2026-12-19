---
name: gui-destinations-read-as-addresses
description: the desktop app writes a network destination as protocol, host and port (tls://example.com:443, TLS, TCP), never in softened words such as "secure web"
scope: architecture
sources: [gui/src/approve.rs, gui/src/model.rs, gui/src/views/network.rs]
check: make desktop-test
updated: 2026-12-19
---

# Write a network destination as an address

A destination in the desktop app (`gui/`) is written from the parts of the request: protocol,
host and port. In a title or a review row it is one address, `tls://example.com:443`
(`approve::destination_line`). Where the protocol stands alone it is the protocol's own name in
capitals, `TLS` or `TCP` (`model::protocol_word`). Do not replace these with softer words
("secure web", "other") or leave the port out.

Write `tls://`, not `https://`: a TLS rule allows any protocol carried in TLS on that port.

**Why:** the owner, 2026-12-19: "secure web is tls/https why not to say that?", "show port? diff
should build around request primitives (protocol, host, port, method, etc)", "show
tls://example.com:433 in header and drop table below since it's duplicating title then". A person
who approves network access reads these parts in every other tool; a softened word hides what is
being approved.

**How to apply:** build every destination string with `destination_line` or `protocol_word`; do not
format one by hand in a view. When a title already holds the address, do not repeat its parts in a
table under it ([gui-say-each-fact-once](gui-say-each-fact-once.md)).

## Changelog
- 2026-12-19 — written after the second polish round. Swept `gui/src` for "secure web" and
  "(other)": the approval panel's rows, the blocked-site panel's title and footer, the rule's words
  on Allow's hover and the Network map's rows now use the two helpers. None left.
