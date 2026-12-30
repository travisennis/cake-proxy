package sse

import (
	"reflect"
	"strings"
	"testing"
)

func TestParserSplitsAcrossChunks(t *testing.T) {
	var parser Parser
	var events []Event
	emit := func(event Event) { events = append(events, event) }

	parser.Feed([]byte("event: response.output_text.delta\nda"), emit)
	if len(events) != 0 {
		t.Fatalf("dispatched before the event ended: %#v", events)
	}
	parser.Feed([]byte("ta: {\"delta\":\"hi\"}\n\n"), emit)

	want := []Event{{Name: "response.output_text.delta", Data: `{"delta":"hi"}`}}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %#v, want %#v", events, want)
	}
}

func TestParserJoinsDataLinesAndKeepsCRLF(t *testing.T) {
	var parser Parser
	var events []Event
	parser.Feed([]byte("data: one\r\ndata: two\r\n\r\n"), func(event Event) {
		events = append(events, event)
	})

	want := []Event{{Data: "one\ntwo"}}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %#v, want %#v", events, want)
	}
}

func TestParserIgnoresCommentsAndOtherFields(t *testing.T) {
	var parser Parser
	var events []Event
	parser.Feed([]byte(": keep-alive\nid: 7\nretry: 10\ndata: payload\n\n"), func(event Event) {
		events = append(events, event)
	})

	want := []Event{{Data: "payload"}}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %#v, want %#v", events, want)
	}
}

func TestParserDoesNotDispatchEmptyEvent(t *testing.T) {
	var parser Parser
	called := false
	parser.Feed([]byte("\n\n"), func(Event) { called = true })
	if called {
		t.Fatal("empty event dispatched")
	}
}

func TestParserRetainsEventExactlyAtBudget(t *testing.T) {
	const limit = 32
	var parser Parser
	parser.maxEventBytes = limit
	line := "data: " + strings.Repeat("x", limit-len("data: ")-1)

	var events []Event
	omitted := parser.Feed([]byte(line+"\n\n"), func(event Event) {
		events = append(events, event)
	})
	if omitted != 0 {
		t.Fatalf("omitted = %d, want 0 for an event exactly at the budget", omitted)
	}
	if len(events) != 1 || len(events[0].Data) != limit-len("data: ")-1 {
		t.Fatalf("events = %#v", events)
	}
}

func TestParserOmitsOversizedEventAndResumes(t *testing.T) {
	const limit = 256
	parser := New(limit)
	var events []Event
	emit := func(event Event) { events = append(events, event) }

	overSized := []byte("data: " + strings.Repeat("x", 4096) + "\n\n")
	omitted := 0
	for len(overSized) > 0 {
		n := 37
		if n > len(overSized) {
			n = len(overSized)
		}
		omitted += parser.Feed(overSized[:n], emit)
		if len(parser.buf) > limit {
			t.Fatalf("parser buffered %d bytes, limit %d", len(parser.buf), limit)
		}
		overSized = overSized[n:]
	}
	omitted += parser.Feed([]byte("data: ok\n\n"), emit)

	if omitted != 1 {
		t.Fatalf("omitted = %d, want 1", omitted)
	}
	want := []Event{{Data: "ok"}}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %#v, want %#v", events, want)
	}
}

func TestParserOmitsMultilineEventOverBudget(t *testing.T) {
	parser := New(64)
	var events []Event
	emit := func(event Event) { events = append(events, event) }

	frame := "data: " + strings.Repeat("a", 40) + "\n" +
		"data: " + strings.Repeat("b", 40) + "\n\n"
	omitted := parser.Feed([]byte(frame+"data: ok\n\n"), emit)
	if omitted != 1 {
		t.Fatalf("omitted = %d, want 1", omitted)
	}
	want := []Event{{Data: "ok"}}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %#v, want %#v", events, want)
	}
}

func TestParserOmitsUnfinishedOversizedEventAtEOF(t *testing.T) {
	parser := New(32)
	called := false
	omitted := parser.Feed([]byte("data: "+strings.Repeat("x", 100)), func(Event) {
		called = true
	})
	if omitted != 1 {
		t.Fatalf("omitted = %d, want 1", omitted)
	}
	parser.Flush(func(Event) { called = true })
	if called {
		t.Fatal("an omitted unfinished event was dispatched")
	}
}

func TestParserOmitsOversizedCRLFFrameAndResumes(t *testing.T) {
	parser := New(64)
	var events []Event
	emit := func(event Event) { events = append(events, event) }

	frame := "data: " + strings.Repeat("x", 200) + "\r\n\r\n"
	omitted := parser.Feed([]byte(frame+"data: ok\r\n\r\n"), emit)
	if omitted != 1 {
		t.Fatalf("omitted = %d, want 1", omitted)
	}
	want := []Event{{Data: "ok"}}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %#v, want %#v", events, want)
	}
}

func TestParserStripsLeadingBOM(t *testing.T) {
	cases := [][]string{
		{"\xef\xbb\xbfdata: one\n\n"},
		{"\xef", "\xbb", "\xbfdata: one\n\n"},
		{"\xef\xbb", "\xbf", "data: one\n\n"},
		{"", "\xef\xbb\xbf", "data: one\n\n"},
	}
	for _, chunks := range cases {
		var parser Parser
		var events []Event
		for _, chunk := range chunks {
			parser.Feed([]byte(chunk), func(event Event) {
				events = append(events, event)
			})
		}
		parser.Flush(func(event Event) { events = append(events, event) })
		want := []Event{{Data: "one"}}
		if !reflect.DeepEqual(events, want) {
			t.Errorf("chunks %q: events = %#v, want %#v", chunks, events, want)
		}
	}
}

func TestParserKeepsNonBOMStart(t *testing.T) {
	var parser Parser
	var events []Event
	parser.Feed([]byte("\xefdata: one\n\n"), func(event Event) {
		events = append(events, event)
	})
	if len(events) != 0 {
		t.Fatalf("partial non-BOM bytes dispatched: %#v", events)
	}
}

func TestParserFlush(t *testing.T) {
	var parser Parser
	var events []Event
	parser.Feed([]byte("event: done\ndata: [DONE]"), func(event Event) {
		events = append(events, event)
	})
	if len(events) != 0 {
		t.Fatalf("dispatched before flush: %#v", events)
	}
	parser.Flush(func(event Event) { events = append(events, event) })

	want := []Event{{Name: "done", Data: "[DONE]"}}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events = %#v, want %#v", events, want)
	}
}
