// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import "errors"

// The kind of a repair record made where no readable record gave one.
const repairKind Kind = "repair"

// RepairOutcome is what Repair found and did.
type RepairOutcome uint8

const (
	RepairNotNeeded RepairOutcome = iota + 1
	RepairDone
	RepairRestartNeeded
	RepairReinstall
)

// RepairResult is the answer of Repair.
type RepairResult struct {
	Outcome RepairOutcome
	// RestartFirst qualifies RepairReinstall: Install or Uninstall is refused
	// until the computer has restarted.
	RestartFirst bool
}

// Repair clears the block of an engine that Install and Uninstall cannot clear.
// Call it only for an explicit action the user confirmed. A repair that needs a
// restart leaves a record that CompleteRepair finishes in a later boot. It takes
// the engine lock without waiting. An error other than a damaged record changes
// nothing, unless saving the repair itself failed; the engine then stays blocked.
// beforeFinished runs before the save that ends the block, and only then; its
// error leaves the record as it is.
func Repair(parent string, engine Resource, beforeFinished func() error) (RepairResult, error) {
	return repairWith(parent, engine, beforeFinished, nil)
}

func repairWith(parent string, engine Resource, beforeFinished func() error, configure func(*EngineLock)) (result RepairResult, err error) {
	names, err := namespaceOf(engine)
	if err != nil {
		return RepairResult{}, err
	}
	lock, err := TryLock(parent, engine)
	if err != nil {
		return RepairResult{}, err
	}
	l := &EngineLock{parent: parent, engine: engine, names: names, lock: lock, readBoot: readBootID,
		read: Read, update: repairUpdate}
	defer func() {
		if err = errors.Join(err, l.Close()); err != nil {
			result = RepairResult{}
		}
	}()
	if configure != nil {
		configure(l)
	}
	return l.repair(beforeFinished)
}

func (l *EngineLock) repair(beforeFinished func() error) (RepairResult, error) {
	if err := l.checkEngineFolder(); err != nil {
		return RepairResult{}, err
	}
	current, err := bootID(l.readBoot)
	if err != nil {
		return RepairResult{}, err
	}
	data, err := l.read(l.parent, l.names.record)
	// Compared by identity: a sync or release fault, alone or joined to this
	// one, is not proof of a damaged store.
	damaged := err == errStoreMissing
	if err != nil && !damaged {
		return RepairResult{}, err
	}
	l.seen = data
	if !damaged {
		record, decodeErr := decodeRecord(data, l.names.name)
		l.record, damaged = record, decodeErr != nil
	}
	restart := RepairResult{Outcome: RepairRestartNeeded}
	if damaged {
		// Nothing in an unreadable record is trusted, its boot value included.
		return restart, l.save(operationRecord{Version: recordVersion, Engine: l.names.name,
			Operation: newOperationID(), Kind: repairKind, Boot: current, Phase: repairPhase})
	}
	if l.record == nil || l.record.Phase == finishedPhase {
		return RepairResult{Outcome: RepairNotNeeded}, nil
	}
	next := *l.record
	switch {
	case next.Phase == effectsPhase && (l.engine == Ollama || l.engine == LlamaCPP):
		return RepairResult{Outcome: RepairReinstall, RestartFirst: next.Boot == current}, nil
	case next.Boot != current:
		return RepairResult{Outcome: RepairDone}, l.finishRepair(next, beforeFinished)
	case next.Phase == repairPhase:
		return restart, nil
	default:
		next.Phase = repairPhase
		return restart, l.save(next)
	}
}

// CompleteRepair finishes a repair recorded in an earlier boot, without a user,
// and reports whether it did. It changes no other record. beforeFinished is as
// for Repair.
func (l *EngineLock) CompleteRepair(beforeFinished func() error) (bool, error) {
	if l.closed {
		return false, errCallOrder
	}
	if l.failed {
		return false, l.Unfinished()
	}
	if l.record == nil || l.record.Phase != repairPhase {
		return false, nil
	}
	current, err := bootID(l.readBoot)
	if err != nil {
		return false, err
	}
	if l.record.Boot == current {
		return false, nil
	}
	if err := l.checkEngineFolder(); err != nil {
		return false, err
	}
	if err := l.finishRepair(*l.record, beforeFinished); err != nil {
		return false, err
	}
	return true, nil
}

func (l *EngineLock) finishRepair(record operationRecord, beforeFinished func() error) error {
	if err := beforeFinished(); err != nil {
		return err
	}
	record.Phase = finishedPhase
	return l.save(record)
}
