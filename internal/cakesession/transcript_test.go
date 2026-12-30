package cakesession

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTranscript(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func compactionEndLine(sessionID, checkpointID string, at time.Time, status string) string {
	return fmt.Sprintf(
		`{"type":"compaction_end","session_id":%q,"task_id":"task-1","checkpoint_id":%q,"timestamp":%q,"status":%q,"trigger":"threshold","cause":"mid_task","strategy":"continuation","retired_count":524,"retained_count":2,"estimated_before_tokens":324380,"estimated_after_tokens":23740,"elapsed_ms":23044}`,
		sessionID, checkpointID, at.Format(time.RFC3339Nano), status,
	)
}

func TestFindNearestCommittedCheckpoint(t *testing.T) {
	sessionID := "37ec1259-c1eb-4b6b-b7ad-71b258083132"
	at := time.Date(2026, 12, 28, 19, 36, 21, 114000000, time.UTC)
	old := compactionEndLine(sessionID, "cp-old", at.Add(-10*time.Second), "committed")
	latest := compactionEndLine(sessionID, "cp-latest", at.Add(-90*time.Millisecond), "committed")
	future := compactionEndLine(sessionID, "cp-future", at.Add(time.Second), "committed")
	uncommitted := compactionEndLine(sessionID, "cp-failed", at.Add(-50*time.Millisecond), "failed")
	otherSession := compactionEndLine("other-session", "cp-other", at.Add(-30*time.Millisecond), "committed")
	summary := `{"type":"compaction","session_id":"` + sessionID + `","checkpoint_id":"cp-latest","timestamp":"` + at.Add(-90*time.Millisecond).Format(time.RFC3339Nano) + `","summary":"SECRET CHECKPOINT SUMMARY","model":"m"}`
	path := writeTranscript(
		t,
		`{"type":"session_meta","session_id":"`+sessionID+`"}`,
		`{"type":"compaction_start","session_id":"`+sessionID+`","checkpoint_id":"cp-old","timestamp":"`+at.Add(-11*time.Second).Format(time.RFC3339Nano)+`"}`,
		old,
		uncommitted,
		otherSession,
		summary,
		latest,
		future,
	)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	checkpoint, err := Find(path, sessionID, at)
	if err != nil {
		t.Fatal(err)
	}
	if checkpoint.CheckpointID != "cp-latest" || checkpoint.Path != path || checkpoint.Line != 7 {
		t.Fatalf("checkpoint = %#v", checkpoint)
	}
	if !checkpoint.Timestamp.Equal(at.Add(-90 * time.Millisecond)) {
		t.Fatalf("timestamp = %v", checkpoint.Timestamp)
	}
	if checkpoint.Trigger != "threshold" || checkpoint.Cause != "mid_task" || checkpoint.Strategy != "continuation" {
		t.Fatalf("metadata = %#v", checkpoint)
	}
	if checkpoint.RetiredCount == nil || *checkpoint.RetiredCount != 524 ||
		checkpoint.RetainedCount == nil || *checkpoint.RetainedCount != 2 {
		t.Fatalf("counts = %#v", checkpoint)
	}
	if checkpoint.EstimatedBeforeTokens == nil || *checkpoint.EstimatedBeforeTokens != 324380 ||
		checkpoint.EstimatedAfterTokens == nil || *checkpoint.EstimatedAfterTokens != 23740 {
		t.Fatalf("tokens = %#v", checkpoint)
	}
	if strings.Contains(fmt.Sprintf("%#v", checkpoint), "SECRET") {
		t.Fatal("checkpoint carried summary content")
	}

	older, err := Find(path, sessionID, at.Add(-5*time.Second))
	if err != nil || older.CheckpointID != "cp-old" {
		t.Fatalf("older checkpoint = %#v, %v", older, err)
	}
	if _, err := Find(path, sessionID, at.Add(-time.Minute)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("before any checkpoint err = %v", err)
	}
	if _, err := Find(path, "third-session", at); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong session err = %v", err)
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("transcript was modified")
	}
}

