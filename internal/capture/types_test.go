package capture

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestUsageJSONPresence(t *testing.T) {
	usage := &Usage{
		InputTokens:       countPtr(0),
		OutputTokens:      countPtr(0),
		TotalTokens:       countPtr(0),
		CachedInputTokens: countPtr(0),
		ReasoningTokens:   countPtr(0),
	}
	data, err := json.Marshal(usage)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{
		"input_tokens",
		"output_tokens",
		"total_tokens",
		"cached_input_tokens",
		"reasoning_tokens",
	} {
		if !strings.Contains(string(data), `"`+field+`":0`) {
			t.Fatalf("explicit zero %s was omitted: %s", field, data)
		}
	}

	var decoded Usage
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.InputTokens == nil || decoded.OutputTokens == nil ||
		decoded.TotalTokens == nil || decoded.CachedInputTokens == nil ||
		decoded.ReasoningTokens == nil {
		t.Fatalf("decoded presence = %#v", decoded)
	}

	data, err = json.Marshal(&Usage{})
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{}" {
		t.Fatalf("absent usage = %s", data)
	}
	if !(&Usage{}).Empty() {
		t.Fatal("empty usage was not empty")
	}
	if (&Usage{CachedInputTokens: countPtr(0)}).Empty() {
		t.Fatal("reported zero usage was treated as empty")
	}
}
