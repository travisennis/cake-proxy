package explain

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/travisennis/cake-proxy/internal/compare"
)

func writeText(out io.Writer, ev evidence) error {
	var b strings.Builder

	fmt.Fprintf(&b, "Exchange %s\n", ev.ExchangeID)
	if ev.API != "" {
		fmt.Fprintf(&b, "  api: %s\n", ev.API)
	}
	if ev.Model != "" {
		fmt.Fprintf(&b, "  model: %s\n", ev.Model)
	}
	if ev.SessionID != "" {
		fmt.Fprintf(&b, "  session: %s\n", ev.SessionID)
	} else {
		fmt.Fprintln(&b, "  session: unreported")
	}

	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "Baseline")
	if ev.Baseline.ID != "" {
		fmt.Fprintf(&b, "  id: %s\n", ev.Baseline.ID)
	} else {
		fmt.Fprintln(&b, "  id: none")
	}
	fmt.Fprintf(&b, "  selection: %s\n", selectionLabel(ev.Baseline.Selection))
	if ev.Baseline.ID == "" && len(ev.Baseline.Candidates) > 0 {
		fmt.Fprintln(&b, "  candidates:")
		for _, candidate := range ev.Baseline.Candidates {
			same := "no"
			if candidate.SameSession {
				same = "yes"
			}
			fmt.Fprintf(&b, "    %s  state=%s  same_session=%s\n", candidate.ID, candidate.State, same)
		}
	}

	fmt.Fprintln(&b)
	writePrompt(&b, ev.Prompt)

	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "Cache")
	if ev.Usage.Current == nil {
		fmt.Fprintln(&b, "  current: no usage reported")
	} else {
		fmt.Fprintf(&b, "  current: %s\n", formatUsage(ev.Usage.Current))
	}
	if ev.Usage.Baseline != nil {
		fmt.Fprintf(&b, "  baseline: %s\n", formatUsage(ev.Usage.Baseline))
	} else {
		fmt.Fprintln(&b, "  baseline: no baseline selected")
	}
	if ev.Cache.Drop && ev.Cache.DropTokens != nil {
		fmt.Fprintf(&b, "  drop: %s fewer cached input tokens\n", formatCount(*ev.Cache.DropTokens))
	} else {
		fmt.Fprintln(&b, "  drop: none")
	}
	fmt.Fprintf(&b, "  estimate: %s\n", formatEstimate(ev.Cache.Estimate))
	fmt.Fprintf(&b, "  cause unknown: %s\n", yesNo(ev.Cache.CauseUnknown))
	if ev.Cache.Explanation != "" {
		fmt.Fprintf(&b, "  explanation: %s\n", ev.Cache.Explanation)
	}

	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "Session compaction")
	if !ev.Compaction.Available {
		fmt.Fprintln(&b, "  compaction: unavailable")
		if ev.Compaction.ExpectedPath != "" {
			fmt.Fprintf(&b, "  expected transcript: %s\n", ev.Compaction.ExpectedPath)
		}
		if ev.Compaction.Reason != "" {
			fmt.Fprintf(&b, "  reason: %s\n", ev.Compaction.Reason)
		}
	} else {
		fmt.Fprintln(&b, "  compaction: available")
		fmt.Fprintf(&b, "  path: %s:%d\n", ev.Compaction.Path, ev.Compaction.Line)
		fmt.Fprintf(&b, "  timestamp: %s\n", ev.Compaction.Timestamp)
		fmt.Fprintf(&b, "  checkpoint id: %s\n", valueOrUnreported(ev.Compaction.CheckpointID))
		fmt.Fprintf(
			&b,
			"  trigger: %s; cause: %s; strategy: %s\n",
			valueOrUnreported(ev.Compaction.Trigger),
			valueOrUnreported(ev.Compaction.Cause),
			valueOrUnreported(ev.Compaction.Strategy),
		)
		fmt.Fprintf(
			&b,
			"  retired: %s; retained: %s\n",
			formatOptionalInt(ev.Compaction.RetiredCount),
			formatOptionalInt(ev.Compaction.RetainedCount),
		)
		fmt.Fprintf(
			&b,
			"  estimated tokens: %s -> %s\n",
			formatOptionalCount(ev.Compaction.EstimatedBeforeTokens),
			formatOptionalCount(ev.Compaction.EstimatedAfterTokens),
		)
		if ev.Compaction.ElapsedBeforeExchangeMS != nil {
			fmt.Fprintf(
				&b,
				"  elapsed before exchange: %s\n",
				time.Duration(*ev.Compaction.ElapsedBeforeExchangeMS)*time.Millisecond,
			)
		}
		if ev.Compaction.PostdatesBaseline != nil {
			fmt.Fprintf(&b, "  postdates baseline: %s\n", yesNo(*ev.Compaction.PostdatesBaseline))
		}
	}

	if len(ev.Notes) > 0 {
		fmt.Fprintln(&b)
		fmt.Fprintln(&b, "Notes")
		for _, note := range ev.Notes {
			fmt.Fprintf(&b, "  - %s\n", note)
		}
	}

	_, err := io.WriteString(out, b.String())
	return err
}

