// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin || linux

package main

import (
	"os"
	"syscall"
)

func inspectionFileIdentity(info os.FileInfo) string {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return fileIdentityFromStat(stat)
	}
	return ""
}

func inspectionCheckUnique(_ *os.Root, _ string, info os.FileInfo) error {
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Nlink != 1 {
		return errInspectionUnsafe
	}
	return nil
}

func inspectionOpenMarker(dir *os.Root) (*os.File, error) {
	// A FIFO substituted between lstat and open must not hold a sampler open.
	return dir.OpenFile(installMarkerName, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}
