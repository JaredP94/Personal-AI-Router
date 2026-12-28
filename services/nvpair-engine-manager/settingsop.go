// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"unicode/utf8"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

const failureLimit = 1000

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
			return userFail(fmt.Errorf("cannot start %s: desired state changed to off", engine), "%s was turned off, so PAIR did not start it.", e.engineDisplayName(engine))
		}
		return nil
	}
	return first, allow, nil
}

// savedOverridePort reads the canonical override without touching engine
// state or taking the engine operation lock. An absent file uses the bundled
// port; zero means there is no authoritative configuration.
func (e *Executor) savedOverridePort(engine string) (int, error) {
	// Validate the engine before using it to identify a file.
	if _, ok := e.reg.Get(engine); !ok {
		return 0, errors.New("unknown engine")
	}
	if e.overrideDir == "" {
		return 0, nil
	}
	saved, found, err := e.reg.resolveOverride(e.overrideDir, engine)
	if err != nil {
		return 0, fmt.Errorf("the saved settings of %s could not be read; fix or remove its settings file", engine)
	}
	if !found {
		return 0, nil
	}
	return saved.Port, nil
}

// syncOverride brings memory in line with the engine's override file, which
// another PAIR process may have written. The caller holds the engine lock.
func (e *Executor) syncOverride(st *engineState, engine string) error {
	if e.overrideDir == "" {
		return nil
	}
	saved, found, err := e.reg.resolveOverride(e.overrideDir, engine)
	if err != nil {
		return fmt.Errorf("the saved settings of %s could not be read; fix or remove its settings file", engine)
	}
	if !found {
		return nil
	}
	e.dropMovedAdopted(st, engine, saved.Port)
	reloaded, err := adoptSaved(st, saved)
	if reloaded {
		e.emitState(engine)
	}
	return err
}

// errSettingsChanged refuses to change an engine that runs with settings this
// process has not applied.
var errSettingsChanged = errors.New("settings changed by another PAIR process; stop the engine and try again")

// syncOverrideForChange is syncOverride for an operation that changes or
// restarts an engine. When the saved port was new to this process and the
// engine already answers there, it refuses: what this process believed about
// the engine was wrong. The engine is adopted even after a deliberate Stop,
// unlike status, or a second call would pass and report a false success. A
// probe that the caller cut short leaves the old port in memory, so that the
// next call probes again. The caller holds the engine lock.
func (e *Executor) syncOverrideForChange(ctx context.Context, st *engineState, engine string) error {
	st.mu.Lock()
	before, listener := st.plat.Runtime.Port, st.port
	st.mu.Unlock()
	if err := e.syncOverride(st, engine); err != nil {
		return err
	}
	st.mu.Lock()
	port := st.plat.Runtime.Port
	st.mu.Unlock()
	if port == before {
		return ctx.Err()
	}
	pathInstalled, _ := e.Detect(engine)
	probeCtx, cancel := context.WithTimeout(ctx, passiveProbeTimeout)
	defer cancel()
	if e.reconcilePresence(probeCtx, engine, st, pathInstalled, port, true).Identified {
		return errSettingsChanged
	}
	if err := ctx.Err(); err != nil {
		st.mu.Lock()
		st.plat.Runtime.Port, st.port = before, listener
		st.mu.Unlock()
		return err
	}
	return nil
}

// dropMovedAdopted forgets an adopted engine whose owner moved it: the saved
// port differs and nothing listens on the old one any more. The caller holds
// the engine lock.
func (e *Executor) dropMovedAdopted(st *engineState, engine string, savedPort int) {
	plat, installDir := st.platformSnapshot()
	st.mu.Lock()
	adopted := st.running && st.adopted && st.proc == nil
	old, configured := st.port, st.plat.Runtime.Port
	st.mu.Unlock()
	if !adopted || savedPort == configured {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), presenceRefusalWindow)
	defer cancel()
	ready := llamaRuntimeProbes(plat.Runtime, installDir).Ready
	if probeListener(ctx, ready, old) != listenerProbeRefused {
		return
	}
	installOpPoint("unanswered")
	// As in status, one refused connection does not prove it is gone.
	if !e.waitUnavailableContext(ctx, ready, old, presenceRefusalWindow) {
		return
	}
	e.markStopped(st, engine)
	// PAIR stopped nothing, so the engine stays open to adoption.
	st.mu.Lock()
	st.stopping = false
	st.mu.Unlock()
}

// adoptSaved makes a stopped engine take the saved values that differ from
// memory, and reports whether it did.
func adoptSaved(st *engineState, saved Runtime) (bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	// The configured values, not the listener: a per-call port is not a change.
	memory := &st.plat.Runtime
	if memory.Port == saved.Port && sameList(memory.LaunchArgs, saved.LaunchArgs) && sameList(memory.LaunchEnv, saved.LaunchEnv) {
		return false, nil
	}
	if st.running {
		return false, errSettingsChanged
	}
	memory.Port, memory.LaunchArgs, memory.LaunchEnv = saved.Port, saved.LaunchArgs, saved.LaunchEnv
	st.port = saved.Port
	return true, nil
}

// sameList tells an absent override from an empty one; empty and nil lists match.
func sameList(a, b *[]string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return slices.Equal(*a, *b)
}

// settleContext outlives the operation's cancellation, with its own limit.
func settleContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), settingsCallbackLimit)
}

// failureText is err's text, short enough to store: a failed stop carries the
// vendor command's whole output.
func failureText(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	if text == "" || !utf8.ValidString(text) {
		return "the settings change failed"
	}
	if len(text) > failureLimit {
		cut := failureLimit
		for !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut]
	}
	return text
}

