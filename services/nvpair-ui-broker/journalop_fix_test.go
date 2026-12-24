// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	settings "nvpair-shared/enginesettings"
)

func attachProxyForEngine(t *testing.T, b *Broker, engine string, port int) *fakeProxy {
	t.Helper()
	fp := newFakeProxy(t, engine+"-proxy", port)
	b.workersMu.Lock()
	switch engine {
	case "ollama":
		b.proxy = fp.proc
	case "lmstudio":
		b.lmstudioProxy = fp.proc
	case "omlx":
		b.omlxProxy = fp.proc
	case "llamacpp":
		b.llamacppProxy = fp.proc
	}
	b.workersMu.Unlock()
	return fp
}

func captureProjections(fm *fakeBrokerManager) (<-chan []settings.Snapshot, func()) {
	ch := make(chan []settings.Snapshot, 16)
	fm.mu.Lock()
	prev := fm.onNotify
	fm.onNotify = func(method string, params json.RawMessage) {
		if prev != nil {
			prev(method, params)
		}
		if method != "engine:settings-projection" {
			return
		}
		var snaps []settings.Snapshot
		if json.Unmarshal(params, &snaps) == nil {
			select {
			case ch <- snaps:
			default:
			}
		}
	}
	fm.mu.Unlock()
	return ch, func() {
		fm.mu.Lock()
		fm.onNotify = prev
		fm.mu.Unlock()
	}
}

func waitProjectionForEngine(t *testing.T, ch <-chan []settings.Snapshot, engine string, match func(settings.Snapshot) bool, label string) settings.Snapshot {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case snaps := <-ch:
			for _, s := range snaps {
				if s.Engine == engine && match(s) {
					return s
				}
			}
		case <-deadline:
			t.Fatalf("timeout waiting for projection %s", label)
		}
	}
}

// Managed moves still refuse a changed state and never start recovery from an
// operation id in prepareEngineStartOp.
func TestJournalOpManagedPortStartGate(t *testing.T) {
	t.Run("managed-move-changed-state-still-refused", func(t *testing.T) {
		parent, supported := opStore(t, seeded())
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 11002)
		fm.broker.engineConfigMu.Lock()
		state := fm.broker.ollamaPortReconcileStateLocked()
		fm.broker.managedPortOperations = map[string]managedPortAuthorization{
			"mv-1": {Engine: "ollama", State: state},
		}
		fm.broker.ollamaBackendPort.Store(9999)
		authorized := fm.broker.managedPortAuthorizedLocked("ollama", "mv-1")
		fm.broker.engineConfigMu.Unlock()
		if authorized {
			t.Fatal("managed move with changed state was unexpectedly authorized")
		}
	})

	t.Run("operation-id-never-starts-recovery", func(t *testing.T) {
		rec := seeded()
		rec.Snapshot.Phase = "failed"
		rec.Snapshot.Error = settingsRestoredError
		rec.Attempt = ""
		rec.Snapshot.Settings = settings.Config{ServerPort: 19221, ProxyPort: 19222}
		rec.Previous = rec.Snapshot.Settings
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 19222)
		fm.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
			return nil, &RPCError{Code: -32000, Message: "unexpected recovery call: " + method}
		})
		fm.broker.engineConfigMu.Lock()
		state := fm.broker.ollamaPortReconcileStateLocked()
		fm.broker.managedPortOperations = map[string]managedPortAuthorization{
			"mv-2": {Engine: "ollama", State: state},
		}
		fm.broker.engineConfigMu.Unlock()
		if _, err := fm.broker.prepareEngineStartOp(context.Background(), "ollama", "mv-2"); err == nil {
			t.Fatal("managed move prepare-start unexpectedly granted on failed record")
		}
		if fm.configureCalls.Load() != 0 {
			t.Fatalf("prepareEngineStartOp started recovery for operation id: %d calls", fm.configureCalls.Load())
		}
	})
}

