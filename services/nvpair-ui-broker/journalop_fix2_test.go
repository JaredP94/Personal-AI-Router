// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

func newRejectingFakeProxy(t *testing.T, name string, port int) *fakeProxy {
	t.Helper()
	bToPR, bToPW := io.Pipe()
	pToBR, pToBW := io.Pipe()
	brokerCodec := NewCodec(pipeRW{pToBR, bToPW})
	proxyCodec := NewCodec(pipeRW{bToPR, pToBW})
	fp := &fakeProxy{
		proc: &proxyProcess{
			name:  name,
			peer:  NewPeer(brokerCodec),
			ready: true,
			port:  port,
		},
		done:    make(chan struct{}),
		writers: []*io.PipeWriter{bToPW, pToBW},
		readers: []*io.PipeReader{bToPR, pToBR},
	}
	fp.lastPort.Store(int32(port))

	go fp.proc.peer.Serve(nil, nil)
	go func() {
		defer close(fp.done)
		for {
			msg, err := proxyCodec.Read()
			if err != nil {
				return
			}
			if !msg.IsRequest() {
				continue
			}
			if msg.Method == "proxy/set-port" || strings.Contains(msg.Method, "port") {
				fp.portWrites.Add(1)
				_ = proxyCodec.RespondError(msg.ID, -32000, "port write rejected")
				continue
			}
			_ = proxyCodec.Respond(msg.ID, map[string]any{})
		}
	}()
	t.Cleanup(fp.Close)
	return fp
}

func makeUnreadableJournal(t *testing.T, parent string) {
	t.Helper()
	path := filepath.Join(parent, "engine-settings-operations.json")
	if err := os.WriteFile(path, []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("failed to write unreadable journal: %v", err)
	}
}

func TestJournalOpL2ConvergenceFreshPortAndUnreadable(t *testing.T) {
	t.Run("fresh-port-written-not-cached", func(t *testing.T) {
		rec := seeded()
		rec.Explicit = true
		rec.Snapshot.Settings = settings.Config{ServerPort: 20101, ProxyPort: 20102, LaunchText: "base"}
		rec.Previous = rec.Snapshot.Settings
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 20109)
		fm.broker.engineConfigMu.Lock()
		fm.broker.storeCachedSettingsLocked("ollama", rec)
		fm.broker.engineConfigMu.Unlock()

		// Another broker changes ProxyPort in the journal while this cache still has 20102.
		other := cloneSettingsRecord(rec)
		other.Snapshot.Revision = 2
		other.Snapshot.AppliedRevision = 2
		other.Snapshot.Settings.ProxyPort = 20103
		other.Previous = other.Snapshot.Settings
		writeRecordForTest(t, parent, other)

		if err := fm.broker.finishPortOperationIfCleanOp(context.Background(), "ollama", portFenceTimeout); err != nil {
			t.Fatalf("convergence failed: %v", err)
		}
		if got := fm.proxy.lastPort.Load(); got != 20103 {
			t.Fatalf("expected fresh proxy port 20103 to be written, got %d", got)
		}
	})

	t.Run("unreadable-journal-blocks-and-errors", func(t *testing.T) {
		rec := seeded()
		rec.Explicit = true
		rec.Snapshot.Settings = settings.Config{ServerPort: 20111, ProxyPort: 20112, LaunchText: "base"}
		rec.Previous = rec.Snapshot.Settings
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 20119)
		fm.broker.engineConfigMu.Lock()
		fm.broker.storeCachedSettingsLocked("ollama", rec)
		fm.broker.engineConfigMu.Unlock()

		makeUnreadableJournal(t, parent)
		err := fm.broker.finishPortOperationIfCleanOp(context.Background(), "ollama", portFenceTimeout)
		if err == nil {
			t.Fatal("expected error when journal is unreadable")
		}
		if fm.proxy.portWrites.Load() != 0 {
			t.Fatalf("expected no proxy write on unreadable journal, got %d", fm.proxy.portWrites.Load())
		}
		fm.broker.engineConfigMu.Lock()
		blocked := fm.broker.settingsRecoveryBlocked["ollama"]
		fm.broker.engineConfigMu.Unlock()
		if !blocked {
			t.Fatal("expected engine to be blocked when journal is unreadable")
		}
	})
}

