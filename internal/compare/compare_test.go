package compare

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/travisennis/cake-proxy/internal/capture"
	"github.com/travisennis/cake-proxy/internal/openai"
)

func testExchange(id string, minute int, api, model, upstream, session, request string, usage *capture.Usage) capture.Exchange {
	headers := map[string][]string{}
	if session != "" {
		headers["X-Opencode-Session"] = []string{session}
	}
	return capture.Exchange{
		ID:             id,
		StartedAt:      time.Date(2026, 12, 4, 12, minute, 0, 0, time.UTC),
		State:          capture.StateComplete,
		API:            api,
		Model:          model,
		UpstreamURL:    upstream,
		RequestHeaders: headers,
		RequestBody:    capture.FromBytes([]byte(request)),
		Usage:          usage,
	}
}

func usage(input, cached int64) *capture.Usage {
	return &capture.Usage{InputTokens: countPtr(input), CachedInputTokens: countPtr(cached)}
}

func TestBuildSelectsLatestCompleteExchangeFromSameSession(t *testing.T) {
	current := testExchange(
		"current", 5, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session-a", `{"model":"m","messages":[]}`, usage(100, 0),
	)
	earlier := []capture.Exchange{
		testExchange("session-a-old", 1, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions", "session-a", `{"model":"m","messages":[]}`, usage(100, 80)),
		testExchange("session-b", 2, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions", "session-b", `{"model":"m","messages":[]}`, usage(100, 70)),
		testExchange("session-a-new", 3, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions", "session-a", `{"model":"m","messages":[]}`, usage(100, 40)),
	}
	result, err := Build(current, earlier, "")
	if err != nil {
		t.Fatal(err)
	}
	if result.Selection != SelectionSession || result.BaselineID != "session-a-new" {
		t.Fatalf("selection = %q baseline = %q", result.Selection, result.BaselineID)
	}
	var auto []string
	for _, candidate := range result.Candidates {
		if candidate.Auto {
			auto = append(auto, candidate.ID)
		}
	}
	if len(auto) != 1 || auto[0] != "session-a-new" {
		t.Fatalf("auto candidates = %v", auto)
	}
	if len(result.Candidates) != 3 {
		t.Fatalf("candidates = %#v", result.Candidates)
	}
}

func TestBuildRequiresUserChoiceWithoutSession(t *testing.T) {
	current := testExchange(
		"current", 5, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"", `{"model":"m","messages":[]}`, usage(100, 0),
	)
	earlier := testExchange(
		"earlier", 1, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"", `{"model":"m","messages":[]}`, usage(100, 40),
	)
	result, err := Build(current, []capture.Exchange{earlier}, "")
	if err != nil {
		t.Fatal(err)
	}
	if result.Selection != SelectionNone || result.BaselineID != "" || result.Cache.Drop {
		t.Fatalf("automatic comparison without session = %#v", result)
	}
	if len(result.Candidates) != 1 || len(result.Notes) == 0 {
		t.Fatalf("candidates/notes = %#v / %v", result.Candidates, result.Notes)
	}

	result, err = Build(current, []capture.Exchange{earlier}, "earlier")
	if err != nil {
		t.Fatal(err)
	}
	if result.Selection != SelectionUser || result.BaselineID != "earlier" {
		t.Fatalf("manual selection = %#v", result)
	}
}

func TestBuildKnownSessionWithoutMatchingCompleteCandidateNeedsChoice(t *testing.T) {
	current := testExchange(
		"current", 5, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session-a", `{"model":"m","messages":[]}`, usage(100, 0),
	)
	otherSession := testExchange(
		"other-session", 1, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session-b", `{"model":"m","messages":[]}`, usage(100, 40),
	)
	errorSession := testExchange(
		"error-session", 2, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session-a", `{"model":"m","messages":[]}`, usage(100, 40),
	)
	errorSession.State = capture.StateError
	result, err := Build(current, []capture.Exchange{otherSession, errorSession}, "")
	if err != nil {
		t.Fatal(err)
	}
	if result.Selection != SelectionNone || result.BaselineID != "" || result.Cache.Drop {
		t.Fatalf("automatic result = %#v", result)
	}
	if len(result.Candidates) != 2 || len(result.Notes) == 0 {
		t.Fatalf("candidates/notes = %#v / %v", result.Candidates, result.Notes)
	}
}

func TestSessionIDHeaderVariants(t *testing.T) {
	for _, header := range []string{"X-Opencode-Session", "Openai-Session-Id", "X-Openai-Session", "X-Session-Id", "Session-Id"} {
		if got := SessionID(map[string][]string{header: {"session-1"}}); got != "session-1" {
			t.Errorf("SessionID(%q) = %q", header, got)
		}
	}
	if got := SessionID(map[string][]string{"X-Session-Id": {"  "}}); got != "" {
		t.Fatalf("blank session = %q", got)
	}
}

func TestBuildRejectsIneligibleBaseline(t *testing.T) {
	current := testExchange(
		"current", 5, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"", `{"model":"m","messages":[]}`, usage(100, 0),
	)
	_, err := Build(current, []capture.Exchange{current}, current.ID)
	if !errors.Is(err, ErrBaseline) {
		t.Fatalf("err = %v", err)
	}
}

func TestBuildTruncatedRequestEvidenceIsIncomplete(t *testing.T) {
	baseline := testExchange(
		"baseline", 1, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session", `{"model":"m","messages":[]}`, usage(100, 40),
	)
	current := testExchange(
		"current", 5, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session", `{"model":"m","messages":[]}`, usage(100, 0),
	)
	current.RequestBodyTruncated = true

	result, err := Build(current, []capture.Exchange{baseline}, "")
	if err != nil {
		t.Fatal(err)
	}
	if result.Prompt.Complete || result.Prompt.Identical {
		t.Fatalf("prompt = %#v", result.Prompt)
	}
	if len(result.Notes) == 0 || !strings.Contains(result.Notes[0], "truncated") {
		t.Fatalf("notes = %v", result.Notes)
	}
	if !result.Cache.Drop || !strings.Contains(result.Cache.Explanation, "incomplete") {
		t.Fatalf("cache = %#v", result.Cache)
	}
}

func TestBuildIdentifiesChangedInstruction(t *testing.T) {
	current := testExchange(
		"current", 5, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session", `{"model":"m","messages":[{"role":"system","content":"new instruction"},{"role":"user","content":"hi"}]}`,
		usage(100, 0),
	)
	baseline := testExchange(
		"baseline", 1, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session", `{"model":"m","messages":[{"role":"system","content":"old instruction"},{"role":"user","content":"hi"}]}`,
		usage(100, 40),
	)
	result, err := Build(current, []capture.Exchange{baseline}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !result.Prompt.Complete || result.Prompt.Identical {
		t.Fatalf("prompt = %#v", result.Prompt)
	}
	instructions := findSection(t, result.Prompt.Sections, "instructions")
	if !instructions.Changed || instructions.FirstDifference != "instructions[0]" {
		t.Fatalf("instructions = %#v", instructions)
	}
	if !strings.Contains(instructions.BaselinePreview, "old instruction") ||
		!strings.Contains(instructions.CurrentPreview, "new instruction") {
		t.Fatalf("instruction previews = %q / %q", instructions.BaselinePreview, instructions.CurrentPreview)
	}
	if !result.Cache.Drop || !strings.Contains(result.Cache.Explanation, "instructions") {
		t.Fatalf("cache = %#v", result.Cache)
	}
}

func TestBuildIdentifiesReorderedTools(t *testing.T) {
	current := testExchange(
		"current", 5, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session", `{"model":"m","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"write"}},{"type":"function","function":{"name":"read"}}]}`,
		usage(100, 40),
	)
	baseline := testExchange(
		"baseline", 1, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session", `{"model":"m","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"read"}},{"type":"function","function":{"name":"write"}}]}`,
		usage(100, 40),
	)
	result, err := Build(current, []capture.Exchange{baseline}, "")
	if err != nil {
		t.Fatal(err)
	}
	tools := findSection(t, result.Prompt.Sections, "tools")
	if !tools.Changed || !tools.Reordered || tools.FirstDifference != "tools[0]" {
		t.Fatalf("tools = %#v", tools)
	}
	if !strings.Contains(tools.Detail, "reordered") {
		t.Fatalf("tools detail = %q", tools.Detail)
	}
}

func TestBuildIdentifiesAppendOnlyTurn(t *testing.T) {
	current := testExchange(
		"current", 5, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session", `{"model":"m","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"two"},{"role":"user","content":"three"}]}`,
		usage(100, 70),
	)
	baseline := testExchange(
		"baseline", 1, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session", `{"model":"m","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"two"}]}`,
		usage(100, 70),
	)
	result, err := Build(current, []capture.Exchange{baseline}, "")
	if err != nil {
		t.Fatal(err)
	}
	messages := findSection(t, result.Prompt.Sections, "messages")
	if !messages.Changed || !messages.AppendOnly || !messages.PrefixUnchanged {
		t.Fatalf("messages = %#v", messages)
	}
	if messages.FirstDifference != "messages[2]" {
		t.Fatalf("first difference = %q", messages.FirstDifference)
	}
	if !strings.Contains(messages.Detail, "Append-only") {
		t.Fatalf("messages detail = %q", messages.Detail)
	}
}

