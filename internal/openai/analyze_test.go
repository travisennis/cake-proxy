package openai

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/travisennis/cake-proxy/internal/capture"
)

func TestProbeRequest(t *testing.T) {
	model, stream := ProbeRequest([]byte(`{"model":"deepseek-v4.1-flash","stream":true}`))
	if model != "deepseek-v4.1-flash" || !stream {
		t.Fatalf("ProbeRequest = %q, %v", model, stream)
	}
}

func TestAnalyzeChatBody(t *testing.T) {
	body := capture.FromBytes([]byte(`{
		"id": "chatcmpl-1",
		"model": "deepseek-v4.1-flash",
		"choices": [{"message": {"role": "assistant", "content": "Hello"}, "finish_reason": "stop"}],
		"usage": {"prompt_tokens": 120, "completion_tokens": 4, "total_tokens": 124,
		          "prompt_tokens_details": {"cached_tokens": 20},
		          "completion_tokens_details": {"reasoning_tokens": 2}}
	}`))

	analysis := Analyze(APIChatCompletions, body, nil)
	if analysis.Model != "deepseek-v4.1-flash" {
		t.Fatalf("model = %q", analysis.Model)
	}
	if analysis.OutputText != "Hello" {
		t.Fatalf("output = %q", analysis.OutputText)
	}
	if analysis.FinishReason != "stop" {
		t.Fatalf("finish = %q", analysis.FinishReason)
	}
	if analysis.Usage == nil || countValue(analysis.Usage.InputTokens) != 120 ||
		countValue(analysis.Usage.OutputTokens) != 4 || countValue(analysis.Usage.CachedInputTokens) != 20 ||
		countValue(analysis.Usage.ReasoningTokens) != 2 {
		t.Fatalf("usage = %#v", analysis.Usage)
	}
}

