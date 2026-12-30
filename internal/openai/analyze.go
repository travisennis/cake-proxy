// Package openai derives display fields (model, usage, finish reason, output
// text) from Chat Completions and Responses API payloads. Unknown shapes are
// ignored; the proxy already relays the payload byte for byte.
package openai

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/travisennis/cake-proxy/internal/capture"
)

const (
	APIChatCompletions = "chat_completions"
	APIResponses       = "responses"
	APIOther           = "other"

	outputTextLimit = 256 << 10
)

// Analysis is the best-effort summary of one provider response.
type Analysis struct {
	Model        string
	FinishReason string
	OutputText   string
	Usage        *capture.Usage
}

// ProbeRequest extracts the fields the proxy needs before forwarding.
func ProbeRequest(body []byte) (model string, stream bool) {
	root, ok := decode(body)
	if !ok {
		return "", false
	}
	m := asMap(root)
	return str(m["model"]), asBool(m["stream"])
}

// Analyze summarizes a complete response, from a non-streaming body or from
// the events captured off a stream.
func Analyze(api string, body capture.Body, events []capture.Event) Analysis {
	switch api {
	case APIChatCompletions:
		if len(body.JSON) > 0 {
			return analyzeChatBody(body.JSON)
		}
		return analyzeEvents(NewStreamAnalyzer(APIChatCompletions), events)
	case APIResponses:
		if len(body.JSON) > 0 {
			return analyzeResponsesBody(body.JSON)
		}
		return analyzeEvents(NewStreamAnalyzer(APIResponses), events)
	}
	return Analysis{}
}

func analyzeEvents(analyzer *StreamAnalyzer, events []capture.Event) Analysis {
	for _, event := range events {
		analyzer.Observe(event)
	}
	return analyzer.Analysis()
}

func analyzeChatBody(raw json.RawMessage) Analysis {
	root, ok := decode(raw)
	if !ok {
		return Analysis{}
	}
	obj := asMap(root)
	analysis := Analysis{
		Model: str(obj["model"]),
		Usage: chatUsage(obj["usage"]),
	}
	choices := asSlice(obj["choices"])
	if len(choices) > 0 {
		choice := asMap(choices[0])
		analysis.FinishReason = str(choice["finish_reason"])
		if message := asMap(choice["message"]); message != nil {
			var text textAccumulator
			appendContent(&text, message["content"])
			if refusal := str(message["refusal"]); refusal != "" {
				text.WriteString(refusal)
			}
			analysis.OutputText = text.String()
		}
	}
	return analysis
}

// TerminalSignal names the event that marks a clean end of stream for a
// recognized endpoint. It is empty when the endpoint has no stream contract.
func TerminalSignal(api string) string {
	switch api {
	case APIChatCompletions:
		return "[DONE]"
	case APIResponses:
		return "response.completed"
	}
	return ""
}

// ObservedTerminal returns the terminal signal carried by event, or an empty
// string when the event is not terminal. The Responses API also accepts its
// incomplete and failed terminal events; the provider outcome records which
// one arrived.
func ObservedTerminal(api string, event capture.Event) string {
	switch api {
	case APIChatCompletions:
		if strings.TrimSpace(str(event.Data)) == "[DONE]" {
			return "[DONE]"
		}
	case APIResponses:
		name := event.Name
		if name == "" {
			name = str(asMap(event.Data)["type"])
		}
		switch name {
		case "response.completed", "response.incomplete", "response.failed":
			return name
		}
	}
	return ""
}

// StreamAnalyzer incrementally summarizes a streamed response. The relay
// observes every parsed event, including events beyond the capture caps, so
// the final model, usage, finish reason, and output text survive a bounded
// event store.
type StreamAnalyzer struct {
	api string

	model        string
	finishReason string
	usage        *capture.Usage

	chatText textAccumulator

	responsesText     textAccumulator
	responsesFallback textAccumulator
	sawDelta          bool
}

