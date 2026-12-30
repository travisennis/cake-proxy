// Package proxy relays OpenAI-compatible requests to one upstream and records
// each exchange. Bodies, statuses, headers, and streaming bytes pass through
// unchanged; the only deliberate rewrite is the upstream credential.
package proxy

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/travisennis/cake-proxy/internal/capture"
	"github.com/travisennis/cake-proxy/internal/openai"
	"github.com/travisennis/cake-proxy/internal/sse"
)

// Options configures the relay.
type Options struct {
	Upstream          *url.URL
	UpstreamKey       string
	UpstreamKeyHeader string
	UpstreamCAFile    string
	Store             *capture.Store
	MaxRequestBytes   int64
	MaxCaptureBytes   int64
	// MaxBodyBytes is the pre-split compatibility limit. It supplies both
	// MaxRequestBytes and MaxCaptureBytes when those are zero.
	MaxBodyBytes int64
	Logger       *slog.Logger
}

// Proxy is an http.Handler that forwards /v1 requests and captures them.
type Proxy struct {
	upstream   *url.URL
	key        string
	keyHeader  string
	store      *capture.Store
	client     *http.Client
	maxRequest int64
	maxCapture int64
	log        *slog.Logger
	openCode   bool
	warnOnce   sync.Once
	now        func() time.Time
}

// New validates opts and builds the relay.
func New(opts Options) (*Proxy, error) {
	if opts.Upstream == nil {
		return nil, errors.New("upstream URL is required")
	}
	upstream := *opts.Upstream
	if upstream.Scheme != "http" && upstream.Scheme != "https" {
		return nil, fmt.Errorf("upstream must be http or https, got %q", upstream.Scheme)
	}
	if upstream.Host == "" {
		return nil, errors.New("upstream URL has no host")
	}
	if upstream.User != nil {
		return nil, errors.New("upstream URL must not embed credentials; use -upstream-key-env")
	}
	if upstream.RawQuery != "" || upstream.Fragment != "" {
		return nil, errors.New("upstream URL must not include a query or fragment")
	}
	if opts.UpstreamCAFile != "" && upstream.Scheme != "https" {
		return nil, errors.New("-upstream-ca-file requires an https upstream")
	}
	upstream.Path = strings.TrimRight(upstream.Path, "/")
	upstream.RawPath = ""

	var tlsConfig *tls.Config
	if opts.UpstreamCAFile != "" {
		roots, err := loadUpstreamCAs(opts.UpstreamCAFile)
		if err != nil {
			return nil, err
		}
		tlsConfig = &tls.Config{RootCAs: roots}
	}

	keyHeader := opts.UpstreamKeyHeader
	if keyHeader == "" {
		keyHeader = "Authorization"
	}
	legacyMax := opts.MaxBodyBytes
	if legacyMax <= 0 {
		legacyMax = 64 << 20
	}
	if opts.MaxRequestBytes <= 0 {
		opts.MaxRequestBytes = legacyMax
	}
	if opts.MaxCaptureBytes <= 0 {
		opts.MaxCaptureBytes = legacyMax
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ForceAttemptHTTP2:     true,
		DisableCompression:    true,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		TLSClientConfig:       tlsConfig,
		ExpectContinueTimeout: time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   8,
	}

	return &Proxy{
		upstream:  &upstream,
		key:       opts.UpstreamKey,
		keyHeader: keyHeader,
		store:     opts.Store,
		client: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		maxRequest: opts.MaxRequestBytes,
		maxCapture: opts.MaxCaptureBytes,
		log:        logger,
		openCode:   isOpenCodeHost(upstream.Hostname()),
		now:        time.Now,
	}, nil
}

// loadUpstreamCAs appends the PEM certificates at path to the platform's
// system roots. A private CA belongs in this file; a leaf issued by that CA
// normally arrives in the upstream's presented chain. A self-signed server
// certificate is its own trust anchor and belongs here.
func loadUpstreamCAs(path string) (*x509.CertPool, error) {
	pemBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read -upstream-ca-file %q: %w", path, err)
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, fmt.Errorf("load system certificate pool: %w", err)
	}
	if roots == nil {
		return nil, errors.New("load system certificate pool: no system roots available")
	}
	if !roots.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("-upstream-ca-file %q contains no PEM-encoded certificates", path)
	}
	return roots, nil
}

// Upstream reports the configured upstream base URL.
func (p *Proxy) Upstream() string {
	return p.upstream.String()
}

