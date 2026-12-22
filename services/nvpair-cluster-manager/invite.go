// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"eapnoob"
	"nvpair-shared/reach"
)

// pairingHTTPTimeout bounds each inter-node pairing round trip.
const pairingHTTPTimeout = 10 * time.Second

// pairingRejectedError signals the peer explicitly refused the pairing (rather
// than it failing on transport/protocol). The inviter maps it to an invite
// result of state:"rejected" instead of "failed". reason is the peer-supplied
// machine reason (e.g. "already-clustered"), empty if none was given.
type pairingRejectedError struct{ reason string }

func (e *pairingRejectedError) Error() string { return "pairing rejected by peer" }

type pairingHTTPStatusError struct {
	phase      string
	statusCode int
	// definite reports, for a setup reply, that the status is evidence of what
	// the peer said: the body was read to its end within maxBodyBytes and, for
	// a conflict, is positively a plain service error rather than a refusal or
	// a structured body that could not be read as one.
	definite bool
}

func (e *pairingHTTPStatusError) Error() string {
	return fmt.Sprintf("pairing %s: status %d", e.phase, e.statusCode)
}

var errInvalidPairingResponse = errors.New("invalid pairing response")

// pairingFailureDiagnostic classifies failures for logs without rendering the
// underlying error, which can contain peer-supplied text or an endpoint URL.
func pairingFailureDiagnostic(err error) string {
	var status *pairingHTTPStatusError
	var refused *pairingRejectedError
	var transport *url.Error
	var auth *completionAuthError
	switch {
	case errors.As(err, &status):
		return fmt.Sprintf("HTTP status %d", status.statusCode)
	case errors.As(err, &refused):
		return "refused by peer"
	case errors.As(err, &transport):
		return "transport failed"
	case errors.Is(err, errInvalidPairingResponse):
		return "invalid pairing response"
	case errors.As(err, &auth):
		return "PIN verification failed"
	case errors.Is(err, errPairingAbandoned), errors.Is(err, errPairingClusterGone):
		return "pairing abandoned"
	case errors.Is(err, errPairingDeadline):
		return "setup deadline expired"
	default:
		return "exchange failed"
	}
}

type inviteNodeParams struct {
	Address string  `json:"address"`
	Port    *int    `json:"port"`
	NodeID  *string `json:"nodeId"`
}

// handleInviteNode starts a pairing: it runs the EAP-NOOB Initial Exchange as
// the HTTP client + EAP Server, derives the six-digit PIN, and returns
// {inviteId, state, pin}. The Server is kept alive (keyed by inviteId) to serve
// the joiner-driven Completion later (§7.0/§7.2).
func (m *Manager) handleInviteNode(msg *Message) {
	var p inviteNodeParams
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		m.codec.RespondErrorData(msg.ID, codeInvalidParams, "invalid params: "+err.Error(), nil)
		return
	}
	port := m.port
	if p.Port != nil {
		if *p.Port < 1 || *p.Port > 65535 {
			m.codec.RespondErrorData(msg.ID, codeInvalidParams, "port out of range", map[string]string{"field": "port"})
			return
		}
		port = *p.Port
	}
	// A Broker-supplied address is tried first; the peer's own remaining
	// addresses follow it as failover candidates, because the address any
	// observer holds for a multi-homed node can be one only its cabled
	// neighbour can reach. With no supplied address, resolve the nodeId/UUID
	// through the mDNS browse map (§7.5).
	//
	// Each candidate carries its own port. The discovered ones use the port the
	// peer advertises for its cluster service, which is the only authority on
	// where that peer listens; a caller-supplied port still overrides everything,
	// and this node's own port is the last resort.
	endpoints := make([]string, 0, 4)
	seen := make(map[string]bool, 4)
	addEndpoint := func(host string, p int) {
		if host == "" || p < 1 || p > 65535 {
			return
		}
		ep := net.JoinHostPort(host, strconv.Itoa(p))
		if seen[ep] {
			return
		}
		seen[ep] = true
		endpoints = append(endpoints, ep)
	}
	addEndpoint(p.Address, port)
	if p.NodeID != nil && m.browser != nil {
		if resolved, mport, ok := m.browser.Resolve(*p.NodeID); ok {
			discovered := port
			if p.Port == nil && mport > 0 {
				discovered = mport
			}
			for _, host := range resolved {
				addEndpoint(host, discovered)
			}
		}
	}
	if len(endpoints) == 0 {
		m.codec.RespondErrorData(msg.ID, codeInvalidParams, "address is required (or a discoverable nodeId)",
			map[string]string{"field": "address"})
		return
	}
	// Probe before taking inviteMu. That mutex also serializes cancellation,
	// decline, expiry and pairing commit, and a handful of connect timeouts to
	// unreachable NICs must not hold any of them up.
	setup, total, cancel := newInviteBudget()
	defer cancel()
	m.inviteAtEndpoints(setup, total, msg, p.NodeID, m.orderEndpoints(setup, m.freezeEndpoints(setup, endpoints)))
}