// SetPort persists and applies an engine's server port under both the
// operation lock and the engine lock, without writing desired intent.
func (e *Executor) SetPort(ctx context.Context, engine string, port int) (EngineStatus, error) {
	return e.setPort(ctx, engine, port, 0)
}

func (e *Executor) setPort(ctx context.Context, engine string, port, expectedSourcePort int) (EngineStatus, error) {
	if engine == "omlx" {
		return EngineStatus{}, userFail(fmt.Errorf("oMLX server settings are managed in the oMLX app; only the PAIR proxy port can be changed"), "oMLX server settings are managed in the oMLX app; only the PAIR proxy port can be changed.")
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
		if err := e.syncOverrideForChange(ctx, st, engine); err != nil {
			return err
		}
		st.mu.Lock()
		configured := st.plat.Runtime.Port
		st.mu.Unlock()
		if expectedSourcePort != 0 && configured != expectedSourcePort {
			return errors.New("managed engine port changed; try again")
		}
		installOpPoint("saving")
		saved := false
		status, err = e.setPortLocked(ctx, st, engine, port, allowStart, func() { saved = true })
		if !saved {
			// A failed save leaves the listener's port in memory, which a later
			// override check would take for another process's change.
			st.mu.Lock()
			st.plat.Runtime.Port = configured
			st.mu.Unlock()
		}
		return err
	})
	if err != nil {
		return EngineStatus{}, err
	}
	return status, nil
}

// ConfigureLaunch applies launch settings and any compensation under one hold
// of both the operation lock and the engine lock, without calling prepareStart
// or writing desired intent. The broker's operation ID authorizes starts. After
// a successful admit, settle records the result before the locks are released.
func (e *Executor) ConfigureLaunch(ctx context.Context, p settings.Configure, rebind func(context.Context, bool) error,
	admit func(context.Context) error, settle func(context.Context, string) error) (settings.LaunchState, error) {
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
		allowLaunch := func(resume bool) bool {
			if resume {
				return first.known && first.enabled
			}
			if err := allow(); err != nil {
				slog.Warn("launch skipped", "engine", p.Engine, "err", err)
				return false
			}
			return true
		}
		if err := e.syncOverrideForChange(ctx, st, p.Engine); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := admit(ctx); err != nil {
			return err
		}
		result, err = e.configureLaunchLocked(ctx, st, p, rebind, allowLaunch)
		settleCtx, cancel := settleContext(ctx)
		defer cancel()
		if serr := settle(settleCtx, failureText(err)); serr != nil {
			err = errors.Join(err, errors.New("the result of this settings change could not be saved; reload the device"))
		}
		return err
	})
	return result, err
}

// restartUnderLock stops then starts a running engine while the caller holds
// both the operation lock and the engine lock, without writing desired intent.
func (e *Executor) restartUnderLock(ctx context.Context, st *engineState, engine string, allowStart func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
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

// restartAfterAction restarts a running engine after a generic manifest
// action with restart_after succeeded. The generic action itself still runs
// before this call, unlocked, so a blocked restart is reported as the action's
// failure although its effect happened. Desired intent is read before the stop
// and rechecked before start, and never written.
func (e *Executor) restartAfterAction(ctx context.Context, st *engineState, engine, action string) error {
	ctx, err := e.prepareStart(ctx, engine)
	if err != nil {
		return fmt.Errorf("action %q: engine %q failed to restart: %w", action, engine, err)
	}
	return e.withEngine(st, engine, func(held *enginecoord.EngineLock, err error) error {
		if err := blocked(held, err); err != nil {
			return fmt.Errorf("action %q: engine %q failed to restart: %w", action, engine, err)
		}
		if !st.isRunning() {
			return nil
		}
		_, allowStart, err := e.readIntentGate(engine)
		if err != nil {
			return fmt.Errorf("action %q: engine %q failed to restart: %w", action, engine, err)
		}
		if err := e.syncOverride(st, engine); err != nil {
			return fmt.Errorf("action %q: engine %q failed to restart: %w", action, engine, err)
		}
		// The check may have found the engine gone; an action starts nothing.
		if !st.isRunning() {
			return nil
		}
		slog.Info("restarting engine after action", "engine", engine, "action", action)
		if err := e.restartUnderLock(ctx, st, engine, allowStart); err != nil {
			return fmt.Errorf("action %q: engine %q failed to restart: %w", action, engine, err)
		}
		return nil
	})
}

// lmsModelAction runs LM Studio load, unload or delete (including its
// restart_after bounce) under one hold of both the operation lock and the
// engine lock, keeping the wait for the operation lock cancellable.
func (e *Executor) lmsModelAction(ctx context.Context, st *engineState, action string, act Action, params json.RawMessage) (json.RawMessage, error) {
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
		restart := act.RestartAfter && st.isRunning()
		var allowStart func() error
		if restart {
			_, allowStart, err = e.readIntentGate("lmstudio")
			if err != nil {
				return err
			}
			if err := e.syncOverrideForChange(ctx, st, "lmstudio"); err != nil {
				return err
			}
			// The check may have found the engine gone; an action starts nothing.
			restart = st.isRunning()
		}
		result, err = e.dispatchAction(ctx, st, "lmstudio", action, act, params)
		if err != nil {
			return err
		}
		st.mu.Lock()
		delete(st.loadModels, p.Model)
		delete(st.restoreModels, p.Model)
		st.mu.Unlock()
		if action == "delete_model" {
			if err := e.deleteLoadProfile(ctx, p.Model); err != nil {
				return err
			}
		}
		if restart {
			if err := e.restartUnderLock(ctx, st, "lmstudio", allowStart); err != nil {
				return fmt.Errorf("action %q: engine %q failed to restart: %w", action, "lmstudio", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
