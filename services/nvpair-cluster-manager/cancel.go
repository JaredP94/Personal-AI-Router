// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"log"
	"sync"
)

type cancelInviteParams struct {
	InviteID string `json:"inviteId"`
}

// handleCancelInvite aborts a pending outbound (inviter-side) invite: it tears
// down the EAP-NOOB Server session — which invalidates the PIN, so a later
// joiner-driven Completion POST now hits the 409 unknown-invite branch and can
// no longer complete the join — flips the invite to canceled, and best-effort
// notifies the joiner so its pending PIN prompt clears. Valid only for a
// pending outbound invite (mirroring respond-to-invite's guards): an inbound or
// non-pending invite returns -32002, an unknown/evicted invite -32001 (§7.0).
func (m *Manager) handleCancelInvite(msg *Message) {
	var p cancelInviteParams
	if err := json.Unmarshal(msg.Params, &p); err != nil {
		m.codec.RespondErrorData(msg.ID, codeInvalidParams, "invalid params: "+err.Error(), nil)
		return
	}
	if p.InviteID == "" {
		m.codec.RespondErrorData(msg.ID, codeInvalidParams, "inviteId is required", map[string]string{"field": "inviteId"})
		return
	}

	inv, ok := m.getInvite(p.InviteID)
	if !ok {
		m.codec.RespondErrorData(msg.ID, codeUnknownInvite, "unknown inviteId", map[string]string{"inviteId": p.InviteID})
		return
	}
	sess, ok := m.getSession(p.InviteID)
	if !ok {
		// No live session means the pairing already reached a terminal state
		// (paired/failed/declined/canceled) — nothing left to cancel.
		m.codec.RespondErrorData(msg.ID, codeInvalidState, "invite is not pending",
			map[string]any{"inviteId": p.InviteID, "state": inv.State})
		return
	}
	if sess.role != roleInviter {
		m.codec.RespondErrorData(msg.ID, codeInvalidState, "invite is inbound, cannot cancel locally",
			map[string]any{"inviteId": p.InviteID, "state": inv.State})
		return
	}

	// Authoritative section. The joiner-driven Completion holds sess.mu across
	// its verify → pin → record → flip-to-paired, and handlePairingCompletion
	// re-reads the invite state under the same lock. Taking sess.mu here and
	// re-reading the state makes cancel and Completion mutually exclusive: a
	// Completion that already committed is honored (we report the terminal state
	// rather than tearing down a finished pairing and adding a member behind it),
	// and a cancel that wins deterministically prevents the join.
	m.inviteMu.Lock()
	sess.mu.Lock()
	cur, ok := m.getInvite(p.InviteID)
	if !ok || cur.State != inviteStatePending {
		sess.mu.Unlock()
		m.inviteMu.Unlock()
		state := inviteStateFailed
		if ok {
			state = cur.State
		}
		m.codec.RespondErrorData(msg.ID, codeInvalidState, "invite is not pending",
			map[string]any{"inviteId": p.InviteID, "state": state})
		return
	}
	// Deleting the Server session invalidates the PIN; a later Completion POST
	// then hits handlePairingCompletion's unknown-invite / not-pending branches.
	m.finishInvite(p.InviteID, inviteStateCanceled)
	m.deleteSession(p.InviteID)
	joinerAddr := sess.joinerAddr
	sess.mu.Unlock()
	m.maybeLeaveInviteCreatedClusterLocked()
	m.inviteMu.Unlock()

	// Best-effort: tell the joiner so its pending prompt clears. If the joiner is
	// unreachable, the teardown above still prevents the join.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), pairingHTTPTimeout)
		defer cancel()
		m.notifyJoinerCanceled(ctx, joinerAddr, p.InviteID)
	}()

	log.Printf("invite %s: canceled by inviter", p.InviteID)
	m.respondInvite(msg, p.InviteID)
}

// dismissPairing sends the best-effort cancel for inviteID to each target at
// once and waits for every one. It runs after local state is settled and
// before the invite request is answered, outside every lock. It is bounded by
// pairingDismissBudget and by what is left of ctx (nothing is sent once that
// is spent), and is never retried. Its outcome is not interpreted: a joiner
// answers 200 even for an ID it does not hold, so no reply proves dismissal.
// Delivery to an unreachable joiner is not assumed; its invitation then ends
// at its TTL.
func (m *Manager) dismissPairing(ctx context.Context, inviteID string, targets []string) {
	if len(targets) == 0 || !budgetLeft(ctx) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, pairingDismissBudget)
	defer cancel()
	var wg sync.WaitGroup
	for _, target := range targets {
		wg.Go(func() { m.notifyJoinerCanceled(ctx, target, inviteID) })
	}
	wg.Wait()
}

// notifyJoinerCanceled POSTs a best-effort "cancel" pairing envelope to the
// joiner within ctx, over the direct pairing client, so it can drop its
// pending-inbound invite and dismiss the PIN prompt. Failures are logged and
// ignored — the inviter-side teardown is authoritative.
func (m *Manager) notifyJoinerCanceled(ctx context.Context, joinerAddr, inviteID string) {
	if joinerAddr == "" {
		return
	}
	client, release := m.pairingClient(ctx)
	defer release()
	if _, err := postPairingBlob(ctx, client, joinerAddr, inviteID, "cancel", nil); err != nil {
		log.Printf("pairing: notify joiner cancel: %s", pairingFailureDiagnostic(err))
	}
}