// inviteAtEndpoints creates one pending outbound invitation for toNodeID and
// walks endpoints, in order, until one completes the Initial Exchange; it
// answers msg with the invitation's resulting state. setup bounds the walk;
// total, which ends after it, also bounds any dismissal (see newInviteBudget).
func (m *Manager) inviteAtEndpoints(setup, total context.Context, msg *Message, toNodeID *string, endpoints []pairingEndpoint) {
	// Serialize cluster founding + pending-invite registration with terminal
	// cleanup. The pending record is installed before network I/O so a decline or
	// expiry on a sibling cannot observe "no pending invites" in this window.
	m.inviteMu.Lock()

	// Auto-found a cluster of one when this node isn't clustered yet, so a caller
	// can invite straight away with no separate cluster:create step.
	// This runs the same founding path as cluster:create, in-process, so the
	// former check-then-create round trip (and its cross-wire race) is gone. Mark
	// this provenance as invite-created so cleanup may dissolve it when
	// every outbound invite terminates without a peer.
	cid, friendly := m.clusterIdentity()
	if cid == "" {
		newID, name, err := m.foundCluster("")
		if err != nil {
			m.inviteMu.Unlock()
			m.codec.RespondErrorData(msg.ID, codeInternalError, "found cluster: "+err.Error(), nil)
			return
		}
		cid, friendly = newID, name
		m.setInviteCreatedCluster(true)
	}
	inviteID, err := newInviteID()
	if err != nil {
		m.inviteMu.Unlock()
		m.codec.RespondErrorData(msg.ID, codeInternalError, "mint inviteId: "+err.Error(), nil)
		return
	}
	now := time.Now().UnixMilli()
	inv := &Invite{
		InviteID:            inviteID,
		FromNodeID:          m.identity.NodeID,
		FromNodeUUID:        m.identity.NodeUUID,
		FromNodeName:        m.identity.Name,
		ToNodeID:            toNodeID,
		ClusterID:           cid,
		ClusterFriendlyName: friendly,
		State:               inviteStatePending,
		CreatedAt:           now,
	}
	// Publish the first pending invite and capture the session generation in one
	// teardown-boundary critical section. If teardown already won, publish
	// nothing; if it wins after this returns, it clears this invite and bumps the
	// captured generation together.
	sessGen0, published := m.publishInitialInvite(inv, cid)
	m.inviteMu.Unlock()
	if !published {
		log.Printf("invite %s: cluster was torn down before initial publication; abandoning", inviteID)
		m.codec.Respond(msg.ID, map[string]any{"inviteId": inviteID, "state": inviteStateFailed})
		return
	}

	walk := m.pairAtFirstWorkingEndpoint(setup, inviteID, endpoints, cid, sessGen0)
	err = walk.err
	if err == nil && !budgetLeft(setup) {
		// The setup finished too late to publish within the budget.
		err = errPairingDeadline
	}
	if err != nil {
		var rej *pairingRejectedError
		rejected := errors.As(err, &rej)
		state := inviteStateFailed
		if rejected {
			state = inviteStateRejected
		}
		// Settle local state first, then dismiss what the joiner may hold,
		// then answer.
		m.inviteMu.Lock()
		recorded, applied := m.recordInitialFailureLocked(inviteID, walk.sess, cid, sessGen0, state)
		if applied {
			// A terminated invite establishes no peer, so drop a solo cluster
			// this invite auto-founded.
			m.maybeLeaveInviteCreatedClusterLocked()
		}
		m.inviteMu.Unlock()
		m.dismissPairing(total, inviteID, walk.dismiss)

		switch {
		case !applied:
			log.Print("pairing: initial exchange ended after abandonment")
			m.codec.Respond(msg.ID, map[string]any{"inviteId": inviteID, "state": abandonedState(recorded)})
		case rejected:
			log.Print("pairing: initial exchange refused by peer")
			resp := map[string]any{"inviteId": inviteID, "state": inviteStateRejected}
			if rej.reason != "" {
				resp["reason"] = rej.reason
			}
			m.codec.Respond(msg.ID, resp)
		default:
			log.Printf("pairing: initial exchange failed: %s", pairingFailureDiagnostic(err))
			m.codec.Respond(msg.ID, map[string]any{"inviteId": inviteID, "state": inviteStateFailed})
		}
		return
	}

	recorded, published := m.publishInitialSetup(setup, inviteID, walk.sess, walk.pin)
	if !published {
		// A teardown or a cancel abandoned this pairing during the Initial
		// Exchange, or its budget ran out while publication waited for the
		// locks; don't resurrect a pending invite (and PIN) into a cluster this
		// node has left, or over a record the user has already terminated.
		// The joiner may already show the invitation: dismiss it.
		log.Print("pairing: initial exchange abandoned before publication")
		m.dismissPairing(total, inviteID, walk.dismiss)
		m.codec.Respond(msg.ID, map[string]any{"inviteId": inviteID, "state": abandonedState(recorded)})
		return
	}
	m.codec.Respond(msg.ID, map[string]any{"inviteId": inviteID, "state": inviteStatePending, "pin": walk.pin})
}

// recordInitialFailureLocked records state for a walk that ended without
// pairing. The caller holds inviteMu.
//
// It writes only while the invitation is still this walk's to end. With a
// registered session, that is withPendingPairing's guard: the session is still
// live and the invite still pending. A teardown (leave / inbound removal /
// self-remove) clears the session and the pending invite together, and a
// cancel or terminal signal writes its own state; either record is left alone.
// With no registered session (setup ended before any attempt could register
// one), the invite must still be pending with no session at all, and the node
// still in the cluster and session generation the walk began in, checked
// under the teardown boundary like a registration.
func (m *Manager) recordInitialFailureLocked(inviteID string, sess *pairingSession, cid0 string, sessGen0 uint64, state InviteState) (InviteState, bool) {
	if sess != nil {
		return m.withPendingPairing(inviteID, sess, func(cur *Invite) {
			m.deleteSession(inviteID)
			cur.State = state
			m.putInvite(cur)
		})
	}
	applied := false
	m.rosterMu.Lock()
	cur, ok := m.getInvite(inviteID)
	_, live := m.getSession(inviteID)
	if cid, _ := m.clusterIdentity(); ok && cur.State == inviteStatePending && !live &&
		cid != "" && cid == cid0 && m.sessGen.Load() == sessGen0 {
		cur.State = state
		m.putInvite(cur)
		applied = true
	}
	m.rosterMu.Unlock()
	if cur, ok := m.getInvite(inviteID); ok {
		return cur.State, applied
	}
	return "", applied
}

