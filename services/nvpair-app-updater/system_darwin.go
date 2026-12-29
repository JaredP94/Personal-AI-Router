// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"os"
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
	processes, err := appProcesses(bundle)
	if err != nil {
		return nil, err
	}
	pids := make([]int, 0, len(processes))
	for _, process := range processes {
		pids = append(pids, process.PID)
	}
	return pids, nil
}

func isMissing(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR)
}

func (darwinSystem) OwnsDir(dir string) (bool, error) {
	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil {
		if isMissing(err) {
			return false, nil
		}
		return false, err
	}
	return st.Mode&unix.S_IFMT == unix.S_IFDIR && int(st.Uid) == os.Geteuid(), nil
}

// Identity is empty when there is no folder at dir.
func (darwinSystem) Identity(dir string) (AppIdentity, error) {
	var st unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil {
		if isMissing(err) {
			return AppIdentity{}, nil
		}
		return AppIdentity{}, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return AppIdentity{}, nil
	}
	return AppIdentity{Inode: strconv.FormatUint(st.Ino, 10), Created: strconv.FormatInt(st.Btim.Nano(), 10)}, nil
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

func (darwinSystem) BundleVersion(bundle string, deadline time.Time) (string, error) {
	if err := requireRealDir(bundle); err != nil {
		if isMissing(err) {
			return "", nil
		}
		return "", err
	}
	contents := filepath.Join(bundle, "Contents")
	if err := requireRealDir(contents); err != nil {
		if isMissing(err) {
			return "", nil
		}
		return "", err
	}
	plist := filepath.Join(contents, "Info.plist")
	f, err := openPlainFile(plist)
	if err != nil {
		if isMissing(err) {
			return "", nil
		}
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	b, err := commandOutput(deadline, "/usr/bin/plutil", "-extract", "CFBundleShortVersionString", "raw", plist)
	return strings.TrimSpace(string(b)), err
}

func (darwinSystem) Open(bundle string, deadline time.Time) error {
	_, err := commandOutput(deadline, "/usr/bin/open", bundle)
	return err
}

func (darwinSystem) Terminate(pid int) error { return unix.Kill(pid, unix.SIGTERM) }
func (darwinSystem) Kill(pid int) error      { return unix.Kill(pid, unix.SIGKILL) }
func (darwinSystem) Now() time.Time          { return time.Now() }
func (darwinSystem) Sleep(d time.Duration)   { time.Sleep(d) }