func TestBuildResponsesInstructionsAndInput(t *testing.T) {
	current := testExchange(
		"current", 5, openai.APIResponses, "m", "https://api.test/v1/responses",
		"session", `{"model":"m","instructions":"new","input":[{"role":"user","content":"one"}]}`,
		usage(100, 0),
	)
	baseline := testExchange(
		"baseline", 1, openai.APIResponses, "m", "https://api.test/v1/responses",
		"session", `{"model":"m","instructions":"old","input":[{"role":"user","content":"one"}]}`,
		usage(100, 40),
	)
	result, err := Build(current, []capture.Exchange{baseline}, "")
	if err != nil {
		t.Fatal(err)
	}
	instructions := findSection(t, result.Prompt.Sections, "instructions")
	if !instructions.Changed || instructions.FirstDifference != "instructions[0]" {
		t.Fatalf("instructions = %#v", instructions)
	}
	input := findSection(t, result.Prompt.Sections, "input")
	if input.Changed || input.BaselineCount != 1 || input.CurrentCount != 1 {
		t.Fatalf("input = %#v", input)
	}
}

func TestBuildResponsesAppendOnlyInput(t *testing.T) {
	baseline := testExchange(
		"baseline", 1, openai.APIResponses, "m", "https://api.test/v1/responses",
		"session", `{"model":"m","instructions":"same","input":[{"role":"user","content":"one"}]}`,
		usage(100, 40),
	)
	current := testExchange(
		"current", 5, openai.APIResponses, "m", "https://api.test/v1/responses",
		"session", `{"model":"m","instructions":"same","input":[{"role":"user","content":"one"},{"role":"assistant","content":"two"}]}`,
		usage(100, 40),
	)
	result, err := Build(current, []capture.Exchange{baseline}, "")
	if err != nil {
		t.Fatal(err)
	}
	input := findSection(t, result.Prompt.Sections, "input")
	if !input.Changed || !input.AppendOnly || input.FirstDifference != "input[1]" {
		t.Fatalf("input = %#v", input)
	}
}

