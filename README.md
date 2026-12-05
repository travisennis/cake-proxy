# cake-proxy

A local recording proxy for the OpenAI Chat Completions and Responses APIs. It
forwards requests to one upstream provider, streams responses through
unchanged, and shows every exchange in an HTML inspector.

Point cake (or any OpenAI-compatible client) at it:

```toml
# ~/.config/cake/settings.toml
[[models]]
name = "proxied"
model = "deepseek-v4.1-flash"
base_url = "http://127.0.0.1:8787/v1"
api_key_env = "CAKE_PROXY_TOKEN"
api_type = "chat_completions"
provider = "opencode"          # keep provider-specific headers when proxying Zen
```

```sh
export CAKE_PROXY_TOKEN=proxy  # any non-empty placeholder
cake-proxy \
  -upstream https://opencode.ai/inference/go/openai/v1 \
  -upstream-key-env OPENCODE_ZEN_API_TOKEN
```

Open <http://127.0.0.1:8787/> to inspect requests as they arrive.

## Install

Prebuilt binaries are published on the
[releases page](https://github.com/travisennis/cake-proxy/releases). Each `v*`
release ships macOS and Linux archives for `amd64` and `arm64`, plus
`checksums.txt`.

```bash
version=v0.1.0
os=$(uname -s | tr '[:upper:]' '[:lower:]')
arch=$(uname -m)
[ "$arch" = x86_64 ] && arch=amd64
[ "$arch" = aarch64 ] && arch=arm64
base="https://github.com/travisennis/cake-proxy/releases/download/$version"
archive="cake-proxy_${version#v}_${os}_${arch}.tar.gz"
curl -fsSLO "$base/$archive"
curl -fsSLO "$base/checksums.txt"
grep -F "  $archive" checksums.txt | shasum -a 256 -c -   # macOS
# Linux: grep -F "  $archive" checksums.txt | sha256sum -c -
mkdir -p "$HOME/.local/bin"
tar -xzf "$archive"
install -m 755 cake-proxy "$HOME/.local/bin/cake-proxy"
```

With Go:

```bash
go install github.com/travisennis/cake-proxy/cmd/cake-proxy@v0.1.0
```

## What the inspector shows

- one row per request, newest first, with status, API, model, token usage
  (including cached/input), and duration; in-flight rows update while the
  provider streams
- the full request body rendered as messages and tool calls, plus the raw JSON
- the assembled response, the raw body for non-streamed responses, and the
  streamed events with their exact JSON payloads
- request and response headers with credentials redacted
- provider-reported usage including cached input / input tokens and their share
  when input is positive; a reported zero stays visible while a missing cache
  count reads `unreported`
- a comparison tab for the selected exchange: earlier exchanges are limited to
  the same upstream, API, and model; a matching explicit session header selects
  the latest earlier complete turn automatically, and other related turns are
  available in a baseline picker
- the first visible difference in instructions, ordered tool definitions, and
  ordered messages or Responses input items, with baseline and current values
  beside the measured cache result
- finish reason, response-header / first-byte / first-output timing, the longest
  gap between stream events, and the expected versus observed terminal signal
- capture truncation markers, including how many streamed events were omitted
- the final model, usage, and finish reason even when a long stream exceeds
  the retained-event caps

Everything is local. The UI has no authentication, so the proxy binds
`127.0.0.1` and refuses a non-loopback address unless `-allow-remote` is set.
A loopback bind also rejects unexpected `Host` headers, which blocks a
DNS-rebinding page from reading the inspector through the browser.

## Comparing related turns

The inspector compares a selected exchange with an earlier exchange for the
same upstream, API, and model. It reads `x-opencode-session` and a small set of
other explicit session headers. With a matching session it selects the latest
earlier complete turn automatically. Without a session, or when no complete
turn matches, the comparison tab lists the eligible earlier exchanges and asks
you to select a baseline.

The prompt diff is limited to the captured request structure: instructions,
ordered `tools`, and ordered Chat `messages` or Responses `input` items. Each
changed section names its first visible difference, shows the baseline and
current values, and marks an append-only turn or reordered tools. The cache
result is shown separately as current and baseline cached / input counts.

A lower current cache count is a reported cache drop only when both turns
reported cache usage and a baseline is selected. A changed prompt is a possible
explanation, not proof; a provider can evict or reroute a request. When the
visible inputs are identical, the drop is labeled with the cause unknown. First
turns and turns without cache telemetry produce no cache-miss alert.

`GET /api/exchanges/{id}/comparison` returns the comparison. Add
`?baseline=<id>` to choose one of the returned candidates explicitly. The
response contains the candidate list, selected baseline, prompt sections, and
reported cache comparison.

## Credentials

By default the client's credential is forwarded untouched. With
`-upstream-key-env OPENCODE_ZEN_API_TOKEN`, the proxy replaces the client's
credential with the value of that environment variable. That lets cake keep a
dummy `api_key_env` value while the real key never enters the cake process.

The real key is never written to the capture store. Credential headers are
stored as `<redacted>`, including the header named by
`-upstream-key-header`, and sensitive query parameters (`api_key`, `apikey`,
`key`, `token`, `access_token`, `authorization`) are stored as `redacted`. A
query that cannot be parsed is omitted from the record rather than stored raw;
the original query still reaches the upstream. Errors that embed the target URL
are rewritten with the redacted query before they are recorded, logged, or
returned to the client. Request and response bodies are stored verbatim, so the
store contains prompts, tool output, and model responses: treat it as sensitive.

## TLS trust for a private upstream

By default the proxy verifies an HTTPS upstream against the platform's system
roots. Add `-upstream-ca-file <pem>` when the upstream uses a private CA or a
self-signed certificate. The file is read once at startup, and every PEM
certificate in it is appended to the system roots used by the proxy's outbound
connection. The system roots are not replaced, and chain and hostname
verification remain enabled. The host in `-upstream` must still appear in the
server certificate's DNS or IP subject alternative names.

Put the trust anchor in the file: the root CA certificate that anchors the
upstream's chain, or the self-signed server certificate itself. A server
normally presents its leaf and any intermediate certificates; include the root
here, plus an intermediate only when the upstream does not present it. The flag
is valid only with an `https` upstream. A missing, unreadable, or PEM-less file
stops startup with an error that names the path.

For a local provider listening with TLS on `localhost:9443`:

```sh
cake-proxy \
  -upstream https://localhost:9443/v1 \
  -upstream-ca-file ~/.config/local-provider/ca.pem
```

## Endpoints and path mapping

| Proxy path | Upstream path |
| --- | --- |
| `/v1/chat/completions` | `<upstream>/chat/completions` |
| `/v1/responses` | `<upstream>/responses` |
| `/v1/<anything>` | `<upstream>/<anything>` |
| `/chat/completions`, `/responses` | same, without a `/v1` mount |

The upstream flag is the base URL that endpoints live under. For example,
`-upstream https://openrouter.ai/api/v1` plus `/v1/chat/completions` becomes
`https://openrouter.ai/api/v1/chat/completions`.

Server-sent event streams are flushed byte for byte as they arrive; they are
never buffered or re-serialized. A response that is not labeled
`text/event-stream` is relayed immediately while a bounded 64 KiB prefix is
inspected. A leading SSE comment (a heartbeat) or field such as `data:` or
`event:` switches to live parsing across read boundaries, so a mislabeled
stream becomes visible before EOF while ordinary JSON and JSON error bodies
remain non-stream records. Non-streaming bodies are relayed verbatim.
Compression is disabled on the upstream request so captured streams stay
readable.

## Storage

Finished exchanges are written as one JSON document each under
`~/.local/share/cake-proxy/exchanges/` (`$CAKE_PROXY_DATA_DIR` or `-data-dir`
override). The default retains the newest 200 finished exchanges; use `-keep 0`
to keep all or a smaller number to bound disk use. Set `-data-dir ""` for a
memory-only run. Files are created with mode `0600` in a `0700` directory.

Streamed events are retained up to 20,000 events, 32 MiB of event payload, and
1 MiB per event. Every parsed event still updates the summary, so the final
model, usage, and finish reason survive those caps; omitted events are counted
in the record and shown in the inspector. The record also keeps request-start
timing for response headers, the first body byte, the first meaningful streamed
output, and the longest gap between events, plus the endpoint's expected terminal
signal and the one that arrived. Relay state, HTTP status, and provider outcome
stay separate: an EOF after a clean HTTP response can complete the relay while
the expected terminal event is still missing.

Usage counts preserve provider presence. An explicit zero is stored and shown
as `0`; a count the provider omitted stays absent, so a legacy record with no
cache count shows `unreported`. Cached input is read from the API-specific
`*_tokens_details.cached_tokens` first, then DeepSeek's
`prompt_cache_hit_tokens`; the first present field wins, including zero, and
overlapping representations are never added together. If input is missing and
both DeepSeek hit/miss counts are present, input is their sum. The inspector
shows cached / input and a percentage only when input is positive.

The related-turn comparison uses the same presence rules: a missing cache count
on either side means no drop is claimed, while an explicit zero participates in
the comparison.

## Troubleshooting

### `Request is missing x-opencode-session`

Cake only sends `x-opencode-session` when the model entry selects the OpenCode
provider. Because the proxy's `base_url` is `127.0.0.1`, cake cannot infer
OpenCode from the hostname. Add `provider = "opencode"` to the `[[models]]`
entry; generated `reasoning_efforts` variants inherit it. The proxy logs a
one-time warning when an OpenCode upstream request arrives without the header.

A session created before the fix pinned the old provider identity. Start a new
session, or resume with `--allow-session-model-change` after reviewing the
diff.

## Limitations

- **Not for the Codex ChatGPT subscription backend.** Cake keys its Codex
  request shaping and auth on the exact `base_url`; pointing cake at the proxy
  hides that URL, so the proxy cannot stand in for `chatgpt.com/backend-api/codex`.
  Use it with ordinary OpenAI-compatible API keys.
- **Provider inference is lost.** Cake infers OpenCode/OpenRouter behavior from
  the base URL. Add `provider = "opencode"` (or `"openrouter"`) to the proxied
  `[[models]]` entry to keep those headers.
- **Resuming is model-entry bound.** Sessions pin the `[[models]]` entry name
  and its `base_url`. A new proxy-backed entry starts a new session; to move an
  existing session, resume with `--allow-session-model-change` or start over.
- One upstream per proxy process. Run another instance on another port for a
  second provider.
- The inspector is unauthenticated by design and intended for loopback only.

## Development

```sh
just hooks
just ci          # gofmt, vet, tests, JS syntax, build, version
just test-race
just build
just install     # go install into GOBIN
just release-check  # goreleaser check and snapshot build (requires goreleaser)
```

Source layout:

- `cmd/cake-proxy` — flags, server wiring, startup message
- `internal/proxy` — transparent relay and stream capture
- `internal/capture` — in-memory and on-disk exchange store
- `internal/openai` — usage/model/output-text extraction for both APIs
- `internal/compare` — related-turn selection, prompt structure diff, cache drop
- `internal/sse` — incremental server-sent event parser
- `internal/web` — embedded inspector UI and JSON API

## License

MIT. See [LICENSE](LICENSE).
