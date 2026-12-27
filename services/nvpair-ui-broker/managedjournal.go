// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

type managedJournalKind uint8

const (
	managedJournalMove managedJournalKind = iota
	managedJournalResolve
)

type managedJournalOperation struct {
	engine    string
	worker    *rpcWorker
	kind      managedJournalKind
	baseline  *engineSettingsRecord
	from, to  int
	attempt   string
	proxyPort int
	revision  uint64

	// Mutable only under settingsRelayMu. inflight reserves the next
	// transition so a duplicate callback cannot race the journal operation.
	inflight                             bool
	mayHaveBegun, begun, settled, sealed bool
	savedPort                            int
}

type managedJournalDisposition uint8

const (
	managedJournalRefused managedJournalDisposition = iota
	managedJournalNoop
	managedJournalSettled
	managedJournalUnresolved
)

type managedJournalOutcome struct {
	disposition  managedJournalDisposition
	savedPort    int
	failure      settings.ManagedPortFailure
	reason       string
	joined       bool
	mayHaveBegun bool
}

// Only recognized, path-free manager refusals reach the warning. Do not copy
// arbitrary worker diagnostics into errors or logs.
func managedMoveWarning(fallback string, out managedJournalOutcome) string {
	var cause string
	switch out.reason {
	case "engine-changing":
		cause = "another PAIR process is changing the engine; wait for it to finish and retry"
	case "engine-recovery-pending":
		cause = "a previous engine change did not finish; check the engine’s recovery instructions"
	case "engine-folder-link":
		cause = "the engine’s data folder or a folder above it uses a symbolic link; use a real folder"
	case "engine-folder-access":
		cause = "the engine’s data needs private permissions and must belong to the current user"
	case "engine-folder-unsafe":
		cause = "PAIR cannot safely use the engine’s data; check its folder by hand"
	case "engine-storage-unsupported":
		cause = "engine changes require Apple silicon with local APFS and ownership enabled, or Linux with an EXT filesystem"
	}
	if cause == "" && out.failure == settings.ManagedPortBusy {
		cause = "another PAIR process is changing the engine; wait for it to finish and retry"
	}
	if cause == "" {
		return fallback
	}
	return fallback + ": " + cause
}

// The manager caps each callback at 15s, including detached settlement.
// Allow begin, authorize and settle on top of ConfigureBudget (the longest
// readiness probe plus stop headroom); resolve only uses reclaim and settle.
// Each call reserves an additional portFenceTimeout for cancellation/join.
const (
	managedJournalCallbackLimit = 15 * time.Second
	managedJournalResolveBudget = 2 * managedJournalCallbackLimit
)

var managedJournalMoveBudget = settings.ConfigureBudget + 3*managedJournalCallbackLimit

// Sync only an eligible captured mirror, not an intervening edit or managed begin.
func (b *Broker) syncManagedMoveBaseline(parent, engine string, baseline *engineSettingsRecord, savedPort int) (*engineSettingsRecord, error) {
	return b.callSettingsJournal("migrate-saved-port", engine, func() (*engineSettingsRecord, error) {
		return updateSettingsRecord(parent, engine, false, func(record *engineSettingsRecord) (*engineSettingsRecord, error) {
			if !mirrorsConfiguration(record) || !sameDurableRecord(baseline, record) {
				return nil, errSettingsConflict
			}
			record.Snapshot.Settings.ServerPort = savedPort
			record.Snapshot.Revision++
			record.Snapshot.AppliedRevision = record.Snapshot.Revision
			return record, nil
		})
	})
}

func (b *Broker) journaledManagedMove(ctx context.Context, w *rpcWorker, baseline *engineSettingsRecord, move settings.ManagedPortMove) managedJournalOutcome {
	move.OperationID, move.Journaled = settingsID(), true
	op := &managedJournalOperation{engine: move.Engine, worker: w, baseline: cloneSettingsRecord(baseline),
		from: move.ExpectedSourcePort, to: move.Port, attempt: move.OperationID, proxyPort: configuredProxyPort(move.Engine), revision: 2}
	if baseline != nil {
		op.revision = baseline.Snapshot.Revision + 1
	}
	return b.runManagedJournalOperation(ctx, op, "internal:set-port", move, managedJournalMoveBudget)
}

func (b *Broker) journaledManagedResolve(ctx context.Context, w *rpcWorker, baseline *engineSettingsRecord) managedJournalOutcome {
	if baseline == nil || baseline.Managed == nil {
		return managedJournalOutcome{disposition: managedJournalRefused}
	}
	id := settingsID()
	op := &managedJournalOperation{engine: baseline.Snapshot.Engine, worker: w, kind: managedJournalResolve,
		baseline: cloneSettingsRecord(baseline), from: baseline.Managed.From, to: baseline.Managed.To,
		attempt: id, revision: baseline.Snapshot.Revision}
	return b.runManagedJournalOperation(ctx, op, "internal:resolve-managed-port", settings.ManagedPortResolution{Engine: op.engine, OperationID: id}, managedJournalResolveBudget)
}

