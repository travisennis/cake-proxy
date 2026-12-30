# Agent Instructions

## Project

`cake-proxy` is a single-binary Go HTTP proxy for the OpenAI Chat Completions
and Responses APIs. It forwards every request to one configured upstream,
relays streaming responses unchanged, and records each exchange for an embedded
HTML inspector and a read-only `explain` CLI. It exists so a Cake run can be
inspected end to end without reading provider payloads out of Cake's session
files or turning on verbose logs.

## Boundaries

- **Transparent relay.** Do not rewrite request or response bodies, statuses,
  headers, or stream framing beyond the documented forwarding rules. The only
  deliberate credential rewrite is substitution when `-upstream-key-env` is
  set.
- **Never buffer a stream.** Read a chunk, write it, flush it. The inspector may
  observe bytes but must not delay them.
- **Credentials never persist.** Store credential headers as `<redacted>` and
  sensitive query parameters as `redacted`, never log the upstream key, and
  never print request bodies at startup. Sanitize target URLs in error text.
  Bodies are otherwise verbatim and are sensitive.
- **Local by default.** Refuse a non-loopback listen without `-allow-remote` and
  reject non-loopback `Host` headers on loopback binds. The inspector has no
  authentication; do not add a remote mode without adding real auth.
- **Bounded capture.** Request admission (`-max-request-mb`) is independent of
  capture (`-max-capture-mb`); body and event capture have hard caps, and every
  truncation or rejection is visible in the record and UI.
- **One upstream per process.** Multiple providers mean multiple proxy
  processes.
- **Unknown shapes pass through.** Analysis of usage, model, output text, and
  comparisons is best effort. A provider payload that does not match either
  API must still be relayed and stored.
- Tests must not require a network call, a provider credential, or Cake.

## Compatibility surfaces

Read [docs/design.md](docs/design.md) before changing any of these:

- the record JSON schema in `internal/capture`
- the `/v1` path mapping, header forwarding, and upstream TLS trust rules
- the streaming relay loop and SSE parsing
- the credential substitution and redaction rules
- the inspector's JSON API
- comparison, cache-evidence, and `explain` behavior in `internal/compare`,
  `internal/explain`, and `internal/cakesession`

## Commands

`justfile` is the authority (`just --list`):

```sh
just hooks
just fmt
just test
just test-race
just ci
just build
just install
```

## Workflow

- Conventional Commits; `just hooks` installs the commit-msg hook.
- `ahm` owns the backlog when it is installed (`.ahm/config.json`; task records
  live in the user-level store); never require it for builds, tests, or CI. Do
  not keep a `TODO.md`; future work belongs in ahm tasks.
- Keep `README.md`, `docs/design.md`, and the CLI usage text (`usage` and
  `explainUsage`) in sync when flags, endpoints, the record shape,
  comparison/explain output, or guarantees change.
