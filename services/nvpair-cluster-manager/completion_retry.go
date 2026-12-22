// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/sha256"
	"slices"
)

const pinAttempts = 3

func nextPINCount(previous int) int {
	if previous == 0 {
		previous = pinAttempts
	}
	return previous - 1
}

// completionExchange belongs to a single inviter session under sess.mu.
// Keep only a fingerprint of the final protocol message, not the input or
// the request body. At most two rejected IDs precede the current exchange.
type completionExchange struct {
	id        string
	previous  []string
	final     [sha256.Size]byte
	rejection []byte
}

func (x *completionExchange) rememberFinal(msg []byte) {
	x.final = sha256.Sum256(msg)
}

func (x *completionExchange) matchesFinal(id string, msg []byte) bool {
	return id == x.id && (id == "" || x.final == sha256.Sum256(msg))
}

// A fresh ID must begin with a kickoff, and can replace an exchange only
// after a definitive rejection. Never reopen a rejected exchange, including
// by dropping the retry extension mid-conversation.
func (x *completionExchange) accept(id string, msg []byte) bool {
	if id == x.id {
		return x.rejection == nil || x.matchesFinal(id, msg)
	}
	if len(id) != 36 || len(msg) != 0 || slices.Contains(x.previous, id) {
		return false
	}
	if x.id != "" {
		if x.rejection == nil {
			return false
		}
		x.previous = append(x.previous, x.id)
	}
	x.id = id
	x.rejection = nil
	return true
}

// The caller holds inviteMu and sess.mu. Debit the invitation only while it
// and this exact session are still live under the teardown boundary.
func (m *Manager) recordPINRejectionLocked(sess *pairingSession, msg, reply []byte) (remaining int, applied bool) {
	_, applied = m.withPendingPairing(sess.inviteID, sess, func(inv *Invite) {
		remaining = nextPINCount(inv.AttemptsRemaining)
		if remaining == 0 {
			m.finishInviteReason(sess.inviteID, inviteStateFailed, reasonPINExhausted)
			m.deleteSession(sess.inviteID)
			return
		}
		inv.AttemptsRemaining = remaining
		m.putInvite(inv)
		sess.completion.rememberFinal(msg)
		sess.completion.rejection = reply
	})
	return remaining, applied
}
