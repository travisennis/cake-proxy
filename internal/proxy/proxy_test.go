package proxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/travisennis/cake-proxy/internal/capture"
	"github.com/travisennis/cake-proxy/internal/sse"
)

func setup(t *testing.T, upstream http.Handler, mutate func(*Options)) (*capture.Store, *httptest.Server) {
	t.Helper()
	upstreamServer := httptest.NewServer(upstream)
	t.Cleanup(upstreamServer.Close)

	store, err := capture.New("", 50, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse(upstreamServer.URL + "/api/v1")
	if err != nil {
		t.Fatal(err)
	}
	options := Options{
		Upstream:     target,
		Store:        store,
		MaxBodyBytes: 1 << 20,
		Logger:       slog.New(slog.DiscardHandler),
	}
	if mutate != nil {
		mutate(&options)
	}
	relay, err := New(options)
	if err != nil {
		t.Fatal(err)
	}
	proxyServer := httptest.NewServer(relay)
	t.Cleanup(proxyServer.Close)
	return store, proxyServer
}

func waitForRecord(t *testing.T, store *capture.Store, id string) capture.Exchange {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		record, ok := store.Get(id)
		if ok && record.State != capture.StateInFlight {
			return record
		}
		if time.Now().After(deadline) {
			t.Fatalf("exchange %s did not finish; last state %q", id, record.State)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type seenRequest struct {
	path string
	auth string
	body string
}

func TestChatCompletionRelayAndCapture(t *testing.T) {
	seen := make(chan seenRequest, 1)
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen <- seenRequest{path: r.URL.Path, auth: r.Header.Get("Authorization"), body: string(body)}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{
			"id":"chatcmpl-1",
			"model":"deepseek-v4.1-flash",
			"choices":[{"message":{"role":"assistant","content":"Hello"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13}
		}`)
	})
	store, server := setup(t, upstream, func(options *Options) {
		options.UpstreamKey = "upstream-secret"
	})

	requestBody := `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`
	request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader(requestBody))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer placeholder")
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	responseBody, _ := io.ReadAll(response.Body)

	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.StatusCode, responseBody)
	}
	got := <-seen
	if got.path != "/api/v1/chat/completions" {
		t.Fatalf("upstream path = %q", got.path)
	}
	if got.auth != "Bearer upstream-secret" {
		t.Fatalf("upstream authorization = %q", got.auth)
	}
	if got.body != requestBody {
		t.Fatalf("upstream body = %q", got.body)
	}
	if !strings.Contains(string(responseBody), `"Hello"`) {
		t.Fatalf("response body = %s", responseBody)
	}
	id := response.Header.Get("X-Cake-Proxy-Exchange")
	if id == "" {
		t.Fatal("missing exchange id header")
	}

	record := waitForRecord(t, store, id)
	if record.State != capture.StateComplete || record.Status != http.StatusOK {
		t.Fatalf("record = %#v", record)
	}
	if record.API != "chat_completions" || record.Model != "deepseek-v4.1-flash" {
		t.Fatalf("record api/model = %q / %q", record.API, record.Model)
	}
	if record.OutputText != "Hello" || record.FinishReason != "stop" {
		t.Fatalf("output = %q, finish = %q", record.OutputText, record.FinishReason)
	}
	if record.Usage == nil || record.Usage.TotalTokens != 13 {
		t.Fatalf("usage = %#v", record.Usage)
	}
	if record.RequestHeaders["Authorization"][0] != "<redacted>" {
		t.Fatalf("stored authorization = %v", record.RequestHeaders["Authorization"])
	}
	if len(record.RequestBody.JSON) == 0 {
		t.Fatalf("request body not captured: %#v", record.RequestBody)
	}
	if record.Stream {
		t.Fatal("non-streaming response marked as stream")
	}
}

func TestStreamingResponsesRelayAndCapture(t *testing.T) {
	release := make(chan struct{})
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"delta\":\"Hel\"}\n\n")
		flusher.Flush()
		<-release
		fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"delta\":\"lo\"}\n\n")
		fmt.Fprint(w, "event: response.completed\ndata: {\"response\":{\"model\":\"gpt-x\",\"status\":\"completed\",\"usage\":{\"input_tokens\":7,\"output_tokens\":2,\"total_tokens\":9}}}\n\n")
		flusher.Flush()
	})
	store, server := setup(t, upstream, nil)

	request, err := http.NewRequest(
		http.MethodPost,
		server.URL+"/v1/responses",
		strings.NewReader(`{"model":"gpt-x","stream":true}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	reader := bufio.NewReader(response.Body)
	type readResult struct {
		line string
		err  error
	}
	first := make(chan readResult, 1)
	go func() {
		line, err := reader.ReadString('\n')
		first <- readResult{line: line, err: err}
	}()

	select {
	case result := <-first:
		if result.err != nil {
			close(release)
			t.Fatalf("read first event: %v", result.err)
		}
		if !strings.Contains(result.line, "response.output_text.delta") {
			close(release)
			t.Fatalf("first line = %q", result.line)
		}
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("proxy buffered the first SSE event instead of flushing it")
	}
	close(release)

	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rest), `"lo"`) {
		t.Fatalf("remaining stream = %s", rest)
	}

	id := response.Header.Get("X-Cake-Proxy-Exchange")
	record := waitForRecord(t, store, id)
	if !record.Stream || record.State != capture.StateComplete {
		t.Fatalf("record = %#v", record)
	}
	if len(record.Events) != 3 {
		t.Fatalf("events = %d: %#v", len(record.Events), record.Events)
	}
	if record.OutputText != "Hello" || record.FinishReason != "completed" {
		t.Fatalf("output = %q, finish = %q", record.OutputText, record.FinishReason)
	}
	if record.Usage == nil || record.Usage.InputTokens != 7 || record.Usage.OutputTokens != 2 {
		t.Fatalf("usage = %#v", record.Usage)
	}
}

func TestUpstreamErrorPassesThrough(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"slow down"}}`)
	})
	store, server := setup(t, upstream, nil)

	response, err := (&http.Client{Timeout: 5 * time.Second}).Post(
		server.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(`{"model":"m"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(body), "slow down") {
		t.Fatalf("status = %d, body = %s", response.StatusCode, body)
	}

	record := waitForRecord(t, store, response.Header.Get("X-Cake-Proxy-Exchange"))
	if record.Status != http.StatusTooManyRequests || record.State != capture.StateComplete {
		t.Fatalf("record = %#v", record)
	}
	if string(record.ResponseBody.JSON) == "" {
		t.Fatalf("error body not captured: %#v", record.ResponseBody)
	}
}

func TestRequestTooLarge(t *testing.T) {
	var called atomic.Bool
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called.Store(true)
	})
	store, server := setup(t, upstream, func(options *Options) {
		options.MaxBodyBytes = 64
	})

	response, err := (&http.Client{Timeout: 5 * time.Second}).Post(
		server.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(strings.Repeat("x", 200)),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d", response.StatusCode)
	}
	if called.Load() {
		t.Fatal("oversized request reached the upstream")
	}
	if store.Count() != 0 {
		t.Fatalf("oversized request was recorded: %d", store.Count())
	}
}