func TestJournalOpL3CacheKeepsObservedFacts(t *testing.T) {
	t.Run("three-refreshes-no-change-no-republish-facts-present", func(t *testing.T) {
		records := make([]*engineSettingsRecord, 0, len(managedSettingsEngines))
		for i, eng := range managedSettingsEngines {
			r := seeded()
			r.Snapshot.Engine = eng
			r.Snapshot.Settings = settings.Config{ServerPort: 20201 + i*2, ProxyPort: 20202 + i*2, LaunchText: "saved"}
			r.Previous = r.Snapshot.Settings
			records = append(records, r)
		}
		parent, supported := opStore(t, records...)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 20202)
		for i, eng := range managedSettingsEngines {
			if eng != "ollama" {
				attachProxyForEngine(t, fm.broker, eng, 20202+i*2)
			}
		}
		fm.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
			if method == "engine:get-launch" {
				var p struct {
					Engine string `json:"engine"`
				}
				_ = json.Unmarshal(params, &p)
				ls := fm.defaultLaunch(p.Engine, 20299, "observed", true)
				ls.Running = true
				return ls, nil
			}
			return nil, &RPCError{Code: -32000, Message: "unexpected: " + method}
		})

		var pubs atomic.Int32
		fm.mu.Lock()
		prev := fm.onNotify
		fm.onNotify = func(method string, params json.RawMessage) {
			if prev != nil {
				prev(method, params)
			}
			if method == "engine:settings-projection" {
				pubs.Add(1)
			}
		}
		fm.mu.Unlock()

		// Helper running one refresh pass identically to refreshEngineSettingsOp's loop body.
		oneRefresh := func() {
			t.Helper()
			fm.broker.engineConfigMu.Lock()
			readGens := make(map[string]uint64, len(managedSettingsEngines))
			for _, engine := range managedSettingsEngines {
				readGens[engine] = fm.broker.engineSettingsGenLocked(engine)
			}
			fm.broker.engineConfigMu.Unlock()
			fresh, err := readSettingsJournal(parent)
			if err != nil {
				t.Fatalf("readSettingsJournal failed: %v", err)
			}
			changed := false
			for _, engine := range managedSettingsEngines {
				if _, engineChanged, err := fm.broker.settingsSnapshotOp(context.Background(), parent, engine, fresh, readGens[engine]); err == nil && engineChanged {
					changed = true
				}
			}
			if changed {
				fm.broker.publishSettingsSnapshot(true)
			}
		}

		// Initial refresh populates the cache and publishes once.
		oneRefresh()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			fm.broker.engineConfigMu.Lock()
			has := fm.broker.engineSettings["ollama"] != nil
			publishing := fm.broker.settingsPublishing
			queued := fm.broker.settingsPublication != nil
			fm.broker.engineConfigMu.Unlock()
			if has && !publishing && !queued && pubs.Load() >= 1 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		pubsAfterFirst := pubs.Load()
		fm.broker.engineConfigMu.Lock()
		genAfterFirst := fm.broker.engineSettingsGenLocked("ollama")
		fm.broker.engineConfigMu.Unlock()

		for i := 0; i < 3; i++ {
			oneRefresh()
			// Wait for any queued publication to drain.
			d := time.Now().Add(1 * time.Second)
			for time.Now().Before(d) {
				fm.broker.engineConfigMu.Lock()
				busy := fm.broker.settingsPublishing || fm.broker.settingsPublication != nil
				fm.broker.engineConfigMu.Unlock()
				if !busy {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			fm.broker.engineConfigMu.Lock()
			cached := fm.broker.engineSettings["ollama"]
			var running, editable bool
			var effServer, effProxy int
			if cached != nil {
				running = cached.Snapshot.Running
				editable = cached.Snapshot.Editable
				effServer = cached.Snapshot.EffectiveServerPort
				effProxy = cached.Snapshot.EffectiveProxyPort
			}
			gen := fm.broker.engineSettingsGenLocked("ollama")
			fm.broker.engineConfigMu.Unlock()
			if !running || !editable || effServer != 20299 || effProxy != 20202 {
				t.Fatalf("refresh %d lost observed facts: running=%v editable=%v effServer=%d effProxy=%d", i+1, running, editable, effServer, effProxy)
			}
			if gen != genAfterFirst {
				t.Fatalf("refresh %d raised change counter without change: got %d want %d", i+1, gen, genAfterFirst)
			}
		}
		if got := pubs.Load(); got != pubsAfterFirst {
			t.Fatalf("three no-change refreshes published again: before=%d after=%d", pubsAfterFirst, got)
		}
	})

	t.Run("get-during-refresh-keeps-facts", func(t *testing.T) {
		rec := seeded()
		rec.Snapshot.Settings = settings.Config{ServerPort: 20221, ProxyPort: 20222, LaunchText: "saved"}
		rec.Previous = rec.Snapshot.Settings
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 20222)
		fm.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
			if method == "engine:get-launch" {
				var p struct {
					Engine string `json:"engine"`
				}
				_ = json.Unmarshal(params, &p)
				ls := fm.defaultLaunch(p.Engine, 20221, "observed", true)
				ls.Running = true
				return ls, nil
			}
			return nil, &RPCError{Code: -32000, Message: "unexpected: " + method}
		})

		// Capture refresh's readGen and fresh record before get runs.
		fm.broker.engineConfigMu.Lock()
		refreshReadGen := fm.broker.engineSettingsGenLocked("ollama")
		fm.broker.engineConfigMu.Unlock()
		fresh, err := readSettingsJournal(parent)
		if err != nil {
			t.Fatalf("readSettingsJournal failed: %v", err)
		}

		// get completes while refresh is in flight.
		snap, err := fm.broker.getEngineSettingsOp(context.Background(), settings.Request{Engine: "ollama"}, "")
		if err != nil {
			t.Fatalf("getEngineSettingsOp failed: %v", err)
		}
		if !snap.Running || !snap.Editable || snap.EffectiveServerPort != 20221 || snap.EffectiveProxyPort != 20222 {
			t.Fatalf("get lost observed facts: running=%v editable=%v effServer=%d effProxy=%d", snap.Running, snap.Editable, snap.EffectiveServerPort, snap.EffectiveProxyPort)
		}

		// Now refresh finishes with its earlier readGen and must not wipe observed facts.
		if _, _, err := fm.broker.settingsSnapshotOp(context.Background(), parent, "ollama", fresh, refreshReadGen); err != nil {
			t.Fatalf("refresh settingsSnapshotOp failed: %v", err)
		}
		fm.broker.engineConfigMu.Lock()
		cached := fm.broker.engineSettings["ollama"]
		var cRun, cEdit bool
		var cEffS, cEffP int
		if cached != nil {
			cRun, cEdit = cached.Snapshot.Running, cached.Snapshot.Editable
			cEffS, cEffP = cached.Snapshot.EffectiveServerPort, cached.Snapshot.EffectiveProxyPort
		}
		fm.broker.engineConfigMu.Unlock()
		if !cRun || !cEdit || cEffS != 20221 || cEffP != 20222 {
			t.Fatalf("cache lost observed facts after concurrent get+refresh: running=%v editable=%v effServer=%d effProxy=%d", cRun, cEdit, cEffS, cEffP)
		}
	})

	t.Run("prepare-start-and-known-request-keep-facts", func(t *testing.T) {
		rec := seeded()
		rec.Snapshot.Settings = settings.Config{ServerPort: 20231, ProxyPort: 20232, LaunchText: "saved"}
		rec.Previous = rec.Snapshot.Settings
		req := settings.Request{
			Engine:           "ollama",
			ExpectedRevision: 1,
			RequestID:        "req-known-facts",
			Settings:         rec.Snapshot.Settings,
		}
		sum := sha256.Sum256(settingsJSON(struct {
			Caller  string
			Request settings.Request
		}{"", req}))
		rec.Snapshot.RequestID = req.RequestID
		rec.Snapshot.Phase = "succeeded"
		rec.Receipts[req.RequestID] = settingsReceipt{
			Hash:     hex.EncodeToString(sum[:]),
			Revision: 1,
			Phase:    "succeeded",
		}
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 20232)
		projected := cloneSettingsRecord(rec)
		ls := fm.defaultLaunch("ollama", 20231, "saved", true)
		ls.Running = true
		projected.Snapshot = projectSettings(rec, ls, true, 20232)
		fm.broker.engineConfigMu.Lock()
		fm.broker.storeCachedSettingsLocked("ollama", projected)
		fm.broker.engineConfigMu.Unlock()

		if _, err := fm.broker.prepareEngineStartOp(context.Background(), "ollama", ""); err != nil {
			t.Fatalf("prepareEngineStartOp failed: %v", err)
		}
		checkFacts := func(label string) {
			t.Helper()
			fm.broker.engineConfigMu.Lock()
			cached := fm.broker.engineSettings["ollama"]
			var run, edit bool
			var effS, effP int
			if cached != nil {
				run, edit = cached.Snapshot.Running, cached.Snapshot.Editable
				effS, effP = cached.Snapshot.EffectiveServerPort, cached.Snapshot.EffectiveProxyPort
			}
			fm.broker.engineConfigMu.Unlock()
			if !run || !edit || effS != 20231 || effP != 20232 {
				t.Fatalf("%s wiped observed facts: running=%v editable=%v effServer=%d effProxy=%d", label, run, edit, effS, effP)
			}
		}
		checkFacts("prepareEngineStartOp")

		if _, err := fm.broker.applyEngineSettingsOp(context.Background(), req, ""); err != nil {
			t.Fatalf("known request apply failed: %v", err)
		}
		checkFacts("known-request apply")
	})
}

