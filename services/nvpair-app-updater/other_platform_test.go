// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin && !linux

package main

import (
	"io"
	"os"
	"strings"
	"testing"
)

func TestOtherPlatformsRefuseUpdates(t *testing.T) {
	for _, command := range []string{"run", "resume"} {
		if err := runCommand([]string{command, "--data-dir", t.TempDir()}); err == nil {
			t.Fatalf("%s did not refuse", command)
		}
	}
}

func TestOtherPlatformsReportVersion(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	args, stdout := os.Args, os.Stdout
	defer func() { os.Args, os.Stdout = args, stdout }()
	os.Args, os.Stdout = []string{"nvpair-app-updater", "--version"}, write
	main()
	if err := write.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(read)
	if err != nil || strings.TrimSpace(string(out)) != Version {
		t.Fatalf("--version printed %q: %v", out, err)
	}
}