// J4: a view (get, refresh) that began before the cache entry changed must not
// overwrite or publish a newer entry, including when settle keeps the same revision.
func TestJournalOpJ4ViewDoesNotRollBackCache(t *testing.T) {
	t.Run("get-read-applying-finishes-after-settle", func(t *testing.T) {
		rec := seeded()
		rec.Snapshot.Revision = 2
		rec.Snapshot.Phase = "applying"
		rec.Attempt = "a1"
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 11002)
		fm.broker.engineConfigMu.Lock()
		fm.broker.storeCachedSettingsLocked("ollama", rec)
		fm.broker.engineConfigMu.Unlock()

		inGetLaunch := make(chan struct{})
		releaseGetLaunch := make(chan struct{})
		fm.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
			if method == "engine:get-launch" {
				close(inGetLaunch)
				if err := awaitOffTest(t, releaseGetLaunch, "releaseGetLaunch"); err != nil {
					return nil, &RPCError{Code: -32000, Message: err.Error()}
				}
				return fm.defaultLaunch("ollama", 11001, "base", true), nil
			}
			return nil, &RPCError{Code: -32000, Message: "unexpected: " + method}
		})

		projCh, stopProj := captureProjections(fm)
		defer stopProj()

		gotCh := make(chan settings.Snapshot, 1)
		errCh := make(chan error, 1)
		go func() {
			s, err := fm.broker.getEngineSettingsOp(context.Background(), settings.Request{Engine: "ollama"}, "")
			gotCh <- s
			errCh <- err
		}()
		waitBarrier(t, inGetLaunch, "getEngineSettingsOp in get-launch")

		settled, err := settleAttempt(parent, "ollama", "a1", "")
		if err != nil {
			t.Fatalf("settleAttempt failed: %v", err)
		}
		fm.broker.engineConfigMu.Lock()
		fm.broker.storeCachedSettingsLocked("ollama", settled)
		fm.broker.engineConfigMu.Unlock()

		close(releaseGetLaunch)
		if err := <-errCh; err != nil {
			t.Fatalf("getEngineSettingsOp failed: %v", err)
		}
		got := <-gotCh
		if got.Phase != "succeeded" {
			t.Fatalf("getEngineSettingsOp returned stale phase %q (want succeeded)", got.Phase)
		}
		fm.broker.engineConfigMu.Lock()
		cachedPhase := fm.broker.engineSettings["ollama"].Snapshot.Phase
		fm.broker.engineConfigMu.Unlock()
		if cachedPhase != "succeeded" {
			t.Fatalf("cache rolled back to phase %q (want succeeded)", cachedPhase)
		}
		select {
		case snaps := <-projCh:
			for _, s := range snaps {
				if s.Engine == "ollama" && s.Phase == "applying" {
					t.Fatalf("published stale applying snapshot: phase=%q rev=%d", s.Phase, s.Revision)
				}
			}
		default:
		}
	})

	t.Run("refresh-older-revision-finishes-after-newer-apply", func(t *testing.T) {
		rec := seeded()
		rec.Snapshot.Revision = 1
		rec.Snapshot.Phase = "idle"
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 11002)
		fm.broker.engineConfigMu.Lock()
		fm.broker.storeCachedSettingsLocked("ollama", rec)
		fm.broker.engineConfigMu.Unlock()

		inGetLaunch := make(chan struct{})
		releaseGetLaunch := make(chan struct{})
		fm.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
			if method == "engine:get-launch" {
				close(inGetLaunch)
				if err := awaitOffTest(t, releaseGetLaunch, "releaseGetLaunch"); err != nil {
					return nil, &RPCError{Code: -32000, Message: err.Error()}
				}
				return fm.defaultLaunch("ollama", 11001, "base", true), nil
			}
			return nil, &RPCError{Code: -32000, Message: "unexpected: " + method}
		})

		fm.broker.engineConfigMu.Lock()
		readGen := fm.broker.engineSettingsGenLocked("ollama")
		fm.broker.engineConfigMu.Unlock()
		fresh, err := readSettingsJournal(parent)
		if err != nil {
			t.Fatalf("readSettingsJournal failed: %v", err)
		}
		type snapRes struct {
			snap    settings.Snapshot
			changed bool
			err     error
		}
		resCh := make(chan snapRes, 1)
		go func() {
			s, changed, err := fm.broker.settingsSnapshotOp(context.Background(), parent, "ollama", fresh, readGen)
			resCh <- snapRes{s, changed, err}
		}()
		waitBarrier(t, inGetLaunch, "settingsSnapshotOp in get-launch")

		newer := seeded()
		newer.Snapshot.Revision = 3
		newer.Snapshot.Phase = "succeeded"
		fm.broker.engineConfigMu.Lock()
		fm.broker.storeCachedSettingsLocked("ollama", newer)
		fm.broker.engineConfigMu.Unlock()

		close(releaseGetLaunch)
		res := <-resCh
		if res.err != nil {
			t.Fatalf("settingsSnapshotOp failed: %v", res.err)
		}
		if res.changed {
			t.Fatal("stale refresh reported changed=true")
		}
		if res.snap.Revision != 3 {
			t.Fatalf("stale refresh returned revision %d (want 3)", res.snap.Revision)
		}
		fm.broker.engineConfigMu.Lock()
		cachedRev := fm.broker.engineSettings["ollama"].Snapshot.Revision
		fm.broker.engineConfigMu.Unlock()
		if cachedRev != 3 {
			t.Fatalf("cache rolled back to revision %d (want 3)", cachedRev)
		}
	})
}

