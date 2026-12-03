// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package proxyguard defines admission rules shared by the engine proxies.
package proxyguard

import (
	"errors"
	"io"
)

const MaxBufferedBodyBytes = 32 << 20

var ErrBodyTooLarge = errors.New("request body exceeds 32 MiB limit")

// ReadBody closes body and returns a complete replayable buffer or no bytes.
// The caller supplies the finite replay budget; the extra byte detects overflow
// even when the client did not declare a length.
func ReadBody(body io.ReadCloser, limit int64) ([]byte, error) {
	if body == nil {
		return nil, nil
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if int64(len(data)) > limit {
		return nil, ErrBodyTooLarge
	}
	if err != nil {
		return nil, err
	}
	return data, nil
}