// ServeHTTP relays one request. The caller only routes API paths here.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	suffix := upstreamSuffix(r.URL.Path)
	if suffix == "" {
		http.Error(w, "cake-proxy: not an API path", http.StatusNotFound)
		return
	}

	target := *p.upstream
	target.Path = target.Path + suffix
	target.RawQuery = r.URL.RawQuery

	api := apiForPath(suffix)
	recordQuery := redactQuery(r.URL.RawQuery)
	recordTarget := target
	recordTarget.User = nil
	recordTarget.RawQuery = recordQuery

	body, err := readRequestBody(w, r, p.maxRequest)
	if err != nil {
		state := capture.StateError
		status := http.StatusBadRequest
		message := "read request body: " + err.Error()
		var tooLarge *http.MaxBytesError
		switch {
		case errors.As(err, &tooLarge):
			status = http.StatusRequestEntityTooLarge
			message = fmt.Sprintf("request body exceeds %d bytes", p.maxRequest)
		case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			state = capture.StateCanceled
			status = 499
			message = "client canceled the request"
		}
		exchangeID := p.store.Begin(capture.Meta{
			Method:         r.Method,
			Path:           r.URL.Path,
			Query:          recordQuery,
			UpstreamURL:    recordTarget.String(),
			API:            api,
			RequestHeaders: capture.RedactHeaders(r.Header, p.keyHeader),
		})
		w.Header().Set("X-Cake-Proxy-Exchange", exchangeID)
		p.finishFailure(exchangeID, state, status, message)
		http.Error(w, "cake-proxy: "+message, status)
		return
	}

	model, requestedStream := openai.ProbeRequest(body)
	capturedBody := body
	requestBodyTruncated := false
	if int64(len(capturedBody)) > p.maxCapture {
		// Copy the prefix so the record cannot retain the full admission-sized
		// backing array after the upstream request finishes.
		capturedBody = append([]byte(nil), body[:p.maxCapture]...)
		requestBodyTruncated = true
	}

	exchangeID := p.store.Begin(capture.Meta{
		Method:               r.Method,
		Path:                 r.URL.Path,
		Query:                recordQuery,
		UpstreamURL:          recordTarget.String(),
		API:                  api,
		Model:                model,
		Stream:               requestedStream,
		RequestHeaders:       capture.RedactHeaders(r.Header, p.keyHeader),
		RequestBody:          capture.FromBytes(capturedBody),
		RequestBodyTruncated: requestBodyTruncated,
	})
	w.Header().Set("X-Cake-Proxy-Exchange", exchangeID)

	upstreamRequest, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), bytes.NewReader(body))
	if err != nil {
		message := "build upstream request: " + sanitizeError(err, &target)
		p.finishError(exchangeID, http.StatusInternalServerError, message)
		http.Error(w, "cake-proxy: "+message, http.StatusInternalServerError)
		return
	}
	copyRequestHeaders(upstreamRequest.Header, r.Header)
	if p.key != "" {
		upstreamRequest.Header.Del("Authorization")
		upstreamRequest.Header.Del(p.keyHeader)
		if strings.EqualFold(p.keyHeader, "Authorization") {
			upstreamRequest.Header.Set(p.keyHeader, "Bearer "+p.key)
		} else {
			upstreamRequest.Header.Set(p.keyHeader, p.key)
		}
	}
	if p.openCode && upstreamRequest.Header.Get("x-opencode-session") == "" {
		p.warnOnce.Do(func() {
			p.log.Warn("OpenCode upstream request has no x-opencode-session; set provider = \"opencode\" on the cake model entry", "path", r.URL.Path)
		})
	}

	start := p.now()
	response, err := p.client.Do(upstreamRequest)
	if err != nil {
		state := capture.StateError
		status := http.StatusBadGateway
		message := "upstream request failed: " + sanitizeError(err, upstreamRequest.URL)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			state = capture.StateCanceled
			status = 499
			message = "client canceled the request"
		}
		p.finishFailure(exchangeID, state, status, message)
		http.Error(w, "cake-proxy: "+message, status)
		return
	}
	defer response.Body.Close()

	headersAfter := p.now().Sub(start)
	contentType := response.Header.Get("Content-Type")
	isSSE := isEventStream(contentType)
	copyResponseHeaders(w.Header(), response.Header, isSSE)
	w.Header().Set("X-Cake-Proxy-Exchange", exchangeID)
	w.WriteHeader(response.StatusCode)
	p.store.ResponseStarted(exchangeID, response.StatusCode, capture.RedactHeaders(response.Header, p.keyHeader), isSSE, headersAfter)

	timed := &firstByteReader{reader: response.Body, start: start, now: p.now, onFirst: func(elapsed time.Duration) {
		p.store.FirstByte(exchangeID, elapsed)
	}}
	relay := p.relay(w, timed, isSSE, exchangeID, api, r.Context(), start)

	var responseBody capture.Body
	analysis := relay.analysis
	if relay.streaming {
		isSSE = true
	} else if looksLikeSSE(relay.captured) {
		isSSE = true
		p.store.MarkStreaming(exchangeID)
		analysis, relay.stream = p.captureEvents(api, exchangeID, relay.captured)
	} else {
		responseBody = capture.FromBytes(relay.captured)
		analysis = openai.Analyze(api, responseBody, nil)
	}
	if analysis.Model == "" {
		analysis.Model = model
	}

	// A response relayed through upstream EOF is complete even when the
	// client closes the connection after reading it: that close cancels
	// r.Context(), but it is not an interruption of the relay. Canceled means
	// the relay stopped before the response was delivered.
	state := capture.StateComplete
	recordError := ""
	switch {
	case relay.writeErr != nil:
		state = capture.StateCanceled
		recordError = "client write failed: " + sanitizeError(relay.writeErr, &target)
	case errors.Is(relay.readErr, io.EOF):
		// The whole upstream body was relayed.
	case errors.Is(relay.readErr, context.Canceled) || errors.Is(relay.readErr, context.DeadlineExceeded):
		state = capture.StateCanceled
		recordError = "client canceled the request"
	case relay.readErr != nil:
		state = capture.StateError
		recordError = "read upstream response: " + sanitizeError(relay.readErr, &target)
	}

	p.store.Finish(exchangeID, capture.Finish{
		State:            state,
		Status:           response.StatusCode,
		ResponseHeaders:  capture.RedactHeaders(response.Header, p.keyHeader),
		ResponseBody:     responseBody,
		BodyTruncated:    relay.truncated,
		Model:            analysis.Model,
		FinishReason:     analysis.FinishReason,
		OutputText:       analysis.OutputText,
		Usage:            analysis.Usage,
		Stream:           isSSE,
		Headers:          headersAfter,
		TTFB:             timed.first,
		FirstOutput:      relay.stream.firstOutput,
		LongestGap:       relay.stream.longestGap,
		TerminalExpected: relay.stream.terminalExpected,
		TerminalEvent:    relay.stream.terminalEvent,
		Error:            recordError,
	})
}