// NewStreamAnalyzer returns an analyzer for one of the API constants.
func NewStreamAnalyzer(api string) *StreamAnalyzer {
	return &StreamAnalyzer{api: api}
}

// Observe adds one parsed event to the summary. It reports whether the event
// carried meaningful assistant output: text, a refusal, or a tool delta.
func (a *StreamAnalyzer) Observe(event capture.Event) bool {
	data, ok := event.Data.(map[string]any)
	if !ok {
		return false
	}
	switch a.api {
	case APIChatCompletions:
		return a.observeChat(data)
	case APIResponses:
		name := event.Name
		if name == "" {
			name = str(data["type"])
		}
		return a.observeResponses(name, data)
	}
	return false
}

// Analysis returns the summary observed so far.
func (a *StreamAnalyzer) Analysis() Analysis {
	analysis := Analysis{
		Model:        a.model,
		FinishReason: a.finishReason,
		Usage:        a.usage,
	}
	if a.api == APIResponses {
		text := a.responsesText.String()
		if text == "" {
			text = a.responsesFallback.String()
		}
		analysis.OutputText = text
	} else {
		analysis.OutputText = a.chatText.String()
	}
	return analysis
}

func (a *StreamAnalyzer) observeChat(data map[string]any) bool {
	meaningful := false
	if model := str(data["model"]); model != "" {
		a.model = model
	}
	if usage := chatUsage(data["usage"]); usage != nil {
		a.usage = usage
	}
	for _, rawChoice := range asSlice(data["choices"]) {
		choice := asMap(rawChoice)
		if finish := str(choice["finish_reason"]); finish != "" {
			a.finishReason = finish
		}
		if delta := asMap(choice["delta"]); delta != nil {
			if hasContent(delta["content"]) || str(delta["refusal"]) != "" ||
				len(asSlice(delta["tool_calls"])) > 0 || asMap(delta["function_call"]) != nil {
				meaningful = true
			}
			appendContent(&a.chatText, delta["content"])
			if refusal := str(delta["refusal"]); refusal != "" {
				a.chatText.WriteString(refusal)
			}
		}
	}
	return meaningful
}

func (a *StreamAnalyzer) observeResponses(name string, data map[string]any) bool {
	switch name {
	case "response.created", "response.in_progress", "response.completed",
		"response.incomplete", "response.failed":
		response := asMap(data["response"])
		if response == nil {
			response = data
		}
		if model := str(response["model"]); model != "" {
			a.model = model
		}
		if usage := responsesUsage(response["usage"]); usage != nil {
			a.usage = usage
		}
		if status := responseStatus(response); status != "" {
			a.finishReason = status
		}
		if errorObject := asMap(response["error"]); errorObject != nil && str(errorObject["message"]) != "" {
			a.finishReason = "failed"
		}
		if (name == "response.completed" || name == "response.incomplete" || name == "response.failed") &&
			a.recoverResponsesOutput(response) {
			return true
		}
	case "response.output_text.delta":
		if delta := str(data["delta"]); delta != "" {
			a.responsesText.WriteString(delta)
			a.sawDelta = true
			return true
		}
	case "response.refusal.delta":
		if delta := str(data["delta"]); delta != "" {
			a.responsesText.WriteString(delta)
			a.sawDelta = true
			return true
		}
	case "response.function_call_arguments.delta":
		if str(data["delta"]) != "" {
			return true
		}
	case "response.output_item.added", "response.output_item.done":
		item := asMap(data["item"])
		if name == "response.output_item.done" && !a.sawDelta {
			before := len(a.responsesFallback.String())
			appendResponseItem(&a.responsesFallback, data["item"])
			if len(a.responsesFallback.String()) > before {
				return true
			}
		}
		if isToolItem(item) {
			return true
		}
	case "response.output_text.done":
		if !a.sawDelta {
			text := str(data["text"])
			if text != "" {
				a.responsesText.WriteString(text)
				return true
			}
		}
	}
	return false
}

