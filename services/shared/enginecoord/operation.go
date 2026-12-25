// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

var errCallOrder = errors.New("engine operation call out of order")

// One record store per engine, apart from the engine lock, which stays held
// while the store is used.
const (
	ollamaRecord Resource = iota + 64
	llamaCPPRecord
	lmStudioRecord
	omlxRecord
)

type engineNamespace struct {
	name   string // the folder directly under parent, and the recorded name
	record Resource
}

func namespaceOf(engine Resource) (engineNamespace, error) {
	switch engine {
	case Ollama:
		return engineNamespace{"ollama", ollamaRecord}, nil
	case LlamaCPP:
		return engineNamespace{"llamacpp", llamaCPPRecord}, nil
	case LMStudio:
		return engineNamespace{"lmstudio", lmStudioRecord}, nil
	case OMLX:
		return engineNamespace{"omlx", omlxRecord}, nil
	default:
		return engineNamespace{}, fmt.Errorf("%w: not an engine", ErrUnsafe)
	}
}

// EngineLock holds one engine lock. Neither it nor its Operation is safe for
// concurrent use; in particular Close must not run during Effects or Finish.
type EngineLock struct {
	parent string
	engine Resource
	names  engineNamespace
	lock   *Lock
	seen   []byte           // the record bytes on disk as last seen; nil when absent
	record *operationRecord // seen, decoded
	op     *Operation       // open: begun and not finished
	closed bool
	failed bool // a save failed, so the disk may differ from record

	readBoot func() (string, error)                                     // a test seam
	update   func(string, Resource, func([]byte) ([]byte, error)) error // a test seam
	read     func(string, Resource) ([]byte, error)                     // a test seam, used by Repair
}

// OpenEngine takes the lock of engine without waiting and reads its record,
// which can wait for the record store (2 s now) and create or sync control
// files. It succeeds when the record is unfinished. On error no lock stays held,
// and any error blocks the engine, whether or not it matches ErrUncertain.
func OpenEngine(parent string, engine Resource) (*EngineLock, error) {
	names, err := namespaceOf(engine)
	if err != nil {
		return nil, err
	}
	lock, err := TryLock(parent, engine)
	if err != nil {
		return nil, err
	}
	seen, err := Read(parent, names.record)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	record, err := decodeRecord(seen, names.name)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	return &EngineLock{parent: parent, engine: engine, names: names, lock: lock, seen: seen, record: record,
		readBoot: readBootID, update: Update}, nil
}

// RepairWaiting reports whether the record of engine is a repair waiting for a
// restart, without taking the engine lock. The answer can be stale at once, so
// CompleteRepair decides again under the lock.
func RepairWaiting(parent string, engine Resource) (bool, error) {
	names, err := namespaceOf(engine)
	if err != nil {
		return false, err
	}
	data, err := Read(parent, names.record)
	if err != nil {
		return false, err
	}
	record, err := decodeRecord(data, names.name)
	return record != nil && record.Phase == repairPhase, err
}

// Resource is the engine whose lock this is.
func (l *EngineLock) Resource() Resource { return l.engine }

// Unfinished returns ErrUnfinished while the record blocks the engine. Start,
// restore, set-port and launch changes must obey it. A restart alone never
// clears it: after one, Begin retries Ollama and LlamaCPP, and Repair or
// CompleteRepair finishes a repair.
func (l *EngineLock) Unfinished() error {
	if l.closed {
		return errCallOrder
	}
	if l.failed {
		return fmt.Errorf("%w: a save failed", ErrUnfinished)
	}
	if l.record != nil && l.record.Phase == repairPhase {
		return fmt.Errorf("%w: restart the computer to finish the repair", ErrUnfinished)
	}
	if l.record != nil && l.record.Phase == effectsPhase {
		return ErrUnfinished
	}
	return nil
}

// Close releases the engine lock. An unfinished operation keeps its record.
func (l *EngineLock) Close() error {
	l.closed = true
	return l.lock.Close()
}

// Operation is one explicit Install or Uninstall.
type Operation struct {
	held   *EngineLock
	kind   Kind
	retry  bool
	record operationRecord // set once effects are saved
	saved  bool
}

func (o *Operation) open() bool { return !o.held.closed && !o.held.failed && o.held.op == o }

// Begin allows an operation and saves nothing. Call it only for an explicit
// user Install or Uninstall.
func (l *EngineLock) Begin(kind Kind) (*Operation, error) {
	if l.closed {
		return nil, errCallOrder
	}
	if l.failed {
		return nil, l.Unfinished()
	}
	if l.op != nil {
		return nil, errCallOrder
	}
	if !kind.valid() {
		return nil, fmt.Errorf("%w: unknown kind", errCallOrder)
	}
	// Only Repair and CompleteRepair end a repair, in every boot.
	if l.record != nil && l.record.Phase == repairPhase {
		return nil, l.Unfinished()
	}
	current, err := bootID(l.readBoot)
	if err != nil {
		return nil, err
	}
	if err := l.checkEngineFolder(); err != nil {
		return nil, err
	}
	retry := l.Unfinished() != nil
	if retry {
		if err := retryAfterRestart(l.engine, l.record.Boot, current, nil); err != nil {
			return nil, err
		}
	}
	l.op = &Operation{held: l, kind: kind, retry: retry}
	return l.op, nil
}

// Retry reports that an earlier attempt left files, which must never be trusted.
// Remove them only after Effects has returned nil: under the old record, a
// manager killed during the removal can leave a child that the next Begin misses.
func (o *Operation) Retry() bool { return o.retry }

// Effects saves the record that blocks the engine. Call it after the download
// is verified and before the first change; no effect may begin unless it
// returns nil.
func (o *Operation) Effects() error {
	if !o.open() || o.saved {
		return errCallOrder
	}
	boot, err := bootID(o.held.readBoot)
	if err != nil {
		return err
	}
	if err := o.held.checkEngineFolder(); err != nil {
		return err
	}
	o.record = operationRecord{Version: recordVersion, Engine: o.held.names.name,
		Operation: newOperationID(), Kind: o.kind, Boot: boot, Phase: effectsPhase}
	if err := o.held.save(o.record); err != nil {
		return err
	}
	o.saved = true
	return nil
}

// Finish records that no writer remains and the result is on disk; first join
// the children, check the result and flush it. It does not say that the engine
// is installed, since a fully cleaned up failed install is finished too, so do
// not infer that from kind or phase. After any error the caller treats the engine
// as unfinished, although a later holder may still read finished.
func (o *Operation) Finish() error {
	if !o.open() || !o.saved {
		return errCallOrder
	}
	finished := o.record
	finished.Phase = finishedPhase
	if err := o.held.save(finished); err != nil {
		return err
	}
	o.held.op = nil
	return nil
}

func newOperationID() string {
	var id [operationIDSize]byte
	_, _ = rand.Read(id[:]) // never fails
	return hex.EncodeToString(id[:])
}

func (l *EngineLock) save(record operationRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	err = l.update(l.parent, l.names.record, func(current []byte) ([]byte, error) {
		// Absent and empty differ, and bytes.Equal would not tell them apart.
		if (current == nil) != (l.seen == nil) || !bytes.Equal(current, l.seen) {
			return nil, fmt.Errorf("%w: engine operation record changed", ErrUncertain)
		}
		return data, nil
	})
	if err != nil {
		l.failed = true
		return err
	}
	l.seen, l.record = data, &record
	return nil
}
