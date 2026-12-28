// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import (
	"errors"
	"fmt"
	"runtime"
)

// RecordState is the last on-disk observation, not authorization to change an engine.
type RecordState uint8

const (
	RecordClear RecordState = iota
	RecordUnfinishedSameBoot
	RecordUnfinishedPriorBoot
	RecordRepairSameBoot
	RecordRepairPriorBoot
	RecordUncertain
	RecordUnsafe
	RecordUnsupported
)

type RecordStatus struct {
	State       RecordState
	Kind        Kind // set for effects records
	UnsafeCause UnsafeCause
}

type IntentState uint8

const (
	IntentClear IntentState = iota
	IntentDamaged
	IntentUnsafe
	IntentUnsupported
	IntentUnreadable
)

type IntentStatus struct {
	State       IntentState
	UnsafeCause UnsafeCause
}

func supportedPlatform(goos, goarch string) bool {
	return goos == "linux" || (goos == "darwin" && goarch == "arm64")
}

// InspectEngine observes an operation record without acquiring locks, syncing,
// or making files. The result can be stale immediately.
func InspectEngine(parent string, engine Resource) RecordStatus {
	status, _ := inspectEngine(parent, engine)
	return status
}

func inspectEngine(parent string, engine Resource) (RecordStatus, error) {
	if !supportedPlatform(runtime.GOOS, runtime.GOARCH) {
		return RecordStatus{State: RecordUnsupported}, ErrUnsupported
	}
	names, err := namespaceOf(engine)
	if err != nil {
		return RecordStatus{State: RecordUnsafe, UnsafeCause: ClassifyUnsafe(err)}, err
	}
	data, err := peekStore(parent, names.record)
	switch {
	case errors.Is(err, ErrUnsupported):
		return RecordStatus{State: RecordUnsupported}, err
	case errors.Is(err, ErrUnsafe):
		return RecordStatus{State: RecordUnsafe, UnsafeCause: ClassifyUnsafe(err)}, err
	case err != nil:
		return RecordStatus{State: RecordUncertain}, fmt.Errorf("%w: inspect engine record: %w", ErrUncertain, err)
	}
	record, err := decodeRecord(data, names.name)
	if err != nil {
		return RecordStatus{State: RecordUncertain}, err
	}
	if record == nil || record.Phase == finishedPhase {
		return RecordStatus{State: RecordClear}, nil
	}
	status := RecordStatus{}
	if record.Phase == effectsPhase {
		status.Kind = record.Kind
	}
	boot, err := BootID()
	if err != nil {
		status.State = RecordUncertain
		return status, fmt.Errorf("%w: inspect engine record: %w", ErrUncertain, err)
	}
	switch {
	case record.Phase == repairPhase && record.Boot == boot:
		status.State = RecordRepairSameBoot
	case record.Phase == repairPhase:
		status.State = RecordRepairPriorBoot
	case record.Boot == boot:
		status.State = RecordUnfinishedSameBoot
	default:
		status.State = RecordUnfinishedPriorBoot
	}
	return status, nil
}

// InspectDesiredState checks whether the on/off choices are readable without
// touching the store. rejects recognizes invalid data, not read failures.
func InspectDesiredState(parent string, rejects func([]byte) bool) IntentStatus {
	if !supportedPlatform(runtime.GOOS, runtime.GOARCH) {
		return IntentStatus{State: IntentUnsupported}
	}
	data, err := peekStore(parent, DesiredState)
	return intentStatus(data, err, rejects)
}

func intentStatus(data []byte, err error, rejects func([]byte) bool) IntentStatus {
	switch {
	case errors.Is(err, ErrUnsupported):
		return IntentStatus{State: IntentUnsupported}
	case errors.Is(err, ErrUnsafe):
		return IntentStatus{State: IntentUnsafe, UnsafeCause: ClassifyUnsafe(err)}
	case IsStoreMissing(err):
		return IntentStatus{State: IntentDamaged}
	case err != nil:
		return IntentStatus{State: IntentUnreadable}
	case data != nil && rejects != nil && rejects(data):
		return IntentStatus{State: IntentDamaged}
	default:
		return IntentStatus{State: IntentClear}
	}
}
