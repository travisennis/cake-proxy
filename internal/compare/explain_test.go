package compare

import (
	"strings"
	"testing"
	"time"

	"github.com/travisennis/cake-proxy/internal/capture"
	"github.com/travisennis/cake-proxy/internal/openai"
)

func prefixExchange(id string, request string) capture.Exchange {
	return capture.Exchange{
		ID:          id,
		StartedAt:   time.Date(2026, 12, 28, 19, 0, 0, 0, time.UTC),
		State:       capture.StateComplete,
		API:         openai.APIChatCompletions,
		Model:       "m",
		UpstreamURL: "https://api.test/v1/chat/completions",
		RequestBody: capture.FromBytes([]byte(request)),
	}
}

func TestPromptIncompleteReason(t *testing.T) {
	valid := prefixExchange("valid", `{"model":"m","messages":[]}`)
	cases := []struct {
		name   string
		record capture.Exchange
		want   string
	}{
		{"complete", valid, ""},
		{"truncated", func() capture.Exchange {
			record := valid
			record.RequestBodyTruncated = true
			return record
		}(), "current request body is truncated"},
		{"missing", prefixExchange("missing", ""), "current request body is missing"},
		{"non-JSON", prefixExchange("text", "not json"), "current request body is not JSON"},
		{"not object", prefixExchange("array", `[]`), "current request body is not a JSON object"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := PromptIncompleteReason(tc.record, valid); got != tc.want {
				t.Fatalf("reason = %q, want %q", got, tc.want)
			}
		})
	}
	if got := PromptIncompleteReason(valid, prefixExchange("missing", "")); got != "baseline request body is missing" {
		t.Fatalf("baseline reason = %q", got)
	}
}

func TestAnalyzePrefixQuantifiesUnchangedPrefix(t *testing.T) {
	baseline := prefixExchange("baseline", `{"model":"m","instructions":"sys","temperature":0,"tools":[{"name":"t"}],"messages":[{"role":"user","content":"one"},{"role":"assistant","content":"old"}]}`)
	current := prefixExchange("current", `{"model":"m","instructions":"sys","temperature":0,"tools":[{"name":"t"}],"messages":[{"role":"user","content":"one"},{"role":"assistant","content":"new"}]}`)
	prompt := comparePrompt(current, baseline)
	prefix := AnalyzePrefix(current, baseline, prompt)
	if !prefix.Complete || prefix.LeadingItems != 1 || prefix.FirstChanged != "messages[1]" {
		t.Fatalf("prefix = %#v", prefix)
	}
	expectedPrefix := canonical(map[string]any{
		"model":        "m",
		"instructions": "sys",
		"temperature":  0,
		"tools":        []any{map[string]any{"name": "t"}},
		"messages":     []any{map[string]any{"role": "user", "content": "one"}},
	})
	expectedRequest := canonical(map[string]any{
		"model":        "m",
		"instructions": "sys",
		"temperature":  0,
		"tools":        []any{map[string]any{"name": "t"}},
		"messages": []any{
			map[string]any{"role": "user", "content": "one"},
			map[string]any{"role": "assistant", "content": "new"},
		},
	})
	if prefix.Bytes != len(expectedPrefix) || prefix.RequestBytes != len(expectedRequest) {
		t.Fatalf("bytes = %d/%d, want %d/%d", prefix.Bytes, prefix.RequestBytes, len(expectedPrefix), len(expectedRequest))
	}

	appendOnly := prefixExchange("current", `{"model":"m","instructions":"sys","temperature":0,"tools":[{"name":"t"}],"messages":[{"role":"user","content":"one"},{"role":"assistant","content":"old"},{"role":"user","content":"more"}]}`)
	appendPrompt := comparePrompt(appendOnly, baseline)
	appendPrefix := AnalyzePrefix(appendOnly, baseline, appendPrompt)
	if !appendPrefix.Complete || appendPrefix.LeadingItems != 2 {
		t.Fatalf("append prefix = %#v", appendPrefix)
	}
	if !appendPrompt.Sections[2].AppendOnly {
		t.Fatalf("sections = %#v", appendPrompt.Sections)
	}
}

