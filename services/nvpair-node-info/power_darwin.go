// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

func isHostOnBattery() bool {
	libs, err := getDarwinLibs()
	if err != nil {
		return false
	}
	blob := libs.iopsCopyPowerSourcesInfo()
	if blob == 0 {
		return false
	}
	defer libs.cfRelease(blob)

	// IOPSGetProvidingPowerSourceType returns a borrowed CFStringRef (Get Rule).
	srcRef := libs.iopsGetProvidingPowerSourceType(blob)
	src, ok := libs.readCFString(srcRef)
	return ok && src == "Battery Power"
}