func TestAnalyzeChatEvents(t *testing.T) {
	events := []capture.Event{
		{Data: map[string]any{
			"model":   "deepseek-v4.1-flash",
			"choices": []any{map[string]any{"delta": map[string]any{"content": "Hel"}}},
		}},
		{Data: map[string]any{
			"choices": []any{map[string]any{
				"delta":         map[string]any{"content": "lo"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{
				"prompt_tokens":     float64(10),
				"completion_tokens": float64(2),
				"total_tokens":      float64(12),
			},
		}},
	}

	analysis := Analyze(APIChatCompletions, capture.Body{}, events)
	if analysis.Model != "deepseek-v4.1-flash" || analysis.OutputText != "Hello" {
		t.Fatalf("analysis = %#v", analysis)
	}
	if analysis.FinishReason != "stop" {
		t.Fatalf("finish = %q", analysis.FinishReason)
	}
	if analysis.Usage == nil || countValue(analysis.Usage.TotalTokens) != 12 {
		t.Fatalf("usage = %#v", analysis.Usage)
	}
}

func TestAnalyzeResponsesBody(t *testing.T) {
	body := capture.FromBytes([]byte(`{
		"model": "gpt-5",
		"status": "completed",
		"output": [
			{"type": "reasoning", "summary": [{"type": "summary_text", "text": "think"}]},
			{"type": "message", "role": "assistant", "content": [
				{"type": "output_text", "text": "Hello "},
				{"type": "output_text", "text": "there"}
			]},
			{"type": "function_call", "name": "Bash", "arguments": "{}", "call_id": "c1"}
		],
		"usage": {"input_tokens": 50, "output_tokens": 7, "total_tokens": 57}
	}`))

	analysis := Analyze(APIResponses, body, nil)
	if analysis.Model != "gpt-5" || analysis.OutputText != "Hello there" {
		t.Fatalf("analysis = %#v", analysis)
	}
	if analysis.FinishReason != "completed" {
		t.Fatalf("finish = %q", analysis.FinishReason)
	}
	if analysis.Usage == nil || countValue(analysis.Usage.InputTokens) != 50 || countValue(analysis.Usage.TotalTokens) != 57 {
		t.Fatalf("usage = %#v", analysis.Usage)
	}
}

func TestAnalyzeResponsesEvents(t *testing.T) {
	events := []capture.Event{
		{Name: "response.created", Data: map[string]any{
			"type": "response.created",
			"response": map[string]any{
				"model":  "gpt-5",
				"status": "in_progress",
			},
		}},
		{Name: "response.output_text.delta", Data: map[string]any{
			"delta": "Hel",
		}},
		{Name: "response.output_text.delta", Data: map[string]any{
			"delta": "lo",
		}},
		{Name: "response.completed", Data: map[string]any{
			"response": map[string]any{
				"model":  "gpt-5",
				"status": "completed",
				"usage": map[string]any{
					"input_tokens":  float64(9),
					"output_tokens": float64(2),
					"total_tokens":  float64(11),
				},
			},
		}},
	}

	analysis := Analyze(APIResponses, capture.Body{}, events)
	if analysis.Model != "gpt-5" || analysis.OutputText != "Hello" {
		t.Fatalf("analysis = %#v", analysis)
	}
	if analysis.FinishReason != "completed" {
		t.Fatalf("finish = %q", analysis.FinishReason)
	}
	if analysis.Usage == nil || countValue(analysis.Usage.InputTokens) != 9 || countValue(analysis.Usage.OutputTokens) != 2 {
		t.Fatalf("usage = %#v", analysis.Usage)
	}
}

func TestAnalyzeResponsesEventsFromDataTypes(t *testing.T) {
	events := []capture.Event{
		{Data: map[string]any{"type": "response.created", "response": map[string]any{"model": "gpt-5"}}},
		{Data: map[string]any{"type": "response.output_text.delta", "delta": "Hi"}},
		{Data: map[string]any{"type": "response.completed", "response": map[string]any{
			"model":  "gpt-5",
			"status": "completed",
			"usage": map[string]any{
				"input_tokens":  float64(3),
				"output_tokens": float64(1),
			},
		}}},
	}
	analysis := Analyze(APIResponses, capture.Body{}, events)
	if analysis.Model != "gpt-5" || analysis.OutputText != "Hi" || analysis.FinishReason != "completed" {
		t.Fatalf("analysis = %#v", analysis)
	}
	if analysis.Usage == nil || countValue(analysis.Usage.InputTokens) != 3 || countValue(analysis.Usage.OutputTokens) != 1 {
		t.Fatalf("usage = %#v", analysis.Usage)
	}
}

func TestAnalyzeChatRefusalOutputText(t *testing.T) {
	body := capture.FromBytes([]byte(`{
		"choices": [{"message": {"role": "assistant", "content": null, "refusal": "I cannot help with that."}, "finish_reason": "stop"}]
	}`))
	analysis := Analyze(APIChatCompletions, body, nil)
	if analysis.OutputText != "I cannot help with that." {
		t.Fatalf("refusal body output = %q", analysis.OutputText)
	}

	stream := NewStreamAnalyzer(APIChatCompletions)
	meaningful := stream.Observe(capture.Event{Data: map[string]any{
		"choices": []any{map[string]any{
			"delta": map[string]any{"refusal": "No."},
		}},
	}})
	if !meaningful {
		t.Fatal("chat refusal delta was not meaningful")
	}
	if got := stream.Analysis().OutputText; got != "No." {
		t.Fatalf("refusal stream output = %q", got)
	}
}

func TestAnalyzeResponsesOutputFallback(t *testing.T) {
	body := capture.FromBytes([]byte(`{
		"model": "gpt-5",
		"status": "completed",
		"output_text": "Hello"
	}`))
	if got := Analyze(APIResponses, body, nil).OutputText; got != "Hello" {
		t.Fatalf("output_text fallback = %q", got)
	}

	stream := NewStreamAnalyzer(APIResponses)
	meaningful := stream.Observe(capture.Event{
		Name: "response.completed",
		Data: map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"status": "completed",
				"output": []any{map[string]any{
					"type":    "message",
					"role":    "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": "Recovered"}},
				}},
			},
		},
	})
	if !meaningful {
		t.Fatal("terminal response output was not treated as meaningful output")
	}
	if got := stream.Analysis().OutputText; got != "Recovered" {
		t.Fatalf("terminal response output = %q", got)
	}
}