func (b *Broker) runManagedJournalOperation(ctx context.Context, op *managedJournalOperation, method string, params any, budget time.Duration) managedJournalOutcome {
	if op.worker == nil || op.worker != b.getEngineMgr() || ctx.Err() != nil {
		return managedJournalOutcome{disposition: managedJournalRefused}
	}
	b.settingsRelayMu.Lock()
	if b.managedJournalOperations == nil {
		b.managedJournalOperations = make(map[string]*managedJournalOperation)
	}
	b.managedJournalOperations[op.attempt] = op
	if op.kind == managedJournalMove {
		delete(b.settingsStartGrants, op.engine)
	}
	b.settingsRelayMu.Unlock()

	callCtx, cancel := context.WithTimeout(ctx, budget)
	raw, rpcErr, err := op.worker.CallNoTimeout(callCtx, method, settingsJSON(params))
	cancel()
	var reply settings.ManagedPortResult
	answered := err == nil && rpcErr == nil && json.Unmarshal(raw, &reply) == nil
	joined := answered || cancelManagedPortWrite(op.worker, op.attempt)

	b.settingsRelayMu.Lock()
	op.sealed = true
	// No new callback can enter after sealing. A callback already doing
	// journal I/O remains unresolved until it records its durable result.
	pending := op.inflight
	delete(b.managedJournalOperations, op.attempt)
	result := managedJournalOutcome{failure: reply.Failure, reason: reply.Reason, joined: joined,
		mayHaveBegun: op.begun || op.mayHaveBegun || pending}
	switch {
	case op.settled:
		result.disposition, result.savedPort = managedJournalSettled, op.savedPort
	case result.mayHaveBegun || !joined:
		result.disposition = managedJournalUnresolved
	case answered && !reply.Begun && reply.Reason == "" && op.kind == managedJournalMove:
		result.disposition, result.savedPort = managedJournalNoop, reply.SavedPort
	default:
		result.disposition = managedJournalRefused
	}
	b.settingsRelayMu.Unlock()
	if op.kind == managedJournalMove && result.disposition == managedJournalUnresolved {
		b.wakeEngineRefresh(op.engine)
	}
	return result
}

func (b *Broker) liveManagedMove(engine string) bool {
	b.settingsRelayMu.Lock()
	defer b.settingsRelayMu.Unlock()
	return b.liveManagedMoveLocked(engine)
}

func (b *Broker) liveManagedMoveLocked(engine string) bool {
	for _, op := range b.managedJournalOperations {
		if op.engine == engine && op.kind == managedJournalMove && !op.sealed {
			return true
		}
	}
	return false
}

func (b *Broker) hasManagedJournalOperation(id string) bool {
	b.settingsRelayMu.Lock()
	defer b.settingsRelayMu.Unlock()
	return b.managedJournalOperations[id] != nil
}

var errManagedJournalRelay = errors.New("managed port journal operation is not authorized")

func (b *Broker) handleManagedJournalRelay(ctx context.Context, w *rpcWorker, relay settings.Relay) error {
	req := relay.Request
	parent, err := b.engineSettingsJournalDir()
	if err != nil {
		return err
	}
	settling := relay.Method == settings.SettleManagedMove
	b.settingsRelayMu.Lock()
	op := b.managedJournalOperations[req.RequestID]
	if ctx.Err() != nil || op == nil || op.sealed || op.inflight || op.engine != req.Engine || op.worker != w || w == nil || w != b.getEngineMgr() || op.settled {
		b.settingsRelayMu.Unlock()
		return errManagedJournalRelay
	}
	port := req.Settings.ServerPort
	valid := false
	switch relay.Method {
	case settings.BeginManagedMove:
		valid = op.kind == managedJournalMove && !op.begun && !op.mayHaveBegun && req.SourcePort == op.from && port == op.to
	case settings.ReclaimManagedMove:
		valid = op.kind == managedJournalResolve && !op.begun && !op.mayHaveBegun && req.SourcePort == 0 && port == 0
	case settings.SettleManagedMove:
		valid = op.begun && req.SourcePort == 0 && (port == op.from || port == op.to)
	}
	if !valid {
		b.settingsRelayMu.Unlock()
		return errManagedJournalRelay
	}
	op.inflight = true
	b.settingsRelayMu.Unlock()

	_, txErr := b.callSettingsJournal(relay.Method, req.Engine, func() (*engineSettingsRecord, error) {
		b.settingsRelayMu.Lock()
		active := !op.sealed && b.managedJournalOperations[req.RequestID] == op && w == b.getEngineMgr()
		b.settingsRelayMu.Unlock()
		if !active || ctx.Err() != nil {
			return nil, errManagedJournalRelay
		}
		switch relay.Method {
		case settings.BeginManagedMove:
			saved := settings.Config{ServerPort: op.from, ProxyPort: op.proxyPort, LaunchText: req.Settings.LaunchText}
			return beginManagedMove(parent, b.nodeID, op.engine, op.baseline, saved, op.from, op.to, op.attempt)
		case settings.ReclaimManagedMove:
			return reclaimManagedMove(parent, op.engine, op.baseline, op.attempt)
		default:
			return settleManagedMove(parent, op.engine, op.attempt, op.revision, port)
		}
	})
	uncertain := errors.Is(txErr, enginecoord.ErrUncertain)
	if uncertain {
		if fresh, err := readSettingsJournal(parent); err == nil {
			if settling && managedSettleConfirmed(fresh[op.engine], op.revision, req.Settings.ServerPort) ||
				!settling && managedBeginConfirmed(fresh[op.engine], op.attempt, op.revision, op.from, op.to) {
				txErr = nil
			}
		}
	}
	b.settingsRelayMu.Lock()
	if settling && txErr == nil {
		op.settled, op.savedPort = true, req.Settings.ServerPort
	} else if !settling {
		op.mayHaveBegun, op.begun = uncertain || txErr == nil, txErr == nil
	}
	op.inflight = false
	sealed := op.sealed
	b.settingsRelayMu.Unlock()
	if sealed {
		// A callback already in the store can finish after the operation returns.
		b.wakeEngineRefresh(op.engine)
	}
	if txErr != nil {
		return txErr
	}
	if sealed || ctx.Err() != nil || w != b.getEngineMgr() {
		return errManagedJournalRelay
	}
	return nil
}
