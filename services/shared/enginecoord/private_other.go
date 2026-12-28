// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !linux && !darwin

package enginecoord

func makePrivate(_ string, _ func(changed bool)) error { return ErrUnsupported }
