// Package explain builds and renders a read-only explanation of a captured
// exchange: the visible prefix diff against a related baseline, cache-token
// arithmetic, and optional compaction metadata from a Cake session transcript.
package explain

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/travisennis/cake-proxy/internal/cakesession"
	"github.com/travisennis/cake-proxy/internal/capture"
	"github.com/travisennis/cake-proxy/internal/compare"
)

// Options configures one read-only explanation.
type Options struct {
	Target string
	// DataDir is the resolved capture data root for an exchange id target.
	DataDir string
	// DataDirExplicit reports whether -data-dir was supplied on the command
	// line. Combining it with a record path target is an error.
	DataDirExplicit bool
	Baseline        string
	SessionFile     string
	// SessionsDir is the resolved Cake sessions directory used when
	// SessionFile is empty.
	SessionsDir string
	JSON        bool
}

type usageView struct {
	InputTokens         *int64   `json:"input_tokens"`
	CachedInputTokens   *int64   `json:"cached_input_tokens"`
	UncachedInputTokens *int64   `json:"uncached_input_tokens"`
	CacheSharePercent   *float64 `json:"cache_share_percent"`
}

type usageSection struct {
	Current  *usageView `json:"current"`
	Baseline *usageView `json:"baseline"`
}

type promptView struct {
	Complete              bool              `json:"complete"`
	Identical             bool              `json:"identical"`
	IncompleteReason      string            `json:"incomplete_reason,omitempty"`
	Sections              []compare.Section `json:"sections"`
	LeadingUnchangedItems *int              `json:"leading_unchanged_items"`
	UnchangedPrefixBytes  *int              `json:"unchanged_prefix_bytes"`
	RequestBytes          *int              `json:"request_bytes"`
	FirstChanged          string            `json:"first_changed,omitempty"`
}

type baselineView struct {
	ID         string              `json:"id,omitempty"`
	Selection  string              `json:"selection"`
	Candidates []compare.Candidate `json:"candidates"`
}

type estimateView struct {
	Available    bool     `json:"available"`
	Tokens       *int64   `json:"tokens"`
	SharePercent *float64 `json:"share_percent"`
	CachedTokens *int64   `json:"cached_tokens"`
	Consistency  string   `json:"consistency,omitempty"`
	Reason       string   `json:"reason,omitempty"`
}

type cacheView struct {
	Comparable   bool         `json:"comparable"`
	Drop         bool         `json:"drop"`
	DropTokens   *int64       `json:"drop_tokens"`
	CauseUnknown bool         `json:"cause_unknown"`
	Explanation  string       `json:"explanation,omitempty"`
	Estimate     estimateView `json:"estimate"`
}

type compactionView struct {
	Available               bool   `json:"available"`
	Path                    string `json:"path,omitempty"`
	Line                    int    `json:"line,omitempty"`
	ExpectedPath            string `json:"expected_path,omitempty"`
	Timestamp               string `json:"timestamp,omitempty"`
	CheckpointID            string `json:"checkpoint_id,omitempty"`
	Trigger                 string `json:"trigger,omitempty"`
	Cause                   string `json:"cause,omitempty"`
	Strategy                string `json:"strategy,omitempty"`
	RetiredCount            *int   `json:"retired_count,omitempty"`
	RetainedCount           *int   `json:"retained_count,omitempty"`
	EstimatedBeforeTokens   *int64 `json:"estimated_before_tokens,omitempty"`
	EstimatedAfterTokens    *int64 `json:"estimated_after_tokens,omitempty"`
	ElapsedBeforeExchangeMS *int64 `json:"elapsed_before_exchange_ms,omitempty"`
	PostdatesBaseline       *bool  `json:"postdates_baseline,omitempty"`
	Reason                  string `json:"reason,omitempty"`
}

