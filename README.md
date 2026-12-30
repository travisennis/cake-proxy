# cake-proxy

A local recording proxy for the OpenAI Chat Completions and Responses APIs. It
forwards requests to one upstream, streams responses unchanged, and shows every
exchange in an HTML inspector, so you can see what Cake sends without reading
session files or enabling verbose logs.

> **Status:** Active. Loopback-only, with an unauthenticated inspector.

![cake-proxy inspector](docs/inspector.png)

Point cake — or any OpenAI-compatible client — at it. Add this to `~/.config/cake/settings.toml`:

```toml
[[models]]
name = "proxied"
model = "<provider-model-id>"
base_url = "http://127.0.0.1:8787/v1"
api_key_env = "CAKE_PROXY_TOKEN"
api_type = "chat_completions"   # or "responses"
provider = "opencode"           # keep provider-specific headers
```
```sh
export CAKE_PROXY_TOKEN=proxy   # placeholder; the proxy substitutes the real key
cake-proxy -upstream https://<provider>/v1 -upstream-key-env <UPSTREAM_KEY_ENV>
# open http://127.0.0.1:8787/ to inspect requests as they arrive
```

To send only selected Cake traffic through the proxy while keeping the model
entry unchanged, see [Selective capture with Cake](#selective-capture-with-cake).

## Selective capture with Cake

The `[[models]]` entry above sends every request for that model through the
proxy. Cake can instead keep its model entry pointed at the real provider and
route only selected request classes through the proxy with a `[proxy]` section
in `~/.config/cake/settings.toml`:

```toml
[proxy]
url = "http://127.0.0.1:8787/v1"
requests = ["compaction", "reuse"]
```

`requests` accepts `main` (normal agent turns), `compaction` (context
compaction summaries), and `reuse` (`--reuse-last-request` sends, which is what
cake-suggest uses). Omit `requests` to route all three classes; `[]` routes
none. Cake keeps the original model entry, API key, provider headers, and
provider identity, so provider inference, session pinning, and captured-request
reuse behave as they do without the proxy. `url` must be a loopback `http://`
URL with no credentials, query, or fragment; in a project `.cake/settings.toml`
the `[proxy]` section is authority-bearing and requires `cake trust`. Available
on Cake `master` (not yet in a tagged release); see Cake's [configuration
docs](https://github.com/travisennis/cake/blob/master/docs/configuration.md#recording-proxy).

## Install

```sh
brew install travisennis/tap/cake-proxy
go install github.com/travisennis/cake-proxy/cmd/cake-proxy@latest  # or source
```
For `install.sh` or a verified archive, see the shared [install and verification guide](https://github.com/travisennis/homebrew-tap/blob/master/docs/verify.md).

## What the inspector shows

- One row per request, newest first, with status, API, model, usage, cache share, and duration; in-flight rows update as the provider streams.
- A live exchange fetches its prompt once and then follows only new retained event batches; expanding an event or scrolling does not reset when the next batch arrives.
- Request messages and tool calls, the assembled response, raw bodies, streamed events, and headers with credentials redacted.
- Finish reason, response-header / first-byte / first-output timing, longest stream gap, the expected versus observed terminal signal, and separate request/response truncation markers; the final model, usage, and finish reason stay visible.
- A comparison tab for the selected exchange: same upstream, API, and model; automatic baseline for a matching session header; first prompt difference; cache evidence separate from cause.

Comparison is read-time only. Full behavior: [`docs/design.md`](docs/design.md#comparing-related-turns).

## Explain a cache miss from the terminal

`cake-proxy explain` gives the inspector's comparison analysis a terminal and
agent-friendly surface over the same capture files:

```sh
cake-proxy explain <exchange-id>
cake-proxy explain path/to/<id>.json --baseline <earlier-id> --json
```

It prints the visible prefix diff against an eligible baseline, cache-token
arithmetic with a clearly labeled unchanged-prefix token estimate, and the
nearest committed Cake compaction checkpoint when the session transcript is
available. Flags may appear before or after the target. The command is
read-only: it never creates, writes, or prunes files,
binds a listener, calls the network, or requires Cake to be installed. A
missing transcript or checkpoint degrades to `compaction: unavailable`.

- `<id>` reads `<data-dir>/exchanges/<id>.json` through the same `-data-dir`,
  `$CAKE_PROXY_DATA_DIR`, and XDG chain as the proxy; `<path>` reads one record
  file and resolves baselines from its parent directory.
- Without `-baseline`, a matching explicit session header selects the latest
  earlier complete exchange automatically; otherwise no baseline is guessed.
- `-session-file <path>` overrides the transcript; otherwise
  `$CAKE_DATA_DIR/sessions/<session>.jsonl` or
  `~/.local/share/cake/sessions/<session>.jsonl` is used when present.
- Usage presence is preserved: an explicit zero is `0`, an omitted count is
  `unreported`. The prefix token estimate is an estimate, not proof of provider
  cache behavior, and incomplete or truncated captures produce no estimate.

## Credentials

By default the client credential is forwarded untouched. With `-upstream-key-env NAME`, the proxy replaces it with `$NAME`, so Cake can keep a dummy `api_key_env` while the real key never enters the Cake process. Credential headers are stored as `<redacted>`, including the header named by `-upstream-key-header`; sensitive query parameters are stored as `redacted`. Bodies are stored verbatim: treat the capture store as sensitive. Full rules: [`docs/design.md`](docs/design.md#credentials).

For a private or self-signed HTTPS upstream, add `-upstream-ca-file ca.pem`. System roots stay in place, and chain and hostname verification remain on. [`docs/design.md`](docs/design.md#upstream-tls-trust).

## Endpoints and path mapping

| Proxy path | Upstream path |
| --- | --- |
| `/v1/chat/completions` | `<upstream>/chat/completions` |
| `/v1/responses` | `<upstream>/responses` |
| `/v1/<anything>` | `<upstream>/<anything>` |
| `/chat/completions`, `/responses` | same, without a `/v1` mount |

`-upstream` is the base URL: `https://openrouter.ai/api/v1` plus
`/v1/chat/completions` becomes `https://openrouter.ai/api/v1/chat/completions`.
Server-sent events are flushed byte for byte. A mislabeled stream is recognized
from a bounded prefix, so it becomes visible before EOF; ordinary JSON stays a
non-stream record. Compression is disabled so captures stay readable. Full
detail: [`docs/design.md`](docs/design.md#request-flow).

## Storage

Exchanges are one JSON file each under
`$XDG_DATA_HOME/cake-proxy/exchanges/` when `XDG_DATA_HOME` is set, otherwise
`~/.local/share/cake-proxy/exchanges/`; `$CAKE_PROXY_DATA_DIR` or `-data-dir`
overrides the root. The default keeps the newest 200; `-keep 0` keeps all, and
`-data-dir ""` is memory-only. Files are mode `0600` inside a `0700` directory.
A disk-backed store writes a redacted start record when an exchange begins and
atomically replaces it on completion; a crash leaves it visible as
`interrupted` after restart. Event capture is bounded at 20,000 events, 32 MiB
of event payload, and 1 MiB per event; every omission is counted. The live
inspector reads events after a
cursor; the full record remains available at `/api/exchanges/{id}`. Full schema,
caps, and cache presence rules: [`docs/design.md`](docs/design.md#record-schema).

Request admission and body capture are independent. `-max-request-mb` rejects
a body over the admission limit locally with 413; the rejected exchange is
still recorded and its ID is returned, and the upstream is never called.
`-max-capture-mb` only bounds retained request and response bytes: a request
within admission reaches the upstream intact even when its stored prefix is
truncated. `-max-body-mb` is the compatibility default for both.

## Troubleshooting

### `Request is missing x-opencode-session`

Because the proxy's `base_url` is `127.0.0.1`, Cake cannot infer OpenCode from
the hostname. Add `provider = "opencode"` to the `[[models]]` entry; generated
`reasoning_efforts` variants inherit it. The proxy logs a one-time warning when
an OpenCode upstream request arrives without the header. A session created
before the fix pinned the old provider identity; start a new session, or resume
with `--allow-session-model-change` after reviewing the diff.

## Limitations

- **Not for the Codex ChatGPT subscription backend.** Cake keys Codex request shaping and auth on the exact `base_url`; the proxy hides it.
- **Provider inference is lost.** Add `provider = "opencode"` or `"openrouter"` to preserve provider-specific headers. Not an issue with Cake's `[proxy]` routing ([above](#selective-capture-with-cake)), which keeps the original model entry.
- **Resuming is model-entry bound.** Sessions pin the model entry and `base_url`; a new proxy-backed entry starts a new session. Cake's `[proxy]` routing ([above](#selective-capture-with-cake)) keeps the original entry and its identity.
- One upstream per proxy process; the inspector is unauthenticated and loopback-only.
- Captured bodies contain prompts, tool output, and model responses.

## Development

```sh
just ci          # gofmt, vet, tests, JS syntax, build, version
just test-race
just build
just install     # go install into GOBIN
```
CI runs `just ci` and `just test-race` on pushes and pull requests. The source
layout, request flow, stream handling, record schema, and test map are in [`docs/design.md`](docs/design.md); the `justfile` and [`AGENTS.md`](AGENTS.md) are the build and workflow authorities.

## Docs

| Need | Authority |
| --- | --- |
| Install and verify a release | [shared guide](https://github.com/travisennis/homebrew-tap/blob/master/docs/verify.md) |
| Request flow, credentials, TLS, streaming | [`docs/design.md`](docs/design.md) |
| Record schema, storage, UI, tests | [`docs/design.md`](docs/design.md) |
| Build, test, release recipes | [`justfile`](justfile) |
| Release archives | [GitHub releases](https://github.com/travisennis/cake-proxy/releases) |

## License

MIT. See [LICENSE](LICENSE).
