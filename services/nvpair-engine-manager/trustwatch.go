// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"path/filepath"
	"sync"

	"nvpair-shared/dirwatch"
)

// One OS watcher per process, with a coalesced signal for each consumer.
// A signal is never an authorization decision: each consumer rechecks its pin.
type trustChangeHub struct {
	mu   sync.Mutex
	subs map[chan struct{}]struct{}
}

func (h *trustChangeHub) Subscribe() (<-chan struct{}, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.subs == nil {
		h.subs = make(map[chan struct{}]struct{})
	}
	ch := make(chan struct{}, 1)
	h.subs[ch] = struct{}{}
	return ch, func() { h.mu.Lock(); defer h.mu.Unlock(); delete(h.subs, ch) }
}

func (h *trustChangeHub) Notify() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func startTrustChangeHub(ctx context.Context, clusterDir string) *trustChangeHub {
	if clusterDir == "" {
		return nil
	}
	events, ok := dirwatch.Watch(ctx, clusterDir, filepath.Join(clusterDir, "trusted"))
	if !ok {
		return nil
	}
	hub := &trustChangeHub{}
	go func() {
		for range events {
			hub.Notify()
		}
	}()
	return hub
}
