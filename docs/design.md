# Design

## Purpose

`cake-proxy` is a local, inspecting reverse proxy. It forwards each request to
a real OpenAI-compatible provider and keeps a record of what was sent and
returned. Cake reaches it through a proxy-backed `[[models]]` entry or through
selective `[proxy]` routing; the relay treats both the same.

The proxy is not a gateway or a policy layer. It does not route by model, add
tools, transform prompts, or retry requests. Which Cake requests reach the
proxy is a Cake-side decision; every request that arrives is relayed the same
way.

## Cake routing

- **Proxy-backed model entry.** Cake sets a `[[models]]` entry or profile to
  `base_url = "http://127.0.0.1:8787/v1"`. Every request for that entry goes
  through the proxy with no Cake changes. The proxy URL becomes the session's
  pinned provider identity, provider inference from the hostname is lost (set
  `provider` on the entry to preserve provider-specific headers), and sessions
  and `--reuse-last-request` captures stay bound to that entry.
- **Selective `[proxy]` routing.** Cake keeps its model entry pointed at the
  real provider and adds a `[proxy]` table to `~/.config/cake/settings.toml`
  with a loopback `url` and an optional `requests` list. `requests` names the
  classes sent through the proxy: `main` (normal agent turns), `compaction`
  (compaction summaries), and `reuse` (`--reuse-last-request` sends, which is
  what cake-suggest makes). Omitting `requests` routes all three; `[]` routes
  none. Only the destination URL changes, so the request keeps the original
  model entry's API key, provider headers, and provider identity; provider
  inference, session pinning, and captured-request reuse behave as they do
  without the proxy. Cake appends `/chat/completions` or `/responses` to
  `url` as it does to a model `base_url`; `url` must be a loopback `http://`
  URL with no credentials, query, or fragment. Requires Cake `master` (not yet
  in a tagged release); the full rules are in Cake's `docs/configuration.md`.

## Request flow

1. `ServeHTTP` accepts `/v1/...`, `/chat/completions`, or `/responses`. The UI
   and its API live on the same listener but under other paths.
2. The `/v1` mount is stripped to build the upstream path; the query string is
   preserved. The request body is read once under the admission limit
   (`-max-request-mb`, defaulting to `-max-body-mb`). A body over that limit
   creates a local error exchange, returns 413 with
   `X-Cake-Proxy-Exchange`, and never calls the upstream.
3. A body within admission is forwarded intact, but only the first
   `-max-capture-mb` bytes (defaulting to `-max-body-mb`) are stored. The
   exchange is created in `in_flight` state with redacted headers, and its id
   is returned to the client in `X-Cake-Proxy-Exchange` even when the upstream
   later fails. A truncated request body is marked in the record. For a
   disk-backed store, `Begin` writes this state as a start record immediately.
4. Provider headers such as `x-opencode-session` are ordinary end-to-end
   headers and pass through untouched. If the upstream host is `opencode.ai`
   and the header is absent, the relay logs one hint that cake must set
   `provider = "opencode"`; it does not invent the value.
5. Headers are copied except hop-by-hop headers, `Host`, `Content-Length`, and
   `Accept-Encoding`. Compression is disabled so captures are plain text.
6. If `-upstream-key-env` is set, the client credential is replaced in the
   configured header. `Authorization` is always removed first; an
   `Authorization` replacement is prefixed with `Bearer `, other headers get
   the raw value.
7. The upstream response status and headers are copied back. A `Content-Type`
   whose parsed media type is `text/event-stream` marks an SSE response; case
   and parameters are accepted while a lookalike such as
   `text/event-streamish` is not. SSE responses have `Content-Length` removed.
   Status and headers are recorded as soon as they arrive so the inspector can
   show an in-flight response.
8. Bytes are relayed as they arrive. A body that is not labeled SSE is copied
   immediately while a bounded 64 KiB prefix is inspected; a leading comment or
   SSE field switches to live parsing without waiting for EOF. SSE chunks are
   fed to an incremental parser and flushed immediately. Every parsed event
   updates an incremental analyzer before the retention decision; the relay
   keeps a capped copy of the body plus capped parsed events.
