// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"eapnoob"
	"nvpair-shared/noderec"
	"nvpair-shared/reach"
)

// These fixtures drive the real inviter (cluster:invite-node) and the real
// joiner pairing handler as in-memory managers connected by walkNet, an
// http.RoundTripper that routes each request by its target to a scripted
// endpoint. The managers' own network boundaries are replaced: nothing
// listens, dials, resolves or probes reachability. Identities are synthetic
// and generated in memory; durable writes go to per-test temporary
// directories. Every job a test starts is joined before it ends, through
// channel gates and context cancellation rather than elapsed time. Failure
// messages are fixed labels: no invite ID, PIN or payload.

const (
	walkInviterIP  = "192.0.2.10" // TEST-NET-1 (RFC 5737): never routed
	walkJoinerIP   = "192.0.2.20"
	walkCluster    = "walk-cluster"
	walkBodyMarker = "walk-body-marker"
	// walkBound is the watchdog for work that must finish without waiting on
	// any timeout of the code under test.
	walkBound = 3 * time.Second
)

var (
	walkA = net.JoinHostPort("192.0.2.101", "14321")
	walkB = net.JoinHostPort("192.0.2.102", "14321")
	walkC = net.JoinHostPort("192.0.2.103", "14321")

	errWalkWire = errors.New("fixture: malformed pairing request")
)

// walkRequest is one request as it reached walkNet.
type walkRequest struct {
	target, phase, inviteID string
	msgType                 int // EAP-NOOB Type carried; -1 for none (a cancel or the final result)
	body                    []byte
	arrived                 time.Time
	deadline                time.Time // zero when the request carried no deadline
}

type walkEndpoint func(req *http.Request, env pairingEnvelope, body []byte) (*http.Response, error)

type walkNet struct {
	mu        sync.Mutex
	endpoints map[string]walkEndpoint
	requests  []walkRequest
	closed    map[string]int // replies the client finished with, by target and phase
	malformed int
	changed   chan struct{}
}

func newWalkNet() *walkNet {
	return &walkNet{endpoints: make(map[string]walkEndpoint), closed: make(map[string]int), changed: make(chan struct{})}
}

func (n *walkNet) set(target string, e walkEndpoint) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.endpoints[target] = e
}

// bump wakes every waitFor. The caller holds n.mu.
func (n *walkNet) bump() {
	close(n.changed)
	n.changed = make(chan struct{})
}

func walkMsgType(msg string) int {
	raw, err := base64.StdEncoding.DecodeString(msg)
	var head struct {
		Type *int `json:"Type"`
	}
	if err != nil || msg == "" || json.Unmarshal(raw, &head) != nil || head.Type == nil {
		return -1
	}
	return *head.Type
}

func (n *walkNet) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	var env pairingEnvelope
	if err != nil || req.Method != http.MethodPost || req.URL.Path != pairingPath || json.Unmarshal(body, &env) != nil {
		n.mu.Lock()
		n.malformed++
		n.bump()
		n.mu.Unlock()
		return nil, errWalkWire
	}
	rec := walkRequest{target: req.URL.Host, phase: env.Phase, inviteID: env.InviteID,
		msgType: walkMsgType(env.Msg), body: body, arrived: time.Now()}
	rec.deadline, _ = req.Context().Deadline()
	n.mu.Lock()
	n.requests = append(n.requests, rec)
	endpoint := n.endpoints[rec.target]
	n.bump()
	n.mu.Unlock()
	if endpoint == nil {
		return nil, walkRefused()
	}
	resp, err := endpoint(req, env, body)
	if resp != nil {
		key := rec.target + "/" + rec.phase
		resp.Body = &walkReplyBody{ReadCloser: resp.Body, onClose: func() {
			n.mu.Lock()
			n.closed[key]++
			n.bump()
			n.mu.Unlock()
		}}
	}
	return resp, err
}

type walkReplyBody struct {
	io.ReadCloser
	once    sync.Once
	onClose func()
}

func (b *walkReplyBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.onClose)
	return err
}

// countLocked counts requests to target in phase ("" for any). The caller
// holds n.mu.
func (n *walkNet) countLocked(target, phase string) int {
	count := 0
	for _, r := range n.requests {
		if r.target == target && (phase == "" || r.phase == phase) {
			count++
		}
	}
	return count
}

func (n *walkNet) count(target, phase string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.countLocked(target, phase)
}

func (n *walkNet) all() []walkRequest {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]walkRequest(nil), n.requests...)
}

// closedCount counts the replies from target in phase that the client closed:
// the request is then finished on the sending side.
func (n *walkNet) closedCount(target, phase string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.closed[target+"/"+phase]
}

// waitFor blocks until cond holds, or bound passes. cond runs under n.mu.
func (n *walkNet) waitFor(bound time.Duration, cond func() bool) bool {
	timer := time.NewTimer(bound)
	defer timer.Stop()
	for {
		n.mu.Lock()
		if cond() {
			n.mu.Unlock()
			return true
		}
		changed := n.changed
		n.mu.Unlock()
		select {
		case <-changed:
		case <-timer.C:
			return false
		}
	}
}

func walkRefused() error { return &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED} }

type walkTimeout struct{}

func (walkTimeout) Error() string   { return "i/o timeout" }
func (walkTimeout) Timeout() bool   { return true }
func (walkTimeout) Temporary() bool { return true }

func walkReply(req *http.Request, code int, contentType string, body io.ReadCloser) *http.Response {
	header := http.Header{}
	if contentType != "" {
		header.Set("Content-Type", contentType)
	}
	return &http.Response{StatusCode: code, Status: strconv.Itoa(code) + " " + http.StatusText(code),
		Header: header, Body: body, Request: req, ProtoMajor: 1, ProtoMinor: 1}
}

func walkStatus(code int, body string) walkEndpoint {
	return func(req *http.Request, _ pairingEnvelope, _ []byte) (*http.Response, error) {
		return walkReply(req, code, "text/plain", io.NopCloser(strings.NewReader(body))), nil
	}
}

func walkJSON(code int, body string) walkEndpoint {
	return func(req *http.Request, _ pairingEnvelope, _ []byte) (*http.Response, error) {
		return walkReply(req, code, "application/json", io.NopCloser(strings.NewReader(body))), nil
	}
}

func walkEnvelope(out pairingEnvelope) walkEndpoint {
	body, _ := json.Marshal(out)
	return walkJSON(http.StatusOK, string(body))
}

// walkNoop answers everything with the empty envelope, as a joiner answers a
// cancel for an ID it does not hold.
var walkNoop = walkEnvelope(pairingEnvelope{})

func walkFailure(err error) walkEndpoint {
	return func(*http.Request, pairingEnvelope, []byte) (*http.Response, error) { return nil, err }
}

// walkFailingStatus answers with code and a body that breaks off.
func walkFailingStatus(code int) walkEndpoint {
	return func(req *http.Request, _ pairingEnvelope, _ []byte) (*http.Response, error) {
		return walkReply(req, code, "text/plain", &replyBody{data: walkBodyMarker, err: io.ErrUnexpectedEOF}), nil
	}
}

func walkRedirect(to string) walkEndpoint {
	return func(req *http.Request, _ pairingEnvelope, _ []byte) (*http.Response, error) {
		resp := walkReply(req, http.StatusTemporaryRedirect, "", io.NopCloser(strings.NewReader("")))
		resp.Header.Set("Location", peerURL("http", to, pairingPath))
		return resp, nil
	}
}

// walkReplyWith answers with code, content type and a body that, when broken,
// fails after its data instead of ending cleanly.
func walkReplyWith(code int, contentType, body string, broken bool) walkEndpoint {
	return func(req *http.Request, _ pairingEnvelope, _ []byte) (*http.Response, error) {
		if broken {
			return walkReply(req, code, contentType, &replyBody{data: body, err: io.ErrUnexpectedEOF}), nil
		}
		return walkReply(req, code, contentType, io.NopCloser(strings.NewReader(body))), nil
	}
}

// walkHTTPError answers through the real http.Error, as the joiner answers a
// plain service error.
func walkHTTPError(code int, text string) walkEndpoint {
	return func(req *http.Request, _ pairingEnvelope, _ []byte) (*http.Response, error) {
		rec := httptest.NewRecorder()
		http.Error(rec, text, code)
		return walkReply(req, rec.Code, rec.Header().Get("Content-Type"), io.NopCloser(bytes.NewReader(rec.Body.Bytes()))), nil
	}
}

// walkObserveCancel runs fn when a cancel arrives, before next handles it.
func walkObserveCancel(next walkEndpoint, fn func(env pairingEnvelope)) walkEndpoint {
	return func(req *http.Request, env pairingEnvelope, body []byte) (*http.Response, error) {
		if env.Phase == "cancel" {
			fn(env)
		}
		return next(req, env, body)
	}
}

const walkRefusalBody = `{"inviteId":"","phase":"","msg":"","rejected":true,"reason":"already-clustered"}`

