// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package enginecoord provides local filesystem coordination for cooperating PAIR writers.
package enginecoord

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
)

// Resource identifies one of the fixed local lock domains under a parent.
type Resource uint8

const (
	DesiredState Resource = iota + 1
	SettingsJournal
	Ollama
	LlamaCPP
	LMStudio
	OMLX
)

var (
	// ErrBusy means the resource is already locked.
	ErrBusy = errors.New("resource busy")
	// ErrUnsupported means the platform or filesystem is not supported.
	ErrUnsupported = errors.New("unsupported lock platform or filesystem")
	// ErrUnsafe means the request or lock namespace did not pass validation.
	ErrUnsafe = errors.New("unsafe lock namespace")
)

const controlName = ".pair-control"

func (r Resource) lockName() (string, error) {
	switch r {
	case DesiredState:
		return "desired-state.lock", nil
	case SettingsJournal:
		return "settings-journal.lock", nil
	case Ollama:
		return "ollama.lock", nil
	case LlamaCPP:
		return "llamacpp.lock", nil
	case LMStudio:
		return "lmstudio.lock", nil
	case OMLX:
		return "omlx.lock", nil
	case ollamaRecord:
		return "ollama-operation.lock", nil
	case llamaCPPRecord:
		return "llamacpp-operation.lock", nil
	case lmStudioRecord:
		return "lmstudio-operation.lock", nil
	case omlxRecord:
		return "omlx-operation.lock", nil
	default:
		return "", fmt.Errorf("%w: invalid resource", ErrUnsafe)
	}
}

// Lock holds an exclusive local lock until Close or process exit.
type Lock struct {
	state *lockState
}

type lockState struct {
	once                        sync.Once
	err                         error
	parentFD, controlFD, lockFD int
	locked                      bool
}

// TryLock attempts to acquire the resource at parent without waiting for
// another holder, so a busy engine can be reported to the user at once.
// Callers must provide an existing, absolute, clean, private physical
// directory with access to its control entries, not an installation path.
// Engine resources refer to the canonical direct children of that parent. The
// caller must establish the correct parent, slot and writer authority; this
// function does not inspect or resolve installation paths. Only Linux with an
// EXT-family filesystem, and Apple Silicon macOS with a local APFS volume
// that does not ignore ownership, are currently supported. Access control
// lists, including inherited ones, are not checked.
//
// All cooperating writers must keep the parent and the .pair-control namespace
// (including lock files) in place. Acquisition checks for substitutions but
// cannot prevent a concurrent actor with write access from changing the
// namespace during or after validation. Acquisition requires the process's
// umask to allow private directory and file creation (0700 and 0600); existing
// permissions are never modified. The lock is not evidence that another
// writer or surviving subprocess has stopped.
func TryLock(parent string, resource Resource) (*Lock, error) {
	if !supportedPlatform(runtime.GOOS, runtime.GOARCH) {
		return nil, ErrUnsupported
	}
	return tryLock(parent, resource)
}

// Close releases the lock once by unlocking it and closing its descriptors.
// Repeated calls return the original result. The persistent lock file is not
// removed.
func (l *Lock) Close() error {
	if l == nil || l.state == nil {
		return nil
	}
	s := l.state
	s.once.Do(func() { s.err = s.release() })
	return s.err
}
