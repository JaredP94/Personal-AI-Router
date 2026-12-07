// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sseterminal

import (
	"strings"
	"testing"
)

const (
	responsesPath = "/v1/responses"
	messagesPath  = "/v1/messages"

	textDelta = "event: response.output_text.delta\n" +
		"data: {\"type\": \"response.output_text.delta\", \"delta\": \"pong\"}\n\n"
	completed = "event: response.completed\n" +
		"data: {\"type\": \"response.completed\", \"response\": {\"status\": \"completed\"}}\n\n"
	blockDelta = "event: content_block_delta\n" +
		"data: {\"type\": \"content_block_delta\", \"delta\": {\"type\": \"text_delta\", \"text\": \"pong\"}}\n\n"
	messageStop = "event: message_stop\ndata: {\"type\": \"message_stop\"}\n\n"
)

func TestTerminated(t *testing.T) {
	// A terminal event larger than the detector's line bound: a completed
	// response echoes its whole output, instructions and tool definitions.
	huge := strings.Repeat("x", 200<<10)

	cases := []struct {
		name   string
		path   string
		stream string
		want   bool
	}{
		{"responses completed", responsesPath, textDelta + completed, true},
		{"responses incomplete", responsesPath, textDelta + "event: response.incomplete\ndata: {\"type\": \"response.incomplete\"}\n\n", true},
		{"responses failed", responsesPath, "event: response.failed\ndata: {\"type\": \"response.failed\"}\n\n", true},
		{"responses still streaming", responsesPath, textDelta, false},
		{"responses empty", responsesPath, "", false},
		{
			"terminal event not yet closed by its blank line", responsesPath,
			textDelta + "event: response.completed\ndata: {\"type\": \"response.completed\"}\n", false,
		},
		{"data line alone names the event", responsesPath, "data: {\"type\":\"response.completed\"}\n\n", true},
		{
			"type is not the first member", responsesPath,
			"data: {\"sequence_number\": 9, \"response\": {\"id\": \"r\"}, \"type\": \"response.completed\"}\n\n", true,
		},
		{"event line alone names the event", responsesPath, "event: response.completed\ndata: {}\n\n", true},
		{"no data to dispatch", responsesPath, "event: response.completed\n\n", false},
		{"last event field wins", messagesPath, "event: message_stop\nevent: ping\ndata: {}\n\n", false},
		{"space-only line does not dispatch", responsesPath, "event: response.completed\ndata: {}\n \n", false},
		{"bare CR dispatches", messagesPath, "event: message_stop\rdata: {}\r\r", true},
		{"multiline top-level type", responsesPath, "data: {\"type\":\ndata: \"response.completed\"}\n\n", true},
		{"nested type on continuation", responsesPath, "data: {\"type\":\"response.created\",\"metadata\":\ndata: {\"type\":\"response.completed\"}}\n\n", false},
		{"escaped type", responsesPath, "data: {\"type\":\"response\\u002ecompleted\"}\n\n", true},
		{"incomplete JSON is not a terminal object", responsesPath, "data: {\"type\":\"response.completed\",\n\n", false},
		{"unfinished trailing event", responsesPath, completed + "event: response.created", false},
		{"unfinished keepalive", responsesPath, completed + ": ping", true},
		{"oversized event name is not a match", responsesPath, "event: response.completed" + strings.Repeat(" ", maxLineBytes) + "extra\ndata: {}\n\n", false},
		{"no space after the field name", responsesPath, "event:response.completed\ndata:{\"type\":\"response.completed\"}\n\n", true},
		{"carriage returns", responsesPath, "event: response.completed\r\ndata: {\"type\": \"response.completed\"}\r\n\r\n", true},
		{
			"generated text that reads like the event", responsesPath,
			"event: response.output_text.delta\ndata: {\"type\": \"response.output_text.delta\", \"delta\": \"response.completed\"}\n\n", false,
		},
		{
			"nested type that reads like the event", responsesPath,
			"data: {\"item\": {\"type\": \"response.completed\"}, \"type\": \"response.output_item.done\"}\n\n", false,
		},
		{"longer event name with the same prefix", responsesPath, "event: response.completed.extra\ndata: {}\n\n", false},
		{"done marker after the terminal event", responsesPath, completed + "data: [DONE]\n\n", true},
		{"two done lines are not one done payload", responsesPath, completed + "data: [DONE]\ndata: [DONE]\n\n", false},
		{"keepalive comment after the terminal event", responsesPath, completed + ": keep-alive\n\n", true},
		{"another event after the terminal event", responsesPath, completed + textDelta, false},
		{
			"oversized terminal event", responsesPath,
			textDelta + "event: response.completed\ndata: {\"type\": \"response.completed\", \"response\": {\"output\": \"" + huge + "\"}}\n\n", true,
		},
		{
			"oversized terminal event named only by its data", responsesPath,
			"data: {\"type\": \"response.completed\", \"response\": {\"output\": \"" + huge + "\"}}\n\n", true,
		},
		{
			"oversized delta before the terminal event", responsesPath,
			"event: response.output_text.delta\ndata: {\"type\": \"response.output_text.delta\", \"delta\": \"" + huge + "\"}\n\n" + completed, true,
		},
		{
			"oversized delta, still streaming", responsesPath,
			"event: response.output_text.delta\ndata: {\"type\": \"response.output_text.delta\", \"delta\": \"" + huge + "\"}\n\n", false,
		},

		{"messages stop", messagesPath, blockDelta + messageStop, true},
		{"messages still streaming", messagesPath, blockDelta, false},
		{
			"message delta with a stop reason is not the end", messagesPath,
			"event: message_delta\ndata: {\"type\": \"message_delta\", \"delta\": {\"stop_reason\": \"end_turn\"}}\n\n", false,
		},
		{
			"generated text that reads like message stop", messagesPath,
			"event: content_block_delta\ndata: {\"type\": \"content_block_delta\", \"delta\": {\"type\": \"text_delta\", \"text\": \"message_stop\"}}\n\n", false,
		},

		{"responses event on a messages stream", messagesPath, completed, false},
		{"messages event on a responses stream", responsesPath, messageStop, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			whole := ForPath(tc.path)
			whole.Observe([]byte(tc.stream))
			if got := whole.Terminated(); got != tc.want {
				t.Errorf("stream observed in one piece: Terminated() = %v, want %v", got, tc.want)
			}

			// The network may split the stream anywhere.
			split := ForPath(tc.path)
			for i := 0; i < len(tc.stream); i += 7 {
				split.Observe([]byte(tc.stream[i:min(i+7, len(tc.stream))]))
			}
			if got := split.Terminated(); got != tc.want {
				t.Errorf("stream observed in 7-byte pieces: Terminated() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPathsWithoutATerminalEvent(t *testing.T) {
	for _, path := range []string{"/v1/embeddings", "/api/chat", "/api/generate", "/v1/models", ""} {
		detector := ForPath(path)
		if detector != nil {
			t.Errorf("ForPath(%q) returned a detector; that route has no event stream to follow", path)
		}
		detector.Observe([]byte(completed))
		if detector.Terminated() {
			t.Errorf("ForPath(%q): Terminated() = true for a route with no terminal event", path)
		}
	}
}

// Chat and text completion streams end with a "[DONE]" event. It counts once
// the event is dispatched, which is at the blank line that ends it: that is
// when a client's parser hands it over, so not before.
func TestDoneSentinel(t *testing.T) {
	const delta = "data: {\"choices\":[{\"delta\":{\"content\":\"pong\"}}]}\n\n"
	huge := strings.Repeat("x", 200<<10)

	cases := []struct {
		name   string
		stream string
		want   bool
	}{
		{"done event", delta + "data: [DONE]\n\n", true},
		{"done event alone", "data: [DONE]\n\n", true},
		{"still streaming", delta, false},
		{"empty", "", false},
		{"done line not yet dispatched", delta + "data: [DONE]\n", false},
		{"done line not yet ended", delta + "data: [DONE]", false},
		{"no space after the field name", delta + "data:[DONE]\n\n", true},
		{"carriage returns", delta + "data: [DONE]\r\n\r\n", true},
		{"keepalive comment after the done event", delta + "data: [DONE]\n\n: keep-alive\n\n", true},
		{"another event after the done event", delta + "data: [DONE]\n\n" + delta, false},
		{"generated text that reads like the marker", "data: {\"choices\":[{\"delta\":{\"content\":\"data: [DONE]\"}}]}\n\n", false},
		{"marker with more data in the same event", "data: [DONE]\ndata: more\n\n", false},
		{"marker in a comment", ": data: [DONE]\n\n", false},
		{"marker at the end of an oversized comment", ":" + huge + "data: [DONE]\n\n", false},
		{"marker at the end of an oversized data line", "data: " + huge + "[DONE]\n\n", false},
		{"oversized delta before the done event", "data: {\"x\":\"" + huge + "\"}\n\n" + "data: [DONE]\n\n", true},
		{"a typed terminal event is not this route's marker", completed, false},
	}
	for _, path := range []string{"/v1/chat/completions", "/v1/completions"} {
		for _, tc := range cases {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				whole := ForPath(path)
				whole.Observe([]byte(tc.stream))
				if got := whole.Terminated(); got != tc.want {
					t.Errorf("stream observed in one piece: Terminated() = %v, want %v", got, tc.want)
				}
				split := ForPath(path)
				for i := 0; i < len(tc.stream); i += 7 {
					split.Observe([]byte(tc.stream[i:min(i+7, len(tc.stream))]))
				}
				if got := split.Terminated(); got != tc.want {
					t.Errorf("stream observed in 7-byte pieces: Terminated() = %v, want %v", got, tc.want)
				}
			})
		}
	}
}

// The done sentinel belongs to chat and text completions only.
func TestDoneSentinelDoesNotEndATypedStream(t *testing.T) {
	for _, path := range []string{"/v1/responses", "/v1/messages"} {
		detector := ForPath(path)
		detector.Observe([]byte("data: [DONE]\n\n"))
		if detector.Terminated() {
			t.Errorf("ForPath(%q): a bare done event ended a stream that ends with a typed event", path)
		}
	}
}

// After its terminal event a stream may carry one "[DONE]" event, and like any
// event it counts when dispatched. Nothing else may follow but comments.
func TestEventsAfterTheTerminalEvent(t *testing.T) {
	const done = "data: [DONE]\n\n"
	for _, tc := range []struct {
		name, path, stream string
		want               bool
	}{
		{"typed stream, one done trailer", responsesPath, completed + done, true},
		{"typed stream, trailer not yet dispatched", responsesPath, completed + "data: [DONE]\n", false},
		{"typed stream, trailer that gains another data line", responsesPath, completed + "data: [DONE]\ndata: more\n\n", false},
		{"typed stream, two done trailers", responsesPath, completed + done + done, false},
		{"typed stream, trailer then a comment", responsesPath, completed + done + ": keep-alive\n\n", true},
		{"typed stream, named trailer", responsesPath, completed + "event: done\ndata: [DONE]\n\n", false},
		{"chat stream, a second done event", "/v1/chat/completions", done + done, true},
		{"chat stream, a third done event", "/v1/chat/completions", done + done + done, false},
		{"chat stream, a delta after the done event", "/v1/chat/completions", done + "data: {}\n\n", false},
		{"chat stream, a second done line not yet dispatched", "/v1/chat/completions", done + "data: [DONE]\n", false},
		{"chat stream, comments only", "/v1/chat/completions", done + ": a\n\n: b\n\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			detector := ForPath(tc.path)
			detector.Observe([]byte(tc.stream))
			if got := detector.Terminated(); got != tc.want {
				t.Errorf("Terminated() = %v, want %v", got, tc.want)
			}
		})
	}
}

// An event stream may begin with one byte order mark, which is not part of
// its first field name.
func TestLeadingByteOrderMark(t *testing.T) {
	const stream = "\ufeffdata: [DONE]\n\n"
	whole := ForPath("/v1/chat/completions")
	whole.Observe([]byte(stream))
	if !whole.Terminated() {
		t.Error("a stream that begins with a byte order mark never terminated")
	}
	split := ForPath("/v1/chat/completions")
	for i := 0; i < len(stream); i++ {
		split.Observe([]byte(stream[i : i+1]))
	}
	if !split.Terminated() {
		t.Error("a byte order mark split across reads was not skipped")
	}
	later := ForPath("/v1/chat/completions")
	later.Observe([]byte(": hello\n\ufeffdata: [DONE]\n\n"))
	if later.Terminated() {
		t.Error("a byte order mark after the first line was skipped")
	}
}
