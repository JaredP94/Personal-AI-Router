// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import "errors"

// UnsafeCause describes a namespace refusal without exposing a path.
type UnsafeCause uint8

const (
	UnsafeNone UnsafeCause = iota
	UnsafeSymlink
	UnsafeDanglingLink
	UnsafePermissions
	UnsafeOwner
	UnsafeUserDir
	UnsafeOther
)

type unsafeError struct {
	cause  UnsafeCause
	reason string
	err    error
}

func (e *unsafeError) Error() string        { return ErrUnsafe.Error() + ": " + e.reason }
func (e *unsafeError) Is(target error) bool { return target == ErrUnsafe }
func (e *unsafeError) Unwrap() error        { return e.err }

func unsafe(cause UnsafeCause, reason string) error {
	return &unsafeError{cause: cause, reason: reason}
}

// ClassifyUnsafe works through error wrappers, including joined errors.
func ClassifyUnsafe(err error) UnsafeCause {
	var detail *unsafeError
	if errors.As(err, &detail) {
		return detail.cause
	}
	if errors.Is(err, ErrUnsafe) {
		return UnsafeOther
	}
	return UnsafeNone
}
