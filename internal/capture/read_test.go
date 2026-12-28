package capture

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

func writeTestRecord(t *testing.T, path string, record Exchange) {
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

func TestReadExchangeFileDecodesLikeStoreLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fallback-id.json")
	writeTestRecord(t, path, Exchange{
		State:     StateInFlight,
		StartedAt: time.Date(2026, 12, 28, 19, 36, 21, 0, time.UTC),
	})
	record, err := ReadExchangeFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if record.ID != "fallback-id" || record.State != StateInterrupted {
		t.Fatalf("record = %#v", record)
	}
}

func TestReadExchangeFileRejectsInvalidJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(path, []byte(`{"id":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadExchangeFile(path); err == nil {
		t.Fatal("invalid JSON was accepted")
	}
	if _, err := ReadExchangeFile(filepath.Join(t.TempDir(), "missing.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file error = %v", err)
	}
}

func TestReadExchangeDirSkipsInvalidAndStaysReadOnly(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "exchanges")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestRecord(t, filepath.Join(dir, "a.json"), Exchange{
		ID:        "a",
		State:     StateComplete,
		StartedAt: time.Date(2026, 12, 28, 19, 0, 0, 0, time.UTC),
	})
	writeTestRecord(t, filepath.Join(dir, "b.json"), Exchange{
		ID:        "b",
		State:     StateInFlight,
		StartedAt: time.Date(2026, 12, 28, 19, 1, 0, 0, time.UTC),
	})
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte(`not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte(`ignored`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "nested.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	before := snapshotDir(t, dir)

	records, err := ReadExchangeDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 {
		t.Fatalf("records = %#v", records)
	}
	for _, record := range records {
		if record.ID == "b" && record.State != StateInterrupted {
			t.Fatalf("in-flight record = %#v", record)
		}
	}
	after := snapshotDir(t, dir)
	if len(before) != len(after) {
		t.Fatalf("directory changed: before %v after %v", before, after)
	}
	for i := range before {
		if before[i] != after[i] {
			t.Fatalf("directory changed: before %v after %v", before, after)
		}
	}

	missing := filepath.Join(t.TempDir(), "missing")
	records, err = ReadExchangeDir(missing)
	if err != nil || len(records) != 0 {
		t.Fatalf("missing dir = %#v, %v", records, err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("missing dir was created: %v", err)
	}
}

func snapshotDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names
}
