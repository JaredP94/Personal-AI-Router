// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package sseterminal recognizes the event that ends an inference event
// stream: the "[DONE]" event of a chat or text completion stream, and the typed
// last event of an OpenAI Responses or Anthropic Messages stream, which carry
// no "[DONE]".
//
// Events are taken as a client's parser takes them, at the blank line that
// dispatches them. Only event names, the "[DONE]" value and the top-level
// "type" member of an event's data are read. The current line and the joined data of the current event are each
// bounded to 64 KiB; nothing is stored outside the request.
package sseterminal

import (
	"bytes"
	"encoding/json"
)

// maxLineBytes bounds the line held in memory. A terminal event can exceed it
// (a completed response echoes its output, instructions and tools), so a
// longer line is classified by its first maxLineBytes and the rest is skipped.
const maxLineBytes = 64 << 10

var (
	responsesTerminal = [][]byte{
		[]byte("response.completed"),
		[]byte("response.incomplete"),
		[]byte("response.failed"),
	}
	messagesTerminal = [][]byte{[]byte("message_stop")}

	doneValue     = []byte("[DONE]")
	byteOrderMark = []byte("\uFEFF")
)

// Detector follows one response stream. The zero value is not usable; obtain
// one from ForPath. A nil Detector observes nothing and never terminates.
type Detector struct {
	// terminal names the typed events that end the stream. When sentinel is
	// set, the stream ends instead with an event whose data is "[DONE]".
	terminal [][]byte
	sentinel bool

	line, data       []byte
	lineCut, dataCut bool
	afterCR          bool // swallow LF if a CRLF pair straddles reads
	pastFirstLine    bool // a byte order mark may open the first line only
	namedTerminal    bool // the last event: field wins
	hasData          bool // without a data field there is no event to dispatch
	done             bool
	// trailerSeen records the one "[DONE]" event a stream may carry after its
	// terminal event.
	trailerSeen bool
	// trailing records that the engine sent something else after its terminal
	// event, so that event did not in fact end the stream.
	trailing bool
}

// ForPath returns a detector for the event stream served at the given request
// path, or nil when that route serves no event stream this package follows.
func ForPath(path string) *Detector {
	switch path {
	case "/v1/chat/completions", "/v1/completions":
		return &Detector{sentinel: true}
	case "/v1/responses":
		return &Detector{terminal: responsesTerminal}
	case "/v1/messages":
		return &Detector{terminal: messagesTerminal}
	}
	return nil
}

// Observe consumes the next bytes of the response body.
func (d *Detector) Observe(chunk []byte) {
	if d == nil {
		return
	}
	for len(chunk) > 0 {
		if d.afterCR {
			d.afterCR = false
			if chunk[0] == '\n' {
				chunk = chunk[1:]
				continue
			}
		}
		end := bytes.IndexAny(chunk, "\r\n")
		if end < 0 {
			appendPrefix(&d.line, &d.lineCut, chunk)
			return
		}
		appendPrefix(&d.line, &d.lineCut, chunk[:end])
		d.endLine()
		d.line, d.lineCut = d.line[:0], false
		d.afterCR = chunk[end] == '\r'
		chunk = chunk[end+1:]
	}
}

// Terminated reports whether the stream's terminal event has been dispatched
// with nothing after it but comments and at most one dispatched "[DONE]"
// event. An event still arriving after it counts as something after it until
// that event is dispatched.
func (d *Detector) Terminated() bool {
	return d != nil && d.done && !d.trailing && !d.hasData && (len(d.line) == 0 || d.line[0] == ':')
}

func appendPrefix(dst *[]byte, cut *bool, part []byte) {
	if room := maxLineBytes - len(*dst); len(part) > room {
		part = part[:room]
		*cut = true
	}
	*dst = append(*dst, part...)
}

func (d *Detector) endLine() {
	if !d.pastFirstLine {
		d.pastFirstLine = true
		d.line = bytes.TrimPrefix(d.line, byteOrderMark)
	}
	if len(d.line) == 0 {
		// On oversized data the prefix can identify a type, not validate the
		// unseen JSON suffix. Preserve that bounded recognition for engines
		// that echo large responses without an explicit event name.
		switch {
		case !d.hasData:
		case d.done:
			// The only event that may follow is one "[DONE]".
			if d.trailerSeen || !bytes.Equal(d.data, doneValue) {
				d.trailing = true
			}
			d.trailerSeen = true
		case d.sentinel:
			d.done = bytes.Equal(d.data, doneValue)
		case d.namedTerminal || (d.mentionsTerminal(d.data) &&
			d.isTerminal(topLevelType(d.data)) && (d.dataCut || json.Valid(d.data))):
			d.done = true
		}
		d.data = d.data[:0]
		d.hasData, d.namedTerminal, d.dataCut = false, false, false
		return
	}
	if d.line[0] == ':' {
		return // an SSE comment, used by engines as a keepalive
	}
	field, value, _ := bytes.Cut(d.line, []byte(":"))
	value = bytes.TrimPrefix(value, []byte(" "))
	if d.done && string(field) != "data" {
		d.trailing = true // a trailer is bare data; anything else is another event
		return
	}
	switch string(field) {
	case "event":
		d.namedTerminal = !d.lineCut && d.isTerminal(value)
	case "data":
		if d.hasData && !d.dataCut {
			appendPrefix(&d.data, &d.dataCut, []byte{'\n'})
		}
		if !d.dataCut {
			appendPrefix(&d.data, &d.dataCut, value)
		}
		d.hasData = true
		d.dataCut = d.dataCut || d.lineCut
	}
}

func (d *Detector) isTerminal(name []byte) bool {
	for _, terminal := range d.terminal {
		if bytes.Equal(name, terminal) {
			return true
		}
	}
	return false
}

// mentionsTerminal is a cheap filter so ordinary deltas are not decoded.
func (d *Detector) mentionsTerminal(data []byte) bool {
	if bytes.Contains(data, []byte(`\u`)) {
		return true // a terminal name may contain a JSON Unicode escape
	}
	for _, terminal := range d.terminal {
		if bytes.Contains(data, terminal) {
			return true
		}
	}
	return false
}

// topLevelType returns the string value of the "type" member of the JSON
// object in data, reading no further than that member. It tolerates data cut
// short after it, which is what an over-long line's prefix looks like.
func topLevelType(data []byte) []byte {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil
		}
		if key == "type" {
			var value string
			if decoder.Decode(&value) != nil {
				return nil
			}
			return []byte(value)
		}
		var skipped json.RawMessage
		if decoder.Decode(&skipped) != nil {
			return nil
		}
	}
	return nil
}
