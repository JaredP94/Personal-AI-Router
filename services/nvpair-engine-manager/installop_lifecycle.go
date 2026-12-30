// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"

	"nvpair-shared/enginecoord"
)

func (e *Executor) underEngineLock(engine string, do func(held *enginecoord.EngineLock, err error) error) error {
	resource, err := engineResource(engine)
	if err != nil {
		return err
	}
	held, err := enginecoord.OpenEngine(e.baseDir, resource)
	if err != nil {
		return do(nil, fmt.Errorf("lock engine %q: %w", engine, err))
	}
	defer func() {
		if err := held.Close(); err != nil {
			slog.Warn("close engine lock", "engine", engine, "err", err)
		}
	}()
	if held.Resource() != resource {
		return fmt.Errorf("the held engine lock is not the one for %q", engine)
	}
	return do(held, nil)
}

func (e *Executor) withEngine(st *engineState, engine string, do func(held *enginecoord.EngineLock, err error) error) error {
	st.lockOperation()
	defer st.unlockOperation()
	return e.underEngineLock(engine, do)
}

// blocked is why the engine may not be started, or nil.
func blocked(held *enginecoord.EngineLock, err error) error {
	if err != nil {
		return err
	}
	return held.Unfinished()
}

func (e *Executor) saveIntent(engine string, enabled bool) error {
	if err := writeDesiredIntent(e.baseDir, engine, enabled); err != nil {
		return &intentSaveError{cause: err, enabled: enabled}
	}
	return nil
}

func (e *Executor) StartWith(ctx context.Context, engine string, opts startOpts) (err error) {
	defer e.clearRepaired(engine, &err)
	st, err := e.state(engine)
	if err != nil {
		return err
	}
	ctx, err = e.prepareStart(ctx, engine)
	if err != nil {
		return err
	}
	return e.withEngine(st, engine, func(held *enginecoord.EngineLock, err error) error {
		if err := blocked(held, err); err != nil {
			return err
		}
		if err := e.syncOverride(st, engine); err != nil {
			return err
		}
		if err := e.doStart(ctx, st, engine, opts); err != nil {
			return err
		}
		return e.saveIntent(engine, true)
	})
}

// Stop saves OFF before any stop signal, so a manager that dies part way
// leaves an engine that restore does not start. If the save fails and the store
// cannot be read either, for any lasting or passing fault other than a busy
// store, what this manager started is stopped anyway. After a passing fault a
// saved ON may survive, and the next launch may then start the engine again.
func (e *Executor) Stop(engine string) error {
	st, err := e.state(engine)
	if err != nil {
		return err
	}
	return e.withEngine(st, engine, func(held *enginecoord.EngineLock, err error) error {
		if errors.Is(err, enginecoord.ErrBusy) {
			return err
		}
		saveErr := e.saveIntent(engine, false)
		// A busy store is not read again: that would only wait a second time.
		if saveErr != nil && (errors.Is(saveErr, enginecoord.ErrBusy) || !e.intentUnreadable(engine)) {
			return saveErr
		}
		installOpPoint("stopping")
		why := blocked(held, err)
		st.mu.Lock()
		adopted := st.adopted
		st.mu.Unlock()
		// An adopted engine is not ours to stop unless the user's OFF is saved.
		if why != nil || saveErr != nil && adopted {
			e.stopOwned(st, engine)
			return stopWithIntentResult(st, saveErr, why)
		}
		return stopWithIntentResult(st, saveErr, e.doStop(st, engine))
	})
}

// Attach the outcome while the lifecycle operation is still fenced. Status
// requests and later operations must not race with the error formatter.
func stopWithIntentResult(st *engineState, saveErr, stopErr error) error {
	var failed *intentSaveError
	if errors.As(saveErr, &failed) {
		st.mu.Lock()
		failed.stopped = !st.running
		st.mu.Unlock()
	}
	return errors.Join(saveErr, stopErr)
}

func (e *Executor) intentUnreadable(engine string) bool {
	_, _, err := readDesiredIntent(e.baseDir, engine)
	return err != nil && !errors.Is(err, enginecoord.ErrBusy)
}

// stopOwned signals only the process this manager started and still holds.
// With nothing running it only keeps a passive status from adopting after Stop,
// as doStop does. The caller holds the operation lock.
func (e *Executor) stopOwned(st *engineState, engine string) {
	st.mu.Lock()
	proc := st.proc
	if proc != nil || !st.running {
		st.stopping = true
		if st.healthStop != nil {
			st.healthStop()
			st.healthStop = nil
		}
	}
	st.mu.Unlock()
	if proc != nil {
		proc.stop()
		e.markStopped(st, engine)
	}
}

