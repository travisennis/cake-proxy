package capture

import (
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testStore(t *testing.T, dir string, keep int) *Store {
	t.Helper()
	store, err := New(dir, keep, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func beginTestExchange(store *Store, model string) string {
	return store.Begin(Meta{
		Method:      "POST",
		Path:        "/v1/chat/completions",
		API:         "chat_completions",
		Model:       model,
		RequestBody: FromBytes([]byte(`{"model":"` + model + `"}`)),
	})
}

func finishTestExchange(store *Store, id string, output string) {
	store.Finish(id, Finish{
		State:            StateComplete,
		Status:           http.StatusOK,
		ResponseBody:     FromBytes([]byte(`{"ok":true}`)),
		Model:            "m",
		OutputText:       output,
		Usage:            &Usage{InputTokens: countPtr(3), OutputTokens: countPtr(2), TotalTokens: countPtr(5)},
		Headers:          10 * time.Millisecond,
		TTFB:             25 * time.Millisecond,
		FirstOutput:      30 * time.Millisecond,
		LongestGap:       15 * time.Millisecond,
		TerminalExpected: "[DONE]",
		TerminalEvent:    "[DONE]",
	})
}

func TestStoreLifecycle(t *testing.T) {
	store := testStore(t, "", 10)
	id := beginTestExchange(store, "deepseek-v4.1-flash")

	record, ok := store.Get(id)
	if !ok || record.State != StateInFlight {
		t.Fatalf("in-flight record = %#v, %v", record, ok)
	}

	store.AppendEvent(id, Event{Name: "response.output_text.delta", Data: map[string]any{"delta": "hi"}})
	finishTestExchange(store, id, "hi")

	record, ok = store.Get(id)
	if !ok || record.State != StateComplete {
		t.Fatalf("finished record = %#v, %v", record, ok)
	}
	if record.DurationMS < 0 || record.TTFBMS != 25 {
		t.Fatalf("timings = %dms / %dms", record.DurationMS, record.TTFBMS)
	}
	if record.HeadersMS != 10 || record.FirstOutputMS != 30 || record.LongestGapMS != 15 {
		t.Fatalf("stream timings = %d / %d / %d", record.HeadersMS, record.FirstOutputMS, record.LongestGapMS)
	}
	if record.TerminalExpected != "[DONE]" || record.TerminalEvent != "[DONE]" {
		t.Fatalf("terminal = %q / %q", record.TerminalExpected, record.TerminalEvent)
	}
	if record.OutputText != "hi" || record.Usage == nil || countValue(record.Usage.TotalTokens) != 5 {
		t.Fatalf("record = %#v", record)
	}
	if len(record.Events) != 1 {
		t.Fatalf("events = %#v", record.Events)
	}

	list := store.List()
	if len(list) != 1 || list[0].ID != id || list[0].Model != "m" {
		t.Fatalf("list = %#v", list)
	}
}

func TestStoreRequestTruncation(t *testing.T) {
	store := testStore(t, "", 10)
	id := store.Begin(Meta{
		RequestBody:          FromBytes([]byte(`{"partial":`)),
		RequestBodyTruncated: true,
	})
	record, ok := store.Get(id)
	if !ok || !record.RequestBodyTruncated {
		t.Fatalf("record = %#v, %v", record, ok)
	}
}

func TestStoreBoundsEvents(t *testing.T) {
	store := testStore(t, "", 10)
	id := beginTestExchange(store, "m")
	for i := 0; i < MaxEvents+5; i++ {
		store.AppendEvent(id, Event{Data: i})
	}
	record, _ := store.Get(id)
	if len(record.Events) != MaxEvents || !record.EventsTruncated {
		t.Fatalf("events = %d, truncated = %v", len(record.Events), record.EventsTruncated)
	}
	if record.EventsOmitted != 5 {
		t.Fatalf("omitted = %d, want 5", record.EventsOmitted)
	}
}

func TestStoreOmitEvents(t *testing.T) {
	store := testStore(t, "", 10)
	id := beginTestExchange(store, "m")

	store.OmitEvents(id, 3)
	store.OmitEvents(id, 0)
	store.OmitEvents("missing", 1)

	record, _ := store.Get(id)
	if record.EventsOmitted != 3 || !record.EventsTruncated {
		t.Fatalf("omitted = %d, truncated = %v", record.EventsOmitted, record.EventsTruncated)
	}
	summary := store.List()[0]
	if summary.EventsOmitted != 3 || !summary.EventsTruncated {
		t.Fatalf("summary omitted = %d, truncated = %v", summary.EventsOmitted, summary.EventsTruncated)
	}
}

func TestStoreLiveCursor(t *testing.T) {
	store := testStore(t, "", 10)
	id := beginTestExchange(store, "m")
	for i := 0; i < 3; i++ {
		store.AppendEvent(id, Event{Data: i})
	}

	live, ok := store.Live(id, 0)
	if !ok || live.Cursor != 3 || len(live.Events) != 3 || live.State != StateInFlight {
		t.Fatalf("initial live = %#v, %v", live, ok)
	}

	live, ok = store.Live(id, 2)
	if !ok || live.Cursor != 3 || len(live.Events) != 1 || live.Events[0].Data != 2 {
		t.Fatalf("suffix live = %#v, %v", live, ok)
	}
	repeat, ok := store.Live(id, 2)
	if !ok || repeat.Cursor != 3 || len(repeat.Events) != 1 || repeat.Events[0].Data != 2 {
		t.Fatalf("repeat live = %#v, %v", repeat, ok)
	}

	live, ok = store.Live(id, 3)
	if !ok || live.Cursor != 3 || live.Events == nil || len(live.Events) != 0 {
		t.Fatalf("end live = %#v, %v", live, ok)
	}
	live, ok = store.Live(id, 99)
	if !ok || live.Cursor != 3 || live.Events == nil || len(live.Events) != 0 {
		t.Fatalf("clamped live = %#v, %v", live, ok)
	}
	if _, ok := store.Live("missing", 0); ok {
		t.Fatal("missing exchange returned live data")
	}
}

func TestStoreLiveCompletionAfterOmission(t *testing.T) {
	store := testStore(t, "", 10)
	id := beginTestExchange(store, "m")
	store.AppendEvent(id, Event{Data: "kept"})
	store.OmitEvents(id, 4)
	store.Finish(id, Finish{
		State:            StateComplete,
		Status:           http.StatusOK,
		ResponseHeaders:  map[string][]string{"Content-Type": {"application/json"}},
		ResponseBody:     FromBytes([]byte(`{"ok":true}`)),
		OutputText:       "done",
		Usage:            &Usage{InputTokens: countPtr(3), OutputTokens: countPtr(2)},
		Headers:          10 * time.Millisecond,
		TTFB:             20 * time.Millisecond,
		FirstOutput:      30 * time.Millisecond,
		LongestGap:       5 * time.Millisecond,
		TerminalExpected: "[DONE]",
		TerminalEvent:    "[DONE]",
	})

	live, ok := store.Live(id, 1)
	if !ok || live.Cursor != 1 || len(live.Events) != 0 {
		t.Fatalf("live = %#v, %v", live, ok)
	}
	if live.State != StateComplete || live.EventsOmitted != 4 || !live.EventsTruncated {
		t.Fatalf("completion = %#v", live)
	}
	if live.OutputText != "done" || live.Usage == nil || countValue(live.Usage.OutputTokens) != 2 {
		t.Fatalf("final fields = %#v", live)
	}
	headers := live.ResponseHeaders["Content-Type"]
	if len(headers) != 1 || headers[0] != "application/json" || len(live.ResponseBody.JSON) == 0 {
		t.Fatalf("response fields = %#v", live)
	}
}

func TestStoreLiveCompletionAtEventCap(t *testing.T) {
	store := testStore(t, "", 10)
	id := beginTestExchange(store, "m")
	for i := 0; i < MaxEvents+3; i++ {
		store.AppendEvent(id, Event{Data: i})
	}
	store.Finish(id, Finish{
		State:      StateComplete,
		Status:     http.StatusOK,
		OutputText: "done",
		Usage:      &Usage{InputTokens: countPtr(3), OutputTokens: countPtr(2)},
	})

	live, ok := store.Live(id, MaxEvents)
	if !ok || live.Cursor != MaxEvents || len(live.Events) != 0 {
		t.Fatalf("capped live = %#v, %v", live, ok)
	}
	if live.State != StateComplete || live.EventsOmitted != 3 || !live.EventsTruncated {
		t.Fatalf("capped completion = %#v", live)
	}
	if live.Usage == nil || countValue(live.Usage.OutputTokens) != 2 {
		t.Fatalf("capped usage = %#v", live.Usage)
	}
}

func TestStorePersistsOmittedEvents(t *testing.T) {
	dir := t.TempDir()
	store := testStore(t, dir, 10)
	id := beginTestExchange(store, "m")
	store.OmitEvents(id, 2)
	finishTestExchange(store, id, "hello")

	reloaded := testStore(t, dir, 10)
	record, ok := reloaded.Get(id)
	if !ok || record.EventsOmitted != 2 || !record.EventsTruncated {
		t.Fatalf("reloaded = %#v, %v", record, ok)
	}
}

func TestStoreUsagePresencePersists(t *testing.T) {
	dir := t.TempDir()
	store := testStore(t, dir, 10)
	finishWithUsage := func(name string, usage *Usage) string {
		id := beginTestExchange(store, name)
		store.Finish(id, Finish{State: StateComplete, Status: http.StatusOK, Usage: usage})
		return id
	}

	positiveID := finishWithUsage("positive", &Usage{
		InputTokens: countPtr(100), CachedInputTokens: countPtr(40),
	})
	zeroID := finishWithUsage("zero", &Usage{
		InputTokens: countPtr(100), CachedInputTokens: countPtr(0),
	})
	missingID := finishWithUsage("missing", &Usage{
		InputTokens: countPtr(100),
	})

	files := map[string]string{
		positiveID: filepath.Join(dir, "exchanges", positiveID+".json"),
		zeroID:     filepath.Join(dir, "exchanges", zeroID+".json"),
		missingID:  filepath.Join(dir, "exchanges", missingID+".json"),
	}
	for id, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		switch id {
		case positiveID:
			if !strings.Contains(text, `"cached_input_tokens":40`) {
				t.Fatalf("positive usage file = %s", text)
			}
		case zeroID:
			if !strings.Contains(text, `"cached_input_tokens":0`) {
				t.Fatalf("zero usage file = %s", text)
			}
		case missingID:
			if strings.Contains(text, `"cached_input_tokens"`) {
				t.Fatalf("missing cache count was persisted: %s", text)
			}
		}
	}

	reloaded := testStore(t, dir, 10)
	checks := []struct {
		id   string
		want *int64
	}{
		{positiveID, countPtr(40)},
		{zeroID, countPtr(0)},
		{missingID, nil},
	}
	for _, check := range checks {
		record, ok := reloaded.Get(check.id)
		if !ok || record.Usage == nil {
			t.Fatalf("reloaded %s = %#v, %v", check.id, record.Usage, ok)
		}
		if check.want == nil {
			if record.Usage.CachedInputTokens != nil {
				t.Fatalf("reloaded %s cache = %#v, want unreported", check.id, record.Usage.CachedInputTokens)
			}
		} else if countValue(record.Usage.CachedInputTokens) != *check.want {
			t.Fatalf("reloaded %s cache = %#v, want %d", check.id, record.Usage.CachedInputTokens, *check.want)
		}
	}
	for _, summary := range reloaded.List() {
		if summary.ID == missingID && summary.Usage != nil && summary.Usage.CachedInputTokens != nil {
			t.Fatalf("summary cache = %#v, want unreported", summary.Usage.CachedInputTokens)
		}
	}

	legacyDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(legacyDir, "exchanges"), 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := `{"id":"legacy","started_at":"2026-12-01T00:00:00Z","state":"complete","usage":{"input_tokens":42}}`
	if err := os.WriteFile(filepath.Join(legacyDir, "exchanges", "legacy.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyStore := testStore(t, legacyDir, 10)
	legacyRecord, ok := legacyStore.Get("legacy")
	if !ok || legacyRecord.Usage == nil || countValue(legacyRecord.Usage.InputTokens) != 42 {
		t.Fatalf("legacy usage = %#v, %v", legacyRecord.Usage, ok)
	}
	if legacyRecord.Usage.CachedInputTokens != nil {
		t.Fatalf("legacy cache = %#v, want unreported", legacyRecord.Usage.CachedInputTokens)
	}
}

func TestStoreResponseProgress(t *testing.T) {
	store := testStore(t, "", 10)
	id := beginTestExchange(store, "m")

	store.ResponseStarted(id, http.StatusOK, map[string][]string{"Content-Type": {"text/event-stream"}}, true, 12*time.Millisecond)
	store.FirstByte(id, 20*time.Millisecond)

	record, ok := store.Get(id)
	if !ok || record.State != StateInFlight {
		t.Fatalf("record = %#v, %v", record, ok)
	}
	if record.Status != http.StatusOK || !record.Stream || record.HeadersMS != 12 || record.TTFBMS != 20 {
		t.Fatalf("live response = %#v", record)
	}

	store.MarkStreaming(id)
	record, _ = store.Get(id)
	if !record.Stream {
		t.Fatal("mislabeled stream was not marked")
	}

	summary := store.List()[0]
	if summary.Status != http.StatusOK || !summary.Stream || summary.HeadersMS != 12 || summary.TTFBMS != 20 {
		t.Fatalf("summary = %#v", summary)
	}
}

func TestStorePersistsAndReloads(t *testing.T) {
	dir := t.TempDir()
	store := testStore(t, dir, 10)
	id := beginTestExchange(store, "m")
	finishTestExchange(store, id, "hello")

	path := filepath.Join(dir, "exchanges", id+".json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %v", info.Mode().Perm())
	}
	entries, err := os.ReadDir(filepath.Join(dir, "exchanges"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("finished exchange files = %v, %v", entries, err)
	}

	reloaded := testStore(t, dir, 10)
	if got := reloaded.Count(); got != 1 {
		t.Fatalf("reloaded count = %d", got)
	}
	record, ok := reloaded.Get(id)
	if !ok || record.State != StateComplete || record.OutputText != "hello" {
		t.Fatalf("reloaded = %#v, %v", record, ok)
	}
	if record.HeadersMS != 10 || record.FirstOutputMS != 30 || record.LongestGapMS != 15 || record.TerminalEvent != "[DONE]" {
		t.Fatalf("reloaded timings/terminal = %#v", record)
	}
}

func TestStorePersistsStartRecord(t *testing.T) {
	dir := t.TempDir()
	store := testStore(t, dir, 10)
	id := beginTestExchange(store, "m")

	dirInfo, err := os.Stat(filepath.Join(dir, "exchanges"))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("directory mode = %v", dirInfo.Mode().Perm())
	}
	path := filepath.Join(dir, "exchanges", id+".json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("start file mode = %v", info.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"state":"in_flight"`) {
		t.Fatalf("start record = %s", data)
	}

	reloaded := testStore(t, dir, 10)
	record, ok := reloaded.Get(id)
	if !ok || record.State != StateInterrupted {
		t.Fatalf("reloaded = %#v, %v", record, ok)
	}
}

func TestStoreReplacesStartRecordOnFinish(t *testing.T) {
	dir := t.TempDir()
	store := testStore(t, dir, 10)
	id := beginTestExchange(store, "m")
	path := filepath.Join(dir, "exchanges", id+".json")

	finishTestExchange(store, id, "hello")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"state":"complete"`) {
		t.Fatalf("finished record = %s", data)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "exchanges"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("finished exchange files = %v, %v", entries, err)
	}
}

func TestStoreClearDuringRequest(t *testing.T) {
	dir := t.TempDir()
	store := testStore(t, dir, 10)
	id := beginTestExchange(store, "m")
	path := filepath.Join(dir, "exchanges", id+".json")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("start record missing before clear: %v", err)
	}

	if err := store.Clear(); err != nil {
		t.Fatal(err)
	}
	store.Finish(id, Finish{State: StateCanceled})
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("cleared start record was recreated: %v", err)
	}
	if store.Count() != 0 {
		t.Fatalf("count after clear = %d", store.Count())
	}
}

func TestStoreLoadDeduplicatesIDs(t *testing.T) {
	dir := t.TempDir()
	exchanges := filepath.Join(dir, "exchanges")
	base := time.Date(2026, 12, 28, 19, 0, 0, 0, time.UTC)
	writeTestRecord(t, filepath.Join(exchanges, "a.json"), Exchange{
		ID: "dup", StartedAt: base, State: StateComplete, OutputText: "older",
	})
	writeTestRecord(t, filepath.Join(exchanges, "b.json"), Exchange{
		ID: "dup", StartedAt: base.Add(time.Minute), State: StateComplete, OutputText: "newer",
	})
	writeTestRecord(t, filepath.Join(exchanges, "c.json"), Exchange{
		ID: "other", StartedAt: base.Add(2 * time.Minute), State: StateComplete,
	})

	store := testStore(t, dir, 2)
	if got := store.Count(); got != 2 {
		t.Fatalf("count = %d, want 2", got)
	}
	record, ok := store.Get("dup")
	if !ok || record.OutputText != "newer" {
		t.Fatalf("dup = %#v, %v", record, ok)
	}
	if _, ok := store.Get("other"); !ok {
		t.Fatal("other exchange was lost during deduplication")
	}
}

func TestStoreRetentionIncludesInterrupted(t *testing.T) {
	dir := t.TempDir()
	store := testStore(t, dir, 1)
	finished := beginTestExchange(store, "finished")
	finishTestExchange(store, finished, "x")
	time.Sleep(2 * time.Millisecond)
	interrupted := beginTestExchange(store, "interrupted")

	reloaded := testStore(t, dir, 1)
	if got := reloaded.Count(); got != 1 {
		t.Fatalf("reloaded count = %d, want 1", got)
	}
	if _, ok := reloaded.Get(finished); ok {
		t.Fatal("older finished record was not pruned")
	}
	record, ok := reloaded.Get(interrupted)
	if !ok || record.State != StateInterrupted {
		t.Fatalf("interrupted record = %#v, %v", record, ok)
	}
	if _, err := os.Stat(filepath.Join(dir, "exchanges", finished+".json")); !os.IsNotExist(err) {
		t.Fatalf("pruned file still exists: %v", err)
	}
}

func TestStoreMemoryOnly(t *testing.T) {
	store := testStore(t, "", 10)
	id := beginTestExchange(store, "m")
	finishTestExchange(store, id, "hello")
	if store.Dir() != "" {
		t.Fatalf("memory store dir = %q", store.Dir())
	}
	if store.Count() != 1 {
		t.Fatalf("memory store count = %d", store.Count())
	}
}

func TestStoreRetention(t *testing.T) {
	dir := t.TempDir()
	store := testStore(t, dir, 2)
	ids := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		id := beginTestExchange(store, "m")
		finishTestExchange(store, id, "x")
		ids = append(ids, id)
		time.Sleep(2 * time.Millisecond)
	}
	if got := store.Count(); got != 2 {
		t.Fatalf("count = %d, want 2", got)
	}
	if _, ok := store.Get(ids[0]); ok {
		t.Fatal("oldest exchange was not pruned")
	}
	for _, id := range ids[1:] {
		if _, err := os.Stat(filepath.Join(dir, "exchanges", id+".json")); err != nil {
			t.Fatalf("kept exchange file missing: %v", err)
		}
	}
}

func TestStoreClear(t *testing.T) {
	dir := t.TempDir()
	store := testStore(t, dir, 10)
	id := beginTestExchange(store, "m")
	finishTestExchange(store, id, "x")

	if err := store.Clear(); err != nil {
		t.Fatal(err)
	}
	if store.Count() != 0 {
		t.Fatalf("count = %d", store.Count())
	}
	entries, err := os.ReadDir(filepath.Join(dir, "exchanges"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("files remain: %v", entries)
	}
}

func countPtr(value int64) *int64 { return &value }

func countValue(value *int64) int64 {
	if value == nil {
		return -1
	}
	return *value
}

func TestRedactHeaders(t *testing.T) {
	headers := http.Header{
		"Authorization": {"Bearer secret"},
		"X-Api-Key":     {"secret"},
		"Content-Type":  {"application/json"},
		"Cookie":        {"session=1"},
	}
	redacted := RedactHeaders(headers)
	if redacted["Authorization"][0] != "<redacted>" {
		t.Fatalf("authorization = %v", redacted["Authorization"])
	}
	if redacted["X-Api-Key"][0] != "<redacted>" {
		t.Fatalf("x-api-key = %v", redacted["X-Api-Key"])
	}
	if redacted["Cookie"][0] != "<redacted>" {
		t.Fatalf("cookie = %v", redacted["Cookie"])
	}
	if redacted["Content-Type"][0] != "application/json" {
		t.Fatalf("content-type = %v", redacted["Content-Type"])
	}
}

func TestRedactHeadersConfiguredCredential(t *testing.T) {
	headers := http.Header{
		"X-Custom-Key": {"secret"},
		"X-Other":      {"kept"},
	}
	redacted := RedactHeaders(headers, "x-custom-key")
	if got := redacted["X-Custom-Key"]; len(got) != 1 || got[0] != "<redacted>" {
		t.Fatalf("x-custom-key = %v", got)
	}
	if got := redacted["X-Other"]; len(got) != 1 || got[0] != "kept" {
		t.Fatalf("x-other = %v", got)
	}
}