type evidence struct {
	ExchangeID string         `json:"exchange_id"`
	API        string         `json:"api,omitempty"`
	Model      string         `json:"model,omitempty"`
	SessionID  string         `json:"session_id,omitempty"`
	Baseline   baselineView   `json:"baseline"`
	Prompt     promptView     `json:"prompt"`
	Usage      usageSection   `json:"usage"`
	Cache      cacheView      `json:"cache"`
	Compaction compactionView `json:"compaction"`
	Notes      []string       `json:"notes,omitempty"`
}

// Run builds the explanation for opts and writes either text or one JSON
// document to out. It reads local capture files and, when resolved, one Cake
// transcript; it never writes, creates directories, prunes, or uses the network.
func Run(opts Options, out io.Writer) error {
	ev, err := buildEvidence(opts)
	if err != nil {
		return err
	}
	if opts.JSON {
		return writeJSON(out, ev)
	}
	return writeText(out, ev)
}

func buildEvidence(opts Options) (evidence, error) {
	if strings.TrimSpace(opts.Target) == "" {
		return evidence{}, errors.New("exchange id or record path is required")
	}
	isPath := isPathTarget(opts.Target)
	if isPath && opts.DataDirExplicit {
		return evidence{}, errors.New("-data-dir cannot be combined with a record path target")
	}

	var targetPath, candidateDir string
	if isPath {
		targetPath = opts.Target
		candidateDir = filepath.Dir(targetPath)
	} else {
		if opts.DataDir == "" {
			return evidence{}, errors.New("memory-only store (-data-dir \"\") has no records to explain")
		}
		candidateDir = filepath.Join(opts.DataDir, "exchanges")
		targetPath = filepath.Join(candidateDir, opts.Target+".json")
	}

	target, err := capture.ReadExchangeFile(targetPath)
	if err != nil {
		return evidence{}, err
	}

	var explicitBaseline *capture.Exchange
	if opts.Baseline != "" {
		if !validExchangeID(opts.Baseline) {
			return evidence{}, fmt.Errorf("baseline id %q is not a valid exchange id", opts.Baseline)
		}
		record, err := capture.ReadExchangeFile(filepath.Join(candidateDir, opts.Baseline+".json"))
		if err != nil {
			return evidence{}, fmt.Errorf("read baseline %q: %w", opts.Baseline, err)
		}
		explicitBaseline = &record
	}

	candidates, err := capture.ReadExchangeDir(candidateDir)
	if err != nil {
		return evidence{}, err
	}
	if explicitBaseline != nil {
		found := false
		for i := range candidates {
			if candidates[i].ID == explicitBaseline.ID {
				found = true
				break
			}
		}
		if !found {
			candidates = append(candidates, *explicitBaseline)
		}
	}

	result, err := compare.Build(target, candidates, opts.Baseline)
	if err != nil {
		if errors.Is(err, compare.ErrBaseline) {
			return evidence{}, fmt.Errorf(
				"baseline %q is not an eligible earlier exchange for %s",
				opts.Baseline, target.ID,
			)
		}
		return evidence{}, err
	}

	baselineRecord := explicitBaseline
	if baselineRecord == nil && result.BaselineID != "" {
		for i := range candidates {
			if candidates[i].ID == result.BaselineID {
				record := candidates[i]
				baselineRecord = &record
				break
			}
		}
	}
	if result.BaselineID != "" && baselineRecord == nil {
		return evidence{}, fmt.Errorf(
			"baseline %q was selected but its record could not be loaded",
			result.BaselineID,
		)
	}

	incompleteReason := ""
	if result.BaselineID == "" {
		incompleteReason = "no baseline selected"
	} else {
		incompleteReason = compare.PromptIncompleteReason(target, *baselineRecord)
		if incompleteReason == "" && !result.Prompt.Complete {
			incompleteReason = "prompt evidence is incomplete"
		}
	}
	promptComplete := incompleteReason == ""
	var prefix compare.Prefix
	if promptComplete {
		prefix = compare.AnalyzePrefix(target, *baselineRecord, result.Prompt)
		if !prefix.Complete {
			promptComplete = false
			incompleteReason = prefix.Reason
			if incompleteReason == "" {
				incompleteReason = "prompt evidence is incomplete"
			}
		}
	} else {
		prefix = compare.Prefix{Reason: incompleteReason}
	}

	var inputTokens *int64
	if target.Usage != nil {
		inputTokens = target.Usage.InputTokens
	}
	estimate := compare.EstimatePrefix(prefix, inputTokens)
	estimateView := buildEstimateView(estimate, target.Usage)

	currentUsage := usageFor(target.Usage)
	var baselineUsage *usageView
	if baselineRecord != nil {
		baselineUsage = usageFor(baselineRecord.Usage)
	}

	explanation := result.Cache.Explanation
	if result.BaselineID != "" && !promptComplete && result.Cache.Drop {
		explanation = fmt.Sprintf(
			"Reported cached input dropped by %d tokens. Request evidence is incomplete, so the cause is unknown.",
			result.Cache.DropTokens,
		)
	}

	prompt := promptView{
		Complete:         promptComplete,
		Identical:        promptComplete && result.Prompt.Identical,
		IncompleteReason: incompleteReason,
		Sections:         []compare.Section{},
	}
	if promptComplete {
		prompt.Sections = result.Prompt.Sections
		if prompt.Sections == nil {
			prompt.Sections = []compare.Section{}
		}
		leading := prefix.LeadingItems
		prefixBytes := prefix.Bytes
		requestBytes := prefix.RequestBytes
		prompt.LeadingUnchangedItems = &leading
		prompt.UnchangedPrefixBytes = &prefixBytes
		prompt.RequestBytes = &requestBytes
		prompt.FirstChanged = prefix.FirstChanged
	}

	cache := cacheView{
		Comparable:   result.Cache.Comparable,
		Drop:         result.Cache.Drop,
		CauseUnknown: result.Cache.CauseUnknown,
		Explanation:  explanation,
		Estimate:     estimateView,
	}
	if result.Cache.Drop {
		drop := result.Cache.DropTokens
		cache.DropTokens = &drop
	}

	candidatesView := result.Candidates
	if candidatesView == nil {
		candidatesView = []compare.Candidate{}
	}
	baseline := baselineView{
		ID:         result.BaselineID,
		Selection:  result.Selection,
		Candidates: candidatesView,
	}

	notes := append([]string(nil), result.Notes...)
	if result.BaselineID != "" && !promptComplete && result.Prompt.Complete && incompleteReason != "" {
		notes = append(notes, "Prompt evidence is incomplete: "+incompleteReason+".")
	}

	return evidence{
		ExchangeID: target.ID,
		API:        target.API,
		Model:      target.Model,
		SessionID:  result.Session,
		Baseline:   baseline,
		Prompt:     prompt,
		Usage: usageSection{
			Current:  currentUsage,
			Baseline: baselineUsage,
		},
		Cache:      cache,
		Compaction: buildCompaction(opts, result.Session, target, baselineRecord),
		Notes:      notes,
	}, nil
}

