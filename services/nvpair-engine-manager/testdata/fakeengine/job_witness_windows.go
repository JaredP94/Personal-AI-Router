// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func init() { writeJobWitness = recordJobWitness }

func recordJobWitness(path string, daemonPID int) error {
	// A null handle queries the caller's immediate job even when nested.
	// Inspect only this fixture's job, not the runner's jobs or other processes.
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if err := windows.QueryInformationJobObject(0, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)), nil); err != nil {
		return fmt.Errorf("query immediate job limits: %w", err)
	}
	// JOBOBJECT_BASIC_PROCESS_ID_LIST has a variable-length ULONG_PTR array.
	// This job should contain only the CLI; if more than fit, the query fails.
	var members struct {
		Assigned, Listed uint32
		PIDs             [4]uintptr
	}
	if err := windows.QueryInformationJobObject(0, windows.JobObjectBasicProcessIdList, uintptr(unsafe.Pointer(&members)), uint32(unsafe.Sizeof(members)), nil); err != nil {
		return fmt.Errorf("query immediate job members: %w", err)
	}
	if members.Assigned != members.Listed || members.Listed > uint32(len(members.PIDs)) {
		return fmt.Errorf("incomplete immediate job member list: assigned=%d listed=%d", members.Assigned, members.Listed)
	}
	report, err := json.Marshal(struct {
		CLI, Daemon int
		JobFlags    uint32
		JobMembers  []uintptr
	}{os.Getpid(), daemonPID, limits.BasicLimitInformation.LimitFlags, members.PIDs[:members.Listed]})
	if err != nil {
		return err
	}
	return os.WriteFile(path, report, 0600)
}
