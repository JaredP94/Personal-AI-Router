// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// The current installer does not record an identity for Windows installs.
func inspectionFileIdentity(os.FileInfo) string { return "" }

func inspectionCheckUnique(root *os.Root, name string, before os.FileInfo) error {
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil {
		return err
	}
	if !inspectionSame(before, after) {
		return errInspectionUnstable
	}
	var data windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &data); err != nil {
		return err
	}
	if data.NumberOfLinks != 1 || data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errInspectionUnsafe
	}
	return nil
}

func inspectionOpenMarker(dir *os.Root) (*os.File, error) { return dir.Open(installMarkerName) }