func TestFindFallsBackToCompactionRecordWithoutEnd(t *testing.T) {
	sessionID := "session-1"
	at := time.Date(2026, 12, 28, 19, 36, 21, 0, time.UTC)
	compaction := `{"type":"compaction","session_id":"session-1","checkpoint_id":"cp-1","timestamp":"` + at.Add(-90*time.Millisecond).Format(time.RFC3339Nano) + `","trigger":"threshold","cause":"mid_task","strategy":"continuation","estimated_input":{"before_tokens":1000,"after_tokens":200,"basis":"measured_usage"},"retained":[{"type":"message"},{"type":"message"}],"summary":"SECRET"}`
	path := writeTranscript(t, compaction)
	checkpoint, err := Find(path, sessionID, at)
	if err != nil {
		t.Fatal(err)
	}
	if checkpoint.CheckpointID != "cp-1" || checkpoint.Line != 1 {
		t.Fatalf("checkpoint = %#v", checkpoint)
	}
	if checkpoint.RetiredCount != nil {
		t.Fatalf("fallback retired count = %v, want unknown", *checkpoint.RetiredCount)
	}
	if checkpoint.RetainedCount == nil || *checkpoint.RetainedCount != 2 {
		t.Fatalf("fallback retained count = %#v", checkpoint.RetainedCount)
	}
	if checkpoint.EstimatedBeforeTokens == nil || *checkpoint.EstimatedBeforeTokens != 1000 ||
		checkpoint.EstimatedAfterTokens == nil || *checkpoint.EstimatedAfterTokens != 200 {
		t.Fatalf("fallback estimated tokens = %#v", checkpoint)
	}

	withEnd := writeTranscript(t, compaction, compactionEndLine(sessionID, "cp-1", at.Add(-80*time.Millisecond), "committed"))
	if _, err := Find(withEnd, sessionID, at); err != nil {
		t.Fatalf("committed end should win: %v", err)
	}
	failedEnd := writeTranscript(t, compaction, compactionEndLine(sessionID, "cp-1", at.Add(-80*time.Millisecond), "failed"))
	if _, err := Find(failedEnd, sessionID, at); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failed end fallback err = %v", err)
	}
	futureEnd := writeTranscript(t, compaction, compactionEndLine(sessionID, "cp-1", at.Add(time.Second), "committed"))
	if _, err := Find(futureEnd, sessionID, at); !errors.Is(err, ErrNotFound) {
		t.Fatalf("future end fallback err = %v", err)
	}
}

func TestFindSkipsOversizedLines(t *testing.T) {
	sessionID := "session-1"
	at := time.Date(2026, 12, 28, 19, 36, 21, 0, time.UTC)
	oversized := `{"type":"message","content":"` + strings.Repeat("x", maxLineBytes+1024) + `"}`
	path := writeTranscript(
		t,
		oversized,
		compactionEndLine(sessionID, "cp-after", at.Add(-time.Second), "committed"),
	)
	checkpoint, err := Find(path, sessionID, at)
	if err != nil {
		t.Fatal(err)
	}
	if checkpoint.CheckpointID != "cp-after" || checkpoint.Line != 2 {
		t.Fatalf("checkpoint = %#v", checkpoint)
	}
}

func TestFindSkipsMalformedLinesAndMissingFiles(t *testing.T) {
	sessionID := "session-1"
	at := time.Date(2026, 12, 28, 19, 36, 21, 0, time.UTC)
	path := writeTranscript(
		t,
		`not json`,
		`{"type":"session_meta"}`,
		`{"type":"compaction_end","session_id":"session-1","checkpoint_id":"bad-ts","timestamp":"not-a-time","status":"committed"}`,
		`{"type":"compaction_end","session_id":"session-1","checkpoint_id":"no-ts","status":"committed"}`,
		`{"type":"message","content":"ignored"}`,
		compactionEndLine(sessionID, "cp-good", at.Add(-time.Second), "committed"),
	)
	checkpoint, err := Find(path, sessionID, at)
	if err != nil {
		t.Fatal(err)
	}
	if checkpoint.CheckpointID != "cp-good" || checkpoint.Line != 6 {
		t.Fatalf("checkpoint = %#v", checkpoint)
	}

	if _, err := Find(filepath.Join(t.TempDir(), "missing.jsonl"), sessionID, at); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file err = %v", err)
	}
}