9. On completion the record is summarized (model, usage, finish reason, output
   text, timing, terminal signal), marked `complete`, `canceled`, or `error`,
   and written to disk.

## Credentials

Two modes:

- no `-upstream-key-env`: forward the client's headers untouched
- `-upstream-key-env NAME`: substitute `$NAME` for the configured header

Cake requires a non-empty `api_key_env`, so the client sends a placeholder in
the substitution mode. With selective `[proxy]` routing Cake sends the model
entry's original credential and `-upstream-key-env` is optional. The upstream
key is read from the environment at startup and is never stored. The store
redacts `Authorization`, `Proxy-Authorization`, `Cookie`, `Set-Cookie`,
`X-Api-Key`, `Api-Key`, `Openai-Api-Key`, `X-Auth-Token`, `X-Goog-Api-Key`,
and `Anthropic-Api-Key`, plus the header named by `-upstream-key-header` even
when it is not in that list. Sensitive query parameters (`api_key`, `apikey`,
`key`, `token`, `access_token`, `authorization`) are stored as `redacted`. A
query that `url.ParseQuery` cannot parse is omitted from stored metadata; the
original query is still forwarded.
Transport and request-build errors are rewritten with the target URL's query
redacted before they reach the record, logs, or the client. Request and response
bodies are stored verbatim; the UI and API are loopback-only.

## Upstream TLS trust

The outbound client uses Go's standard TLS verification. Without
`-upstream-ca-file` it uses the platform's system roots. With the flag, startup
reads a PEM bundle, obtains `x509.SystemCertPool()`, appends every certificate
in the bundle, and assigns the augmented pool to the transport's
`TLSClientConfig.RootCAs`. The system roots are not replaced. No code sets
`InsecureSkipVerify` or overrides verification, so chain, expiration, and
hostname checks still run against the host in `-upstream`.

A private root CA belongs in the file; the upstream normally presents its leaf
and intermediate certificates. Include an intermediate only when the upstream
omits it. For a self-signed provider the server certificate is its own trust
anchor. The file is read once at startup. An unreadable file, a PEM-less file,
or a system-pool load failure stops startup, and an `http` upstream rejects the
flag because it would have no effect.

## Streaming

The relay loop is deliberately simple: `Read` → append to the bounded capture
buffer → feed the SSE parser when the body is known to be a stream → `Write` →
`Flush` while the body is streaming or still undecided. Client write errors stop
the relay and mark the record `canceled`. A client cancellation while the
request body is read or while waiting for upstream response headers also marks
the record `canceled` with status 499. A response relayed through upstream EOF
stays `complete` even when the client closes the connection right after
reading it; that close cancels the request context, but `canceled` means the
relay stopped before the response was delivered. A read error after the status
is sent is recorded but cannot change the response.

Some providers label an SSE body as `application/json`. The relay keeps a
bounded prefix while copying that body through. A leading comment line
(heartbeat) or an SSE field (`data:`, `event:`, `id:`, or `retry:`) switches to
the live parser, even when the field is split across reads. Bytes already sent
are replayed into the parser, so the inspector sees the first event while the
upstream is still paused. If the prefix cannot be decided before the 64 KiB
limit, the existing captured-body fallback still recognizes SSE at EOF. A JSON
body or JSON error body stays a non-stream record. The parser removes one
leading UTF-8 BOM before the first field, including when the BOM is split
across reads.

Every parsed event reaches an incremental analyzer before retention, so the
final model, usage, finish reason, and output text are recorded even after the
event cap is full. Retained events are bounded by count (20,000), total payload
(32 MiB), and one frame's payload (1 MiB). A frame over the per-frame budget is
skipped through its next event boundary while the original bytes continue to
the client, and the omission is counted in the record. The parser never buffers
more than the current frame budget, so an individual unfinished event cannot
grow without bound.

