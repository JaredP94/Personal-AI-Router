// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"

	"nvpair-shared/enginecoord"
)

// repairOp is only for an explicit, confirmed user action. It neither stops,
// starts nor removes anything, and never writes the intent.
func (e *Executor) repairOp(engine string) (enginecoord.RepairResult, error) {
	var result enginecoord.RepairResult
	resource, err := engineResource(engine)
	if err != nil {
		return result, err
	}
	st, err := e.state(engine)
	if err != nil {
		return result, err
	}
	st.lockOperation()
	defer st.unlockOperation()
	result, err = enginecoord.Repair(e.baseDir, resource)
	if err == nil && result.Outcome == enginecoord.RepairDone {
		e.refreshRepaired(engine)
	}
	return result, err
}

// completeRepairsOp ends the repairs that a restart of the computer has made safe.
func (e *Executor) completeRepairsOp() error {
	var failures []error
	for _, engine := range e.reg.Names() {
		if _, err := engineResource(engine); err != nil {
			continue
		}
		st, err := e.state(engine)
		if err != nil {
			continue // no platform block, so PAIR never changed it here
		}
		failures = append(failures, e.withEngine(st, engine, func(held *enginecoord.EngineLock, err error) error {
			if err != nil {
				return err
			}
			cleared, err := held.CompleteRepair()
			if cleared {
				e.refreshRepaired(engine)
			}
			return err
		}))
	}
	return errors.Join(failures...)
}

// refreshRepaired reports an engine that is no longer blocked. The caller holds
// the operation lock.
func (e *Executor) refreshRepaired(engine string) {
	_, _ = e.Detect(engine) // the emitted state carries what was found
	e.reporter.clear(installFailedID(engine))
	e.emitState(engine)
}
