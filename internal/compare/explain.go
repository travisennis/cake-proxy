package compare

import (
	"math"

	"github.com/travisennis/cake-proxy/internal/capture"
)

// Prefix is the quantified unchanged leading prompt prefix between a current
// and baseline exchange. Bytes and RequestBytes use the same canonical JSON
// serialization so their ratio is meaningful.
type Prefix struct {
	Complete     bool
	Bytes        int
	RequestBytes int
	LeadingItems int
	FirstChanged string
	Reason       string
}

// PrefixEstimate is the token estimate derived from the prefix byte ratio.
// Tokens and SharePercent are nil when the estimate is unavailable.
type PrefixEstimate struct {
	Available    bool
	Tokens       *int64
	SharePercent *float64
	Reason       string
}

// PromptIncompleteReason returns a short reason when either request body is
// truncated, missing, not JSON, or not a JSON object. An empty string means
// the prompt evidence is complete.
func PromptIncompleteReason(current, baseline capture.Exchange) string {
	if reason := bodyIncompleteReason("current", current); reason != "" {
		return reason
	}
	if reason := bodyIncompleteReason("baseline", baseline); reason != "" {
		return reason
	}
	return ""
}

func bodyIncompleteReason(label string, exchange capture.Exchange) string {
	if exchange.RequestBodyTruncated {
		return label + " request body is truncated"
	}
	if exchange.RequestBody.IsZero() {
		return label + " request body is missing"
	}
	if len(exchange.RequestBody.JSON) == 0 {
		return label + " request body is not JSON"
	}
	root, ok := decode(exchange.RequestBody.JSON)
	if !ok {
		return label + " request body is not valid JSON"
	}
	if asMap(root) == nil {
		return label + " request body is not a JSON object"
	}
	return ""
}

// AnalyzePrefix quantifies the unchanged leading prompt prefix using the
// canonical JSON serialization of unchanged top-level request fields plus the
// leading identical messages or input items. It reports no bytes when either
// request body is truncated, missing, non-JSON, or otherwise incomplete.
func AnalyzePrefix(current, baseline capture.Exchange, prompt Prompt) Prefix {
	if reason := PromptIncompleteReason(current, baseline); reason != "" {
		return Prefix{Reason: reason}
	}
	if !prompt.Complete {
		return Prefix{Reason: "prompt evidence is incomplete"}
	}
	currentRoot, ok := decode(current.RequestBody.JSON)
	if !ok {
		return Prefix{Reason: "current request body is not valid JSON"}
	}
	baselineRoot, ok := decode(baseline.RequestBody.JSON)
	if !ok {
		return Prefix{Reason: "baseline request body is not valid JSON"}
	}
	currentObject := asMap(currentRoot)
	baselineObject := asMap(baselineRoot)
	currentStructure, currentOK := parseStructure(current)
	baselineStructure, baselineOK := parseStructure(baseline)
	if !currentOK || !baselineOK || currentObject == nil || baselineObject == nil {
		return Prefix{Reason: "prompt evidence is incomplete"}
	}

	messageKey := currentStructure.messageName
	if messageKey == "" {
		messageKey = baselineStructure.messageName
	}
	if messageKey == "" {
		messageKey = "messages"
	}

	prefixObject := make(map[string]any)
	for key, currentValue := range currentObject {
		if key == messageKey {
			continue
		}
		baselineValue, ok := baselineObject[key]
		if !ok {
			continue
		}
		if canonical(currentValue) == canonical(baselineValue) {
			prefixObject[key] = currentValue
		}
	}

	common := 0
	if currentStructure.messages.present && baselineStructure.messages.present {
		common = commonPrefix(baselineStructure.messages.items, currentStructure.messages.items)
	}
	if common > 0 {
		prefixObject[messageKey] = leadingMessages(
			currentObject, messageKey, currentStructure.messages.items, common,
		)
	}

	requestBytes := len(canonical(currentObject))
	prefixBytes := 0
	if len(prefixObject) > 0 {
		prefixBytes = len(canonical(prefixObject))
	}

	firstChanged := ""
	for _, section := range prompt.Sections {
		if section.Name == messageKey && section.Changed {
			firstChanged = section.FirstDifference
			break
		}
	}
	if firstChanged == "" {
		for _, section := range prompt.Sections {
			if section.Changed {
				firstChanged = section.FirstDifference
				break
			}
		}
	}

	return Prefix{
		Complete:     true,
		Bytes:        prefixBytes,
		RequestBytes: requestBytes,
		LeadingItems: common,
		FirstChanged: firstChanged,
	}
}

func leadingMessages(object map[string]any, key string, items []any, common int) any {
	raw, ok := object[key]
	if !ok {
		return append([]any(nil), items[:common]...)
	}
	switch value := raw.(type) {
	case string:
		return value
	case []any:
		if common <= len(value) {
			return append([]any(nil), value[:common]...)
		}
	}
	if common == 1 {
		return raw
	}
	return append([]any(nil), items[:common]...)
}

// EstimatePrefix estimates the unchanged-prefix token count from the current
// exchange's reported input tokens and the canonical prefix/request byte
// ratio. It is unavailable without a complete prefix, a positive input token
// count, and request bytes.
func EstimatePrefix(prefix Prefix, inputTokens *int64) PrefixEstimate {
	if !prefix.Complete {
		reason := prefix.Reason
		if reason == "" {
			reason = "prompt evidence is incomplete"
		}
		return PrefixEstimate{Reason: reason}
	}
	if prefix.RequestBytes <= 0 {
		return PrefixEstimate{Reason: "request body has no bytes"}
	}
	if inputTokens == nil {
		return PrefixEstimate{Reason: "input tokens unreported"}
	}
	if *inputTokens <= 0 {
		return PrefixEstimate{Reason: "input tokens are zero"}
	}
	tokens := int64(math.Round(float64(*inputTokens) * float64(prefix.Bytes) / float64(prefix.RequestBytes)))
	share := float64(tokens) / float64(*inputTokens) * 100
	return PrefixEstimate{
		Available:    true,
		Tokens:       &tokens,
		SharePercent: &share,
	}
}
