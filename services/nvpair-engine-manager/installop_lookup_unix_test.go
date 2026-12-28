// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package main

// portLookupTool reports whether pidOnPort has a tool to ask.
func portLookupTool() bool {
	return systemTool("lsof", lsofLocations) != "" || systemTool("ss", ssLocations) != ""
}
