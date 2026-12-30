package explain

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/travisennis/cake-proxy/internal/capture"
	"github.com/travisennis/cake-proxy/internal/compare"
)

func count(value int64) *int64 {
	return &value
}

func usageWith(input, cached *int64) *capture.Usage {
	return &capture.Usage{InputTokens: input, CachedInputTokens: cached}
}

func simpleBody(content string) string {
	data, err := json.Marshal(map[string]any{
		"model": "test-model",
		"messages": []any{
			map[string]any{"role": "user", "content": content},
		},
	})
	if err != nil {
		panic(err)
	}
	return string(data)
}

func estimateBody(lastMessage string) string {
	data, err := json.Marshal(map[string]any{
		"model":        "test-model",
		"instructions": "You are a careful assistant.",
		"temperature":  0,
		"tools": []any{
			map[string]any{
				"type":        "function",
				"name":        "read_file",
				"description": "Read a file from disk",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{"type": "string"},
					},
					"required": []any{"path"},
				},
			},
		},
		"messages": []any{
			map[string]any{"role": "user", "content": strings.Repeat("x", 400)},
			map[string]any{"role": "assistant", "content": strings.Repeat("y", 400)},
			map[string]any{"role": "user", "content": strings.Repeat("z", 400)},
			map[string]any{"role": "assistant", "content": strings.Repeat("w", 400)},
			map[string]any{"role": "user", "content": lastMessage},
		},
	})
	if err != nil {
		panic(err)
	}
	return string(data)
}

func exchangeRecord(id string, at time.Time, session, body string, usage *capture.Usage) capture.Exchange {
	headers := map[string][]string{}
	if session != "" {
		headers["X-Opencode-Session"] = []string{session}
	}
	return capture.Exchange{
		ID:             id,
		StartedAt:      at,
		CompletedAt:    at.Add(time.Second),
		State:          capture.StateComplete,
		Method:         "POST",
		Path:           "/v1/chat/completions",
		UpstreamURL:    "https://api.test/v1/chat/completions",
		API:            "chat_completions",
		Status:         200,
		Model:          "test-model",
		RequestHeaders: headers,
		RequestBody:    capture.FromBytes([]byte(body)),
		Usage:          usage,
	}
}

