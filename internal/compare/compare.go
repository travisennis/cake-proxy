// Package compare relates one captured exchange to an earlier request for the
// same upstream, API, and model. It reports visible request-structure changes
// separately from the provider-reported cache result.
package compare

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/travisennis/cake-proxy/internal/capture"
	"github.com/travisennis/cake-proxy/internal/openai"
)

const (
	SelectionNone    = "none"
	SelectionSession = "session"
	SelectionUser    = "user"
)

// ErrBaseline reports a requested baseline that is not an eligible earlier
// exchange for the current request.
var ErrBaseline = errors.New("baseline is not an eligible earlier exchange")

// Candidate is an earlier exchange that can be used as a baseline.
type Candidate struct {
	ID          string         `json:"id"`
	StartedAt   time.Time      `json:"started_at"`
	State       string         `json:"state"`
	Session     string         `json:"session,omitempty"`
	SameSession bool           `json:"same_session,omitempty"`
	Auto        bool           `json:"auto,omitempty"`
	Usage       *capture.Usage `json:"usage,omitempty"`
}

// Section is the comparison of one visible part of the captured request.
type Section struct {
	Name            string `json:"name"`
	Present         bool   `json:"present"`
	Changed         bool   `json:"changed"`
	Reordered       bool   `json:"reordered,omitempty"`
	AppendOnly      bool   `json:"append_only,omitempty"`
	PrefixUnchanged bool   `json:"prefix_unchanged,omitempty"`
	BaselineCount   int    `json:"baseline_count"`
	CurrentCount    int    `json:"current_count"`
	FirstDifference string `json:"first_difference,omitempty"`
	Detail          string `json:"detail,omitempty"`
	BaselinePreview string `json:"baseline_preview,omitempty"`
	CurrentPreview  string `json:"current_preview,omitempty"`
}

// Prompt is the visible request-structure comparison.
type Prompt struct {
	Complete  bool      `json:"complete"`
	Identical bool      `json:"identical"`
	Sections  []Section `json:"sections"`
}

// Cache is the provider-reported cache comparison. It is deliberately separate
// from Prompt: a visible change can suggest an explanation but cannot prove one.
type Cache struct {
	Comparable    bool           `json:"comparable"`
	CurrentUsage  *capture.Usage `json:"current_usage,omitempty"`
	BaselineUsage *capture.Usage `json:"baseline_usage,omitempty"`
	Drop          bool           `json:"drop"`
	DropTokens    int64          `json:"drop_tokens,omitempty"`
	CauseUnknown  bool           `json:"cause_unknown,omitempty"`
	Explanation   string         `json:"explanation,omitempty"`
}

// Result is the inspector comparison for one exchange.
type Result struct {
	BaselineID string      `json:"baseline_id,omitempty"`
	Selection  string      `json:"selection"`
	Session    string      `json:"session,omitempty"`
	Candidates []Candidate `json:"candidates"`
	Prompt     Prompt      `json:"prompt"`
	Cache      Cache       `json:"cache"`
	Notes      []string    `json:"notes,omitempty"`
}

type field struct {
	present bool
	items   []any
}

type structure struct {
	instructions field
	tools        field
	messages     field
	messageName  string
}

