// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !linux && !darwin

package enginecoord

func transactStore(_ string, _ Resource, _ func([]byte) ([]byte, error)) ([]byte, error) {
	return nil, ErrUnsupported
}

func repairUpdate(_ string, _ Resource, _ func([]byte) ([]byte, error)) error {
	return ErrUnsupported
}

func resetStore(_ string, _ Resource, _ []byte, _ func([]byte) bool, _ any) (bool, error) {
	return false, ErrUnsupported
}
