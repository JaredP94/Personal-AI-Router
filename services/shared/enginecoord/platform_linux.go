// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

const (
	// traverseFlags opens an ancestor directory without requiring read access.
	traverseFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	// pinFlags holds a file's identity without access to its contents.
	pinFlags = unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC
)

func readBootID() (string, error) {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("read boot identity: %w", err)
	}
	return string(data), nil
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
