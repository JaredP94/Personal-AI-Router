// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin && !linux

package main

import (
	"errors"
	"os"
)

var errUnsupportedPlatform = errors.New("app update is unsupported on this platform")

func acquireLock(string) (func(), bool, error) { return nil, false, errUnsupportedPlatform }

func openPlainFile(string) (*os.File, error) { return nil, errUnsupportedPlatform }

func openPlainDir(string) (*os.File, error) { return nil, errUnsupportedPlatform }

func openChildDir(*os.File, string) (*os.File, error) { return nil, errUnsupportedPlatform }