The record keeps `headers_ms`, `ttfb_ms` (first body byte), `first_output_ms`
(first meaningful text or tool delta), and `longest_gap_ms` (between parsed
events). `terminal_expected` names the endpoint's clean terminal signal
(`[DONE]` for Chat Completions, `response.completed` for Responses) and
`terminal_event` records what arrived; the Responses incomplete and failed
events count as terminal. A clean EOF with no terminal event leaves `state`
complete, the HTTP status and provider finish reason unchanged, and the missing
terminal visible.

## Usage and cache

Usage counts are optional in the recorded JSON. A provider-reported zero is
kept as `0`; an omitted count stays absent. That distinction survives decoding,
the record, list summaries, detail JSON, and a store reload, so an older record
without a cache count displays `unreported` rather than `0`.

The input denominator is `input_tokens` for Responses and `prompt_tokens` for
Chat Completions, with the other name as a fallback. Cached input uses the
first present representation in this order:

- Responses: `input_tokens_details.cached_tokens`, then
  `prompt_tokens_details.cached_tokens`, then DeepSeek's
  `prompt_cache_hit_tokens`.
- Chat Completions: `prompt_tokens_details.cached_tokens`, then DeepSeek's
  `prompt_cache_hit_tokens`.

An explicit zero in an earlier representation stops the search. Overlapping
representations are alternatives and are never summed. If the input count is
absent and both `prompt_cache_hit_tokens` and `prompt_cache_miss_tokens` are
present, input is derived once as their sum; a provider-reported input count
always wins, so no token is counted twice. The inspector shows cached / input
and a percentage when input is positive. A reported cache zero stays `0`, while
an omitted count shows `unreported`.

Output and finish summaries are best effort and cover both APIs. Assistant
refusals are part of `output_text` for Chat Completions bodies and deltas. A
Responses stream whose events omit the SSE `event` name takes the event type
from the payload's `type` field. When a Responses stream carries no text
deltas, a terminal `response.completed`, `response.incomplete`, or
`response.failed` payload supplies output text from its message items or
`output_text` field; a non-stream Responses body uses `output_text` when no
output message text is present.

## Comparing related turns

A comparison is read-time only. It never changes a record. `internal/compare`
filters earlier exchanges to the same upstream origin (scheme, hostname, and
effective port, so an explicit default port matches its bare form), API, and
exact model, and orders them newest first. `x-opencode-session`, `Openai-Session-Id`,
`X-Openai-Session`, `X-Session-Id`, and `Session-Id` are recognized as explicit
session identities. If the current request has one, the latest earlier complete
exchange with the same identity is selected automatically. Otherwise the
response includes every eligible earlier exchange and the inspector asks the
user to pick a baseline with `?baseline=<id>`.

The prompt comparison parses both captured request bodies as JSON objects. It
compares three ordered sequences independently: instructions (top-level
`instructions` plus system/developer messages or input items), `tools`, and
Chat `messages` or Responses `input` items. A Responses string input is treated
as one user message. JSON object key order and insignificant whitespace do not
count as changes. Each changed sequence reports the first differing index, the
baseline and current item previews, and whether the turn is append-only or the
same tools are reordered. Missing, truncated, or non-JSON request bodies mark
the prompt evidence incomplete rather than inventing a diff.

Cache comparison uses the same optional presence rules as the record. Both
sides must report a cache count before a drop can be claimed. A lower current
count is a reported drop; the response keeps the baseline and current usage
separate and describes the visible request difference as a possible
explanation. Identical visible inputs, an incomplete request capture, provider
eviction, and provider rerouting all leave the cause unknown. An automatic
drop requires a complete same-session baseline; no baseline or missing cache
telemetry produces no drop.

## Explaining a cache miss

`cake-proxy explain <id-or-path>` is a read-only CLI consumer of the capture
store and `internal/compare`. It prints the same related-turn comparison as the
inspector, a token estimate for the unchanged prefix, and best-effort
compaction metadata from a Cake session transcript.

