// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"log/slog"
	"time"
)

// This is the manual-nodes topology warning window (three 10-second probes).
// Unchanged failed probes need not emit a notification, so measure from the
// first loss of proof rather than counting notifications.
const manualWorkloadLossGrace = 30 * time.Second

type manualWorkloadLoss struct {
	alias, address      string
	principal, recordID string // used only to invalidate the wait on trust withdrawal
	deadline            time.Time
	timer               *time.Timer // nil during the handoff, before the last-source check
}

// Reserve the handoff before removing the manual claim so a concurrent scanner
// loss cannot sweep while we decide which proof still survives the withdrawal.
func (b *Broker) beginManualWorkloadLoss(peer string, prior *manualNodeStatus) *manualWorkloadLoss {
	b.manualMu.Lock()
	defer b.manualMu.Unlock()
	if b.manualLossStopped || b.isStopping() || !b.currentPeerProof(prior.ClusterUUID, prior.PeerRecordID) {
		return nil
	}
	if b.manualWorkloadLosses == nil {
		b.manualWorkloadLosses = make(map[string]*manualWorkloadLoss)
	}
	if loss := b.manualWorkloadLosses[peer]; loss != nil {
		return loss
	}
	loss := &manualWorkloadLoss{alias: prior.ID, address: prior.Address, principal: prior.ClusterUUID, recordID: prior.PeerRecordID, deadline: time.Now().Add(manualWorkloadLossGrace)}
	b.manualWorkloadLosses[peer] = loss
	return loss
}

func (b *Broker) confirmManualWorkloadLoss(peer string, loss *manualWorkloadLoss) {
	b.manualMu.Lock()
	defer b.manualMu.Unlock()
	if b.manualWorkloadLosses[peer] != loss || loss.timer != nil {
		return
	}
	if b.hasDecisionInventory(peer) {
		b.cancelManualWorkloadLossLocked(peer)
		return
	}
	b.manualLossWork.Add(1)
	loss.timer = time.AfterFunc(time.Until(loss.deadline), func() {
		defer b.manualLossWork.Done()
		b.expireManualWorkloadLoss(peer, loss)
		b.manualMu.Lock()
		if b.manualWorkloadLosses[peer] == loss {
			delete(b.manualWorkloadLosses, peer)
		}
		b.manualMu.Unlock()
	})
}

// A recovery frame cancels only if it made it into decision inventory. While
// handing off, the old manual claim is still being removed and cannot count
// as recovery. In that case the post-removal check decides what survived.
func (b *Broker) cancelManualWorkloadLosses(peer string) {
	b.manualMu.Lock()
	defer b.manualMu.Unlock()
	if loss := b.manualWorkloadLosses[peer]; loss != nil {
		b.store.mu.RLock()
		n := b.store.nodes[peer]
		proven := (loss.timer != nil || n.manual == nil) && b.hasDecisionClaim(n)
		b.store.mu.RUnlock()
		if proven {
			b.cancelManualWorkloadLossLocked(peer)
		}
	}
}

// Removal and replacement end the old alias immediately. Use the configured
// address even across worker replay, which clears the live status cache.
func (b *Broker) finishManualWorkloadLoss(alias, address, replacement string) {
	b.manualMu.Lock()
	var departed string
	for peer, loss := range b.manualWorkloadLosses {
		if loss.alias == alias && (address == "" || address != loss.address || (replacement != "" && replacement != peer)) {
			b.cancelManualWorkloadLossLocked(peer)
			departed = peer
			break
		}
	}
	b.manualMu.Unlock()
	if departed != "" && !b.hasDecisionInventory(departed) && !b.isStopping() {
		b.failWorkloadsForNode(departed, departed)
	}
}

func (b *Broker) withdrawUnauthorizedManualWorkloadLosses() {
	b.manualMu.Lock()
	var departed []string
	for peer, loss := range b.manualWorkloadLosses {
		if !b.currentPeerProof(loss.principal, loss.recordID) {
			b.cancelManualWorkloadLossLocked(peer)
			departed = append(departed, peer)
		}
	}
	b.manualMu.Unlock()
	for _, peer := range departed {
		if !b.hasDecisionInventory(peer) && !b.isStopping() {
			b.failWorkloadsForNode(peer, peer)
		}
	}
}

func (b *Broker) expireManualWorkloadLoss(peer string, loss *manualWorkloadLoss) {
	now := time.Now()
	count := 0
	for _, wl := range b.workloads.ActiveForNode(peer) {
		params := markWorkloadFailed(wl.Info, now, "node "+peer+" went offline")
		if params != nil && b.emitManualWorkloadFailure(peer, loss, params, wl.LastSeen) {
			count++
		}
	}
	if count != 0 {
		slog.Info("marking in-flight workloads failed for departed node", "node", peer, "uuid", peer, "count", count)
	}
}

func (b *Broker) emitManualWorkloadFailure(peer string, loss *manualWorkloadLoss, params json.RawMessage, seenAt time.Time) bool {
	b.workloadEmitMu.Lock()
	defer b.workloadEmitMu.Unlock()
	const upsert = "workloads:upsert"
	// Commit only while this exact wait, decision inventory, and workload
	// sighting are still current. Release both topology locks before fan-out.
	b.manualMu.Lock()
	b.store.mu.RLock()
	applied := b.manualWorkloadLosses[peer] == loss && !b.isStopping() && !b.hasDecisionClaim(b.store.nodes[peer]) &&
		b.applyWorkloadEvent(upsert, params, workloadInferred, seenAt)
	b.store.mu.RUnlock()
	b.manualMu.Unlock()
	if applied {
		b.emitAppliedWorkloadEvent(upsert, params)
	}
	return applied
}

func (b *Broker) cancelManualWorkloadLossLocked(peer string) {
	loss := b.manualWorkloadLosses[peer]
	delete(b.manualWorkloadLosses, peer)
	if loss.timer != nil && loss.timer.Stop() {
		b.manualLossWork.Done() // a successfully stopped callback will not run
	}
}

func (b *Broker) stopManualWorkloadLoss() {
	b.manualMu.Lock()
	b.manualLossStopped = true
	for peer := range b.manualWorkloadLosses {
		b.cancelManualWorkloadLossLocked(peer)
	}
	b.manualMu.Unlock()
	b.manualLossWork.Wait()
}
