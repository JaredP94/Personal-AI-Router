// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !linux && !darwin

package enginecoord

func tryLock(_ string, _ Resource) (*Lock, error) { return nil, ErrUnsupported }
func (*lockState) release() error                 { return nil }
func readBootID() (string, error)                 { return "", ErrUnsupported }
