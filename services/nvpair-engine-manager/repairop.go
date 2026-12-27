// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"

	"nvpair-shared/enginecoord"
)

// repairEngine is only for an explicit, confirmed user action. It neither stops,
// starts nor removes anything. Before it ends a block it saves the intent OFF,
// because the files may be partial and must not be started unasked.
func (e *Executor) repairEngine(engine string) (enginecoord.RepairResult, error) {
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
	if intent := enginecoord.InspectDesiredState(e.baseDir, rejectsIntent); intent.State == enginecoord.IntentUnsafe {
		return result, enginecoord.ErrUnsafe
	}
	result, err = enginecoord.Repair(e.baseDir, resource, e.savesOff(engine))
	if err == nil && result.Outcome == enginecoord.RepairDone {
		e.refreshRepaired(engine)
		e.clearRepairFailure()
	}
	return result, err
}

// completeRepairs ends the repairs that a restart of the computer has made
// safe, saving each intent OFF first, and returns the engines it cleared. An
// engine whose finished save failed after publication is not returned, though
// it may already be OFF and unblocked.
func (e *Executor) completeRepairs() ([]string, error) {
	var cleared []string
	var failures []error
	for _, engine := range e.reg.Names() {
		resource, err := engineResource(engine)
		if err != nil {
			continue
		}
		st, err := e.state(engine)
		if err != nil {
			continue // no platform block, so PAIR never changed it here
		}
		// Taking the lock refuses a change another process is making, so take
		// it only for a waiting repair, or for a record that must be reported.
		waiting, err := enginecoord.RepairWaiting(e.baseDir, resource)
		if errors.Is(err, enginecoord.ErrUnsupported) || (err == nil && !waiting) {
			continue // storage without engine records has nothing to complete
		}
		failures = append(failures, e.withEngine(st, engine, func(held *enginecoord.EngineLock, err error) error {
			if err != nil {
				return err
			}
			done, err := held.CompleteRepair(e.savesOff(engine))
			if done {
				cleared = append(cleared, engine)
				e.refreshRepaired(engine)
			}
			return err
		}))
	}
	return cleared, errors.Join(failures...)
}

// savesOff saves the intent OFF for a repair. A store proven damaged can turn
// nothing on, so it does not hold the repair.
func (e *Executor) savesOff(engine string) func() error {
	return func() error {
		err := e.saveIntent(engine, false)
		if err != nil && !errors.Is(err, enginecoord.ErrBusy) {
			if damaged, _ := e.intentProvenDamaged(); damaged {
				return nil
			}
		}
		return err
	}
}

// intentProof judges one read of the intent store. Only missing data and data
// that does not decode are proof of damage; other errors are returned.
func intentProof(data []byte, err error) (bool, error) {
	if enginecoord.IsStoreMissing(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return rejectsIntent(data), nil
}

func rejectsIntent(data []byte) bool {
	_, err := decodeDesiredIntent(data)
	return err != nil
}

func (e *Executor) intentProvenDamaged() (bool, error) {
	return intentProof(enginecoord.Read(e.baseDir, enginecoord.DesiredState))
}

// resetIntent replaces an intent store proven damaged with an empty one, and
// reports whether it did. It is only for an explicit, confirmed user action.
// False with an error can still mean the store was replaced, so read it again.
func (e *Executor) resetIntent() (bool, error) {
	if damaged, err := e.intentProvenDamaged(); !damaged {
		return false, err
	}
	installOpPoint("resetting")
	return enginecoord.ResetDamaged(e.baseDir, enginecoord.DesiredState, []byte(`{"engines":{}}`), rejectsIntent)
}

// refreshRepaired reports an engine that is no longer blocked. The caller holds
// the operation lock.
func (e *Executor) refreshRepaired(engine string) {
	_, _ = e.Detect(engine) // the emitted state carries what was found
	e.reporter.clear(installFailedID(engine))
	e.emitState(engine)
}
