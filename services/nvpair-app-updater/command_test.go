// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestCommandDeadline(t *testing.T) {
	if len(os.Args) > 1 && os.Args[len(os.Args)-1] == "sleeping-child" {
		time.Sleep(2 * time.Second)
		os.Exit(0)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = commandOutput(time.Now().Add(75*time.Millisecond), exe, "-test.run=^TestCommandDeadline$", "--", "sleeping-child")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unresponsive command did not report deadline: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("waiting for unresponsive command took %v", elapsed)
	}
}

func TestCommandBoundsInheritedOutput(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-test.run=^TestCommandBoundsInheritedOutput$", "--"}
	switch os.Args[len(os.Args)-1] {
	case "pipe-parent":
		child := exec.Command(exe, append(args, "pipe-child")...)
		child.Stdout = os.Stdout
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		os.Exit(0)
	case "pipe-child":
		// Hold the pipe open even after the command exited, but never outlive
		// the test guest indefinitely if the bounded wait is broken.
		time.Sleep(1500 * time.Millisecond)
		os.Exit(0)
	}
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	_, err = commandOutput(time.Now().Add(time.Second), exe, append(args, "pipe-parent")...)
	if !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("expected a bounded wait for the inherited pipe, got %v", err)
	}
}
