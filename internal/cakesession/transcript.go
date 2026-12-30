// Package cakesession reads best-effort compaction metadata from a Cake
// session transcript. It is read-only, ignores summary and other content, and
// does not depend on the Cake binary.
package cakesession

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"
)

// ErrNotFound reports that no committed compaction checkpoint at or before the
// requested time was found in the transcript.
var ErrNotFound = errors.New("no committed compaction checkpoint found")

// maxLineBytes bounds one transcript line retained for decoding. Longer lines
// are skipped instead of being buffered without bound. A committed compaction
// record carries metadata only, well below this limit.
const maxLineBytes = 4 << 20

// Checkpoint is the compaction metadata preserved from a committed checkpoint
// record. Summary bodies, prompts, and other transcript content are not kept.
type Checkpoint struct {
	Path                  string
	Line                  int
	Timestamp             time.Time
	CheckpointID          string
	Trigger               string
	Cause                 string
	Strategy              string
	RetiredCount          *int
	RetainedCount         *int
	EstimatedBeforeTokens *int64
	EstimatedAfterTokens  *int64
}

type transcriptEstimate struct {
	BeforeTokens *int64 `json:"before_tokens"`
	AfterTokens  *int64 `json:"after_tokens"`
}

type transcriptRecord struct {
	Type                  string              `json:"type"`
	SessionID             string              `json:"session_id"`
	CheckpointID          string              `json:"checkpoint_id"`
	Timestamp             string              `json:"timestamp"`
	Trigger               string              `json:"trigger"`
	Cause                 string              `json:"cause"`
	Strategy              string              `json:"strategy"`
	Status                string              `json:"status"`
	RetiredCount          *int                `json:"retired_count"`
	RetainedCount         *int                `json:"retained_count"`
	EstimatedBeforeTokens *int64              `json:"estimated_before_tokens"`
	EstimatedAfterTokens  *int64              `json:"estimated_after_tokens"`
	EstimatedInput        *transcriptEstimate `json:"estimated_input"`
	Retained              *[]json.RawMessage  `json:"retained"`
}

// Find opens path read-only and returns the nearest committed compaction
// checkpoint at or before at. A compaction_end record with committed status is
// preferred; a compaction record with a checkpoint id is used only when no
// compaction_end record exists for that checkpoint id. Malformed, oversized,
// and other-session lines are skipped. It never writes to the transcript.
func Find(path, sessionID string, at time.Time) (Checkpoint, error) {
	file, err := os.Open(path)
	if err != nil {
		return Checkpoint{}, err
	}
	defer file.Close()

	reader := bufio.NewReader(file)
	var bestEnd *Checkpoint
	endCheckpoints := make(map[string]bool)
	var fallbacks []Checkpoint
	for lineNo := 1; ; lineNo++ {
		line, tooLong, readErr := readLineLimited(reader, maxLineBytes)
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return Checkpoint{}, readErr
		}
		if tooLong {
			continue
		}
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			var record transcriptRecord
			if err := json.Unmarshal(trimmed, &record); err == nil {
				processRecord(
					path, lineNo, sessionID, at, record,
					&bestEnd, endCheckpoints, &fallbacks,
				)
			}
		}
	}
	if bestEnd != nil {
		return *bestEnd, nil
	}
	var selected *Checkpoint
	for i := range fallbacks {
		candidate := &fallbacks[i]
		if candidate.CheckpointID == "" || endCheckpoints[candidate.CheckpointID] {
			continue
		}
		if selected == nil || candidate.Timestamp.After(selected.Timestamp) ||
			(candidate.Timestamp.Equal(selected.Timestamp) && candidate.Line > selected.Line) {
			selected = candidate
		}
	}
	if selected == nil {
		return Checkpoint{}, ErrNotFound
	}
	return *selected, nil
}

// readLineLimited reads one physical line while retaining at most limit bytes.
// It reports whether the line exceeded the limit. A line longer than limit is
// consumed through its end without keeping its contents.
func readLineLimited(reader *bufio.Reader, limit int) ([]byte, bool, error) {
	var line []byte
	tooLong := false
	for {
		fragment, isPrefix, err := reader.ReadLine()
		if len(fragment) > 0 && !tooLong {
			if len(line)+len(fragment) > limit {
				tooLong = true
				line = nil
			} else {
				line = append(line, fragment...)
			}
		}
		if err != nil {
			return line, tooLong, err
		}
		if !isPrefix {
			return line, tooLong, nil
		}
	}
}

func processRecord(
	path string,
	line int,
	sessionID string,
	at time.Time,
	record transcriptRecord,
	bestEnd **Checkpoint,
	endCheckpoints map[string]bool,
	fallbacks *[]Checkpoint,
) {
	if record.Type != "compaction_end" && record.Type != "compaction" {
		return
	}
	if sessionID != "" && record.SessionID != "" && record.SessionID != sessionID {
		return
	}
	if record.Timestamp == "" {
		return
	}
	timestamp, err := time.Parse(time.RFC3339Nano, record.Timestamp)
	if err != nil {
		return
	}
	if record.Type == "compaction_end" {
		if record.CheckpointID != "" {
			endCheckpoints[record.CheckpointID] = true
		}
		if record.Status != "committed" || timestamp.After(at) {
			return
		}
		checkpoint := Checkpoint{
			Path:                  path,
			Line:                  line,
			Timestamp:             timestamp,
			CheckpointID:          record.CheckpointID,
			Trigger:               record.Trigger,
			Cause:                 record.Cause,
			Strategy:              record.Strategy,
			RetiredCount:          record.RetiredCount,
			RetainedCount:         record.RetainedCount,
			EstimatedBeforeTokens: record.EstimatedBeforeTokens,
			EstimatedAfterTokens:  record.EstimatedAfterTokens,
		}
		if *bestEnd == nil || timestamp.After((*bestEnd).Timestamp) ||
			(timestamp.Equal((*bestEnd).Timestamp) && line > (*bestEnd).Line) {
			*bestEnd = &checkpoint
		}
		return
	}
	if record.CheckpointID == "" || timestamp.After(at) {
		return
	}
	var estimatedBefore, estimatedAfter *int64
	if record.EstimatedInput != nil {
		estimatedBefore = record.EstimatedInput.BeforeTokens
		estimatedAfter = record.EstimatedInput.AfterTokens
	}
	var retainedCount *int
	if record.Retained != nil {
		count := len(*record.Retained)
		retainedCount = &count
	}
	*fallbacks = append(*fallbacks, Checkpoint{
		Path:                  path,
		Line:                  line,
		Timestamp:             timestamp,
		CheckpointID:          record.CheckpointID,
		Trigger:               record.Trigger,
		Cause:                 record.Cause,
		Strategy:              record.Strategy,
		RetainedCount:         retainedCount,
		EstimatedBeforeTokens: estimatedBefore,
		EstimatedAfterTokens:  estimatedAfter,
	})
}
