// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import (
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

const (
	// traverseFlags opens an ancestor directory without requiring read access.
	traverseFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	// pinFlags holds a file's identity without access to its contents.
	pinFlags = unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC
)

// readBootID reads only the kernel's own value: a mount over the file or over a
// directory above it is an error. A file system type check alone would accept a
// bind of another procfs file, such as the one that is new on every read.
func readBootID() (string, error) {
	proc, err := openProcRoot("/proc")
	if err != nil {
		return "", fmt.Errorf("read boot identity: %w", err)
	}
	defer unix.Close(proc)
	fd, err := unix.Openat2(proc, "sys/kernel/random/boot_id", &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_XDEV | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return "", fmt.Errorf("open boot identity: %w", err)
	}
	file := os.NewFile(uintptr(fd), "boot_id")
	defer file.Close()
	// One byte more than a UUID line, so a longer value does not parse.
	data, err := io.ReadAll(io.LimitReader(file, 38))
	if err != nil {
		return "", fmt.Errorf("read boot identity: %w", err)
	}
	return string(data), nil
}

// openProcRoot opens path only if it is the root of a proc file system.
func openProcRoot(path string) (int, error) {
	fd, err := unix.Open(path, traverseFlags, 0)
	if err != nil {
		return -1, fmt.Errorf("open proc: %w", err)
	}
	var fsys unix.Statfs_t
	var st unix.Stat_t
	err = unix.Fstatfs(fd, &fsys)
	if err == nil {
		err = unix.Fstat(fd, &st)
	}
	if err == nil && (fsys.Type != unix.PROC_SUPER_MAGIC || st.Ino != 1) {
		err = errors.New("not the root of a proc file system")
	}
	if err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("check proc: %w", err)
	}
	return fd, nil
}

func syncDescriptor(fd int) error { return unix.Fsync(fd) }

func checkFilesystem(fd int) error {
	var st unix.Statfs_t
	if err := unix.Fstatfs(fd, &st); err != nil {
		return fmt.Errorf("stat lock filesystem: %w", err)
	}
	return checkFilesystemType(uint64(st.Type))
}

func checkFilesystemType(fs uint64) error {
	// Only the EXT-family magic is initially qualified, not all mount setups.
	if fs != 0xef53 {
		return ErrUnsupported
	}
	return nil
}