func (p *Proxy) finishError(id string, status int, message string) {
	p.finishFailure(id, capture.StateError, status, message)
}

func (p *Proxy) finishFailure(id, state string, status int, message string) {
	if state == capture.StateCanceled {
		p.log.Info("proxy request canceled", "id", id, "status", status)
	} else {
		p.log.Warn("proxy request failed", "id", id, "status", status, "error", message)
	}
	p.store.Finish(id, capture.Finish{
		State:  state,
		Status: status,
		Error:  message,
	})
}

type streamStats struct {
	firstOutput      time.Duration
	longestGap       time.Duration
	terminalExpected string
	terminalEvent    string
}

type relayResult struct {
	captured  []byte
	truncated bool
	analysis  openai.Analysis
	writeErr  error
	readErr   error
	streaming bool
	stream    streamStats
}

// maxSSESniffBytes bounds the prefix copied while deciding whether a body
// that was not labeled text/event-stream is actually SSE.
const maxSSESniffBytes = 64 << 10

// streamCapture observes every parsed event, summarizes the whole stream, and
// retains events within the capture budget. The analyzer still sees events
// after the store fills, so final usage and finish reason survive the caps.
type streamCapture struct {
	store     *capture.Store
	id        string
	api       string
	analyzer  *openai.StreamAnalyzer
	maxEvents int
	maxBytes  int
	retained  int
	bytes     int
	omitted   int
	reported  int

	start            time.Time
	now              func() time.Time
	timing           bool
	seenEvent        bool
	lastEvent        time.Time
	longestGap       time.Duration
	hasOutput        bool
	firstOutput      time.Duration
	terminalExpected string
	terminalEvent    string
}

func newStreamCapture(api string, store *capture.Store, id string, start time.Time, now func() time.Time, timing bool) *streamCapture {
	if now == nil {
		now = time.Now
	}
	return &streamCapture{
		store:            store,
		id:               id,
		api:              api,
		analyzer:         openai.NewStreamAnalyzer(api),
		maxEvents:        capture.MaxEvents,
		maxBytes:         capture.MaxRetainedEventBytes,
		start:            start,
		now:              now,
		timing:           timing,
		terminalExpected: openai.TerminalSignal(api),
	}
}

