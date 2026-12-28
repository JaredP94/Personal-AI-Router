// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin

package main

import "errors"

func appUpdateSystem() (system, error) {
	return nil, errors.New("app updates are supported on macOS only")
}
