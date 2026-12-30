package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/travisennis/cake-proxy/internal/capture"
	"github.com/travisennis/cake-proxy/internal/compare"
	"github.com/travisennis/cake-proxy/internal/sse"
	"github.com/travisennis/cake-proxy/internal/web"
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

func inspectorDetail(t *testing.T, store *capture.Store, id string) string {
	t.Helper()
	handler, err := web.New(store, web.Info{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	response, err := (&http.Client{Timeout: 5 * time.Second}).Get(server.URL + "/api/exchanges/" + url.PathEscape(id))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("inspector detail status = %d, body = %s", response.StatusCode, body)
	}
	return string(body)
}

func countPtr(value int64) *int64 { return &value }

func countValue(value *int64) int64 {
	if value == nil {
		return -1
	}
	return *value
}

func inspectorExchange(t *testing.T, store *capture.Store, id string) capture.Exchange {
	t.Helper()
	var record capture.Exchange
	if err := json.Unmarshal([]byte(inspectorDetail(t, store, id)), &record); err != nil {
		t.Fatal(err)
	}
	return record
}

func inspectorComparison(t *testing.T, store *capture.Store, id, baseline string) compare.Result {
	t.Helper()
	handler, err := web.New(store, web.Info{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	target := server.URL + "/api/exchanges/" + url.PathEscape(id) + "/comparison"
	if baseline != "" {
		target += "?baseline=" + url.QueryEscape(baseline)
	}
	response, err := (&http.Client{Timeout: 5 * time.Second}).Get(target)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("comparison status = %d, body = %s", response.StatusCode, body)
	}
	var result compare.Result
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	return result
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
			"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13,
			         "prompt_tokens_details":{"cached_tokens":3}}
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
	if record.Usage == nil || countValue(record.Usage.TotalTokens) != 13 ||
		countValue(record.Usage.CachedInputTokens) != 3 {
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
	if record.TerminalExpected != "" || record.TerminalEvent != "" {
		t.Fatalf("non-stream terminal = %q / %q", record.TerminalExpected, record.TerminalEvent)
	}
}

func TestNonStreamCacheUsagePresence(t *testing.T) {
	tests := []struct {
		name  string
		usage string
		want  *int64
	}{
		{
			name:  "positive",
			usage: `{"prompt_tokens":100,"completion_tokens":5,"total_tokens":105,"prompt_tokens_details":{"cached_tokens":40}}`,
			want:  countPtr(40),
		},
		{
			name:  "explicit_zero",
			usage: `{"prompt_tokens":100,"completion_tokens":5,"total_tokens":105,"prompt_tokens_details":{"cached_tokens":0}}`,
			want:  countPtr(0),
		},
		{
			name:  "unreported",
			usage: `{"prompt_tokens":100,"completion_tokens":5,"total_tokens":105}`,
		},
		{
			name:  "deepseek_hit_and_miss",
			usage: `{"completion_tokens":5,"prompt_cache_hit_tokens":30,"prompt_cache_miss_tokens":70}`,
			want:  countPtr(30),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"model":"m","choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":%s}`, tc.usage)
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
			_, _ = io.ReadAll(response.Body)
			response.Body.Close()

			record := waitForRecord(t, store, response.Header.Get("X-Cake-Proxy-Exchange"))
			if record.Usage == nil || countValue(record.Usage.InputTokens) != 100 {
				t.Fatalf("usage = %#v", record.Usage)
			}
			detail := inspectorDetail(t, store, record.ID)
			if tc.want == nil {
				if record.Usage.CachedInputTokens != nil || strings.Contains(detail, `"cached_input_tokens"`) {
					t.Fatalf("cache = %#v, detail = %s", record.Usage.CachedInputTokens, detail)
				}
				return
			}
			if countValue(record.Usage.CachedInputTokens) != *tc.want {
				t.Fatalf("cache = %#v, want %d", record.Usage.CachedInputTokens, *tc.want)
			}
			needle := `"cached_input_tokens":` + fmt.Sprint(*tc.want)
			if !strings.Contains(detail, needle) {
				t.Fatalf("detail does not contain %s: %s", needle, detail)
			}
		})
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
	if record.Usage == nil || countValue(record.Usage.InputTokens) != 7 || countValue(record.Usage.OutputTokens) != 2 {
		t.Fatalf("usage = %#v", record.Usage)
	}
	if record.TerminalExpected != "response.completed" || record.TerminalEvent != "response.completed" {
		t.Fatalf("terminal = %q / %q", record.TerminalExpected, record.TerminalEvent)
	}
	if record.HeadersMS > record.TTFBMS || record.TTFBMS > record.FirstOutputMS || record.FirstOutputMS > record.DurationMS {
		t.Fatalf("timing order headers=%d ttfb=%d first_output=%d duration=%d", record.HeadersMS, record.TTFBMS, record.FirstOutputMS, record.DurationMS)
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
	if record.Stream || record.TerminalExpected != "" || record.TerminalEvent != "" {
		t.Fatalf("JSON error treated as stream: %#v", record)
	}
}

func TestRequestOverCaptureLimitForwardedIntact(t *testing.T) {
	body := `{"model":"m","input":"` + strings.Repeat("x", 128) + `"}`
	var received []byte
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	store, server := setup(t, upstream, func(options *Options) {
		options.MaxRequestBytes = 1 << 20
		options.MaxCaptureBytes = 64
	})

	response, err := (&http.Client{Timeout: 5 * time.Second}).Post(
		server.URL+"/v1/chat/completions",
		"application/json",
		strings.NewReader(body),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", response.StatusCode)
	}
	if string(received) != body {
		t.Fatalf("upstream body = %q, want %q", received, body)
	}

	record := waitForRecord(t, store, response.Header.Get("X-Cake-Proxy-Exchange"))
	if !record.RequestBodyTruncated {
		t.Fatal("request body truncation was not recorded")
	}
	if record.RequestBody.Text != body[:64] {
		t.Fatalf("captured request prefix = %q", record.RequestBody.Text)
	}
	if record.BodyTruncated {
		t.Fatal("response body was marked truncated below its capture limit")
	}
	detail := inspectorDetail(t, store, record.ID)
	if !strings.Contains(detail, `"request_body_truncated":true`) {
		t.Fatalf("inspector detail missing request truncation: %s", detail)
	}
}

func TestRequestOverAdmissionLimitRecordedAndRejected(t *testing.T) {
	var called atomic.Bool
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called.Store(true)
	})
	store, server := setup(t, upstream, func(options *Options) {
		options.MaxRequestBytes = 64
		options.MaxCaptureBytes = 1 << 20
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
	id := response.Header.Get("X-Cake-Proxy-Exchange")
	if id == "" {
		t.Fatal("rejection did not return an exchange id")
	}
	record, ok := store.Get(id)
	if !ok || record.State != capture.StateError || record.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("rejected record = %#v, %v", record, ok)
	}
	if !strings.Contains(record.Error, "exceeds 64 bytes") {
		t.Fatalf("rejection error = %q", record.Error)
	}
	if !record.RequestBody.IsZero() || record.RequestBodyTruncated {
		t.Fatalf("rejected body = %#v, truncated = %v", record.RequestBody, record.RequestBodyTruncated)
	}
	if store.Count() != 1 {
		t.Fatalf("store count = %d, want 1", store.Count())
	}
	detail := inspectorDetail(t, store, id)
	if !strings.Contains(detail, `"status":413`) || !strings.Contains(detail, `"state":"error"`) {
		t.Fatalf("inspector detail missing local rejection: %s", detail)
	}
}

func TestStreamCaptureBoundsRetainedBytesAndKeepsSummary(t *testing.T) {
	store, err := capture.New("", 10, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	id := store.Begin(capture.Meta{})
	stream := newStreamCapture("chat_completions", store, id, time.Now(), time.Now, true)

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
	if analysis.FinishReason != "stop" || analysis.Usage == nil || countValue(analysis.Usage.InputTokens) != 5 {
		t.Fatalf("analysis = %#v", analysis)
	}
}

func TestStreamCaptureTimingAndTerminal(t *testing.T) {
	store, err := capture.New("", 10, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	id := store.Begin(capture.Meta{})
	start := time.Unix(1_700_000_000, 0)
	clock := start
	stream := newStreamCapture("chat_completions", store, id, start, func() time.Time { return clock }, true)

	clock = start.Add(10 * time.Millisecond)
	stream.observe(sse.Event{Data: `{"choices":[{"delta":{"tool_calls":[{"id":"call_1"}]}}]}`})
	if !stream.hasOutput || stream.firstOutput != 10*time.Millisecond {
		t.Fatalf("tool delta first output = %v, seen = %v", stream.firstOutput, stream.hasOutput)
	}

	clock = start.Add(40 * time.Millisecond)
	stream.observe(sse.Event{Data: `{"choices":[{"delta":{"content":"hi"}}]}`})
	if stream.firstOutput != 10*time.Millisecond {
		t.Fatalf("later text moved first output to %v", stream.firstOutput)
	}

	clock = start.Add(90 * time.Millisecond)
	stream.observe(sse.Event{Data: "[DONE]"})

	stats := stream.stats()
	if stats.longestGap != 50*time.Millisecond {
		t.Fatalf("longest gap = %v, want 50ms", stats.longestGap)
	}
	if stats.terminalExpected != "[DONE]" || stats.terminalEvent != "[DONE]" {
		t.Fatalf("terminal = %q / %q", stats.terminalExpected, stats.terminalEvent)
	}
}

func TestSSESniffDecision(t *testing.T) {
	cases := []struct {
		name   string
		prefix string
		want   sseSniff
	}{
		{"empty", "", sseSniffUnknown},
		{"heartbeat", ": keep-alive", sseSniffStream},
		{"split d", "d", sseSniffUnknown},
		{"split da", "da", sseSniffUnknown},
		{"split data", "data", sseSniffUnknown},
		{"data field", "data:", sseSniffStream},
		{"data newline", "data\n", sseSniffStream},
		{"event field", "event: message", sseSniffStream},
		{"id field", "id: 1", sseSniffStream},
		{"retry field", "retry: 10", sseSniffStream},
		{"json", `{"error":"slow down"}`, sseSniffBody},
		{"leading whitespace json", " \r\n{\"ok\":true}", sseSniffBody},
		{"partial bom", "\xef\xbb", sseSniffUnknown},
		{"bom data", "\xef\xbb\xbfdata: x", sseSniffStream},
		{"plain text", "hello", sseSniffBody},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sseSniffDecision([]byte(tc.prefix)); got != tc.want {
				t.Fatalf("sseSniffDecision(%q) = %v, want %v", tc.prefix, got, tc.want)
			}
		})
	}
}

func TestLooksLikeSSE(t *testing.T) {
	cases := []struct {
		body string
		want bool
	}{
		{": keep-alive\n\ndata: hi\n\n", true},
		{"data: hi\n\n", true},
		{"event: message\ndata: hi\n\n", true},
		{"id: 1\n\n", true},
		{"data", false},
		{`{"error":"slow down"}`, false},
		{"hello", false},
	}
	for _, tc := range cases {
		if got := looksLikeSSE([]byte(tc.body)); got != tc.want {
			t.Errorf("looksLikeSSE(%q) = %v, want %v", tc.body, got, tc.want)
		}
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
	if record.TerminalExpected != "[DONE]" || record.TerminalEvent != "[DONE]" {
		t.Fatalf("terminal = %q / %q", record.TerminalExpected, record.TerminalEvent)
	}
}

func TestMislabeledSSERecognizedBeforeEOF(t *testing.T) {
	sendText := make(chan struct{})
	release := make(chan struct{})
	var sendOnce, releaseOnce sync.Once
	send := func() { sendOnce.Do(func() { close(sendText) }) }
	finish := func() { releaseOnce.Do(func() { close(release) }) }
	defer func() {
		send()
		finish()
	}()

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)

		// Split the first SSE field across reads. The proxy must pass these
		// bytes through while it is still deciding whether this is a stream.
		_, _ = io.WriteString(w, "da")
		flusher.Flush()
		<-sendText

		_, _ = io.WriteString(w, "ta: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\"}]}}]}\n\n")
		flusher.Flush()
		<-release

		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"model\":\"m\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		flusher.Flush()
	})
	store, server := setup(t, upstream, func(options *Options) {
		options.MaxBodyBytes = 1 << 20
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
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	reader := bufio.NewReader(response.Body)
	prefix := make([]byte, 2)
	if _, err := io.ReadFull(reader, prefix); err != nil {
		t.Fatalf("read undecided prefix: %v", err)
	}
	if string(prefix) != "da" {
		t.Fatalf("undecided prefix = %q, want %q", prefix, "da")
	}

	send()
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read first event: %v", err)
	}
	line = string(prefix) + line
	if !strings.HasPrefix(line, "data:") || !strings.Contains(line, "tool_calls") {
		t.Fatalf("first event line = %q", line)
	}
	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatalf("read first event terminator: %v", err)
	}

	id := response.Header.Get("X-Cake-Proxy-Exchange")
	live := inspectorExchange(t, store, id)
	if live.State != capture.StateInFlight {
		t.Fatalf("state while upstream is paused = %q", live.State)
	}
	if live.Status != http.StatusOK || !live.Stream {
		t.Fatalf("live status/stream = %d / %v", live.Status, live.Stream)
	}
	if len(live.Events) != 1 || !strings.Contains(fmt.Sprint(live.Events[0].Data), "tool_calls") {
		t.Fatalf("live events = %#v", live.Events)
	}

	time.Sleep(25 * time.Millisecond)
	finish()
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rest), `"hi"`) || !strings.Contains(string(rest), "[DONE]") {
		t.Fatalf("remaining body = %q", rest)
	}

	record := waitForRecord(t, store, id)
	if record.State != capture.StateComplete || !record.Stream {
		t.Fatalf("record state/stream = %q / %v", record.State, record.Stream)
	}
	if len(record.Events) != 4 {
		t.Fatalf("events = %d: %#v", len(record.Events), record.Events)
	}
	if record.OutputText != "hi" || record.FinishReason != "stop" {
		t.Fatalf("output = %q, finish = %q", record.OutputText, record.FinishReason)
	}
	if record.Usage == nil || countValue(record.Usage.InputTokens) != 5 {
		t.Fatalf("usage = %#v", record.Usage)
	}
	if record.TerminalExpected != "[DONE]" || record.TerminalEvent != "[DONE]" {
		t.Fatalf("terminal = %q / %q", record.TerminalExpected, record.TerminalEvent)
	}
	if record.HeadersMS > record.TTFBMS || record.TTFBMS > record.FirstOutputMS || record.FirstOutputMS > record.DurationMS {
		t.Fatalf("timing order headers=%d ttfb=%d first_output=%d duration=%d", record.HeadersMS, record.TTFBMS, record.FirstOutputMS, record.DurationMS)
	}
	if record.LongestGapMS < 20 {
		t.Fatalf("longest gap = %dms, want the paused interval", record.LongestGapMS)
	}
}

func TestMislabeledSSEWithHeartbeat(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	finish := func() { releaseOnce.Do(func() { close(release) }) }
	defer finish()

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		_, _ = io.WriteString(w, ": keep-alive\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		flusher.Flush()
		<-release
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		flusher.Flush()
	})
	store, server := setup(t, upstream, func(options *Options) {
		options.MaxBodyBytes = 1 << 20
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
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()

	reader := bufio.NewReader(response.Body)
	var line string
	for {
		line, err = reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read first event: %v", err)
		}
		if strings.HasPrefix(line, "data:") {
			break
		}
	}
	if !strings.Contains(line, `"hi"`) {
		t.Fatalf("first event line = %q", line)
	}
	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatalf("read first event terminator: %v", err)
	}

	id := response.Header.Get("X-Cake-Proxy-Exchange")
	live := inspectorExchange(t, store, id)
	if live.State != capture.StateInFlight || !live.Stream || len(live.Events) != 1 {
		t.Fatalf("live record = %#v", live)
	}

	finish()
	if _, err := io.ReadAll(reader); err != nil {
		t.Fatal(err)
	}
	record := waitForRecord(t, store, id)
	if record.State != capture.StateComplete || record.OutputText != "hi" {
		t.Fatalf("record state/output = %q / %q", record.State, record.OutputText)
	}
	if record.TerminalEvent != "[DONE]" {
		t.Fatalf("terminal = %q", record.TerminalEvent)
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
	if record.Usage == nil || countValue(record.Usage.InputTokens) != 10 || record.FinishReason != "stop" {
		t.Fatalf("usage = %#v, finish = %q", record.Usage, record.FinishReason)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestIsEventStream(t *testing.T) {
	cases := []struct {
		value string
		want  bool
	}{
		{"text/event-stream", true},
		{"TEXT/EVENT-STREAM; charset=utf-8", true},
		{"text/event-stream;", true},
		{"text/event-stream ; bad", true},
		{"text/event-stream; bad", true},
		{"text/event-streamish", false},
		{"text/event-streamish; bad", false},
		{"application/json", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isEventStream(tc.value); got != tc.want {
			t.Errorf("isEventStream(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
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
	const (
		queryMarker    = "QUERY_MARKER"
		clientMarker   = "CLIENT_HEADER_MARKER"
		responseMarker = "RESPONSE_HEADER_MARKER"
	)
	type seenHeaders struct {
		query string
		key   string
		auth  string
	}
	seen := make(chan seenHeaders, 1)
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- seenHeaders{
			query: r.URL.RawQuery,
			key:   r.Header.Get("X-Api-Key"),
			auth:  r.Header.Get("Authorization"),
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Api-Key", responseMarker)
		fmt.Fprint(w, `{}`)
	})
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	store, server := setup(t, upstream, func(options *Options) {
		options.UpstreamKey = "k"
		options.UpstreamKeyHeader = "X-Api-Key"
		options.Logger = logger
	})

	request, _ := http.NewRequest(
		http.MethodPost,
		server.URL+"/v1/responses?foo=bar;api_key="+queryMarker,
		strings.NewReader(`{"model":"m"}`),
	)
	request.Header.Set("Authorization", "Bearer placeholder")
	request.Header.Set("X-Api-Key", clientMarker)
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.StatusCode, body)
	}
	if response.Header.Get("X-Api-Key") != responseMarker {
		t.Fatalf("relayed response header = %q; the relay must stay transparent", response.Header.Get("X-Api-Key"))
	}

	got := <-seen
	if got.query != "foo=bar;api_key="+queryMarker {
		t.Fatalf("upstream query = %q; the original query must be forwarded", got.query)
	}
	if got.key != "k" {
		t.Fatalf("upstream x-api-key = %q", got.key)
	}
	if got.auth != "" {
		t.Fatalf("client authorization leaked upstream: %q", got.auth)
	}

	record := waitForRecord(t, store, response.Header.Get("X-Cake-Proxy-Exchange"))
	if record.Query != "" {
		t.Fatalf("stored malformed query = %q; want it omitted", record.Query)
	}
	if strings.Contains(record.UpstreamURL, queryMarker) {
		t.Fatalf("upstream URL leaked the query marker: %q", record.UpstreamURL)
	}
	if got := record.RequestHeaders["X-Api-Key"]; len(got) != 1 || got[0] != "<redacted>" {
		t.Fatalf("stored configured request header = %v", got)
	}
	if got := record.ResponseHeaders["X-Api-Key"]; len(got) != 1 || got[0] != "<redacted>" {
		t.Fatalf("stored configured response header = %v", got)
	}
	if got := record.RequestHeaders["Authorization"]; len(got) != 1 || got[0] != "<redacted>" {
		t.Fatalf("stored authorization = %v", got)
	}

	detail := inspectorDetail(t, store, record.ID)
	for name, text := range map[string]string{
		"inspector detail": detail,
		"logs":             logs.String(),
	} {
		for _, marker := range []string{queryMarker, clientMarker, responseMarker} {
			if strings.Contains(text, marker) {
				t.Fatalf("%s leaked %q: %s", name, marker, text)
			}
		}
	}
}

func TestUpstreamFailureRedactsTargetQuery(t *testing.T) {
	const marker = "TRANSPORT_MARKER"
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	store, err := capture.New("", 10, logger)
	if err != nil {
		t.Fatal(err)
	}
	relay, err := New(Options{
		Upstream:     &url.URL{Scheme: "http", Host: "upstream.test"},
		Store:        store,
		MaxBodyBytes: 1 << 20,
		Logger:       logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	relay.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("dial %s failed", r.URL.String())
	})
	server := httptest.NewServer(relay)
	defer server.Close()

	response, err := (&http.Client{Timeout: 5 * time.Second}).Post(
		server.URL+"/v1/chat/completions?api_key="+marker+"&foo=bar",
		"application/json",
		strings.NewReader(`{"model":"m"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, body = %s", response.StatusCode, body)
	}
	if strings.Contains(string(body), marker) {
		t.Fatalf("client error text leaked the marker: %s", body)
	}

	record := waitForRecord(t, store, response.Header.Get("X-Cake-Proxy-Exchange"))
	if record.State != capture.StateError {
		t.Fatalf("state = %q", record.State)
	}
	for name, text := range map[string]string{
		"query":        record.Query,
		"upstream URL": record.UpstreamURL,
		"error":        record.Error,
		"inspector":    inspectorDetail(t, store, record.ID),
		"logs":         logs.String(),
	} {
		if strings.Contains(text, marker) {
			t.Fatalf("%s leaked %q: %s", name, marker, text)
		}
	}
	if record.Query != "api_key=redacted&foo=bar" {
		t.Fatalf("query = %q", record.Query)
	}
	if !strings.Contains(record.Error, "api_key=redacted") {
		t.Fatalf("error lost the sanitized cause: %q", record.Error)
	}
	if !strings.Contains(logs.String(), "api_key=redacted") {
		t.Fatalf("log lost the sanitized cause: %s", logs.String())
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

func TestCancelBeforeUpstreamResponseIsCanceled(t *testing.T) {
	relay, store := testRelay(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, r.Context().Err()
	}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	writer := httptest.NewRecorder()
	id := serveProxy(t, relay, "/v1/chat/completions", writer, ctx)

	record := waitForRecord(t, store, id)
	if record.State != capture.StateCanceled || record.Status != 499 {
		t.Fatalf("state/status = %q / %d, want canceled / 499", record.State, record.Status)
	}
	if record.Error != "client canceled the request" {
		t.Fatalf("error = %q", record.Error)
	}
}

type errorReader struct{ err error }

func (r errorReader) Read([]byte) (int, error) { return 0, r.err }

func TestRequestBodyReadCancelIsCanceled(t *testing.T) {
	relay, store := testRelay(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return upstreamResponse(r, "application/json", io.NopCloser(strings.NewReader(`{}`))), nil
	}))
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", errorReader{err: context.Canceled})
	writer := httptest.NewRecorder()
	relay.ServeHTTP(writer, request)

	id := writer.Header().Get("X-Cake-Proxy-Exchange")
	record := waitForRecord(t, store, id)
	if record.State != capture.StateCanceled || record.Status != 499 {
		t.Fatalf("state/status = %q / %d, want canceled / 499", record.State, record.Status)
	}
	if record.Error != "client canceled the request" {
		t.Fatalf("error = %q", record.Error)
	}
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
	if record.Status != http.StatusOK || !record.Stream {
		t.Fatalf("canceled status/stream = %d / %v", record.Status, record.Stream)
	}
	if record.TerminalExpected != "[DONE]" || record.TerminalEvent != "" {
		t.Fatalf("canceled terminal = %q / %q", record.TerminalExpected, record.TerminalEvent)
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
		"foo=bar;api_key=secret":         "",
		"api_key=%zz":                    "",
	}
	for input, want := range cases {
		if got := redactQuery(input); got != want {
			t.Errorf("redactQuery(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestSanitizeErrorRedactsURLText(t *testing.T) {
	target, err := url.Parse("http://upstream.test/v1/chat/completions?api_key=SECRET&foo=bar")
	if err != nil {
		t.Fatal(err)
	}
	cases := []error{
		&url.Error{Op: "Post", URL: target.String(), Err: errors.New("dial failed")},
		fmt.Errorf("request to %s failed", target.String()),
	}
	for _, input := range cases {
		got := sanitizeError(input, target)
		if strings.Contains(got, "SECRET") {
			t.Errorf("sanitizeError(%v) leaked the marker: %s", input, got)
		}
		if !strings.Contains(got, "api_key=redacted") {
			t.Errorf("sanitizeError(%v) lost the sanitized query: %s", input, got)
		}
	}

	malformed, err := url.Parse("http://upstream.test/v1/chat/completions?foo=bar;api_key=MALFORMED")
	if err != nil {
		t.Fatal(err)
	}
	got := sanitizeError(&url.Error{Op: "Post", URL: malformed.String(), Err: errors.New("dial failed")}, malformed)
	if strings.Contains(got, "MALFORMED") {
		t.Fatalf("sanitizeError leaked an unparseable query: %s", got)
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
	cacheReported bool
	cached        int64
}

var streamFixtures = []streamFixture{
	{
		name:          "chat_completions",
		path:          "/v1/chat/completions",
		filler:        "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n",
		terminal:      "data: {\"model\":\"m\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12,\"prompt_tokens_details\":{\"cached_tokens\":0}}}\n\n",
		trailer:       "data: [DONE]\n\n",
		trailerEvents: 1,
		finish:        "stop",
		cacheReported: true,
		cached:        0,
	},
	{
		name:          "responses",
		path:          "/v1/responses",
		filler:        "event: response.output_text.delta\ndata: {\"delta\":\"x\"}\n\n",
		terminal:      "event: response.completed\ndata: {\"response\":{\"model\":\"m\",\"status\":\"completed\",\"usage\":{\"input_tokens\":10,\"output_tokens\":2,\"total_tokens\":12,\"input_tokens_details\":{\"cached_tokens\":5}}}}\n\n",
		finish:        "completed",
		cacheReported: true,
		cached:        5,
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
	if record.Usage == nil || countValue(record.Usage.InputTokens) != 10 || countValue(record.Usage.OutputTokens) != 2 {
		t.Fatalf("usage = %#v", record.Usage)
	}
	if !fixture.cacheReported {
		if record.Usage.CachedInputTokens != nil {
			t.Fatalf("cache = %#v, want unreported", record.Usage.CachedInputTokens)
		}
	} else if countValue(record.Usage.CachedInputTokens) != fixture.cached {
		t.Fatalf("cache = %#v, want %d", record.Usage.CachedInputTokens, fixture.cached)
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

func TestRelatedTurnsExposeCacheDropBeyondEventCap(t *testing.T) {
	const session = "core-session"
	firstBody := `{"model":"m","stream":true,"messages":[{"role":"system","content":"old instruction"},{"role":"user","content":"hi"}]}`
	secondBody := `{"model":"m","stream":true,"messages":[{"role":"system","content":"new instruction"},{"role":"user","content":"hi"}]}`
	firstStream := "data: {\"choices\":[{\"delta\":{\"content\":\"old\"}}]}\n\n" +
		"data: {\"model\":\"m\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":2,\"total_tokens\":102,\"prompt_tokens_details\":{\"cached_tokens\":40}}}\n\n" +
		"data: [DONE]\n\n"
	filler := "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"
	terminal := "data: {\"model\":\"m\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":2,\"total_tokens\":102,\"prompt_tokens_details\":{\"cached_tokens\":0}}}\n\n"
	secondStream := strings.Repeat(filler, capture.MaxEvents) + terminal + "data: [DONE]\n\n"

	var mu sync.Mutex
	calls := 0
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		stream := firstStream
		if n == 2 {
			stream = secondStream
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if len(stream) > 1 {
			half := len(stream) / 2
			_, _ = io.WriteString(w, stream[:half])
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			_, _ = io.WriteString(w, stream[half:])
		}
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	})
	store, server := setup(t, upstream, nil)
	client := &http.Client{Timeout: 30 * time.Second}

	send := func(body, want string) (capture.Exchange, string) {
		t.Helper()
		request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Opencode-Session", session)
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		got, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("downstream bytes changed: got %d bytes, want %d", len(got), len(want))
		}
		id := response.Header.Get("X-Cake-Proxy-Exchange")
		return waitForRecord(t, store, id), id
	}

	first, firstID := send(firstBody, firstStream)
	if countValue(first.Usage.CachedInputTokens) != 40 {
		t.Fatalf("first cache = %#v", first.Usage.CachedInputTokens)
	}
	second, secondID := send(secondBody, secondStream)
	if countValue(second.Usage.CachedInputTokens) != 0 || second.Usage.InputTokens == nil {
		t.Fatalf("second usage = %#v", second.Usage)
	}
	if len(second.Events) != capture.MaxEvents || second.EventsOmitted != 2 || !second.EventsTruncated {
		t.Fatalf("second events = %d, omitted = %d, truncated = %v", len(second.Events), second.EventsOmitted, second.EventsTruncated)
	}
	if second.TerminalEvent != "[DONE]" || second.FinishReason != "stop" {
		t.Fatalf("second terminal = %q, finish = %q", second.TerminalEvent, second.FinishReason)
	}

	detail := inspectorExchange(t, store, secondID)
	if detail.EventsOmitted != 2 || detail.TerminalEvent != "[DONE]" || countValue(detail.Usage.CachedInputTokens) != 0 {
		t.Fatalf("detail = %#v", detail)
	}
	result := inspectorComparison(t, store, secondID, "")
	if result.Selection != compare.SelectionSession || result.BaselineID != firstID {
		t.Fatalf("selection = %q, baseline = %q", result.Selection, result.BaselineID)
	}
	if !result.Cache.Drop || result.Cache.DropTokens != 40 || !result.Cache.CauseUnknown {
		t.Fatalf("cache = %#v", result.Cache)
	}
	if result.Prompt.Identical || !strings.Contains(result.Cache.Explanation, "possible explanation") {
		t.Fatalf("prompt/cache = %#v / %#v", result.Prompt, result.Cache)
	}
	var instructionChanged bool
	var instructionFirst, instructionCurrent string
	for _, section := range result.Prompt.Sections {
		if section.Name == "instructions" {
			instructionChanged = section.Changed
			instructionFirst = section.FirstDifference
			instructionCurrent = section.CurrentPreview
		}
	}
	if !instructionChanged || instructionFirst != "instructions[0]" || !strings.Contains(instructionCurrent, "new instruction") {
		t.Fatalf("instructions changed=%v first=%q current=%q", instructionChanged, instructionFirst, instructionCurrent)
	}
}

func TestStreamTerminalSignal(t *testing.T) {
	t.Run("chat missing DONE", func(t *testing.T) {
		fixture := streamFixtures[0]
		record := runStream(t, fixture.path, fixture.filler+fixture.terminal)
		if record.State != capture.StateComplete || record.FinishReason != "stop" {
			t.Fatalf("state/finish = %q / %q", record.State, record.FinishReason)
		}
		if record.TerminalExpected != "[DONE]" || record.TerminalEvent != "" {
			t.Fatalf("terminal = %q / %q", record.TerminalExpected, record.TerminalEvent)
		}
	})

	t.Run("chat DONE", func(t *testing.T) {
		fixture := streamFixtures[0]
		record := runStream(t, fixture.path, fixture.filler+fixture.terminal+fixture.trailer)
		if record.TerminalExpected != "[DONE]" || record.TerminalEvent != "[DONE]" {
			t.Fatalf("terminal = %q / %q", record.TerminalExpected, record.TerminalEvent)
		}
	})

	t.Run("responses completed", func(t *testing.T) {
		fixture := streamFixtures[1]
		record := runStream(t, fixture.path, fixture.filler+fixture.terminal)
		if record.TerminalExpected != "response.completed" || record.TerminalEvent != "response.completed" {
			t.Fatalf("terminal = %q / %q", record.TerminalExpected, record.TerminalEvent)
		}
	})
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
	if record.Usage == nil || countValue(record.Usage.InputTokens) != 10 {
		t.Fatalf("usage = %#v", record.Usage)
	}
	if record.FinishReason != "stop" {
		t.Fatalf("finish = %q", record.FinishReason)
	}
	if record.TerminalExpected != "[DONE]" || record.TerminalEvent != "" {
		t.Fatalf("terminal = %q / %q", record.TerminalExpected, record.TerminalEvent)
	}
}
