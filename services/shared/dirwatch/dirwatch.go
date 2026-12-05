// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package dirwatch provides coalesced notifications of directory changes.
package dirwatch

import (
	"context"
	"path/filepath"
	"sync"
)

// Watch synchronously attaches to directories (or their nearest existing
// ancestors). A signal means to re-read current state, not one event per file.
// The channel closes on cancellation or watcher failure. Unsupported platforms
// and setup failures return (nil, false); callers should retain a backstop.
func Watch(ctx context.Context, dirs ...string) (<-chan struct{}, bool) {
	var paths []string
	seen := make(map[string]bool)
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		path, err := filepath.Abs(dir)
		if err == nil && !seen[path] {
			seen[path] = true
			paths = append(paths, path)
		}
	}
	if len(paths) == 0 {
		return nil, false
	}
	return watch(ctx, paths)
}

// If the target appears between a failed attach and installing its ancestor's
// watch, the create event was missed. Retry the missing suffix *after* attaching.
func nearest(target string, attach func(string) bool) string {
	var missing []string
	for path := target; ; path = filepath.Dir(path) {
		if attach(path) {
			for i := len(missing) - 1; i >= 0; i-- {
				if !attach(missing[i]) {
					break
				}
				path = missing[i]
			}
			return path
		}
		if path == filepath.Dir(path) {
			return ""
		}
		missing = append(missing, path)
	}
}

func signal(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Closing only the pipe writer wakes the blocked owner without racing a close
// against its poll/kevent. Also release the writer if the watcher fails first.
func wakeOnCancel(ctx context.Context, closeWriter func()) func() {
	closeOnce := sync.OnceFunc(closeWriter)
	stop := context.AfterFunc(ctx, closeOnce)
	return func() { stop(); closeOnce() }
}
