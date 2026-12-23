// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

type desiredIntent struct {
	enabled bool
	known   bool
}

// readIntentGate reads the engine's saved intent once before any effect and
// returns a check to call immediately before each launch. A read error blocks
// the operation or launch; a newer OFF blocks the launch, while an engine that
// was already OFF before the operation may still be restarted as today.
func (e *Executor) readIntentGate(engine string) (desiredIntent, func() error, error) {
	enabled, known, err := readDesiredIntent(e.baseDir, engine)
	if err != nil {
		return desiredIntent{}, nil, fmt.Errorf("read %s desired state: %w", engine, err)
	}
	first := desiredIntent{enabled: enabled, known: known}
	allow := func() error {
		laterEnabled, laterKnown, err := readDesiredIntent(e.baseDir, engine)
		if err != nil {
			return fmt.Errorf("read %s desired state: %w", engine, err)
		}
		if laterKnown && !laterEnabled && !(first.known && !first.enabled) {
			return fmt.Errorf("cannot start %s: desired state changed to off", engine)
		}
		return nil
	}
	return first, allow, nil
}

// setPortOp persists and applies an engine's server port under both the
// operation lock and the engine lock, without writing desired intent.
func (e *Executor) setPortOp(ctx context.Context, engine string, port int) (EngineStatus, error) {
	if engine == "omlx" {
		return EngineStatus{}, fmt.Errorf("oMLX server settings are managed in the oMLX app; only the PAIR proxy port can be changed")
	}
	if port < 1 || port > 65535 {
		return EngineStatus{}, fmt.Errorf("port must be between 1 and 65535")
	}
	if err := e.reservedPortError(port); err != nil {
		return EngineStatus{}, err
	}
	ctx, err := e.prepareStart(ctx, engine)
	if err != nil {
		return EngineStatus{}, err
	}
	st, err := e.state(engine)
	if err != nil {
		return EngineStatus{}, err
	}
	var status EngineStatus
	err = e.withEngine(st, engine, func(held *enginecoord.EngineLock, err error) error {
		if err := blocked(held, err); err != nil {
			return err
		}
		_, allowStart, err := e.readIntentGate(engine)
		if err != nil {
			return err
		}
		status, err = e.setPortLocked(ctx, st, engine, port, allowStart)
		return err
	})
	if err != nil {
		return EngineStatus{}, err
	}
	return status, nil
}

// configureLaunchOp applies launch settings and any compensation under one hold
// of both the operation lock and the engine lock, without calling prepareStart
// or writing desired intent. The broker's operation ID authorizes starts.
func (e *Executor) configureLaunchOp(ctx context.Context, p settings.Configure, rebind func(context.Context, bool) error) (settings.LaunchState, error) {
	st, err := e.state(p.Engine)
	if err != nil {
		return settings.LaunchState{}, err
	}
	var result settings.LaunchState
	err = e.withEngine(st, p.Engine, func(held *enginecoord.EngineLock, err error) error {
		if err := blocked(held, err); err != nil {
			return err
		}
		first, allow, err := e.readIntentGate(p.Engine)
		if err != nil {
			return err
		}
		allowLaunch := func(checkResume bool) error {
			if checkResume {
				if !(first.known && first.enabled) {
					return errNoResume
				}
				return nil
			}
			return allow()
		}
		result, err = e.configureLaunchLocked(ctx, st, p, rebind, allowLaunch)
		return err
	})
	if err != nil {
		return result, err
	}
	return result, nil
}

// restartUnderLock stops then starts a running engine while the caller holds
// both the operation lock and the engine lock, without writing desired intent.
func (e *Executor) restartUnderLock(ctx context.Context, st *engineState, engine string, allowStart func() error) error {
	if err := e.doStop(st, engine); err != nil {
		return err
	}
	if allowStart != nil {
		if err := allowStart(); err != nil {
			return err
		}
	}
	return e.doStart(ctx, st, engine, startOpts{})
}

// restartAfterActionOp restarts a running engine after a generic manifest
// action with restart_after succeeded. The generic action itself still runs
// before this call, unlocked, so a blocked restart is reported as the action's
// failure although its effect happened. Desired intent is read before the stop
// and rechecked before start, and never written.
func (e *Executor) restartAfterActionOp(ctx context.Context, st *engineState, engine, action string) error {
	ctx, err := e.prepareStart(ctx, engine)
	if err != nil {
		return err
	}
	return e.withEngine(st, engine, func(held *enginecoord.EngineLock, err error) error {
		if err := blocked(held, err); err != nil {
			return err
		}
		st.mu.Lock()
		running := st.running
		st.mu.Unlock()
		if !running {
			return nil
		}
		_, allowStart, err := e.readIntentGate(engine)
		if err != nil {
			return fmt.Errorf("action %q: engine %q failed to restart: %w", action, engine, err)
		}
		slog.Info("restarting engine after action", "engine", engine, "action", action)
		if err := e.restartUnderLock(ctx, st, engine, allowStart); err != nil {
			return fmt.Errorf("action %q: engine %q failed to restart: %w", action, engine, err)
		}
		return nil
	})
}

// lmsModelActionOp runs LM Studio load, unload or delete (including its
// restart_after bounce) under one hold of both the operation lock and the
// engine lock, keeping the wait for the operation lock cancellable.
func (e *Executor) lmsModelActionOp(ctx context.Context, st *engineState, action string, act Action, params json.RawMessage) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, settings.LMStudioModelBudget)
	defer cancel()
	var p struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(params, &p) != nil || !validProfileModel(p.Model) {
		return nil, errors.New("An LM Studio model is required.")
	}
	if act.RestartAfter {
		var err error
		ctx, err = e.prepareStart(ctx, "lmstudio")
		if err != nil {
			return nil, err
		}
	}
	if err := lockLMSOperation(ctx, st); err != nil {
		return nil, err
	}
	defer st.unlockOperation()
	var result json.RawMessage
	err := e.underEngineLock("lmstudio", func(held *enginecoord.EngineLock, err error) error {
		if err := blocked(held, err); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if action == "load_model" {
			result, err = e.runLMSLoad(ctx, st, p.Model)
			return err
		}
		var allowStart func() error
		if act.RestartAfter {
			st.mu.Lock()
			running := st.running
			st.mu.Unlock()
			if running {
				_, allowStart, err = e.readIntentGate("lmstudio")
				if err != nil {
					return err
				}
			}
		}
		result, err = e.dispatchAction(ctx, st, "lmstudio", action, act, params)
		if err != nil {
			return err
		}
		st.mu.Lock()
		delete(st.loadModels, p.Model)
		delete(st.restoreModels, p.Model)
		running := st.running
		st.mu.Unlock()
		if action == "delete_model" {
			if err := e.deleteLoadProfile(ctx, p.Model); err != nil {
				return err
			}
		}
		if act.RestartAfter && running {
			if allowStart == nil {
				_, allowStart, err = e.readIntentGate("lmstudio")
				if err != nil {
					return fmt.Errorf("action %q: engine failed to restart: %w", action, err)
				}
			}
			if err := e.restartUnderLock(ctx, st, "lmstudio", allowStart); err != nil {
				return fmt.Errorf("action %q: engine failed to restart: %w", action, err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