- **Targets and baselines.** An exchange id reads
  `<data-dir>/exchanges/<id>.json` through the normal data-dir chain; an empty
  data dir (memory-only) is an error. A record path (absolute, containing a
  path separator, or ending in `.json`) reads that file and resolves baselines
  from its parent directory; combining a path target with `-data-dir` is an
  error. The candidate directory is `<data-dir>/exchanges` for an id or the
  record's parent for a path. `-baseline <id>` resolves
  `<candidate-dir>/<id>.json` and must be eligible under `compare.Build`.
  Without `-baseline`, selection follows `compare.Build` exactly: the latest
  earlier complete exchange from the same explicit session header, or no
  baseline when no session header matches. The CLI never guesses or prompts.
  Flags may appear before or after the target; `--` ends flag parsing.
- **Read-only.** `internal/capture` exposes read-only record loaders that share
  decoding with the store but never create directories, prune beyond `keep`, or
  write. `explain` never starts the server, binds a listener, or uses the
  network. A missing data directory errors without being created.
- **Prefix and cache math.** Prompt evidence is incomplete when either request
  body is missing, non-JSON, or marked `request_body_truncated`; no diff or
  estimate is inferred from it. With complete evidence, unchanged top-level
  request fields plus leading identical messages or input items are serialized
  canonically for the prefix bytes, and the full current request is serialized
  the same way for request bytes. When a baseline is selected, prompt evidence
  is complete, and current input tokens are reported and positive, the
  unchanged-prefix token estimate is
  `round(input_tokens * prefix_bytes / request_bytes)` and is labeled an
  estimate; otherwise it is `unavailable` with a reason. Usage presence matches
  the record: an explicit zero stays `0`, an omitted count stays `unreported`,
  and no drop is claimed when either side is unreported or no baseline is
  selected. The estimate is compared with the reported cached count only as
  consistency with the visible prefix, never as proof of provider cache
  behavior; identical inputs and missing telemetry leave the cause unknown.
- **Compaction metadata.** Session identity uses the same header list as
  comparison. Transcript resolution is `-session-file`, then
  `$CAKE_DATA_DIR/sessions/<session>.jsonl`, then
  `~/.local/share/cake/sessions/<session>.jsonl`; a session id used as a
  filename must be a single safe path element. An isolated read-only reader
  skips malformed, oversized, and other-session lines, prefers the nearest
  committed `compaction_end` at or before the exchange start, and falls back to
  a `compaction` record with a checkpoint id only when no end record exists.
  Only metadata is decoded (path:line, timestamp, checkpoint id, trigger, cause,
  strategy, retired/retained counts, estimated before/after tokens, elapsed
  time to the exchange, and whether it postdates the baseline). Summary bodies
  and transcript content are never printed. A missing session id, transcript,
  or checkpoint prints `compaction: unavailable` with the expected path and
  still exits successfully; Cake is optional.
- **Output.** Text is the default; `-json` emits one stable JSON document with
  the same evidence. Neither form prints raw request or response bodies,
  credential values, checkpoint summaries, or transcript content; prompt
  previews match the inspector's. Exit is non-zero for an unreadable or invalid
  target, an ineligible or unreadable baseline, or invalid options.

## Record schema

One JSON file per exchange at `<data-dir>/exchanges/<id>.json`. A disk-backed
store writes a redacted start record when the exchange begins and atomically
replaces it with the finished record; an `in_flight` file left by a crash is
loaded as `interrupted`. The top-level fields:

| Field | Meaning |
| --- | --- |
| `id` | UTC timestamp plus a random suffix; also the file name |
| `started_at`, `completed_at`, `duration_ms` | overall timing |
| `headers_ms`, `ttfb_ms`, `first_output_ms`, `longest_gap_ms` | request-start to response headers, first body byte, first meaningful streamed output, and longest gap between parsed events |
| `terminal_expected`, `terminal_event` | the endpoint's expected clean terminal signal and the one observed |
| `state` | `in_flight`, `complete`, `canceled`, `error`, `interrupted` |
| `method`, `path`, `query`, `upstream_url` | routing |
| `api` | `chat_completions`, `responses`, or `other` |
| `status`, `stream` | upstream outcome |
| `request_headers`, `response_headers` | redacted header maps |
| `request_body`, `response_body` | `{json}` when the payload is JSON, else `{text}` |
| `events` | parsed stream events, `{name,data}` each |
| `events_truncated`, `body_truncated` | event or response-body capture caps hit |
| `request_body_truncated` | the request was forwarded intact but only its capture prefix was retained |
| `events_omitted` | streamed events or frames dropped by the capture caps |
| `usage` | optional provider counts; a reported zero is kept and an omitted count is absent |
| `model`, `finish_reason`, `output_text` | best-effort summary |
| `error` | proxy or relay failure text |

