// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"eapnoob"
)

// completionAuthError signals the Completion Exchange failed EAP-NOOB MAC
// verification — i.e. the joiner entered the wrong PIN — as distinct from a
// transport/protocol failure (peer unreachable, malformed). The joiner maps it
// to a retry only with explicit confirmation from the inviter.
type completionAuthError struct {
	err       error
	remaining *int
}

func (e *completionAuthError) Error() string { return "completion failed: incorrect pin" }

func (e *completionAuthError) Unwrap() error { return e.err }

type respondParams struct {
	InviteID string  `json:"inviteId"`
	Accept   *bool   `json:"accept"`
	Pin      *string `json:"pin"`
}

// handleRespondToInvite submits the PIN (or a decline) for a pending-inbound
// invite (§7.0). On accept it feeds the PIN to the EAP-NOOB Peer, drives the
// Completion Exchange as HTTP client, pins the inviter, records membership, and
// adopts the inviter's cluster identity.
func (m *Manager) handleRespondToInvite(msg *Message) {
	var p respondParams
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		m.codec.RespondErrorData(msg.ID, codeInvalidParams, "invalid params: "+err.Error(), nil)
		return
	}
	if p.InviteID == "" {
		m.codec.RespondErrorData(msg.ID, codeInvalidParams, "inviteId is required", map[string]string{"field": "inviteId"})
		return
	}
	if p.Accept == nil {
		m.codec.RespondErrorData(msg.ID, codeInvalidParams, "accept is required", map[string]string{"field": "accept"})
		return
	}

	// Read the session first so any replacement during the two reads is
	// rejected by the pointer check under the composition lock.
	sess, hasSession := m.getSession(p.InviteID)
	inv, ok := m.getInvite(p.InviteID)
	if !ok {
		m.codec.RespondErrorData(msg.ID, codeUnknownInvite, "unknown inviteId", map[string]string{"inviteId": p.InviteID})
		return
	}
	if !hasSession {
		m.codec.RespondErrorData(msg.ID, codeUnknownInvite, "invite session evicted", map[string]string{"inviteId": p.InviteID})
		return
	}
	if sess.role != roleJoiner {
		m.codec.RespondErrorData(msg.ID, codeInvalidState, "invite is outbound, cannot respond locally",
			map[string]any{"inviteId": p.InviteID, "state": inv.State})
		return
	}
	if inv.State != inviteStatePending {
		m.codec.RespondErrorData(msg.ID, codeInvalidState, "invite is not pending",
			map[string]any{"inviteId": p.InviteID, "state": inv.State})
		return
	}

	// A concurrent local submission must not wait and then consume another
	// attempt. Same-sender supersession and inbound expiry also use sess.mu.
	if !sess.mu.TryLock() {
		m.codec.RespondErrorData(msg.ID, codeInvalidState, "invite response in progress", nil)
		return
	}
	previous := inv.AttemptsRemaining
	var result *Invite
	var expired, invalidPIN bool
	live := m.withPendingJoinerResponse(sess, previous, func(cur *Invite) {
		switch {
		case !*p.Accept:
			m.dropPendingJoinerMember(sess)
			result = m.finishJoinerResponse(sess, cur, inviteStateDeclined, "")
		case p.Pin == nil || !pinPattern.MatchString(*p.Pin):
			invalidPIN = true
		case m.joinerInviteExpired(cur):
			expired = true
		default:
			// Another invite may have been accepted since this one was shown.
			if cid, _ := m.clusterIdentity(); cid != "" {
				m.dropPendingJoinerMember(sess)
				result = m.finishJoinerResponse(sess, cur, inviteStateRejected, "")
			}
		}
	})
	switch {
	case !live:
		sess.mu.Unlock()
		m.respondStaleJoiner(msg)
		return
	case result != nil:
		inviterAddr := sess.addr
		sess.mu.Unlock()
		m.emitNodesChanged()
		if result.State == inviteStateDeclined {
			go m.notifyInviterTerminal(inviterAddr, p.InviteID, "decline", "")
		}
		m.codec.Respond(msg.ID, result)
		return
	case invalidPIN:
		sess.mu.Unlock()
		m.codec.RespondErrorData(msg.ID, codeInvalidParams, "pin must be six digits", map[string]string{"field": "pin"})
		return
	case expired:
		sess.mu.Unlock()
		m.wakeInviteExpiry()
		m.codec.RespondErrorData(msg.ID, codeInvalidState, "invite expired", nil)
		return
	}

	if err := m.runCompletionExchangeLocked(sess, *p.Pin, previous > 0); err != nil {
		m.finishRejectedJoinerResponse(msg, sess, previous, err)
		return
	}

	var pinErr error
	var trustChanged bool
	if !m.withPendingJoinerResponse(sess, previous, func(cur *Invite) {
		// A different invite could have completed while this one was in flight.
		if cid, _ := m.clusterIdentity(); cid != "" {
			pinErr = errors.New("node is already clustered")
		} else {
			pinErr = m.commitJoinerAdmission(sess, cur, &trustChanged)
		}
		if pinErr != nil {
			m.dropPendingJoinerMember(sess)
			result = m.finishJoinerResponse(sess, cur, inviteStateFailed, "")
		} else {
			result = m.finishJoinerResponse(sess, cur, inviteStatePaired, "")
		}
	}) {
		sess.mu.Unlock()
		m.respondStaleJoiner(msg)
		return
	}
	inviterAddr := sess.addr
	inviterDER := append([]byte(nil), sess.peerCert.Raw...)
	sess.mu.Unlock()

	m.trust.announce(&trustChanged)
	if pinErr != nil {
		m.emitNodesChanged()
		go m.notifyInviterAuthenticated(inviterAddr, inviterDER, p.InviteID, "fail")
		m.codec.RespondErrorData(msg.ID, codeInternalError, "pin inviter: "+pinErr.Error(), nil)
		return
	}
	m.emitIdentityChanged()
	m.emitNodesChanged()
	m.codec.Respond(msg.ID, result)
	go m.notifyInviterAuthenticated(inviterAddr, inviterDER, p.InviteID, "ack")
	// Reconcile with the inviter to immediately learn the rest of the cluster.
	go m.reconcileAllMembers()
	log.Printf("invite %s: joined cluster %s via %s", p.InviteID, result.ClusterID, result.FromNodeID)
}