// walkUnresponsive holds every request until release, or until the request's
// own context ends.
func walkUnresponsive(release <-chan struct{}) walkEndpoint {
	return func(req *http.Request, _ pairingEnvelope, _ []byte) (*http.Response, error) {
		select {
		case <-release:
			return nil, io.ErrUnexpectedEOF
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}
}

func walkByPhase(initial, cancel walkEndpoint) walkEndpoint {
	return func(req *http.Request, env pairingEnvelope, body []byte) (*http.Response, error) {
		if env.Phase == "cancel" {
			return cancel(req, env, body)
		}
		return initial(req, env, body)
	}
}

// walkJoinerAt serves j's real pairing handler.
func walkJoinerAt(j *Manager) walkEndpoint {
	return func(req *http.Request, _ pairingEnvelope, body []byte) (*http.Response, error) {
		r := httptest.NewRequestWithContext(req.Context(), http.MethodPost, pairingPath, bytes.NewReader(body))
		r.RemoteAddr = net.JoinHostPort(walkInviterIP, "40000")
		rec := httptest.NewRecorder()
		j.handlePairing(rec, r)
		return walkReply(req, rec.Code, rec.Header().Get("Content-Type"), io.NopCloser(bytes.NewReader(rec.Body.Bytes()))), nil
	}
}

// walkLosePublishingReply loses the reply to the request on which j showed
// the invitation: j processed it, its reply never arrives. Later requests go
// to after, or on to next when after is nil.
func walkLosePublishingReply(j *Manager, next, after walkEndpoint) (walkEndpoint, *atomic.Bool) {
	lost := &atomic.Bool{}
	return func(req *http.Request, env pairingEnvelope, body []byte) (*http.Response, error) {
		if lost.Load() && after != nil {
			return after(req, env, body)
		}
		resp, err := next(req, env, body)
		if env.Phase == "initial" && !lost.Load() {
			if inv, ok := j.getInvite(env.InviteID); ok && inv.State == inviteStatePending {
				lost.Store(true)
				return nil, io.ErrUnexpectedEOF
			}
		}
		return resp, err
	}, lost
}

// walkAfterFinal runs fn once the endpoint has handled the final setup
// message, before its reply is returned.
func walkAfterFinal(next walkEndpoint, fn func(env pairingEnvelope)) walkEndpoint {
	return func(req *http.Request, env pairingEnvelope, body []byte) (*http.Response, error) {
		resp, err := next(req, env, body)
		if env.Phase == "initial" && walkMsgType(env.Msg) < 0 {
			fn(env)
		}
		return resp, err
	}
}

// walkOnFirst runs fn when the first setup request arrives, before next.
func walkOnFirst(next walkEndpoint, fn func(env pairingEnvelope)) walkEndpoint {
	var once sync.Once
	return func(req *http.Request, env pairingEnvelope, body []byte) (*http.Response, error) {
		if env.Phase == "initial" {
			once.Do(func() { fn(env) })
		}
		return next(req, env, body)
	}
}

// walkHold holds the setup request numbered round (1-based) until release,
// signaling held when it arrives.
func walkHold(next walkEndpoint, round int, held chan<- struct{}, release <-chan struct{}) walkEndpoint {
	var seen atomic.Int32
	return func(req *http.Request, env pairingEnvelope, body []byte) (*http.Response, error) {
		if env.Phase == "initial" && int(seen.Add(1)) == round {
			close(held)
			select {
			case <-release:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		return next(req, env, body)
	}
}

// walkLegacyJoiner is a synthetic joiner that answers every setup round with
// its protocol reply, as an older joiner does even after it vetoed the
// invitation, and answers the final message with final.
func walkLegacyJoiner(t *testing.T, final walkEndpoint) walkEndpoint {
	t.Helper()
	info, err := (&PairingInfo{V: pairingInfoVersion, NodeUUID: "legacy-joiner", NodeID: "legacy-joiner",
		Name: "Legacy joiner", AdmissionEpoch: 1}).toMap()
	if err != nil {
		t.Fatal("fixture identity")
	}
	var mu sync.Mutex
	peers := make(map[string]*eapnoob.Peer)
	return func(req *http.Request, env pairingEnvelope, body []byte) (*http.Response, error) {
		if env.Phase == "cancel" {
			return walkNoop(req, env, body)
		}
		if walkMsgType(env.Msg) < 0 {
			return final(req, env, body)
		}
		msg, err := base64.StdEncoding.DecodeString(env.Msg)
		if err != nil {
			return walkStatus(http.StatusBadRequest, "invalid msg encoding")(req, env, body)
		}
		mu.Lock()
		peer := peers[env.InviteID]
		if peer == nil {
			peer = newPairingPeer(info)
			peers[env.InviteID] = peer
		}
		out, rerr := peer.Receive(msg)
		mu.Unlock()
		if rerr != nil || out.Err != nil {
			return walkStatus(http.StatusBadRequest, "invalid EAP-NOOB message")(req, env, body)
		}
		return walkEnvelope(pairingEnvelope{Msg: base64.StdEncoding.EncodeToString(out.Send)})(req, env, body)
	}
}

type walkFixture struct {
	inviter  *Manager
	capture  *terminalNotificationCapture
	net      *walkNet
	logs     *lockedLog
	calls    int
	releases []func()

	reachMu    sync.Mutex
	reachDials []time.Duration // time left to each probe's deadline when it began
}

func walkIdentity(t *testing.T, host string) *NodeIdentity {
	t.Helper()
	uuid, err := newUUIDv4()
	if err != nil {
		t.Fatal("fixture identity")
	}
	cert, _, err := generateLeaf(uuid, host)
	if err != nil {
		t.Fatal("fixture identity")
	}
	return &NodeIdentity{NodeUUID: uuid, NodeID: host, Name: host, CertPEM: cert}
}

func walkCodec(t *testing.T, m *Manager) *terminalNotificationCapture {
	t.Helper()
	capture := &terminalNotificationCapture{}
	capture.codec = NewCodec(struct {
		io.Reader
		io.Writer
	}{bytes.NewReader(nil), &capture.frames})
	m.codec = capture.codec
	t.Cleanup(func() { _ = capture.codec.Close() })
	return capture
}

// newWalkFixture is an inviter in its own cluster whose pairing network is
// walkNet. Its reachability probes are refused and record their bound.
func newWalkFixture(t *testing.T) *walkFixture {
	t.Helper()
	f := &walkFixture{logs: captureLog(t), net: newWalkNet()}
	f.inviter = &Manager{
		clusterDir: t.TempDir(), port: defaultPort, identity: walkIdentity(t, "inviter.invalid"),
		clusterID: walkCluster, clusterFriendlyName: "Walk cluster",
		admissionClusterID: walkCluster, admissionEpoch: 1, admissionCounter: 1,
		members: make(map[string]*ClusterNode), invites: make(map[string]*Invite),
		sessions: make(map[string]*pairingSession), peerAddrs: reach.NewChooser(),
		pairingTransport: f.net,
		localRoute:       func(context.Context, string) string { return walkInviterIP },
	}
	f.inviter.reachDial = func(ctx context.Context, _ string) error {
		deadline, _ := ctx.Deadline()
		f.reachMu.Lock()
		defer f.reachMu.Unlock()
		f.reachDials = append(f.reachDials, time.Until(deadline))
		return walkRefused()
	}
	f.capture = walkCodec(t, f.inviter)
	t.Cleanup(func() {
		f.net.mu.Lock()
		defer f.net.mu.Unlock()
		if f.net.malformed != 0 {
			t.Error("fixture wire")
		}
	})
	return f
}

// joiner is an unclustered in-memory joiner.
func (f *walkFixture) joiner(t *testing.T) (*Manager, *terminalNotificationCapture) {
	t.Helper()
	j := &Manager{
		clusterDir: t.TempDir(), port: defaultPort, identity: walkIdentity(t, "joiner.invalid"),
		members: make(map[string]*ClusterNode), invites: make(map[string]*Invite),
		sessions: make(map[string]*pairingSession), peerAddrs: reach.NewChooser(),
		localRoute: func(context.Context, string) string { return walkJoinerIP },
	}
	return j, walkCodec(t, j)
}

// gate returns a channel and its release; cleanup releases it as well.
func (f *walkFixture) gate() (<-chan struct{}, func()) {
	ch := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(ch) }) }
	f.releases = append(f.releases, release)
	return ch, release
}

func (f *walkFixture) releaseAll() {
	for _, release := range f.releases {
		release()
	}
}

// budget returns setup and total contexts of the given lengths; cleanup
// cancels them as well.
func (f *walkFixture) budget(setupIn, totalIn time.Duration) (setup, total context.Context, cancelSetup, cancelTotal context.CancelFunc) {
	total, cancelTotal = context.WithTimeout(context.Background(), totalIn)
	setup, cancelSetup = context.WithTimeout(total, setupIn)
	f.releases = append(f.releases, cancelSetup, cancelTotal)
	return setup, total, cancelSetup, cancelTotal
}

// defaultBudget is the production invitation budget.
func (f *walkFixture) defaultBudget() (setup, total context.Context) {
	setup, total, cancel := newInviteBudget()
	f.releases = append(f.releases, cancel)
	return setup, total
}

// start runs the real invite path in the background and returns its request
// ID and completion. Cleanup releases every gate and budget, then joins it.
func (f *walkFixture) start(t *testing.T, setup, total context.Context, endpoints ...string) (string, <-chan struct{}) {
	t.Helper()
	f.calls++
	id := strconv.Itoa(600 + f.calls)
	raw := json.RawMessage(id)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.inviter.inviteAtEndpoints(setup, total, &Message{JSONRPC: "2.0", ID: &raw, Method: "cluster:invite-node"}, nil, frozenAt(endpoints...))
	}()
	t.Cleanup(func() {
		f.releaseAll()
		select {
		case <-done:
		case <-time.After(5 * walkBound):
			t.Error("walk join")
		}
	})
	return id, done
}

type walkOutcome struct {
	inviteID string
	state    InviteState
	pin      string
	reason   string
}

func (f *walkFixture) result(t *testing.T, id string) walkOutcome {
	t.Helper()
	for _, frame := range decodedFrames(t, f.capture) {
		if frame.ID == nil || string(*frame.ID) != id {
			continue
		}
		var r struct {
			InviteID string      `json:"inviteId"`
			State    InviteState `json:"state"`
			Pin      string      `json:"pin"`
			Reason   string      `json:"reason"`
		}
		if frame.Error != nil || json.Unmarshal(frame.Result, &r) != nil {
			t.Fatal("fixture invite result")
		}
		return walkOutcome{r.InviteID, r.State, r.Pin, r.Reason}
	}
	t.Fatal("fixture invite result")
	return walkOutcome{}
}

func walkAwait(done <-chan struct{}, bound time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(bound):
		return false
	}
}

// invite runs the real invite path to completion and returns its result.
func (f *walkFixture) invite(t *testing.T, setup, total context.Context, endpoints ...string) walkOutcome {
	t.Helper()
	id, done := f.start(t, setup, total, endpoints...)
	if !walkAwait(done, walkBound) {
		t.Fatal("walk watchdog")
	}
	return f.result(t, id)
}

// expectEnded checks the invitation ended in state without a PIN or session.
func (f *walkFixture) expectEnded(t *testing.T, got walkOutcome, state InviteState) {
	t.Helper()
	if got.state != state || got.pin != "" {
		t.Fatal("walk result")
	}
	if inv, ok := f.inviter.getInvite(got.inviteID); !ok || inv.State != state || inv.Pin != nil {
		t.Fatal("failed walk residue")
	}
	if _, live := f.inviter.getSession(got.inviteID); live {
		t.Fatal("failed walk residue")
	}
}

// expectPending checks the invitation was published with its PIN.
func (f *walkFixture) expectPending(t *testing.T, got walkOutcome) {
	t.Helper()
	if got.state != inviteStatePending || got.pin == "" {
		t.Fatal("walk result")
	}
	inv, ok := f.inviter.getInvite(got.inviteID)
	sess, live := f.inviter.getSession(got.inviteID)
	if !ok || inv.State != inviteStatePending || inv.Pin == nil || *inv.Pin != got.pin || !live || !sess.initialDone {
		t.Fatal("walk result")
	}
}

func (f *walkFixture) expectQuietLogs(t *testing.T, pin string) {
	t.Helper()
	if s := f.logs.String(); strings.Contains(s, walkBodyMarker) || (pin != "" && strings.Contains(s, pin)) {
		t.Fatal("walk log disclosure")
	}
}

// expectWalkDismissed checks a joiner that showed inviteID dismissed it.
func expectWalkDismissed(t *testing.T, j *Manager, capture *terminalNotificationCapture, inviteID string) {
	t.Helper()
	methods := methodsOf(t, decodedFrames(t, capture), inviteID)
	if len(methods) != 2 || methods[0] != "cluster:invite-received" || methods[1] != "cluster:invite-canceled" {
		t.Fatal("joiner not dismissed")
	}
	if inv, ok := j.getInvite(inviteID); !ok || inv.State != inviteStateCanceled {
		t.Fatal("joiner not dismissed")
	}
	if _, live := j.getSession(inviteID); live {
		t.Fatal("joiner not dismissed")
	}
	for _, n := range j.snapshotNodes() {
		if n.State == statePendingInbound {
			t.Fatal("joiner not dismissed")
		}
	}
}

// expectWalkShown checks a joiner shows inviteID once and still holds it.
func expectWalkShown(t *testing.T, j *Manager, capture *terminalNotificationCapture, inviteID string) {
	t.Helper()
	methods := methodsOf(t, decodedFrames(t, capture), inviteID)
	inv, ok := j.getInvite(inviteID)
	_, live := j.getSession(inviteID)
	if len(methods) != 1 || methods[0] != "cluster:invite-received" || !ok || inv.State != inviteStatePending || !live {
		t.Fatal("joiner notifications")
	}
}

// frozenAt gives numeric addresses as frozen endpoints, each its own name.
func frozenAt(addrs ...string) []pairingEndpoint {
	endpoints := make([]pairingEndpoint, len(addrs))
	for i, addr := range addrs {
		endpoints[i] = pairingEndpoint{addr: addr, name: addr}
	}
	return endpoints
}

// walkOnlyInvite returns the one live inviter session's invite ID.
func walkOnlyInvite(t *testing.T, m *Manager) string {
	t.Helper()
	m.sessMu.Lock()
	defer m.sessMu.Unlock()
	if len(m.sessions) != 1 {
		t.Fatal("fixture hold")
	}
	for id := range m.sessions {
		return id
	}
	return ""
}

