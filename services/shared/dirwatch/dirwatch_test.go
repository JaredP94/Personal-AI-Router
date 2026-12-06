// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package dirwatch

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func event(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case _, ok := <-ch:
		if !ok {
			t.Fatal("watch closed unexpectedly")
		}
	case <-time.After(time.Second):
		t.Fatal("no directory change")
	}
}

func start(t *testing.T, path string, more ...string) <-chan struct{} {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("no native watcher")
	}
	ctx, cancel := context.WithCancel(context.Background())
	paths := append([]string{"", path, filepath.Join(path, ".")}, more...)
	ch, ok := Watch(ctx, paths...)
	if !ok {
		cancel()
		t.Fatal("watch unavailable")
	}
	t.Cleanup(func() {
		cancel()
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		for {
			select {
			case _, ok := <-ch:
				if !ok {
					return
				}
			case <-timer.C:
				t.Fatal("watch did not close on cancellation")
			}
		}
	})
	return ch
}

func TestWatchChanges(t *testing.T) {
	for _, op := range []string{"create", "rename", "remove"} {
		t.Run(op, func(t *testing.T) {
			dir := t.TempDir()
			dest := filepath.Join(dir, "member.json")
			staged := filepath.Join(t.TempDir(), "staged")
			if op != "create" {
				if err := os.WriteFile(dest, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(staged, nil, 0600); err != nil {
				t.Fatal(err)
			}
			ch := start(t, dir)
			var err error
			switch op {
			case "create":
				err = os.WriteFile(dest, nil, 0600)
			case "rename":
				err = os.Rename(staged, dest)
			case "remove":
				err = os.Remove(dest)
			}
			if err != nil {
				t.Fatal(err)
			}
			event(t, ch)
		})
	}
}

func TestWatchFollowsMissingDirectory(t *testing.T) {
	target := filepath.Join(t.TempDir(), "cluster", "trusted")
	ch := start(t, target)
	for _, dir := range []string{filepath.Dir(target), target} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		event(t, ch)
	}
	if err := os.Rename(target, target+".old"); err != nil {
		t.Fatal(err)
	}
	event(t, ch)
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	event(t, ch)
	if err := os.WriteFile(filepath.Join(target, "pin"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	event(t, ch)
}

func TestWatchFollowsReplacedTree(t *testing.T) {
	root := t.TempDir()
	cluster := filepath.Join(root, "cluster")
	replacement := filepath.Join(root, "replacement")
	for _, p := range []string{cluster, replacement} {
		if err := os.MkdirAll(filepath.Join(p, "trusted"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	ch := start(t, cluster, filepath.Join(cluster, "trusted"))
	if err := os.Rename(cluster, cluster+".old"); err != nil {
		t.Fatal(err)
	}
	event(t, ch)
	if err := os.Rename(replacement, cluster); err != nil {
		t.Fatal(err)
	}
	event(t, ch)
	// The descendant's old inode still exists and was not itself renamed. The
	// subscription must follow the path rather than that stale descriptor.
	if err := os.WriteFile(filepath.Join(cluster, "trusted", "pin"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	event(t, ch)
}

func TestWatchCancellation(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("idle", func(t *testing.T) { start(t, t.TempDir()) })
}

func TestWatchEmpty(t *testing.T) {
	if ch, ok := Watch(context.Background(), "", ""); ok || ch != nil {
		t.Fatal("empty paths should disable watcher")
	}
}
