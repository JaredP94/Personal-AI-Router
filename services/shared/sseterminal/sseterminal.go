// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package sseterminal recognizes the event that ends an OpenAI Responses or
// Anthropic Messages event stream. Those streams carry no "data: [DONE]"
// line: their last event is the terminal marker.
//
// Only event names and the top-level "type" member of an event's data are
// read. Nothing from the stream is retained beyond the line in progress.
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

	eventField = []byte("event:")
	dataField  = []byte("data:")
	doneValue  = []byte("[DONE]")
)

// Detector follows one response stream. The zero value is not usable; obtain
// one from ForPath. A nil Detector observes nothing and never terminates.
type Detector struct {
	terminal [][]byte

	line []byte
	// skipping is set while the remainder of an over-long line is discarded.
	skipping bool
	// pending is set once the event being received is known to be terminal.
	// The event only takes effect at the blank line that ends it, which is
	// also when a client's parser hands it to the application.
	pending bool
	done    bool
	// trailing records that the engine sent something after its terminal
	// event, so that event did not in fact end the stream.
	trailing bool
}

// ForPath returns a detector for the event stream served at the given request
// path, or nil when that route's streams do not end with a typed event.
func ForPath(path string) *Detector {
	switch path {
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
		end := bytes.IndexByte(chunk, '\n')
		if end < 0 {
			d.extendLine(chunk)
			return
		}
		d.extendLine(chunk[:end])
		d.endLine()
		chunk = chunk[end+1:]
	}
}

// Terminated reports whether the stream's terminal event has been observed in
// full with nothing but an optional "data: [DONE]" after it.
func (d *Detector) Terminated() bool {
	return d != nil && d.done && !d.trailing
}

func (d *Detector) extendLine(part []byte) {
	if d.skipping {
		return
	}
	if room := maxLineBytes + 1 - len(d.line); len(part) > room {
		part = part[:room]
	}
	d.line = append(d.line, part...)
	if len(d.line) > maxLineBytes {
		d.inspect(d.line[:maxLineBytes])
		d.line = d.line[:0]
		d.skipping = true
	}
}

func (d *Detector) endLine() {
	if d.skipping {
		// The end of an over-long line, already classified by its prefix.
		d.skipping = false
		return
	}
	line := bytes.TrimSpace(d.line)
	d.line = d.line[:0]
	if len(line) == 0 {
		if d.pending {
			d.pending = false
			d.done = true
		}
		return
	}
	d.inspect(line)
}

func (d *Detector) inspect(line []byte) {
	if line[0] == ':' {
		return // an SSE comment, used by engines as a keepalive
	}
	data, isData := bytes.CutPrefix(line, dataField)
	data = bytes.TrimSpace(data)
	if d.done {
		if !isData || !bytes.Equal(data, doneValue) {
			d.trailing = true
		}
		return
	}
	if name, ok := bytes.CutPrefix(line, eventField); ok {
		if d.isTerminal(bytes.TrimSpace(name)) {
			d.pending = true
		}
		return
	}
	if isData && d.mentionsTerminal(data) && d.isTerminal(topLevelType(data)) {
		d.pending = true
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