// A first request that proves nothing reached the endpoint (the connection
// was refused or its connect timed out), or that a direct, fully read reply
// answered with a definite service error, lets the same invite ID continue
// at the next address, with no cancel to anyone.
func TestInviterWalkFallback(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first walkEndpoint
	}{
		{"refused_dial", nil},
		{"timed_out_dial", walkFailure(&net.OpError{Op: "dial", Net: "tcp", Err: walkTimeout{}})},
		{"status_400", walkStatus(http.StatusBadRequest, walkBodyMarker)},
		{"status_409", walkStatus(http.StatusConflict, walkBodyMarker)},
		{"status_429", walkStatus(http.StatusTooManyRequests, walkBodyMarker)},
		{"status_500", walkStatus(http.StatusInternalServerError, walkBodyMarker)},
		{"status_409_http_error", walkHTTPError(http.StatusConflict, "invite no longer pending")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWalkFixture(t)
			j, jc := f.joiner(t)
			if tc.first != nil {
				f.net.set(walkA, tc.first)
			}
			f.net.set(walkB, walkJoinerAt(j))
			setup, total := f.defaultBudget()

			got := f.invite(t, setup, total, walkA, walkB)

			if f.net.count(walkA, "cancel")+f.net.count(walkB, "cancel") != 0 {
				t.Fatal("fallback dismissed a definite error")
			}
			f.expectPending(t, got)
			if f.net.count(walkA, "initial") != 1 {
				t.Fatal("fallback request count")
			}
			expectWalkShown(t, j, jc, got.inviteID)
			f.expectQuietLogs(t, got.pin)
		})
	}

	t.Run("both_eligible", func(t *testing.T) {
		f := newWalkFixture(t)
		f.net.set(walkB, walkStatus(http.StatusInternalServerError, walkBodyMarker))
		setup, total := f.defaultBudget()

		got := f.invite(t, setup, total, walkA, walkB)

		if f.net.count(walkA, "cancel")+f.net.count(walkB, "cancel") != 0 {
			t.Fatal("fallback dismissed a definite error")
		}
		f.expectEnded(t, got, inviteStateFailed)
		if f.net.count(walkA, "initial") != 1 || f.net.count(walkB, "initial") != 1 {
			t.Fatal("fallback request count")
		}
		f.expectQuietLogs(t, "")
	})
}

// Anything else on a first request may have reached the endpoint, and the
// joiner there may hold state for the invite ID. The invitation ends, that
// endpoint alone receives one dismissal (publication was not yet possible),
// and no other address is contacted under the same ID.
func TestInviterWalkStopsOnAmbiguity(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first walkEndpoint
	}{
		{"generic_deadline", walkFailure(context.DeadlineExceeded)},
		{"read_failure", walkFailure(io.ErrUnexpectedEOF)},
		{"incomplete_status", walkFailingStatus(http.StatusInternalServerError)},
		{"oversize_status", walkStatus(http.StatusInternalServerError, strings.Repeat(" ", maxBodyBytes+1))},
		{"gateway_502", walkStatus(http.StatusBadGateway, walkBodyMarker)},
		{"gateway_503", walkStatus(http.StatusServiceUnavailable, walkBodyMarker)},
		{"gateway_504", walkStatus(http.StatusGatewayTimeout, walkBodyMarker)},
		{"malformed_ok", walkJSON(http.StatusOK, "{")},
		{"empty_first_reply", walkNoop},
		{"conflict_malformed_json", walkReplyWith(http.StatusConflict, "application/json", `{"rejected":tru`, false)},
		{"conflict_json_text", walkReplyWith(http.StatusConflict, "text/plain; charset=utf-8", `{"reason":"x"}`, false)},
		{"conflict_empty_body", walkReplyWith(http.StatusConflict, "text/plain; charset=utf-8", "", false)},
		{"conflict_without_refusal", walkReplyWith(http.StatusConflict, "application/json", `{"rejected":false}`, false)},
		{"conflict_non_text", walkReplyWith(http.StatusConflict, "application/octet-stream", "\x00\x01", false)},
		{"conflict_no_media_type", walkReplyWith(http.StatusConflict, "", "invite no longer pending\n", false)},
		{"refusal_read_failure", walkReplyWith(http.StatusConflict, "application/json", walkRefusalBody, true)},
		{"refusal_oversize", walkReplyWith(http.StatusConflict, "application/json", walkRefusalBody+strings.Repeat(" ", maxBodyBytes), false)},
		{"conflict_bom_refusal", walkReplyWith(http.StatusConflict, "text/plain; charset=utf-8", "\ufeff"+walkRefusalBody, false)},
		{"conflict_format_prefixed", walkReplyWith(http.StatusConflict, "text/plain; charset=utf-8", "\u200b"+`{"reason":"x"}`, false)},
		{"refusal_null_reason", walkJSON(http.StatusConflict, `{"rejected":true,"reason":null}`)},
		{"refusal_null_msg", walkJSON(http.StatusConflict, `{"msg":null,"rejected":true,"reason":"already-clustered"}`)},
		{"refusal_duplicate", walkJSON(http.StatusConflict, `{"rejected":false,"rejected":true,"reason":"already-clustered"}`)},
		{"refusal_case_variant", walkJSON(http.StatusConflict, `{"Rejected":true,"reason":"already-clustered"}`)},
		{"refusal_escaped_name", walkJSON(http.StatusConflict, `{"r\u0065jected":true,"reason":"already-clustered"}`)},
		{"refusal_null_invite", walkJSON(http.StatusConflict, `{"inviteId":null,"rejected":true,"reason":"already-clustered"}`)},
		{"refusal_wrong_type", walkJSON(http.StatusConflict, `{"rejected":true,"reason":5}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWalkFixture(t)
			j, jc := f.joiner(t)
			f.net.set(walkA, tc.first)
			f.net.set(walkB, walkJoinerAt(j))
			setup, total := f.defaultBudget()

			got := f.invite(t, setup, total, walkA, walkB)

			if f.net.count(walkB, "") != 0 {
				t.Fatal("ambiguous failure advanced")
			}
			f.expectEnded(t, got, inviteStateFailed)
			if f.net.count(walkA, "initial") != 1 || f.net.count(walkA, "cancel") != 1 {
				t.Fatal("ambiguous attempt not dismissed")
			}
			if len(methodsOf(t, decodedFrames(t, jc), "")) != 0 {
				t.Fatal("joiner notifications")
			}
			f.expectQuietLogs(t, "")
		})
	}

	t.Run("redirect", func(t *testing.T) {
		f := newWalkFixture(t)
		j, _ := f.joiner(t)
		f.net.set(walkA, walkRedirect(walkB))
		f.net.set(walkB, walkJoinerAt(j))
		setup, total := f.defaultBudget()

		got := f.invite(t, setup, total, walkA, walkB)

		if f.net.count(walkB, "") != 0 {
			t.Fatal("redirect followed")
		}
		f.expectEnded(t, got, inviteStateFailed)
		if f.net.count(walkA, "initial") != 1 || f.net.count(walkA, "cancel") != 1 {
			t.Fatal("ambiguous attempt not dismissed")
		}
	})

	// A joiner that vetoes publication on the request that would show the
	// invitation refuses there: the refusal stands, with its reason, and
	// nothing was shown to dismiss.
	t.Run("refusal_at_publication", func(t *testing.T) {
		f := newWalkFixture(t)
		j, jc := f.joiner(t)
		joiner := walkJoinerAt(j)
		f.net.set(walkA, func(req *http.Request, env pairingEnvelope, body []byte) (*http.Response, error) {
			if env.Phase == "initial" && walkMsgType(env.Msg) == eapNoobKeyExchangeFixture {
				j.setClusterIdentity("walk-joiner-cluster", "Joiner")
			}
			return joiner(req, env, body)
		})
		f.net.set(walkB, walkNoop)
		setup, total := f.defaultBudget()

		got := f.invite(t, setup, total, walkA, walkB)

		if got.state != inviteStateRejected || got.reason != reasonAlreadyClustered || f.net.count(walkB, "") != 0 ||
			f.net.count(walkA, "cancel") != 0 || f.net.count(walkA, "initial") != 3 {
			t.Fatal("refusal result")
		}
		f.expectEnded(t, got, inviteStateRejected)
		if _, live := j.getSession(got.inviteID); live || len(methodsOf(t, decodedFrames(t, jc), "")) != 0 {
			t.Fatal("joiner notifications")
		}
	})

	t.Run("refusal", func(t *testing.T) {
		f := newWalkFixture(t)
		j, _ := f.joiner(t)
		f.net.set(walkA, walkJSON(http.StatusConflict, `{"rejected":true,"reason":"already-clustered"}`))
		f.net.set(walkB, walkJoinerAt(j))
		setup, total := f.defaultBudget()

		got := f.invite(t, setup, total, walkA, walkB)

		if got.reason != reasonAlreadyClustered || f.net.count(walkB, "") != 0 || f.net.count(walkA, "cancel") != 0 {
			t.Fatal("refusal result")
		}
		f.expectEnded(t, got, inviteStateRejected)
	})
}

// The reply to the request on which the joiner showed the invitation is lost.
// The ID is never set up again elsewhere: the invitation fails, the attempted
// endpoint and the first untried endpoint receive one dismissal each (the
// joiner may be reachable only there), and a fresh invitation succeeds.
func TestInviterWalkLostPublication(t *testing.T) {
	t.Run("same_joiner", func(t *testing.T) {
		f := newWalkFixture(t)
		j, jc := f.joiner(t)
		first, lost := walkLosePublishingReply(j, walkJoinerAt(j), walkFailure(io.ErrUnexpectedEOF))
		f.net.set(walkA, first)
		f.net.set(walkB, walkJoinerAt(j))
		setup, total := f.defaultBudget()

		got := f.invite(t, setup, total, walkA, walkB)

		if !lost.Load() {
			t.Fatal("fixture lost no reply")
		}
		if f.net.count(walkB, "initial") != 0 {
			t.Fatal("same-ID setup after ambiguity")
		}
		f.expectEnded(t, got, inviteStateFailed)
		if f.net.count(walkA, "cancel") != 1 || f.net.count(walkB, "cancel") != 1 {
			t.Fatal("lost publication not dismissed")
		}
		expectWalkDismissed(t, j, jc, got.inviteID)

		setup, total = f.defaultBudget()
		fresh := f.invite(t, setup, total, walkB)
		if fresh.inviteID == got.inviteID {
			t.Fatal("fresh invitation reused the ID")
		}
		f.expectPending(t, fresh)
		expectWalkShown(t, j, jc, fresh.inviteID)
		f.expectQuietLogs(t, fresh.pin)
	})

	t.Run("different_joiner", func(t *testing.T) {
		f := newWalkFixture(t)
		stale, staleCapture := f.joiner(t)
		other, otherCapture := f.joiner(t)
		first, lost := walkLosePublishingReply(stale, walkJoinerAt(stale), nil)
		f.net.set(walkA, first)
		f.net.set(walkB, walkJoinerAt(other))
		setup, total := f.defaultBudget()

		got := f.invite(t, setup, total, walkA, walkB)

		if !lost.Load() {
			t.Fatal("fixture lost no reply")
		}
		if f.net.count(walkB, "initial") != 0 {
			t.Fatal("same-ID setup after ambiguity")
		}
		f.expectEnded(t, got, inviteStateFailed)
		if f.net.count(walkA, "cancel") != 1 || f.net.count(walkB, "cancel") != 1 {
			t.Fatal("lost publication not dismissed")
		}
		expectWalkDismissed(t, stale, staleCapture, got.inviteID)
		// The other joiner received only a cancel for an ID it never held.
		_, recorded := other.getInvite(got.inviteID)
		_, live := other.getSession(got.inviteID)
		if recorded || live || len(methodsOf(t, decodedFrames(t, otherCapture), "")) != 0 {
			t.Fatal("other joiner kept old ID")
		}

		setup, total = f.defaultBudget()
		fresh := f.invite(t, setup, total, walkB)
		if fresh.inviteID == got.inviteID {
			t.Fatal("fresh invitation reused the ID")
		}
		f.expectPending(t, fresh)
		expectWalkShown(t, other, otherCapture, fresh.inviteID)

		// Old-ID traffic delayed in the network reaches the other joiner late:
		// the first setup request, then the dismissal. Neither shows anything
		// or disturbs the fresh invitation; the first leaves an unpublished
		// session that the dismissal (or else the TTL) removes.
		var oldFirst []byte
		for _, r := range f.net.all() {
			if r.target == walkA && r.inviteID == got.inviteID && r.phase == "initial" {
				oldFirst = r.body
				break
			}
		}
		oldCancel, _ := json.Marshal(pairingEnvelope{InviteID: got.inviteID, Phase: "cancel"})
		for _, body := range [][]byte{oldFirst, oldCancel} {
			r := httptest.NewRequest(http.MethodPost, pairingPath, bytes.NewReader(body))
			r.RemoteAddr = net.JoinHostPort(walkInviterIP, "40000")
			rec := httptest.NewRecorder()
			other.handlePairing(rec, r)
			if len(body) == 0 || rec.Code != http.StatusOK {
				t.Fatal("fixture setup round")
			}
		}
		if _, live := other.getSession(got.inviteID); live || len(methodsOf(t, decodedFrames(t, otherCapture), got.inviteID)) != 0 {
			t.Fatal("fresh invitation disturbed")
		}
		expectWalkShown(t, other, otherCapture, fresh.inviteID)
		f.expectPending(t, fresh)
		f.expectQuietLogs(t, fresh.pin)
	})

	t.Run("alternate_cap", func(t *testing.T) {
		f := newWalkFixture(t)
		j, jc := f.joiner(t)
		first, lost := walkLosePublishingReply(j, walkJoinerAt(j), nil)
		f.net.set(walkA, first)
		f.net.set(walkB, walkNoop)
		f.net.set(walkC, walkNoop)
		setup, total := f.defaultBudget()

		got := f.invite(t, setup, total, walkA, walkB, walkC)

		if !lost.Load() {
			t.Fatal("fixture lost no reply")
		}
		if f.net.count(walkC, "") != 0 {
			t.Fatal("dismissal beyond cap")
		}
		f.expectEnded(t, got, inviteStateFailed)
		if f.net.count(walkA, "cancel") != 1 || f.net.count(walkB, "cancel") != 1 || f.net.count(walkB, "initial") != 0 {
			t.Fatal("lost publication not dismissed")
		}
		expectWalkDismissed(t, j, jc, got.inviteID)
	})
}

// Setup succeeds only on its in-order final reply: 200 with the empty
// envelope and no refusal. An older joiner that vetoed still answered the
// publishing request normally and then fails the final message; any other
// final reply fails the invitation too, without a PIN, and the attempted
// endpoint and the first untried one are dismissed.
func TestInviterWalkFinalReply(t *testing.T) {
	for _, tc := range []struct {
		name  string
		final walkEndpoint
	}{
		{"legacy_veto_then_conflict", walkStatus(http.StatusConflict, "invite no longer pending")},
		{"final_bad_request", walkStatus(http.StatusBadRequest, "invalid EAP-NOOB message")},
		{"final_message_nonempty", walkEnvelope(pairingEnvelope{Msg: "b2s="})},
		{"final_rejected_ok", walkEnvelope(pairingEnvelope{Rejected: true, Reason: reasonAlreadyClustered})},
		{"final_malformed", walkJSON(http.StatusOK, "{")},
		{"final_null", walkJSON(http.StatusOK, "null")},
		{"final_unrelated_object", walkJSON(http.StatusOK, `{"other":1}`)},
		{"final_missing_msg", walkJSON(http.StatusOK, `{"inviteId":"","phase":""}`)},
		{"final_null_msg", walkJSON(http.StatusOK, `{"inviteId":"","phase":"","msg":null}`)},
		{"final_line_break_msg", walkJSON(http.StatusOK, `{"inviteId":"","phase":"","msg":"\n"}`)},
		{"final_refusal", walkJSON(http.StatusConflict, walkRefusalBody)},
		{"final_invalid_conflict", walkJSON(http.StatusConflict, `{}`)},
		{"final_500", walkHTTPError(http.StatusInternalServerError, "commit pairing")},
		{"final_duplicate_msg", walkJSON(http.StatusOK, `{"inviteId":"","phase":"","msg":"b2s=","msg":""}`)},
		{"final_case_variant", walkJSON(http.StatusOK, `{"inviteId":"","phase":"","msg":"","MSG":"b2s="}`)},
		{"final_escaped_msg", walkJSON(http.StatusOK, `{"inviteId":"","phase":"","msg":"b2s=","m\u0073g":""}`)},
		{"final_null_reason", walkJSON(http.StatusOK, `{"inviteId":"","phase":"","msg":"","reason":null}`)},
		{"final_null_rejected", walkJSON(http.StatusOK, `{"inviteId":"","phase":"","msg":"","rejected":null}`)},
		{"final_null_invite", walkJSON(http.StatusOK, `{"inviteId":null,"phase":"","msg":""}`)},
		{"final_bom", walkJSON(http.StatusOK, "\ufeff"+`{"inviteId":"","phase":"","msg":""}`)},
		{"final_wrong_type", walkJSON(http.StatusOK, `{"inviteId":"","phase":1,"msg":""}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWalkFixture(t)
			f.net.set(walkA, walkLegacyJoiner(t, tc.final))
			f.net.set(walkB, walkNoop)
			setup, total := f.defaultBudget()

			got := f.invite(t, setup, total, walkA, walkB)

			if got.state != inviteStateFailed {
				t.Fatal("final reply not checked")
			}
			f.expectEnded(t, got, inviteStateFailed)
			if f.net.count(walkA, "cancel") != 1 || f.net.count(walkB, "cancel") != 1 || f.net.count(walkB, "initial") != 0 {
				t.Fatal("unpublished setup not dismissed")
			}
		})
	}

	t.Run("final_lost", func(t *testing.T) {
		f := newWalkFixture(t)
		j, jc := f.joiner(t)
		lose := func(req *http.Request, env pairingEnvelope, body []byte) (*http.Response, error) {
			resp, err := walkJoinerAt(j)(req, env, body)
			if env.Phase == "initial" && walkMsgType(env.Msg) < 0 {
				return nil, io.ErrUnexpectedEOF
			}
			return resp, err
		}
		f.net.set(walkA, lose)
		f.net.set(walkB, walkNoop)
		setup, total := f.defaultBudget()

		got := f.invite(t, setup, total, walkA, walkB)

		if got.state != inviteStateFailed {
			t.Fatal("final reply not checked")
		}
		f.expectEnded(t, got, inviteStateFailed)
		if f.net.count(walkA, "cancel") != 1 || f.net.count(walkB, "cancel") != 1 {
			t.Fatal("unpublished setup not dismissed")
		}
		expectWalkDismissed(t, j, jc, got.inviteID)
	})
}

