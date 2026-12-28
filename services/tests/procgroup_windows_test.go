// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tests

import "os/exec"

// ownProcessGroup does nothing: the tests that need it skip on Windows.
func ownProcessGroup(*exec.Cmd) {}