// withPendingJoinerResponse verifies ownership inside the same composition
// boundary as teardown and replacement publication. The caller holds sess.mu;
// never acquire inviteMu here, and publish replies/notifications after unlock.
func (m *Manager) withPendingJoinerResponse(sess *pairingSession, previous int, fn func(*Invite)) bool {
	applied := false
	m.withClusterComposition(func() {
		current, live := m.getSession(sess.inviteID)
		if !live || current != sess || m.teardownPending.Load() {
			return
		}
		inv, ok := m.getInvite(sess.inviteID)
		if !ok || inv.State != inviteStatePending || inv.AttemptsRemaining != previous {
			return
		}
		fn(inv)
		applied = true
	})
	return applied
}

func (m *Manager) respondStaleJoiner(msg *Message) {
	m.codec.RespondErrorData(msg.ID, codeInvalidState, "invite response is no longer current", nil)
}

func (m *Manager) joinerInviteExpired(inv *Invite) bool {
	return inv.CreatedAt > 0 && inv.CreatedAt <= time.Now().Add(-m.effectiveInviteTTL()).UnixMilli()
}

// finishJoinerResponse and dropPendingJoinerMember require sess.mu and rosterMu
// and a verified live pending invitation. Return the transitioned snapshot
// instead of looking it up by ID again after releasing the locks.
func (m *Manager) finishJoinerResponse(sess *pairingSession, inv *Invite, state InviteState, reason string) *Invite {
	now := time.Now().UnixMilli()
	inv.State = state
	inv.Reason = reason
	inv.RespondedAt = &now
	inv.Pin = nil
	inv.AttemptsRemaining = 0
	m.putInvite(inv)
	m.deleteSessionIfCurrent(sess)
	return inv
}