func analyzeResponsesBody(raw json.RawMessage) Analysis {
	root, ok := decode(raw)
	if !ok {
		return Analysis{}
	}
	obj := asMap(root)
	analysis := Analysis{
		Model: str(obj["model"]),
		Usage: responsesUsage(obj["usage"]),
	}
	analysis.FinishReason = responseStatus(obj)
	var text textAccumulator
	for _, item := range asSlice(obj["output"]) {
		appendResponseItem(&text, item)
	}
	analysis.OutputText = text.String()
	if analysis.OutputText == "" {
		analysis.OutputText = str(obj["output_text"])
	}
	if errorObject := asMap(obj["error"]); errorObject != nil && str(errorObject["message"]) != "" {
		analysis.FinishReason = "failed"
	}
	return analysis
}

// recoverResponsesOutput extracts visible message text from a terminal
// response payload when no text deltas or completed output items arrived.
// Some compatible providers send the full output only on response.completed.
func (a *StreamAnalyzer) recoverResponsesOutput(response map[string]any) bool {
	if a.sawDelta || a.responsesFallback.Len() > 0 {
		return false
	}
	for _, item := range asSlice(response["output"]) {
		appendResponseItem(&a.responsesFallback, item)
	}
	if a.responsesFallback.Len() == 0 {
		a.responsesFallback.WriteString(str(response["output_text"]))
	}
	return a.responsesFallback.Len() > 0
}

func responseStatus(obj map[string]any) string {
	if details := asMap(obj["incomplete_details"]); details != nil {
		if reason := str(details["reason"]); reason != "" {
			return reason
		}
	}
	return str(obj["status"])
}

func hasContent(content any) bool {
	switch value := content.(type) {
	case string:
		return value != ""
	case []any:
		for _, rawPart := range value {
			part := asMap(rawPart)
			if str(part["text"]) != "" || str(part["refusal"]) != "" {
				return true
			}
		}
	}
	return false
}

func isToolItem(item map[string]any) bool {
	if item == nil {
		return false
	}
	switch str(item["type"]) {
	case "function_call", "custom_tool_call", "mcp_call", "computer_call",
		"file_search_call", "web_search_call":
		return true
	}
	return false
}

func appendContent(text *textAccumulator, content any) {
	switch value := content.(type) {
	case string:
		text.WriteString(value)
	case []any:
		for _, rawPart := range value {
			part := asMap(rawPart)
			if part == nil {
				continue
			}
			if partText := str(part["text"]); partText != "" {
				text.WriteString(partText)
			}
			if refusal := str(part["refusal"]); refusal != "" {
				text.WriteString(refusal)
			}
		}
	}
}

func appendResponseItem(text *textAccumulator, rawItem any) {
	item := asMap(rawItem)
	if item == nil || str(item["type"]) != "message" {
		return
	}
	for _, rawPart := range asSlice(item["content"]) {
		part := asMap(rawPart)
		if part == nil {
			continue
		}
		if part["type"] == "output_text" || part["type"] == "text" {
			text.WriteString(str(part["text"]))
		}
		if refusal := str(part["refusal"]); refusal != "" {
			text.WriteString(refusal)
		}
	}
}

func chatUsage(raw any) *capture.Usage {
	obj := asMap(raw)
	if obj == nil {
		return nil
	}
	usage := &capture.Usage{
		InputTokens:       firstIntegerPtr(obj, "prompt_tokens", "input_tokens"),
		OutputTokens:      firstIntegerPtr(obj, "completion_tokens", "output_tokens"),
		TotalTokens:       integerPtr(obj["total_tokens"]),
		CachedInputTokens: cachedInputTokens(obj, "prompt_tokens_details"),
	}
	if details := asMap(obj["completion_tokens_details"]); details != nil {
		usage.ReasoningTokens = integerPtr(details["reasoning_tokens"])
	}
	deriveInputFromPromptCache(obj, usage)
	if usage.Empty() {
		return nil
	}
	return usage
}