`GET /api/exchanges` returns list summaries newest first.
`GET /api/exchanges/{id}` returns the full record.
`GET /api/exchanges/{id}/events?cursor=<n>` returns the live projection.
`GET /api/exchanges/{id}/comparison` returns the related-turn comparison;
`?baseline=<id>` selects an eligible earlier exchange explicitly.
`DELETE /api/exchanges` clears memory and disk. `GET /api/config` describes the
running instance. `GET /healthz` returns `{"ok":true}` for a local liveness
probe.

The live projection carries `cursor`, the retained event count after this read;
`events`, only the retained events at or after the requested cursor; and the
mutable summary fields (`state`, `status`, `stream`, timings, usage, finish
reason, terminal signal, event omission counts). It also carries response
headers and body, output text, error, and completion time when those arrive, so
a terminal read is sufficient even after retention fills. Request headers and
the request body are omitted because the inspector already fetched them once.
Retained events are append-only, so the same cursor is safe to repeat. A cursor
past the retained end is clamped and returns no events. A negative, malformed,
or repeated `cursor` query is a 400.

## Storage and retention

The default data root is `$XDG_DATA_HOME/cake-proxy`, else
`~/.local/share/cake-proxy`; `$CAKE_PROXY_DATA_DIR` and `-data-dir` override it.
`-data-dir ""` keeps records in memory only.

Files are written atomically with mode `0600` into a `0700` directory. The
newest `-keep` finished exchanges are retained (`0` keeps all, default 200).
In-flight start records are never pruned. A start record left `in_flight` by a
crash is loaded as `interrupted` and kept until retention removes it. If two
files decode to the same record id, the newest by `started_at` is kept and the
duplicate is logged and skipped. A clear removes the in-memory and on-disk
records; a request that finishes after a clear does not recreate its record.

Event capture stops at 20,000 events, 32 MiB of retained event payload, or a
1 MiB single frame. Body capture stops at `-max-capture-mb`. Omitted events
are counted, and every cap is marked in the record. Relaying never stops at
those caps.

Request admission is separate: `-max-request-mb` bounds the body read from the
client. A request over admission is rejected locally with 413 before any
upstream request is made, but the rejected exchange is still recorded and its
ID is returned. A request within admission but above the capture limit is
forwarded byte for byte; its stored request body is the capture prefix and
`request_body_truncated` is true. `-max-body-mb` supplies both limits when the
independent flags are unset, so existing invocations retain their rejection
and capture behavior. Response body capture always uses the capture limit.

## UI

The UI is embedded in the binary (`internal/web/static`) and needs no build
step or network access. It polls `/api/exchanges` every 1.2 seconds. Selecting
an exchange fetches its full record once, then an in-flight selection polls
`/api/exchanges/{id}/events` with the retained-event cursor and merges only the
new events and mutable fields. A terminal live read carries the final response,
so the inspector does not fetch the full record again; completed selections stay
on the full record. Changing selections resets the cursor and ignores stale
responses. The comparison tab shows the selected baseline, a baseline picker,
separate current and baseline cache usage, and the first difference in each
changed prompt section. A baseline link opens that earlier exchange. All
provider content is rendered with `textContent`, never as HTML, under a
same-origin CSP. Only regular embedded assets are served; directory or missing
asset requests return 404. Interrupted records are labelled as such in the
list. Tab selection, scroll position, and open event rows are preserved across
refreshes.