func TestJournalOpL4SameRevisionApplyingNeverReplacesSettled(t *testing.T) {
	for _, settledPhase := range []string{"succeeded", "failed"} {
		t.Run(settledPhase, func(t *testing.T) {
			settled := seeded()
			settled.Snapshot.Revision = 3
			settled.Snapshot.AppliedRevision = 3
			settled.Snapshot.RequestID = "req-l4"
			settled.Snapshot.Phase = settledPhase
			settled.Snapshot.Settings = settings.Config{ServerPort: 20301, ProxyPort: 20302, LaunchText: "new"}
			settled.Previous = settled.Snapshot.Settings
			parent, supported := opStore(t, settled)
			if !supported {
				return
			}
			fm := newFakeBrokerManager(t, parent, 20302)
			fm.broker.engineConfigMu.Lock()
			fm.broker.storeCachedSettingsLocked("ollama", settled)
			applying := cloneSettingsRecord(settled)
			applying.Snapshot.Phase = "applying"
			applying.Attempt = "stale-att"
			stored := fm.broker.storeCachedSettingsLocked("ollama", applying)
			gotPhase := fm.broker.engineSettings["ollama"].Snapshot.Phase
			fm.broker.engineConfigMu.Unlock()
			if stored || gotPhase != settledPhase {
				t.Fatalf("applying record replaced %s at same revision and request: stored=%v gotPhase=%q", settledPhase, stored, gotPhase)
			}
		})
	}
}