func writeExchangeFile(t *testing.T, path string, record capture.Exchange) {
	t.Helper()
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeTranscriptFile(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func compactionEndLine(sessionID, checkpointID string, at time.Time, status string) string {
	return fmt.Sprintf(
		`{"type":"compaction_end","session_id":%q,"task_id":"task-1","checkpoint_id":%q,"timestamp":%q,"status":%q,"trigger":"threshold","cause":"mid_task","strategy":"continuation","retired_count":524,"retained_count":2,"estimated_before_tokens":324380,"estimated_after_tokens":23740,"elapsed_ms":23044}`,
		sessionID, checkpointID, at.Format(time.RFC3339Nano), status,
	)
}

type postCompactionFixture struct {
	root           string
	exchangesDir   string
	sessionsDir    string
	targetPath     string
	transcriptPath string
	targetID       string
	baselineID     string
	sessionID      string
	target         capture.Exchange
	baseline       capture.Exchange
	compactionLine int
}

func newPostCompactionFixture(t *testing.T) postCompactionFixture {
	t.Helper()
	root := t.TempDir()
	exchangesDir := filepath.Join(root, "exchanges")
	sessionsDir := filepath.Join(root, "sessions")
	targetID := "20261228T193621.114Z-5ffa4098"
	baselineID := "20261228T193521.000Z-baseline"
	sessionID := "37ec1259-c1eb-4b6b-b7ad-71b258083132"
	targetTime := time.Date(2026, 12, 28, 19, 36, 21, 114000000, time.UTC)
	baselineTime := targetTime.Add(-5 * time.Minute)

	target := exchangeRecord(
		targetID, targetTime, sessionID,
		estimateBody(strings.Repeat("n", 152)),
		&capture.Usage{
			InputTokens:       count(10000),
			CachedInputTokens: count(8960),
			OutputTokens:      count(500),
		},
	)
	baseline := exchangeRecord(
		baselineID, baselineTime, sessionID,
		estimateBody("old checkpointed message"),
		&capture.Usage{
			InputTokens:       count(10000),
			CachedInputTokens: count(10000),
			OutputTokens:      count(400),
		},
	)
	targetPath := filepath.Join(exchangesDir, targetID+".json")
	writeExchangeFile(t, targetPath, target)
	writeExchangeFile(t, filepath.Join(exchangesDir, baselineID+".json"), baseline)

	summary := fmt.Sprintf(
		`{"type":"compaction","session_id":%q,"checkpoint_id":"cp-1","timestamp":%q,"trigger":"threshold","cause":"mid_task","strategy":"continuation","estimated_input":{"before_tokens":324380,"after_tokens":23740,"basis":"measured_usage"},"retained":[{"type":"message"},{"type":"message"}],"summary":"SECRET CHECKPOINT SUMMARY"}`,
		sessionID, targetTime.Add(-100*time.Millisecond).Format(time.RFC3339Nano),
	)
	lines := []string{
		fmt.Sprintf(`{"type":"session_meta","session_id":%q}`, sessionID),
		fmt.Sprintf(
			`{"type":"compaction_start","session_id":%q,"checkpoint_id":"cp-1","timestamp":%q}`,
			sessionID, targetTime.Add(-2*time.Second).Format(time.RFC3339Nano),
		),
		summary,
		`not json`,
		compactionEndLine(sessionID, "cp-1", targetTime.Add(-90*time.Millisecond), "committed"),
		compactionEndLine(sessionID, "cp-2", targetTime.Add(time.Second), "committed"),
	}
	transcriptPath := filepath.Join(sessionsDir, sessionID+".jsonl")
	writeTranscriptFile(t, transcriptPath, lines...)

	return postCompactionFixture{
		root:           root,
		exchangesDir:   exchangesDir,
		sessionsDir:    sessionsDir,
		targetPath:     targetPath,
		transcriptPath: transcriptPath,
		targetID:       targetID,
		baselineID:     baselineID,
		sessionID:      sessionID,
		target:         target,
		baseline:       baseline,
		compactionLine: 5,
	}
}

func TestExplainPostCompactionMissTextAndJSON(t *testing.T) {
	fixture := newPostCompactionFixture(t)

	var text bytes.Buffer
	err := Run(Options{
		Target:      fixture.targetID,
		DataDir:     fixture.root,
		SessionsDir: fixture.sessionsDir,
	}, &text)
	if err != nil {
		t.Fatal(err)
	}
	output := text.String()
	for _, want := range []string{
		"Exchange " + fixture.targetID,
		"session: " + fixture.sessionID,
		"id: " + fixture.baselineID,
		"selection: automatic (same session)",
		"evidence: complete",
		"identical: no",
		"instructions: unchanged (1 -> 1)",
		"tools: unchanged (1 -> 1)",
		"messages: changed (5 -> 5)",
		"first difference: messages[4]",
		"leading unchanged messages: 4",
		"unchanged prefix bytes: 2,001 of 2,182 (91.7%)",
		"first changed item: messages[4]",
		"input 10,000; cached 8,960; uncached 1,040; share 89.6%",
		"input 10,000; cached 10,000; uncached 0; share 100.0%",
		"drop: 1,040 fewer cached input tokens",
		"~9,170 estimated unchanged-prefix tokens (91.7% of input) vs 8,960 reported cached",
		"consistent with the visible prefix (estimate, not proof)",
		"cause unknown: yes",
		"compaction: available",
		fmt.Sprintf("path: %s:%d", fixture.transcriptPath, fixture.compactionLine),
		"checkpoint id: cp-1",
		"trigger: threshold; cause: mid_task; strategy: continuation",
		"retired: 524; retained: 2",
		"estimated tokens: 324,380 -> 23,740",
		"elapsed before exchange: 90ms",
		"postdates baseline: yes",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("text output missing %q:\n%s", want, output)
		}
	}
	for _, forbidden := range []string{
		"SECRET CHECKPOINT SUMMARY",
		string(fixture.target.RequestBody.JSON),
		string(fixture.baseline.RequestBody.JSON),
	} {
		if strings.Contains(output, forbidden) {
			t.Errorf("text output leaked %q:\n%s", forbidden, output)
		}
	}

	var jsonOutput bytes.Buffer
	err = Run(Options{
		Target:      fixture.targetID,
		DataDir:     fixture.root,
		SessionsDir: fixture.sessionsDir,
		JSON:        true,
	}, &jsonOutput)
	if err != nil {
		t.Fatal(err)
	}
	var ev evidence
	if err := json.Unmarshal(jsonOutput.Bytes(), &ev); err != nil {
		t.Fatal(err)
	}
	if ev.ExchangeID != fixture.targetID || ev.SessionID != fixture.sessionID {
		t.Fatalf("identity = %#v", ev)
	}
	if ev.Baseline.ID != fixture.baselineID || ev.Baseline.Selection != compare.SelectionSession {
		t.Fatalf("baseline = %#v", ev.Baseline)
	}
	if !ev.Prompt.Complete || ev.Prompt.Identical || ev.Prompt.IncompleteReason != "" {
		t.Fatalf("prompt = %#v", ev.Prompt)
	}
	if len(ev.Prompt.Sections) != 3 || !ev.Prompt.Sections[2].Changed ||
		ev.Prompt.Sections[2].FirstDifference != "messages[4]" {
		t.Fatalf("sections = %#v", ev.Prompt.Sections)
	}
	if ev.Prompt.LeadingUnchangedItems == nil || *ev.Prompt.LeadingUnchangedItems != 4 ||
		ev.Prompt.UnchangedPrefixBytes == nil || *ev.Prompt.UnchangedPrefixBytes != 2001 ||
		ev.Prompt.RequestBytes == nil || *ev.Prompt.RequestBytes != 2182 ||
		ev.Prompt.FirstChanged != "messages[4]" {
		t.Fatalf("prefix = %#v", ev.Prompt)
	}
	if ev.Usage.Current == nil || ev.Usage.Current.InputTokens == nil || *ev.Usage.Current.InputTokens != 10000 ||
		ev.Usage.Current.CachedInputTokens == nil || *ev.Usage.Current.CachedInputTokens != 8960 ||
		ev.Usage.Current.UncachedInputTokens == nil || *ev.Usage.Current.UncachedInputTokens != 1040 ||
		ev.Usage.Current.CacheSharePercent == nil || *ev.Usage.Current.CacheSharePercent != 89.6 {
		t.Fatalf("current usage = %#v", ev.Usage.Current)
	}
	if ev.Usage.Baseline == nil || ev.Usage.Baseline.CachedInputTokens == nil ||
		*ev.Usage.Baseline.CachedInputTokens != 10000 ||
		ev.Usage.Baseline.CacheSharePercent == nil || *ev.Usage.Baseline.CacheSharePercent != 100 {
		t.Fatalf("baseline usage = %#v", ev.Usage.Baseline)
	}
	if !ev.Cache.Comparable || !ev.Cache.Drop || ev.Cache.DropTokens == nil || *ev.Cache.DropTokens != 1040 ||
		!ev.Cache.CauseUnknown || !strings.Contains(ev.Cache.Explanation, "possible explanation") {
		t.Fatalf("cache = %#v", ev.Cache)
	}
	if !ev.Cache.Estimate.Available || ev.Cache.Estimate.Tokens == nil || *ev.Cache.Estimate.Tokens != 9170 ||
		ev.Cache.Estimate.SharePercent == nil || *ev.Cache.Estimate.SharePercent != 91.7 ||
		ev.Cache.Estimate.CachedTokens == nil || *ev.Cache.Estimate.CachedTokens != 8960 ||
		ev.Cache.Estimate.Consistency != "consistent" {
		t.Fatalf("estimate = %#v", ev.Cache.Estimate)
	}
	if !ev.Compaction.Available || ev.Compaction.Path != fixture.transcriptPath ||
		ev.Compaction.Line != fixture.compactionLine || ev.Compaction.CheckpointID != "cp-1" ||
		ev.Compaction.Trigger != "threshold" || ev.Compaction.Cause != "mid_task" ||
		ev.Compaction.Strategy != "continuation" ||
		ev.Compaction.RetiredCount == nil || *ev.Compaction.RetiredCount != 524 ||
		ev.Compaction.RetainedCount == nil || *ev.Compaction.RetainedCount != 2 ||
		ev.Compaction.EstimatedBeforeTokens == nil || *ev.Compaction.EstimatedBeforeTokens != 324380 ||
		ev.Compaction.EstimatedAfterTokens == nil || *ev.Compaction.EstimatedAfterTokens != 23740 ||
		ev.Compaction.ElapsedBeforeExchangeMS == nil || *ev.Compaction.ElapsedBeforeExchangeMS != 90 ||
		ev.Compaction.PostdatesBaseline == nil || !*ev.Compaction.PostdatesBaseline {
		t.Fatalf("compaction = %#v", ev.Compaction)
	}
	rawJSON := jsonOutput.String()
	for _, forbidden := range []string{
		"SECRET CHECKPOINT SUMMARY",
		`"request_body"`,
		`"response_body"`,
		string(fixture.target.RequestBody.JSON),
	} {
		if strings.Contains(rawJSON, forbidden) {
			t.Errorf("JSON output leaked %q:\n%s", forbidden, rawJSON)
		}
	}
}

func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	snapshot := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			snapshot[relative+string(filepath.Separator)] = "dir"
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		snapshot[relative] = fmt.Sprintf("%s:%d:%x", info.Mode(), len(data), sum)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestExplainIsReadOnlyAndNeverPrunes(t *testing.T) {
	fixture := newPostCompactionFixture(t)
	for i := 0; i < 205; i++ {
		id := fmt.Sprintf("extra-%03d", i)
		record := exchangeRecord(
			id,
			fixture.target.StartedAt.Add(-time.Hour-time.Duration(i)*time.Minute),
			"",
			simpleBody("extra"),
			usageWith(count(100), count(50)),
		)
		writeExchangeFile(t, filepath.Join(fixture.exchangesDir, id+".json"), record)
	}
	before := snapshotTree(t, fixture.root)
	if len(before) <= 200 {
		t.Fatalf("fixture has %d entries; need more than default keep", len(before))
	}

	var out bytes.Buffer
	if err := Run(Options{
		Target:      fixture.targetID,
		DataDir:     fixture.root,
		SessionsDir: fixture.sessionsDir,
	}, &out); err != nil {
		t.Fatal(err)
	}
	after := snapshotTree(t, fixture.root)
	if len(before) != len(after) {
		t.Fatalf("tree changed: before %d after %d", len(before), len(after))
	}
	for path, state := range before {
		if after[path] != state {
			t.Fatalf("file changed: %s\nbefore %s\nafter  %s", path, state, after[path])
		}
	}

	missingRoot := filepath.Join(t.TempDir(), "absent")
	var missingOut bytes.Buffer
	err := Run(Options{
		Target:      "missing",
		DataDir:     missingRoot,
		SessionsDir: fixture.sessionsDir,
	}, &missingOut)
	if err == nil {
		t.Fatal("missing data dir unexpectedly succeeded")
	}
	if _, statErr := os.Stat(missingRoot); !os.IsNotExist(statErr) {
		t.Fatalf("missing data dir was created: %v", statErr)
	}

	var pathOut bytes.Buffer
	err = Run(Options{
		Target:          fixture.targetPath,
		DataDir:         fixture.root,
		DataDirExplicit: true,
		SessionsDir:     fixture.sessionsDir,
	}, &pathOut)
	if err == nil || !strings.Contains(err.Error(), "-data-dir") {
		t.Fatalf("path target with data dir error = %v", err)
	}

	var memoryOut bytes.Buffer
	err = Run(Options{
		Target:          fixture.targetID,
		DataDir:         "",
		DataDirExplicit: true,
		SessionsDir:     fixture.sessionsDir,
	}, &memoryOut)
	if err == nil || !strings.Contains(err.Error(), "memory-only") {
		t.Fatalf("memory-only error = %v", err)
	}
}

func TestExplainPathTargetAndBaselineResolution(t *testing.T) {
	dir := t.TempDir()
	sessionsDir := filepath.Join(t.TempDir(), "sessions")
	baseTime := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	base := exchangeRecord("base", baseTime, "", simpleBody("old"), usageWith(count(1000), count(800)))
	target := exchangeRecord("target", baseTime.Add(5*time.Minute), "", simpleBody("new"), usageWith(count(1000), count(400)))
	wrongModel := exchangeRecord("wrong-model", baseTime.Add(2*time.Minute), "", simpleBody("old"), usageWith(count(1000), count(800)))
	wrongModel.Model = "other-model"
	later := exchangeRecord("later", baseTime.Add(6*time.Minute), "", simpleBody("new"), usageWith(count(1000), count(400)))
	targetPath := filepath.Join(dir, "target.json")
	writeExchangeFile(t, targetPath, target)
	writeExchangeFile(t, filepath.Join(dir, "base.json"), base)
	writeExchangeFile(t, filepath.Join(dir, "wrong-model.json"), wrongModel)
	writeExchangeFile(t, filepath.Join(dir, "later.json"), later)

	var noBaseline bytes.Buffer
	if err := Run(Options{Target: targetPath, SessionsDir: sessionsDir}, &noBaseline); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"selection: none",
		"id: none",
		"candidates:",
		"base  state=complete  same_session=no",
		"evidence: no baseline selected",
		"drop: none",
		"estimate: unavailable (no baseline selected)",
		"compaction: unavailable",
		"expected transcript: " + filepath.Join(sessionsDir, "<session>.jsonl"),
		"reason: no session id in request headers",
	} {
		if !strings.Contains(noBaseline.String(), want) {
			t.Errorf("no-baseline text missing %q:\n%s", want, noBaseline.String())
		}
	}
	if strings.Contains(noBaseline.String(), "wrong-model") || strings.Contains(noBaseline.String(), "later") {
		t.Errorf("ineligible candidates listed:\n%s", noBaseline.String())
	}

	var explicit bytes.Buffer
	if err := Run(Options{
		Target:      targetPath,
		Baseline:    "base",
		SessionsDir: sessionsDir,
	}, &explicit); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"id: base",
		"selection: explicit (--baseline)",
		"evidence: complete",
		"drop: 400 fewer cached input tokens",
	} {
		if !strings.Contains(explicit.String(), want) {
			t.Errorf("explicit baseline text missing %q:\n%s", want, explicit.String())
		}
	}

	for _, tc := range []struct {
		name     string
		baseline string
		want     string
	}{
		{"missing", "missing", `baseline "missing"`},
		{"ineligible", "wrong-model", "not an eligible earlier exchange"},
		{"unsafe", "../escape", "not a valid exchange id"},
		{"later", "later", "not an eligible earlier exchange"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := Run(Options{
				Target:      targetPath,
				Baseline:    tc.baseline,
				SessionsDir: sessionsDir,
			}, &out)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}

	t.Run("automatic session from parent directory", func(t *testing.T) {
		dir := t.TempDir()
		sessionsDir := filepath.Join(t.TempDir(), "sessions")
		sessionID := "session-path"
		baseTime := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
		base := exchangeRecord("base", baseTime, sessionID, simpleBody("old"), usageWith(count(1000), count(800)))
		target := exchangeRecord("target", baseTime.Add(time.Minute), sessionID, simpleBody("new"), usageWith(count(1000), count(400)))
		targetPath := filepath.Join(dir, "target.json")
		writeExchangeFile(t, targetPath, target)
		writeExchangeFile(t, filepath.Join(dir, "base.json"), base)

		var out bytes.Buffer
		if err := Run(Options{Target: targetPath, SessionsDir: sessionsDir, JSON: true}, &out); err != nil {
			t.Fatal(err)
		}
		var ev evidence
		if err := json.Unmarshal(out.Bytes(), &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Baseline.ID != "base" || ev.Baseline.Selection != compare.SelectionSession {
			t.Fatalf("baseline = %#v", ev.Baseline)
		}
	})
}

func TestExplainRendersAppendOnlyMarkers(t *testing.T) {
	dir := t.TempDir()
	sessionsDir := filepath.Join(t.TempDir(), "sessions")
	baseTime := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	baselineBody := `{"model":"test-model","messages":[{"role":"user","content":"same"}]}`
	targetBody := `{"model":"test-model","messages":[{"role":"user","content":"same"},{"role":"assistant","content":"added"}]}`
	writeExchangeFile(t, filepath.Join(dir, "base.json"),
		exchangeRecord("base", baseTime, "", baselineBody, usageWith(count(100), count(50))))
	writeExchangeFile(t, filepath.Join(dir, "target.json"),
		exchangeRecord("target", baseTime.Add(time.Minute), "", targetBody, usageWith(count(100), count(50))))

	var out bytes.Buffer
	if err := Run(Options{
		Target: filepath.Join(dir, "target.json"), Baseline: "base", SessionsDir: sessionsDir,
	}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"messages: changed (1 -> 2)",
		"markers: unchanged prefix, append-only",
		"first difference: messages[1]",
		"leading unchanged messages: 1",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("text missing %q:\n%s", want, out.String())
		}
	}
}

