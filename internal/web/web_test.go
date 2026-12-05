package web

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/travisennis/cake-proxy/internal/capture"
)

func testServer(t *testing.T) (*capture.Store, *httptest.Server) {
	t.Helper()
	store, err := capture.New("", 10, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	handler, err := New(store, Info{
		Upstream: "https://example.test/v1",
		Listen:   "127.0.0.1:8787",
		Keep:     10,
	}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return store, server
}

func get(t *testing.T, url string) (*http.Response, string) {
	t.Helper()
	response, err := (&http.Client{Timeout: 5 * time.Second}).Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response, string(body)
}

func TestIndexAndAssets(t *testing.T) {
	_, server := testServer(t)

	response, body := get(t, server.URL+"/")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", response.StatusCode)
	}
	if !strings.Contains(body, "cake-proxy") || !strings.Contains(body, "/assets/app.js") {
		t.Fatalf("index body = %s", body)
	}

	response, body = get(t, server.URL+"/assets/app.js")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("asset status = %d", response.StatusCode)
	}
	if !strings.Contains(body, "function poll") {
		t.Fatalf("asset body does not look like the app: %s", body[:min(len(body), 200)])
	}
	if !strings.Contains(body, "events_omitted") {
		t.Fatal("inspector does not render omitted stream events")
	}
	if !strings.Contains(body, "terminal_expected") || !strings.Contains(body, "first_output_ms") {
		t.Fatal("inspector does not render stream timing and terminal state")
	}
	if !strings.Contains(body, "cached_input_tokens") || !strings.Contains(body, "unreported") {
		t.Fatal("inspector does not render cache presence")
	}
	if !strings.Contains(body, "/comparison") || !strings.Contains(body, "Visible request changes") {
		t.Fatal("inspector does not render related-turn comparisons")
	}
	if !strings.Contains(body, "cache drop") || !strings.Contains(body, "compareUsageCard") {
		t.Fatal("inspector does not render cache-drop comparison evidence")
	}
	if !strings.Contains(body, "Open baseline") || !strings.Contains(body, "Cause unknown") {
		t.Fatal("inspector does not link the baseline and label an unknown cause")
	}
}

func TestConfig(t *testing.T) {
	_, server := testServer(t)
	response, body := get(t, server.URL+"/api/config")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", response.StatusCode)
	}
	var config map[string]any
	if err := json.Unmarshal([]byte(body), &config); err != nil {
		t.Fatal(err)
	}
	if config["upstream"] != "https://example.test/v1" || config["listen"] != "127.0.0.1:8787" {
		t.Fatalf("config = %#v", config)
	}
}

