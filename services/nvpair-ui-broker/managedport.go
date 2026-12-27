// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"time"

	settings "nvpair-shared/enginesettings"
)

// A timed-out RPC is not evidence that the worker abandoned its operation.
// Join cancellation on the captured worker before taking fallback/rollback.
// If fencing cannot be confirmed, keep ownership gated rather than guessing.
func (b *Broker) moveManagedOllamaPort(ctx context.Context, worker *rpcWorker, port, source int, expected ollamaPortReconcileState) (*RPCError, error, bool) {
	id := settingsID()
	b.engineConfigMu.Lock()
	if expected != b.ollamaPortReconcileStateLocked() {
		b.engineConfigMu.Unlock()
		return &RPCError{Code: -32000, Message: "managed port state changed"}, nil, true
	}
	finish := b.registerManagedPortOperation(id, managedPortAuthorization{Engine: "ollama", Worker: worker, State: expected})
	b.engineConfigMu.Unlock()
	defer finish()
	_, rpcErr, err := worker.Call(ctx, "internal:set-port", settingsJSON(settings.ManagedPortMove{
		Engine: "ollama", Port: port, ExpectedSourcePort: source, OperationID: id,
	}))
	if err == nil {
		return rpcErr, nil, true
	}
	return rpcErr, err, cancelManagedPortWrite(worker, id)
}

// LM Studio's startup move uses the same worker-owned cancellation join as
// Ollama. It already owns LM Studio port-op, so only this captured worker may
// authorize its prepare-start callback; it must never recursively recover.
func (b *Broker) moveManagedLMStudioPort(ctx context.Context, worker *rpcWorker, port, source int) (json.RawMessage, *RPCError, error, bool) {
	id := settingsID()
	defer b.registerManagedPortOperation(id, managedPortAuthorization{Engine: "lmstudio", Worker: worker})()
	result, rpcErr, err := worker.Call(ctx, "internal:set-port", settingsJSON(settings.ManagedPortMove{
		Engine: "lmstudio", Port: port, ExpectedSourcePort: source, OperationID: id,
	}))
	if err == nil {
		return result, rpcErr, nil, true
	}
	return result, rpcErr, err, cancelManagedPortWrite(worker, id)
}

func cancelManagedPortWrite(worker *rpcWorker, id string) bool {
	fenceCtx, cancel := context.WithTimeout(context.Background(), portFenceTimeout)
	defer cancel()
	_, fenceErr, fenceCallErr := worker.CallNoTimeout(fenceCtx, "internal:cancel-set-port", settingsJSON(map[string]string{"operationId": id}))
	if fenceErr == nil && fenceCallErr == nil {
		return true
	}
	// An unconfirmed join cannot be allowed to persist after a later Apply.
	// Quarantine the captured peer and stop its owned process; keep gates shut.
	worker.peer.Close()
	if worker.cmd != nil && worker.cmd.Process != nil {
		_ = worker.cmd.Process.Kill()
	}
	return false
}

type managedPortAuthorization struct {
	Engine string
	Worker *rpcWorker
	State  ollamaPortReconcileState
}

func (b *Broker) registerManagedPortOperation(id string, operation managedPortAuthorization) func() {
	b.settingsRelayMu.Lock()
	if b.managedPortOperations == nil {
		b.managedPortOperations = make(map[string]managedPortAuthorization)
	}
	b.managedPortOperations[id] = operation
	b.settingsRelayMu.Unlock()
	return func() {
		b.settingsRelayMu.Lock()
		delete(b.managedPortOperations, id)
		b.settingsRelayMu.Unlock()
	}
}

func (b *Broker) managedPortAuthorizedLocked(engine, id string) bool {
	if id == "" {
		return true
	}
	b.settingsRelayMu.Lock()
	operation, ok := b.managedPortOperations[id]
	b.settingsRelayMu.Unlock()
	if !ok || operation.Engine != engine {
		return false
	}
	if engine == "lmstudio" {
		return operation.Worker == b.getEngineMgr()
	}
	return operation.State == b.ollamaPortReconcileStateLocked()
}

// Only values that invalidate the plan belong here; snapshot sequence/health
// refreshes do not. All journal fields are captured under engineConfigMu.
type ollamaPortReconcileState struct {
	epoch           string
	revision        uint64
	phase           string
	config          settings.Config
	explicit        bool
	managed         bool
	pending, source int32
	worker          *rpcWorker
	proxy           *proxyProcess
}

func (b *Broker) ollamaPortReconcileStateLocked() ollamaPortReconcileState {
	state := ollamaPortReconcileState{
		epoch: b.engineSettingsEpoch, managed: b.managedOllamaFacade.Load(),
		pending: b.managedOllamaBackend.Load(), source: b.ollamaBackendPort.Load(),
		worker: b.getEngineMgr(), proxy: b.getProxy(), explicit: b.ollamaExplicitSettings.Load(),
	}
	if r := b.engineSettings["ollama"]; r != nil {
		state.revision, state.phase, state.config = r.Snapshot.Revision, r.Snapshot.Phase, r.Snapshot.Settings
		state.explicit = state.explicit || r.Explicit
	}
	return state
}