func (c *streamCapture) observe(event sse.Event) {
	var now time.Time
	if c.timing {
		now = c.now()
		if c.seenEvent {
			if gap := now.Sub(c.lastEvent); gap > c.longestGap {
				c.longestGap = gap
			}
		}
		c.seenEvent = true
		c.lastEvent = now
	}

	converted := convertEvent(event)
	if c.terminalEvent == "" {
		c.terminalEvent = openai.ObservedTerminal(c.api, converted)
	}
	if c.analyzer.Observe(converted) && c.timing && !c.hasOutput {
		c.firstOutput = now.Sub(c.start)
		c.hasOutput = true
	}

	size := len(event.Name) + len(event.Data)
	if c.retained >= c.maxEvents || c.bytes+size > c.maxBytes {
		c.omitted++
		return
	}
	if c.store.AppendEvent(c.id, converted) {
		c.retained++
		c.bytes += size
	}
}

func (c *streamCapture) addOmitted(n int) {
	if n > 0 {
		c.omitted += n
	}
}

func (c *streamCapture) flushOmitted() {
	if c.omitted <= c.reported {
		return
	}
	c.store.OmitEvents(c.id, c.omitted-c.reported)
	c.reported = c.omitted
}

func (c *streamCapture) analysis() openai.Analysis {
	return c.analyzer.Analysis()
}

func (c *streamCapture) stats() streamStats {
	return streamStats{
		firstOutput:      c.firstOutput,
		longestGap:       c.longestGap,
		terminalExpected: c.terminalExpected,
		terminalEvent:    c.terminalEvent,
	}
}

// relay copies provider bytes to the client, flushing each chunk for SSE, and
// keeps a bounded copy for inspection. It must never buffer a stream. A body
// that was not labeled SSE is copied through immediately while a bounded
// prefix is inspected; once it looks like SSE, the same bytes are replayed
// into the live parser and the store.
func (p *Proxy) relay(w http.ResponseWriter, reader io.Reader, isSSE bool, id, api string, ctx context.Context, start time.Time) relayResult {
	flusher, canFlush := w.(http.Flusher)
	buffer := make([]byte, 32*1024)
	var captured bytes.Buffer
	var parser *sse.Parser
	var stream *streamCapture
	streaming := isSSE
	decided := isSSE
	var sniff []byte
	if streaming {
		parser = sse.New(capture.MaxEventBytes)
		stream = newStreamCapture(api, p.store, id, start, p.now, true)
	}
	var result relayResult

	for {
		n, err := reader.Read(buffer)
		if n > 0 {
			chunk := buffer[:n]
			if !result.truncated {
				remaining := p.maxCapture - int64(captured.Len())
				if remaining <= 0 {
					result.truncated = true
				} else {
					take := int64(n)
					if take > remaining {
						take = remaining
						result.truncated = true
					}
					captured.Write(chunk[:take])
				}
			}

			if !decided {
				var extra []byte
				if room := maxSSESniffBytes - len(sniff); room > 0 {
					take := len(chunk)
					if take > room {
						take = room
					}
					sniff = append(sniff, chunk[:take]...)
					extra = chunk[take:]
				} else {
					extra = chunk
				}

				decision := sseSniffDecision(sniff)
				if decision == sseSniffUnknown && len(sniff) >= maxSSESniffBytes {
					decision = sseSniffBody
				}
				switch decision {
				case sseSniffStream:
					streaming = true
					decided = true
					parser = sse.New(capture.MaxEventBytes)
					stream = newStreamCapture(api, p.store, id, start, p.now, true)
					p.store.MarkStreaming(id)
					stream.addOmitted(parser.Feed(sniff, stream.observe))
					if len(extra) > 0 {
						stream.addOmitted(parser.Feed(extra, stream.observe))
					}
					stream.flushOmitted()
				case sseSniffBody:
					decided = true
				}
			} else if streaming {
				stream.addOmitted(parser.Feed(chunk, stream.observe))
				stream.flushOmitted()
			}

			if _, writeErr := w.Write(chunk); writeErr != nil {
				result.writeErr = writeErr
				result.readErr = writeErr
				break
			}
			if (streaming || !decided) && canFlush {
				flusher.Flush()
			}
		}
		if err != nil {
			result.readErr = err
			break
		}
		if ctx.Err() != nil {
			result.readErr = ctx.Err()
			break
		}
	}
	if streaming {
		parser.Flush(stream.observe)
		stream.flushOmitted()
		result.analysis = stream.analysis()
		result.stream = stream.stats()
	}
	result.streaming = streaming
	result.captured = captured.Bytes()
	return result
}

