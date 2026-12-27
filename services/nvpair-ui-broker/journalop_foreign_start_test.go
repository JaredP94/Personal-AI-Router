// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestJournalOpStartDuringForeignApply(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		active, ready          bool
		observeActiveWithoutMu bool
		wantAfterGrant         bool
	}{
		{"setup complete, proxy ready", false, true, false, false},
		{"setup active, proxy ready", true, true, false, true},
		{"setup complete, proxy not ready", false, false, false, true},
		{"setup active, proxy not ready", true, false, false, true},
		{"active observation is enough to skip recovery", true, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const engine = "ollama"
			parent, ok := opStore(t, underAttempt("applying"))
			if !ok {
				return
			}
			before := journalOpBytes(t, parent)
			fm := newFakeBrokerManager(t, parent, 11009)
			proxy := newRejectingFakeProxy(t, "proxy", 11009)
			proxy.proc.readyMu.Lock()
			proxy.proc.ready = tc.ready
			proxy.proc.readyMu.Unlock()
			b := fm.broker
			b.workersMu.Lock()
			b.proxy = proxy.proc
			b.workersMu.Unlock()
			fm.setHandler(func(_ context.Context, method string, _ json.RawMessage) (any, *RPCError) {
				if method != "engine:configure-launch" {
					t.Errorf("unexpected recovery RPC %s", method)
				}
				return nil, &RPCError{Code: -32000, Message: "peer owns the engine lock"}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var finish func()
			if tc.observeActiveWithoutMu {
				// Isolate the active check from TryLock. A real operation can
				// release its mutex between the active observation and a
				// recovery goroutine's TryLock; the early refusal must not
				// depend on the lock still being held then.
				op := b.portOperation(engine)
				op.active.Store(true)
				finish = func() { op.active.Store(false) }
			} else if tc.active {
				finish = b.beginPortOperation(engine)
			}
			grant, err := b.prepareEngineStart(ctx, engine, "")
			if finish != nil {
				// Setup exits while the peer still owns the attempt. The
				// setup exit must not converge a proxy to unsettled settings.
				finish()
			}
			if grant != "" || err == nil || err.Error() != settingsRecoveryError {
				t.Fatalf("start during apply: granted=%v error=%v", grant != "", err)
			}
			b.engineConfigMu.Lock()
			blocked := b.settingsRecoveryBlocked[engine]
			b.engineConfigMu.Unlock()
			if blocked == tc.active {
				t.Errorf("configure recovery block=%v with setup active=%v", blocked, tc.active)
			}
			requireUnchanged(t, parent, before)
			if _, err := settleAttempt(parent, engine, "a0", ""); err != nil {
				t.Fatalf("peer settle: %v", err)
			}
			settled := journalOpBytes(t, parent)
			grant, err = b.prepareEngineStart(ctx, engine, "")
			if got := grant != "" && err == nil; got != tc.wantAfterGrant {
				t.Errorf("start after settle: granted=%v, want %v, error=%v", got, tc.wantAfterGrant, err)
			}
			if !tc.wantAfterGrant && (err == nil || err.Error() != settingsRecoveryError) {
				t.Errorf("start after settle did not clearly refuse: %v", err)
			}
			if got := proxy.portWrites.Load(); (got != 0) != (!tc.active && tc.ready) {
				t.Errorf("attempted convergence writes=%d, active=%v ready=%v", got, tc.active, tc.ready)
			}
			requireUnchanged(t, parent, settled)
		})
	}
}
