// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package enginecoord

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// checkEngineFolder accepts an absent engine folder, or a real directory of the
// current user on the device of parent. A boot value says nothing about writers
// on another disk. Its mode is neither checked nor changed. This sees one moment
// only. It does not see sibling folders such as llamacpp-models or
// .engine-stage-*, a bind mount of the same disk, mounts or links deeper inside,
// or the folders LM Studio and oMLX keep outside parent.
func (l *EngineLock) checkEngineFolder() error {
	held := l.lock.state.parentFD
	var folder, parent unix.Stat_t
	if err := unix.Fstatat(held, l.names.name, &folder, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return namespaceError("stat engine folder", err)
	}
	if err := unix.Fstat(held, &parent); err != nil {
		return fmt.Errorf("stat held parent: %w", err)
	}
	return checkEngineFolderStat(&folder, &parent)
}

func checkEngineFolderStat(folder, parent *unix.Stat_t) error {
	if folder.Mode&unix.S_IFMT == unix.S_IFLNK {
		return unsafe(UnsafeSymlink, "engine folder is a symbolic link")
	}
	if folder.Uid != uint32(os.Geteuid()) {
		return unsafe(UnsafeOwner, "engine folder belongs to another user")
	}
	if folder.Mode&unix.S_IFMT != unix.S_IFDIR || folder.Dev != parent.Dev {
		return unsafe(UnsafeOther, "engine folder is not a directory on the lock disk")
	}
	return nil
}