func (m *Manager) dropPendingJoinerMember(sess *pairingSession) {
	if pi := sess.peerPairing; pi != nil {
		if member, ok := m.memberByNodeID(pi.NodeUUID); ok && member.State == statePendingInbound {
			m.removeMemberByUUID(pi.NodeUUID)
		}
	}
}

// finishRejectedJoinerResponse consumes sess.mu and publishes a pending retry
// only on correlated rejection received before the original invite deadline.
func (m *Manager) finishRejectedJoinerResponse(msg *Message, sess *pairingSession, previous int, err error) {
	reason := ""
	var remaining *int
	var authErr *completionAuthError
	if errors.As(err, &authErr) {
		reason = reasonIncorrectPIN
		remaining = authErr.remaining
		if remaining != nil && *remaining == 0 {
			reason = reasonPINExhausted
		}
	}

	var result *Invite
	if !m.withPendingJoinerResponse(sess, previous, func(cur *Invite) {
		if remaining != nil && *remaining > 0 && *remaining == nextPINCount(previous) && sess.peer.CanRetryOOBInput() {
			if !m.joinerInviteExpired(cur) {
				cur.AttemptsRemaining = *remaining
				cur.Pin = nil
				m.putInvite(cur)
				result = cur
				return
			}
			m.dropPendingJoinerMember(sess)
			result = m.finishJoinerResponse(sess, cur, inviteStateExpired, "")
			return
		}
		m.dropPendingJoinerMember(sess)
		result = m.finishJoinerResponse(sess, cur, inviteStateFailed, reason)
	}) {
		sess.mu.Unlock()
		m.respondStaleJoiner(msg)
		return
	}
	inviterAddr := sess.addr
	sess.mu.Unlock()

	log.Printf("pairing: completion failed: %s", pairingFailureDiagnostic(err))
	switch result.State {
	case inviteStateExpired:
		m.emitNodesChanged()
		if err := m.codec.Notify("cluster:invite-expired", result); err != nil {
			log.Printf("emit cluster:invite-expired: %v", err)
		}
		go m.notifyInviterTerminal(inviterAddr, sess.inviteID, "expire", "")
		m.codec.RespondErrorData(msg.ID, codeInvalidState, "invite expired", nil)
		return
	case inviteStateFailed:
		m.emitNodesChanged()
		go m.notifyInviterTerminal(inviterAddr, sess.inviteID, "fail", reason)
	}
	m.codec.Respond(msg.ID, result)
}

