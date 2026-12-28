// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type darwinSystem struct{}

func appUpdateSystem() (system, error) {
	if runtime.GOARCH != "arm64" {
		return nil, errors.New("app updates require Apple Silicon")
	}
	return darwinSystem{}, nil
}

func (darwinSystem) RunningFrom(bundle string) ([]int, error) {
	output, err := exec.Command("/bin/ps", "-axwwo", "pid=,comm=").Output()
	if err != nil {
		return nil, err
	}
	prefix := filepath.Clean(bundle) + string(filepath.Separator)
	var pids []int
	for line := range strings.SplitSeq(string(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		split := strings.IndexAny(line, " \t")
		if split < 0 {
			return nil, errors.New("invalid app process list")
		}
		pid, err := strconv.Atoi(line[:split])
		if err != nil {
			return nil, errors.New("invalid app process id")
		}
		// Keep spaces in the executable path. Compare at a directory
		// boundary so siblings such as PAIR.app.old are not included.
		if pid > 0 && strings.HasPrefix(strings.TrimLeft(line[split:], " \t"), prefix) {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

func (darwinSystem) Swap(a, b string) error {
	parent := filepath.Dir(a)
	if parent != filepath.Dir(b) {
		return errors.New("app exchange requires a shared parent directory")
	}
	if err := requireRealDir(a); err != nil {
		return err
	}
	if err := requireRealDir(b); err != nil {
		return err
	}
	if err := unix.RenamexNp(a, b, unix.RENAME_SWAP); err != nil {
		return err
	}
	if err := syncDirectory(parent); err != nil {
		return errSwapSync
	}
	return nil
}

func (darwinSystem) BundleVersion(bundle string) (string, error) {
	if err := requireRealDir(bundle); err != nil {
		return "", err
	}
	contents := filepath.Join(bundle, "Contents")
	if err := requireRealDir(contents); err != nil {
		return "", err
	}
	plist := filepath.Join(contents, "Info.plist")
	f, err := openPlainFile(plist)
	if err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	b, err := exec.Command("/usr/bin/plutil", "-extract", "CFBundleShortVersionString", "raw", plist).Output()
	return strings.TrimSpace(string(b)), err
}

func (darwinSystem) Open(bundle string) error {
	return exec.Command("/usr/bin/open", bundle).Run()
}

func (darwinSystem) Terminate(pid int) error { return unix.Kill(pid, unix.SIGTERM) }
func (darwinSystem) Kill(pid int) error      { return unix.Kill(pid, unix.SIGKILL) }
func (darwinSystem) Now() time.Time          { return time.Now() }
func (darwinSystem) Sleep(d time.Duration)   { time.Sleep(d) }
