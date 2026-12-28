// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

func TestJournalOpManagedRelay(t *testing.T) {
	parent, ok := opStore(t)
	if !ok {
		return
	}
	fm := newFakeBrokerManager(t, parent, 11002)
	fm.setHandler(func(_ context.Context, method string, raw json.RawMessage) (any, *RPCError) {
		if method != "internal:set-port" {
			t.Errorf("unexpected worker call %s", method)
			return nil, &RPCError{Code: -32000}
		}
		var move settings.ManagedPortMove
		if json.Unmarshal(raw, &move) != nil || !move.Journaled || move.OperationID == "" {
			t.Error("journaled dispatch did not carry its ID")
		}
		req := settings.Request{Engine: "ollama", RequestID: move.OperationID, SourcePort: managedSource,
			Settings: settings.Config{ServerPort: managedTarget, LaunchText: "custom"}}
		auth := settings.Request{Engine: req.Engine, RequestID: req.RequestID}
		if _, err := fm.relay("authorize-start", auth, ""); err == "" {
			t.Error("start authorized before begin")
		}
		probeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := fm.broker.prepareEngineStart(probeCtx, req.Engine, ""); err == nil {
			t.Error("ordinary start was granted during the local move before begin")
		}
		edit := settings.Request{Engine: req.Engine, RequestID: "local-overlap", ExpectedRevision: 1, Settings: req.Settings}
		if _, err := fm.broker.previewEngineSettings(probeCtx, edit, ""); err == nil || err.Error() != portSetupInProgress {
			t.Error("preview did not refuse the live move")
		}
		if _, err := fm.broker.applyEngineSettings(probeCtx, edit, ""); err == nil || err.Error() != portSetupInProgress {
			t.Error("apply did not refuse the live move")
		}
		if _, err := fm.relay(settings.BeginManagedMove, req, ""); err != "" {
			t.Error("matching begin was refused")
		}
		fm.broker.refreshManagedJournalRecoveries(probeCtx)
		if _, err := fm.broker.prepareEngineStart(probeCtx, req.Engine, ""); err == nil {
			t.Error("ordinary start was granted during the local move after begin")
		}
		fm.broker.reconcileProxyPortOnReadyInOperation(11002)
		fm.broker.engineConfigMu.Lock()
		blocked := fm.broker.settingsManagedBlocked[req.Engine]
		fm.broker.engineConfigMu.Unlock()
		if blocked {
			t.Error("a reader blocked its own live managed move")
		}
		doc := journalOpBytes(t, parent)
		writeJournalDocument(t, parent, `{`)
		if _, err := fm.relay("authorize-start", auth, ""); err != "" {
			t.Error("acknowledged move was not authorized with an unreadable journal")
		}
		writeJournalDocument(t, parent, string(doc))
		auth.Settings.ServerPort = managedTarget
		if _, err := fm.relay(settings.SettleManagedMove, auth, ""); err != "" {
			t.Error("matching settle was refused")
		}
		return settings.ManagedPortResult{Begun: true, Settled: true, SavedPort: managedTarget}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	out := fm.broker.journaledManagedMove(ctx, fm.worker, nil, settings.ManagedPortMove{Engine: "ollama", ExpectedSourcePort: managedSource, Port: managedTarget})
	if out.disposition != managedJournalSettled || out.savedPort != managedTarget {
		t.Error("broker did not confirm the settled move")
	}
	r := readJournal(t, parent)["ollama"]
	if r == nil || r.Snapshot.Revision != 2 || r.Snapshot.Settings.ServerPort != managedTarget || r.Snapshot.Settings.LaunchText != "custom" || r.Managed != nil {
		t.Error("move did not write a settled first record")
	}
}

func TestManagedJournalRevokesOrdinaryStartGrant(t *testing.T) {
	for _, mode := range []string{"peer-block", "already-blocked", "local-move", "configure-handoff"} {
		t.Run(mode, func(t *testing.T) {
			const engine = "ollama"
			parent, ok := opStore(t)
			if !ok {
				return
			}
			fm := newFakeBrokerManager(t, parent, 11002)
			b := fm.broker
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			grant, err := b.prepareEngineStart(ctx, engine, "")
			if err != nil || grant == "" {
				t.Fatal("could not prepare an ordinary start")
			}
			request := settings.Request{Engine: engine, RequestID: grant}
			if b.authorizeEngineStartFrom(fm.worker, request) != nil {
				t.Fatal("ordinary start was invalid before the transition")
			}
			switch mode {
			case "peer-block", "already-blocked":
				writeJournalDocument(t, parent, managedDocument)
				b.engineConfigMu.Lock()
				if mode == "already-blocked" {
					// Model a grant left in the map on repeat observation.
					b.settingsManagedBlocked = map[string]bool{engine: true}
				}
				b.blockManagedJournalLocked(engine)
				b.engineConfigMu.Unlock()
			case "local-move":
				fm.setHandler(func(_ context.Context, method string, raw json.RawMessage) (any, *RPCError) {
					if method != "internal:set-port" {
						t.Errorf("unexpected worker call %s", method)
						return nil, &RPCError{Code: -32000}
					}
					if b.authorizeEngineStartFrom(fm.worker, request) == nil {
						t.Error("ordinary start was allowed during a managed move")
					}
					var move settings.ManagedPortMove
					if err := json.Unmarshal(raw, &move); err != nil {
						t.Error("invalid managed move")
						return nil, &RPCError{Code: -32000}
					}
					req := settings.Request{Engine: engine, RequestID: move.OperationID, SourcePort: managedSource,
						Settings: settings.Config{ServerPort: managedTarget}}
					if _, err := fm.relay(settings.BeginManagedMove, req, ""); err != "" {
						t.Error("managed begin refused")
					}
					return settings.ManagedPortResult{Begun: true}, nil
				})
				if out := b.journaledManagedMove(ctx, fm.worker, nil, settings.ManagedPortMove{Engine: engine, ExpectedSourcePort: managedSource, Port: managedTarget}); out.disposition != managedJournalUnresolved {
					t.Fatal("local move did not seal unresolved")
				}
			case "configure-handoff":
				writeJournalDocument(t, parent, untaggedManagedDocument("applying"))
				b.engineConfigMu.Lock()
				b.settingsManagedBlocked = map[string]bool{engine: true}
				gen := b.engineSettingsGenLocked(engine)
				b.engineConfigMu.Unlock()
				if handled, recovered := b.finishManagedJournalRecovery(ctx, parent, engine, gen); handled || recovered {
					t.Fatal("managed recovery did not transfer to configure recovery")
				}
			}
			if b.liveManagedMove(engine) {
				t.Fatal("live move would mask a surviving ordinary grant")
			}
			if b.authorizeEngineStartFrom(fm.worker, request) == nil {
				t.Error("pre-existing ordinary grant survived the transition")
			}
		})
	}
}

func TestJournalOpPortMigrationIsPerEngine(t *testing.T) {
	parent, ok := opStore(t, journalRecord("ollama", managedSource, 11002), journalRecord("lmstudio", 12001, 12002))
	if !ok {
		return
	}
	fm := newFakeBrokerManager(t, parent, 11002)
	b := fm.broker
	b.initSavedPortMigration()
	b.ollamaPortReady = make(chan struct{})
	b.lmstudioPortReady = make(chan struct{})
	var restores, launchCalls atomic.Int32
	migrationProjection := make(chan struct{}, 1)
	fm.setHandler(func(_ context.Context, method string, raw json.RawMessage) (any, *RPCError) {
		var req settings.Request
		_ = json.Unmarshal(raw, &req)
		switch method {
		case "engine:get-launch":
			launchCalls.Add(1)
			if req.Engine == "ollama" && b.portMigrationOver(req.Engine) {
				select {
				case migrationProjection <- struct{}{}:
				default:
				}
			}
			return fm.defaultLaunch(req.Engine, managedSource, "one", true), nil
		case "engine:saved-port":
			if req.Engine == "ollama" {
				return map[string]int{"port": managedSource}, nil
			}
			return nil, &RPCError{Code: -32000, Message: "fixture could not read LM Studio port"}
		case "engine:restore-enabled":
			restores.Add(1)
			return nil, nil
		default:
			return nil, &RPCError{Code: -32000, Message: "unexpected worker call"}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	get := func(engine string) settings.Snapshot {
		t.Helper()
		s, err := b.getEngineSettings(ctx, settings.Request{Engine: engine}, "")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := get("ollama")
	if before.Editable || before.Reason != portSetupInProgress || before.Revision != 1 {
		t.Error("an existing record was editable before its first migration")
	}
	p := settings.Request{Engine: "ollama", RequestID: "too-soon", ExpectedRevision: 1, Settings: before.Settings}
	calls := launchCalls.Load()
	if _, err := b.previewEngineSettings(ctx, p, ""); err == nil || err.Error() != portSetupInProgress {
		t.Error("preview did not refuse pending migration")
	}
	if _, err := b.applyEngineSettings(ctx, p, ""); err == nil || err.Error() != portSetupInProgress {
		t.Error("apply did not refuse pending migration")
	}
	if launchCalls.Load() != calls {
		t.Error("pending migration reached settings worker calls")
	}
	// Exercise the live refresh path while the shared startup gate remains
	// closed: only the Ollama gate opens, and no restore is requested.
	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		b.refreshEngineSettings(ctx)
	}()
	defer func() {
		cancel()
		<-refreshDone
	}()
	b.markOllamaPortReady()
	select {
	case <-migrationProjection:
	case <-ctx.Done():
		t.Fatal("Ollama migration did not publish without LM Studio")
	}
	after := get("ollama")
	if !after.Editable || after.Revision != before.Revision || after.Sequence <= before.Sequence {
		t.Error("Ollama did not publish its editable state at the same revision")
	}
	b.markLMStudioPortReady()
	b.migrateSavedPorts(ctx)
	lm := get("lmstudio")
	if lm.Editable || lm.Reason != portSetupInProgress || lm.Revision != 1 || restores.Load() != 0 || !get("ollama").Editable {
		t.Error("failed LM Studio migration became editable or affected the other engine")
	}
}

func TestJournalOpManagedRecoveryRetriesButDoesNotChurnAttempts(t *testing.T) {
	parent, ok := opStore(t)
	if !ok {
		return
	}
	writeJournalDocument(t, parent, managedDocument)
	fm := newFakeBrokerManager(t, parent, 11002)
	var port, resolves atomic.Int32
	fm.setHandler(func(_ context.Context, method string, raw json.RawMessage) (any, *RPCError) {
		switch method {
		case "engine:saved-port":
			return map[string]int32{"port": port.Load()}, nil
		case "internal:resolve-managed-port":
			if resolves.Add(1) == 1 {
				return settings.ManagedPortResult{Failure: settings.ManagedPortBusy, Reason: "fixture: lock is held"}, nil
			}
			var resolve settings.ManagedPortResolution
			_ = json.Unmarshal(raw, &resolve)
			req := settings.Request{Engine: resolve.Engine, RequestID: resolve.OperationID}
			if _, err := fm.relay(settings.ReclaimManagedMove, req, ""); err != "" {
				t.Error("reclaim refused")
			}
			req.Settings.ServerPort = managedSource
			if _, err := fm.relay(settings.SettleManagedMove, req, ""); err != "" {
				t.Error("resolve settlement refused")
			}
			return settings.ManagedPortResult{Begun: true, Settled: true, SavedPort: managedSource}, nil
		default:
			t.Errorf("unexpected recovery RPC: %s", method)
			return nil, &RPCError{Code: -32000}
		}
	})
	before := journalOpBytes(t, parent)
	for _, invalid := range []int32{0, 0, 11007, 11007} {
		port.Store(invalid)
		fm.broker.refreshManagedJournalRecoveries(context.Background())
		requireUnchanged(t, parent, before)
		if resolves.Load() != 0 {
			t.Fatal("resolve dispatched with a non-authoritative saved port")
		}
	}
	port.Store(managedSource)
	fm.broker.refreshManagedJournalRecoveries(context.Background())
	if r := readJournal(t, parent)["ollama"]; r.Managed != nil || r.Snapshot.Settings.ServerPort != managedSource || resolves.Load() != 2 {
		t.Fatal("repaired file did not settle after the brief busy lock")
	}
}

func TestJournalOpManagedRecordPausesApplyReceiptReplay(t *testing.T) {
	baseline := journalRecord("ollama", managedSource, 11002)
	parent, ok := opStore(t, baseline)
	if !ok {
		return
	}
	fm := newFakeBrokerManager(t, parent, 11002)
	p := settings.Request{Engine: "ollama", RequestID: "old-user-request", ExpectedRevision: 1, Settings: baseline.Snapshot.Settings}
	digest := sha256.Sum256(settingsJSON(struct {
		Caller  string
		Request settings.Request
	}{"", p}))
	settled, err := acceptSettings(parent, p.Engine, p.RequestID, hex.EncodeToString(digest[:]), 1, p.Settings, false, "old-attempt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := beginManagedMove(parent, "node", p.Engine, settled, p.Settings, managedSource, managedTarget, managedAttempt); err != nil {
		t.Fatal(err)
	}
	fm.broker.ollamaProxyStartupPort.Store(11009)
	before := journalOpBytes(t, parent)
	fm.proxy.proc.readyMu.Lock()
	fm.proxy.proc.ready = false
	fm.proxy.proc.readyMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	b := fm.broker
	op := b.portOperation(p.Engine)
	done := make(chan error, 1)
	b.engineConfigMu.Lock()
	go func() {
		_, err := b.applyEngineSettings(ctx, p, "")
		done <- err
	}()
	// The apply owns the port operation but can't read the journal until
	// we release engineConfigMu. Deliver ready while it owns that operation.
	wait := time.NewTicker(time.Millisecond)
	defer wait.Stop()
	for !op.active.Load() && ctx.Err() == nil {
		select {
		case <-wait.C:
		case <-ctx.Done():
		}
	}
	if ctx.Err() != nil {
		b.engineConfigMu.Unlock()
		t.Fatal("apply did not acquire the port operation")
	}
	fm.proxy.proc.handleNotify("ready", json.RawMessage(`{"port":11002}`))
	b.engineConfigMu.Unlock()
	select {
	case err := <-done:
		if err == nil || err.Error() != portSetupInProgress {
			t.Error("managed record did not refuse receipt replay")
		}
	case <-ctx.Done():
		t.Fatal("apply did not finish")
	}
	requireUnchanged(t, parent, before)
	if fm.proxy.portWrites.Load() != 0 {
		t.Fatal("refused apply converged the proxy")
	}
	// The ready proxy is still on its old port. Managed resolution, not the
	// refused apply, is responsible for converging it to the planned binding.
	fm.setHandler(func(_ context.Context, method string, raw json.RawMessage) (any, *RPCError) {
		switch method {
		case "engine:saved-port":
			return map[string]int{"port": managedTarget}, nil
		case "internal:resolve-managed-port":
			var move settings.ManagedPortResolution
			_ = json.Unmarshal(raw, &move)
			req := settings.Request{Engine: move.Engine, RequestID: move.OperationID}
			if _, err := fm.relay(settings.ReclaimManagedMove, req, ""); err != "" {
				t.Error("reclaim refused")
			}
			req.Settings.ServerPort = managedTarget
			if _, err := fm.relay(settings.SettleManagedMove, req, ""); err != "" {
				t.Error("settle refused")
			}
			return settings.ManagedPortResult{Begun: true, Settled: true, SavedPort: managedTarget}, nil
		default:
			t.Errorf("unexpected recovery RPC: %s", method)
			return nil, &RPCError{Code: -32000}
		}
	})
	if managed, recovered := fm.broker.recoverManagedJournal(context.Background(), p.Engine); !managed || !recovered {
		t.Fatal("could not resolve the managed record")
	}
	if fm.proxy.portWrites.Load() != 1 || fm.proxy.lastPort.Load() != 11009 {
		t.Fatal("resolution did not converge the ready proxy")
	}
	got, err := fm.broker.applyEngineSettings(context.Background(), p, "")
	if err != nil || got != settled.Receipts[p.RequestID] {
		t.Error("receipt was not returned unchanged after settlement")
	}
}

func TestJournalOpManagedRecoveryRoutesWithoutProxy(t *testing.T) {
	parent, ok := opStore(t)
	if !ok {
		return
	}
	writeJournalDocument(t, parent, managedDocument)
	fm := newFakeBrokerManager(t, parent, 11002)
	fm.setHandler(func(_ context.Context, method string, raw json.RawMessage) (any, *RPCError) {
		switch method {
		case "engine:saved-port":
			return map[string]int{"port": managedSource}, nil
		case "internal:resolve-managed-port":
			var resolve settings.ManagedPortResolution
			_ = json.Unmarshal(raw, &resolve)
			req := settings.Request{Engine: resolve.Engine, RequestID: resolve.OperationID}
			if _, err := fm.relay(settings.ReclaimManagedMove, req, ""); err != "" {
				t.Error("reclaim refused")
			}
			req.Settings.ServerPort = managedSource
			if _, err := fm.relay(settings.SettleManagedMove, req, ""); err != "" {
				t.Error("resolve settlement refused")
			}
			return settings.ManagedPortResult{Begun: true, Settled: true, SavedPort: managedSource}, nil
		default:
			t.Errorf("unexpected recovery RPC: %s", method)
			return nil, &RPCError{Code: -32000}
		}
	})
	if !fm.broker.recoverEngineSettingsForEngine("ollama") {
		t.Error("managed record did not recover independently of proxy ownership")
	}
	if r := readJournal(t, parent)["ollama"]; r == nil || r.Managed != nil || r.Snapshot.Settings.ServerPort != managedSource {
		t.Error("recovery did not settle the saved source")
	}
}

func TestJournalOpManagedRelayRejectsInvalidCallback(t *testing.T) {
	for _, method := range []string{settings.BeginManagedMove, settings.ReclaimManagedMove, settings.SettleManagedMove} {
		for _, fault := range []string{"engine", "worker", "source", "target", "kind", "order", "sealed", "baseline", "unreadable"} {
			if (method == settings.SettleManagedMove && (fault == "kind" || fault == "baseline")) || (method == settings.ReclaimManagedMove && fault == "target") {
				continue // these callbacks do not supply or compare these facts
			}
			t.Run(method+"/"+fault, func(t *testing.T) {
				parent, ok := opStore(t)
				if !ok {
					return
				}
				w := &rpcWorker{}
				b := &Broker{engineMgr: w, clusterDir: filepath.Join(parent, "cluster")}
				const engine = "ollama"
				op := &managedJournalOperation{engine: engine, worker: w, attempt: "test-attempt", revision: 2,
					from: managedSource, to: managedTarget, proxyPort: 11002}
				req := settings.Request{Engine: engine, RequestID: op.attempt}
				switch method {
				case settings.BeginManagedMove:
					req.SourcePort, req.Settings.ServerPort = managedSource, managedTarget
				case settings.ReclaimManagedMove, settings.SettleManagedMove:
					writeJournalDocument(t, parent, managedDocument)
					op.baseline = readJournal(t, parent)[engine]
					if method == settings.ReclaimManagedMove {
						op.kind = managedJournalResolve
					} else {
						op.begun, op.attempt, req.RequestID = true, managedAttempt, managedAttempt
						req.Settings.ServerPort = managedTarget
					}
				}
				b.managedJournalOperations = map[string]*managedJournalOperation{op.attempt: op}
				sender := w
				switch fault {
				case "engine":
					req.Engine = "lmstudio"
				case "worker":
					sender = &rpcWorker{}
				case "source":
					req.SourcePort = managedSource + 7
				case "target":
					req.Settings.ServerPort = managedTarget + 7
				case "kind":
					op.kind ^= 1
				case "order":
					op.begun = !op.begun
				case "sealed":
					op.sealed = true
				case "baseline":
					if op.baseline != nil {
						op.baseline.Attempt = "different"
					} else if _, err := seedSettings(parent, "node", engine, opConfig); err != nil {
						t.Fatal(err)
					}
				case "unreadable":
					writeJournalDocument(t, parent, `{`)
				}
				before := journalOpBytes(t, parent)
				if err := b.handleManagedJournalRelay(context.Background(), sender, settings.Relay{Method: method, Request: req}); err == nil {
					t.Error("invalid callback accepted")
				}
				if !bytes.Equal(before, journalOpBytes(t, parent)) {
					t.Error("invalid callback changed the journal")
				}
			})
		}
	}
}

func TestJournalOpManagedRelayLostWorkerReply(t *testing.T) {
	for _, settle := range []bool{false, true} {
		name := "after-begin"
		if settle {
			name = "after-settle"
		}
		t.Run(name, func(t *testing.T) {
			parent, ok := opStore(t)
			if !ok {
				return
			}
			fm := newFakeBrokerManager(t, parent, 11002)
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			joined := make(chan struct{})
			wake := make(chan struct{}, 1)
			fm.broker.engineRefreshWakes.Store("managed-settings", wake)
			fm.setHandler(func(fixture context.Context, method string, raw json.RawMessage) (any, *RPCError) {
				if method == "internal:cancel-set-port" {
					close(joined)
					return nil, nil
				}
				var move settings.ManagedPortMove
				_ = json.Unmarshal(raw, &move)
				req := settings.Request{Engine: move.Engine, RequestID: move.OperationID, SourcePort: managedSource, Settings: settings.Config{ServerPort: managedTarget}}
				if _, err := fm.relay(settings.BeginManagedMove, req, ""); err != "" {
					t.Error("begin was refused")
				}
				if settle {
					req.SourcePort = 0
					if _, err := fm.relay(settings.SettleManagedMove, req, ""); err != "" {
						t.Error("settle was refused")
					}
				}
				// The caller loses the RPC reply only after the broker has
				// processed the last callback. Join must still run.
				cancel()
				select {
				case <-joined:
				case <-fixture.Done():
				case <-time.After(12 * time.Second):
					t.Error("lost reply was not joined")
				}
				return nil, &RPCError{Code: -32000}
			})
			out := fm.broker.journaledManagedMove(ctx, fm.worker, nil, settings.ManagedPortMove{Engine: "ollama", ExpectedSourcePort: managedSource, Port: managedTarget})
			want := managedJournalUnresolved
			if settle {
				want = managedJournalSettled
			}
			if out.disposition != want {
				t.Errorf("outcome after lost reply = %d, want %d", out.disposition, want)
			}
			select {
			case <-joined:
			default:
				t.Error("returned before cancellation joined")
			}
			if !settle && len(wake) == 0 {
				t.Error("unresolved local move did not wake managed refresh")
			}
		})
	}
}

func TestSealedManagedResolveCallbackWakesRefresh(t *testing.T) {
	const engine = "ollama"
	parent, ok := opStore(t)
	if !ok {
		return
	}
	writeJournalDocument(t, parent, managedDocument)
	baseline := readJournal(t, parent)[engine]
	fm := newFakeBrokerManager(t, parent, 11002)
	b := fm.broker
	wake := make(chan struct{}, 1)
	b.engineRefreshWakes.Store("managed-settings", wake)
	ctx, end := context.WithTimeout(t.Context(), 8*time.Second)
	defer end()
	callCtx, seal := context.WithCancel(ctx)
	defer seal()
	settled, release := make(chan struct{}), make(chan struct{})
	setSettingsJournalHook(b, func(method, _ string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
		r, err := run()
		if method == settings.SettleManagedMove {
			close(settled)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return r, err
	})
	callback := make(chan error, 1)
	fm.setHandler(func(_ context.Context, method string, raw json.RawMessage) (any, *RPCError) {
		switch method {
		case "internal:cancel-set-port":
			return nil, nil
		case "internal:resolve-managed-port":
			var resolution settings.ManagedPortResolution
			if err := json.Unmarshal(raw, &resolution); err != nil {
				t.Error("invalid resolution request")
				return nil, &RPCError{Code: -32000}
			}
			req := settings.Request{Engine: engine, RequestID: resolution.OperationID}
			if err := b.handleManagedJournalRelay(ctx, fm.worker, settings.Relay{Method: settings.ReclaimManagedMove, Request: req}); err != nil {
				t.Error("reclaim refused")
				return nil, &RPCError{Code: -32000}
			}
			req.Settings.ServerPort = managedTarget
			go func() {
				callback <- b.handleManagedJournalRelay(ctx, fm.worker, settings.Relay{Method: settings.SettleManagedMove, Request: req})
			}()
			<-callCtx.Done()
			return nil, nil
		default:
			t.Errorf("unexpected worker call %s", method)
			return nil, &RPCError{Code: -32000}
		}
	})
	done := make(chan managedJournalOutcome, 1)
	go func() { done <- b.journaledManagedResolve(callCtx, fm.worker, baseline) }()
	select {
	case <-settled:
	case <-ctx.Done():
		t.Fatal("resolve did not reach settlement")
	}
	seal()
	select {
	case out := <-done:
		if out.disposition != managedJournalUnresolved {
			t.Fatal("resolve did not seal with the callback in flight")
		}
	case <-ctx.Done():
		t.Fatal("resolve did not seal")
	}
	if len(wake) != 0 {
		t.Fatal("refresh woke before the sealed callback completed")
	}
	close(release)
	select {
	case err := <-callback:
		if err != errManagedJournalRelay {
			t.Fatal("late settlement did not finish as a sealed callback")
		}
	case <-ctx.Done():
		t.Fatal("late settlement did not return")
	}
	if len(wake) != 1 {
		t.Error("sealed resolve completion did not wake managed refresh")
	}
}

func TestJournalOpManagedRelayUncertainResult(t *testing.T) {
	for _, method := range []string{settings.BeginManagedMove, settings.SettleManagedMove} {
		for _, written := range []bool{true, false} {
			name := method + "/not-written"
			if written {
				name = method + "/written"
			}
			t.Run(name, func(t *testing.T) {
				parent, ok := opStore(t)
				if !ok {
					return
				}
				fm := newFakeBrokerManager(t, parent, 11002)
				setSettingsJournalHook(fm.broker, func(op, _ string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
					if op != method {
						return run()
					}
					if written {
						if _, err := run(); err != nil {
							return nil, err
						}
					}
					return nil, enginecoord.ErrUncertain
				})
				fm.setHandler(func(_ context.Context, _ string, raw json.RawMessage) (any, *RPCError) {
					var move settings.ManagedPortMove
					_ = json.Unmarshal(raw, &move)
					req := settings.Request{Engine: move.Engine, RequestID: move.OperationID, SourcePort: managedSource, Settings: settings.Config{ServerPort: managedTarget}}
					_, beginErr := fm.relay(settings.BeginManagedMove, req, "")
					if (beginErr == "") != (written || method != settings.BeginManagedMove) {
						t.Error("broker answered begin without the required confirmation")
					}
					if beginErr != "" {
						return settings.ManagedPortResult{Reason: "begin not acknowledged"}, nil
					}
					req.SourcePort = 0
					_, settleErr := fm.relay(settings.SettleManagedMove, req, "")
					if (settleErr == "") != written {
						t.Error("broker answered settle without the required confirmation")
					}
					return settings.ManagedPortResult{Begun: true, Settled: settleErr == ""}, nil
				})
				ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
				defer cancel()
				out := fm.broker.journaledManagedMove(ctx, fm.worker, nil, settings.ManagedPortMove{Engine: "ollama", ExpectedSourcePort: managedSource, Port: managedTarget})
				want := managedJournalUnresolved
				if written {
					want = managedJournalSettled
				}
				if out.disposition != want {
					t.Errorf("outcome %d, want %d", out.disposition, want)
				}
			})
		}
	}
}
