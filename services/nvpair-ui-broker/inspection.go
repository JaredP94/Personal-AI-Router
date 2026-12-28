// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"

	"nvpair-shared/engineinspection"
)

const (
	inspectionRequest       = "broker:inspect-engine-updates"
	inspectionChanged       = "broker:engine-updates-changed"
	inspectionSourceChanged = "broker:engine-updates-source"
	inspectionWorkerRequest = "engine:inspect-updates"
	inspectionWorkerChanged = "engine:updates-changed"
)

// The inspection lane, not verbatim worker forwarding, owns these names.
func reservedInspectionNotification(method string) bool {
	switch method {
	case inspectionWorkerRequest, inspectionWorkerChanged, inspectionChanged, inspectionSourceChanged:
		return true
	default:
		return false
	}
}

type inspectionSnapshot struct {
	Generation uint64 `json:"generation"`
	engineinspection.Snapshot
}

// The launch token is allocated before the read pump starts. A source is
// usable only after that launch both registered its handle and emitted ready.
// All transitions and final codec admissions share engineMu. Codec Notify and
// Respond submit to its bounded FIFO (and may wait briefly for delivery); the
// writer goroutine owns all transport I/O. Never call the worker on this lane.
type inspectionSlot struct {
	inspectionFence
	ready       bool // latched even before worker registration
	active      bool
	invalidated bool // live worker; only a validated explicit read can reactivate it
}

type inspectionFence struct {
	owner      *downloadInstance
	worker     *rpcWorker
	generation uint64
}

func (b *Broker) launchEngineManager(start func(func(string, json.RawMessage)) (*rpcWorker, error)) (*rpcWorker, error) {
	owner := b.beginDownloadInstance()
	b.beginInspection(owner)
	w, err := start(func(method string, params json.RawMessage) {
		b.forwardDownloadInstance(owner, method, params)
	})
	if err != nil {
		b.retireInspection(owner)
		return nil, err
	}
	b.setEngineMgr(w)
	b.registerInspectionWorker(owner, w)
	// Watch the exact launch, including disconnects not yet noticed by the
	// supervisor and manual stop/restart paths that don't call onCrash.
	go func() {
		select {
		case <-w.Done():
		case <-w.peer.Done():
		case <-w.peer.Codec().Done():
		}
		b.retireInspection(owner)
	}()
	return w, nil
}

func (b *Broker) beginInspection(owner *downloadInstance) {
	b.engineMu.Lock()
	defer b.engineMu.Unlock()
	b.retireInspectionLocked()
	b.inspection.owner = owner
}

func (b *Broker) registerInspectionWorker(owner *downloadInstance, w *rpcWorker) {
	b.engineMu.Lock()
	defer b.engineMu.Unlock()
	if b.inspection.owner == owner {
		b.inspection.worker = w
		b.activateInspectionLocked()
	}
}

func (b *Broker) markInspectionReady(owner *downloadInstance) {
	b.engineMu.Lock()
	defer b.engineMu.Unlock()
	if b.inspection.owner == owner {
		b.inspection.ready = true
		b.activateInspectionLocked()
	}
}

func inspectionWorkerLost(w *rpcWorker) bool {
	select {
	case <-w.Done():
		return true
	case <-w.peer.Done():
		return true
	case <-w.peer.Codec().Done():
		return true
	default:
		return false
	}
}

func (b *Broker) activateInspectionLocked() {
	s := &b.inspection
	if s.worker == nil || !s.ready || s.active || s.invalidated {
		return
	}
	if inspectionWorkerLost(s.worker) {
		b.retireInspectionLocked()
		return
	}
	// Reserve a final generation for retirement; never wrap or reuse a
	// generation even if this epoch somehow exhausts the wire integer space.
	if s.generation >= engineinspection.MaxInteger-1 {
		return
	}
	s.generation++
	s.active = true
	b.notifyInspectionSourceLocked()
}

func (b *Broker) retireInspection(owner *downloadInstance) {
	b.engineMu.Lock()
	defer b.engineMu.Unlock()
	if owner == nil || b.inspection.owner == owner {
		b.retireInspectionLocked()
	}
}

func (b *Broker) retireInspectionLocked() {
	s := &b.inspection
	if s.owner == nil {
		return
	}
	generation := s.generation
	*s = inspectionSlot{inspectionFence: inspectionFence{generation: generation}}
	if generation < engineinspection.MaxInteger {
		s.generation++
		b.notifyInspectionSourceLocked()
	}
}