// Restart never saves OFF, so a failed start leaves the intent as it was.
func (e *Executor) Restart(ctx context.Context, engine string) (err error) {
	defer e.clearRepaired(engine, &err)
	st, err := e.state(engine)
	if err != nil {
		return err
	}
	ctx, err = e.prepareStart(ctx, engine)
	if err != nil {
		return err
	}
	return e.withEngine(st, engine, func(held *enginecoord.EngineLock, err error) error {
		if err := blocked(held, err); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := e.syncOverrideForChange(ctx, st, engine); err != nil {
			return err
		}
		if err := e.doStop(st, engine); err != nil {
			return err
		}
		if err := e.doStart(ctx, st, engine, startOpts{}); err != nil {
			return err
		}
		return e.saveIntent(engine, true)
	})
}

// restoreEnabled starts an engine only on an explicit ON read under the engine lock.
// It never writes the intent.
func (e *Executor) restoreEnabled(ctx context.Context, engine string) error {
	// This read only saves work: an engine that is not ON asks for no grant.
	if enabled, _, err := readDesiredIntent(e.baseDir, engine); err != nil || !enabled {
		return err
	}
	st, err := e.state(engine)
	if err != nil {
		return err
	}
	ctx, err = e.prepareStart(ctx, engine)
	if err != nil {
		return err
	}
	return e.withEngine(st, engine, func(held *enginecoord.EngineLock, err error) error {
		if err := blocked(held, err); err != nil {
			return err
		}
		if enabled, _, err := readDesiredIntent(e.baseDir, engine); err != nil || !enabled {
			return err
		}
		if installed, err := e.Detect(engine); err != nil || !installed {
			return err
		}
		if err := e.syncOverride(st, engine); err != nil {
			return err
		}
		return e.doStart(ctx, st, engine, startOpts{})
	})
}

func (e *Executor) RestoreEnabled(ctx context.Context, excluded ...string) error {
	names := e.reg.Names()
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, engine := range names {
		if slices.Contains(excluded, engine) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.restoreEnabled(ctx, engine); err != nil {
				errs[i] = fmt.Errorf("restore %s: %w", engine, err)
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// Install installs and, if asked, starts under one hold of both locks.
func (e *Executor) Install(ctx context.Context, engine string, start bool, opts startOpts) (err error) {
	defer e.working()()
	defer e.clearRepaired(engine, &err)
	st, err := e.state(engine)
	if err != nil {
		return err
	}
	if start {
		if ctx, err = e.prepareStart(ctx, engine); err != nil {
			return err
		}
	}
	return e.withEngine(st, engine, func(held *enginecoord.EngineLock, err error) error {
		if err != nil {
			return err
		}
		if err := e.installLocked(ctx, held, engine); err != nil || !start {
			return err
		}
		err = held.Unfinished()
		if err == nil {
			err = e.syncOverride(st, engine)
		}
		if err == nil {
			err = e.doStart(ctx, st, engine, opts)
		}
		if err != nil {
			msg := e.engineDisplayName(engine) + " was installed, but its start did not complete. " + e.lifecycleMessage(engine, err)
			return &userError{msg: msg, cause: fmt.Errorf("engine %q was installed, but its start did not complete: %w", engine, err), partial: true}
		}
		return e.saveIntent(engine, true)
	})
}

func (e *Executor) Uninstall(ctx context.Context, engine string) (err error) {
	defer e.working()()
	defer e.clearRepaired(engine, &err)
	st, err := e.state(engine)
	if err != nil {
		return err
	}
	return e.withEngine(st, engine, func(held *enginecoord.EngineLock, err error) error {
		if err != nil {
			return err
		}
		return e.uninstallLocked(ctx, held, engine)
	})
}

// StopAll stops what runs, under the engine lock.
func (e *Executor) StopAll() { e.stopAll(e.shutdownStop) }

// shutdownStop always stops the process this manager started. Anything else
// that runs is stopped only while the engine lock is held and clear.
func (e *Executor) shutdownStop(st *engineState, engine string) error {
	st.lockOperation()
	defer st.unlockOperation()
	st.mu.Lock()
	own, running := st.proc != nil, st.running
	st.mu.Unlock()
	switch {
	case own:
		e.stopOwned(st, engine)
		return nil
	case !running:
		return e.doStop(st, engine) // signals nothing
	}
	return e.underEngineLock(engine, func(held *enginecoord.EngineLock, err error) error {
		// The caller logs the reason and may try again.
		if why := blocked(held, err); why != nil {
			return fmt.Errorf("engine left running: %w", why)
		}
		return e.doStop(st, engine)
	})
}
