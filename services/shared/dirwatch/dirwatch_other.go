// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin && !linux

package dirwatch

import "context"

func watch(context.Context, []string) (<-chan struct{}, bool) { return nil, false }