// Build compares current with eligible earlier exchanges. When baselineID is
// empty, an earlier complete exchange from the same explicit session is chosen
// automatically. Otherwise the caller can select any returned candidate.
func Build(current capture.Exchange, earlier []capture.Exchange, baselineID string) (Result, error) {
	result := Result{
		Selection:  SelectionNone,
		Session:    SessionID(current.RequestHeaders),
		Candidates: []Candidate{},
		Prompt:     Prompt{Sections: []Section{}},
		Notes:      []string{},
	}
	related := make([]capture.Exchange, 0, len(earlier))
	for _, exchange := range earlier {
		if !eligible(current, exchange) {
			continue
		}
		related = append(related, exchange)
	}
	sort.SliceStable(related, func(i, j int) bool {
		if related[i].StartedAt.Equal(related[j].StartedAt) {
			return related[i].ID > related[j].ID
		}
		return related[i].StartedAt.After(related[j].StartedAt)
	})

	for _, exchange := range related {
		result.Candidates = append(result.Candidates, Candidate{
			ID:          exchange.ID,
			StartedAt:   exchange.StartedAt,
			State:       exchange.State,
			Session:     SessionID(exchange.RequestHeaders),
			SameSession: result.Session != "" && SessionID(exchange.RequestHeaders) == result.Session,
			Usage:       cloneUsage(exchange.Usage),
		})
	}

	var baseline *capture.Exchange
	if baselineID != "" {
		for i := range related {
			if related[i].ID == baselineID {
				baseline = &related[i]
				break
			}
		}
		if baseline == nil {
			return Result{}, fmt.Errorf("%w: %s", ErrBaseline, baselineID)
		}
		result.Selection = SelectionUser
	} else if result.Session != "" {
		for i := range related {
			if related[i].State != capture.StateComplete {
				continue
			}
			if SessionID(related[i].RequestHeaders) != result.Session {
				continue
			}
			baseline = &related[i]
			break
		}
		if baseline != nil {
			result.Selection = SelectionSession
		}
	}

	if baseline == nil {
		switch {
		case len(result.Candidates) == 0:
			result.Notes = append(result.Notes, "No earlier exchange matched the same upstream, API, and model.")
		case result.Session == "":
			result.Notes = append(result.Notes, "No explicit session header was captured; choose a baseline to compare.")
		default:
			result.Notes = append(result.Notes, "No earlier complete exchange matched this session; choose a baseline to compare.")
		}
		result.Cache.CurrentUsage = cloneUsage(current.Usage)
		result.Cache.Explanation = "No baseline selected; no cache drop is claimed."
		return result, nil
	}

	result.BaselineID = baseline.ID
	for i := range result.Candidates {
		if result.Candidates[i].ID == baseline.ID && result.Selection == SelectionSession {
			result.Candidates[i].Auto = true
		}
	}

	result.Prompt = comparePrompt(current, *baseline)
	if !result.Prompt.Complete {
		if reason := PromptIncompleteReason(current, *baseline); reason != "" {
			result.Notes = append(result.Notes, "Prompt evidence is incomplete: "+reason+".")
		} else {
			result.Notes = append(result.Notes, "The request body is missing, truncated, or not a JSON object for one of the exchanges; prompt evidence is incomplete.")
		}
	}
	result.Cache = compareCache(current, *baseline, result.Prompt)
	return result, nil
}

func eligible(current, earlier capture.Exchange) bool {
	if earlier.ID == current.ID {
		return false
	}
	if !earlier.StartedAt.Before(current.StartedAt) {
		return false
	}
	if earlier.API != current.API || earlier.Model != current.Model {
		return false
	}
	return sameUpstream(current.UpstreamURL, earlier.UpstreamURL)
}

func sameUpstream(a, b string) bool {
	if a == "" || b == "" {
		return a == b
	}
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return a == b
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) &&
		strings.EqualFold(ua.Hostname(), ub.Hostname()) &&
		effectivePort(ua) == effectivePort(ub)
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

