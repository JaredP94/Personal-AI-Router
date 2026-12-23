// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func diskImage(t *testing.T, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "/usr/bin/hdiutil", args...).CombinedOutput(); err != nil {
		t.Fatalf("hdiutil %s: %v %s", args[0], err, out)
	}
}

// A small disk image attached on the engine folder needs no privileges.
func TestEngineFolderOnAnotherDisk(t *testing.T) {
	root := testParent(t)
	if !supportedVolume(t, root) {
		return
	}
	folder := filepath.Join(root, "ollama")
	must(t, os.Mkdir(folder, 0o700))
	held := openEngine(t, root, Ollama)
	op := begin(t, held)
	image := filepath.Join(testParent(t), "other.dmg")
	diskImage(t, "create", "-quiet", "-size", "4m", "-fs", "HFS+", "-volname", "other", image)
	diskImage(t, "attach", "-quiet", "-nobrowse", "-owners", "on", "-mountpoint", folder, image)
	t.Cleanup(func() { diskImage(t, "detach", "-quiet", "-force", folder) })
	var st, parent unix.Stat_t
	must(t, unix.Lstat(folder, &st))
	must(t, unix.Lstat(root, &parent))
	if st.Dev == parent.Dev || st.Uid != uint32(os.Geteuid()) {
		t.Fatal("fixture is not our own folder on another device")
	}
	if err := op.Effects(); !errors.Is(err, ErrUnsafe) {
		t.Errorf("effects: %v", err)
	}
	must(t, held.Close())
	held = openEngine(t, root, Ollama)
	if op, err := held.Begin(Install); op != nil || !errors.Is(err, ErrUnsafe) {
		t.Errorf("begin: %v", err)
	}
	mustBeAbsent(t, recordPath(root, Ollama))
}
