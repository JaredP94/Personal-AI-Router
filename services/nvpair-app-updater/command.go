// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os/exec"
	"time"
)

func commandOutput(deadline time.Time, path string, args ...string) ([]byte, error) {
	budget := time.Until(deadline)
	if budget <= 0 {
		return nil, context.DeadlineExceeded
	}
	// Reserve some of the budget to close inherited output pipes after
	// killing the command (a descendant may still hold a pipe open).
	wait := min(100*time.Millisecond, budget/5)
	ctx, cancel := context.WithDeadline(context.Background(), deadline.Add(-wait))
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.WaitDelay = wait
	b, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return b, err
}
