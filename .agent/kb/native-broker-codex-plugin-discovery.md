---
name: native-broker-codex-plugin-discovery
description: Exact Codex startup plugin reads and an offline capture that needs no credential file
subsystem: agent
sources: [internal/agent/codex.go, internal/agent/codex_plugin_test.go, internal/networkgateway/native_client_requests_test.go, internal/agent/locked-clients/package.json]
updated: 2026-12-03
---

Codex 0.172.0's plugin discovery sends `GET /backend-api/ps/plugins/tooling-state/turtle`
without a query and `GET /backend-api/ps/plugins/suggested/codex?scope=GLOBAL&includeInstalled=false`.
Both carry `Authorization: Bearer …` and `Chatgpt-Account-Id`. `codexBrokerRoutes` admits these
literal reads for the ChatGPT family, alongside the earlier `scope=GLOBAL` suggestion read.
The fixed query matches byte for byte; changing its value, order or parameter set is refused.
Neither route grants plugin writes or download hosts; [[native-broker-dropped-queries]] still
governs installed-plugin download links.

An offline capture can use the pinned app-server's `account/login/start` method with
`type=chatgptAuthTokens`, a synthetic broker JWT and account ID, and
`cli_auth_credentials_store="ephemeral"`. After `initialize`, `thread/start` and `plugin/list`
trigger these reads through a local TLS-terminating proxy. This avoids a generated `auth.json`
that the box's secret-file policy may refuse to read. Use a separate test CA and server leaf,
answer requests locally, and never forward the synthetic capture upstream. The capture proves
request shapes, not production responses or a successful filtered run.

## Changelog
- 2026-12-03 — recaptured both request paths and selected-account headers from Codex 0.172.0 offline.
- 2026-11-28 — captured both reads on 0.171.0 with an ephemeral synthetic login; pinned exact
  routes, selected-account headers and rejected method/query/path variants in agent and gateway tests.