func TestExchangeListAndDetail(t *testing.T) {
	store, server := testServer(t)
	id := store.Begin(capture.Meta{
		Method: "POST",
		Path:   "/v1/chat/completions",
		API:    "chat_completions",
		Model:  "m",
	})
	store.AppendEvent(id, capture.Event{Data: map[string]any{"delta": "hi"}})
	store.OmitEvents(id, 2)
	store.Finish(id, capture.Finish{
		State:            capture.StateComplete,
		Status:           http.StatusOK,
		OutputText:       "hi",
		Usage:            &capture.Usage{InputTokens: countPtr(1), OutputTokens: countPtr(1), TotalTokens: countPtr(2)},
		Headers:          12 * time.Millisecond,
		TTFB:             20 * time.Millisecond,
		FirstOutput:      30 * time.Millisecond,
		LongestGap:       8 * time.Millisecond,
		TerminalExpected: "response.completed",
		TerminalEvent:    "response.completed",
	})

	response, body := get(t, server.URL+"/api/exchanges")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", response.StatusCode)
	}
	var list struct {
		Exchanges []capture.Summary `json:"exchanges"`
		Count     int               `json:"count"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatal(err)
	}
	if list.Count != 1 || list.Exchanges[0].ID != id || countValue(list.Exchanges[0].Usage.TotalTokens) != 2 {
		t.Fatalf("list = %#v", list)
	}
	if list.Exchanges[0].EventsOmitted != 2 || !list.Exchanges[0].EventsTruncated {
		t.Fatalf("list omissions = %#v", list.Exchanges[0])
	}
	if list.Exchanges[0].FirstOutputMS != 30 || list.Exchanges[0].TerminalEvent != "response.completed" {
		t.Fatalf("list timing/terminal = %#v", list.Exchanges[0])
	}

	response, body = get(t, server.URL+"/api/exchanges/"+id)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("detail status = %d", response.StatusCode)
	}
	var exchange capture.Exchange
	if err := json.Unmarshal([]byte(body), &exchange); err != nil {
		t.Fatal(err)
	}
	if exchange.ID != id || exchange.OutputText != "hi" || len(exchange.Events) != 1 {
		t.Fatalf("exchange = %#v", exchange)
	}
	if exchange.EventsOmitted != 2 || !exchange.EventsTruncated {
		t.Fatalf("exchange omissions = %#v", exchange)
	}
	if exchange.HeadersMS != 12 || exchange.LongestGapMS != 8 || exchange.TerminalExpected != "response.completed" {
		t.Fatalf("exchange timing/terminal = %#v", exchange)
	}
}

func TestUsagePresenceInAPI(t *testing.T) {
	store, server := testServer(t)
	add := func(name string, cached *int64) string {
		id := store.Begin(capture.Meta{Method: "POST", Path: "/v1/chat/completions", API: "chat_completions", Model: name})
		store.Finish(id, capture.Finish{
			State:  capture.StateComplete,
			Status: http.StatusOK,
			Usage:  &capture.Usage{InputTokens: countPtr(100), CachedInputTokens: cached},
		})
		return id
	}
	positiveID := add("positive", countPtr(40))
	zeroID := add("zero", countPtr(0))
	missingID := add("missing", nil)

	_, body := get(t, server.URL+"/api/exchanges")
	var list struct {
		Exchanges []struct {
			ID    string         `json:"id"`
			Usage map[string]any `json:"usage"`
		} `json:"exchanges"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatal(err)
	}
	usages := make(map[string]map[string]any, len(list.Exchanges))
	for _, item := range list.Exchanges {
		usages[item.ID] = item.Usage
	}
	if usages[positiveID]["cached_input_tokens"] != float64(40) {
		t.Fatalf("positive list usage = %#v", usages[positiveID])
	}
	if value, ok := usages[zeroID]["cached_input_tokens"]; !ok || value != float64(0) {
		t.Fatalf("zero list usage = %#v (present %v)", usages[zeroID], ok)
	}
	if _, ok := usages[missingID]["cached_input_tokens"]; ok {
		t.Fatalf("missing list usage = %#v", usages[missingID])
	}

	for _, check := range []struct {
		id   string
		want any
		ok   bool
	}{
		{positiveID, float64(40), true},
		{zeroID, float64(0), true},
		{missingID, nil, false},
	} {
		_, body := get(t, server.URL+"/api/exchanges/"+check.id)
		var detail struct {
			Usage map[string]any `json:"usage"`
		}
		if err := json.Unmarshal([]byte(body), &detail); err != nil {
			t.Fatal(err)
		}
		value, present := detail.Usage["cached_input_tokens"]
		if present != check.ok || (check.ok && value != check.want) {
			t.Fatalf("detail %s usage = %#v", check.id, detail.Usage)
		}
	}
}

func countPtr(value int64) *int64 { return &value }

func countValue(value *int64) int64 {
	if value == nil {
		return -1
	}
	return *value
}

func TestMissingExchange(t *testing.T) {
	_, server := testServer(t)
	response, body := get(t, server.URL+"/api/exchanges/nope")
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, body = %s", response.StatusCode, body)
	}
}

func TestClear(t *testing.T) {
	store, server := testServer(t)
	id := store.Begin(capture.Meta{Method: "POST", Path: "/v1/responses", API: "responses"})
	store.Finish(id, capture.Finish{State: capture.StateComplete, Status: 200})

	request, _ := http.NewRequest(http.MethodDelete, server.URL+"/api/exchanges", nil)
	response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d", response.StatusCode)
	}
	if store.Count() != 0 {
		t.Fatalf("count = %d", store.Count())
	}
}

func TestUnknownPath(t *testing.T) {
	_, server := testServer(t)
	response, body := get(t, server.URL+"/unknown")
	if response.StatusCode != http.StatusNotFound || !strings.Contains(body, "/v1") {
		t.Fatalf("status = %d, body = %s", response.StatusCode, body)
	}
}