func responsesUsage(raw any) *capture.Usage {
	obj := asMap(raw)
	if obj == nil {
		return nil
	}
	usage := &capture.Usage{
		InputTokens:       firstIntegerPtr(obj, "input_tokens", "prompt_tokens"),
		OutputTokens:      firstIntegerPtr(obj, "output_tokens", "completion_tokens"),
		TotalTokens:       integerPtr(obj["total_tokens"]),
		CachedInputTokens: cachedInputTokens(obj, "input_tokens_details", "prompt_tokens_details"),
	}
	if details := asMap(obj["output_tokens_details"]); details != nil {
		usage.ReasoningTokens = integerPtr(details["reasoning_tokens"])
	} else if details := asMap(obj["completion_tokens_details"]); details != nil {
		usage.ReasoningTokens = integerPtr(details["reasoning_tokens"])
	}
	deriveInputFromPromptCache(obj, usage)
	if usage.Empty() {
		return nil
	}
	return usage
}

// cachedInputTokens chooses one reported cache representation. The nested
// API-specific detail wins over the DeepSeek top-level field; the first
// present value, including an explicit zero, stops the search. They are
// alternatives, never additive.
func cachedInputTokens(obj map[string]any, detailsKeys ...string) *int64 {
	for _, key := range detailsKeys {
		if details := asMap(obj[key]); details != nil {
			if cached := integerPtr(details["cached_tokens"]); cached != nil {
				return cached
			}
		}
	}
	return integerPtr(obj["prompt_cache_hit_tokens"])
}

// deriveInputFromPromptCache fills a missing input count from DeepSeek's hit
// and miss counts. A provider-reported input count always wins, so tokens are
// never counted twice.
func deriveInputFromPromptCache(obj map[string]any, usage *capture.Usage) {
	if usage.InputTokens != nil {
		return
	}
	hit := integerPtr(obj["prompt_cache_hit_tokens"])
	miss := integerPtr(obj["prompt_cache_miss_tokens"])
	if hit == nil || miss == nil {
		return
	}
	input := *hit + *miss
	usage.InputTokens = &input
}

func firstIntegerPtr(obj map[string]any, keys ...string) *int64 {
	for _, key := range keys {
		if value, ok := obj[key]; ok {
			if parsed := integerPtr(value); parsed != nil {
				return parsed
			}
		}
	}
	return nil
}

func decode(raw []byte) (any, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	return value, true
}

func asMap(value any) map[string]any {
	obj, _ := value.(map[string]any)
	return obj
}

func asSlice(value any) []any {
	items, _ := value.([]any)
	return items
}

func str(value any) string {
	text, _ := value.(string)
	return text
}

func asBool(value any) bool {
	flag, _ := value.(bool)
	return flag
}

func integerPtr(value any) *int64 {
	var parsed int64
	switch number := value.(type) {
	case json.Number:
		converted, err := number.Int64()
		if err != nil {
			return nil
		}
		parsed = converted
	case float64:
		parsed = int64(number)
	case int64:
		parsed = number
	case int:
		parsed = int64(number)
	default:
		return nil
	}
	return &parsed
}

// textAccumulator bounds assembled output so a very long stream cannot grow
// the summary without bound. It keeps a few bytes past the limit so the
// truncation marker can be added once, at the end.
type textAccumulator struct {
	builder strings.Builder
}

func (t *textAccumulator) Len() int { return t.builder.Len() }

func (t *textAccumulator) WriteString(text string) {
	remaining := outputTextLimit + 4 - t.builder.Len()
	if remaining <= 0 {
		return
	}
	if len(text) > remaining {
		text = text[:remaining]
	}
	t.builder.WriteString(text)
}

func (t *textAccumulator) String() string {
	return truncateText(t.builder.String())
}

func truncateText(text string) string {
	if len(text) <= outputTextLimit {
		return text
	}
	cut := outputTextLimit
	for cut > 0 && !utf8Start(text[cut]) {
		cut--
	}
	return text[:cut] + "\n… [truncated]"
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }
