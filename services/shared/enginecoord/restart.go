// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import (
	"errors"
	"fmt"
)

// ErrUnfinished means an unfinished operation still blocks its engine.
var ErrUnfinished = errors.New("unfinished engine operation")

// retryAfterRestart returns nil only when an unfinished operation of engine,
// recorded during boot recorded, belongs to an earlier boot than current. Only
// Ollama and LlamaCPP qualify. Every other case, including a boot value that is
// missing, invalid or unreadable, is ErrUnfinished, and an unreadable current
// value keeps the error of BootID. LMStudio and OMLX are refused by the engine
// check first, so their error does not match ErrNoBootID.
//
// A different boot proves that no process of the recorded boot remains, but
// only if one running kernel at a time can write the lock folder and the engine
// folder, which is why the locks accept only EXT and local APFS. They check only
// their own folder. A disk attached to two running systems, a VM memory
// snapshot resumed against a newer disk, or a process restored from a
// checkpoint breaks it.
//
// Only Begin calls it, under the engine lock, for an explicit user Install or
// Uninstall. It is not permission for start, restore or automatic work.
func retryAfterRestart(engine Resource, recorded, current string, currentErr error) error {
	if engine != Ollama && engine != LlamaCPP {
		return fmt.Errorf("%w: engine cannot be retried after a restart", ErrUnfinished)
	}
	if currentErr != nil {
		return fmt.Errorf("%w: %w", ErrUnfinished, currentErr)
	}
	then, err := parseBootID(recorded)
	if err != nil {
		return fmt.Errorf("%w: recorded %w", ErrUnfinished, err)
	}
	now, err := parseBootID(current)
	if err != nil {
		return fmt.Errorf("%w: current %w", ErrUnfinished, err)
	}
	if then == now {
		return fmt.Errorf("%w: recorded during this boot", ErrUnfinished)
	}
	return nil
}