func TestJournalOpL5RecoveryConvergenceError(t *testing.T) {
	t.Run("startup-recovery-excluded-when-proxy-rejects", func(t *testing.T) {
		rec := seeded()
		rec.Explicit = true
		rec.Snapshot.Settings = settings.Config{ServerPort: 20401, ProxyPort: 20402, LaunchText: "base"}
		rec.Previous = rec.Snapshot.Settings
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 20409)
		rej := newRejectingFakeProxy(t, "ollama-proxy", 20409)
		fm.broker.workersMu.Lock()
		fm.broker.proxy = rej.proc
		fm.broker.workersMu.Unlock()

		excluded := fm.broker.recoverEngineSettingsOp()
		if !containsString(excluded, "ollama") {
			t.Fatalf("expected ollama in excluded after proxy rejection, got %v", excluded)
		}
		fm.broker.engineConfigMu.Lock()
		blocked := fm.broker.settingsRecoveryBlocked["ollama"]
		fm.broker.engineConfigMu.Unlock()
		if !blocked {
			t.Fatal("expected ollama to stay blocked after proxy rejection")
		}
	})

	t.Run("before-start-recovery-no-grant-when-proxy-rejects", func(t *testing.T) {
		rec := seeded()
		rec.Explicit = true
		rec.Snapshot.Settings = settings.Config{ServerPort: 20411, ProxyPort: 20412, LaunchText: "base"}
		rec.Previous = rec.Snapshot.Settings
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 20419)
		rej := newRejectingFakeProxy(t, "ollama-proxy", 20419)
		fm.broker.workersMu.Lock()
		fm.broker.proxy = rej.proc
		fm.broker.workersMu.Unlock()

		if fm.broker.tryRecoverEngineSettingsForStartOp("ollama") {
			t.Fatal("expected tryRecoverEngineSettingsForStartOp to return false when proxy rejects convergence")
		}
		if grant, err := fm.broker.prepareEngineStartOp(context.Background(), "ollama", ""); err == nil || grant != "" {
			t.Fatalf("expected no grant after convergence failure, got grant=%q err=%v", grant, err)
		}
	})
}