// J5: published snapshots after success, failure with engine running, and
// recovery carry observed facts; the journal file never does.
func TestJournalOpJ5PublishedFactsNotInJournal(t *testing.T) {
	t.Run("success-and-failure-project-observed-facts", func(t *testing.T) {
		rec := seeded()
		rec.Snapshot.Settings = settings.Config{ServerPort: 19501, ProxyPort: 19502, LaunchText: "base"}
		rec.Previous = rec.Snapshot.Settings
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 19502)
		projCh, stopProj := captureProjections(fm)
		defer stopProj()

		launch := settings.LaunchState{
			Engine:        "ollama",
			ServerPort:    19501,
			EffectivePort: 19599,
			Running:       true,
			Adopted:       true,
			Editable:      true,
			Format:        "shell",
		}
		standardApplyHandler(fm, launch, func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
			return launch, "", nil
		})
		if _, err := fm.broker.applyEngineSettingsOp(context.Background(), settings.Request{
			Engine: "ollama", RequestID: "j5-ok", ExpectedRevision: 1,
			Settings: settings.Config{ServerPort: 19501, ProxyPort: 19502, LaunchText: "next"},
		}, ""); err != nil {
			t.Fatalf("apply success failed: %v", err)
		}
		snap := waitProjectionForEngine(t, projCh, "ollama", func(s settings.Snapshot) bool {
			return s.Phase == "succeeded" && s.RequestID == "j5-ok"
		}, "succeeded projection")
		if !snap.Running || !snap.Adopted || snap.EffectiveServerPort != 19599 || snap.EffectiveProxyPort != 19502 || !snap.Editable {
			t.Fatalf("succeeded projection missing observed facts: running=%v effServer=%d effProxy=%d editable=%v", snap.Running, snap.EffectiveServerPort, snap.EffectiveProxyPort, snap.Editable)
		}
		disk := readJournal(t, parent)["ollama"]
		if disk.Snapshot.Running || disk.Snapshot.Adopted || disk.Snapshot.EffectiveServerPort != 0 || disk.Snapshot.EffectiveProxyPort != 0 {
			t.Fatalf("observed facts leaked to journal: running=%v effServer=%d effProxy=%d", disk.Snapshot.Running, disk.Snapshot.EffectiveServerPort, disk.Snapshot.EffectiveProxyPort)
		}

		// Failure with engine still running.
		standardApplyHandler(fm, launch, func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
			return launch, "apply failed", nil
		})
		if _, err := fm.broker.applyEngineSettingsOp(context.Background(), settings.Request{
			Engine: "ollama", RequestID: "j5-fail", ExpectedRevision: 2,
			Settings: settings.Config{ServerPort: 19501, ProxyPort: 19502, LaunchText: "bad"},
		}, ""); err != nil {
			t.Fatalf("apply fail returned unexpected err: %v", err)
		}
		failSnap := waitProjectionForEngine(t, projCh, "ollama", func(s settings.Snapshot) bool {
			return s.Phase == "failed" && s.RequestID == "j5-fail"
		}, "failed projection")
		if !failSnap.Running || !failSnap.Adopted || failSnap.EffectiveServerPort != 19599 || failSnap.EffectiveProxyPort != 19502 || !failSnap.Editable {
			t.Fatalf("failed projection missing observed facts: running=%v effServer=%d effProxy=%d editable=%v", failSnap.Running, failSnap.EffectiveServerPort, failSnap.EffectiveProxyPort, failSnap.Editable)
		}
	})

	t.Run("recovery-projects-observed-facts", func(t *testing.T) {
		rec := seeded()
		rec.Snapshot.Phase = "applying"
		rec.Attempt = "a1"
		rec.Snapshot.Settings = settings.Config{ServerPort: 19511, ProxyPort: 19512}
		rec.Previous = rec.Snapshot.Settings
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 19512)
		projCh, stopProj := captureProjections(fm)
		defer stopProj()
		launch := settings.LaunchState{
			Engine:        "ollama",
			ServerPort:    19511,
			EffectivePort: 19588,
			Running:       true,
			Adopted:       true,
			Editable:      true,
			Format:        "shell",
		}
		fm.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
			if method == "engine:configure-launch" {
				var cfg settings.Configure
				_ = json.Unmarshal(params, &cfg)
				req := settings.Request{Engine: cfg.Engine, RequestID: cfg.OperationID}
				_, _ = fm.relay("admit-attempt", req, "")
				_, _ = fm.relay("settle-attempt", req, "")
				return launch, nil
			}
			return nil, &RPCError{Code: -32000, Message: "unexpected: " + method}
		})
		if !fm.broker.recoverEngineSettingsForEngineOp("ollama") {
			t.Fatal("recovery failed")
		}
		snap := waitProjectionForEngine(t, projCh, "ollama", func(s settings.Snapshot) bool {
			return s.Phase == "succeeded"
		}, "recovery projection")
		if !snap.Running || !snap.Adopted || snap.EffectiveServerPort != 19588 || snap.EffectiveProxyPort != 19512 || !snap.Editable {
			t.Fatalf("recovery projection missing observed facts: running=%v effServer=%d effProxy=%d editable=%v", snap.Running, snap.EffectiveServerPort, snap.EffectiveProxyPort, snap.Editable)
		}
		disk := readJournal(t, parent)["ollama"]
		if disk.Snapshot.Running || disk.Snapshot.EffectiveServerPort != 0 {
			t.Fatalf("observed facts leaked to journal during recovery: running=%v effServer=%d effProxy=%d", disk.Snapshot.Running, disk.Snapshot.EffectiveServerPort, disk.Snapshot.EffectiveProxyPort)
		}
	})
}

