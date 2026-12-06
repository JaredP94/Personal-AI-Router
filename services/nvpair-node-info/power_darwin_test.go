// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

import "testing"

func TestIsHostOnBatteryLive(t *testing.T) {
	// Exercise the live IOKit purego power-source call to confirm it completes
	// safely and without memory/CFRelease issues under -race.
	_ = isHostOnBattery()
}
