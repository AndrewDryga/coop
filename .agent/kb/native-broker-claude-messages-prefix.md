---
name: native-broker-claude-messages-prefix
description: a Claude subscription sign-in may POST to any path under /v1/messages/; the API-key family and every other method stay exact
subsystem: box
sources: [internal/agent/claude.go, internal/agent/claude_messages_prefix_test.go, internal/networkgateway/native_messages_prefix_test.go, internal/networkgateway/native_broker.go]
updated: 2026-12-29
---

Claude Code's changelog (2.1.352) says a Pro, Max or Ultra session with custom certificate or TLS
settings sends some model requests to paths under `/v1/messages/`, that every paid subscription
behind a proxy or custom CA does so from 2027-01-05, and that proxy rules should match the
`/v1/messages` prefix. Every box is such a session: the broker is its proxy and its CA.

The `claude-oauth` family therefore has two Messages lines: exact `POST /v1/messages?beta=true`, and
`POST /v1/messages/` with `Segment: "segments"` and an optional `beta=true`. The changelog names no
query, so the prefix line admits the client's beta query or none and refuses every other parameter.
The `segments` matcher refuses an empty part, `.` and `..`, and `matches` refuses every encoded
path, so the prefix cannot reach `/v1/files` or another resource. GET and DELETE under the prefix
(the Batches reads and deletes) and the `apikey` family are not admitted: the changelog speaks of
model requests of subscriptions only. So an API-key account's `count_tokens` is still refused, and
the client estimates the count.

Accepted: the prefix also admits `POST /v1/messages/batches` and a batch's `/cancel`. A box that
may post any Messages request could already spend the subscription; a batch would also run after
the box stops. Whether Anthropic accepts a batch from a subscription token was not tested. Refusing
it needs an exclusion the matcher does not have, and it would break on the day the client uses a
path we did not foresee, which is the failure this line prevents.

What the pinned 2.1.358 client holds under the prefix: `/v1/messages/count_tokens?beta=true`, which
this host's network records showed refused since November, and the template
`/v1/messages/threads/{id}/messages`, which no session had sent by 2026-12-29. The client is
compiled, so its strings show the paths and not their method or query.

To check a route change against the real subscription with no model request of your own: build
`coop` from the tree, make a scratch Git repo and have `coop claude:haiku -p` run a script that
posts with the box's `.credentials.json` token to a path under the prefix and to one outside it.
A broker refusal is `403 native route refused`; an answer with an Anthropic `request_id` passed the
broker. The script and one run are in the task's artifacts
(2026-12-29-admit-claude-subscription-requests-under-the-v1).

On a client bump, read the changelog for new paths and run `coop net blocked api.anthropic.com` in a
project that ran the new client: a refused class names the method, path and query names.

## Changelog
- 2026-12-29 — created with the prefix line. Live run with the owner's subscription and Claude Code
  2.1.358: count_tokens answered 200, the threads path reached Anthropic (404, no such thread) with
  and without `beta=true`, `/v1/files` and `/v1/messagesx` were refused by the broker.