// J6: proxy convergence runs iff engine is not blocked and latest fresh record
// is clean (not applying, no attempt).
func TestJournalOpJ6ProxyConvergence(t *testing.T) {
	t.Run("unresolved-apply-no-proxy-write", func(t *testing.T) {
		rec := seeded()
		rec.Snapshot.Settings = settings.Config{ServerPort: 19601, ProxyPort: 19602, LaunchText: "base"}
		rec.Previous = rec.Snapshot.Settings
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 19699) // differs from saved 19602
		fm.broker.ollamaProxyStartupPort.Store(19602)
		launch := fm.defaultLaunch("ollama", 19601, "base", true)
		standardApplyHandler(fm, launch, func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
			return launch, "__NO_SETTLE__", &RPCError{Code: -32000, Message: "lost"}
		})
		_, err := fm.broker.applyEngineSettingsOp(context.Background(), settings.Request{
			Engine: "ollama", RequestID: "j6-unres", ExpectedRevision: 1,
			Settings: settings.Config{ServerPort: 19601, ProxyPort: 19602, LaunchText: "next"},
		}, "")
		if err == nil || !strings.Contains(err.Error(), settingsUnresolvedError) {
			t.Fatalf("expected unresolved error, got: %v", err)
		}
		if fm.proxy.portWrites.Load() != 0 {
			t.Fatalf("unexpected proxy write after unresolved apply: %d", fm.proxy.portWrites.Load())
		}
	})

	t.Run("known-request-while-other-broker-applying-no-proxy-write", func(t *testing.T) {
		rec := seeded()
		rec.Snapshot.Phase = "applying"
		rec.Snapshot.RequestID = "j6-known"
		rec.Attempt = "other-attempt"
		rec.Explicit = true
		rec.Snapshot.Settings = settings.Config{ServerPort: 19611, ProxyPort: 19612, LaunchText: "next"}
		req := settings.Request{
			Engine: "ollama", RequestID: "j6-known", ExpectedRevision: 1,
			Settings: rec.Snapshot.Settings,
		}
		fpHash := sha256.Sum256(settingsJSON(struct {
			Caller  string
			Request settings.Request
		}{"", req}))
		rec.Receipts["j6-known"] = settingsReceipt{
			Hash:     hex.EncodeToString(fpHash[:]),
			Revision: 1,
			Phase:    "applying",
		}
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 19699)
		fm.broker.ollamaProxyStartupPort.Store(19612)
		fm.broker.engineConfigMu.Lock()
		fm.broker.storeCachedSettingsLocked("ollama", rec)
		fm.broker.engineConfigMu.Unlock()
		_, _ = fm.broker.applyEngineSettingsOp(context.Background(), req, "")
		if fm.proxy.portWrites.Load() != 0 {
			t.Fatalf("unexpected proxy write while another broker is applying: %d", fm.proxy.portWrites.Load())
		}
	})

	t.Run("clean-record-deferred-proxy-port-converges", func(t *testing.T) {
		rec := seeded()
		rec.Snapshot.Phase = "succeeded"
		rec.Explicit = true
		rec.Snapshot.Settings = settings.Config{ServerPort: 19621, ProxyPort: 19622}
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 19699) // differs from saved 19622
		fm.broker.ollamaProxyStartupPort.Store(19622)
		if !fm.broker.recoverEngineSettingsForEngineOp("ollama") {
			t.Fatal("expected clean recovery to succeed")
		}
		if fm.proxy.portWrites.Load() == 0 || fm.proxy.lastPort.Load() != 19622 {
			t.Fatalf("expected deferred proxy port convergence to 19622, writes=%d last=%d", fm.proxy.portWrites.Load(), fm.proxy.lastPort.Load())
		}
	})

	t.Run("settled-failure-converges-to-saved-port", func(t *testing.T) {
		rec := seeded()
		rec.Snapshot.Phase = "failed"
		rec.Attempt = ""
		rec.Explicit = true
		rec.Snapshot.Settings = settings.Config{ServerPort: 19631, ProxyPort: 19632}
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 19699) // differs from saved 19632
		fm.broker.ollamaProxyStartupPort.Store(19632)
		fm.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
			if method == "engine:configure-launch" {
				var cfg settings.Configure
				_ = json.Unmarshal(params, &cfg)
				req := settings.Request{Engine: cfg.Engine, RequestID: cfg.OperationID}
				_, _ = fm.relay("admit-attempt", req, "")
				_, _ = fm.relay("settle-attempt", req, "")
				return fm.defaultLaunch("ollama", 19631, "base", true), nil
			}
			return nil, &RPCError{Code: -32000, Message: "unexpected: " + method}
		})
		if !fm.broker.recoverEngineSettingsForEngineOp("ollama") {
			t.Fatal("expected recovery of settled failure to succeed")
		}
		if fm.proxy.portWrites.Load() == 0 || fm.proxy.lastPort.Load() != 19632 {
			t.Fatalf("expected proxy port convergence to 19632, writes=%d last=%d", fm.proxy.portWrites.Load(), fm.proxy.lastPort.Load())
		}
	})
}