// Setup succeeded, but a cancel, the end of the setup budget or a teardown
// won before the PIN was published. Nothing is published or revived; local
// state is settled first, and the setup the joiner may show is dismissed at
// the attempted endpoint and the first untried one before the RPC answers.
func TestInviterWalkAbandonedPublication(t *testing.T) {
	t.Run("cancel_at_final", func(t *testing.T) {
		f := newWalkFixture(t)
		j, jc := f.joiner(t)
		f.net.set(walkA, walkAfterFinal(walkJoinerAt(j), func(env pairingEnvelope) { cancelInvite(f.inviter, env.InviteID) }))
		f.net.set(walkB, walkNoop)
		// The local cancel notifies the joiner in the background: join it.
		t.Cleanup(func() {
			f.net.waitFor(walkBound, func() bool { return f.net.closed[walkA+"/cancel"] >= 1 })
		})
		setup, total := f.defaultBudget()

		got := f.invite(t, setup, total, walkA, walkB)

		if f.net.count(walkB, "cancel") != 1 {
			t.Fatal("abandoned publication not dismissed")
		}
		f.expectEnded(t, got, inviteStateCanceled)
		// The local cancel's own notification and the walk's dismissal.
		if !f.net.waitFor(walkBound, func() bool { return f.net.closed[walkA+"/cancel"] >= 2 }) {
			t.Fatal("local cancel not joined")
		}
		expectWalkDismissed(t, j, jc, got.inviteID)
	})

	t.Run("deadline_at_final", func(t *testing.T) {
		f := newWalkFixture(t)
		j, jc := f.joiner(t)
		setup, total, cancelSetup, _ := f.budget(pairingInviteBudget-pairingDismissBudget, pairingInviteBudget)
		f.net.set(walkA, walkAfterFinal(walkJoinerAt(j), func(pairingEnvelope) { cancelSetup() }))
		f.net.set(walkB, walkNoop)

		got := f.invite(t, setup, total, walkA, walkB)

		if got.state != inviteStateFailed {
			t.Fatal("publication after budget")
		}
		f.expectEnded(t, got, inviteStateFailed)
		if f.net.count(walkA, "cancel") != 1 || f.net.count(walkB, "cancel") != 1 {
			t.Fatal("abandoned publication not dismissed")
		}
		expectWalkDismissed(t, j, jc, got.inviteID)
	})

	t.Run("teardown_at_final", func(t *testing.T) {
		f := newWalkFixture(t)
		j, jc := f.joiner(t)
		// The pairing effect of a teardown: under the teardown boundary,
		// every session and pending invitation is dropped.
		f.net.set(walkA, walkAfterFinal(walkJoinerAt(j), func(pairingEnvelope) {
			f.inviter.withClusterComposition(func() {
				f.inviter.resetSessions()
				f.inviter.resetInvites()
			})
		}))
		f.net.set(walkB, walkNoop)
		setup, total := f.defaultBudget()

		got := f.invite(t, setup, total, walkA, walkB)

		if f.net.count(walkB, "cancel") != 1 {
			t.Fatal("abandoned publication not dismissed")
		}
		if got.state != inviteStateFailed || got.pin != "" || f.net.count(walkA, "cancel") != 1 {
			t.Fatal("walk result")
		}
		_, recorded := f.inviter.getInvite(got.inviteID)
		_, live := f.inviter.getSession(got.inviteID)
		if recorded || live {
			t.Fatal("failed walk residue")
		}
		expectWalkDismissed(t, j, jc, got.inviteID)
		expectAbandonmentLog(t, f, got.inviteID)
	})
}

// expectAbandonmentLog checks that a setup abandoned before publication was
// logged with its fixed category and without the invite ID.
func expectAbandonmentLog(t *testing.T, f *walkFixture, inviteID string) {
	t.Helper()
	s := f.logs.String()
	if strings.Contains(s, inviteID) {
		t.Fatal("walk log disclosure")
	}
	if !strings.Contains(s, "pairing: initial exchange abandoned before publication") {
		t.Fatal("abandonment log category")
	}
}

