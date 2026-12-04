package openai

import (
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
	if analysis.Usage == nil || analysis.Usage.InputTokens != 120 ||
		analysis.Usage.OutputTokens != 4 || analysis.Usage.CachedInputTokens != 20 ||
		analysis.Usage.ReasoningTokens != 2 {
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
	if analysis.Usage == nil || analysis.Usage.TotalTokens != 12 {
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
	if analysis.Usage == nil || analysis.Usage.InputTokens != 50 || analysis.Usage.TotalTokens != 57 {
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
	if analysis.Usage == nil || analysis.Usage.InputTokens != 9 || analysis.Usage.OutputTokens != 2 {
		t.Fatalf("usage = %#v", analysis.Usage)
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
			"prompt_tokens":     float64(120),
			"completion_tokens": float64(2),
			"total_tokens":      float64(122),
		},
	}})

	analysis := analyzer.Analysis()
	if analysis.Model != "m" || analysis.FinishReason != "stop" {
		t.Fatalf("analysis = %#v", analysis)
	}
	if analysis.Usage == nil || analysis.Usage.InputTokens != 120 || analysis.Usage.OutputTokens != 2 {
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
