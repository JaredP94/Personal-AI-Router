// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import "time"

// This is the manual-nodes topology warning window (three 10-second probes).
// Unchanged failed probes need not emit a notification, so measure from the
// first loss of proof rather than counting notifications.
const manualWorkloadLossGrace = 30 * time.Second

type manualWorkloadLoss struct {
	peer  string
	timer *time.Timer // nil after expiry; the alias is still an unproven preview
}

// deferManualWorkloadLoss remembers a peer only for workload lifecycle, just
// before withdrawing its last manual source. A live scanner claim still counts
// as proof, so no absence has begun in that case.
func (b *Broker) deferManualWorkloadLoss(alias, peer string) {
	b.manualMu.Lock()
	defer b.manualMu.Unlock()
	if b.manualLossStopped || b.isStopping() || b.manualWorkloadLosses[alias] != nil {
		return
	}
	b.store.mu.RLock()
	scanner := b.store.nodes[peer].scanner
	b.store.mu.RUnlock()
	if scanner != nil && b.decisionInventory(*scanner) {
		return
	}
	if b.manualWorkloadLosses == nil {
		b.manualWorkloadLosses = make(map[string]*manualWorkloadLoss)
	}
	loss := &manualWorkloadLoss{peer: peer}
	b.manualWorkloadLosses[alias] = loss
	b.manualLossWork.Add(1)
	loss.timer = time.AfterFunc(manualWorkloadLossGrace, func() {
		defer b.manualLossWork.Done()
		b.manualMu.Lock()
		expired := b.manualWorkloadLosses[alias] == loss && !b.isStopping() && !b.hasDecisionInventory(peer)
		loss.timer = nil
		b.manualMu.Unlock()
		if expired {
			b.failWorkloadsForNode(peer, peer)
		}
	})
}

// A proof from any source retires the absence, not just the proof from the
// alias that first went unverified. Do not let a stale timer act on a new miss.
func (b *Broker) cancelManualWorkloadLosses(peer string) {
	b.manualMu.Lock()
	defer b.manualMu.Unlock()
	for alias, loss := range b.manualWorkloadLosses {
		if loss.peer == peer {
			b.cancelManualWorkloadLossLocked(alias)
		}
	}
}

// Removal or proof of a different peer is an explicit end to this alias's
// relationship with the old peer. It does not wait out a probe-loss deadline.
func (b *Broker) finishManualWorkloadLoss(alias, replacement string) {
	b.manualMu.Lock()
	loss := b.manualWorkloadLosses[alias]
	if loss == nil || loss.peer == replacement {
		b.manualMu.Unlock()
		return
	}
	b.cancelManualWorkloadLossLocked(alias)
	b.manualMu.Unlock()
	if !b.hasDecisionInventory(loss.peer) && !b.isStopping() {
		b.failWorkloadsForNode(loss.peer, loss.peer)
	}
}

func (b *Broker) cancelManualWorkloadLossLocked(alias string) {
	loss := b.manualWorkloadLosses[alias]
	delete(b.manualWorkloadLosses, alias)
	if loss != nil && loss.timer != nil && loss.timer.Stop() {
		b.manualLossWork.Done() // a successfully stopped callback will not run
	}
}

func (b *Broker) stopManualWorkloadLoss() {
	b.manualMu.Lock()
	b.manualLossStopped = true
	for alias := range b.manualWorkloadLosses {
		b.cancelManualWorkloadLossLocked(alias)
	}
	b.manualMu.Unlock()
	b.manualLossWork.Wait()
}

func (b *Broker) hasUnprovenManualWorkloadPeer(peer string) bool {
	b.manualMu.Lock()
	defer b.manualMu.Unlock()
	for _, loss := range b.manualWorkloadLosses {
		if loss.peer == peer {
			return true
		}
	}
	return false
}