func TestAnalyzeCacheUsagePresence(t *testing.T) {
	type cacheCase struct {
		name   string
		cached *int64
	}
	cases := []cacheCase{
		{name: "positive", cached: countPtr(40)},
		{name: "explicit_zero", cached: countPtr(0)},
		{name: "unreported"},
	}

	for _, api := range []string{APIChatCompletions, APIResponses} {
		for _, streamed := range []bool{false, true} {
			for _, tc := range cases {
				mode := "body"
				if streamed {
					mode = "stream"
				}
				t.Run(fmt.Sprintf("%s/%s/%s", api, mode, tc.name), func(t *testing.T) {
					usage := `{"prompt_tokens":100,"completion_tokens":5,"total_tokens":105`
					body := `{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}],"usage":`
					event := `{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":`
					if api == APIResponses {
						usage = `{"input_tokens":100,"output_tokens":5,"total_tokens":105`
						body = `{"status":"completed","output":[],"usage":`
						event = `{"type":"response.completed","response":{"status":"completed","usage":`
					}
					if tc.cached != nil {
						if api == APIResponses {
							usage += `,"input_tokens_details":{"cached_tokens":` + fmt.Sprint(*tc.cached) + `}`
						} else {
							usage += `,"prompt_tokens_details":{"cached_tokens":` + fmt.Sprint(*tc.cached) + `}`
						}
					}
					usage += `}`
					body += usage + `}`

					var analysis Analysis
					if !streamed {
						analysis = Analyze(api, capture.FromBytes([]byte(body)), nil)
					} else if api == APIChatCompletions {
						analysis = Analyze(api, capture.Body{}, []capture.Event{{Data: decodeAny(t, event+usage+`}`)}})
					} else {
						analysis = Analyze(api, capture.Body{}, []capture.Event{{Name: "response.completed", Data: decodeAny(t, event+usage+`}}`)}})
					}

					if analysis.Usage == nil {
						t.Fatal("usage was not reported")
					}
					if countValue(analysis.Usage.InputTokens) != 100 {
						t.Fatalf("input = %#v", analysis.Usage.InputTokens)
					}
					if tc.cached == nil {
						if analysis.Usage.CachedInputTokens != nil {
							t.Fatalf("cached = %#v, want unreported", analysis.Usage.CachedInputTokens)
						}
					} else if countValue(analysis.Usage.CachedInputTokens) != *tc.cached {
						t.Fatalf("cached = %#v, want %d", analysis.Usage.CachedInputTokens, *tc.cached)
					}
				})
			}
		}
	}
}

func TestCacheUsagePrecedence(t *testing.T) {
	usage := chatUsage(map[string]any{
		"prompt_tokens":            float64(100),
		"prompt_cache_hit_tokens":  float64(30),
		"prompt_cache_miss_tokens": float64(70),
		"prompt_tokens_details":    map[string]any{"cached_tokens": float64(12)},
	})
	if countValue(usage.InputTokens) != 100 || countValue(usage.CachedInputTokens) != 12 {
		t.Fatalf("overlap = %#v", usage)
	}

	usage = chatUsage(map[string]any{
		"prompt_cache_hit_tokens":  float64(30),
		"prompt_cache_miss_tokens": float64(70),
	})
	if countValue(usage.InputTokens) != 100 || countValue(usage.CachedInputTokens) != 30 {
		t.Fatalf("deepseek derivation = %#v", usage)
	}

	usage = chatUsage(map[string]any{
		"prompt_cache_hit_tokens":  float64(30),
		"prompt_cache_miss_tokens": float64(70),
		"prompt_tokens_details":    map[string]any{"cached_tokens": float64(0)},
	})
	if countValue(usage.InputTokens) != 100 || countValue(usage.CachedInputTokens) != 0 {
		t.Fatalf("explicit zero precedence = %#v", usage)
	}

	usage = responsesUsage(map[string]any{
		"input_tokens":            float64(0),
		"prompt_tokens":           float64(50),
		"input_tokens_details":    map[string]any{"cached_tokens": float64(0)},
		"prompt_cache_hit_tokens": float64(20),
	})
	if countValue(usage.InputTokens) != 0 || countValue(usage.CachedInputTokens) != 0 {
		t.Fatalf("explicit input zero = %#v", usage)
	}

	usage = responsesUsage(map[string]any{
		"input_tokens":            float64(200),
		"input_tokens_details":    map[string]any{"cached_tokens": float64(50)},
		"prompt_tokens_details":   map[string]any{"cached_tokens": float64(40)},
		"prompt_cache_hit_tokens": float64(30),
	})
	if countValue(usage.InputTokens) != 200 || countValue(usage.CachedInputTokens) != 50 {
		t.Fatalf("responses precedence = %#v", usage)
	}
}