// publishInitialSetup publishes the PIN of a completed Initial Exchange and
// marks that session ready for Completion, atomically and only while sess is
// still the live session of a pending invite and setup, the invitation's setup
// budget, has time left. It reports the state the invite was left in and
// whether the PIN was published. An obsolete session from an earlier address,
// or one a cancel or teardown abandoned, publishes nothing and changes nothing.
// A setup whose budget ran out while it waited for these locks publishes
// nothing either: the invitation it still owns ends failed, without PIN or
// session, and an invite-created solo cluster is cleaned up as for any other
// failure. Lock order: inviteMu, then sess.mu, then the teardown boundary.
func (m *Manager) publishInitialSetup(setup context.Context, inviteID string, sess *pairingSession, pin string) (InviteState, bool) {
	m.inviteMu.Lock()
	defer m.inviteMu.Unlock()
	published, expired := false, false
	sess.mu.Lock()
	recorded, _ := m.withPendingPairing(inviteID, sess, func(cur *Invite) {
		if !budgetLeft(setup) {
			m.deleteSession(inviteID)
			cur.State = inviteStateFailed
			m.putInvite(cur)
			expired = true
			return
		}
		cur.Pin = &pin
		m.putInvite(cur)
		sess.initialDone = true
		published = true
	})
	sess.mu.Unlock()
	if expired {
		m.maybeLeaveInviteCreatedClusterLocked()
	}
	return recorded, published
}

func (m *Manager) publishInitialInvite(inv *Invite, clusterID string) (uint64, bool) {
	m.rosterMu.Lock()
	defer m.rosterMu.Unlock()
	cid, _ := m.clusterIdentity()
	admissionCID, admissionEpoch := m.currentAdmission()
	if cid == "" || cid != clusterID || admissionCID != cid || admissionEpoch == 0 {
		return 0, false
	}
	gen := m.sessGen.Load()
	m.putInvite(inv)
	return gen, true
}

// errPairingClusterGone means a teardown cleared the cluster this invite was
// scoped to (or a rejoin bumped the session generation) before the Initial
// Exchange could register its session, so the pairing is abandoned rather than
// run against an emptied cluster.
var errPairingClusterGone = errors.New("pairing abandoned: cluster torn down during initial exchange")

// errPairingAbandoned means the invite stopped being pending, or the attempt's
// session stopped being live, between round trips or between addresses — the
// user canceled it, a terminal signal or teardown ended it — so neither the
// remaining rounds nor the remaining addresses are tried.
var errPairingAbandoned = errors.New("pairing abandoned: invite is no longer pending")

// errPairingDeadline means the invitation's setup budget ran out before its
// Initial Exchange could finish and be published.
var errPairingDeadline = errors.New("pairing setup deadline expired")

// eapNoobKeyExchange is the EAP-NOOB message type of the Initial Exchange's key
// exchange (RFC 9140, Section 5.2, Table 9). The joiner shows its invitation
// while handling that request.
const eapNoobKeyExchange = 3

// pairingAttempt is the outcome of one Initial Exchange attempt at one endpoint.
type pairingAttempt struct {
	sess *pairingSession // the session this attempt registered, nil if none
	pin  string
	err  error
	// contacted reports that a request may have reached the endpoint: any
	// outcome but a connection that was never established. The joiner there
	// may then hold state for this invite ID.
	contacted bool
	// firstFailed reports that err is the failure of the attempt's first
	// request, so no reply of this attempt was accepted before it.
	firstFailed bool
	// publishing reports that the request on which the joiner shows its
	// invitation may have arrived.
	publishing bool
}

