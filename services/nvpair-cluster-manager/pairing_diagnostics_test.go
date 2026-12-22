// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

const (
	diagnosticTarget = "diagnostics.invalid:14321"
	diagnosticInvite = "fixture-correlation-marker"
	diagnosticBody   = "fixture-body-marker"
	diagnosticStatus = "fixture-status-marker"
	diagnosticCause  = "fixture-transport-marker"
)

type diagnosticTransport func(*http.Request) (*http.Response, error)

func (f diagnosticTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// diagnosticReply answers with code and body, with the media type a joiner
// sends: JSON for a 200, plain text (as http.Error writes it) otherwise.
func diagnosticReply(req *http.Request, code int, body string) *http.Response {
	header := http.Header{}
	if code == http.StatusOK {
		header.Set("Content-Type", "application/json")
	} else {
		header.Set("Content-Type", "text/plain; charset=utf-8")
	}
	return &http.Response{
		StatusCode: code,
		Status:     strconv.Itoa(code) + " " + diagnosticStatus,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func diagnosticClient(code int, body string) *http.Client {
	return &http.Client{Transport: diagnosticTransport(func(req *http.Request) (*http.Response, error) {
		return diagnosticReply(req, code, body), nil
	})}
}

// lockedLog is a log sink that can be read while a logger writes to it.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *lockedLog) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf.Reset()
}

// captureLog sends the standard logger to a fresh sink for the rest of the
// test and restores the previous sink afterwards. Tests in this package do not
// run in parallel.
func captureLog(t *testing.T) *lockedLog {
	t.Helper()
	sink := &lockedLog{}
	prev := log.Writer()
	log.SetOutput(sink)
	t.Cleanup(func() { log.SetOutput(prev) })
	return sink
}

// diagnosticExchange sends one request of phase through the reader that phase
// uses in production: the setup reader for an initial round, the Completion
// sender for completion, and the shared reader for cancel.
func diagnosticExchange(client *http.Client, phase string) ([]byte, error) {
	switch phase {
	case "initial":
		return postSetupRound(context.Background(), client, diagnosticTarget, diagnosticInvite, nil)
	case "completion":
		return (&completionSubmission{}).postCompletionBlob(client, diagnosticTarget, diagnosticInvite, nil)
	default:
		return postPairingBlob(context.Background(), client, diagnosticTarget, diagnosticInvite, phase, nil)
	}
}

func hasDiagnosticStatus(err error, phase, code string) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, phase) && strings.Contains(s, code) &&
		!strings.Contains(s, diagnosticBody) && !strings.Contains(s, diagnosticStatus)
}

func TestPairingDiagnosticPrivacy(t *testing.T) {
	for _, phase := range []string{"initial", "completion", "cancel"} {
		_, err := diagnosticExchange(diagnosticClient(http.StatusServiceUnavailable, diagnosticBody), phase)
		if !hasDiagnosticStatus(err, phase, "503") {
			t.Error(phase + " non-OK diagnostic")
		}

		// A JSON decoder can quote a byte from the body, and the base64
		// decoder reports an offset into the rejected field. Neither is
		// needed to diagnose a malformed pairing reply.
		_, err = diagnosticExchange(diagnosticClient(http.StatusOK, `{"msg":!}`), phase)
		if err == nil || strings.Contains(err.Error(), "'!'") || !errors.Is(err, errInvalidPairingResponse) {
			t.Error("malformed envelope diagnostic")
		}
		_, err = diagnosticExchange(diagnosticClient(http.StatusOK, `{"msg":"!"}`), phase)
		if err == nil || strings.Contains(err.Error(), "input byte") || !errors.Is(err, errInvalidPairingResponse) {
			t.Error("malformed message diagnostic")
		}
		blob, err := diagnosticExchange(diagnosticClient(http.StatusOK, `{"msg":"b2s="}`), phase)
		if err != nil || string(blob) != "ok" {
			t.Error("decoded success response")
		}
	}

	_, err := diagnosticExchange(diagnosticClient(http.StatusConflict, diagnosticBody), "initial")
	if !hasDiagnosticStatus(err, "initial", "409") {
		t.Error("plain conflict diagnostic")
	}
	var refused *pairingRejectedError
	if err == nil || errors.As(err, &refused) || !pairingWorthAnotherAddress(err) {
		t.Error("plain conflict fallback")
	}

	for _, op := range []string{"dial", "read"} {
		client := &http.Client{Transport: diagnosticTransport(func(*http.Request) (*http.Response, error) {
			return nil, &net.OpError{Op: op, Err: errors.New(diagnosticCause)}
		})}
		_, err := diagnosticExchange(client, "initial")
		var transportErr *net.OpError
		if !errors.As(err, &transportErr) || !pairingWorthAnotherAddress(err) ||
			pairingRequestMayHaveArrived(err) != (op == "read") {
			t.Error("transport fallback classification")
		}
	}
}