func TestStreamAnalyzerKeepsFinalUsageBeyondEventCap(t *testing.T) {
	analyzer := NewStreamAnalyzer(APIChatCompletions)
	for i := 0; i < capture.MaxEvents*2; i++ {
		analyzer.Observe(capture.Event{Data: map[string]any{
			"choices": []any{map[string]any{
				"delta": map[string]any{"content": "x"},
			}},
		}})
	}
	analyzer.Observe(capture.Event{Data: map[string]any{
		"model": "m",
		"choices": []any{map[string]any{
			"delta":         map[string]any{},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{
			"prompt_tokens":         float64(120),
			"completion_tokens":     float64(2),
			"total_tokens":          float64(122),
			"prompt_tokens_details": map[string]any{"cached_tokens": float64(0)},
		},
	}})

	analysis := analyzer.Analysis()
	if analysis.Model != "m" || analysis.FinishReason != "stop" {
		t.Fatalf("analysis = %#v", analysis)
	}
	if analysis.Usage == nil || countValue(analysis.Usage.InputTokens) != 120 ||
		countValue(analysis.Usage.OutputTokens) != 2 || countValue(analysis.Usage.CachedInputTokens) != 0 {
		t.Fatalf("usage = %#v", analysis.Usage)
	}
	if len(analysis.OutputText) > outputTextLimit+len("\n… [truncated]") {
		t.Fatalf("output text grew to %d bytes", len(analysis.OutputText))
	}
}

func TestStreamAnalyzerBoundsOutputText(t *testing.T) {
	analyzer := NewStreamAnalyzer(APIResponses)
	analyzer.Observe(capture.Event{
		Name: "response.output_text.delta",
		Data: map[string]any{"delta": strings.Repeat("x", outputTextLimit*2)},
	})

	text := analyzer.Analysis().OutputText
	if !strings.HasSuffix(text, "… [truncated]") {
		t.Fatalf("output text does not end with the truncation marker: %q", text[len(text)-32:])
	}
	if len(text) > outputTextLimit+len("\n… [truncated]") {
		t.Fatalf("output text grew to %d bytes", len(text))
	}
}

func TestStreamAnalyzerMeaningfulOutput(t *testing.T) {
	chat := NewStreamAnalyzer(APIChatCompletions)
	if chat.Observe(capture.Event{Data: map[string]any{
		"choices": []any{map[string]any{"delta": map[string]any{"content": "hi"}}},
	}}) != true {
		t.Fatal("chat text delta was not meaningful")
	}
	if chat.Observe(capture.Event{Data: map[string]any{
		"choices": []any{map[string]any{"delta": map[string]any{
			"tool_calls": []any{map[string]any{"id": "call_1"}},
		}}},
	}}) != true {
		t.Fatal("chat tool delta was not meaningful")
	}
	if chat.Observe(capture.Event{Data: map[string]any{
		"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}},
	}}) {
		t.Fatal("a finish-only chunk was treated as output")
	}

	responses := NewStreamAnalyzer(APIResponses)
	if responses.Observe(capture.Event{
		Name: "response.function_call_arguments.delta",
		Data: map[string]any{"delta": `{"city":`},
	}) != true {
		t.Fatal("responses tool delta was not meaningful")
	}
	if responses.Observe(capture.Event{
		Name: "response.output_item.added",
		Data: map[string]any{"item": map[string]any{"type": "function_call"}},
	}) != true {
		t.Fatal("a responses tool item was not meaningful")
	}
	if responses.Observe(capture.Event{
		Name: "response.completed",
		Data: map[string]any{"response": map[string]any{"status": "completed"}},
	}) {
		t.Fatal("a terminal event was treated as output")
	}
}

func TestTerminalSignals(t *testing.T) {
	if got := TerminalSignal(APIChatCompletions); got != "[DONE]" {
		t.Fatalf("chat terminal = %q", got)
	}
	if got := TerminalSignal(APIResponses); got != "response.completed" {
		t.Fatalf("responses terminal = %q", got)
	}
	if got := TerminalSignal(APIOther); got != "" {
		t.Fatalf("other terminal = %q", got)
	}
	if got := ObservedTerminal(APIChatCompletions, capture.Event{Data: "[DONE]"}); got != "[DONE]" {
		t.Fatalf("observed chat terminal = %q", got)
	}
	if got := ObservedTerminal(APIChatCompletions, capture.Event{Data: "done"}); got != "" {
		t.Fatalf("non-terminal chat event = %q", got)
	}
	if got := ObservedTerminal(APIResponses, capture.Event{Name: "response.incomplete"}); got != "response.incomplete" {
		t.Fatalf("observed responses terminal = %q", got)
	}
}

func countPtr(value int64) *int64 { return &value }

func countValue(value *int64) int64 {
	if value == nil {
		return -1
	}
	return *value
}

func decodeAny(t *testing.T, raw string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestAnalyzeResponsesIncompleteReason(t *testing.T) {
	body := capture.FromBytes([]byte(`{
		"model": "gpt-5",
		"status": "incomplete",
		"incomplete_details": {"reason": "max_output_tokens"},
		"output": []
	}`))
	analysis := Analyze(APIResponses, body, nil)
	if analysis.FinishReason != "max_output_tokens" {
		t.Fatalf("finish = %q", analysis.FinishReason)
	}
}