// A discarded result can still describe a completed move on an old worker.
// Re-read authoritative state and re-plan; never reuse its consumed candidate.
func (b *Broker) reconcileCurrentOllamaPorts(boundPort int) {
	finish := b.beginPortOperation("ollama")
	defer finish()
	for {
		b.engineConfigMu.Lock()
		readGen := b.engineSettingsGenLocked("ollama")
		b.engineConfigMu.Unlock()
		var fresh map[string]*engineSettingsRecord
		if err := b.retryJournalRead(func() error {
			parent, err := b.engineSettingsJournalDir()
			if err == nil {
				fresh, err = readSettingsJournal(parent)
			}
			return err
		}); err != nil {
			if !b.isStopping() {
				b.endUnreadableOllamaSetup(boundPort)
			}
			return
		}
		b.engineConfigMu.Lock()
		// Another PAIR process may have saved a choice since the last read.
		b.storeCachedSettingsIfUnchangedLocked("ollama", fresh["ollama"], readGen)
		state := b.ollamaPortReconcileStateLocked()
		if state.explicit || !state.managed {
			b.engineConfigMu.Unlock()
			b.reconcileProxyPortOnReadyInOperation(boundPort)
			return
		}
		if state.worker == nil {
			b.engineConfigMu.Unlock()
			return
		}
		var status ollamaPortStatus
		var known bool
		current := b.ollamaPortIOUnlockedLocked(func() {
			status, known = b.enginePortStatusWithRetry(state.worker, "ollama", 0)
		})
		if !current {
			b.engineConfigMu.Unlock()
			continue
		}
		if !known {
			b.engineConfigMu.Unlock()
			if !b.isStopping() {
				b.blockOllamaFacadeSetup("Ollama status could not be verified", boundPort)
			}
			return
		}
		if state.proxy != nil {
			if ready, port := state.proxy.Status(); ready {
				boundPort = port
			}
		}
		plan := planManagedOllamaPorts(true, status, b.availableOffOllamaHostAlias(func(port int) bool {
			return port == managedOllamaFacadePort && boundPort == managedOllamaFacadePort || tcpPortAvailable(port)
		}))
		b.ollamaBackendPort.Store(int32(status.Port))
		if plan.Blocked != "" {
			if !b.ollamaPortIOUnlockedLocked(func() { b.setOllamaProxyFallback(status.Port) }) {
				b.engineConfigMu.Unlock()
				continue
			}
			b.recordBlockedOllamaFacade(plan.Blocked)
			b.markOllamaPortReady()
		} else {
			b.managedOllamaBackend.Store(int32(plan.BackendPort))
		}
		b.engineConfigMu.Unlock()
		b.reconcileProxyPortOnReadyInOperation(boundPort)
		return
	}
}

// ollamaStatusBudget bounds all attempts together, calls included.
const ollamaStatusBudget = 15 * time.Second

// enginePortStatusWithRetry uses the same bounded cadence for both engines.
// It gives up once the captured manager is replaced; probePort preserves
// LM Studio's separate compatibility-listener probe during planning.
func (b *Broker) enginePortStatusWithRetry(worker *rpcWorker, engine string, probePort int) (ollamaPortStatus, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), ollamaStatusBudget)
	defer cancel()
	params := settingsJSON(struct {
		Engine string `json:"engine"`
		Port   int    `json:"port,omitempty"`
	}{engine, probePort})
	for attempt := 0; ; attempt++ {
		result, rpcErr, err := worker.Call(ctx, "engine:status", params)
		var status ollamaPortStatus
		if err == nil && rpcErr == nil && json.Unmarshal(result, &status) == nil && status.Port > 0 && b.getEngineMgr() == worker {
			return status, true
		}
		if attempt == len(journalRetryDelays) || b.getEngineMgr() != worker {
			return ollamaPortStatus{}, false
		}
		select {
		case <-b.stopping:
			return ollamaPortStatus{}, false
		case <-ctx.Done():
			return ollamaPortStatus{}, false
		case <-time.After(journalRetryDelays[attempt]):
		}
	}
}

// Caller owns engineConfigMu, but never lends it to a worker round trip. Even
// set-port's rollback can prepare-start back into this broker. Revalidate after
// every call, and let a fresh pass use current state instead of stale results.
func (b *Broker) ollamaPortIOUnlockedLocked(call func()) bool {
	before := b.ollamaPortReconcileStateLocked()
	b.engineConfigMu.Unlock()
	call()
	b.engineConfigMu.Lock()
	return before == b.ollamaPortReconcileStateLocked()
}