func TestPairingRefusalPrivacy(t *testing.T) {
	for _, reason := range []string{"already-clustered", diagnosticBody} {
		client := &http.Client{Transport: diagnosticTransport(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			respondPairingRejected(rec, reason)
			resp := rec.Result()
			if resp.StatusCode != http.StatusConflict || resp.Header.Get("Content-Type") != "application/json" {
				t.Error("refusal wire status and media type")
			}
			return resp, nil
		})}
		_, err := diagnosticExchange(client, "initial")
		var refused *pairingRejectedError
		if !errors.As(err, &refused) || refused.reason != reason {
			t.Fatal("refusal wire reason and error type")
		}
		// This is the actual stop condition used by the address walk. Do
		// not drive the walk itself: it probes the route before HTTP.
		if pairingWorthAnotherAddress(err) {
			t.Error("explicit refusal stops fallback")
		}
		if reason == diagnosticBody && strings.Contains(err.Error(), diagnosticBody) {
			t.Error("unrecognized refusal diagnostic")
		}
	}
}

func TestPairingCancelLogPrivacy(t *testing.T) {
	// These calls are synchronous, with no Manager.Run, codec, or background
	// hooks. The manager's own pairing transport stands in for the network, so
	// no other test's request can reach it; the log sink is replaced for this
	// test only. No t.Parallel.
	captured := captureLog(t)

	m := &Manager{}
	var cancelRequests atomic.Int32
	status := http.StatusServiceUnavailable
	m.pairingTransport = diagnosticTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		cancelRequests.Add(1)
		var sent pairingEnvelope
		if err := json.NewDecoder(req.Body).Decode(&sent); err != nil ||
			req.Method != http.MethodPost || req.URL.Path != pairingPath ||
			sent.InviteID != diagnosticInvite || sent.Phase != "cancel" || sent.Msg != "" {
			t.Error("cancel request wire envelope")
		}
		if status == http.StatusOK {
			return diagnosticReply(req, status, `{}`), nil
		}
		return diagnosticReply(req, status, diagnosticBody), nil
	})
	m.notifyJoinerCanceled(context.Background(), diagnosticTarget, diagnosticInvite)
	if s := captured.String(); strings.Contains(s, diagnosticBody) ||
		strings.Contains(s, diagnosticStatus) || strings.Contains(s, diagnosticTarget) ||
		strings.Contains(s, diagnosticInvite) {
		t.Error("cancel notification disclosure")
	}
	if s := captured.String(); !strings.Contains(s, "cancel") || !strings.Contains(s, "503") {
		t.Error("cancel notification status diagnostic")
	}
	captured.Reset()
	status = http.StatusOK
	m.notifyJoinerCanceled(context.Background(), diagnosticTarget, diagnosticInvite)
	if cancelRequests.Load() != 2 || captured.String() != "" {
		t.Error("successful cancel is quiet")
	}

	m.sessions = map[string]*pairingSession{
		diagnosticInvite: {inviteID: diagnosticInvite, role: roleJoiner},
	}
	m.invites = make(map[string]*Invite)
	rec := httptest.NewRecorder()
	body := `{"inviteId":"` + diagnosticInvite + `","phase":"cancel"}`
	m.handlePairing(rec, httptest.NewRequest(http.MethodPost, pairingPath, strings.NewReader(body)))
	inv, ok := m.getInvite(diagnosticInvite)
	_, live := m.getSession(diagnosticInvite)
	if rec.Code != http.StatusOK || !ok || inv.State != inviteStateCanceled || live {
		t.Error("unpublished cancel delivery")
	}
	if strings.Contains(captured.String(), diagnosticInvite) {
		t.Error("unpublished cancel logged")
	}

	captured.Reset()
	var terminalRequests atomic.Int32
	m.pairingTransport = diagnosticTransport(func(req *http.Request) (*http.Response, error) {
		req.Body.Close()
		terminalRequests.Add(1)
		return nil, &net.OpError{Op: "read", Err: errors.New(diagnosticCause)}
	})
	m.notifyInviterTerminal(diagnosticTarget, diagnosticInvite, "fail", "")
	if terminalRequests.Load() != 3 || !strings.Contains(captured.String(), "notify inviter") {
		t.Error("terminal notification retry diagnostic")
	}
	if s := captured.String(); strings.Contains(s, diagnosticCause) ||
		strings.Contains(s, diagnosticTarget) || strings.Contains(s, diagnosticInvite) {
		t.Error("terminal transport disclosure")
	}
}

