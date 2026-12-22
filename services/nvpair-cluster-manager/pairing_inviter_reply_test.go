// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// These tests exercise the pairing reply decoder through an in-memory
// RoundTripper: nothing listens or dials. Failure messages are fixed labels.

// replyBody yields data and then fails with err instead of ending cleanly, as
// a connection that drops in the middle of a reply does.
type replyBody struct {
	data string
	err  error
}

func (b *replyBody) Read(p []byte) (int, error) {
	if b.data == "" {
		return 0, b.err
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	return n, nil
}

func (b *replyBody) Close() error { return nil }

func replyClient(code int, contentType string, body io.ReadCloser) *http.Client {
	return &http.Client{Transport: diagnosticTransport(func(req *http.Request) (*http.Response, error) {
		header := http.Header{"Content-Type": {contentType}}
		return &http.Response{StatusCode: code, Status: http.StatusText(code), Header: header, Body: body, Request: req}, nil
	})}
}

// A setup reply is evidence only when it was read completely and within the
// body bound. A decodable prefix of a reply that failed or overflowed is
// neither a success nor a completed error. The setup reader is the only reader
// of the inviter's setup replies.
func TestPairingReplyBodyBounds(t *testing.T) {
	t.Run("ok_reply_read_failure", func(t *testing.T) {
		client := replyClient(http.StatusOK, "application/json", &replyBody{data: `{"msg":"b2s="}`, err: io.ErrUnexpectedEOF})
		if _, err := postSetupRound(context.Background(), client, diagnosticTarget, diagnosticInvite, nil); !errors.Is(err, errInvalidPairingResponse) {
			t.Error("incomplete reply accepted")
		}
	})
	t.Run("ok_reply_oversize", func(t *testing.T) {
		body := `{"msg":"b2s="}` + strings.Repeat(" ", maxBodyBytes)
		client := replyClient(http.StatusOK, "application/json", io.NopCloser(strings.NewReader(body)))
		if _, err := postSetupRound(context.Background(), client, diagnosticTarget, diagnosticInvite, nil); !errors.Is(err, errInvalidPairingResponse) {
			t.Error("oversize reply accepted")
		}
	})
	t.Run("status_reply_read_failure", func(t *testing.T) {
		client := replyClient(http.StatusInternalServerError, "text/plain; charset=utf-8", &replyBody{data: diagnosticBody, err: io.ErrUnexpectedEOF})
		_, err := postSetupRound(context.Background(), client, diagnosticTarget, diagnosticInvite, nil)
		var status *pairingHTTPStatusError
		if !errors.As(err, &status) || status.statusCode != http.StatusInternalServerError ||
			strings.Contains(err.Error(), diagnosticBody) {
			t.Error("incomplete status reply type")
		}
	})
	t.Run("refusal_kept", func(t *testing.T) {
		client := replyClient(http.StatusConflict, "application/json", io.NopCloser(strings.NewReader(`{"rejected":true,"reason":"already-clustered"}`)))
		_, err := postSetupRound(context.Background(), client, diagnosticTarget, diagnosticInvite, nil)
		var refused *pairingRejectedError
		if !errors.As(err, &refused) || refused.reason != reasonAlreadyClustered {
			t.Error("refusal reply type")
		}
	})
}

// countingReplyClient answers every request with a fresh reply from reply and
// counts the requests.
func countingReplyClient(requests *int, reply func() (int, io.ReadCloser)) *http.Client {
	return &http.Client{Transport: diagnosticTransport(func(req *http.Request) (*http.Response, error) {
		*requests++
		code, body := reply()
		return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: body, Request: req}, nil
	})}
}

// The strict setup reader does not change how the joiner's Completion and the
// inviter's cancel read their replies, nor how often Completion retries: those
// keep the reader they had before the setup reader existed.
func TestPairingReplyPhaseControls(t *testing.T) {
	broken := func() (int, io.ReadCloser) {
		return http.StatusOK, &replyBody{data: `{"msg":"b2s="}`, err: io.ErrUnexpectedEOF}
	}
	oversize := func() (int, io.ReadCloser) {
		return http.StatusOK, io.NopCloser(strings.NewReader(`{"msg":"b2s="}` + strings.Repeat(" ", maxBodyBytes)))
	}
	t.Run("completion_broken_ok", func(t *testing.T) {
		requests := 0
		blob, err := postPairingBlob(context.Background(), countingReplyClient(&requests, broken), diagnosticTarget, diagnosticInvite, "completion", nil)
		if err != nil || string(blob) != "ok" || requests != 1 {
			t.Error("completion reply regressed")
		}
	})
	t.Run("completion_oversize_ok", func(t *testing.T) {
		requests := 0
		blob, err := postPairingBlob(context.Background(), countingReplyClient(&requests, oversize), diagnosticTarget, diagnosticInvite, "completion", nil)
		if err != nil || string(blob) != "ok" || requests != 1 {
			t.Error("completion reply regressed")
		}
	})
	t.Run("cancel_broken_ok", func(t *testing.T) {
		requests := 0
		_, err := postPairingBlob(context.Background(), countingReplyClient(&requests, broken), diagnosticTarget, diagnosticInvite, "cancel", nil)
		if err != nil || requests != 1 {
			t.Error("cancel reply regressed")
		}
	})
	t.Run("completion_final_retry", func(t *testing.T) {
		// The final Completion message is retried only on failure.
		requests := 0
		blob, err := (&completionSubmission{}).postCompletionBlob(countingReplyClient(&requests, broken), diagnosticTarget, diagnosticInvite, []byte(`{"Type":6}`))
		if err != nil || string(blob) != "ok" || requests != 1 {
			t.Error("completion retry changed")
		}
	})
	t.Run("completion_plain_conflict", func(t *testing.T) {
		requests := 0
		conflict := func() (int, io.ReadCloser) {
			return http.StatusConflict, io.NopCloser(strings.NewReader("unknown or expired inviteId\n"))
		}
		_, err := postPairingBlob(context.Background(), countingReplyClient(&requests, conflict), diagnosticTarget, diagnosticInvite, "completion", nil)
		var status *pairingHTTPStatusError
		var refused *pairingRejectedError
		if !errors.As(err, &status) || status.statusCode != http.StatusConflict || errors.As(err, &refused) || requests != 1 {
			t.Error("completion conflict type")
		}
	})
}
