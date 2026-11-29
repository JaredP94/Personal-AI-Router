// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Use the same real job configuration and command lifetime as engine-manager.
// The fake CLI launches a child in both modes; a daemon started independently
// by the test would survive either mode and would not prove silent breakaway.
func TestWindowsCommandChildOwnership(t *testing.T) {
	for _, tc := range []struct {
		name     string
		detached bool
	}{
		{"owned-child-exits-on-job-close", false},
		{"command-daemon-survives-job-close", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := fakeEngineForTest(t)
			marker := filepath.Join(t.TempDir(), "server")
			port, err := freePort()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, "launch-job-child", marker, "127.0.0.1:"+strconv.Itoa(port))
			owner, err := configureProcessJob(cmd, tc.detached)
			if err != nil {
				t.Fatal(err)
			}
			job := owner.ops.(*windowsProcessJob).job
			done := make(chan struct{})
			var commandErr error
			go func() {
				defer close(done)
				commandErr = runJobCommand(cmd, owner, 15*time.Second)
			}()
			t.Cleanup(func() {
				cancel()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("control CLI did not clean up")
				}
			})

			waitPortServing(t, port)
			pid, ok := listenerPID(windows.AF_INET, port)
			if !ok {
				t.Fatal("cannot resolve child listener PID")
			}
			handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_TERMINATE, false, uint32(pid))
			if err != nil {
				t.Fatal(err)
			}
			child := &windowsPinnedProcess{handle: handle}
			if !isOurEngineImage(child.imagePath(), bin) || !child.ownsPort(port, pid) {
				child.close()
				t.Fatal("listener is not this test's child")
			}
			t.Cleanup(func() {
				defer child.close()
				child.terminate(2 * time.Second)
				if status, err := windows.WaitForSingleObject(handle, 0); err != nil || status != windows.WAIT_OBJECT_0 {
					t.Errorf("fixture child did not exit during test cleanup: status=%d err=%v", status, err)
				}
			})

			// Query membership of this job specifically: the runner may itself
			// put the test and descendants in an outer job.
			var member int32
			query := windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")
			if ok, _, err := query.Call(uintptr(handle), uintptr(job), uintptr(unsafe.Pointer(&member))); ok == 0 {
				t.Fatalf("query child job membership: %v", err)
			}
			if (member != 0) == tc.detached {
				t.Fatalf("incorrect child job membership: member=%t detached-control=%t", member != 0, tc.detached)
			}
			// A natural CLI exit runs release (CloseHandle), not the timeout
			// or cancellation path, which would explicitly terminate the job.
			if err := os.WriteFile(marker+"-exit-cli", nil, 0600); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
				if commandErr != nil {
					t.Fatalf("control CLI did not exit naturally: %v", commandErr)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("control CLI did not exit")
			}
			if tc.detached {
				status, err := windows.WaitForSingleObject(handle, 100)
				if err != nil || status != uint32(windows.WAIT_TIMEOUT) || !portServing(port) || !child.ownsPort(port, pid) {
					t.Fatalf("command daemon did not survive CLI/job exit: status=%d err=%v", status, err)
				}
				t.Log("daemon outside the control job still serves on its original listener after CLI/job exit")
			} else {
				status, err := windows.WaitForSingleObject(handle, 5000)
				if err != nil || status != windows.WAIT_OBJECT_0 || !waitPortClosed(port, time.Second) {
					t.Fatalf("owned child did not exit on job close: status=%d err=%v", status, err)
				}
				t.Log("child in the owned job exited and its listener closed after the last job handle closed")
			}
		})
	}
}
