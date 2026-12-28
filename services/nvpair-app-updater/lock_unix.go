// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin || linux

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

func acquireLock(dir string) (release func(), held bool, err error) {
	dir = filepath.Clean(dir)
	if err := requireRealDir(dir); err != nil {
		return nil, false, fmt.Errorf("open update lock directory: %w", err)
	}
	f, err := openRegular(filepath.Join(dir, "lock"), unix.O_RDWR|unix.O_CREAT)
	if err != nil {
		return nil, false, err
	}
	// Keep the inode at its name across releases. Unlinking a flock file
	// can split concurrent callers across two independently locked inodes.
	var stat unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &stat); err != nil {
		f.Close()
		return nil, false, err
	}
	if stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 || stat.Mode&0o7777 != 0o600 {
		f.Close()
		return nil, false, errors.New("update lock is not private")
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("lock updater: %w", err)
	}
	return sync.OnceFunc(func() { _ = f.Close() }), false, nil
}

// Open a directory for a mode change without following a link at its name.
func openPlainDir(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

// Open one child without following a link, irrespective of the full path length.
func openChildDir(parent *os.File, name string) (*os.File, error) {
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return nil, nil // Files and links are not traversed.
	}
	if err != nil {
		return nil, fmt.Errorf("open restore scratch child: %w", err)
	}
	return os.NewFile(uintptr(fd), name), nil
}

func openPlainFile(path string) (*os.File, error) {
	return openRegular(path, unix.O_RDONLY)
}

func openRegular(path string, flags int) (*os.File, error) {
	fd, err := unix.Open(path, flags|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY, 0o600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("not a regular file")
	}
	return f, nil
}
