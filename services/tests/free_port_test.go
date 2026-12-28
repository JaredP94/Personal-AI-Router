// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tests

import "testing"

// Tests often pick two ports before starting either worker. Linux can offer
// the same free port twice, which would make the second worker fail to bind.
func TestPortPickerSkipsPortsAlreadyHandedOut(t *testing.T) {
	offers := []int{41001, 41001, 41002}
	picker := portPicker{probe: func() (int, error) {
		port := offers[0]
		offers = offers[1:]
		return port, nil
	}}
	first, second := picker.pick(t), picker.pick(t)
	if first != 41001 || second != 41002 {
		t.Fatalf("picked %d then %d, want 41001 then 41002", first, second)
	}
}