func isPathTarget(target string) bool {
	if filepath.IsAbs(target) {
		return true
	}
	if strings.ContainsAny(target, `/\`) {
		return true
	}
	return strings.HasSuffix(strings.ToLower(target), ".json")
}

func validExchangeID(id string) bool {
	return id != "" && id != "." && id != ".." &&
		!strings.ContainsAny(id, `/\`) && filepath.Base(id) == id
}

func usageFor(usage *capture.Usage) *usageView {
	view := &usageView{}
	if usage == nil {
		return view
	}
	if usage.InputTokens != nil {
		value := *usage.InputTokens
		view.InputTokens = &value
	}
	if usage.CachedInputTokens != nil {
		value := *usage.CachedInputTokens
		view.CachedInputTokens = &value
	}
	if view.InputTokens != nil && view.CachedInputTokens != nil {
		uncached := *view.InputTokens - *view.CachedInputTokens
		view.UncachedInputTokens = &uncached
		if *view.InputTokens > 0 {
			share := round1(float64(*view.CachedInputTokens) / float64(*view.InputTokens) * 100)
			view.CacheSharePercent = &share
		}
	}
	return view
}

func buildEstimateView(estimate compare.PrefixEstimate, usage *capture.Usage) estimateView {
	view := estimateView{
		Available: estimate.Available,
		Reason:    estimate.Reason,
	}
	if cached, reported := compare.CachedCount(usage); reported {
		value := cached
		view.CachedTokens = &value
	}
	if !estimate.Available {
		return view
	}
	view.Tokens = estimate.Tokens
	if estimate.SharePercent != nil {
		share := round1(*estimate.SharePercent)
		view.SharePercent = &share
	}
	switch {
	case view.CachedTokens == nil:
		view.Consistency = "unreported"
	case *view.CachedTokens == 0:
		view.Consistency = "reported_zero"
	case estimate.Tokens != nil && *view.CachedTokens <= *estimate.Tokens:
		view.Consistency = "consistent"
	default:
		view.Consistency = "exceeds_estimate"
	}
	return view
}

func buildCompaction(
	opts Options,
	sessionID string,
	target capture.Exchange,
	baseline *capture.Exchange,
) compactionView {
	view := compactionView{}
	var transcriptPath string
	switch {
	case opts.SessionFile != "":
		transcriptPath = opts.SessionFile
		view.ExpectedPath = transcriptPath
	case sessionID == "":
		view.ExpectedPath = filepath.Join(opts.SessionsDir, "<session>.jsonl")
		view.Reason = "no session id in request headers"
		return view
	case !validSessionFilename(sessionID):
		view.ExpectedPath = filepath.Join(opts.SessionsDir, "<invalid-session>.jsonl")
		view.Reason = "session id is not a safe filename"
		return view
	case opts.SessionsDir == "":
		view.ExpectedPath = filepath.Join("<cake-data-dir>", "sessions", sessionID+".jsonl")
		view.Reason = "Cake sessions directory is unavailable"
		return view
	default:
		transcriptPath = filepath.Join(opts.SessionsDir, sessionID+".jsonl")
		view.ExpectedPath = transcriptPath
	}

	checkpoint, err := cakesession.Find(transcriptPath, sessionID, target.StartedAt)
	if err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			view.Reason = "transcript not found"
		case errors.Is(err, cakesession.ErrNotFound):
			view.Reason = "no committed compaction checkpoint at or before the exchange"
		default:
			view.Reason = "transcript unreadable: " + err.Error()
		}
		return view
	}

	view.Available = true
	view.Path = checkpoint.Path
	view.Line = checkpoint.Line
	view.Timestamp = checkpoint.Timestamp.UTC().Format(time.RFC3339Nano)
	view.CheckpointID = checkpoint.CheckpointID
	view.Trigger = checkpoint.Trigger
	view.Cause = checkpoint.Cause
	view.Strategy = checkpoint.Strategy
	view.RetiredCount = checkpoint.RetiredCount
	view.RetainedCount = checkpoint.RetainedCount
	view.EstimatedBeforeTokens = checkpoint.EstimatedBeforeTokens
	view.EstimatedAfterTokens = checkpoint.EstimatedAfterTokens
	elapsed := target.StartedAt.Sub(checkpoint.Timestamp).Milliseconds()
	if elapsed < 0 {
		elapsed = 0
	}
	view.ElapsedBeforeExchangeMS = &elapsed
	if baseline != nil {
		postdates := checkpoint.Timestamp.After(baseline.StartedAt)
		view.PostdatesBaseline = &postdates
	}
	return view
}

func validSessionFilename(id string) bool {
	if id == "" || id == "." || id == ".." {
		return false
	}
	if strings.ContainsAny(id, `/\`) || strings.ContainsRune(id, 0) {
		return false
	}
	return filepath.Base(id) == id
}

func round1(value float64) float64 {
	return math.Round(value*10) / 10
}

func writeJSON(out io.Writer, ev evidence) error {
	encoder := json.NewEncoder(out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	return encoder.Encode(ev)
}