// SessionID returns the first non-empty value from a known explicit session
// header. Header names are matched case-insensitively because stored records
// may have been loaded from older files.
func SessionID(headers map[string][]string) string {
	for _, wanted := range []string{
		"X-Opencode-Session",
		"Openai-Session-Id",
		"X-Openai-Session",
		"X-Session-Id",
		"Session-Id",
	} {
		for name, values := range headers {
			if !strings.EqualFold(name, wanted) {
				continue
			}
			for _, value := range values {
				if trimmed := strings.TrimSpace(value); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func comparePrompt(current, baseline capture.Exchange) Prompt {
	currentStructure, currentOK := parseStructure(current)
	baselineStructure, baselineOK := parseStructure(baseline)
	if !currentOK || !baselineOK {
		return Prompt{Sections: []Section{}}
	}

	messageName := currentStructure.messageName
	if messageName == "" {
		messageName = baselineStructure.messageName
	}
	if messageName == "" {
		messageName = "messages"
	}

	sections := []Section{
		compareField("instructions", baselineStructure.instructions, currentStructure.instructions),
		compareField("tools", baselineStructure.tools, currentStructure.tools),
		compareField(messageName, baselineStructure.messages, currentStructure.messages),
	}
	identical := true
	for _, section := range sections {
		if section.Changed {
			identical = false
			break
		}
	}
	return Prompt{Complete: true, Identical: identical, Sections: sections}
}

func parseStructure(exchange capture.Exchange) (structure, bool) {
	if exchange.RequestBodyTruncated || len(exchange.RequestBody.JSON) == 0 {
		return structure{}, false
	}
	root, ok := decode(exchange.RequestBody.JSON)
	if !ok {
		return structure{}, false
	}
	object := asMap(root)
	if object == nil {
		return structure{}, false
	}

	parsed := structure{messageName: "messages"}
	parsed.instructions = instructionsFor(object, exchange.API)
	if value, ok := object["tools"]; ok {
		parsed.tools.present = true
		parsed.tools.items = asItems(value)
	}

	switch exchange.API {
	case openai.APIResponses:
		parsed.messageName = "input"
		parsed.messages = messagesFor(object, "input")
	case openai.APIChatCompletions:
		parsed.messages = messagesFor(object, "messages")
	default:
		if _, ok := object["messages"]; ok {
			parsed.messages = messagesFor(object, "messages")
		} else if _, ok := object["input"]; ok {
			parsed.messageName = "input"
			parsed.messages = messagesFor(object, "input")
		}
	}
	return parsed, true
}

func instructionsFor(object map[string]any, api string) field {
	var result field
	if value, ok := object["instructions"]; ok {
		result.present = true
		result.items = asItems(value)
	}

	switch api {
	case openai.APIChatCompletions:
		if messages, ok := object["messages"]; ok {
			for _, item := range asItems(messages) {
				role := itemRole(item)
				if role == "system" || role == "developer" {
					result.present = true
					result.items = append(result.items, item)
				}
			}
		}
	case openai.APIResponses:
		if input, ok := object["input"]; ok {
			if items, ok := input.([]any); ok {
				for _, item := range items {
					role := itemRole(item)
					if role == "system" || role == "developer" {
						result.present = true
						result.items = append(result.items, item)
					}
				}
			}
		}
	}
	return result
}

func messagesFor(object map[string]any, key string) field {
	value, ok := object[key]
	if !ok {
		return field{}
	}
	if key == "input" {
		if text, ok := value.(string); ok {
			return field{
				present: true,
				items:   []any{map[string]any{"role": "user", "content": text}},
			}
		}
	}
	return field{present: true, items: asItems(value)}
}

func itemRole(item any) string {
	object := asMap(item)
	if object == nil {
		return ""
	}
	role, _ := object["role"].(string)
	return role
}

func compareField(name string, baseline, current field) Section {
	section := Section{
		Name:          name,
		Present:       baseline.present || current.present,
		BaselineCount: len(baseline.items),
		CurrentCount:  len(current.items),
	}
	if !section.Present {
		return section
	}
	if baseline.present != current.present {
		section.Changed = true
		section.FirstDifference = fmt.Sprintf("%s[0]", name)
		if current.present {
			section.Detail = fmt.Sprintf("%s is present only in the current request.", name)
		} else {
			section.Detail = fmt.Sprintf("%s is present only in the baseline request.", name)
		}
		section.BaselinePreview = firstPreview(baseline.items)
		section.CurrentPreview = firstPreview(current.items)
		return section
	}

	common := commonPrefix(baseline.items, current.items)
	if common == len(baseline.items) && common == len(current.items) {
		return section
	}

	section.Changed = true
	section.PrefixUnchanged = common > 0
	section.FirstDifference = fmt.Sprintf("%s[%d]", name, common)
	switch {
	case common == len(baseline.items):
		section.AppendOnly = true
		section.Detail = fmt.Sprintf(
			"Append-only: %d %s added after a shared prefix of %d.",
			len(current.items)-common, itemNoun(name), common,
		)
	case common == len(current.items):
		section.Detail = fmt.Sprintf(
			"%d %s removed after a shared prefix of %d.",
			len(baseline.items)-common, itemNoun(name), common,
		)
	case sameMultiset(baseline.items, current.items):
		section.Reordered = true
		section.Detail = fmt.Sprintf(
			"%s are reordered; the same items are present in a different order.",
			itemNoun(name),
		)
	default:
		section.Detail = fmt.Sprintf(
			"%s changed at the first visible difference.",
			itemNoun(name),
		)
	}
	if common < len(baseline.items) {
		section.BaselinePreview = preview(baseline.items[common])
	}
	if common < len(current.items) {
		section.CurrentPreview = preview(current.items[common])
	}
	return section
}

func commonPrefix(a, b []any) int {
	limit := len(a)
	if len(b) < limit {
		limit = len(b)
	}
	for i := 0; i < limit; i++ {
		if canonical(a[i]) != canonical(b[i]) {
			return i
		}
	}
	return limit
}

func sameMultiset(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[string]int, len(a))
	for _, item := range a {
		counts[canonical(item)]++
	}
	for _, item := range b {
		key := canonical(item)
		counts[key]--
		if counts[key] < 0 {
			return false
		}
	}
	return true
}

func compareCache(current, baseline capture.Exchange, prompt Prompt) Cache {
	cache := Cache{
		CurrentUsage:  cloneUsage(current.Usage),
		BaselineUsage: cloneUsage(baseline.Usage),
	}
	currentCached, currentReported := CachedCount(current.Usage)
	baselineCached, baselineReported := CachedCount(baseline.Usage)
	switch {
	case !currentReported:
		cache.Explanation = "The current exchange did not report a cache count; no cache drop is claimed."
		return cache
	case !baselineReported:
		cache.Explanation = "The baseline exchange did not report a cache count; no cache drop is claimed."
		return cache
	}
	cache.Comparable = true
	if currentCached >= baselineCached {
		cache.Explanation = "No reported cache drop."
		return cache
	}

	cache.Drop = true
	cache.DropTokens = baselineCached - currentCached
	cache.CauseUnknown = true
	switch {
	case !prompt.Complete:
		cache.Explanation = fmt.Sprintf(
			"Reported cached input dropped by %d tokens. Request evidence is incomplete, so the cause is unknown.",
			cache.DropTokens,
		)
	case prompt.Identical:
		cache.Explanation = fmt.Sprintf(
			"Reported cached input dropped by %d tokens while the visible request inputs are identical. The cause is unknown; provider eviction or routing may explain it.",
			cache.DropTokens,
		)
	default:
		changed := firstChangedSection(prompt.Sections)
		cache.Explanation = fmt.Sprintf(
			"Reported cached input dropped by %d tokens. Visible difference: %s. That is a possible explanation, not proof; provider eviction or routing may also explain it.",
			cache.DropTokens, changed,
		)
	}
	return cache
}

func firstChangedSection(sections []Section) string {
	for _, section := range sections {
		if !section.Changed {
			continue
		}
		if section.FirstDifference != "" {
			return section.FirstDifference
		}
		return section.Name
	}
	return "the visible request"
}

// CachedCount reports the cached input count and whether the provider
// reported it. An explicit zero is reported; a nil count is not.
func CachedCount(usage *capture.Usage) (int64, bool) {
	if usage == nil || usage.CachedInputTokens == nil {
		return 0, false
	}
	return *usage.CachedInputTokens, true
}

// InputCount reports the input token count and whether the provider reported
// it. An explicit zero is reported; a nil count is not.
func InputCount(usage *capture.Usage) (int64, bool) {
	if usage == nil || usage.InputTokens == nil {
		return 0, false
	}
	return *usage.InputTokens, true
}

func itemNoun(name string) string {
	switch name {
	case "instructions":
		return "instructions"
	case "tools":
		return "tools"
	case "input":
		return "input items"
	default:
		return "messages"
	}
}

func firstPreview(items []any) string {
	if len(items) == 0 {
		return ""
	}
	return preview(items[0])
}

func preview(value any) string {
	const limit = 420
	text := canonical(value)
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}

func canonical(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(data)
}

func asItems(value any) []any {
	if value == nil {
		return nil
	}
	if items, ok := value.([]any); ok {
		return items
	}
	return []any{value}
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
	object, _ := value.(map[string]any)
	return object
}

func cloneUsage(in *capture.Usage) *capture.Usage {
	if in == nil {
		return nil
	}
	out := *in
	out.InputTokens = cloneInt64(in.InputTokens)
	out.OutputTokens = cloneInt64(in.OutputTokens)
	out.TotalTokens = cloneInt64(in.TotalTokens)
	out.CachedInputTokens = cloneInt64(in.CachedInputTokens)
	out.ReasoningTokens = cloneInt64(in.ReasoningTokens)
	return &out
}

func cloneInt64(in *int64) *int64 {
	if in == nil {
		return nil
	}
	value := *in
	return &value
}
