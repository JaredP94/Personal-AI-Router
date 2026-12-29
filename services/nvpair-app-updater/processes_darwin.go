// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	procInfoCallPIDInfo = 2                // PROC_INFO_CALL_PIDINFO (XNU proc_info syscall selector)
	procPIDPathInfo     = 11               // PROC_PIDPATHINFO
	procPIDPathMax      = 4 * unix.PathMax // PROC_PIDPATHINFO_MAXSIZE
)

func appProcesses(bundle string) ([]appProcess, error) {
	var procs []unix.KinfoProc
	for {
		var err error
		procs, err = unix.SysctlKinfoProcSlice("kern.proc.all")
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, errors.New("could not list app processes")
		}
		break
	}
	prefix := strings.TrimSuffix(filepath.Clean(bundle), string(filepath.Separator)) + string(filepath.Separator)
	var found []appProcess
	for _, p := range procs {
		pid := int(p.Proc.P_pid)
		if pid == 0 {
			continue
		}
		path, err := processPath(pid)
		if errors.Is(err, unix.ESRCH) || errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return nil, errors.New("could not read app process path")
		}
		if strings.HasPrefix(path, prefix) {
			found = append(found, appProcess{PID: pid, UID: p.Eproc.Ucred.Uid, Path: path})
		}
	}
	return found, nil
}

func processPath(pid int) (string, error) {
	var buf [procPIDPathMax]byte
	for {
		_, _, errno := syscall.Syscall6(unix.SYS_PROC_INFO, procInfoCallPIDInfo, uintptr(pid), procPIDPathInfo, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if errno == unix.EINTR {
			continue
		}
		if errno != 0 {
			return "", errno
		}
		if end := bytes.IndexByte(buf[:], 0); end > 0 {
			return string(buf[:end]), nil
		}
		return "", errors.New("invalid executable path")
	}
}