func TestStreamCaptureBoundsRetainedBytesAndKeepsSummary(t *testing.T) {
	store, err := capture.New("", 10, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	id := store.Begin(capture.Meta{})
	stream := newStreamCapture("chat_completions", store, id)

	first := sse.Event{Data: `{"choices":[{"delta":{"content":"A"}}]}`}
	stream.maxEvents = 10
	stream.maxBytes = len(first.Data)
	stream.observe(first)
	stream.observe(sse.Event{Data: `{"choices":[{"delta":{"content":"B"}}]}`})
	stream.observe(sse.Event{Data: `{"model":"m","choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`})
	stream.flushOmitted()

	record, _ := store.Get(id)
	if len(record.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(record.Events))
	}
	if record.EventsOmitted != 2 || !record.EventsTruncated {
		t.Fatalf("omitted = %d, truncated = %v", record.EventsOmitted, record.EventsTruncated)
	}
	analysis := stream.analysis()
	if analysis.FinishReason != "stop" || analysis.Usage == nil || analysis.Usage.InputTokens != 5 {
		t.Fatalf("analysis = %#v", analysis)
	}
}

func TestMislabeledSSEBodyIsParsed(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, "data: {\"model\":\"m\",\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	store, server := setup(t, upstream, nil)

	response, err := (&http.Client{Timeout: 5 * time.Second}).Post(
		server.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(`{"model":"m"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	_, _ = io.ReadAll(response.Body)

	record := waitForRecord(t, store, response.Header.Get("X-Cake-Proxy-Exchange"))
	if !record.Stream || len(record.Events) != 2 {
		t.Fatalf("stream = %v, events = %#v", record.Stream, record.Events)
	}
	if record.OutputText != "Hi" {
		t.Fatalf("output = %q", record.OutputText)
	}
}

func TestMislabeledSSEOversizedFrameIsOmitted(t *testing.T) {
	first := "data: {\"choices\":[{\"delta\":{\"content\":\"A\"}}]}\n\n"
	overSized := "data: {\"choices\":[{\"delta\":{\"content\":\"" +
		strings.Repeat("x", capture.MaxEventBytes+4096) + "\"}}]}\n\n"
	terminal := streamFixtures[0].terminal
	stream := first + overSized + terminal

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, stream)
	})
	store, server := setup(t, upstream, func(options *Options) {
		options.MaxBodyBytes = 4 << 20
	})

	response, err := (&http.Client{Timeout: 30 * time.Second}).Post(
		server.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(`{"model":"m"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != stream {
		t.Fatalf("downstream bytes changed: got %d bytes, want %d", len(body), len(stream))
	}

	record := waitForRecord(t, store, response.Header.Get("X-Cake-Proxy-Exchange"))
	if !record.Stream || len(record.Events) != 2 {
		t.Fatalf("stream = %v, events = %d", record.Stream, len(record.Events))
	}
	if record.EventsOmitted != 1 || !record.EventsTruncated {
		t.Fatalf("omitted = %d, truncated = %v", record.EventsOmitted, record.EventsTruncated)
	}
	if record.Usage == nil || record.Usage.InputTokens != 10 || record.FinishReason != "stop" {
		t.Fatalf("usage = %#v, finish = %q", record.Usage, record.FinishReason)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestOpenCodeHost(t *testing.T) {
	cases := map[string]bool{
		"opencode.ai":      true,
		"zen.opencode.ai":  true,
		"OPENCODE.AI":      true,
		"notopencode.ai":   false,
		"opencode.ai.evil": false,
		"example.com":      false,
		"":                 false,
	}
	for host, want := range cases {
		if got := isOpenCodeHost(host); got != want {
			t.Errorf("isOpenCodeHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestMissingOpenCodeSessionWarnsOnce(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	store, err := capture.New("", 10, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse("https://opencode.ai/zen/go/v1")
	if err != nil {
		t.Fatal(err)
	}
	relay, err := New(Options{
		Upstream:     target,
		Store:        store,
		MaxBodyBytes: 1 << 20,
		Logger:       logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	relay.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"MissingSessionID"}}`)),
			Request:    r,
		}, nil
	})
	server := httptest.NewServer(relay)
	defer server.Close()

	send := func(session string) {
		request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		if session != "" {
			request.Header.Set("x-opencode-session", session)
		}
		response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}

	send("")
	if got := strings.Count(logs.String(), "x-opencode-session"); got != 1 {
		t.Fatalf("missing-session warnings = %d, want 1; logs: %s", got, logs.String())
	}
	send("")
	if got := strings.Count(logs.String(), "x-opencode-session"); got != 1 {
		t.Fatalf("warning repeated: %d; logs: %s", got, logs.String())
	}
	send("session-id")
	if got := strings.Count(logs.String(), "x-opencode-session"); got != 1 {
		t.Fatalf("warning after header present: %d; logs: %s", got, logs.String())
	}
}

func TestProviderHeadersAreForwarded(t *testing.T) {
	seen := make(chan http.Header, 1)
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"model":"m","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	})
	store, server := setup(t, upstream, nil)

	request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("x-opencode-session", "019c0ffee-session")
	request.Header.Set("X-Custom-Trace", "trace-1")
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	got := <-seen
	if got.Get("x-opencode-session") != "019c0ffee-session" {
		t.Errorf("upstream x-opencode-session = %q", got.Get("x-opencode-session"))
	}
	if got.Get("X-Custom-Trace") != "trace-1" {
		t.Errorf("upstream X-Custom-Trace = %q", got.Get("X-Custom-Trace"))
	}

	record := waitForRecord(t, store, response.Header.Get("X-Cake-Proxy-Exchange"))
	if record.RequestHeaders["X-Opencode-Session"][0] != "019c0ffee-session" {
		t.Errorf("captured x-opencode-session = %v", record.RequestHeaders["X-Opencode-Session"])
	}
}

func TestCustomCredentialHeader(t *testing.T) {
	seen := make(chan [2]string, 1)
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- [2]string{r.Header.Get("X-Api-Key"), r.Header.Get("Authorization")}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{}`)
	})
	_, server := setup(t, upstream, func(options *Options) {
		options.UpstreamKey = "k"
		options.UpstreamKeyHeader = "X-Api-Key"
	})

	request, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/responses", strings.NewReader(`{"model":"m"}`))
	request.Header.Set("Authorization", "Bearer placeholder")
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()

	got := <-seen
	if got[0] != "k" {
		t.Fatalf("upstream x-api-key = %q", got[0])
	}
	if got[1] != "" {
		t.Fatalf("client authorization leaked: %q", got[1])
	}
}

func TestUpstreamFailureIsRecorded(t *testing.T) {
	store, err := capture.New("", 10, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	relay, err := New(Options{
		Upstream:     &url.URL{Scheme: "http", Host: "127.0.0.1:1"},
		Store:        store,
		MaxBodyBytes: 1 << 20,
		Logger:       slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(relay)
	defer server.Close()

	response, err := (&http.Client{Timeout: 5 * time.Second}).Post(
		server.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(`{"model":"m"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d", response.StatusCode)
	}

	id := response.Header.Get("X-Cake-Proxy-Exchange")
	record := waitForRecord(t, store, id)
	if record.State != capture.StateError || record.Error == "" {
		t.Fatalf("record = %#v", record)
	}
}

// testRelay builds a proxy whose upstream is replaced by transport, so a test
// can control exactly what the relay reads and writes.
func testRelay(t *testing.T, transport http.RoundTripper) (*Proxy, *capture.Store) {
	t.Helper()
	store, err := capture.New("", 10, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	relay, err := New(Options{
		Upstream:     &url.URL{Scheme: "http", Host: "upstream.test"},
		Store:        store,
		MaxBodyBytes: 1 << 20,
		Logger:       slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	relay.client.Transport = transport
	return relay, store
}

func upstreamResponse(request *http.Request, contentType string, body io.ReadCloser) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{contentType}},
		Body:       body,
		Request:    request,
	}
}

// eofReader returns its whole body together with io.EOF, the way the relay
// sees a provider response that is fully delivered in one read.
type eofReader struct {
	data []byte
	done bool
}

func (r *eofReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	r.done = true
	return copy(p, r.data), io.EOF
}

// partialErrorReader returns its data, then a terminal read error.
type partialErrorReader struct {
	data []byte
	err  error
	done bool
}

func (r *partialErrorReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	r.done = true
	return copy(p, r.data), nil
}

// cancelingWriter cancels the request context on the first write, matching a
// client that closes the connection after reading the response.
type cancelingWriter struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w *cancelingWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	if w.cancel != nil {
		w.cancel()
		w.cancel = nil
	}
	return n, err
}

// failingWriter models a connection that can no longer be written to.
type failingWriter struct {
	*httptest.ResponseRecorder
	err error
}

func (w *failingWriter) Write([]byte) (int, error) { return 0, w.err }

func serveProxy(t *testing.T, relay *Proxy, path string, writer http.ResponseWriter, ctx context.Context) string {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"m","messages":[]}`))
	request.Header.Set("Content-Type", "application/json")
	relay.ServeHTTP(writer, request.WithContext(ctx))
	return writer.Header().Get("X-Cake-Proxy-Exchange")
}

func TestCompleteResponseThenClientCloseIsComplete(t *testing.T) {
	body := `{"model":"m","choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`
	relay, store := testRelay(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return upstreamResponse(r, "application/json", io.NopCloser(&eofReader{data: []byte(body)})), nil
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &cancelingWriter{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
	id := serveProxy(t, relay, "/v1/chat/completions", writer, ctx)

	record := waitForRecord(t, store, id)
	if record.State != capture.StateComplete {
		t.Fatalf("state = %q, error = %q; a delivered response followed by client close is complete", record.State, record.Error)
	}
	if record.Error != "" {
		t.Fatalf("complete record has error %q", record.Error)
	}
	if record.OutputText != "done" || record.FinishReason != "stop" {
		t.Fatalf("output = %q, finish = %q", record.OutputText, record.FinishReason)
	}
}

func TestStreamingClientCancelIsCanceled(t *testing.T) {
	stream := "data: {\"model\":\"m\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
	relay, store := testRelay(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return upstreamResponse(r, "text/event-stream", io.NopCloser(strings.NewReader(stream))), nil
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writer := &cancelingWriter{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
	id := serveProxy(t, relay, "/v1/chat/completions", writer, ctx)

	record := waitForRecord(t, store, id)
	if record.State != capture.StateCanceled {
		t.Fatalf("state = %q, error = %q; a stream cut off by the client is canceled", record.State, record.Error)
	}
	if !strings.Contains(record.Error, "client canceled the request") {
		t.Fatalf("error = %q", record.Error)
	}
}

func TestUpstreamReadErrorIsRecordedAsError(t *testing.T) {
	readErr := errors.New("upstream connection reset")
	relay, store := testRelay(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := &partialErrorReader{data: []byte(`{"model":"m"}`), err: readErr}
		return upstreamResponse(r, "application/json", io.NopCloser(body)), nil
	}))
	writer := httptest.NewRecorder()
	id := serveProxy(t, relay, "/v1/chat/completions", writer, context.Background())

	record := waitForRecord(t, store, id)
	if record.State != capture.StateError {
		t.Fatalf("state = %q, error = %q; an upstream read error is an error", record.State, record.Error)
	}
	if !strings.Contains(record.Error, "read upstream response: upstream connection reset") {
		t.Fatalf("error = %q", record.Error)
	}
}

func TestClientWriteFailureIsCanceled(t *testing.T) {
	body := `{"model":"m","choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`
	relay, store := testRelay(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return upstreamResponse(r, "application/json", io.NopCloser(&eofReader{data: []byte(body)})), nil
	}))
	writeErr := errors.New("broken pipe")
	writer := &failingWriter{ResponseRecorder: httptest.NewRecorder(), err: writeErr}
	id := serveProxy(t, relay, "/v1/chat/completions", writer, context.Background())

	record := waitForRecord(t, store, id)
	if record.State != capture.StateCanceled {
		t.Fatalf("state = %q, error = %q; a client write failure is canceled", record.State, record.Error)
	}
	if !strings.Contains(record.Error, "client write failed: broken pipe") {
		t.Fatalf("error = %q", record.Error)
	}
}

func TestRedactQuery(t *testing.T) {
	cases := map[string]string{
		"":                               "",
		"foo=bar":                        "foo=bar",
		"api_key=secret&foo=bar":         "api_key=redacted&foo=bar",
		"token=a&key=b":                  "key=redacted&token=redacted",
		"access_token=x&authorization=y": "access_token=redacted&authorization=redacted",
	}
	for input, want := range cases {
		if got := redactQuery(input); got != want {
			t.Errorf("redactQuery(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	var followed atomic.Bool
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		followed.Store(true)
	}))
	defer elsewhere.Close()

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", elsewhere.URL+"/elsewhere")
		w.WriteHeader(http.StatusTemporaryRedirect)
		fmt.Fprint(w, "redirect body")
	})
	store, server := setup(t, upstream, nil)

	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Post(
		server.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(`{"model":"m"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusTemporaryRedirect || string(body) != "redirect body" {
		t.Fatalf("status = %d, body = %q", response.StatusCode, body)
	}
	if followed.Load() {
		t.Fatal("proxy followed the upstream redirect")
	}
	record := waitForRecord(t, store, response.Header.Get("X-Cake-Proxy-Exchange"))
	if record.Status != http.StatusTemporaryRedirect {
		t.Fatalf("record status = %d", record.Status)
	}
}

func TestUnknownPathIsRejected(t *testing.T) {
	_, server := setup(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("upstream should not be called")
	}), nil)

	response, err := (&http.Client{Timeout: 5 * time.Second}).Get(server.URL + "/nope")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d", response.StatusCode)
	}
}

type streamFixture struct {
	name          string
	path          string
	filler        string
	terminal      string
	trailer       string
	trailerEvents int
	finish        string
}

var streamFixtures = []streamFixture{
	{
		name:          "chat_completions",
		path:          "/v1/chat/completions",
		filler:        "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n",
		terminal:      "data: {\"model\":\"m\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n",
		trailer:       "data: [DONE]\n\n",
		trailerEvents: 1,
		finish:        "stop",
	},
	{
		name:     "responses",
		path:     "/v1/responses",
		filler:   "event: response.output_text.delta\ndata: {\"delta\":\"x\"}\n\n",
		terminal: "event: response.completed\ndata: {\"response\":{\"model\":\"m\",\"status\":\"completed\",\"usage\":{\"input_tokens\":10,\"output_tokens\":2,\"total_tokens\":12}}}\n\n",
		finish:   "completed",
	},
}

func runStream(t *testing.T, path, stream string) capture.Exchange {
	t.Helper()
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, stream)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	})
	store, server := setup(t, upstream, func(options *Options) {
		options.MaxBodyBytes = 8 << 20
	})
	response, err := (&http.Client{Timeout: 30 * time.Second}).Post(
		server.URL+path,
		"application/json",
		strings.NewReader(`{"model":"m","stream":true}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != stream {
		t.Fatalf("downstream bytes changed: got %d bytes, want %d", len(body), len(stream))
	}
	return waitForRecord(t, store, response.Header.Get("X-Cake-Proxy-Exchange"))
}

func assertStreamTerminal(t *testing.T, record capture.Exchange, fixture streamFixture) {
	t.Helper()
	if !record.Stream || record.State != capture.StateComplete {
		t.Fatalf("record state = %q, stream = %v", record.State, record.Stream)
	}
	if record.Usage == nil || record.Usage.InputTokens != 10 || record.Usage.OutputTokens != 2 {
		t.Fatalf("usage = %#v", record.Usage)
	}
	if record.FinishReason != fixture.finish {
		t.Fatalf("finish = %q, want %q", record.FinishReason, fixture.finish)
	}
}

func TestStreamEventCapBoundary(t *testing.T) {
	for _, fixture := range streamFixtures {
		t.Run(fixture.name+"/exact_cap", func(t *testing.T) {
			stream := strings.Repeat(fixture.filler, capture.MaxEvents-1) + fixture.terminal
			record := runStream(t, fixture.path, stream)
			if len(record.Events) != capture.MaxEvents {
				t.Fatalf("events = %d, want %d", len(record.Events), capture.MaxEvents)
			}
			if record.EventsOmitted != 0 || record.EventsTruncated {
				t.Fatalf("omitted = %d, truncated = %v at the exact cap", record.EventsOmitted, record.EventsTruncated)
			}
			assertStreamTerminal(t, record, fixture)
		})

		t.Run(fixture.name+"/over_cap", func(t *testing.T) {
			stream := strings.Repeat(fixture.filler, capture.MaxEvents) + fixture.terminal + fixture.trailer
			record := runStream(t, fixture.path, stream)
			wantOmitted := 1 + fixture.trailerEvents
			if len(record.Events) != capture.MaxEvents {
				t.Fatalf("events = %d, want %d", len(record.Events), capture.MaxEvents)
			}
			if record.EventsOmitted != wantOmitted || !record.EventsTruncated {
				t.Fatalf("omitted = %d, truncated = %v, want omitted %d", record.EventsOmitted, record.EventsTruncated, wantOmitted)
			}
			assertStreamTerminal(t, record, fixture)
		})
	}
}

func TestOversizedStreamEventIsOmittedAndTerminalUsageSurvives(t *testing.T) {
	first := "data: {\"choices\":[{\"delta\":{\"content\":\"A\"}}]}\n\n"
	overSized := "data: {\"choices\":[{\"delta\":{\"content\":\"" +
		strings.Repeat("x", capture.MaxEventBytes+4096) + "\"}}]}\n\n"
	terminal := streamFixtures[0].terminal
	stream := first + overSized + terminal

	release := make(chan struct{})
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		_, _ = io.WriteString(w, first)
		flusher.Flush()
		<-release
		for len(overSized) > 0 {
			n := 16 << 10
			if n > len(overSized) {
				n = len(overSized)
			}
			_, _ = io.WriteString(w, overSized[:n])
			flusher.Flush()
			overSized = overSized[n:]
			time.Sleep(time.Millisecond)
		}
		_, _ = io.WriteString(w, terminal)
		flusher.Flush()
	})
	store, server := setup(t, upstream, func(options *Options) {
		options.MaxBodyBytes = 64 << 10
	})

	request, err := http.NewRequest(
		http.MethodPost,
		server.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"m","stream":true}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	reader := bufio.NewReader(response.Body)
	firstLine, err := reader.ReadString('\n')
	if err != nil {
		close(release)
		t.Fatalf("read first event: %v", err)
	}
	if !strings.Contains(firstLine, `"A"`) {
		close(release)
		t.Fatalf("first line = %q", firstLine)
	}
	close(release)

	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if firstLine+string(rest) != stream {
		t.Fatalf("downstream bytes changed: got %d bytes, want %d", len(firstLine)+len(rest), len(stream))
	}

	record := waitForRecord(t, store, response.Header.Get("X-Cake-Proxy-Exchange"))
	if len(record.Events) != 2 {
		t.Fatalf("events = %d: %#v", len(record.Events), record.Events)
	}
	if record.EventsOmitted != 1 || !record.EventsTruncated {
		t.Fatalf("omitted = %d, truncated = %v", record.EventsOmitted, record.EventsTruncated)
	}
	if !record.BodyTruncated {
		t.Fatal("raw body capture was not marked truncated")
	}
	if record.OutputText != "A" {
		t.Fatalf("output = %q", record.OutputText)
	}
	if record.Usage == nil || record.Usage.InputTokens != 10 {
		t.Fatalf("usage = %#v", record.Usage)
	}
	if record.FinishReason != "stop" {
		t.Fatalf("finish = %q", record.FinishReason)
	}
}
