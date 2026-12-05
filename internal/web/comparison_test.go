package web

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/travisennis/cake-proxy/internal/capture"
	"github.com/travisennis/cake-proxy/internal/compare"
)

func addComparisonExchange(t *testing.T, store *capture.Store, session, request string, cached *int64) string {
	t.Helper()
	headers := map[string][]string{}
	if session != "" {
		headers["X-Opencode-Session"] = []string{session}
	}
	id := store.Begin(capture.Meta{
		Method:         http.MethodPost,
		Path:           "/v1/chat/completions",
		UpstreamURL:    "https://api.test/v1/chat/completions",
		API:            "chat_completions",
		Model:          "m",
		RequestHeaders: headers,
		RequestBody:    capture.FromBytes([]byte(request)),
	})
	store.Finish(id, capture.Finish{
		State:  capture.StateComplete,
		Status: http.StatusOK,
		Usage:  &capture.Usage{InputTokens: countPtr(100), CachedInputTokens: cached},
	})
	time.Sleep(2 * time.Millisecond)
	return id
}

func getComparison(t *testing.T, serverURL, id, baseline string) (int, compare.Result) {
	t.Helper()
	target := serverURL + "/api/exchanges/" + url.PathEscape(id) + "/comparison"
	if baseline != "" {
		target += "?baseline=" + url.QueryEscape(baseline)
	}
	response, body := get(t, target)
	var result compare.Result
	if response.StatusCode == http.StatusOK {
		if err := json.Unmarshal([]byte(body), &result); err != nil {
			t.Fatal(err)
		}
	}
	return response.StatusCode, result
}

func TestComparisonSelectsInterleavedSessionBaseline(t *testing.T) {
	store, server := testServer(t)
	request := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	firstA := addComparisonExchange(t, store, "session-a", request, countPtr(40))
	addComparisonExchange(t, store, "session-b", request, countPtr(20))
	currentA := addComparisonExchange(t, store, "session-a", request, countPtr(0))

	status, result := getComparison(t, server.URL, currentA, "")
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if result.Selection != compare.SelectionSession || result.BaselineID != firstA {
		t.Fatalf("selection = %q, baseline = %q", result.Selection, result.BaselineID)
	}
	if len(result.Candidates) != 2 {
		t.Fatalf("candidates = %#v", result.Candidates)
	}
	if !result.Prompt.Identical || !result.Cache.Drop {
		t.Fatalf("prompt/cache = %#v / %#v", result.Prompt, result.Cache)
	}
	if !result.Cache.CauseUnknown || !strings.Contains(result.Cache.Explanation, "identical") {
		t.Fatalf("cache = %#v", result.Cache)
	}
}

func TestComparisonAllowsUserBaselineWithoutSession(t *testing.T) {
	store, server := testServer(t)
	request := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	baseline := addComparisonExchange(t, store, "", request, countPtr(40))
	current := addComparisonExchange(t, store, "", request, countPtr(0))

	status, result := getComparison(t, server.URL, current, "")
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if result.Selection != compare.SelectionNone || result.BaselineID != "" || result.Cache.Drop {
		t.Fatalf("automatic result = %#v", result)
	}
	if len(result.Candidates) != 1 || len(result.Notes) == 0 {
		t.Fatalf("candidates/notes = %#v / %v", result.Candidates, result.Notes)
	}

	status, result = getComparison(t, server.URL, current, baseline)
	if status != http.StatusOK {
		t.Fatalf("manual status = %d", status)
	}
	if result.Selection != compare.SelectionUser || result.BaselineID != baseline || !result.Cache.Drop {
		t.Fatalf("manual result = %#v", result)
	}
}

func TestComparisonFirstTurnHasNoBaselineOrDrop(t *testing.T) {
	store, server := testServer(t)
	id := addComparisonExchange(t, store, "session", `{"model":"m","messages":[]}`, countPtr(0))
	status, result := getComparison(t, server.URL, id, "")
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if result.BaselineID != "" || len(result.Candidates) != 0 || result.Cache.Drop {
		t.Fatalf("first turn = %#v", result)
	}
}

func TestComparisonRejectsIneligibleBaseline(t *testing.T) {
	store, server := testServer(t)
	request := `{"model":"m","messages":[]}`
	first := addComparisonExchange(t, store, "session", request, countPtr(40))
	second := addComparisonExchange(t, store, "session", request, countPtr(0))
	status, _ := getComparison(t, server.URL, second, first+"missing")
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d", status)
	}
}

func TestComparisonShowsChangedInstructionAndDrop(t *testing.T) {
	store, server := testServer(t)
	addComparisonExchange(
		t, store, "session",
		`{"model":"m","messages":[{"role":"system","content":"old"},{"role":"user","content":"hi"}]}`,
		countPtr(40),
	)
	current := addComparisonExchange(
		t, store, "session",
		`{"model":"m","messages":[{"role":"system","content":"new"},{"role":"user","content":"hi"}]}`,
		countPtr(0),
	)
	status, result := getComparison(t, server.URL, current, "")
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if !result.Cache.Drop || result.Prompt.Identical {
		t.Fatalf("cache/prompt = %#v / %#v", result.Cache, result.Prompt)
	}
	var found bool
	for _, section := range result.Prompt.Sections {
		if section.Name == "instructions" && section.Changed && section.FirstDifference == "instructions[0]" {
			found = true
		}
	}
	if !found {
		t.Fatalf("instructions section = %#v", result.Prompt.Sections)
	}
	if !strings.Contains(result.Cache.Explanation, "possible explanation") {
		t.Fatalf("explanation = %q", result.Cache.Explanation)
	}
}