// captureEvents parses a body that was labeled JSON but still reaches the
// fallback path. It replays the captured bytes through the same bounded
// parser, event budget, analyzer, and terminal detection. Replayed events have
// no truthful arrival timing, so only terminal and summary fields are used.
func (p *Proxy) captureEvents(api, id string, raw []byte) (openai.Analysis, streamStats) {
	stream := newStreamCapture(api, p.store, id, time.Time{}, nil, false)
	parser := sse.New(capture.MaxEventBytes)
	stream.addOmitted(parser.Feed(raw, stream.observe))
	parser.Flush(stream.observe)
	stream.flushOmitted()
	return stream.analysis(), stream.stats()
}

// sseSniff is the result of inspecting a bounded prefix of an unlabeled body.
type sseSniff int

const (
	sseSniffUnknown sseSniff = iota
	sseSniffBody
	sseSniffStream
)

var sseFields = []string{"data", "event", "id", "retry"}

// sseSniffDecision recognizes an SSE field or a leading comment line. It
// returns unknown while the prefix could still become one of those forms.
func sseSniffDecision(prefix []byte) sseSniff {
	trimmed := trimSSEPrefix(prefix)
	if len(trimmed) == 0 {
		return sseSniffUnknown
	}
	if trimmed[0] == ':' {
		return sseSniffStream
	}
	for _, field := range sseFields {
		name := []byte(field)
		if len(trimmed) <= len(name) && bytes.HasPrefix(name, trimmed) {
			return sseSniffUnknown
		}
		if bytes.HasPrefix(trimmed, name) {
			rest := trimmed[len(name):]
			if len(rest) == 0 {
				return sseSniffUnknown
			}
			if rest[0] == ':' || rest[0] == '\n' || rest[0] == '\r' {
				return sseSniffStream
			}
			return sseSniffBody
		}
	}
	return sseSniffBody
}

func trimSSEPrefix(raw []byte) []byte {
	bom := []byte{0xef, 0xbb, 0xbf}
	if bytes.HasPrefix(raw, bom) {
		raw = raw[len(bom):]
	} else if len(raw) < len(bom) && bytes.HasPrefix(bom, raw) {
		return nil
	}
	return bytes.TrimLeft(raw, " \t\r\n")
}

func readRequestBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	defer r.Body.Close()
	return io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
}

// upstreamSuffix strips the proxy's /v1 mount so that
// http://proxy/v1/chat/completions maps to <upstream>/chat/completions.
func upstreamSuffix(path string) string {
	if path == "/v1" || path == "/v1/" {
		return "/"
	}
	if strings.HasPrefix(path, "/v1/") {
		return path[len("/v1"):]
	}
	if path == "/chat/completions" || path == "/responses" {
		return path
	}
	return ""
}

func apiForPath(suffix string) string {
	switch {
	case strings.HasSuffix(suffix, "/chat/completions"):
		return openai.APIChatCompletions
	case strings.HasSuffix(suffix, "/responses"):
		return openai.APIResponses
	default:
		return openai.APIOther
	}
}

func convertEvent(event sse.Event) capture.Event {
	var data any
	if err := json.Unmarshal([]byte(event.Data), &data); err != nil {
		data = event.Data
	}
	return capture.Event{Name: event.Name, Data: data}
}

func redactQuery(raw string) string {
	if raw == "" {
		return ""
	}
	values, err := url.ParseQuery(raw)
	if err != nil {
		// A partially parsed query can still contain a credential in a
		// parameter that failed to parse. Omit it rather than guess.
		return ""
	}
	changed := false
	for key := range values {
		switch strings.ToLower(key) {
		case "api_key", "apikey", "key", "token", "access_token", "authorization":
			values[key] = []string{"redacted"}
			changed = true
		}
	}
	if !changed {
		return raw
	}
	return values.Encode()
}

