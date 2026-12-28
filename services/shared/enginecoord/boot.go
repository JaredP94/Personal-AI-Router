// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import (
	"errors"
	"fmt"
	"strings"
)

// ErrNoBootID means the current boot identity cannot be read. It is not a
// refusal by rule.
var ErrNoBootID = errors.New("boot identity unavailable")

// BootID identifies the running kernel's current boot as a lowercase UUID.
// Equal values mean the same boot. A genuine different value means a different
// kernel, so the recorded boot's processes are gone, assuming only one running
// kernel at a time can write the lock folder and the engine folder. The locks
// accept only EXT and local APFS for that reason, but check only their own
// folder. A disk attached to two running systems, or a VM memory snapshot
// resumed against a newer disk, breaks the assumption, as does a process
// restored from a checkpoint.
//
// Linux accepts only the kernel's own value, which containers share. It needs
// openat2 (kernel 5.6) and returns an error when the value is covered, or when
// /proc/sys is a separate mount, as in some containers, even if genuine. There
// is no fallback: an unreadable or invalid value is an error, and unsupported
// platforms return ErrUnsupported. Every error also matches ErrNoBootID.
func BootID() (string, error) { return bootID(readBootID) }

func bootID(read func() (string, error)) (string, error) {
	raw, err := read()
	if err == nil {
		var id string
		if id, err = parseBootID(raw); err == nil {
			return id, nil
		}
	}
	return "", fmt.Errorf("%w: %w", ErrNoBootID, err)
}

// parseBootID accepts one hyphenated UUID, with an optional final newline.
func parseBootID(raw string) (string, error) {
	id := strings.ToLower(strings.TrimSuffix(raw, "\n"))
	valid := len(id) == 36
	zero := true
	for i := 0; valid && i < len(id); i++ {
		switch c := id[i]; i {
		case 8, 13, 18, 23:
			valid = c == '-'
		default:
			valid = c >= '0' && c <= '9' || c >= 'a' && c <= 'f'
			zero = zero && c == '0'
		}
	}
	if !valid || zero {
		return "", errors.New("invalid boot identity")
	}
	return id, nil
}