func TestExplainCachePresenceAndMissingTelemetry(t *testing.T) {
	newStore := func(t *testing.T) (string, string, string) {
		t.Helper()
		root := t.TempDir()
		exchangesDir := filepath.Join(root, "exchanges")
		sessionsDir := filepath.Join(t.TempDir(), "sessions")
		baseTime := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
		target := exchangeRecord(
			"target", baseTime.Add(time.Minute), "",
			simpleBody("same"), usageWith(count(1000), count(0)),
		)
		baseline := exchangeRecord(
			"base", baseTime, "",
			simpleBody("same"), usageWith(count(1000), count(1000)),
		)
		writeExchangeFile(t, filepath.Join(exchangesDir, "target.json"), target)
		writeExchangeFile(t, filepath.Join(exchangesDir, "base.json"), baseline)
		return root, exchangesDir, sessionsDir
	}

	t.Run("explicit zero", func(t *testing.T) {
		root, _, sessionsDir := newStore(t)
		var text bytes.Buffer
		if err := Run(Options{
			Target: "target", DataDir: root, Baseline: "base", SessionsDir: sessionsDir,
		}, &text); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"input 1,000; cached 0; uncached 1,000; share 0.0%",
			"drop: 1,000 fewer cached input tokens",
			"~1,000 estimated unchanged-prefix tokens",
			"reported cached is 0",
			"cause unknown: yes",
		} {
			if !strings.Contains(text.String(), want) {
				t.Errorf("text missing %q:\n%s", want, text.String())
			}
		}
		var jsonOutput bytes.Buffer
		if err := Run(Options{
			Target: "target", DataDir: root, Baseline: "base", SessionsDir: sessionsDir, JSON: true,
		}, &jsonOutput); err != nil {
			t.Fatal(err)
		}
		var ev evidence
		if err := json.Unmarshal(jsonOutput.Bytes(), &ev); err != nil {
			t.Fatal(err)
		}
		current := ev.Usage.Current
		if current == nil || current.CachedInputTokens == nil || *current.CachedInputTokens != 0 ||
			current.InputTokens == nil || *current.InputTokens != 1000 ||
			current.UncachedInputTokens == nil || *current.UncachedInputTokens != 1000 ||
			current.CacheSharePercent == nil || *current.CacheSharePercent != 0 {
			t.Fatalf("usage = %#v", current)
		}
		if !ev.Cache.Drop || ev.Cache.DropTokens == nil || *ev.Cache.DropTokens != 1000 ||
			!ev.Cache.CauseUnknown ||
			!strings.Contains(ev.Cache.Explanation, "identical") ||
			!strings.Contains(ev.Cache.Explanation, "cause is unknown") {
			t.Fatalf("cache = %#v", ev.Cache)
		}
		if !ev.Cache.Estimate.Available || ev.Cache.Estimate.Tokens == nil || *ev.Cache.Estimate.Tokens != 1000 ||
			ev.Cache.Estimate.CachedTokens == nil || *ev.Cache.Estimate.CachedTokens != 0 ||
			ev.Cache.Estimate.Consistency != "reported_zero" {
			t.Fatalf("estimate = %#v", ev.Cache.Estimate)
		}
	})

	t.Run("unreported cache", func(t *testing.T) {
		root := t.TempDir()
		exchangesDir := filepath.Join(root, "exchanges")
		sessionsDir := filepath.Join(t.TempDir(), "sessions")
		baseTime := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
		writeExchangeFile(t, filepath.Join(exchangesDir, "target.json"),
			exchangeRecord("target", baseTime.Add(time.Minute), "", simpleBody("same"), usageWith(count(1000), nil)))
		writeExchangeFile(t, filepath.Join(exchangesDir, "base.json"),
			exchangeRecord("base", baseTime, "", simpleBody("same"), usageWith(count(1000), count(1000))))

		var text bytes.Buffer
		if err := Run(Options{
			Target: "target", DataDir: root, Baseline: "base", SessionsDir: sessionsDir,
		}, &text); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"cached unreported",
			"drop: none",
			"reported cached unreported",
			"cause unknown: no",
		} {
			if !strings.Contains(text.String(), want) {
				t.Errorf("text missing %q:\n%s", want, text.String())
			}
		}
		var jsonOutput bytes.Buffer
		if err := Run(Options{
			Target: "target", DataDir: root, Baseline: "base", SessionsDir: sessionsDir, JSON: true,
		}, &jsonOutput); err != nil {
			t.Fatal(err)
		}
		var ev evidence
		if err := json.Unmarshal(jsonOutput.Bytes(), &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Usage.Current.CachedInputTokens != nil || ev.Usage.Current.UncachedInputTokens != nil ||
			ev.Usage.Current.CacheSharePercent != nil {
			t.Fatalf("unreported cache became a value: %#v", ev.Usage.Current)
		}
		if ev.Cache.Drop || ev.Cache.Comparable || ev.Cache.DropTokens != nil ||
			!strings.Contains(ev.Cache.Explanation, "did not report a cache count") {
			t.Fatalf("cache = %#v", ev.Cache)
		}
		if !ev.Cache.Estimate.Available || ev.Cache.Estimate.CachedTokens != nil ||
			ev.Cache.Estimate.Consistency != "unreported" {
			t.Fatalf("estimate = %#v", ev.Cache.Estimate)
		}
		if strings.Contains(jsonOutput.String(), `"cached_input_tokens": 0`) {
			t.Fatalf("unreported cache serialized as zero:\n%s", jsonOutput.String())
		}
	})

	t.Run("unreported input tokens", func(t *testing.T) {
		root := t.TempDir()
		exchangesDir := filepath.Join(root, "exchanges")
		sessionsDir := filepath.Join(t.TempDir(), "sessions")
		baseTime := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
		writeExchangeFile(t, filepath.Join(exchangesDir, "target.json"),
			exchangeRecord("target", baseTime.Add(time.Minute), "", simpleBody("same"), usageWith(nil, count(500))))
		writeExchangeFile(t, filepath.Join(exchangesDir, "base.json"),
			exchangeRecord("base", baseTime, "", simpleBody("same"), usageWith(count(1000), count(500))))

		var text bytes.Buffer
		if err := Run(Options{
			Target: "target", DataDir: root, Baseline: "base", SessionsDir: sessionsDir,
		}, &text); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"input unreported; cached 500; uncached unreported; share unreported",
			"estimate: unavailable (input tokens unreported)",
		} {
			if !strings.Contains(text.String(), want) {
				t.Errorf("text missing %q:\n%s", want, text.String())
			}
		}
		var jsonOutput bytes.Buffer
		if err := Run(Options{
			Target: "target", DataDir: root, Baseline: "base", SessionsDir: sessionsDir, JSON: true,
		}, &jsonOutput); err != nil {
			t.Fatal(err)
		}
		var ev evidence
		if err := json.Unmarshal(jsonOutput.Bytes(), &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Usage.Current.InputTokens != nil || ev.Cache.Estimate.Available ||
			!strings.Contains(ev.Cache.Estimate.Reason, "input tokens unreported") {
			t.Fatalf("ev = %#v", ev)
		}
	})

	t.Run("zero input tokens", func(t *testing.T) {
		root := t.TempDir()
		exchangesDir := filepath.Join(root, "exchanges")
		sessionsDir := filepath.Join(t.TempDir(), "sessions")
		baseTime := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
		writeExchangeFile(t, filepath.Join(exchangesDir, "target.json"),
			exchangeRecord("target", baseTime.Add(time.Minute), "", simpleBody("same"), usageWith(count(0), count(0))))
		writeExchangeFile(t, filepath.Join(exchangesDir, "base.json"),
			exchangeRecord("base", baseTime, "", simpleBody("same"), usageWith(count(0), count(0))))

		var text bytes.Buffer
		if err := Run(Options{
			Target: "target", DataDir: root, Baseline: "base", SessionsDir: sessionsDir,
		}, &text); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"input 0; cached 0; uncached 0; share n/a",
			"estimate: unavailable (input tokens are zero)",
		} {
			if !strings.Contains(text.String(), want) {
				t.Errorf("text missing %q:\n%s", want, text.String())
			}
		}
		var jsonOutput bytes.Buffer
		if err := Run(Options{
			Target: "target", DataDir: root, Baseline: "base", SessionsDir: sessionsDir, JSON: true,
		}, &jsonOutput); err != nil {
			t.Fatal(err)
		}
		var ev evidence
		if err := json.Unmarshal(jsonOutput.Bytes(), &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Usage.Current.InputTokens == nil || *ev.Usage.Current.InputTokens != 0 ||
			ev.Usage.Current.CachedInputTokens == nil || *ev.Usage.Current.CachedInputTokens != 0 ||
			ev.Usage.Current.CacheSharePercent != nil ||
			ev.Cache.Estimate.Available ||
			!strings.Contains(ev.Cache.Estimate.Reason, "zero") {
			t.Fatalf("ev = %#v", ev)
		}
	})

	t.Run("no baseline candidate", func(t *testing.T) {
		root := t.TempDir()
		exchangesDir := filepath.Join(root, "exchanges")
		sessionsDir := filepath.Join(t.TempDir(), "sessions")
		baseTime := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
		writeExchangeFile(t, filepath.Join(exchangesDir, "target.json"),
			exchangeRecord("target", baseTime, "", simpleBody("same"), usageWith(count(1000), count(0))))

		var text bytes.Buffer
		if err := Run(Options{Target: "target", DataDir: root, SessionsDir: sessionsDir}, &text); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"selection: none",
			"evidence: no baseline selected",
			"drop: none",
			"estimate: unavailable (no baseline selected)",
		} {
			if !strings.Contains(text.String(), want) {
				t.Errorf("text missing %q:\n%s", want, text.String())
			}
		}
		var jsonOutput bytes.Buffer
		if err := Run(Options{Target: "target", DataDir: root, SessionsDir: sessionsDir, JSON: true}, &jsonOutput); err != nil {
			t.Fatal(err)
		}
		var ev evidence
		if err := json.Unmarshal(jsonOutput.Bytes(), &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Prompt.Complete || ev.Prompt.IncompleteReason != "no baseline selected" ||
			len(ev.Prompt.Sections) != 0 || ev.Prompt.UnchangedPrefixBytes != nil ||
			ev.Cache.Drop || ev.Cache.Estimate.Available ||
			ev.Cache.Estimate.Reason != "no baseline selected" {
			t.Fatalf("ev = %#v", ev)
		}
	})
}