// sanitizeError returns an error string safe for records, logs, and client
// responses. Transport errors can embed the full request URL, including its
// query, so a url.Error is rebuilt with a redacted URL and any remaining text
// has the raw target and query replaced.
func sanitizeError(err error, target *url.URL) string {
	if err == nil {
		return ""
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		inner := ""
		if urlErr.Err != nil {
			inner = sanitizeError(urlErr.Err, target)
		}
		op := urlErr.Op
		if op == "" {
			op = "request"
		}
		if inner == "" {
			return fmt.Sprintf("%s %q", op, redactURL(urlErr.URL))
		}
		return fmt.Sprintf("%s %q: %s", op, redactURL(urlErr.URL), inner)
	}
	return sanitizeURLText(err.Error(), target)
}

func sanitizeURLText(text string, target *url.URL) string {
	if target == nil {
		return text
	}
	if raw := target.String(); raw != "" {
		if safe := redactURL(raw); safe != raw {
			text = strings.ReplaceAll(text, raw, safe)
		}
	}
	if raw := target.RawQuery; raw != "" {
		if safe := redactQuery(raw); safe != raw {
			text = strings.ReplaceAll(text, raw, safe)
		}
	}
	return text
}

func redactURL(raw string) string {
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "<redacted-url>"
	}
	parsed.User = nil
	parsed.Fragment = ""
	parsed.RawQuery = redactQuery(parsed.RawQuery)
	return parsed.String()
}

func looksLikeSSE(raw []byte) bool {
	trimmed := trimSSEPrefix(raw)
	if len(trimmed) == 0 {
		return false
	}
	if trimmed[0] == ':' {
		return true
	}
	for _, field := range sseFields {
		name := []byte(field)
		if !bytes.HasPrefix(trimmed, name) {
			continue
		}
		rest := trimmed[len(name):]
		return len(rest) > 0 && (rest[0] == ':' || rest[0] == '\n' || rest[0] == '\r')
	}
	return false
}

// isEventStream reports whether a Content-Type names an SSE media type. It
// parses the media type so case and parameters are accepted while a lookalike
// such as text/event-streamish is not. ParseMediaType can return the media
// type together with a parameter error; use it when present and fall back to a
// prefix check only when no media type could be parsed.
func isEventStream(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if mediaType != "" {
		return strings.EqualFold(mediaType, "text/event-stream")
	}
	if err == nil {
		return false
	}
	trimmed := strings.ToLower(strings.TrimSpace(contentType))
	if i := strings.IndexByte(trimmed, ';'); i >= 0 {
		trimmed = strings.TrimSpace(trimmed[:i])
	}
	return trimmed == "text/event-stream"
}

func isOpenCodeHost(host string) bool {
	host = strings.ToLower(host)
	return host == "opencode.ai" || strings.HasSuffix(host, ".opencode.ai")
}

func copyRequestHeaders(dst, src http.Header) {
	drop := hopByHop(src)
	for name, values := range src {
		canonical := textproto.CanonicalMIMEHeaderKey(name)
		if drop[canonical] {
			continue
		}
		switch canonical {
		case "Host", "Content-Length", "Accept-Encoding":
			continue
		}
		dst[name] = append([]string(nil), values...)
	}
}

func copyResponseHeaders(dst, src http.Header, streaming bool) {
	drop := hopByHop(src)
	for name, values := range src {
		canonical := textproto.CanonicalMIMEHeaderKey(name)
		if drop[canonical] {
			continue
		}
		if streaming && canonical == "Content-Length" {
			continue
		}
		dst[name] = append([]string(nil), values...)
	}
}

func hopByHop(header http.Header) map[string]bool {
	drop := map[string]bool{
		"Connection":          true,
		"Proxy-Connection":    true,
		"Keep-Alive":          true,
		"Proxy-Authenticate":  true,
		"Proxy-Authorization": true,
		"Te":                  true,
		"Trailer":             true,
		"Transfer-Encoding":   true,
		"Upgrade":             true,
	}
	for _, value := range header["Connection"] {
		for _, token := range strings.Split(value, ",") {
			token = strings.TrimSpace(token)
			if token != "" {
				drop[textproto.CanonicalMIMEHeaderKey(token)] = true
			}
		}
	}
	return drop
}

// firstByteReader records when the provider's first response byte arrives.
type firstByteReader struct {
	reader  io.Reader
	start   time.Time
	now     func() time.Time
	onFirst func(time.Duration)
	first   time.Duration
	seen    bool
}

func (f *firstByteReader) Read(p []byte) (int, error) {
	n, err := f.reader.Read(p)
	if n > 0 && !f.seen {
		f.seen = true
		if f.now == nil {
			f.now = time.Now
		}
		f.first = f.now().Sub(f.start)
		if f.onFirst != nil {
			f.onFirst(f.first)
		}
	}
	return n, err
}