// commitJoinerAdmission persists the complete provisional roster and pin
// before making admission.json authoritative. Startup rolls back a provisional
// roster if activation never landed. The caller holds the composition lock;
// trustChanged defers the pin-set announcement until after unlock.
func (m *Manager) commitJoinerAdmission(sess *pairingSession, inv *Invite, trustChanged *bool) error {
	pi := sess.peerPairing
	if m.removalProofBlocksAdmission(pi.NodeUUID, inv.ClusterID, pi.AdmissionEpoch) {
		return fmt.Errorf("peer admission %d was already removed", pi.AdmissionEpoch)
	}
	admitted := *pi
	admitted.ClusterID = inv.ClusterID
	end := m.endorsePeerForAdmission(admitted.NodeUUID,
		certFingerprintFromDER(sess.peerCert.Raw), inv.ClusterID,
		admitted.AdmissionEpoch, sess.localAdmissionEpoch)
	rollback := func(cause error) error {
		var rollbackErr error
		if err := m.trust.remove(admitted.NodeUUID, trustChanged); err != nil {
			m.trust.forget(admitted.NodeUUID, trustChanged)
			rollbackErr = errors.Join(rollbackErr, err)
		}
		m.removeMemberByUUID(admitted.NodeUUID)
		m.removeMemberByUUID(m.identity.NodeUUID)
		rollbackErr = errors.Join(rollbackErr, m.persistMembersErr())
		m.setClusterIdentity("", "")
		return errors.Join(cause, rollbackErr)
	}
	now := time.Now().UnixMilli()
	m.recordMember(&admitted, stateMember, &now)
	m.addSelfMemberForAdmission(inv.ClusterID, sess.localAdmissionEpoch)
	if err := m.persistMembersErr(); err != nil {
		return rollback(err)
	}
	if err := m.trust.pin(peerTrustPin(&admitted, sess.peerCert, []Endorsement{end}), trustChanged); err != nil {
		return rollback(err)
	}
	if err := m.activateAdmission(inv.ClusterID, sess.localAdmissionEpoch); err != nil {
		return rollback(err)
	}
	m.setClusterIdentity(inv.ClusterID, inv.ClusterFriendlyName)
	if err := m.clearRemovalProofAfterAdmission(admitted.NodeUUID, admitted.AdmissionEpoch); err != nil {
		log.Printf("pairing %s: clear superseded removal proof for %s: %v", sess.inviteID, admitted.NodeUUID, err)
	}
	return nil
}

// runCompletionExchangeLocked feeds the PIN to the Peer and drives the
// Completion Exchange as HTTP client until Registered. The caller holds
// sess.mu through the terminal invite transition.
func (m *Manager) runCompletionExchangeLocked(sess *pairingSession, pin string, retry bool) error {
	if sess.addr == "" {
		return fmt.Errorf("inviter address unknown")
	}
	feed := sess.peer.OOBInputNoob
	if retry {
		feed = sess.peer.RetryOOBInputNoob
	}
	if err := feed(noobFromPIN(pin)); err != nil {
		return fmt.Errorf("feed pin: %w", err)
	}

	id, err := newUUIDv4()
	if err != nil {
		return err
	}
	submission := completionSubmission{id: id}
	client := &http.Client{Timeout: pairingHTTPTimeout}
	// Kickoff: empty msg so the inviter's Server.Start() emits the first blob.
	respBlob, err := submission.postCompletionBlob(client, sess.addr, sess.inviteID, nil)
	if err != nil {
		return err
	}
	for {
		if len(respBlob) == 0 {
			return fmt.Errorf("inviter ended completion unexpectedly")
		}
		out, rerr := sess.peer.Receive(respBlob)
		if rerr != nil {
			return fmt.Errorf("peer receive: %w", rerr)
		}
		if out.Done {
			// Only a server-reported verification failure can carry a retry
			// count. A local rejection has a reply of its own (out.Send).
			if out.Err != nil {
				if out.Err.Code == eapnoob.ErrUnrecognizedOOBMsgID || out.Err.Code == eapnoob.ErrHMACVerificationFailed {
					failure := &completionAuthError{err: out.Err}
					if len(out.Send) == 0 {
						failure.remaining = submission.remaining
					}
					return failure
				}
				return fmt.Errorf("completion failed: %w", out.Err)
			}
			break
		}
		respBlob, err = submission.postCompletionBlob(client, sess.addr, sess.inviteID, out.Send)
		if err != nil {
			return err
		}
	}
	if sess.peer.State() != eapnoob.StateRegistered {
		return fmt.Errorf("completion ended in state %s, want Registered", sess.peer.State())
	}
	return nil
}

// A submission is one explicit user action. Only the final protocol message
// gets transport retries, always with the same ID and bytes.
type completionSubmission struct {
	id        string
	remaining *int
}