func TestJournalOpL6RecoveryAndBlocks(t *testing.T) {
	t.Run("proxy-retired-during-recovery-stays-blocked", func(t *testing.T) {
		rec := seeded()
		rec.Snapshot.Phase = "applying"
		rec.Snapshot.RequestID = "req-l6-retire"
		rec.Attempt = "old-att"
		rec.Snapshot.Settings = settings.Config{ServerPort: 20501, ProxyPort: 20502, LaunchText: "new"}
		rec.Previous = settings.Config{ServerPort: 20501, ProxyPort: 20502, LaunchText: "old"}
		rec.Receipts[rec.Snapshot.RequestID] = settingsReceipt{Hash: "h", Revision: 1, Phase: "applying"}
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 20502)
		standardApplyHandler(fm, fm.defaultLaunch("ollama", 20501, "old", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
			fm.proxy.proc.retirePortWrites()
			return fm.defaultLaunch("ollama", 20501, "new", true), "", nil
		})
		recovered := fm.broker.recoverEngineSettingsForEngineOp("ollama")
		if recovered {
			t.Fatal("expected recovery to return false when proxy was retired during recovery")
		}
		fm.broker.engineConfigMu.Lock()
		blocked := fm.broker.settingsRecoveryBlocked["ollama"]
		fm.broker.engineConfigMu.Unlock()
		if !blocked {
			t.Fatal("expected engine to stay blocked when proxy was retired during recovery")
		}
	})

	t.Run("retired-engine-never-unblocked-during-recoverEngineSettingsOp", func(t *testing.T) {
		parent, supported := opStore(t, seeded())
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 20512)
		fm.proxy.proc.retirePortWrites()
		fm.broker.engineConfigMu.Lock()
		fm.broker.finishSettingsRecoveryLocked("ollama", false)
		fm.broker.engineConfigMu.Unlock()

		// Hold settingsApplyMu so recoverEngineSettingsOp pauses right after
		// its initial lock section and before recoverEngineSettingsInOperationOp.
		fm.broker.settingsApplyMu.Lock()
		excludedCh := make(chan []string, 1)
		go func() {
			excludedCh <- fm.broker.recoverEngineSettingsOp()
		}()

		op := fm.broker.portOperation("ollama")
		deadline := time.Now().Add(5 * time.Second)
		for !op.active.Load() {
			if time.Now().After(deadline) {
				fm.broker.settingsApplyMu.Unlock()
				<-excludedCh
				t.Fatal("timeout waiting for recoverEngineSettingsOp to enter ollama recovery")
			}
			time.Sleep(1 * time.Millisecond)
		}

		fm.broker.engineConfigMu.Lock()
		blocked := fm.broker.settingsRecoveryBlocked["ollama"]
		fm.broker.engineConfigMu.Unlock()
		fm.broker.settingsApplyMu.Unlock()

		excluded := <-excludedCh
		if !blocked {
			t.Fatal("retired ollama was observed unblocked during recoverEngineSettingsOp")
		}
		if !containsString(excluded, "ollama") {
			t.Fatalf("expected retired ollama to remain excluded, got %v", excluded)
		}
	})

	t.Run("unreadable-journal-clears-start-grants", func(t *testing.T) {
		parent, supported := opStore(t, seeded())
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 20522)
		fm.broker.settingsRelayMu.Lock()
		fm.broker.settingsStartGrants = map[string]string{"ollama": "grant-1", "lmstudio": "grant-2"}
		fm.broker.settingsRelayMu.Unlock()

		makeUnreadableJournal(t, parent)
		excluded := fm.broker.recoverEngineSettingsOp()
		if len(excluded) != len(managedSettingsEngines) {
			t.Fatalf("expected all engines excluded on unreadable journal, got %d", len(excluded))
		}
		fm.broker.settingsRelayMu.Lock()
		gOllama := fm.broker.settingsStartGrants["ollama"]
		gLM := fm.broker.settingsStartGrants["lmstudio"]
		fm.broker.settingsRelayMu.Unlock()
		if gOllama != "" || gLM != "" {
			t.Fatalf("expected start grants cleared on unreadable journal, got ollama=%q lmstudio=%q", gOllama, gLM)
		}
	})
}