func TestExplainIncompletePromptEvidence(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*capture.Exchange)
		reason string
	}{
		{
			name: "truncated",
			mutate: func(record *capture.Exchange) {
				record.RequestBodyTruncated = true
			},
			reason: "current request body is truncated",
		},
		{
			name: "missing",
			mutate: func(record *capture.Exchange) {
				record.RequestBody = capture.Body{}
			},
			reason: "current request body is missing",
		},
		{
			name: "non-JSON",
			mutate: func(record *capture.Exchange) {
				record.RequestBody = capture.Body{Text: "not json"}
			},
			reason: "current request body is not JSON",
		},
		{
			name: "not object",
			mutate: func(record *capture.Exchange) {
				record.RequestBody = capture.FromBytes([]byte(`[]`))
			},
			reason: "current request body is not a JSON object",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			exchangesDir := filepath.Join(root, "exchanges")
			sessionsDir := filepath.Join(t.TempDir(), "sessions")
			baseTime := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
			target := exchangeRecord(
				"target", baseTime.Add(time.Minute), "", simpleBody("new"),
				usageWith(count(10000), count(8960)),
			)
			tc.mutate(&target)
			baseline := exchangeRecord(
				"base", baseTime, "", simpleBody("old"),
				usageWith(count(10000), count(10000)),
			)
			writeExchangeFile(t, filepath.Join(exchangesDir, "target.json"), target)
			writeExchangeFile(t, filepath.Join(exchangesDir, "base.json"), baseline)

			var text bytes.Buffer
			if err := Run(Options{
				Target: "target", DataDir: root, Baseline: "base", SessionsDir: sessionsDir,
			}, &text); err != nil {
				t.Fatal(err)
			}
			output := text.String()
			for _, want := range []string{
				"evidence: incomplete (" + tc.reason + ")",
				"drop: 1,040 fewer cached input tokens",
				"estimate: unavailable (" + tc.reason + ")",
				"Request evidence is incomplete, so the cause is unknown.",
			} {
				if !strings.Contains(output, want) {
					t.Errorf("text missing %q:\n%s", want, output)
				}
			}
			for _, forbidden := range []string{"messages: changed", "baseline preview:", "current preview:"} {
				if strings.Contains(output, forbidden) {
					t.Errorf("incomplete evidence printed %q:\n%s", forbidden, output)
				}
			}

			var jsonOutput bytes.Buffer
			if err := Run(Options{
				Target: "target", DataDir: root, Baseline: "base", SessionsDir: sessionsDir, JSON: true,
			}, &jsonOutput); err != nil {
				t.Fatal(err)
			}
			var ev evidence
			if err := json.Unmarshal(jsonOutput.Bytes(), &ev); err != nil {
				t.Fatal(err)
			}
			if ev.Prompt.Complete || ev.Prompt.IncompleteReason != tc.reason ||
				len(ev.Prompt.Sections) != 0 || ev.Prompt.LeadingUnchangedItems != nil ||
				ev.Prompt.UnchangedPrefixBytes != nil || ev.Prompt.RequestBytes != nil {
				t.Fatalf("prompt = %#v", ev.Prompt)
			}
			if ev.Cache.Estimate.Available || ev.Cache.Estimate.Reason != tc.reason {
				t.Fatalf("estimate = %#v", ev.Cache.Estimate)
			}
			if !ev.Cache.Drop || !ev.Cache.CauseUnknown ||
				!strings.Contains(ev.Cache.Explanation, "Request evidence is incomplete") {
				t.Fatalf("cache = %#v", ev.Cache)
			}
			if strings.Contains(jsonOutput.String(), "baseline_preview") ||
				strings.Contains(jsonOutput.String(), "current_preview") {
				t.Fatalf("JSON carried previews from incomplete evidence:\n%s", jsonOutput.String())
			}
		})
	}
}