func TestAnalyzePrefixHandlesResponsesStringInput(t *testing.T) {
	baseline := prefixExchange("baseline", `{"model":"m","input":"hello"}`)
	baseline.API = openai.APIResponses
	current := prefixExchange("current", `{"model":"m","input":"hello"}`)
	current.API = openai.APIResponses
	prompt := comparePrompt(current, baseline)
	prefix := AnalyzePrefix(current, baseline, prompt)
	if !prefix.Complete || prefix.LeadingItems != 1 || prefix.Bytes != prefix.RequestBytes {
		t.Fatalf("identical string prefix = %#v", prefix)
	}

	changed := prefixExchange("current", `{"model":"m","input":"goodbye"}`)
	changed.API = openai.APIResponses
	changedPrompt := comparePrompt(changed, baseline)
	changedPrefix := AnalyzePrefix(changed, baseline, changedPrompt)
	if !changedPrefix.Complete || changedPrefix.LeadingItems != 0 || changedPrefix.FirstChanged != "input[0]" {
		t.Fatalf("changed string prefix = %#v", changedPrefix)
	}
}

func TestAnalyzePrefixMarksIncompleteEvidence(t *testing.T) {
	baseline := prefixExchange("baseline", `{"model":"m","messages":[]}`)
	cases := []struct {
		name   string
		record capture.Exchange
		want   string
	}{
		{"truncated", func() capture.Exchange {
			record := prefixExchange("current", `{"model":"m","messages":[]}`)
			record.RequestBodyTruncated = true
			return record
		}(), "current request body is truncated"},
		{"missing", prefixExchange("current", ""), "current request body is missing"},
		{"non-JSON", prefixExchange("current", "not json"), "current request body is not JSON"},
		{"not object", prefixExchange("current", `[]`), "current request body is not a JSON object"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prefix := AnalyzePrefix(tc.record, baseline, Prompt{Complete: true})
			if prefix.Complete || prefix.Bytes != 0 || prefix.RequestBytes != 0 || prefix.Reason != tc.want {
				t.Fatalf("prefix = %#v, want incomplete %q", prefix, tc.want)
			}
		})
	}
}

func TestEstimatePrefix(t *testing.T) {
	prefix := Prefix{Complete: true, Bytes: 200, RequestBytes: 400}
	input := int64(1000)
	estimate := EstimatePrefix(prefix, &input)
	if !estimate.Available || estimate.Tokens == nil || *estimate.Tokens != 500 {
		t.Fatalf("estimate = %#v", estimate)
	}
	if estimate.SharePercent == nil || *estimate.SharePercent != 50 {
		t.Fatalf("share = %v", estimate.SharePercent)
	}

	zeroInput := int64(0)
	cases := []struct {
		name   string
		prefix Prefix
		input  *int64
		want   string
	}{
		{"incomplete", Prefix{Reason: "current request body is truncated"}, &input, "current request body is truncated"},
		{"no bytes", Prefix{Complete: true}, &input, "request body has no bytes"},
		{"unreported input", prefix, nil, "input tokens unreported"},
		{"zero input", prefix, &zeroInput, "input tokens are zero"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := EstimatePrefix(tc.prefix, tc.input)
			if got.Available || got.Tokens != nil || got.Reason != tc.want {
				t.Fatalf("estimate = %#v, want unavailable %q", got, tc.want)
			}
		})
	}
}

func TestUsagePresenceHelpers(t *testing.T) {
	zero := int64(0)
	usage := &capture.Usage{InputTokens: &zero, CachedInputTokens: &zero}
	if input, ok := InputCount(usage); !ok || input != 0 {
		t.Fatalf("InputCount = %d, %v", input, ok)
	}
	if cached, ok := CachedCount(usage); !ok || cached != 0 {
		t.Fatalf("CachedCount = %d, %v", cached, ok)
	}
	omitted := &capture.Usage{}
	if _, ok := InputCount(omitted); ok {
		t.Fatal("omitted input reported as present")
	}
	if _, ok := CachedCount(omitted); ok {
		t.Fatal("omitted cache reported as present")
	}
}

func TestAnalyzePrefixFirstChangedFallsBackToOtherSections(t *testing.T) {
	baseline := prefixExchange("baseline", `{"model":"m","tools":[{"name":"a"}],"messages":[{"role":"user","content":"same"}]}`)
	current := prefixExchange("current", `{"model":"m","tools":[{"name":"b"}],"messages":[{"role":"user","content":"same"}]}`)
	prompt := comparePrompt(current, baseline)
	prefix := AnalyzePrefix(current, baseline, prompt)
	if !prefix.Complete || prefix.LeadingItems != 1 || !strings.HasPrefix(prefix.FirstChanged, "tools[") {
		t.Fatalf("prefix = %#v", prefix)
	}
}