func TestJournalOpL7SettleConfirmed(t *testing.T) {
	t.Run("apply-uncertain-not-written-newer-succeeded-not-confirmed", func(t *testing.T) {
		rec := seeded()
		rec.Snapshot.Settings = settings.Config{ServerPort: 20601, ProxyPort: 20602, LaunchText: "old"}
		rec.Previous = rec.Snapshot.Settings
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 20602)
		setSettingsJournalHook(fm.broker, func(op, engine string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
			if op == "settle" {
				// Simulate another broker's newer request having already succeeded.
				newer := readJournal(t, parent)["ollama"]
				newer.Attempt = ""
				newer.Snapshot.RequestID = "req-newer"
				newer.Snapshot.Revision++
				newer.Snapshot.AppliedRevision = newer.Snapshot.Revision
				newer.Snapshot.Phase = "succeeded"
				newer.Snapshot.Error = ""
				newer.Receipts["req-newer"] = settingsReceipt{Hash: "h-newer", Revision: newer.Snapshot.Revision, Phase: "succeeded"}
				writeRecordForTest(t, parent, newer)
				return nil, enginecoord.ErrUncertain
			}
			return run()
		})
		defer setSettingsJournalHook(fm.broker, nil)
		standardApplyHandler(fm, fm.defaultLaunch("ollama", 20601, "old", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
			return fm.defaultLaunch("ollama", 20603, "new", true), "", nil
		})
		_, err := fm.broker.applyEngineSettingsOp(context.Background(), settings.Request{
			Engine:           "ollama",
			ExpectedRevision: 1,
			RequestID:        "req-ours",
			Settings:         settings.Config{ServerPort: 20603, ProxyPort: 20602, LaunchText: "new"},
		}, "")
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "not known") {
			t.Fatalf("expected unresolved when newer request succeeded and our settle was not written, got: %v", err)
		}
	})

	t.Run("recovery-applying-written-and-not-written", func(t *testing.T) {
		for _, written := range []bool{true, false} {
			name := "not-written-newer-succeeded"
			if written {
				name = "written"
			}
			t.Run(name, func(t *testing.T) {
				rec := seeded()
				rec.Snapshot.Phase = "applying"
				rec.Snapshot.RequestID = "req-rec-app"
				rec.Snapshot.Revision = 2
				rec.Attempt = "old-att"
				rec.Snapshot.Settings = settings.Config{ServerPort: 20611, ProxyPort: 20612, LaunchText: "new"}
				rec.Previous = settings.Config{ServerPort: 20611, ProxyPort: 20612, LaunchText: "old"}
				rec.Receipts["req-rec-app"] = settingsReceipt{Hash: "h", Revision: 2, Phase: "applying"}
				parent, supported := opStore(t, rec)
				if !supported {
					return
				}
				fm := newFakeBrokerManager(t, parent, 20612)
				setSettingsJournalHook(fm.broker, func(op, engine string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
					if op == "settle" {
						if written {
							_, _ = run()
						} else {
							newer := readJournal(t, parent)["ollama"]
							newer.Attempt = ""
							newer.Snapshot.RequestID = "req-newer"
							newer.Snapshot.Revision++
							newer.Snapshot.AppliedRevision = newer.Snapshot.Revision
							newer.Snapshot.Phase = "succeeded"
							newer.Snapshot.Error = ""
							newer.Receipts["req-newer"] = settingsReceipt{Hash: "h-new", Revision: newer.Snapshot.Revision, Phase: "succeeded"}
							writeRecordForTest(t, parent, newer)
						}
						return nil, enginecoord.ErrUncertain
					}
					return run()
				})
				defer setSettingsJournalHook(fm.broker, nil)
				standardApplyHandler(fm, fm.defaultLaunch("ollama", 20611, "old", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
					return fm.defaultLaunch("ollama", 20611, "new", true), "", nil
				})
				recovered := fm.broker.recoverEngineSettingsForEngineOp("ollama")
				if recovered != written {
					t.Fatalf("recovery applying uncertain (written=%v): got recovered=%v", written, recovered)
				}
			})
		}
	})

	t.Run("recovery-failed-written-and-not-written", func(t *testing.T) {
		for _, written := range []bool{true, false} {
			name := "not-written-newer-failed"
			if written {
				name = "written"
			}
			t.Run(name, func(t *testing.T) {
				rec := seeded()
				rec.Snapshot.Phase = "failed"
				rec.Snapshot.RequestID = "req-rec-fail"
				rec.Snapshot.Revision = 2
				rec.Snapshot.Error = "original failure"
				rec.Attempt = "old-att"
				rec.Snapshot.Settings = settings.Config{ServerPort: 20621, ProxyPort: 20622, LaunchText: "old"}
				rec.Previous = rec.Snapshot.Settings
				rec.Receipts["req-rec-fail"] = settingsReceipt{Hash: "h", Revision: 2, Phase: "failed"}
				parent, supported := opStore(t, rec)
				if !supported {
					return
				}
				fm := newFakeBrokerManager(t, parent, 20622)
				setSettingsJournalHook(fm.broker, func(op, engine string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
					if op == "settle" {
						if written {
							_, _ = run()
						} else {
							newer := readJournal(t, parent)["ollama"]
							newer.Attempt = ""
							newer.Snapshot.RequestID = "req-newer"
							newer.Snapshot.Revision++
							newer.Snapshot.Phase = "failed"
							newer.Snapshot.Error = settingsRestoredError
							writeRecordForTest(t, parent, newer)
						}
						return nil, enginecoord.ErrUncertain
					}
					return run()
				})
				defer setSettingsJournalHook(fm.broker, nil)
				standardApplyHandler(fm, fm.defaultLaunch("ollama", 20621, "old", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
					return fm.defaultLaunch("ollama", 20621, "old", true), "", nil
				})
				recovered := fm.broker.recoverEngineSettingsForEngineOp("ollama")
				if recovered != written {
					t.Fatalf("recovery failed uncertain (written=%v): got recovered=%v", written, recovered)
				}
			})
		}
	})
}