// One budget bounds the invitation: setup ends before the dismissal reserve,
// every request is bounded by what is left of it (and by the per-request
// cap), dismissal by its own reserve within the total, and reachability
// ordering by what is left of setup.
func TestInviterWalkBudget(t *testing.T) {
	t.Run("expired_before_registration", func(t *testing.T) {
		f := newWalkFixture(t)
		j, _ := f.joiner(t)
		f.net.set(walkA, walkJoinerAt(j))
		now := time.Now().UnixMilli()
		f.inviter.putInvite(&Invite{InviteID: "walk-unrelated", FromNodeUUID: f.inviter.identity.NodeUUID,
			ClusterID: walkCluster, State: inviteStatePending, CreatedAt: now})
		setup, total, cancelSetup, _ := f.budget(pairingInviteBudget-pairingDismissBudget, pairingInviteBudget)
		cancelSetup()

		got := f.invite(t, setup, total, walkA)

		if len(f.net.all()) != 0 {
			t.Fatal("walk ran past its budget")
		}
		f.expectEnded(t, got, inviteStateFailed)
		unrelated, ok := f.inviter.getInvite("walk-unrelated")
		if cid, _ := f.inviter.clusterIdentity(); !ok || unrelated.State != inviteStatePending || cid != walkCluster {
			t.Fatal("unrelated state changed")
		}
	})

	t.Run("expired_after_replacement", func(t *testing.T) {
		f := newWalkFixture(t)
		j, jc := f.joiner(t)
		setup, total, cancelSetup, _ := f.budget(pairingInviteBudget-pairingDismissBudget, pairingInviteBudget)
		f.net.set(walkB, walkOnFirst(walkJoinerAt(j), func(pairingEnvelope) { cancelSetup() }))

		got := f.invite(t, setup, total, walkA, walkB)

		if got.state != inviteStateFailed {
			t.Fatal("walk ran past its budget")
		}
		f.expectEnded(t, got, inviteStateFailed)
		if f.net.count(walkB, "initial") != 1 || f.net.count(walkB, "cancel") != 1 || f.net.count(walkA, "cancel") != 0 {
			t.Fatal("expired setup not dismissed")
		}
		if _, live := j.getSession(got.inviteID); live || len(methodsOf(t, decodedFrames(t, jc), "")) != 0 {
			t.Fatal("expired setup residue")
		}
	})

	t.Run("request_deadlines", func(t *testing.T) {
		f := newWalkFixture(t)
		j, _ := f.joiner(t)
		f.net.set(walkB, walkJoinerAt(j))
		setup, total, _, _ := f.budget(5*time.Second, 30*time.Second)
		setupDeadline, _ := setup.Deadline()

		got := f.invite(t, setup, total, walkA, walkB)

		for _, r := range f.net.all() {
			if r.deadline.IsZero() || r.deadline.After(setupDeadline) || r.deadline.After(r.arrived.Add(pairingHTTPTimeout)) {
				t.Fatal("request outlived setup budget")
			}
		}
		f.expectPending(t, got)
	})

	for _, tc := range []struct {
		name    string
		totalIn time.Duration
	}{
		{"dismissal_cap", 30 * time.Second},
		{"dismissal_deadline", 1800 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWalkFixture(t)
			f.net.set(walkA, walkFailure(context.DeadlineExceeded))
			setup, total, _, _ := f.budget(tc.totalIn, tc.totalIn)
			totalDeadline, _ := total.Deadline()

			got := f.invite(t, setup, total, walkA)

			for _, r := range f.net.all() {
				if r.phase == "cancel" && (r.deadline.IsZero() || r.deadline.After(totalDeadline) ||
					r.deadline.After(r.arrived.Add(pairingDismissBudget))) {
					t.Fatal("dismissal outlived its bound")
				}
			}
			f.expectEnded(t, got, inviteStateFailed)
			if f.net.count(walkA, "cancel") != 1 {
				t.Fatal("ambiguous attempt not dismissed")
			}
		})
	}

	t.Run("reach_bound", func(t *testing.T) {
		f := newWalkFixture(t)
		bound := 500 * time.Millisecond
		ctx, cancel := context.WithTimeout(context.Background(), bound)
		defer cancel()

		order := f.inviter.reachableEndpointFirst(ctx, []string{walkA, walkB})

		f.reachMu.Lock()
		left := append([]time.Duration(nil), f.reachDials...)
		f.reachMu.Unlock()
		if len(left) != 2 || left[0] <= 0 || left[0] > bound || left[1] <= 0 || left[1] > bound {
			t.Fatal("reachability probe outlived setup budget")
		}
		if len(order) != 2 || order[0] != walkA || order[1] != walkB {
			t.Fatal("reachability order")
		}
		// Once setup has ended, nothing is probed.
		cancel()
		f.inviter.reachableEndpointFirst(ctx, []string{walkA, walkB})
		f.reachMu.Lock()
		probes := len(f.reachDials)
		f.reachMu.Unlock()
		if probes != 2 {
			t.Fatal("reachability probe outlived setup budget")
		}
	})

	t.Run("unresponsive_dismissal", func(t *testing.T) {
		f := newWalkFixture(t)
		j, _ := f.joiner(t)
		release, _ := f.gate()
		first, lost := walkLosePublishingReply(j, walkJoinerAt(j), walkUnresponsive(release))
		f.net.set(walkA, first)
		f.net.set(walkB, walkUnresponsive(release))
		setup, total, _, cancelTotal := f.budget(pairingInviteBudget-pairingDismissBudget, pairingInviteBudget)
		totalDeadline, _ := total.Deadline()

		id, done := f.start(t, setup, total, walkA, walkB)

		// Both dismissals are in flight at once: the second arrives while
		// the first is held.
		if !f.net.waitFor(walkBound, func() bool {
			return f.net.countLocked(walkA, "cancel") == 1 && f.net.countLocked(walkB, "cancel") == 1
		}) {
			t.Fatal("dismissal not concurrent")
		}
		select {
		case <-done:
			t.Fatal("reply before dismissal joined")
		default:
		}
		cancelTotal()
		if !walkAwait(done, walkBound) {
			t.Fatal("walk watchdog")
		}
		got := f.result(t, id)
		if !lost.Load() {
			t.Fatal("fixture lost no reply")
		}
		f.expectEnded(t, got, inviteStateFailed)
		if f.net.count(walkA, "cancel") != 1 || f.net.count(walkB, "cancel") != 1 || f.net.count(walkB, "initial") != 0 {
			t.Fatal("dismissal retried")
		}
		for _, r := range f.net.all() {
			if r.phase == "cancel" && (r.deadline.IsZero() || r.deadline.After(totalDeadline) ||
				r.deadline.After(r.arrived.Add(pairingDismissBudget))) {
				t.Fatal("dismissal outlived its bound")
			}
		}
	})
}

// A cancel or a terminal signal from the joiner ends the walk between rounds
// or between addresses; the recorded outcome wins over the walk's.
func TestInviterWalkCancellation(t *testing.T) {
	t.Run("late_round_after_cancel", func(t *testing.T) {
		f := newWalkFixture(t)
		j, jc := f.joiner(t)
		held := make(chan struct{})
		release, open := f.gate()
		f.net.set(walkA, walkHold(walkJoinerAt(j), 2, held, release))
		setup, total := f.defaultBudget()

		id, done := f.start(t, setup, total, walkA)
		if !walkAwait(held, walkBound) {
			t.Fatal("fixture hold")
		}
		inviteID := walkOnlyInvite(t, f.inviter)
		cancelInvite(f.inviter, inviteID)
		// Join the delivered cancel before the held round continues.
		if !f.net.waitFor(walkBound, func() bool { return f.net.closed[walkA+"/cancel"] >= 1 }) {
			t.Fatal("local cancel not joined")
		}
		open()
		if !walkAwait(done, walkBound) {
			t.Fatal("walk watchdog")
		}
		got := f.result(t, id)

		f.expectEnded(t, got, inviteStateCanceled)
		if f.net.count(walkA, "initial") != 2 {
			t.Fatal("round after cancel")
		}
		if f.net.closedCount(walkA, "cancel") != 2 {
			t.Fatal("abandoned attempt not dismissed")
		}
		inv, recorded := j.getInvite(inviteID)
		_, live := j.getSession(inviteID)
		if !recorded || inv.State != inviteStateCanceled || live || len(j.snapshotNodes()) != 0 ||
			len(methodsOf(t, decodedFrames(t, jc), "")) != 0 {
			t.Fatal("joiner residue")
		}
	})

	t.Run("terminal_wins", func(t *testing.T) {
		f := newWalkFixture(t)
		j, _ := f.joiner(t)
		held := make(chan struct{})
		release, open := f.gate()
		f.net.set(walkA, walkHold(walkJoinerAt(j), 2, held, release))
		setup, total := f.defaultBudget()

		id, done := f.start(t, setup, total, walkA)
		if !walkAwait(held, walkBound) {
			t.Fatal("fixture hold")
		}
		inviteID := walkOnlyInvite(t, f.inviter)
		f.inviter.handlePairingDecline(httptest.NewRecorder(), &pairingEnvelope{InviteID: inviteID, Phase: "decline"})
		open()
		if !walkAwait(done, walkBound) {
			t.Fatal("walk watchdog")
		}
		got := f.result(t, id)

		f.expectEnded(t, got, inviteStateDeclined)
		if countOf(methodsOf(t, decodedFrames(t, f.capture), inviteID), "cluster:invite-declined") != 1 {
			t.Fatal("terminal outcome overwritten")
		}
		if f.net.count(walkA, "cancel") != 1 {
			t.Fatal("abandoned attempt not dismissed")
		}
	})

	t.Run("cancel_between_eligible", func(t *testing.T) {
		f := newWalkFixture(t)
		j, _ := f.joiner(t)
		f.net.set(walkA, walkByPhase(walkOnFirst(walkStatus(http.StatusInternalServerError, walkBodyMarker),
			func(env pairingEnvelope) { cancelInvite(f.inviter, env.InviteID) }), walkNoop))
		f.net.set(walkB, walkJoinerAt(j))
		setup, total := f.defaultBudget()

		got := f.invite(t, setup, total, walkA, walkB)

		// Join the local cancel's background notification.
		if !f.net.waitFor(walkBound, func() bool { return f.net.closed[walkA+"/cancel"] >= 1 }) {
			t.Fatal("local cancel not joined")
		}
		if f.net.count(walkB, "") != 0 {
			t.Fatal("walk advanced after cancel")
		}
		f.expectEnded(t, got, inviteStateCanceled)
	})
}

// A successful setup runs its rounds in order, sends no cancel and logs
// nothing.
func TestInviterWalkQuietSuccess(t *testing.T) {
	f := newWalkFixture(t)
	j, jc := f.joiner(t)
	f.net.set(walkA, walkJoinerAt(j))
	setup, total := f.defaultBudget()

	got := f.invite(t, setup, total, walkA)

	f.expectPending(t, got)
	var types []int
	for _, r := range f.net.all() {
		if r.phase != "initial" {
			t.Fatal("walk was not quiet")
		}
		types = append(types, r.msgType)
	}
	if len(types) != 4 || types[0] != 1 || types[1] != 2 || types[2] != eapNoobKeyExchangeFixture || types[3] != -1 {
		t.Fatal("setup order")
	}
	if f.logs.String() != "" {
		t.Fatal("walk was not quiet")
	}
	expectWalkShown(t, j, jc, got.inviteID)
}

// eapNoobKeyExchangeFixture is the key-exchange message type (RFC 9140,
// Table 9), on which the joiner shows its invitation.
const eapNoobKeyExchangeFixture = 3

// The production client for inviter setup and dismissal is direct: no proxy
// from the environment, no redirects followed, and no connection reuse.
func TestInviterDirectClient(t *testing.T) {
	m := &Manager{}
	client, release := m.pairingClient(t.Context())
	defer release()
	transport, direct := client.Transport.(*http.Transport)
	if !direct || transport.Proxy != nil || !transport.DisableKeepAlives || transport.DialContext == nil || client.CheckRedirect == nil {
		t.Fatal("pairing client not direct")
	}
	if err := client.CheckRedirect(&http.Request{}, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatal("pairing client follows redirects")
	}
	// A name is refused before anything is dialed or resolved.
	if _, err := transport.DialContext(t.Context(), "tcp", "joiner.invalid:14321"); !errors.Is(err, errUnfrozenPairingHost) ||
		pairingRequestMayHaveArrived(err) {
		t.Fatal("pairing client resolves names")
	}
}

