---
name: native-broker-codex-backends
description: a Codex account bound to OpenRouter or a self-hosted server; the box sends a model alias and the trusted hop rewrites it and refuses every other model, path and method
subsystem: box
sources: [internal/agent/codex_backend.go, internal/box/native_backend.go, internal/box/native_local.go, internal/networkgateway/native_local.go, internal/networkgateway/native_broker.go, internal/cli/login_backend.go]
updated: 2026-12-28
---

`coop login openrouter`, `local` or `<name> <url>` saves one `auth.json` whose `auth_mode`
is `openrouter` or `selfhosted`, with a `coop_backend` object: endpoint, key, alias table and
context windows. `inspectCodexNative` turns it into `NativeCredentialState.Backend`.
`agents.LoginTarget` names the sign-in of any account; `coop login codex@<account>` refuses one that
holds a server, since Codex's sign-in would replace the key.

The account's routes do not come from `Broker.Routes`, which errors for these selections on
purpose. Callers use `box.nativeAccountRoutes`, which asks `Broker.Backend` for the one route
(`POST /v1/responses`) and the public files bound read-only into the box:
`/etc/codex/managed_config.toml` (a `coop-backend` model provider, web search off) and
`/etc/codex/coop-models.json` (the catalog, slugs are aliases).

The box is an `apikey` family box: `CODEX_API_KEY` holds the public marker, never a key. It
sends the alias in the body's top-level `model`. The trusted hop (`nativeBodyModel`) replaces
it with the exact ID and refuses anything else with 403 `native_broker_model_refused`:
another model, a duplicate or case-variant `model` key, a non-object body.

Loopback (`http://127.0.0.1:11434/v1` only) has no network path from the trusted hop to the
host. The route's origin is the pseudo-host `inference.coop.internal` with `Local` set; the hop
dials `/coop/inference/relay.sock` on a run-private volume that only it mounts. A helper
container (`coop-net inference-relay`) carries the stream to the host, where
`localInferenceHandler` serves only `POST /v1/responses` and always dials `127.0.0.1:11434`.
On Apple Container the dial is in memory (`AppleChannels.Local`).

The relay is the SSH agent relay's framing with one difference: its per-connection buffers
wait for their reader (`RunLocalInferenceRelay`, `ServeLocalInferenceRelay`). The SSH relay
hangs up at 1 MiB unread, which a model request passes often. A close from the host lets the
helper hand the client what it still holds first. The model check holds the body whole, so
these routes take at most 32 MiB and no `Content-Encoding`.

A hosted kind (`codexHostedBackends`: `openrouter`) has one fixed endpoint and needs a
key. OpenRouter's base path is `/api/v1`, so its route is `POST /api/v1/responses` and the box's
`base_url` carries that path; every other endpoint must end in `/v1`. `codexProviderHost` keeps a
`--server` account off the hosted names. OpenRouter lists several hundred models, so a login with
no `--model` takes the `~vendor/name-latest` IDs (`latestModels`).

Traps:
- `AccountBackendKnown` reads the record without the lock when the account is busy, and reports
  unknown when it cannot read it. Rotation treats unknown as a backend account.
- These accounts are outside rotation: `accountsFor` skips them unless the target names one,
  and a named one is the only rung. A dead server must stop the run, never fall back.
- Codex chooses the catalog's first model when a run names none, so the catalog order is the
  sorted alias order.
- The gateway packages are embedded: regenerate `internal/gatewayimage` after editing them.
- A filtered run refuses `COOP_IMAGE`; live checks of filtered mode run without it.

### Multiple Codex accounts

The primary home keeps its stable public marker. Each extra account gets a distinct
public marker, an independent lease and a writable temporary home with links to
read-only public files. The common managed layer still controls updates and Statsig.
The generated per-account configs carry separate catalogs and provider settings.
For a shared origin the run owns the TLS connection. Each HTTP request selects
the account broker by its public marker before the normal route, lease and model
checks. The slot is a selector inside a trusted box, never an authorization boundary
between roles. A single loopback relay can serve only one local account.

## Changelog

- 2026-12-28 — Sign-in commands name the server; the retired `/codex` spellings are gone from this card.
- 2026-12-27 — Checked shared HTTP/2 dispatch, lease revocation and separate backend settings.
- 2026-12-21 — OpenRouter added as a hosted kind and Router (api.router.com) removed on the owner's
  word, with no tombstone. Login checked against OpenRouter's real model list; no run with a real key.
- 2026-12-21 — written with the feature. Verified live on Docker with a mock server on
  127.0.0.1:11434 (open, filtered, ACP, tool call, resume, refusals, a 5 MiB request). Not verified: Apple
  Container, a real Ollama server.