// runInitialExchange drives the Initial Exchange to target as the HTTP client,
// keeps the Server alive in the session map, and on success derives the
// six-digit PIN (the Server is now at Waiting with the PIN-Noob injected).
// cid0/sessGen0 are the cluster epoch captured by inviteAtEndpoints; the
// session is only registered while the node is still in that cluster and no
// teardown has intervened (see registerInviterSession). A registered session
// is returned in every case so the caller can gate the invite's terminal/PIN
// bookkeeping on its liveness.
//
// ctx is the invitation's setup budget. Route resolution, every request and
// its reply body are bounded by it, each request also by pairingHTTPTimeout,
// and no request starts once it has ended. Setup succeeds only through its
// whole ordered exchange: each reply carries the next message until the Server
// is done, and the final message is answered by a 200 with the empty envelope.
// An empty reply any earlier is not a completed setup.
func (m *Manager) runInitialExchange(ctx context.Context, inviteID string, endpoint pairingEndpoint, cid0 string, sessGen0 uint64) (att pairingAttempt) {
	target := endpoint.addr
	myAddr := net.JoinHostPort(m.routeTo(ctx, target), strconv.Itoa(m.port))
	if !budgetLeft(ctx) {
		att.err = errPairingDeadline
		return att
	}
	info, err := m.localPairingInfo(myAddr).toMap()
	if err != nil {
		att.err = fmt.Errorf("build pairing info: %w", err)
		return att
	}
	server := newPairingServer(info)
	// Scope the session to the cluster we are inviting into (cid0, captured by
	// inviteAtEndpoints) so a Completion that lands after we leave/are removed
	// is discarded by commitPairing's epoch recheck.
	sess := &pairingSession{
		inviteID: inviteID, role: roleInviter, createdAt: time.Now().UnixMilli(),
		server: server, addr: myAddr, clusterID: cid0, joinerAddr: target, joinerName: endpoint.name,
	}
	// Register under the teardown boundary: if the cluster was torn down (or
	// rejoined, bumping the session generation) since the invite began, abandon
	// the pairing rather than resurrecting a session an inbound removal cleared.
	if !m.registerInviterSession(sess, cid0, sessGen0) {
		att.err = errPairingClusterGone
		return att
	}
	att.sess = sess

	// Each call into the server takes sess.mu on its own, the lock every other
	// handler of this session uses; none is held across a network round trip,
	// so cancel and terminal signals are never parked behind this exchange.
	locked := func(fn func()) {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		fn()
	}
	client, release := m.pairingClient(ctx)
	defer release()
	requests := 0
	send := func(blob []byte, final bool) ([]byte, error) {
		// A cancel, terminal signal, teardown or replacement can end this
		// pairing between round trips, and the budget can run out. Stop before
		// sending another round rather than driving the joiner toward an
		// invitation nobody holds.
		if !m.inviterSessionLive(sess) {
			return nil, errPairingAbandoned
		}
		if !budgetLeft(ctx) {
			return nil, errPairingDeadline
		}
		requests++
		var reply []byte
		var err error
		if final {
			err = postSetupFinal(ctx, client, target, inviteID, blob)
			// The joiner refuses on the request that would show the
			// invitation, never after it; a refusal of the final message is
			// not one.
			var refused *pairingRejectedError
			if errors.As(err, &refused) {
				err = errInvalidPairingResponse
			}
		} else {
			reply, err = postSetupRound(ctx, client, target, inviteID, blob)
		}
		if err == nil || pairingRequestMayHaveArrived(err) {
			att.contacted = true
			att.publishing = att.publishing || pairingPublishes(blob)
		}
		if err != nil {
			att.firstFailed = requests == 1
		}
		return reply, err
	}

	var blob []byte
	locked(func() { blob, err = server.Start() })
	if err != nil {
		att.err = fmt.Errorf("server start: %w", err)
		return att
	}
	for {
		reply, err := send(blob, false)
		if err != nil {
			att.err = err
			return att
		}
		if len(reply) == 0 {
			// The joiner ended setup before the Server did.
			att.err = errInvalidPairingResponse
			return att
		}
		var out eapnoob.Outcome
		var rerr error
		locked(func() { out, rerr = server.Receive(reply) })
		if rerr != nil {
			att.err = fmt.Errorf("server receive: %w", rerr)
			return att
		}
		if !out.Done && len(out.Send) > 0 {
			blob = out.Send
			continue
		}
		if out.Done && len(out.Send) > 0 {
			// Deliver the final message (the EAP-Failure that ends a
			// successful Initial Exchange) so the joiner also reaches
			// Waiting. Only the empty reply to it completes setup.
			if _, err := send(out.Send, true); err != nil {
				att.err = err
				return att
			}
		}
		break
	}

	var pin string
	locked(func() {
		if state := server.State(); state != eapnoob.StateWaiting {
			err = fmt.Errorf("initial exchange ended in state %s, want Waiting", state)
			return
		}
		var noob []byte
		if pin, noob, err = generatePIN(); err != nil {
			err = fmt.Errorf("generate pin: %w", err)
			return
		}
		if _, err = server.OOBOutputWith(noob); err != nil {
			err = fmt.Errorf("inject pin noob: %w", err)
		}
	})
	if err != nil {
		att.err = err
		return att
	}
	att.pin = pin
	return att
}

// pairingRequestMayHaveArrived reports whether a failed pairing POST could
// have reached the peer. Only a connection that was never established proves
// it did not; a reset, timeout or unreadable reply after sending does not.
func pairingRequestMayHaveArrived(err error) bool {
	var op *net.OpError
	return !errors.As(err, &op) || op.Op != "dial"
}

// postSetupRound sends one Initial Exchange request that the joiner answers
// with its next protocol message, and returns that message. postSetupFinal
// sends the final one, which a joiner that completed setup answers with no
// message at all. Each is bounded by ctx and by pairingHTTPTimeout.
//
// Setup replies are held to more than other pairing replies (see
// readSetupReply), because they decide whether the invite ID may be tried at
// another address and whether a PIN is published.
func postSetupRound(ctx context.Context, client *http.Client, target, inviteID string, blob []byte) ([]byte, error) {
	return exchangeSetup(ctx, client, target, inviteID, blob, false)
}

func postSetupFinal(ctx context.Context, client *http.Client, target, inviteID string, blob []byte) error {
	_, err := exchangeSetup(ctx, client, target, inviteID, blob, true)
	return err
}

func exchangeSetup(ctx context.Context, client *http.Client, target, inviteID string, blob []byte, final bool) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, pairingHTTPTimeout)
	defer cancel()
	resp, err := sendPairingEnvelope(ctx, client, target, pairingEnvelope{InviteID: inviteID, Phase: "initial"}, blob)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return readSetupReply(resp, final)
}

// readSetupReply reads a setup reply. Nothing in it counts unless it was read
// to its end within maxBodyBytes: a decodable prefix of a reply that failed or
// overflowed is neither a success, nor a refusal, nor a definite error.
//
//   - 200 must be an envelope with one interpretation (see
//     parseSetupEnvelope) with no refusal or reason, whose msg is present: a
//     non-empty protocol message when one is expected, and literally empty on
//     the final message. A null, another object, a missing, null, repeated or
//     aliased msg, or one that decodes to no bytes is not a reply.
//   - 409 is a refusal only as such a JSON envelope with rejected true, and a
//     plain service error only with positive evidence of plain text (see
//     plainServiceError). Anything else is neither.
//   - Any other status is definite once read completely.
//
// Errors never render the body.
func readSetupReply(resp *http.Response, final bool) ([]byte, error) {
	rb, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	complete := readErr == nil && len(rb) <= maxBodyBytes
	switch {
	case !complete && resp.StatusCode == http.StatusOK:
		return nil, errInvalidPairingResponse
	case !complete:
		return nil, &pairingHTTPStatusError{phase: "initial", statusCode: resp.StatusCode}
	case resp.StatusCode == http.StatusOK:
		return setupReplyMessage(rb, final)
	case resp.StatusCode == http.StatusConflict:
		if reason, ok := pairingRefusal(resp.Header, rb); ok {
			return nil, &pairingRejectedError{reason: reason}
		}
		return nil, &pairingHTTPStatusError{phase: "initial", statusCode: resp.StatusCode,
			definite: plainServiceError(resp.Header, rb)}
	default:
		return nil, &pairingHTTPStatusError{phase: "initial", statusCode: resp.StatusCode, definite: true}
	}
}