A loopback listener rejects `Host` headers that do not name a loopback host.
That blocks a DNS-rebinding page from reading stored prompts through the
browser. A remote bind (`-allow-remote`) skips the check and has no
authentication, so it is only appropriate on a trusted network.

## Source layout

- `cmd/cake-proxy` — flags, server wiring, startup message
- `internal/proxy` — transparent relay and stream capture
- `internal/capture` — in-memory and on-disk exchange store
- `internal/openai` — usage, model, and output-text extraction for both APIs
- `internal/compare` — related-turn selection, prompt structure diff, prefix/token estimate, cache drop
- `internal/explain` — read-only CLI explanation resolution and text/JSON rendering
- `internal/cakesession` — isolated read-only compaction metadata from Cake transcripts
- `internal/sse` — incremental server-sent event parser
- `internal/web` — embedded inspector UI and JSON API

## Testing

- `internal/sse`: chunk boundaries, CRLF, multi-line data, comments, flush,
  leading UTF-8 BOM stripping across chunks, and omitting an oversized frame
  through its event boundary.
- `internal/openai`: sample bodies and event sequences for both APIs, plus the
  bounded incremental stream summary, refusal output text, payload-type event
  names, terminal output recovery, meaningful-output detection, terminal
  signal names, cache presence, DeepSeek hit/miss derivation, and cache
  precedence for overlapping representations.
- `internal/compare`: session-aware baseline selection, upstream/API/model
  filtering, default-port origin matching, changed instructions, reordered
  tools, append-only turns, incomplete request evidence, truncated evidence
  notes, cache drops with unknown or possible causes, prefix byte
  quantification, token estimates, truncated/non-JSON/missing evidence, UTF-8
  preview truncation, and usage presence helpers.
- `internal/capture`: lifecycle, start-record persistence and atomic
  replacement, interrupted recovery, retained interrupted records, duplicate-id
  load deduplication, clear during a request, memory-only mode, permissions,
  redaction, omitted-event counts, live response/timing fields, cursor-clamped
  projections, completion at the event cap, cache presence through a reload
  including legacy records, and read-only record loaders shared with store
  decoding without creating or pruning files.
- `internal/cakesession`: nearest committed checkpoint at or before the
  exchange, compaction-record fallback, malformed and oversized lines,
  session filtering, missing files, and read-only access.
- `internal/explain`: a post-compaction miss fixture (messages[4], 8,960 cached
  vs ~9,170 estimated prefix tokens), text and JSON evidence, explicit
  zero/unreported/zero input, incomplete and truncated bodies, path-target and
  automatic/explicit baselines, section markers, read-only proof with more
  records than the store keep default, missing data directories, transcript
  resolution and degradation, and unsafe session ids.
- `internal/proxy`: path mapping, header and credential handling, verbatim
  relay, incremental SSE delivery (the test blocks the upstream until the
  client has read the first event), early recognition of a mislabeled stream
  from a split prefix and a leading heartbeat, a two-turn session where the
  second stream exceeds the event cap and still reports terminal usage and a
  changed first instruction, tool-delta timing, terminal
  detection, ordinary JSON and JSON errors, client cancellation (including
  before upstream headers), SSE media type parsing, error
  pass-through, independent request admission and capture limits, local 413
  recording without an upstream call, intact forwarding with a truncated
  request capture, redirect pass-through, query redaction, malformed-query
  omission, transport-error URL redaction, the configured credential header,
  the stream event cap boundary, an omitted oversized frame followed by a
  terminal event, private-CA trust, default rejection of a self-signed
  upstream, hostname mismatch, unrelated-root rejection, and invalid CA-file
  startup errors.
- `internal/web`: index/assets, asset directory rejection, config, list/detail, incremental live events
  (initial, suffix, repeated, past-end, invalid, missing, and completion after
  omission), interrupted labels, Responses stream text, comparison selection
  and cache evidence, clear, 404.
- `cmd/cake-proxy`: listen validation, provider hostname matching, size-limit
  overflow rejection, public base formatting, usage text including `explain`,
  explain flag wiring and ordering, and Cake sessions-dir resolution.