func TestJournalOpL8AdmitSealedWhileHookHolds(t *testing.T) {
	rec := seeded()
	rec.Snapshot.Settings = settings.Config{ServerPort: 20701, ProxyPort: 20702, LaunchText: "old"}
	rec.Previous = rec.Snapshot.Settings
	parent, supported := opStore(t, rec)
	if !supported {
		return
	}
	fm := newFakeBrokerManager(t, parent, 20702)
	inAdmit := make(chan struct{})
	releaseAdmit := make(chan struct{})
	setSettingsJournalHook(fm.broker, func(op, engine string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
		if op == "admit" {
			close(inAdmit)
			<-releaseAdmit
		}
		return run()
	})
	defer setSettingsJournalHook(fm.broker, nil)

	admitErrCh := make(chan string, 1)
	fm.broker.settingsRelayMu.Lock()
	fm.broker.activeSettings = map[string]activeSettingsOperation{
		"op-l8": {Engine: "ollama", Arbitrated: true, Attempt: "att-l8"},
	}
	fm.broker.settingsRelayMu.Unlock()

	applying := cloneSettingsRecord(rec)
	applying.Snapshot.Phase = "applying"
	applying.Snapshot.Revision = 2
	applying.Attempt = "att-l8"
	writeRecordForTest(t, parent, applying)

	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		id := settingsID()
		ch := make(chan relayReplyMsg, 1)
		fm.mu.Lock()
		fm.replyWait[id] = ch
		fm.mu.Unlock()
		if err := fm.codec.Notify("engine:settings-request", settings.Relay{
			ID:      id,
			Method:  "admit-attempt",
			Request: settings.Request{Engine: "ollama", RequestID: "op-l8"},
		}); err != nil {
			admitErrCh <- err.Error()
			return
		}
		select {
		case got := <-ch:
			admitErrCh <- got.errMsg
		case <-time.After(5 * time.Second):
			admitErrCh <- "timeout waiting for admit reply"
		}
	}()

	waitBarrier(t, inAdmit, "admit inside journal hook")
	fm.broker.settingsRelayMu.Lock()
	cur := fm.broker.activeSettings["op-l8"]
	cur.Sealed = true
	fm.broker.activeSettings["op-l8"] = cur
	fm.broker.settingsRelayMu.Unlock()
	close(releaseAdmit)

	select {
	case <-relayDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for relay goroutine")
	}
	errMsg := <-admitErrCh
	if errMsg == "" {
		t.Fatal("expected admit-attempt to return an error after operation was sealed during journal write")
	}
	fm.broker.settingsRelayMu.Lock()
	admitted := fm.broker.activeSettings["op-l8"].Admitted
	fm.broker.settingsRelayMu.Unlock()
	if !admitted {
		t.Fatal("expected Admitted to stay true when journal write succeeded before seal check")
	}
}

