// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import (
	"fmt"
	"runtime"

	"golang.org/x/sys/unix"
)

// openSearch is the SDK's O_SEARCH (O_EXEC|O_DIRECTORY); x/sys v0.47.0 lacks it.
const openSearch = 0x40100000

const (
	// traverseFlags opens an ancestor directory without requiring read access.
	traverseFlags = openSearch | unix.O_NOFOLLOW | unix.O_CLOEXEC
	// pinFlags holds a file's identity; the pinned file is our own 0600 file.
	pinFlags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC | unix.O_NOCTTY
)

func readBootID() (string, error) {
	id, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil {
		return "", fmt.Errorf("read boot session identity: %w", err)
	}
	return id, nil
}

// syncDescriptor never falls back to fsync, which does not flush the drive cache.
func syncDescriptor(fd int) error {
	for {
		_, err := unix.FcntlInt(uintptr(fd), unix.F_FULLFSYNC, 0)
		if err != unix.EINTR {
			return err
		}
	}
}

func checkFilesystem(fd int) error {
	var st unix.Statfs_t
	if err := unix.Fstatfs(fd, &st); err != nil {
		return fmt.Errorf("stat lock filesystem: %w", err)
	}
	return checkMount(runtime.GOARCH, unix.ByteSliceToString(st.Fstypename[:]), st.Flags)
}

// Owners-off volumes report every file as ours, so ownership checks mean nothing.
func checkMount(arch, fsType string, flags uint32) error {
	if arch != "arm64" || fsType != "apfs" || flags&unix.MNT_LOCAL == 0 || flags&unix.MNT_IGNORE_OWNERSHIP != 0 {
		return ErrUnsupported
	}
	return nil
}
