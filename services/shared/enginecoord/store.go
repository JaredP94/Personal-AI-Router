// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import (
	"errors"
	"fmt"
	"runtime"
)

// ErrUncertain means durability could not be established, required data is
// missing, the outcome of a publication is unknown, or data was published but
// the lock could not be released. It also marks an engine operation record that
// is not exactly what this version writes, and so cannot be read. Do not act on a
// failed transaction; inspect or reconcile first.
var ErrUncertain = errors.New("store durability uncertain")

// errStoreMissing is an initialized store without data.
var errStoreMissing = fmt.Errorf("%w: initialized store is missing", ErrUncertain)

func (r Resource) storeName() (string, error) {
	switch r {
	case DesiredState:
		return "engine-state.json", nil
	case SettingsJournal:
		return "engine-settings-operations.json", nil
	case ollamaRecord:
		return "engine-operation-ollama.json", nil
	case llamaCPPRecord:
		return "engine-operation-llamacpp.json", nil
	case lmStudioRecord:
		return "engine-operation-lmstudio.json", nil
	case omlxRecord:
		return "engine-operation-omlx.json", nil
	default:
		return "", fmt.Errorf("%w: resource has no store", ErrUnsafe)
	}
}

// Read returns the current bytes under exclusive store coordination. While
// another holder has the store it retries for up to two seconds, then returns
// ErrBusy; other errors return at once. A nil result with no error means first
// absence, not an existing empty file. Read can create or sync control metadata
// but does not rewrite the data file. The parent and control namespace must
// remain in place as for TryLock.
func Read(parent string, resource Resource) ([]byte, error) {
	if !supportedPlatform(runtime.GOOS, runtime.GOARCH) {
		return nil, ErrUnsupported
	}
	return transactStore(parent, resource, nil)
}

// Update reloads the store and calls change once under exclusive coordination,
// waiting for another holder as Read does. change never runs without the lock.
// The transform must be short, pure, and synchronous: no I/O or nested locks.
// Nil current means first absence. Nil output leaves data unchanged; a nonnil
// empty slice publishes an empty file. The callback's error rejects the change.
func Update(parent string, resource Resource, change func(current []byte) ([]byte, error)) error {
	if !supportedPlatform(runtime.GOOS, runtime.GOARCH) {
		return ErrUnsupported
	}
	if change == nil {
		return fmt.Errorf("%w: missing store transform", ErrUnsafe)
	}
	_, err := transactStore(parent, resource, change)
	return err
}

// IsStoreMissing reports that err is exactly an initialized store without data.
// A sync or release fault, alone or joined to it, is not proof of that.
func IsStoreMissing(err error) bool { return err == errStoreMissing }

// ResetDamaged replaces the data of the desired state store with next when it is
// missing from an initialized store or rejects says so, and reports whether it
// did. Both are decided under the store lock. Any other resource is refused: the
// settings journal keeps work that must not be discarded, and engine records
// have Repair. rejects must be as short and pure as an Update transform. After an
// error, read the store again before acting.
func ResetDamaged(parent string, resource Resource, next []byte, rejects func([]byte) bool) (bool, error) {
	if !supportedPlatform(runtime.GOOS, runtime.GOARCH) {
		return false, ErrUnsupported
	}
	if resource != DesiredState || next == nil || rejects == nil {
		return false, fmt.Errorf("%w: only the desired state can be reset", ErrUnsafe)
	}
	return resetStore(parent, resource, next, rejects, nil)
}