func TestJournalOpL9SanitizeFailureLimit(t *testing.T) {
	// 400 x 3-byte rune '€' = 1200 bytes; must cut to <= 1000 bytes on a rune boundary (999 bytes).
	long := strings.Repeat("€", 400)
	got := settingsSanitizeFailure(long)
	if len(got) > 1000 {
		t.Fatalf("expected sanitized failure <= 1000 bytes, got %d", len(got))
	}
	if !utf8.ValidString(got) {
		t.Fatal("sanitized failure is not valid UTF-8")
	}
	if len(got) != 999 {
		t.Fatalf("expected cut at rune boundary 999, got %d", len(got))
	}
}

func TestJournalOpApplyOverFailedWhileOtherBrokerRecoversBusy(t *testing.T) {
	failed := seeded()
	failed.Snapshot.Phase = "failed"
	failed.Snapshot.RequestID = "req-orig-fail"
	failed.Snapshot.Revision = 2
	failed.Snapshot.AppliedRevision = 1
	failed.Snapshot.Error = "prior error"
	failed.Attempt = "old-att"
	failed.Snapshot.Settings = settings.Config{ServerPort: 20801, ProxyPort: 20802, LaunchText: "old"}
	failed.Previous = failed.Snapshot.Settings
	failed.Receipts["req-orig-fail"] = settingsReceipt{Hash: "h-orig", Revision: 2, Phase: "failed"}
	parent, supported := opStore(t, failed)
	if !supported {
		return
	}

	fmA := newFakeBrokerManager(t, parent, 20802)
	fmB := newFakeBrokerManager(t, parent, 20802)

	bAdmitted := make(chan struct{})
	bRelease := make(chan struct{})
	bRecoverDone := make(chan bool, 1)

	standardApplyHandler(fmB, fmB.defaultLaunch("ollama", 20801, "old", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
		close(bAdmitted)
		<-bRelease
		return fmB.defaultLaunch("ollama", 20801, "old", true), "", nil
	})
	go func() {
		bRecoverDone <- fmB.broker.recoverEngineSettingsForEngineOp("ollama")
	}()
	waitBarrier(t, bAdmitted, "broker B recovery admitted")

	fmA.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
		switch method {
		case "engine:get-launch":
			return fmA.defaultLaunch("ollama", 20801, "old", true), nil
		case "engine:preview-launch":
			var p settings.Request
			_ = json.Unmarshal(params, &p)
			return settings.Preview{Settings: p.Settings, Revision: 2, Errors: map[string]string{}}, nil
		case "engine:configured-ports":
			return map[string]any{"engines": []any{}}, nil
		case "engine:configure-launch":
			return nil, &RPCError{Code: -32000, Message: "engine busy"}
		default:
			return nil, &RPCError{Code: -32000, Message: "unexpected: " + method}
		}
	})
	aReceipt, aErr := fmA.broker.applyEngineSettingsOp(context.Background(), settings.Request{
		Engine:           "ollama",
		ExpectedRevision: 2,
		RequestID:        "req-a-busy",
		Settings:         settings.Config{ServerPort: 20803, ProxyPort: 20802, LaunchText: "new"},
	}, "")
	if aErr == nil && aReceipt.Phase == "succeeded" {
		t.Fatal("broker A unexpectedly reported success while broker B held the engine")
	}
	if aErr == nil && aReceipt.Phase != "failed" {
		t.Fatalf("unexpected receipt phase for broker A: %q", aReceipt.Phase)
	}

	close(bRelease)
	var bRecovered bool
	select {
	case bRecovered = <-bRecoverDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for broker B recovery")
	}
	if bRecovered {
		t.Fatal("broker B unexpectedly reported recovery success after broker A accepted over it")
	}

	fmB2 := newFakeBrokerManager(t, parent, 20802)
	standardApplyHandler(fmB2, fmB2.defaultLaunch("ollama", 20801, "old", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
		return fmB2.defaultLaunch("ollama", 20801, "old", true), "", nil
	})
	if !fmB2.broker.recoverEngineSettingsForEngineOp("ollama") {
		t.Fatal("subsequent recovery failed to clean up")
	}
	after := readJournal(t, parent)["ollama"]
	if after == nil || after.Attempt != "" || after.Snapshot.Phase != "failed" {
		t.Fatalf("expected cleaned failed record after recovery, got phase=%q attemptSet=%v", after.Snapshot.Phase, after.Attempt != "")
	}
}
