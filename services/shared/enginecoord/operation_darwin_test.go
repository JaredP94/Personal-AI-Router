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

func hdiutil(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/hdiutil", args...)
	cmd.WaitDelay = 5 * time.Second
	return cmd.CombinedOutput()
}

func diskImage(t *testing.T, args ...string) {
	t.Helper()
	if out, err := hdiutil(args...); err != nil {
		t.Fatalf("hdiutil %s: %v %s", args[0], err, out)
	}
}

// A small disk image attached on the engine folder needs no privileges.
func TestEngineFolderOnAnotherDisk(t *testing.T) {
	root, ok := engineRoot(t)
	if !ok {
		return
	}
	folder := filepath.Join(root, "ollama")
	must(t, os.Mkdir(folder, 0o700))
	held := openEngine(t, root, Ollama)
	op := begin(t, held)
	image := filepath.Join(testParent(t), "other.dmg")
	diskImage(t, "create", "-quiet", "-size", "4m", "-fs", "HFS+", "-volname", "other", image)
	// A failed or timed out attach can still leave the image mounted.
	attached := false
	t.Cleanup(func() {
		var st, parent unix.Stat_t
		if unix.Lstat(folder, &st) != nil || unix.Lstat(root, &parent) != nil || st.Dev == parent.Dev {
			return
		}
		if out, err := hdiutil("detach", "-quiet", "-force", folder); err != nil {
			if attached {
				t.Errorf("hdiutil detach: %v %s", err, out)
			} else {
				t.Logf("hdiutil detach: %v %s", err, out)
			}
		}
	})
	diskImage(t, "attach", "-quiet", "-nobrowse", "-owners", "on", "-mountpoint", folder, image)
	attached = true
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