func writePrompt(b *strings.Builder, prompt promptView) {
	fmt.Fprintln(b, "Prompt diff")
	if !prompt.Complete {
		if prompt.IncompleteReason == "no baseline selected" {
			fmt.Fprintln(b, "  evidence: no baseline selected")
		} else {
			reason := prompt.IncompleteReason
			if reason == "" {
				reason = "prompt evidence is incomplete"
			}
			fmt.Fprintf(b, "  evidence: incomplete (%s)\n", reason)
		}
		return
	}
	fmt.Fprintln(b, "  evidence: complete")
	fmt.Fprintf(b, "  identical: %s\n", yesNo(prompt.Identical))
	for _, section := range prompt.Sections {
		writeSection(b, section)
	}
	messageLabel := "messages"
	for _, section := range prompt.Sections {
		if section.Name != "instructions" && section.Name != "tools" {
			messageLabel = section.Name
			break
		}
	}
	if prompt.LeadingUnchangedItems != nil {
		fmt.Fprintf(
			b,
			"  leading unchanged %s: %d\n",
			itemLabel(messageLabel), *prompt.LeadingUnchangedItems,
		)
	}
	if prompt.UnchangedPrefixBytes != nil && prompt.RequestBytes != nil {
		share := 0.0
		if *prompt.RequestBytes > 0 {
			share = float64(*prompt.UnchangedPrefixBytes) / float64(*prompt.RequestBytes) * 100
		}
		fmt.Fprintf(
			b,
			"  unchanged prefix bytes: %s of %s (%.1f%%)\n",
			formatCount(int64(*prompt.UnchangedPrefixBytes)),
			formatCount(int64(*prompt.RequestBytes)),
			share,
		)
	}
	if prompt.FirstChanged != "" {
		fmt.Fprintf(b, "  first changed item: %s\n", prompt.FirstChanged)
	}
}

func writeSection(b *strings.Builder, section compare.Section) {
	switch {
	case !section.Present:
		fmt.Fprintf(b, "  %s: absent (%d -> %d)\n", section.Name, section.BaselineCount, section.CurrentCount)
	case !section.Changed:
		fmt.Fprintf(b, "  %s: unchanged (%d -> %d)\n", section.Name, section.BaselineCount, section.CurrentCount)
	default:
		fmt.Fprintf(b, "  %s: changed (%d -> %d)\n", section.Name, section.BaselineCount, section.CurrentCount)
		if section.FirstDifference != "" {
			fmt.Fprintf(b, "    first difference: %s\n", section.FirstDifference)
		}
		var markers []string
		if section.PrefixUnchanged {
			markers = append(markers, "unchanged prefix")
		}
		if section.AppendOnly {
			markers = append(markers, "append-only")
		}
		if section.Reordered {
			markers = append(markers, "reordered")
		}
		if len(markers) > 0 {
			fmt.Fprintf(b, "    markers: %s\n", strings.Join(markers, ", "))
		}
		if section.Detail != "" {
			fmt.Fprintf(b, "    detail: %s\n", section.Detail)
		}
		if section.BaselinePreview != "" {
			fmt.Fprintf(b, "    baseline preview: %s\n", section.BaselinePreview)
		}
		if section.CurrentPreview != "" {
			fmt.Fprintf(b, "    current preview: %s\n", section.CurrentPreview)
		}
	}
}

func formatUsage(view *usageView) string {
	share := "unreported"
	if view.CacheSharePercent != nil {
		share = fmt.Sprintf("%.1f%%", *view.CacheSharePercent)
	} else if view.InputTokens != nil && view.CachedInputTokens != nil {
		share = "n/a"
	}
	return fmt.Sprintf(
		"input %s; cached %s; uncached %s; share %s",
		formatOptionalCount(view.InputTokens),
		formatOptionalCount(view.CachedInputTokens),
		formatOptionalCount(view.UncachedInputTokens),
		share,
	)
}

func formatEstimate(estimate estimateView) string {
	if !estimate.Available {
		if estimate.Reason != "" {
			return "unavailable (" + estimate.Reason + ")"
		}
		return "unavailable"
	}
	tokens := int64(0)
	if estimate.Tokens != nil {
		tokens = *estimate.Tokens
	}
	text := fmt.Sprintf("~%s estimated unchanged-prefix tokens", formatCount(tokens))
	if estimate.SharePercent != nil {
		text += fmt.Sprintf(" (%.1f%% of input)", *estimate.SharePercent)
	}
	if estimate.CachedTokens == nil {
		return text + "; reported cached unreported (estimate, not proof)"
	}
	text += fmt.Sprintf(" vs %s reported cached", formatCount(*estimate.CachedTokens))
	switch estimate.Consistency {
	case "consistent":
		text += "; consistent with the visible prefix (estimate, not proof)"
	case "exceeds_estimate":
		text += "; reported cached exceeds the unchanged-prefix estimate (estimate, not proof)"
	case "reported_zero":
		text += "; reported cached is 0 (estimate, not proof)"
	default:
		text += " (estimate, not proof)"
	}
	return text
}

func selectionLabel(selection string) string {
	switch selection {
	case compare.SelectionSession:
		return "automatic (same session)"
	case compare.SelectionUser:
		return "explicit (--baseline)"
	case compare.SelectionNone:
		return "none"
	default:
		return selection
	}
}

func itemLabel(name string) string {
	switch name {
	case "input":
		return "input items"
	case "messages":
		return "messages"
	default:
		return name
	}
}

func formatCount(value int64) string {
	negative := value < 0
	if negative {
		value = -value
	}
	text := strconv.FormatInt(value, 10)
	for i := len(text) - 3; i > 0; i -= 3 {
		text = text[:i] + "," + text[i:]
	}
	if negative {
		return "-" + text
	}
	return text
}

func formatOptionalCount(value *int64) string {
	if value == nil {
		return "unreported"
	}
	return formatCount(*value)
}

func formatOptionalInt(value *int) string {
	if value == nil {
		return "unreported"
	}
	return strconv.Itoa(*value)
}

func valueOrUnreported(value string) string {
	if value == "" {
		return "unreported"
	}
	return value
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}