// Every failure maps to one fixed category, and no category renders the
// underlying error, which can carry peer-supplied text or an endpoint.
func TestPairingFailureDiagnosticCategories(t *testing.T) {
	marker := errors.New(diagnosticBody)
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&pairingHTTPStatusError{phase: "initial", statusCode: http.StatusServiceUnavailable}, "HTTP status 503"},
		{&pairingRejectedError{reason: diagnosticBody}, "refused by peer"},
		{&url.Error{Op: "Post", URL: "http://" + diagnosticTarget, Err: marker}, "transport failed"},
		{errInvalidPairingResponse, "invalid pairing response"},
		{&completionAuthError{err: marker}, "PIN verification failed"},
		{errPairingAbandoned, "pairing abandoned"},
		{errPairingClusterGone, "pairing abandoned"},
		{errPairingDeadline, "setup deadline expired"},
		{marker, "exchange failed"},
	} {
		got := pairingFailureDiagnostic(tc.err)
		if got != tc.want {
			t.Error("failure diagnostic category")
		}
		if strings.Contains(got, diagnosticBody) || strings.Contains(got, diagnosticTarget) {
			t.Error("failure diagnostic disclosure")
		}
	}
}

// Only a first request that never connected, or that a direct, fully read
// reply answered with a definite service error, lets the same invite ID move
// to another address.
func TestPairingFirstRequestClassification(t *testing.T) {
	wrap := func(err error) error { return &url.Error{Op: "Post", URL: "http://" + diagnosticTarget, Err: err} }
	status := func(code int, complete bool) error {
		return &pairingHTTPStatusError{phase: "initial", statusCode: code, definite: complete}
	}
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{wrap(&net.OpError{Op: "dial", Net: "tcp", Err: errors.New(diagnosticCause)}), true},
		{wrap(&net.OpError{Op: "dial", Net: "tcp", Err: walkTimeout{}}), true},
		{wrap(&net.OpError{Op: "dial", Net: "tcp", Err: context.Canceled}), false},
		{status(http.StatusBadRequest, true), true},
		{status(http.StatusConflict, true), true},
		{status(http.StatusTooManyRequests, true), true},
		{status(http.StatusInternalServerError, true), true},
		{status(http.StatusInternalServerError, false), false},
		{status(http.StatusConflict, false), false},
		{status(http.StatusTemporaryRedirect, true), false},
		{status(http.StatusNotFound, true), false},
		{status(http.StatusBadGateway, true), false},
		{status(http.StatusServiceUnavailable, true), false},
		{status(http.StatusGatewayTimeout, true), false},
		{wrap(context.DeadlineExceeded), false},
		{wrap(&net.OpError{Op: "read", Net: "tcp", Err: errors.New(diagnosticCause)}), false},
		{wrap(io.ErrUnexpectedEOF), false},
		{&pairingRejectedError{reason: reasonAlreadyClustered}, false},
		{errInvalidPairingResponse, false},
		{errPairingAbandoned, false},
		{errPairingClusterGone, false},
		{errPairingDeadline, false},
	} {
		if pairingFirstRequestMayAdvance(tc.err) != tc.want {
			t.Error("first request classification")
		}
	}
}
