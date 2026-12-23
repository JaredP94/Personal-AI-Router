// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

const otherDiskEnv = "PAIR_ENGINECOORD_TEST_OTHER_DISK"

// A child in its own user and mount namespace puts a tmpfs on the engine folder,
// which it owns there, so only the device differs.
func TestEngineFolderOnAnotherDisk(t *testing.T) {
	root := testParent(t)
	if !supportedVolume(t, root) {
		return
	}
	requireMountNamespace(t, testParent(t))
	must(t, os.Mkdir(filepath.Join(root, "ollama"), 0o700))
	cmd := helper(t, "otherdisk", root)
	cmd.Args[1] = "-test.run=^TestOtherDiskProcess$"
	cmd.Env = append(cmd.Env, otherDiskEnv+"=1")
	cmd.SysProcAttr = mountNamespace()
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "other disk refused\n") {
		t.Errorf("another disk was not refused: %v %s", err, out)
	}
	mustBeAbsent(t, recordPath(root, Ollama))
}

func TestOtherDiskProcess(t *testing.T) {
	if os.Getenv(otherDiskEnv) == "" {
		return
	}
	root := os.Getenv(parentEnv)
	held := openEngine(t, root, Ollama)
	op := begin(t, held)
	must(t, unix.Mount("tmpfs", filepath.Join(root, "ollama"), "tmpfs", 0, "mode=0700"))
	if err := op.Effects(); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("effects: %v", err)
	}
	must(t, held.Close())
	held = openEngine(t, root, Ollama)
	if op, err := held.Begin(Install); op != nil || !errors.Is(err, ErrUnsafe) {
		t.Fatalf("begin: %v", err)
	}
	fmt.Println("other disk refused")
}