// J7: retired proxy must stay blocked even on succeeded; a newer request
// accepted between settle and final read must not advertise/unblock or return
// an empty receipt with no error.
func TestJournalOpJ7RetiredProxyAndNewerRequest(t *testing.T) {
	t.Run("retired-proxy-stays-blocked-on-success", func(t *testing.T) {
		rec := seeded()
		rec.Snapshot.Settings = settings.Config{ServerPort: 19701, ProxyPort: 19702, LaunchText: "base"}
		rec.Previous = rec.Snapshot.Settings
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 19702)
		launch := fm.defaultLaunch("ollama", 19701, "base", true)
		standardApplyHandler(fm, launch, func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
			fm.proxy.proc.retirePortWrites()
			return launch, "", nil
		})
		_, _ = fm.broker.applyEngineSettingsOp(context.Background(), settings.Request{
			Engine: "ollama", RequestID: "j7-ret", ExpectedRevision: 1,
			Settings: settings.Config{ServerPort: 19701, ProxyPort: 19702, LaunchText: "next"},
		}, "")
		fm.broker.engineConfigMu.Lock()
		blocked := fm.broker.settingsRecoveryBlocked["ollama"]
		fm.broker.engineConfigMu.Unlock()
		if !blocked {
			t.Fatal("retired proxy was unblocked after succeeded apply")
		}
	})

	t.Run("newer-request-between-settle-and-read", func(t *testing.T) {
		rec := seeded()
		rec.Snapshot.Settings = settings.Config{ServerPort: 19711, ProxyPort: 19712, LaunchText: "base"}
		rec.Previous = rec.Snapshot.Settings
		parent, supported := opStore(t, rec)
		if !supported {
			return
		}
		fm := newFakeBrokerManager(t, parent, 19712)
		fm.broker.engineConfigMu.Lock()
		fm.broker.settingsRecoveryBlocked = map[string]bool{"ollama": true}
		fm.broker.engineConfigMu.Unlock()
		launch := settings.LaunchState{
			Engine:        "ollama",
			ServerPort:    19711,
			EffectivePort: 19799,
			Running:       true,
			Editable:      true,
			Format:        "shell",
		}
		standardApplyHandler(fm, launch, func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
			return launch, "", nil
		})
		// Inject a newer request right after settle-attempt finishes, before runSettingsOp reads.
		fm.setReplyHook(func(id string, result json.RawMessage, errMsg string) {
			if errMsg != "" {
				return
			}
			view, err := readSettingsJournal(parent)
			if err != nil {
				t.Errorf("journal read: %v", err)
				return
			}
			cur := view["ollama"]
			if cur != nil && cur.Snapshot.RequestID == "j7-mine" && cur.Snapshot.Phase == "succeeded" {
				// Overwrite journal with a newer request from another broker (evicting our receipt).
				newer := seeded()
				newer.Snapshot.Revision = cur.Snapshot.Revision + 1
				newer.Snapshot.RequestID = "j7-other"
				newer.Snapshot.Phase = "applying"
				newer.Attempt = "other-att"
				newer.Receipts = map[string]settingsReceipt{
					"j7-other": {Hash: "h", Revision: newer.Snapshot.Revision, Phase: "applying"},
				}
				doc, _ := json.Marshal(map[string]*engineSettingsRecord{"ollama": newer})
				if err := os.WriteFile(filepath.Join(parent, journalFileName), doc, 0o600); err != nil {
					t.Errorf("seed synthetic journal: %v", err)
				}
			}
		})
		receipt, err := fm.broker.applyEngineSettingsOp(context.Background(), settings.Request{
			Engine: "ollama", RequestID: "j7-mine", ExpectedRevision: 1,
			Settings: settings.Config{ServerPort: 19711, ProxyPort: 19712, LaunchText: "next"},
		}, "")
		if err == nil || !strings.Contains(err.Error(), settingsUnresolvedError) {
			t.Fatalf("expected unresolved error for missing own receipt, got phase=%q err=%v", receipt.Phase, err)
		}
		fm.broker.engineConfigMu.Lock()
		blocked := fm.broker.settingsRecoveryBlocked["ollama"]
		fm.broker.engineConfigMu.Unlock()
		if !blocked {
			t.Fatal("engine was unblocked despite newer request of another broker")
		}
	})
}