func (s *completionSubmission) postCompletionBlob(client *http.Client, addr, inviteID string, msg []byte) ([]byte, error) {
	attempts := 1
	var wire struct {
		Type *int `json:"Type"`
	}
	if json.Unmarshal(msg, &wire) == nil && wire.Type != nil && *wire.Type == 6 {
		attempts = inviterNotifyAttempts
	}
	var blob []byte
	var err error
	for attempt := 1; attempt <= attempts; attempt++ {
		env := pairingEnvelope{InviteID: inviteID, Phase: "completion", CompletionID: s.id}
		var reply pairingEnvelope
		blob, err = exchangePairingBlob(context.Background(), client, addr, env, msg, &reply)
		if err == nil {
			if reply.CompletionID != "" && reply.CompletionID != s.id {
				return nil, errInvalidPairingResponse
			}
			s.remaining = nil
			if reply.CompletionID != "" {
				s.remaining = reply.AttemptsRemaining
			}
			return blob, nil
		}
		if attempt < attempts {
			time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
		}
	}
	return nil, err
}

// inviterNotifyAttempts is how many times the joiner retries an out-of-band
// pairing signal before giving up. The inviter's invite/session TTL is the
// remaining safety net.
const inviterNotifyAttempts = 3

func (m *Manager) notifyInviterAuthenticated(inviterAddr string, inviterDER []byte, inviteID, phase string) {
	if inviterAddr == "" {
		return
	}
	tlsConfig, err := m.buildPairingClientTLSConfig(inviterDER)
	if err != nil {
		log.Printf("pairing: could not prepare authenticated %s signal", phase)
		return
	}
	transport := &http.Transport{TLSClientConfig: tlsConfig}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: pairingHTTPTimeout}
	for attempt := 1; attempt <= inviterNotifyAttempts; attempt++ {
		err = postPairingSignalScheme(client, "https", inviterAddr, inviteID, phase, "")
		if err == nil {
			return
		}
		log.Printf("pairing: notify inviter authenticated %s attempt %d/%d: %s",
			phase, attempt, inviterNotifyAttempts, pairingFailureDiagnostic(err))
		if attempt < inviterNotifyAttempts {
			time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
		}
	}
}

// notifyInviterTerminal POSTs a pre-commit pairing outcome signal
// (decline/fail/expire). Retries a few times; remaining failures are logged and
// periodic reconciliation/TTL cleanup is the backstop.
func (m *Manager) notifyInviterTerminal(inviterAddr, inviteID, phase, reason string) {
	if inviterAddr == "" {
		return
	}
	client := &http.Client{Transport: m.pairingTransport, Timeout: pairingHTTPTimeout}
	var err error
	for attempt := 1; attempt <= inviterNotifyAttempts; attempt++ {
		err = postPairingSignal(client, inviterAddr, inviteID, phase, reason)
		if err == nil {
			return
		}
		log.Printf("pairing: notify inviter %s attempt %d/%d: %s",
			phase, attempt, inviterNotifyAttempts, pairingFailureDiagnostic(err))
		if attempt < inviterNotifyAttempts {
			time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
		}
	}
}

// finishInvite transitions an invite to a terminal state and stamps respondedAt.
func (m *Manager) finishInvite(inviteID string, state InviteState) {
	m.finishInviteReason(inviteID, state, "")
}

// finishInviteReason is finishInvite that also stamps a machine-readable reason
// (e.g. "incorrect-pin"). An empty reason leaves the field cleared.
func (m *Manager) finishInviteReason(inviteID string, state InviteState, reason string) {
	if inv, ok := m.getInvite(inviteID); ok {
		now := time.Now().UnixMilli()
		inv.State = state
		inv.Reason = reason
		inv.RespondedAt = &now
		m.putInvite(inv)
	}
}

// respondInvite writes the current Invite as a JSON-RPC result (pin omitted).
func (m *Manager) respondInvite(msg *Message, inviteID string) {
	inv, ok := m.getInvite(inviteID)
	if !ok {
		m.codec.RespondErrorData(msg.ID, codeUnknownInvite, "unknown inviteId", map[string]string{"inviteId": inviteID})
		return
	}
	inv.Pin = nil
	m.codec.Respond(msg.ID, inv)
}