// setupReplyMessage returns the protocol message a complete 200 setup reply
// carries; final requires that it carries explicitly none.
func setupReplyMessage(rb []byte, final bool) ([]byte, error) {
	env, ok := parseSetupEnvelope(rb)
	if !ok || env.msg == nil || (env.rejected != nil && *env.rejected) || (env.reason != nil && *env.reason != "") {
		return nil, errInvalidPairingResponse
	}
	if final {
		if *env.msg != "" {
			return nil, errInvalidPairingResponse
		}
		return nil, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(*env.msg)
	if err != nil || len(decoded) == 0 {
		return nil, errInvalidPairingResponse
	}
	return decoded, nil
}

// pairingRefusal reports the reason of a complete conflict body that is a
// pairing refusal: a JSON envelope with rejected true and no protocol
// message. The reason, like the envelope's other members, may be omitted.
func pairingRefusal(header http.Header, rb []byte) (string, bool) {
	if replyMediaType(header) != "application/json" {
		return "", false
	}
	env, ok := parseSetupEnvelope(rb)
	if !ok || env.rejected == nil || !*env.rejected || (env.msg != nil && *env.msg != "") {
		return "", false
	}
	if env.reason == nil {
		return "", true
	}
	return *env.reason, true
}

// setupEnvelope holds the recognized members of a setup reply's envelope,
// each nil when absent.
type setupEnvelope struct {
	msg, reason *string
	rejected    *bool
}

// setupEnvelopeMembers are the member names of pairingEnvelope.
var setupEnvelopeMembers = []string{"inviteId", "phase", "msg", "rejected", "reason"}

// parseSetupEnvelope reads a complete setup reply body as one JSON object with
// exactly one interpretation. Each recognized member may appear once, spelled
// exactly and without escapes, with its own JSON type: a string, or a boolean
// for rejected, and never null. A member the standard decoder would also take
// for a recognized one (the name in another case, for instance) is refused.
// Other members are ignored. Anything else, including a byte-order mark or
// trailing data, is not an envelope.
func parseSetupEnvelope(rb []byte) (setupEnvelope, bool) {
	var env setupEnvelope
	if !json.Valid(rb) {
		return env, false
	}
	i := skipJSONSpace(rb, 0)
	if i >= len(rb) || rb[i] != '{' {
		return env, false
	}
	i++
	seen := make(map[string]bool, len(setupEnvelopeMembers))
	for {
		i = skipJSONSpace(rb, i)
		if i >= len(rb) {
			return env, false
		}
		switch rb[i] {
		case '}':
			return env, true
		case ',':
			i = skipJSONSpace(rb, i+1)
		}
		if i >= len(rb) || rb[i] != '"' {
			return env, false
		}
		keyEnd := jsonValueEnd(rb, i)
		literal := rb[i:keyEnd]
		var key string
		if json.Unmarshal(literal, &key) != nil {
			return env, false
		}
		i = skipJSONSpace(rb, keyEnd)
		if i >= len(rb) || rb[i] != ':' {
			return env, false
		}
		i = skipJSONSpace(rb, i+1)
		valueEnd := jsonValueEnd(rb, i)
		raw := rb[i:valueEnd]
		i = valueEnd
		name := setupEnvelopeMember(key)
		if name == "" {
			continue
		}
		if key != name || string(literal) != `"`+name+`"` || seen[name] {
			return env, false
		}
		seen[name] = true
		if name == "rejected" {
			switch string(raw) {
			case "true", "false":
				v := string(raw) == "true"
				env.rejected = &v
			default:
				return env, false
			}
			continue
		}
		var v string
		if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &v) != nil {
			return env, false
		}
		switch name {
		case "msg":
			env.msg = &v
		case "reason":
			env.reason = &v
		}
	}
}

// setupEnvelopeMember returns the recognized member key names for the
// standard decoder, which matches member names regardless of case, or "" for
// any other member.
func setupEnvelopeMember(key string) string {
	for _, name := range setupEnvelopeMembers {
		if key == name {
			return name
		}
	}
	var probe struct {
		InviteID any `json:"inviteId"`
		Phase    any `json:"phase"`
		Msg      any `json:"msg"`
		Rejected any `json:"rejected"`
		Reason   any `json:"reason"`
	}
	body, err := json.Marshal(map[string]bool{key: true})
	if err != nil || json.Unmarshal(body, &probe) != nil {
		return "?" // undecidable: refused as an alias
	}
	switch {
	case probe.InviteID != nil:
		return "inviteId"
	case probe.Phase != nil:
		return "phase"
	case probe.Msg != nil:
		return "msg"
	case probe.Rejected != nil:
		return "rejected"
	case probe.Reason != nil:
		return "reason"
	}
	return ""
}

// skipJSONSpace returns the index of the first byte at or after i that is not
// JSON whitespace.
func skipJSONSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
		i++
	}
	return i
}

