---
name: native-broker-codex-plugin-discovery
description: Exact Codex startup plugin reads and an offline capture that needs no credential file
subsystem: agent
sources: [internal/agent/codex.go, internal/agent/codex_plugin_test.go, internal/networkgateway/native_client_requests_test.go, internal/agent/locked-clients/package.json]
updated: 2026-12-19
---

Codex 0.178.0's plugin discovery sends
`GET /backend-api/ps/plugins/suggested/codex?scope=GLOBAL&includeInstalled=false` with
`Authorization: Bearer …` and `Chatgpt-Account-Id`. `codexBrokerRoutes` admits this literal read
for the ChatGPT family, alongside the earlier `scope=GLOBAL` suggestion read.
The fixed query matches byte for byte; changing its value, order or parameter set is refused.
Neither route grants plugin writes or download hosts; [[native-broker-dropped-queries]] still
governs installed-plugin download links. Codex 0.172.0 also read
`GET /backend-api/ps/plugins/tooling-state/turtle`; 0.176.1 dropped that path, so the
route was removed and the gateway test now expects it refused.

An offline capture can use the pinned app-server's `account/login/start` method with
`type=chatgptAuthTokens`, a synthetic broker JWT and account ID, and
`cli_auth_credentials_store="ephemeral"`. After `initialize`, `thread/start` and `plugin/list`
trigger these reads through a local TLS-terminating proxy. This avoids a generated `auth.json`
that the box's secret-file policy may refuse to read. The public broker seed's `auth.json` in a
`--network none` container works too. Use a separate test CA and server leaf, answer requests
locally, and never forward the synthetic capture upstream. The capture proves request shapes, not
production responses or a successful filtered run. `plugin/list` with the `workspace-directory`,
`shared-with-me` or `created-by-me-remote` kinds stops at the first reply a generic listener gives,
so any later read those kinds make stays uncaptured.

## Changelog
- 2026-12-19 — Codex 0.178.0: the exec and `plugin/list` captures read the same plugin routes;
  `plugin/list` also read `plugins/featured` and `installed?scope=GLOBAL`, both already admitted.
- 2026-12-12 — Codex 0.177.3: the exec and `plugin/list` captures read the same plugin routes as
  0.176.1, except that `plugin/list` no longer read `plugins/featured`. The path is still in the
  binary, so its credential-free route and the plugin store's download line stay.
- 2026-12-12 — Codex 0.176.1: the tooling-state read is gone from the binary and from the
  `plugin/list` and exec captures; removed its route. `plugin/list` now also reads the
  credential-free `GET /backend-api/plugins/featured?platform=codex`.
- 2026-12-03 — recaptured both request paths and selected-account headers from Codex 0.172.0 offline.
- 2026-11-28 — captured both reads on 0.171.0 with an ephemeral synthetic login; pinned exact
  routes, selected-account headers and rejected method/query/path variants in agent and gateway tests.