func (b *Broker) notifyInspectionSourceLocked() {
	if b.engineSubscribed {
		_ = b.codec.Notify(inspectionSourceChanged, struct {
			Generation uint64 `json:"generation"`
			Ready      bool   `json:"ready"`
		}{b.inspection.generation, b.inspection.active})
	}
}

func (b *Broker) setEngineSubscription(msg *Message) {
	b.engineMu.Lock()
	defer b.engineMu.Unlock()
	b.engineSubscribed = msg.Method == "engine:subscribe"
	_ = b.codec.Respond(msg.ID, SubscriptionResult{Subscribed: b.engineSubscribed})
}

func (b *Broker) currentInspectionLocked() (inspectionFence, bool) {
	s := &b.inspection
	if s.worker != nil && inspectionWorkerLost(s.worker) {
		b.retireInspectionLocked()
	}
	return s.inspectionFence, s.active
}

func (b *Broker) inspectEngineUpdates(msg *Message) {
	const whitespace = " \t\r\n"
	p := bytes.Trim(msg.Params, whitespace)
	if len(p) < 2 || p[0] != '{' || p[len(p)-1] != '}' || len(bytes.Trim(p[1:len(p)-1], whitespace)) != 0 {
		_ = b.codec.RespondError(msg.ID, -32602, "expected empty params object")
		return
	}
	b.engineMu.Lock()
	fence, active := b.currentInspectionLocked()
	canRetry := b.inspection.invalidated && fence.generation < engineinspection.MaxInteger-1
	b.engineMu.Unlock()
	if !active && !canRetry {
		b.inspectionUnavailable(msg.ID)
		return
	}
	go func() {
		result, rpcErr, err := fence.worker.Call(context.Background(), inspectionWorkerRequest, json.RawMessage(`{}`))
		var snapshot *inspectionSnapshot
		if err == nil && rpcErr == nil {
			snapshot = decodeInspectionSnapshot(result)
		}
		b.publishInspectionResponse(msg.ID, fence, snapshot)
	}()
}

func (b *Broker) publishInspectionResponse(id *json.RawMessage, fence inspectionFence, snapshot *inspectionSnapshot) {
	b.engineMu.Lock()
	defer b.engineMu.Unlock()
	current, active := b.currentInspectionLocked()
	if current != fence || snapshot == nil {
		b.inspectionUnavailable(id)
		return
	}
	if b.inspection.invalidated {
		// Enqueue the ready transition before the successful retry response,
		// both at the new generation. Other in-flight reads retain their old fence.
		b.inspection.invalidated = false
		b.activateInspectionLocked()
		active = b.inspection.active
	}
	if !active {
		b.inspectionUnavailable(id)
		return
	}
	snapshot.Generation = b.inspection.generation
	_ = b.codec.Respond(id, snapshot)
}

func (b *Broker) inspectionUnavailable(id *json.RawMessage) {
	_ = b.codec.RespondError(id, -32000, "inspection unavailable")
}

func (b *Broker) forwardInspectionSnapshot(owner *downloadInstance, raw json.RawMessage) {
	b.engineMu.Lock()
	fence, active := b.currentInspectionLocked()
	b.engineMu.Unlock()
	if !active || fence.owner != owner {
		return
	}
	snapshot := decodeInspectionSnapshot(raw)
	b.engineMu.Lock()
	defer b.engineMu.Unlock()
	current, active := b.currentInspectionLocked()
	if !active || current != fence {
		return
	}
	if snapshot == nil {
		// Invalidate what clients last saw and fence reads admitted before this
		// event. Keep the registered worker so a later explicit read can retry.
		b.inspection.active = false
		b.inspection.invalidated = true
		b.inspection.generation++ // active generations leave room for invalidation
		b.notifyInspectionSourceLocked()
		return
	}
	if b.engineSubscribed {
		snapshot.Generation = current.generation
		_ = b.codec.Notify(inspectionChanged, snapshot)
	}
}

// Validate the worker envelope separately: only the broker stamps generation.
func decodeInspectionSnapshot(raw json.RawMessage) *inspectionSnapshot {
	fields := engineinspection.DecodeObject(raw)
	if len(fields) != 3 {
		return nil
	}
	snapshot := engineinspection.DecodeSnapshotFields(fields)
	if snapshot == nil {
		return nil
	}
	return &inspectionSnapshot{Snapshot: *snapshot}
}