// jsonValueEnd returns the end of the JSON value starting at b[i], in input
// the caller has already validated.
func jsonValueEnd(b []byte, i int) int {
	if i >= len(b) {
		return len(b)
	}
	switch b[i] {
	case '"':
		for j := i + 1; j < len(b); j++ {
			switch b[j] {
			case '\\':
				j++
			case '"':
				return j + 1
			}
		}
		return len(b)
	case '{', '[':
		depth := 0
		for j := i; j < len(b); j++ {
			switch b[j] {
			case '"':
				j = jsonValueEnd(b, j) - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return j + 1
				}
			}
		}
		return len(b)
	default:
		j := i
		for j < len(b) && strings.IndexByte(",}] \t\r\n", b[j]) < 0 {
			j++
		}
		return j
	}
}

// plainServiceError reports whether a complete conflict body is positively a
// plain service error, as http.Error writes one: plain text in UTF-8, one line
// of printable characters including a letter, at most one trailing newline,
// and nothing of JSON's syntax. A byte-order mark or another format
// character, any control character, and anything JSON-shaped are not plain.
func plainServiceError(header http.Header, rb []byte) bool {
	mediaType, params, err := mime.ParseMediaType(header.Get("Content-Type"))
	if err != nil || mediaType != "text/plain" {
		return false
	}
	if charset, ok := params["charset"]; ok && !strings.EqualFold(charset, "utf-8") {
		return false
	}
	text := strings.TrimSuffix(string(rb), "\n")
	if !utf8.ValidString(text) || strings.ContainsAny(text, `{}[]"\`) || json.Valid([]byte(text)) {
		return false
	}
	letter := false
	for _, r := range text {
		if !unicode.IsPrint(r) {
			return false
		}
		letter = letter || unicode.IsLetter(r)
	}
	return letter
}

func replyMediaType(header http.Header) string {
	mediaType, _, err := mime.ParseMediaType(header.Get("Content-Type"))
	if err != nil {
		return ""
	}
	return mediaType
}

// postPairingBlob POSTs one pairing envelope within ctx and returns the peer's
// response blob (nil if the peer had nothing to send). Shared by the inviter's
// cancel and the joiner's Completion. Its reading of replies is unchanged by
// the stricter setup reader, so neither path, nor Completion's retries, changed.
func postPairingBlob(ctx context.Context, client *http.Client, target, inviteID, phase string, blob []byte) ([]byte, error) {
	env := pairingEnvelope{InviteID: inviteID, Phase: phase}
	return exchangePairingBlob(ctx, client, target, env, blob, nil)
}

// exchangePairingBlob also returns the response metadata for Completion.
// A retry count is meaningful only for the matching explicit submission.
func exchangePairingBlob(ctx context.Context, client *http.Client, target string, env pairingEnvelope, blob []byte, reply *pairingEnvelope) ([]byte, error) {
	resp, err := sendPairingEnvelope(ctx, client, target, env, blob)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if resp.StatusCode == http.StatusConflict {
		// A 409 may be an explicit pairing refusal (rejected envelope with a
		// reason) rather than a protocol error. Decode it so the inviter can
		// report state:"rejected"; a plain-text 409 (session/phase mismatch)
		// won't set Rejected and falls through to the generic error below.
		var out pairingEnvelope
		if json.Unmarshal(rb, &out) == nil && out.Rejected {
			return nil, &pairingRejectedError{reason: out.Reason}
		}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &pairingHTTPStatusError{phase: env.Phase, statusCode: resp.StatusCode}
	}
	var out pairingEnvelope
	if err := json.Unmarshal(rb, &out); err != nil {
		return nil, errInvalidPairingResponse
	}
	if reply != nil {
		*reply = out
	}
	if out.Msg == "" {
		return nil, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(out.Msg)
	if err != nil {
		return nil, errInvalidPairingResponse
	}
	return decoded, nil
}

// sendPairingEnvelope POSTs one pairing envelope within ctx.
func sendPairingEnvelope(ctx context.Context, client *http.Client, target string, env pairingEnvelope, blob []byte) (*http.Response, error) {
	if len(blob) > 0 {
		env.Msg = base64.StdEncoding.EncodeToString(blob)
	}
	body, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, peerURL("http", target, pairingPath), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return client.Do(req)
}

// postPairingSignal POSTs a best-effort terminal pairing signal (phase
// "decline" or "fail") to the inviter so it can tear down its pending outbound
// invite. Unlike postPairingBlob it carries no EAP blob (the pairing is already
// terminal) but does carry the Reason so the inviter can surface a specific
// cause (e.g. "incorrect-pin"). Returns an error only on transport / non-200 so
// the caller can retry.
func postPairingSignal(client *http.Client, target, inviteID, phase, reason string) error {
	return postPairingSignalScheme(client, "http", target, inviteID, phase, reason)
}

func postPairingSignalScheme(client *http.Client, scheme, target, inviteID, phase, reason string) error {
	env := pairingEnvelope{InviteID: inviteID, Phase: phase, Reason: reason}
	body, err := json.Marshal(env)
	if err != nil {
		return err
	}
	resp, err := client.Post(peerURL(scheme, target, pairingPath), "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBodyBytes))
	if resp.StatusCode != http.StatusOK {
		return &pairingHTTPStatusError{phase: phase, statusCode: resp.StatusCode}
	}
	return nil
}

// reachableEndpointFirst moves the first endpoint whose pairing port accepts a
// connection to the front, keeping the others behind it in their published order.
//
// Pairing is one user-initiated exchange, so confirming costs a single handshake
// and spares the user an attempt against an address that was never reachable from
// this host — a direct-connect link on the far machine, for instance. It only
// reorders: a handshake proves a port is open, not that the machine behind it is
// the peer being invited, so nothing is discarded on its evidence.
//
// The probe is part of setup: it ends at one absolute deadline, at most
// reach.DefaultTimeout from its start and never past ctx, and is skipped once
// ctx has ended.
func (m *Manager) reachableEndpointFirst(ctx context.Context, endpoints []string) []string {
	if len(endpoints) < 2 {
		return endpoints
	}
	probe, cancel := context.WithTimeout(ctx, reach.DefaultTimeout)
	defer cancel()
	if !budgetLeft(probe) {
		return endpoints
	}
	confirmed, ok := m.firstReachable(probe, endpoints)
	if !ok {
		log.Printf("invite: no published address accepted a pairing connection; trying all %d in published order",
			len(endpoints))
		return endpoints
	}
	return confirmedFirst(endpoints, confirmed)
}

// orderEndpoints applies reachableEndpointFirst to frozen endpoints.
func (m *Manager) orderEndpoints(ctx context.Context, endpoints []pairingEndpoint) []pairingEndpoint {
	addrs := make([]string, len(endpoints))
	byAddr := make(map[string]pairingEndpoint, len(endpoints))
	for i, endpoint := range endpoints {
		addrs[i] = endpoint.addr
		byAddr[endpoint.addr] = endpoint
	}
	ordered := make([]pairingEndpoint, 0, len(endpoints))
	for _, addr := range m.reachableEndpointFirst(ctx, addrs) {
		ordered = append(ordered, byAddr[addr])
	}
	return ordered
}

// pairAtFirstWorkingEndpoint runs the Initial Exchange against endpoints, in
// their frozen order and within the setup budget ctx, until one pairs.
//
// A handshake is not a pairing: an endpoint can accept a connection and still be
// the wrong machine, a stale listener, or a host that fails partway through the
// exchange. Identically-wired machines genuinely share a direct-connect address,
// so "something answered here" is exactly the case where the remaining addresses
// matter most.
//
// The same invite ID moves on to the next endpoint only when the failed
// attempt cannot have left any joiner holding something for it: its first
// request never connected, or a direct reply to it, read completely, named a
// definite service error (see pairingFirstRequestMayAdvance). Any other
// failure may have reached a joiner, which may then hold a setup in flight or
// even show the invitation; a setup under the same ID elsewhere cannot take
// that state's place, so the walk ends and a fresh invitation is the way
// forward. An explicit refusal ends it too, and leaves nothing behind. So does
// a cancel, terminal signal, teardown or the end of the budget between
// attempts: no other address of the peer's can make a terminated invite live
// again.
//
// The result names where a joiner may hold state for the invite ID, for the
// caller to dismiss once it has settled its own: the endpoint whose attempt may
// have reached it and, once the request on which a joiner shows the invitation
// may have arrived, the first endpoint of the walk not yet tried, where the
// same joiner may still be reachable when the first route died. Nothing else
// is ever contacted for the ID: no endpoint that failed before, no address
// re-resolved, learned from the peer or redirected to.
//
// The previous attempt's session is deliberately not dropped between attempts.
// The next attempt's registration replaces it, and while it stands a cancel
// arriving between two addresses still finds the live inviter session it requires
// — without it, the user's cancel is refused as "not pending" in exactly the
// window this walk introduced, while the walk carries on to pair. The walk keeps
// the last session an attempt registered, so an attempt that ends before
// registering cannot hide it from the caller's bookkeeping.
func (m *Manager) pairAtFirstWorkingEndpoint(ctx context.Context, inviteID string, endpoints []pairingEndpoint, cid0 string, sessGen0 uint64) pairingWalk {
	walk := pairingWalk{err: errors.New("no pairing endpoint")}
	for i, endpoint := range endpoints {
		if !m.invitePending(inviteID) {
			walk.err = errPairingAbandoned
			return walk
		}
		if !budgetLeft(ctx) {
			walk.err = errPairingDeadline
			return walk
		}
		att := m.runInitialExchange(ctx, inviteID, endpoint, cid0, sessGen0)
		if att.sess != nil {
			walk.sess = att.sess
		}
		walk.pin, walk.err = att.pin, att.err
		var refused *pairingRejectedError
		switch {
		case att.err == nil:
			walk.dismiss = pairingDismissTargets(endpoints, i, true)
			return walk
		case att.firstFailed && pairingFirstRequestMayAdvance(att.err):
			if i == len(endpoints)-1 || !budgetLeft(ctx) {
				return walk
			}
			log.Printf("pairing: initial exchange did not complete (%s); trying the next published address",
				pairingFailureDiagnostic(att.err))
		case errors.As(att.err, &refused) || !att.contacted:
			return walk
		default:
			walk.dismiss = pairingDismissTargets(endpoints, i, att.publishing)
			return walk
		}
	}
	return walk
}

// pairingWalk is the result of walking an invitation's endpoints.
type pairingWalk struct {
	sess *pairingSession // the last session an attempt registered, nil if none did
	pin  string
	err  error
	// dismiss lists where a joiner may hold state for the invite ID, at most
	// two endpoints: on failure, what to dismiss; on success, what to dismiss
	// if publication is abandoned. Empty when nothing can have been left.
	dismiss []string
}

// pairingFirstRequestMayAdvance reports whether the failure of an attempt's
// first request proves the endpoint holds nothing for the invite ID: the
// connection was never established (and the dial was not canceled), or a
// direct reply, read completely, answered with a definite service error that
// cannot have created a setup or an invitation (400, a plain 409, 429 or 500).
// An explicit refusal, a redirect, a gateway error, a conflict that is not
// positively plain, and anything unread, oversize or undecodable prove nothing
// of the kind.
func pairingFirstRequestMayAdvance(err error) bool {
	if !pairingWorthAnotherAddress(err) {
		return false
	}
	if !pairingRequestMayHaveArrived(err) {
		// A dial that was canceled proves nothing was sent, but a canceled
		// request is not a reason to move on.
		return !errors.Is(err, context.Canceled)
	}
	var status *pairingHTTPStatusError
	if !errors.As(err, &status) || !status.definite {
		return false
	}
	switch status.statusCode {
	case http.StatusBadRequest, http.StatusConflict, http.StatusTooManyRequests, http.StatusInternalServerError:
		return true
	}
	return false
}

// pairingDismissTargets lists where a joiner may hold state for an invite ID
// after the attempt at endpoints[i]: that endpoint's frozen address and, once
// publication was possible, the first distinct untried one after it.
func pairingDismissTargets(endpoints []pairingEndpoint, i int, publishing bool) []string {
	targets := []string{endpoints[i].addr}
	if publishing {
		for _, alternate := range endpoints[i+1:] {
			if alternate.addr != endpoints[i].addr {
				return append(targets, alternate.addr)
			}
		}
	}
	return targets
}

// pairingPublishes reports whether a setup request may be the one on which the
// joiner shows its invitation. A message whose type cannot be read is assumed
// to be.
func pairingPublishes(blob []byte) bool {
	var head struct {
		Type *int `json:"Type"`
	}
	if json.Unmarshal(blob, &head) != nil || head.Type == nil {
		return true
	}
	return *head.Type == eapNoobKeyExchange
}

// inviterSessionLive reports whether sess is still the live session of a
// pending invitation. Like invitePending it holds inviteMu only for the read.
func (m *Manager) inviterSessionLive(sess *pairingSession) bool {
	m.inviteMu.Lock()
	defer m.inviteMu.Unlock()
	inv, ok := m.getInvite(sess.inviteID)
	if !ok || inv.State != inviteStatePending {
		return false
	}
	current, live := m.getSession(sess.inviteID)
	return live && current == sess
}

// invitePending reports whether inviteID is still a pending invite. inviteMu is
// held only for the read: it also serializes cancellation, decline, expiry and
// pairing commit, none of which may wait on an exchange's network I/O.
func (m *Manager) invitePending(inviteID string) bool {
	m.inviteMu.Lock()
	defer m.inviteMu.Unlock()
	inv, ok := m.getInvite(inviteID)
	return ok && inv.State == inviteStatePending
}

// abandonedState is the state to report for an invite whose pairing was abandoned
// mid-exchange. The recorded terminal state is reported when there is one — a
// cancel's "canceled" is the truthful answer to an invite request that lost to it
// — and "failed" when a teardown left no record at all, or left one that is still
// pending but no longer this request's to publish.
func abandonedState(recorded InviteState) InviteState {
	if recorded == "" || recorded == inviteStatePending {
		return inviteStateFailed
	}
	return recorded
}

// pairingWorthAnotherAddress reports whether a failure describes the address
// rather than the pairing. A peer that answered and refused refuses at every
// address it has, and a teardown of our own cluster is not something a different
// address of the peer's can fix; anything else is a transport or protocol failure
// that the next address may not have.
func pairingWorthAnotherAddress(err error) bool {
	var rejected *pairingRejectedError
	if errors.As(err, &rejected) {
		return false
	}
	return !errors.Is(err, errPairingClusterGone)
}

// newInviteID returns a fresh correlation id of the form "inv-<hex>".
func newInviteID() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "inv-" + hex.EncodeToString(b), nil
}

// outboundIP returns the local IP that routes to target, so the inviter can tell
// the joiner where to POST the Completion Exchange. Returns "" if it can't be
// determined (the joiner then falls back to the source address).
//
// A link-local target (fe80::/10) is only dialable with its scope zone, so the
// zone is preserved on the returned address: dropping it made the joiner's
// return POST unroutable and pairing failed after the PIN step (#69).
func outboundIP(ctx context.Context, target string) string {
	host, _, err := net.SplitHostPort(target)
	if err != nil {
		host = target
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "udp", net.JoinHostPort(host, "9"))
	if err != nil {
		return ""
	}
	defer conn.Close()
	if ua, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		return scopedHost(ua)
	}
	return ""
}

// scopedHost renders the IP of a UDP address, preserving the scope zone that
// link-local addresses (fe80::/10) require to be dialable. net.IP.String()
// drops the zone; without it the address has no route.
func scopedHost(ua *net.UDPAddr) string {
	if ua.Zone != "" {
		return ua.IP.String() + "%" + ua.Zone
	}
	return ua.IP.String()
}

// localScope gives an advertised link-local address the scope zone it needs on
// this machine. A zone names an interface of the machine that wrote it, so the
// one a peer advertises (its own %en0) is meaningless here; the right one is
// that of the connection the peer reached us on, as seen locally (via). Any
// other address is returned unchanged.
func localScope(advertised, via string) string {
	host, port, err := net.SplitHostPort(advertised)
	if err != nil {
		return advertised
	}
	bare, _, _ := strings.Cut(host, "%")
	ip := net.ParseIP(bare)
	if ip == nil || !ip.IsLinkLocalUnicast() || ip.To4() != nil {
		return advertised
	}
	_, zone, _ := strings.Cut(via, "%")
	if zone == "" {
		return net.JoinHostPort(bare, port)
	}
	return net.JoinHostPort(bare+"%"+zone, port)
}

// peerURL renders scheme://hostport + path for a peer address. The host may
// carry an IPv6 scope zone (fe80::…%en0); net/url percent-encodes it (%25en0,
// RFC 6874) because a raw % is rejected as an invalid URL escape and the peer
// would otherwise be undialable (#69).
func peerURL(scheme, hostport, path string) string {
	return (&url.URL{Scheme: scheme, Host: hostport, Path: path}).String()
}
