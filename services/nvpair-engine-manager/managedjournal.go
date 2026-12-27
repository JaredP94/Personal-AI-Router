// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

type managedPortCallback func(context.Context, string, settings.Request) error

type managedPortStatus struct {
	EngineStatus
	settings.ManagedPortResult
}

// moveManagedPort performs one journaled attempt, without prepare-start. The
// broker may authorize a restart by the acknowledged live operation ID.
func (e *Executor) moveManagedPort(ctx context.Context, p settings.ManagedPortMove, call managedPortCallback) (result managedPortStatus) {
	if p.Engine == "omlx" {
		result.Reason = "oMLX server settings are managed in the oMLX app; only the PAIR proxy port can be changed"
		return result
	}
	if err := e.reservedPortError(p.Port); err != nil {
		result.Reason = err.Error()
		return result
	}
	st, err := e.state(p.Engine)
	if err != nil {
		result.Reason = "engine unavailable"
		return result
	}
	if err := waitOperationLock(ctx, st); err != nil {
		result.Reason = err.Error()
		return result
	}
	st.beginOperation(true)
	defer st.unlockOperation()
	err = e.underEngineLock(p.Engine, func(held *enginecoord.EngineLock, lockErr error) error {
		if errors.Is(lockErr, enginecoord.ErrBusy) {
			result.Failure = settings.ManagedPortBusy
		}
		if err := blocked(held, lockErr); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		_, allowStart, err := e.readIntentGate(p.Engine)
		if err != nil {
			return err
		}
		if err := e.syncOverrideForChange(ctx, st, p.Engine); err != nil {
			return err
		}
		saved, err := e.savedOverridePort(p.Engine)
		if err != nil {
			return err
		}
		st.mu.Lock()
		configured, listener, running, adopted := st.plat.Runtime.Port, st.port, st.running, st.adopted
		st.mu.Unlock()
		if saved == 0 || configured != p.ExpectedSourcePort || saved != configured {
			return errors.New("managed engine saved port changed or is unavailable; try again")
		}
		if p.ExpectedListenerPort != 0 && (!running || listener != p.ExpectedListenerPort) {
			return errors.New("managed engine listener changed; try again")
		}
		if configured == p.Port && (!running || listener == p.Port) {
			result.SavedPort = saved
			result.EngineStatus = e.snapshot(p.Engine, st)
			return nil
		}
		if running && adopted && !canMoveAdoptedEngine(st.plat.Runtime) {
			return errors.New("cannot move the externally managed engine; stop it in its own app first")
		}

		// A managed port move doesn't edit launch configuration. As with
		// an ordinary settings seed, use empty text if it cannot be shown.
		launchText, err := launchTextForState(st, saved)
		if err != nil {
			launchText = ""
		}
		request := settings.Request{Engine: p.Engine, RequestID: p.OperationID, SourcePort: saved,
			Settings: settings.Config{ServerPort: p.Port, LaunchText: launchText}}
		if err := call(ctx, settings.BeginManagedMove, request); err != nil {
			// The broker may have committed an unacknowledged begin. No
			// effects or settlement here; resolve-only owns that case.
			return errors.New("managed engine port move was not acknowledged")
		}
		result.Begun = true
		defer e.settleManagedPort(ctx, p.Engine, p.OperationID, call, &result.ManagedPortResult)
		startCtx := context.WithValue(ctx, startAuthorizationKey{}, startAuthorization{p.Engine, p.OperationID})
		result.Failure = e.applyManagedPortLocked(startCtx, st, p, listener, running, allowStart)
		result.EngineStatus = e.snapshot(p.Engine, st)
		return nil
	})
	if err != nil {
		result.Reason = managedMoveRefusal(err)
	}
	return result
}

// managedPortPersist is the write fault boundary; tests exercise a write
// which returns an error after the atomic replacement took effect.
var managedPortPersist = (*Executor).persistPort

func (e *Executor) applyManagedPortLocked(ctx context.Context, st *engineState, p settings.ManagedPortMove, oldListener int, running bool, allowStart func() error) settings.ManagedPortFailure {
	installOpPoint("managed-before-stop")
	if ctx.Err() != nil {
		return settings.ManagedPortCanceled
	}
	if running && e.doStop(st, p.Engine) != nil {
		return settings.ManagedPortStopFailed
	}
	installOpPoint("managed-before-save")
	if ctx.Err() != nil {
		return settings.ManagedPortCanceled
	}
	if err := managedPortPersist(e, p.Engine, p.Port); err != nil {
		// As in set-port, a failed save may leave a running engine stopped.
		// Attempt to restore its old listener, but never write the old port
		// back to disk: even a failed write can have reached it.
		if running && ctx.Err() == nil && allowStart() == nil {
			st.mu.Lock()
			st.port = oldListener
			st.mu.Unlock()
			_ = e.doStart(ctx, st, p.Engine, startOpts{})
		}
		return settings.ManagedPortSaveFailed
	}
	st.mu.Lock()
	st.port, st.plat.Runtime.Port = p.Port, p.Port
	st.mu.Unlock()
	if !running {
		e.emitState(p.Engine)
		return ""
	}
	installOpPoint("managed-before-start")
	if ctx.Err() != nil {
		e.emitState(p.Engine)
		return settings.ManagedPortCanceled
	}
	if allowStart() != nil {
		e.emitState(p.Engine)
		return settings.ManagedPortRestartFailed
	}
	if e.doStart(ctx, st, p.Engine, startOpts{}) != nil {
		return settings.ManagedPortRestartFailed
	}
	return ""
}

// resolveManagedPort acquires the cross-process engine lock without touching
// engineState (including the operation/inventory bookkeeping). OpenEngine
// does not wait for a live owner; this is a refusal, not a replay.
func (e *Executor) resolveManagedPort(ctx context.Context, p settings.ManagedPortResolution, call managedPortCallback) (result settings.ManagedPortResult) {
	if err := ctx.Err(); err != nil {
		result.Reason = err.Error()
		return result
	}
	err := e.underEngineLock(p.Engine, func(held *enginecoord.EngineLock, lockErr error) error {
		if errors.Is(lockErr, enginecoord.ErrBusy) {
			result.Failure = settings.ManagedPortBusy
		}
		if err := blocked(held, lockErr); err != nil {
			return err
		}
		request := settings.Request{Engine: p.Engine, RequestID: p.OperationID}
		if err := call(ctx, settings.ReclaimManagedMove, request); err != nil {
			return errors.New("managed engine port reclaim was not acknowledged")
		}
		result.Begun = true
		defer e.settleManagedPort(ctx, p.Engine, p.OperationID, call, &result)
		installOpPoint("managed-after-reclaim")
		return nil
	})
	if err != nil {
		result.Reason = managedMoveRefusal(err)
	}
	return result
}

// settleManagedPort runs once after begin/reclaim, under the same engine lock.
// The file is the commit point for the port, independent of a write error or
// the outcome of restarting the engine. The broker checks the endpoints.
func (e *Executor) settleManagedPort(ctx context.Context, engine, id string, call managedPortCallback, result *settings.ManagedPortResult) {
	ctx, cancel := settleContext(ctx)
	defer cancel()
	port, err := e.savedOverridePort(engine)
	if err != nil || port < 1 || port > 65535 {
		result.Reason = "managed engine saved port is unavailable"
		return
	}
	result.SavedPort = port
	request := settings.Request{Engine: engine, RequestID: id, Settings: settings.Config{ServerPort: port}}
	if err := call(ctx, settings.SettleManagedMove, request); err != nil {
		result.Reason = "managed engine port settlement was not acknowledged"
		return
	}
	result.Settled = true
}
