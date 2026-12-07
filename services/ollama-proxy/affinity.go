// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"

	"nvpair-shared/prefixhash"
	"nvpair-shared/sseterminal"
)

// affinityNode matches the longest previously served request prefix. Only
// digests survive the request; generated responses are never retained.
func (p *Proxy) affinityNode(context prefixhash.Context) string {
	for _, digest := range context.Prefixes {
		if record, ok := p.prt.Lookup(context.Model, digest); ok && record.Engine == workloadEngine {
			return record.NodeID
		}
	}
	return ""
}

const maxCompletionLineBytes = 64 << 10

type completionFormat uint8

const (
	completionOnEOF completionFormat = iota
	completionSSE
	completionOllamaJSON
)

// A 200 status alone is insufficient: the engine body must reach a clean EOF.
// Streaming OpenAI-compatible responses must carry data: [DONE], while native
// Ollama streams must carry their final done:true JSON object. This also handles
// ReverseProxy returning after a failed copy in direct calls.
type affinityBodyReader struct {
	io.ReadCloser
	complete bool
	format   completionFormat
	done     bool
	invalid  bool
	line     []byte
	// discard is set while the rest of a native record that outgrew the line
	// bound is dropped, up to the newline that ends it.
	discard bool
	// events follows an event stream as a client's parser does, to tell before
	// EOF whether its terminal event was dispatched. Nil for native streams
	// and for anything that is not an event stream this proxy knows the end
	// of. For event streams the line scan below decides only whether a body
	// that reached EOF was complete.
	events *sseterminal.Detector
}

func newAffinityBodyReader(body io.ReadCloser, contentType, path string) *affinityBodyReader {
	contentType = strings.ToLower(contentType)
	format := completionOnEOF
	if strings.HasPrefix(contentType, "text/event-stream") {
		format = completionSSE
	} else if (path == "/api/chat" || path == "/api/generate") &&
		(strings.HasPrefix(contentType, "application/x-ndjson") || strings.HasPrefix(contentType, "application/json")) {
		format = completionOllamaJSON
	}
	r := &affinityBodyReader{ReadCloser: body, format: format}
	if format == completionSSE {
		r.events = sseterminal.ForPath(path)
	}
	return r
}

func (r *affinityBodyReader) Read(b []byte) (int, error) {
	n, err := r.ReadCloser.Read(b)
	if n > 0 && r.format != completionOnEOF {
		r.observe(b[:n])
		r.events.Observe(b[:n])
	}
	if err == io.EOF {
		if r.format != completionOnEOF {
			r.inspectLine(r.line)
		}
		r.complete = r.format == completionOnEOF || (r.done && !r.invalid)
	}
	return n, err
}

// terminated reports whether the engine has sent what ends its stream, with
// nothing after it: the done event of a chat or text completion stream, the
// terminal event of a Responses or Messages stream, or the done:true object of
// a native stream. It can be true before the body reaches EOF: an engine may
// keep the response open briefly afterwards. It is false for anything else.
func (r *affinityBodyReader) terminated() bool {
	if r.format == completionOllamaJSON {
		// Only a whole record is trusted. One longer than the line bound is
		// discarded unread, so a very large final object (an /api/generate
		// answer carries its whole context array) is not recognized here.
		return r.done && !r.invalid && len(bytes.TrimSpace(r.line)) == 0
	}
	return r.events.Terminated()
}

func (r *affinityBodyReader) observe(chunk []byte) {
	if r.format == completionOllamaJSON {
		r.observeNative(chunk)
		return
	}
	r.line = append(r.line, chunk...)
	for {
		end := bytes.IndexByte(r.line, '\n')
		if end < 0 {
			if len(r.line) > maxCompletionLineBytes {
				if r.done {
					r.invalid = true
				}
				r.line = nil
			}
			return
		}
		r.inspectLine(r.line[:end])
		r.line = r.line[end+1:]
	}
}

// observeNative splits a native stream into records at newlines. A record is
// inspected only whole. One longer than maxCompletionLineBytes is discarded
// through the newline that ends it, however its bytes arrive, and no part of
// it is ever inspected: the tail of a cut-off record can read like a record of
// its own. What is left in r.line at EOF is therefore always the start of a
// record, never the remainder of a discarded one.
func (r *affinityBodyReader) observeNative(chunk []byte) {
	for len(chunk) > 0 {
		part, rest, ended := bytes.Cut(chunk, []byte{'\n'})
		switch {
		case r.discard:
		case len(r.line)+len(part) > maxCompletionLineBytes:
			if r.done {
				r.invalid = true // something followed the final record
			}
			r.line = r.line[:0]
			r.discard = true
		default:
			r.line = append(r.line, part...)
		}
		if !ended {
			return
		}
		if r.discard {
			r.discard = false
		} else {
			r.inspectLine(r.line)
			r.line = r.line[:0]
		}
		chunk = rest
	}
}

func (r *affinityBodyReader) inspectLine(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	if r.done {
		r.invalid = true
		return
	}
	switch r.format {
	case completionSSE:
		r.done = bytes.Equal(line, []byte("data: [DONE]"))
	case completionOllamaJSON:
		var event struct {
			Done bool `json:"done"`
		}
		if json.Unmarshal(line, &event) == nil && event.Done {
			r.done = true
		}
	}
}