// When no attempt registered a session, the walk's failure is recorded only
// while the invitation is still pending with no session at all, in the cluster
// and session generation the walk began in. Anything else keeps the record it
// has: a terminal outcome, a live session, or another cluster's state.
func TestInviterFailureWithoutSessionIsGuarded(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(f *walkFixture, id string)
		applied bool
		left    InviteState
	}{
		{"pending_without_session", func(*walkFixture, string) {}, true, inviteStateFailed},
		{"terminal_outcome", func(f *walkFixture, id string) { f.inviter.finishInvite(id, inviteStateCanceled) }, false, inviteStateCanceled},
		{"live_session", func(f *walkFixture, id string) { putInviterSession(t, f.inviter, id, walkCluster) }, false, inviteStatePending},
		{"other_cluster", func(f *walkFixture, _ string) { f.inviter.setClusterIdentity("walk-other-cluster", "Other") }, false, inviteStatePending},
		{"session_generation", func(f *walkFixture, _ string) { f.inviter.sessGen.Add(1) }, false, inviteStatePending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWalkFixture(t)
			id := "walk-unregistered"
			f.inviter.putInvite(&Invite{InviteID: id, FromNodeUUID: f.inviter.identity.NodeUUID, ClusterID: walkCluster,
				State: inviteStatePending, CreatedAt: time.Now().UnixMilli()})
			gen := f.inviter.sessGen.Load()
			tc.arrange(f, id)

			f.inviter.inviteMu.Lock()
			recorded, applied := f.inviter.recordInitialFailureLocked(id, nil, walkCluster, gen, inviteStateFailed)
			f.inviter.inviteMu.Unlock()

			inv, ok := f.inviter.getInvite(id)
			if applied != tc.applied || recorded != tc.left || !ok || inv.State != tc.left || inv.Pin != nil {
				t.Fatal("unregistered failure guard")
			}
		})
	}
}

// The setup budget is checked where the PIN is published, under the
// invitation, session and roster locks. A setup that ends while publication
// waits for those locks publishes nothing: the invitation the walk still owns
// ends failed, without PIN or session, before its setup is dismissed. A
// terminal outcome or a replacement recorded first is left as it is.
func TestInviterPublicationExpiry(t *testing.T) {
	type observed struct {
		state InviteState
		live  bool
	}
	// arrange runs when the final setup reply has been produced, before it
	// is returned; it returns whether the test now holds the roster boundary.
	run := func(t *testing.T, arrange func(f *walkFixture, env pairingEnvelope, cancelSetup context.CancelFunc) bool,
		expire bool) (*walkFixture, walkOutcome, []observed, *Manager, *terminalNotificationCapture) {
		t.Helper()
		f := newWalkFixture(t)
		j, jc := f.joiner(t)
		setup, total, cancelSetup, _ := f.budget(pairingInviteBudget-pairingDismissBudget, pairingInviteBudget)
		var mu sync.Mutex
		var seen []observed
		observe := func(env pairingEnvelope) {
			inv, _ := f.inviter.getInvite(env.InviteID)
			_, live := f.inviter.getSession(env.InviteID)
			mu.Lock()
			seen = append(seen, observed{inv.State, live})
			mu.Unlock()
		}
		held := make(chan string, 1)
		f.net.set(walkA, walkObserveCancel(walkAfterFinal(walkJoinerAt(j), func(env pairingEnvelope) {
			if arrange(f, env, cancelSetup) {
				held <- env.InviteID
			}
		}), observe))
		f.net.set(walkB, walkObserveCancel(walkNoop, observe))

		id, done := f.start(t, setup, total, walkA, walkB)
		select {
		case inviteID := <-held:
			// Positive barrier: publication holds the invitation and session
			// locks and waits for the roster boundary this test holds.
			sess, _ := f.inviter.getSession(inviteID)
			waiting := false
			for deadline := time.Now().Add(walkBound); !waiting && sess != nil && time.Now().Before(deadline); {
				if f.inviter.inviteMu.TryLock() {
					f.inviter.inviteMu.Unlock()
				} else if sess.mu.TryLock() {
					sess.mu.Unlock()
				} else {
					waiting = true
				}
				if !waiting {
					time.Sleep(time.Millisecond)
				}
			}
			if expire && waiting {
				cancelSetup()
			}
			f.inviter.rosterMu.Unlock()
			if !waiting {
				t.Fatal("fixture hold")
			}
		case <-done:
		case <-time.After(walkBound):
			t.Fatal("fixture hold")
		}
		if !walkAwait(done, walkBound) {
			t.Fatal("walk watchdog")
		}
		mu.Lock()
		defer mu.Unlock()
		return f, f.result(t, id), append([]observed(nil), seen...), j, jc
	}
	holdBoundary := func(f *walkFixture, _ pairingEnvelope, _ context.CancelFunc) bool {
		f.inviter.rosterMu.Lock()
		return true
	}

	t.Run("expired_under_boundary", func(t *testing.T) {
		f, got, seen, j, jc := run(t, holdBoundary, true)

		if got.state != inviteStateFailed || got.pin != "" {
			t.Fatal("publication after budget")
		}
		f.expectEnded(t, got, inviteStateFailed)
		if len(seen) != 2 || f.net.count(walkA, "cancel") != 1 || f.net.count(walkB, "cancel") != 1 {
			t.Fatal("expired publication not dismissed")
		}
		for _, o := range seen {
			if o.state != inviteStateFailed || o.live {
				t.Fatal("dismissal before settlement")
			}
		}
		expectWalkDismissed(t, j, jc, got.inviteID)
		expectAbandonmentLog(t, f, got.inviteID)
	})

	t.Run("live_under_boundary", func(t *testing.T) {
		f, got, seen, j, jc := run(t, holdBoundary, false)

		f.expectPending(t, got)
		if len(seen) != 0 {
			t.Fatal("walk was not quiet")
		}
		expectWalkShown(t, j, jc, got.inviteID)
	})

	t.Run("terminal_before_expiry", func(t *testing.T) {
		f, got, seen, _, _ := run(t, func(f *walkFixture, env pairingEnvelope, cancelSetup context.CancelFunc) bool {
			f.inviter.handlePairingDecline(httptest.NewRecorder(), &pairingEnvelope{InviteID: env.InviteID, Phase: "decline"})
			cancelSetup()
			return false
		}, true)

		f.expectEnded(t, got, inviteStateDeclined)
		if countOf(methodsOf(t, decodedFrames(t, f.capture), got.inviteID), "cluster:invite-declined") != 1 {
			t.Fatal("terminal outcome overwritten")
		}
		for _, o := range seen {
			if o.state != inviteStateDeclined || o.live {
				t.Fatal("dismissal before settlement")
			}
		}
	})

	t.Run("replaced_before_expiry", func(t *testing.T) {
		var replacement *pairingSession
		f, got, _, _, _ := run(t, func(f *walkFixture, env pairingEnvelope, cancelSetup context.CancelFunc) bool {
			replacement = inviterSession(env.InviteID, walkCluster)
			f.inviter.putSession(replacement)
			cancelSetup()
			return false
		}, true)

		if got.state != inviteStateFailed || got.pin != "" {
			t.Fatal("walk result")
		}
		inv, ok := f.inviter.getInvite(got.inviteID)
		current, live := f.inviter.getSession(got.inviteID)
		if !ok || inv.State != inviteStatePending || inv.Pin != nil || !live || current != replacement || replacement.initialDone {
			t.Fatal("replacement disturbed")
		}
	})
}

// walkResolver is a synthetic name resolver: each lookup of a name returns
// the next of its scripted answers (the last one repeating), or fails.
type walkResolver struct {
	mu      sync.Mutex
	answers map[string][]string
	calls   map[string]int
}

func (f *walkFixture) resolver(answers map[string][]string) *walkResolver {
	r := &walkResolver{answers: answers, calls: make(map[string]int)}
	f.inviter.lookupHost = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		n := r.calls[host]
		r.calls[host]++
		list := r.answers[host]
		if len(list) == 0 {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		answer := list[min(n, len(list)-1)]
		host, zone, _ := strings.Cut(answer, "%")
		return []net.IPAddr{{IP: net.ParseIP(host), Zone: zone}}, nil
	}
	return r
}

func (r *walkResolver) lookups() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	total := 0
	for _, n := range r.calls {
		total += n
	}
	return total
}

// relay gives the inviter discovered candidates for walkNodeID.
const walkNodeID = "walk-joiner-uuid"

func (f *walkFixture) relay(hosts ...string) {
	f.inviter.browser = newBrowser()
	f.inviter.browser.setRelay([]noderec.DirectoryNode{{
		HostUUID: walkNodeID, Name: "walk-joiner", IPs: hosts,
		Services: map[noderec.ServiceKey]noderec.ServiceStatus{noderec.ServiceCluster: {Port: 14321}},
	}})
}

// inviteNode runs the production cluster:invite-node handler in the
// background. Cleanup releases every gate and budget, then joins it.
func (f *walkFixture) inviteNode(t *testing.T, address string, withNode bool) (string, <-chan struct{}) {
	t.Helper()
	params := map[string]any{"address": address, "port": 14321}
	if withNode {
		params["nodeId"] = walkNodeID
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal("fixture invite result")
	}
	f.calls++
	id := strconv.Itoa(600 + f.calls)
	rid := json.RawMessage(id)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.inviter.handleInviteNode(&Message{JSONRPC: "2.0", ID: &rid, Method: "cluster:invite-node", Params: raw})
	}()
	t.Cleanup(func() {
		f.releaseAll()
		select {
		case <-done:
		case <-time.After(5 * walkBound):
			t.Error("walk join")
		}
	})
	return id, done
}

// unfrozen counts pairing requests whose destination is not a numeric host.
func (n *walkNet) unfrozen() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	count := 0
	for _, r := range n.requests {
		host, _, err := net.SplitHostPort(r.target)
		bare, _, _ := strings.Cut(host, "%")
		if err != nil || net.ParseIP(bare) == nil {
			count++
		}
	}
	return count
}

// countID counts requests for inviteID sent to target.
func (n *walkNet) countID(target, inviteID string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	count := 0
	for _, r := range n.requests {
		if r.target == target && r.inviteID == inviteID {
			count++
		}
	}
	return count
}

