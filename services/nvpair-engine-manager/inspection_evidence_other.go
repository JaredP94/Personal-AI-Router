// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin && !linux && !windows

package main

import "os"

func inspectionFileIdentity(os.FileInfo) string                 { return "" }
func inspectionCheckUnique(*os.Root, string, os.FileInfo) error { return errInspectionUnsafe }
func inspectionOpenMarker(*os.Root) (*os.File, error)           { return nil, errInspectionUnsafe }