func TestBuildIdenticalPromptReportsUnknownCacheCause(t *testing.T) {
	request := `{"model":"m","messages":[{"role":"user","content":"same"}]}`
	current := testExchange(
		"current", 5, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session", request, usage(100, 0),
	)
	baseline := testExchange(
		"baseline", 1, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session", request, usage(100, 40),
	)
	result, err := Build(current, []capture.Exchange{baseline}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !result.Prompt.Identical {
		t.Fatalf("prompt = %#v", result.Prompt)
	}
	if !result.Cache.Drop || result.Cache.DropTokens != 40 || !result.Cache.CauseUnknown {
		t.Fatalf("cache = %#v", result.Cache)
	}
	if !strings.Contains(result.Cache.Explanation, "identical") || !strings.Contains(result.Cache.Explanation, "unknown") {
		t.Fatalf("explanation = %q", result.Cache.Explanation)
	}
}

func TestBuildMissingCacheTelemetryDoesNotClaimDrop(t *testing.T) {
	request := `{"model":"m","messages":[]}`
	tests := []struct {
		name     string
		baseline *capture.Usage
		current  *capture.Usage
	}{
		{"baseline missing", &capture.Usage{InputTokens: countPtr(100)}, usage(100, 0)},
		{"current missing", usage(100, 40), &capture.Usage{InputTokens: countPtr(100)}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			baseline := testExchange(
				"baseline", 1, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
				"session", request, test.baseline,
			)
			current := testExchange(
				"current", 5, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
				"session", request, test.current,
			)
			result, err := Build(current, []capture.Exchange{baseline}, "")
			if err != nil {
				t.Fatal(err)
			}
			if result.Cache.Comparable || result.Cache.Drop || !strings.Contains(result.Cache.Explanation, "did not report") {
				t.Fatalf("cache = %#v", result.Cache)
			}
		})
	}
}