// A candidate's host name is resolved once, before any pairing traffic, and
// every setup round, the session and both cancellation paths then use that
// numeric destination with the original port and zone. A name never reaches
// the transport, a later lookup can never redirect traffic for the same
// invite ID, and a name that names an endpoint already in the list is not
// tried twice.
func TestInviterFrozenDestination(t *testing.T) {
	addrA, addrB := "192.0.2.101", "192.0.2.102"

	t.Run("changing_resolver", func(t *testing.T) {
		f := newWalkFixture(t)
		j, jc := f.joiner(t)
		r := f.resolver(map[string][]string{"joiner.invalid": {addrA, addrB}})
		f.net.set(walkA, walkJoinerAt(j))
		f.net.set(walkB, walkNoop)

		id, done := f.inviteNode(t, "joiner.invalid", false)
		if !walkAwait(done, walkBound) {
			t.Fatal("walk watchdog")
		}
		got := f.result(t, id)

		if f.net.unfrozen() != 0 {
			t.Fatal("unfrozen destination")
		}
		if r.lookups() != 1 || f.net.count(walkB, "") != 0 || f.net.count(walkA, "initial") != 4 {
			t.Fatal("destination changed")
		}
		f.expectPending(t, got)
		if sess, _ := f.inviter.getSession(got.inviteID); sess.joinerAddr != walkA {
			t.Fatal("destination changed")
		}
		// The name the caller gave stays what a completed pairing reports
		// for the broker's manual-node association.
		if sess, _ := f.inviter.getSession(got.inviteID); sess.joinerName != "joiner.invalid:14321" {
			t.Fatal("association name lost")
		}
		expectWalkShown(t, j, jc, got.inviteID)
	})

	t.Run("lookup_budget", func(t *testing.T) {
		logs := captureLog(t)
		m := &Manager{}
		var mu sync.Mutex
		var lookups []string
		var deadlines []time.Time
		m.lookupHost = func(ctx context.Context, host string) ([]net.IPAddr, error) {
			deadline, _ := ctx.Deadline()
			mu.Lock()
			lookups = append(lookups, host)
			deadlines = append(deadlines, deadline)
			mu.Unlock()
			<-ctx.Done()
			return nil, ctx.Err()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		setupDeadline, _ := ctx.Deadline()
		result := make(chan []pairingEndpoint, 1)
		go func() {
			result <- m.freezeEndpoints(ctx, []string{walkA, "joiner.invalid:14321", "other.invalid:14321", walkB})
		}()
		var frozen []pairingEndpoint
		select {
		case frozen = <-result:
		case <-time.After(walkBound):
			t.Fatal("lookup outlived setup budget")
		}
		mu.Lock()
		defer mu.Unlock()
		// Numeric hosts need no lookup; the first name's lookup ends with the
		// budget, and no name is looked up after it.
		if len(lookups) != 1 || lookups[0] != "joiner.invalid" || deadlines[0].IsZero() || deadlines[0].After(setupDeadline) {
			t.Fatal("lookup outlived setup budget")
		}
		if len(frozen) != 2 || frozen[0].addr != walkA || frozen[1].addr != walkB {
			t.Fatal("destination changed")
		}
		if s := logs.String(); strings.Contains(s, "invalid") || strings.Count(s, "\n") != 1 {
			t.Fatal("walk log disclosure")
		}
		expectLogLines(t, logs, "invite: 2 candidate address(es) could not be resolved; not using them")
	})

	t.Run("explicit_cancel", func(t *testing.T) {
		f := newWalkFixture(t)
		j, _ := f.joiner(t)
		r := f.resolver(map[string][]string{"joiner.invalid": {addrA, addrB}})
		held := make(chan struct{})
		release, open := f.gate()
		f.net.set(walkA, walkHold(walkJoinerAt(j), 2, held, release))
		f.net.set(walkB, walkNoop)

		id, done := f.inviteNode(t, "joiner.invalid", false)
		select {
		case <-held:
		case <-done:
			if f.net.unfrozen() != 0 {
				t.Fatal("unfrozen destination")
			}
			t.Fatal("fixture hold")
		case <-time.After(walkBound):
			t.Fatal("fixture hold")
		}
		cancelInvite(f.inviter, walkOnlyInvite(t, f.inviter))
		if !f.net.waitFor(walkBound, func() bool { return f.net.closed[walkA+"/cancel"] >= 1 }) {
			t.Fatal("local cancel not joined")
		}
		open()
		if !walkAwait(done, walkBound) {
			t.Fatal("walk watchdog")
		}
		got := f.result(t, id)

		if f.net.unfrozen() != 0 || r.lookups() != 1 || f.net.count(walkB, "") != 0 {
			t.Fatal("destination changed")
		}
		f.expectEnded(t, got, inviteStateCanceled)
	})

	t.Run("alias_caller_preference", func(t *testing.T) {
		f := newWalkFixture(t)
		j, jc := f.joiner(t)
		r := f.resolver(map[string][]string{"joiner.invalid": {addrB, addrA}})
		f.relay(addrA, addrB)
		first, lost := walkLosePublishingReply(j, walkJoinerAt(j), nil)
		f.net.set(walkB, first)
		f.net.set(walkA, walkNoop)

		id, done := f.inviteNode(t, "joiner.invalid", true)
		if !walkAwait(done, walkBound) {
			t.Fatal("walk watchdog")
		}
		got := f.result(t, id)

		if f.net.unfrozen() != 0 {
			t.Fatal("unfrozen destination")
		}
		// The caller's name came first and named B; B's discovered alias is
		// not a second candidate, so the untried alternate is A.
		if !lost.Load() || r.lookups() != 1 || f.net.count(walkB, "initial") != 3 || f.net.count(walkB, "cancel") != 1 ||
			f.net.count(walkA, "initial") != 0 || f.net.count(walkA, "cancel") != 1 {
			t.Fatal("alias tried twice")
		}
		f.expectEnded(t, got, inviteStateFailed)
		expectWalkDismissed(t, j, jc, got.inviteID)
	})

	t.Run("lookup_failure", func(t *testing.T) {
		f := newWalkFixture(t)
		j, jc := f.joiner(t)
		r := f.resolver(map[string][]string{})
		f.relay(addrA)
		f.net.set(walkA, walkJoinerAt(j))

		id, done := f.inviteNode(t, "joiner.invalid", true)
		if !walkAwait(done, walkBound) {
			t.Fatal("walk watchdog")
		}
		got := f.result(t, id)

		if f.net.unfrozen() != 0 {
			t.Fatal("unfrozen destination")
		}
		if r.lookups() != 1 {
			t.Fatal("destination changed")
		}
		f.expectPending(t, got)
		expectWalkShown(t, j, jc, got.inviteID)
	})

	t.Run("scoped_numeric", func(t *testing.T) {
		f := newWalkFixture(t)
		j, jc := f.joiner(t)
		r := f.resolver(map[string][]string{})
		scoped := net.JoinHostPort("fe80::1%walk7", "14321")
		f.net.set(scoped, walkJoinerAt(j))

		id, done := f.inviteNode(t, "fe80::1%walk7", false)
		if !walkAwait(done, walkBound) {
			t.Fatal("walk watchdog")
		}
		got := f.result(t, id)

		if f.net.unfrozen() != 0 || r.lookups() != 0 || f.net.count(scoped, "initial") != 4 {
			t.Fatal("destination changed")
		}
		f.expectPending(t, got)
		if sess, _ := f.inviter.getSession(got.inviteID); sess.joinerAddr != scoped {
			t.Fatal("destination changed")
		}
		expectWalkShown(t, j, jc, got.inviteID)
	})

	t.Run("name_with_zone", func(t *testing.T) {
		f := newWalkFixture(t)
		j, _ := f.joiner(t)
		r := f.resolver(map[string][]string{"joiner.invalid": {"fe80::2"}})
		scoped := net.JoinHostPort("fe80::2%walk7", "14321")
		f.net.set(scoped, walkJoinerAt(j))

		id, done := f.inviteNode(t, "joiner.invalid%walk7", false)
		if !walkAwait(done, walkBound) {
			t.Fatal("walk watchdog")
		}
		got := f.result(t, id)

		if f.net.unfrozen() != 0 {
			t.Fatal("unfrozen destination")
		}
		if r.lookups() != 1 || f.net.count(scoped, "initial") != 4 {
			t.Fatal("destination changed")
		}
		f.expectPending(t, got)
	})

	t.Run("fresh_id_isolation", func(t *testing.T) {
		f := newWalkFixture(t)
		j, jc := f.joiner(t)
		r := f.resolver(map[string][]string{"joiner.invalid": {addrA, addrB}})
		f.net.set(walkA, walkNoop)
		f.net.set(walkB, walkJoinerAt(j))

		id, done := f.inviteNode(t, "joiner.invalid", false)
		if !walkAwait(done, walkBound) {
			t.Fatal("walk watchdog")
		}
		old := f.result(t, id)
		id, done = f.inviteNode(t, "joiner.invalid", false)
		if !walkAwait(done, walkBound) {
			t.Fatal("walk watchdog")
		}
		fresh := f.result(t, id)

		if f.net.unfrozen() != 0 {
			t.Fatal("unfrozen destination")
		}
		if r.lookups() != 2 || f.net.countID(walkB, old.inviteID) != 0 || f.net.countID(walkA, fresh.inviteID) != 0 ||
			f.net.count(walkA, "cancel") != 1 {
			t.Fatal("destination changed")
		}
		f.expectEnded(t, old, inviteStateFailed)
		f.expectPending(t, fresh)
		expectWalkShown(t, j, jc, fresh.inviteID)
	})
}

// expectLogLines checks that logs holds exactly the fixed lines want, in
// order, whatever prefix the logger adds. It never reports what it found.
func expectLogLines(t *testing.T, logs *lockedLog, want ...string) {
	t.Helper()
	var got []string
	if text := logs.String(); text != "" {
		got = strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	}
	if len(got) != len(want) {
		t.Fatal("walk log lines")
	}
	for i, line := range want {
		if got[i] != line && !strings.HasSuffix(got[i], " "+line) {
			t.Fatal("walk log lines")
		}
	}
}

// walkProbeNone is the fixed line logged when no candidate accepted in time.
func walkProbeNone(n int) string {
	return "invite: no published address accepted a pairing connection; trying all " + strconv.Itoa(n) +
		" in published order"
}

// probeFake marks a fake reachability probe: started when it begins, done
// when it returns.
type probeFake struct{ started, done chan struct{} }

func newProbeFake() probeFake { return probeFake{make(chan struct{}), make(chan struct{})} }

// joinProbes waits, within one bound, for every fake to have started and
// returned.
func joinProbes(fakes ...probeFake) bool {
	timer := time.NewTimer(walkBound)
	defer timer.Stop()
	for _, f := range fakes {
		for _, ch := range []chan struct{}{f.started, f.done} {
			select {
			case <-ch:
			case <-timer.C:
				return false
			}
		}
	}
	return true
}

// probeGate is a gate that can be opened more than once.
type probeGate struct {
	ch   chan struct{}
	once sync.Once
}

func newProbeGate() *probeGate             { return &probeGate{ch: make(chan struct{})} }
func (g *probeGate) open()                 { g.once.Do(func() { close(g.ch) }) }
func (g *probeGate) wait() <-chan struct{} { return g.ch }

// orderWithin runs reachableEndpointFirst in the background and returns its
// order, or answered=false when it did not answer within bound; the gates are
// then opened and the call joined, bounded, before returning.
func orderWithin(m *Manager, ctx context.Context, endpoints []string, bound time.Duration, gates ...*probeGate) (order []string, answered bool) {
	result := make(chan []string, 1)
	go func() { result <- m.reachableEndpointFirst(ctx, endpoints) }()
	select {
	case order = <-result:
		return order, true
	case <-time.After(bound):
		for _, g := range gates {
			g.open()
		}
		select {
		case <-result:
		case <-time.After(walkBound):
		}
		return nil, false
	}
}

// Reachability ordering ends at one absolute deadline: a probe that has not
// answered by then, however late it started, is not waited for. Within the
// deadline the best-ranked candidate that accepts still wins, whichever
// answered first.
func TestInviterReachProbeDeadline(t *testing.T) {
	t.Run("late_start", func(t *testing.T) {
		logs := captureLog(t)
		m := &Manager{}
		a, b := newProbeFake(), newProbeFake()
		gate := newProbeGate()
		m.reachDial = func(ctx context.Context, address string) error {
			if address == walkA {
				close(a.started)
				defer close(a.done)
				<-ctx.Done()
				return ctx.Err()
			}
			// A probe that has not answered by the deadline.
			close(b.started)
			defer close(b.done)
			<-gate.wait()
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		order, answered := orderWithin(m, ctx, []string{walkA, walkB}, walkBound, gate)
		gate.open()
		joined := joinProbes(a, b)

		if !answered {
			t.Fatal("reachability probe outlived setup budget")
		}
		if !joined {
			t.Fatal("walk join")
		}
		if len(order) != 2 || order[0] != walkA || order[1] != walkB {
			t.Fatal("reachability order")
		}
		expectLogLines(t, logs, walkProbeNone(2))
	})

	t.Run("single_deadline", func(t *testing.T) {
		logs := captureLog(t)
		m := &Manager{}
		var mu sync.Mutex
		var deadlines []time.Time
		m.reachDial = func(ctx context.Context, _ string) error {
			deadline, _ := ctx.Deadline()
			mu.Lock()
			deadlines = append(deadlines, deadline)
			mu.Unlock()
			return walkRefused()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		start := time.Now()
		order, answered := orderWithin(m, ctx, []string{walkA, walkB, walkC}, walkBound)
		end := time.Now()
		if !answered {
			t.Fatal("reachability probe outlived setup budget")
		}
		mu.Lock()
		defer mu.Unlock()
		// One deadline for every probe, set once when the probe began.
		if len(deadlines) != 3 || deadlines[1] != deadlines[0] || deadlines[2] != deadlines[0] ||
			deadlines[0].Before(start.Add(reach.DefaultTimeout)) || deadlines[0].After(end.Add(reach.DefaultTimeout)) {
			t.Fatal("reachability probe outlived setup budget")
		}
		if len(order) != 3 || order[0] != walkA || order[1] != walkB || order[2] != walkC {
			t.Fatal("reachability order")
		}
		expectLogLines(t, logs, walkProbeNone(3))
	})

	t.Run("ordering", func(t *testing.T) {
		logs := captureLog(t)
		m := &Manager{}
		a, b := newProbeFake(), newProbeFake()
		gateA := newProbeGate()
		m.reachDial = func(ctx context.Context, address string) error {
			if address == walkA {
				close(a.started)
				defer close(a.done)
				select {
				case <-gateA.wait():
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			close(b.started)
			defer close(b.done)
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), walkBound)
		defer cancel()
		result := make(chan []string, 1)
		go func() { result <- m.reachableEndpointFirst(ctx, []string{walkA, walkB}) }()
		// Positive barrier: the lower-ranked probe accepted before the leader.
		lowerFirst := walkAwait(b.done, walkBound)
		gateA.open()
		var order []string
		answered := true
		select {
		case order = <-result:
		case <-time.After(2 * walkBound):
			answered = false
		}
		joined := joinProbes(a, b)

		if !lowerFirst || !answered {
			t.Fatal("reachability probe outlived setup budget")
		}
		if !joined {
			t.Fatal("walk join")
		}
		if len(order) != 2 || order[0] != walkA || order[1] != walkB {
			t.Fatal("reachability order")
		}
		expectLogLines(t, logs)
	})
}

// Complete, well-formed refusals stand with their reason, whether optional
// members are present or not: the walk ends rejected, without dismissal or
// advancing.
func TestInviterWalkRefusalShapes(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		first        walkEndpoint
	}{
		{"full", reasonAlreadyClustered, walkJSON(http.StatusConflict, walkRefusalBody)},
		{"omitted_fields", reasonAlreadyClustered, walkJSON(http.StatusConflict, `{"rejected":true,"reason":"already-clustered"}`)},
		{"omitted_reason", "", walkJSON(http.StatusConflict, `{"rejected":true}`)},
		{"charset", reasonAlreadyClustered, walkReplyWith(http.StatusConflict, "application/json; charset=utf-8", walkRefusalBody, false)},
		{"unrelated_member", reasonAlreadyClustered, walkJSON(http.StatusConflict, `{"rejected":true,"reason":"already-clustered","extra":1}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWalkFixture(t)
			j, jc := f.joiner(t)
			f.net.set(walkA, tc.first)
			f.net.set(walkB, walkJoinerAt(j))
			setup, total := f.defaultBudget()

			got := f.invite(t, setup, total, walkA, walkB)

			if got.state != inviteStateRejected || got.reason != tc.reason || f.net.count(walkB, "") != 0 ||
				f.net.count(walkA, "initial") != 1 || f.net.count(walkA, "cancel") != 0 {
				t.Fatal("refusal result")
			}
			f.expectEnded(t, got, inviteStateRejected)
			if len(methodsOf(t, decodedFrames(t, jc), "")) != 0 {
				t.Fatal("joiner notifications")
			}
		})
	}
}

// walkRewritePublishing replaces the reply to the request on which the joiner
// shows the invitation with template, filled with that reply's message.
func walkRewritePublishing(next walkEndpoint, template string) walkEndpoint {
	return func(req *http.Request, env pairingEnvelope, body []byte) (*http.Response, error) {
		resp, err := next(req, env, body)
		if err != nil || env.Phase != "initial" || walkMsgType(env.Msg) != eapNoobKeyExchangeFixture {
			return resp, err
		}
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var out pairingEnvelope
		if readErr != nil || json.Unmarshal(raw, &out) != nil {
			return nil, errWalkWire
		}
		return walkReply(req, http.StatusOK, "application/json", io.NopCloser(strings.NewReader(fmt.Sprintf(template, out.Msg)))), nil
	}
}

// The reply that shows the invitation must have one interpretation too. A
// reply whose members repeat, alias one another or are null fails the setup
// at publication: no PIN, and the attempted endpoint and the first untried
// one are dismissed.
func TestInviterWalkPublicationReplyFields(t *testing.T) {
	for _, tc := range []struct {
		name     string
		template string
		valid    bool
	}{
		{"valid", `{"inviteId":"","phase":"","msg":"%s"}`, true},
		{"null_reason", `{"inviteId":"","phase":"","msg":"%s","reason":null}`, false},
		{"null_rejected", `{"inviteId":"","phase":"","msg":"%s","rejected":null}`, false},
		{"duplicate_msg", `{"inviteId":"","phase":"","msg":"","msg":"%s"}`, false},
		{"case_variant", `{"inviteId":"","phase":"","msg":"%s","Msg":""}`, false},
		{"escaped_name", `{"inviteId":"","phase":"","m\u0073g":"%s"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWalkFixture(t)
			f.net.set(walkA, walkRewritePublishing(walkLegacyJoiner(t, walkEnvelope(pairingEnvelope{})), tc.template))
			f.net.set(walkB, walkNoop)
			setup, total := f.defaultBudget()

			got := f.invite(t, setup, total, walkA, walkB)

			if tc.valid {
				f.expectPending(t, got)
				if f.net.count(walkA, "cancel")+f.net.count(walkB, "") != 0 {
					t.Fatal("walk was not quiet")
				}
				return
			}
			if got.state != inviteStateFailed {
				t.Fatal("publication reply not checked")
			}
			f.expectEnded(t, got, inviteStateFailed)
			if f.net.count(walkA, "cancel") != 1 || f.net.count(walkB, "cancel") != 1 || f.net.count(walkB, "initial") != 0 {
				t.Fatal("unpublished setup not dismissed")
			}
		})
	}
}

// Reachability ordering keeps the best-ranked candidate that accepted in time.
// A leader that has not answered by the deadline cannot discard a lower-ranked
// candidate that already accepted, a candidate that accepts only after the
// deadline is not used, and an earlier rank that accepts is preferred.
func TestInviterReachProbeRanking(t *testing.T) {
	for _, tc := range []struct {
		name      string
		behaviors []string // per endpoint: stall, accept, refuse or late
		want      []string
		none      bool
	}{
		{"stalled_leader", []string{"stall", "accept"}, []string{walkB, walkA}, false},
		{"timely_lowers", []string{"stall", "accept", "accept"}, []string{walkB, walkA, walkC}, false},
		{"late_excluded", []string{"stall", "late"}, []string{walkA, walkB}, true},
		{"failed_leader", []string{"refuse", "accept"}, []string{walkB, walkA}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLog(t)
			m := &Manager{}
			endpoints := []string{walkA, walkB, walkC}[:len(tc.behaviors)]
			fakes := make(map[string]probeFake, len(endpoints))
			behavior := make(map[string]string, len(endpoints))
			all := make([]probeFake, 0, len(endpoints))
			for i, address := range endpoints {
				fakes[address] = newProbeFake()
				behavior[address] = tc.behaviors[i]
				all = append(all, fakes[address])
			}
			release := newProbeGate()
			m.reachDial = func(ctx context.Context, address string) error {
				fake := fakes[address]
				close(fake.started)
				defer close(fake.done)
				switch behavior[address] {
				case "stall":
					// Unanswered until the deadline, and held past it.
					<-ctx.Done()
					<-release.wait()
					return ctx.Err()
				case "late":
					<-release.wait()
					return nil
				case "refuse":
					return walkRefused()
				default:
					return nil
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()

			order, answered := orderWithin(m, ctx, endpoints, walkBound, release)
			release.open()
			joined := joinProbes(all...)

			if !answered {
				t.Fatal("reachability probe outlived setup budget")
			}
			if !joined {
				t.Fatal("walk join")
			}
			if len(order) != len(tc.want) {
				t.Fatal("reachability order")
			}
			for i := range order {
				if order[i] != tc.want[i] {
					t.Fatal("reachability order")
				}
			}
			if tc.none {
				expectLogLines(t, logs, walkProbeNone(len(endpoints)))
			} else {
				expectLogLines(t, logs)
			}
		})
	}
}

// probeClock is a synthetic probe context. Its deadline can pass while it is
// still not done, as when the deadline is past but the timer has not fired,
// and it ends only when the test ends it.
type probeClock struct {
	mu       sync.Mutex
	deadline time.Time
	err      error
	done     chan struct{}
}

func newProbeClock() *probeClock {
	return &probeClock{deadline: time.Now().Add(time.Hour), done: make(chan struct{})}
}

func (c *probeClock) Deadline() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deadline, true
}

func (c *probeClock) Done() <-chan struct{} { return c.done }

func (c *probeClock) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *probeClock) Value(any) any { return nil }

// pass moves the deadline into the past without ending the context.
func (c *probeClock) pass() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deadline = time.Now().Add(-time.Second)
}

// end ends the context with err.
func (c *probeClock) end(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		c.err = err
		close(c.done)
	}
}

// A probe's outcome counts when its probe published it in time, whenever the
// reader gets to it. The verdicts are published synchronously, in a fixed
// order, before the reader runs: a reader held until the deadline or a
// cancellation still selects the best-ranked timely acceptance, and a
// verdict published once the deadline has passed or the probe was canceled
// never counts, even before the context reports it.
func TestInviterReachProbeTiming(t *testing.T) {
	type step struct {
		op       string // publish, pass or end
		rank     int
		accepted bool
		err      error
	}
	publish := func(rank int, accepted bool) step { return step{op: "publish", rank: rank, accepted: accepted} }
	pass := step{op: "pass"}
	expire := step{op: "end", err: context.DeadlineExceeded}
	cancel := step{op: "end", err: context.Canceled}
	for _, tc := range []struct {
		name  string
		steps []step
		want  int
	}{
		{"expired_reader_held", []step{publish(1, true), publish(2, true), expire}, 1},
		{"canceled_reader_held", []step{publish(2, true), cancel}, 2},
		{"rank_not_arrival", []step{publish(2, true), publish(1, true), expire}, 1},
		{"late_higher", []step{publish(1, true), pass, publish(0, true)}, 1},
		{"only_late", []step{pass, publish(0, true), publish(1, true), publish(2, true)}, -1},
		{"canceled_then_late", []step{publish(1, true), cancel, publish(0, true)}, 1},
		{"early_winner", []step{publish(0, false), publish(1, true)}, 1},
		{"none_accepted", []step{publish(0, false), publish(1, false), publish(2, false)}, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := newProbeClock()
			ranking := newReachRanking([]string{walkA, walkB, walkC})
			for _, s := range tc.steps {
				switch s.op {
				case "publish":
					ranking.recordOutcome(clock, s.rank, s.accepted)
				case "pass":
					clock.pass()
				case "end":
					clock.end(s.err)
				}
			}
			result := make(chan int, 1)
			go func() { result <- ranking.wait(clock) }()
			var got int
			select {
			case got = <-result:
			case <-time.After(walkBound):
				clock.end(context.Canceled)
				select {
				case <-result:
				case <-time.After(walkBound):
				}
				t.Fatal("probe ranking join")
			}
			if got != tc.want {
				t.Fatal("reachability order")
			}
		})
	}
}