func TestExplainCompactionResolutionAndDegradation(t *testing.T) {
	baseTime := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	newFixture := func(t *testing.T, session string) (string, string, capture.Exchange) {
		t.Helper()
		root := t.TempDir()
		exchangesDir := filepath.Join(root, "exchanges")
		sessionsDir := filepath.Join(t.TempDir(), "sessions")
		target := exchangeRecord("target", baseTime.Add(5*time.Minute), session, simpleBody("new"), usageWith(count(1000), count(400)))
		baseline := exchangeRecord("base", baseTime, session, simpleBody("old"), usageWith(count(1000), count(800)))
		writeExchangeFile(t, filepath.Join(exchangesDir, "target.json"), target)
		writeExchangeFile(t, filepath.Join(exchangesDir, "base.json"), baseline)
		return root, sessionsDir, target
	}

	t.Run("missing session id", func(t *testing.T) {
		root, sessionsDir, _ := newFixture(t, "")
		var text bytes.Buffer
		if err := Run(Options{Target: "target", DataDir: root, SessionsDir: sessionsDir}, &text); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"compaction: unavailable",
			"expected transcript: " + filepath.Join(sessionsDir, "<session>.jsonl"),
			"reason: no session id in request headers",
		} {
			if !strings.Contains(text.String(), want) {
				t.Errorf("text missing %q:\n%s", want, text.String())
			}
		}
	})

	t.Run("unsafe session id", func(t *testing.T) {
		root, sessionsDir, _ := newFixture(t, "../../outside")
		var out bytes.Buffer
		if err := Run(Options{Target: "target", DataDir: root, SessionsDir: sessionsDir, JSON: true}, &out); err != nil {
			t.Fatal(err)
		}
		var ev evidence
		if err := json.Unmarshal(out.Bytes(), &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Compaction.Available || ev.Compaction.Reason != "session id is not a safe filename" ||
			!strings.HasSuffix(ev.Compaction.ExpectedPath, "<invalid-session>.jsonl") {
			t.Fatalf("compaction = %#v", ev.Compaction)
		}
	})

	t.Run("missing transcript", func(t *testing.T) {
		root, sessionsDir, _ := newFixture(t, "session-1")
		var text bytes.Buffer
		if err := Run(Options{Target: "target", DataDir: root, SessionsDir: sessionsDir}, &text); err != nil {
			t.Fatal(err)
		}
		expected := filepath.Join(sessionsDir, "session-1.jsonl")
		for _, want := range []string{
			"compaction: unavailable",
			"expected transcript: " + expected,
			"reason: transcript not found",
		} {
			if !strings.Contains(text.String(), want) {
				t.Errorf("text missing %q:\n%s", want, text.String())
			}
		}
	})

	t.Run("no compaction in session", func(t *testing.T) {
		root, sessionsDir, _ := newFixture(t, "session-1")
		writeTranscriptFile(t, filepath.Join(sessionsDir, "session-1.jsonl"),
			`{"type":"session_meta","session_id":"session-1"}`)
		var text bytes.Buffer
		if err := Run(Options{Target: "target", DataDir: root, SessionsDir: sessionsDir}, &text); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(text.String(), "compaction: unavailable") ||
			!strings.Contains(text.String(), "no committed compaction checkpoint at or before the exchange") {
			t.Fatalf("text:\n%s", text.String())
		}
	})

	t.Run("checkpoint after exchange", func(t *testing.T) {
		root, sessionsDir, target := newFixture(t, "session-1")
		writeTranscriptFile(t, filepath.Join(sessionsDir, "session-1.jsonl"),
			compactionEndLine("session-1", "cp-later", target.StartedAt.Add(time.Second), "committed"))
		var out bytes.Buffer
		if err := Run(Options{Target: "target", DataDir: root, SessionsDir: sessionsDir, JSON: true}, &out); err != nil {
			t.Fatal(err)
		}
		var ev evidence
		if err := json.Unmarshal(out.Bytes(), &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Compaction.Available || ev.Compaction.Reason != "no committed compaction checkpoint at or before the exchange" {
			t.Fatalf("compaction = %#v", ev.Compaction)
		}
	})

	t.Run("session file override without session header", func(t *testing.T) {
		root, sessionsDir, target := newFixture(t, "")
		transcript := filepath.Join(t.TempDir(), "explicit.jsonl")
		// The checkpoint predates the baseline request, so it must not be
		// reported as postdating the baseline.
		writeTranscriptFile(t, transcript,
			compactionEndLine("session-1", "cp-before", baseTime.Add(-time.Minute), "committed"))
		var text bytes.Buffer
		if err := Run(Options{
			Target: "target", DataDir: root, Baseline: "base",
			SessionFile: transcript, SessionsDir: sessionsDir,
		}, &text); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"compaction: available",
			fmt.Sprintf("path: %s:1", transcript),
			"checkpoint id: cp-before",
			"postdates baseline: no",
		} {
			if !strings.Contains(text.String(), want) {
				t.Errorf("text missing %q:\n%s", want, text.String())
			}
		}
		var out bytes.Buffer
		if err := Run(Options{
			Target: "target", DataDir: root, Baseline: "base",
			SessionFile: transcript, SessionsDir: sessionsDir, JSON: true,
		}, &out); err != nil {
			t.Fatal(err)
		}
		var ev evidence
		if err := json.Unmarshal(out.Bytes(), &ev); err != nil {
			t.Fatal(err)
		}
		if !ev.Compaction.Available || ev.Compaction.PostdatesBaseline == nil ||
			*ev.Compaction.PostdatesBaseline ||
			ev.Compaction.ElapsedBeforeExchangeMS == nil ||
			*ev.Compaction.ElapsedBeforeExchangeMS != target.StartedAt.Sub(baseTime.Add(-time.Minute)).Milliseconds() {
			t.Fatalf("compaction = %#v", ev.Compaction)
		}
	})
}

func TestExplainJSONUsagePresenceIsExplicit(t *testing.T) {
	fixture := newPostCompactionFixture(t)
	var out bytes.Buffer
	if err := Run(Options{
		Target:      fixture.targetID,
		DataDir:     fixture.root,
		SessionsDir: fixture.sessionsDir,
		JSON:        true,
	}, &out); err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	usage := raw["usage"].(map[string]any)
	current := usage["current"].(map[string]any)
	if current["input_tokens"] != float64(10000) || current["cached_input_tokens"] != float64(8960) {
		t.Fatalf("current usage JSON = %#v", current)
	}
	estimate := raw["cache"].(map[string]any)["estimate"].(map[string]any)
	if estimate["available"] != true || estimate["tokens"] != float64(9170) ||
		estimate["cached_tokens"] != float64(8960) || estimate["consistency"] != "consistent" {
		t.Fatalf("estimate JSON = %#v", estimate)
	}
	if _, ok := raw["compaction"].(map[string]any)["summary"]; ok {
		t.Fatalf("compaction JSON carried summary: %#v", raw["compaction"])
	}
}