func TestBuildFirstTurnHasNoDrop(t *testing.T) {
	current := testExchange(
		"current", 5, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session", `{"model":"m","messages":[]}`, usage(100, 0),
	)
	result, err := Build(current, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if result.BaselineID != "" || result.Cache.Drop {
		t.Fatalf("first turn = %#v", result)
	}
}

func TestBuildFiltersByUpstreamAPIModelAndTime(t *testing.T) {
	current := testExchange(
		"current", 5, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session", `{"model":"m","messages":[]}`, usage(100, 0),
	)
	candidates := []capture.Exchange{
		testExchange("other-host", 1, openai.APIChatCompletions, "m", "https://other.test/v1/chat/completions", "session", `{"model":"m","messages":[]}`, usage(100, 40)),
		testExchange("other-api", 2, openai.APIResponses, "m", "https://api.test/v1/responses", "session", `{"model":"m","messages":[]}`, usage(100, 40)),
		testExchange("other-model", 3, openai.APIChatCompletions, "other", "https://api.test/v1/chat/completions", "session", `{"model":"m","messages":[]}`, usage(100, 40)),
		testExchange("later", 6, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions", "session", `{"model":"m","messages":[]}`, usage(100, 40)),
	}
	result, err := Build(current, candidates, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Candidates) != 0 || result.BaselineID != "" {
		t.Fatalf("candidates = %#v", result.Candidates)
	}
}

func TestPreviewTruncatesAtRuneBoundary(t *testing.T) {
	raw := strings.Repeat("é", 300)
	got := preview(raw)
	if !utf8.ValidString(got) {
		t.Fatalf("preview is not valid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("preview is missing the truncation marker: %q", got)
	}
	trimmed := strings.TrimSuffix(got, "…")
	if len(trimmed) > 420 || !strings.HasPrefix(canonical(raw), trimmed) {
		t.Fatalf("preview body = %q (length %d)", trimmed, len(trimmed))
	}
}

func TestSameUpstreamNormalizesDefaultPorts(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"https://api.test/v1/chat/completions", "https://api.test:443/v1/responses", true},
		{"http://api.test:80/v1", "http://api.test/v1", true},
		{"HTTPS://API.TEST/v1", "https://api.test:443/v1", true},
		{"https://api.test:8443/v1", "https://api.test/v1", false},
		{"http://api.test/v1", "https://api.test/v1", false},
		{"https://api.test/v1", "https://other.test/v1", false},
		{"", "", true},
		{"", "https://api.test/v1", false},
	}
	for _, tc := range cases {
		if got := sameUpstream(tc.a, tc.b); got != tc.want {
			t.Errorf("sameUpstream(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestBuildComparesSameHostWithDifferentQuery(t *testing.T) {
	current := testExchange(
		"current", 5, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions?x=1",
		"session", `{"model":"m","messages":[]}`, usage(100, 0),
	)
	earlier := testExchange(
		"earlier", 1, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions?x=2",
		"session", `{"model":"m","messages":[]}`, usage(100, 40),
	)
	result, err := Build(current, []capture.Exchange{earlier}, "")
	if err != nil {
		t.Fatal(err)
	}
	if result.BaselineID != "earlier" {
		t.Fatalf("baseline = %q", result.BaselineID)
	}
}

func TestBuildIncompleteRequestEvidence(t *testing.T) {
	current := testExchange(
		"current", 5, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session", "", usage(100, 0),
	)
	baseline := testExchange(
		"baseline", 1, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session", `{"model":"m","messages":[]}`, usage(100, 40),
	)
	result, err := Build(current, []capture.Exchange{baseline}, "")
	if err != nil {
		t.Fatal(err)
	}
	if result.Prompt.Complete || result.Prompt.Identical {
		t.Fatalf("prompt = %#v", result.Prompt)
	}
	if !result.Cache.Drop || !strings.Contains(result.Cache.Explanation, "incomplete") {
		t.Fatalf("cache = %#v", result.Cache)
	}
}

func TestBuildIgnoresJSONKeyOrder(t *testing.T) {
	current := testExchange(
		"current", 5, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session", `{"messages":[{"content":"hi","role":"user"}],"model":"m"}`, usage(100, 40),
	)
	baseline := testExchange(
		"baseline", 1, openai.APIChatCompletions, "m", "https://api.test/v1/chat/completions",
		"session", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, usage(100, 40),
	)
	result, err := Build(current, []capture.Exchange{baseline}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !result.Prompt.Identical {
		t.Fatalf("prompt = %#v", result.Prompt)
	}
}

func findSection(t *testing.T, sections []Section, name string) Section {
	t.Helper()
	for _, section := range sections {
		if section.Name == name {
			return section
		}
	}
	t.Fatalf("section %q not found in %#v", name, sections)
	return Section{}
}

func countPtr(value int64) *int64 { return &value }
