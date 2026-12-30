// Package sse incrementally parses server-sent events.
//
// Cake relays provider bytes unchanged; the parser only observes the stream
// so the proxy can show events while a response is still arriving.
package sse

import (
	"bytes"
	"strings"
)

// Event is one dispatched server-sent event. Data joins multiple data lines
// with a newline, as the SSE specification requires.
type Event struct {
	Name string
	Data string
}

// Parser consumes arbitrary byte chunks and dispatches complete events.
//
// A Parser is not safe for concurrent use; the caller feeds it from the single
// response relay loop.
type Parser struct {
	buf  []byte
	name string
	data []string
	// eventBytes counts the name and data bytes held for the current event.
	// It bounds a frame even when the frame arrives as many small chunks.
	eventBytes int
	// maxEventBytes bounds one event payload. Zero disables the bound.
	maxEventBytes int
	// skipping is set after a frame exceeds maxEventBytes. Lines are dropped
	// through the next empty line, then parsing resumes at the next event.
	skipping bool
	// started reports that the stream's first bytes have been inspected for
	// a UTF-8 BOM. start buffers a possible split BOM prefix across Feed calls.
	started bool
	start   []byte
}

var utf8BOM = []byte{0xef, 0xbb, 0xbf}

// New returns a parser that discards any event whose observed payload exceeds
// maxEventBytes and resumes at the next event boundary. The omission count is
// reported by Feed. A non-positive limit disables the bound.
func New(maxEventBytes int) *Parser {
	return &Parser{maxEventBytes: maxEventBytes}
}

// Feed appends chunk and dispatches every event completed by it. It returns the
// number of frames omitted because they exceeded the parser's byte budget.
func (p *Parser) Feed(chunk []byte, emit func(Event)) int {
	omitted := 0
	if !p.started {
		if len(p.start) > 0 {
			pending := make([]byte, 0, len(p.start)+len(chunk))
			pending = append(pending, p.start...)
			pending = append(pending, chunk...)
			p.start = p.start[:0]
			chunk = pending
		}
		if len(chunk) < len(utf8BOM) && bytes.HasPrefix(utf8BOM, chunk) {
			p.start = append(p.start[:0], chunk...)
			return 0
		}
		p.started = true
		if bytes.HasPrefix(chunk, utf8BOM) {
			chunk = chunk[len(utf8BOM):]
		}
	}
	for len(chunk) > 0 {
		if p.skipping {
			// Find the blank line that ends the omitted frame without
			// buffering its contents.
			i := bytes.IndexByte(chunk, '\n')
			if i < 0 {
				return omitted
			}
			line := chunk[:i]
			chunk = chunk[i+1:]
			if len(line) == 0 || (len(line) == 1 && line[0] == '\r') {
				p.skipping = false
			}
			continue
		}

		i := bytes.IndexByte(chunk, '\n')
		if i < 0 {
			if p.overBudget(len(chunk)) {
				omitted += p.omit()
				p.skipping = true
				return omitted
			}
			p.buf = append(p.buf, chunk...)
			return omitted
		}

		line := chunk[:i]
		chunk = chunk[i+1:]
		if p.overBudget(len(line) + 1) {
			omitted += p.omit()
			p.skipping = true
			continue
		}
		p.buf = append(p.buf, line...)
		p.processLine(emit)
	}
	return omitted
}

// Flush dispatches an unterminated final event and resets parser state.
func (p *Parser) Flush(emit func(Event)) {
	p.started = false
	p.start = p.start[:0]
	if p.skipping {
		p.skipping = false
		p.buf = p.buf[:0]
		return
	}
	if len(p.buf) > 0 {
		p.processLine(emit)
	}
	p.dispatch(emit)
}

func (p *Parser) overBudget(extra int) bool {
	if p.maxEventBytes <= 0 {
		return false
	}
	return p.eventBytes+len(p.buf)+extra > p.maxEventBytes
}

// omit drops the frame in progress and reports one omitted event.
func (p *Parser) omit() int {
	p.buf = p.buf[:0]
	p.name = ""
	p.data = p.data[:0]
	p.eventBytes = 0
	return 1
}

func (p *Parser) processLine(emit func(Event)) {
	line := string(p.buf)
	p.buf = p.buf[:0]
	line = strings.TrimSuffix(line, "\r")
	if line == "" {
		p.dispatch(emit)
		return
	}
	if strings.HasPrefix(line, ":") {
		return
	}
	field, value, _ := strings.Cut(line, ":")
	value = strings.TrimPrefix(value, " ")
	switch field {
	case "event":
		p.eventBytes += len(value)
		p.name = value
	case "data":
		// The joined data lines add one newline per additional line.
		p.eventBytes += len(value) + 1
		p.data = append(p.data, value)
	}
}

func (p *Parser) dispatch(emit func(Event)) {
	if len(p.data) > 0 {
		emit(Event{Name: p.name, Data: strings.Join(p.data, "\n")})
	}
	p.name = ""
	p.data = p.data[:0]
	p.eventBytes = 0
}
