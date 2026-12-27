// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

func TestJournalOpManagedRecoveryHandsOffPeerRecord(t *testing.T) {
	for _, phase := range []string{"applying", "failed", "absent"} {
		t.Run(phase, func(t *testing.T) {
			parent, ok := opStore(t)
			if !ok {
				return
			}
			writeJournalDocument(t, parent, managedDocument)
			b := &Broker{clusterDir: filepath.Join(parent, "cluster")}
			ctx := context.Background()
			if handled, recovered := b.recoverManagedJournal(ctx, "ollama"); !handled || recovered {
				t.Fatal("tagged record with no manager did not block")
			}
			doc := untaggedManagedDocument(phase)
			if phase == "absent" {
				doc = `{}`
			}
			writeJournalDocument(t, parent, doc)
			before := journalOpBytes(t, parent)
			handled, _ := b.recoverManagedJournal(ctx, "ollama")
			b.engineConfigMu.Lock()
			managed, normal := b.settingsManagedBlocked["ollama"], b.settingsRecoveryBlocked["ollama"]
			b.engineConfigMu.Unlock()
			if managed || normal != (phase != "absent") || (phase != "absent" && handled) {
				t.Errorf("handoff: managed block=%v, configure block=%v, managed handled=%v", managed, normal, handled)
			}
			requireUnchanged(t, parent, before)
		})
	}
}

func TestJournalOpManagedRefreshRetriesLateRestore(t *testing.T) {
	parent, ok := opStore(t)
	if !ok {
		return
	}
	writeJournalDocument(t, parent, managedDocument)
	fm := newFakeBrokerManager(t, parent, 11002)
	b := fm.broker
	b.ollamaPortReady = make(chan struct{})
	b.lmstudioPortReady = make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var restores atomic.Int32
	fm.mu.Lock()
	fm.onNotify = func(method string, raw json.RawMessage) {
		if method == restoreEnabledEnginesMethod {
			var r settings.RestoreEnabled
			if json.Unmarshal(raw, &r) != nil || slices.Contains(r.ExcludedEngines, "ollama") || len(r.ExcludedEngines) != len(managedSettingsEngines)-1 {
				t.Error("late restore did not target only Ollama")
			}
			restores.Add(1)
		}
	}
	fm.mu.Unlock()
	fm.setHandler(func(_ context.Context, method string, _ json.RawMessage) (any, *RPCError) {
		if method != "worker/health" {
			t.Errorf("unexpected fixture RPC %s", method)
		}
		return nil, nil
	})
	b.engineConfigMu.Lock()
	b.blockManagedJournalLocked("ollama")
	b.engineConfigMu.Unlock()
	// Simulate settlement by another broker, followed by this broker's
	// recovery in a different entry point, before startup records exclusions.
	writeJournalDocument(t, parent, `{}`)
	if !b.tryRecoverEngineSettingsForStart("ollama") {
		t.Fatal("prepare-start recovery did not complete")
	}
	b.noteLeftOutOfRestore([]string{"ollama"})
	assertPending := func(want bool) {
		t.Helper()
		b.engineConfigMu.Lock()
		pending := b.restoreLeftOut["ollama"]
		b.engineConfigMu.Unlock()
		if pending != want {
			t.Errorf("late restore still pending = %v, want %v", pending, want)
		}
	}
	b.markOllamaPortReady()
	b.refreshManagedJournalRecoveries(ctx)
	assertPending(true)
	b.markLMStudioPortReady()
	op := b.portOperation("ollama")
	op.mu.Lock()
	b.refreshManagedJournalRecoveries(ctx)
	op.mu.Unlock()
	assertPending(true)
	b.refreshManagedJournalRecoveries(ctx)
	assertPending(false)
	b.workersMu.Lock()
	claimed := b.engineRestoreClaims["ollama"]
	b.workersMu.Unlock()
	if !claimed {
		t.Error("the next ready refresh did not claim the left-out engine")
	}
	b.refreshManagedJournalRecoveries(ctx)
	// The fixture reads the pipe in order. This reply fences both refreshes'
	// notifications before counting them.
	if _, rpcErr, err := fm.worker.Call(ctx, "worker/health", nil); rpcErr != nil || err != nil {
		t.Fatal("could not fence the restore notifications")
	}
	if restores.Load() != 1 {
		t.Errorf("refreshes sent %d restore requests, want 1", restores.Load())
	}
}

func TestJournalOpManagedRefreshRecoversHandoff(t *testing.T) {
	for _, phase := range []string{"failed", "applying"} {
		for _, on := range []bool{true, false} {
			for _, succeeds := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/on=%t/recovered=%t", phase, on, succeeds), func(t *testing.T) {
					checkManagedRefreshHandoff(t, phase, on, succeeds, false)
				})
			}
		}
	}
}

func TestManagedJournalHandoffWaitsForContestedPortOperation(t *testing.T) {
	checkManagedRefreshHandoff(t, "applying", true, true, true)
}

func checkManagedRefreshHandoff(t *testing.T, phase string, on, succeeds, contend bool) {
	const engine, ordinaryBlocked, other = "ollama", "llamacpp", "lmstudio"
	peerRecord := recordIn(phase)
	bystander := recordIn("failed")
	bystander.Snapshot.Engine = ordinaryBlocked
	parent, ok := opStore(t, peerRecord, bystander)
	if !ok {
		return
	}
	desired := fmt.Appendf(nil, `{"engines":{"ollama":%t}}`, on)
	if err := enginecoord.Update(parent, enginecoord.DesiredState, func([]byte) ([]byte, error) { return desired, nil }); err != nil {
		t.Fatal("save the fixture's desired engine state")
	}

	fm := newFakeBrokerManager(t, parent, 11002)
	b := fm.broker
	b.ollamaPortReady = make(chan struct{})
	b.lmstudioPortReady = make(chan struct{})
	b.markOllamaPortReady()
	b.markLMStudioPortReady()
	b.engineConfigMu.Lock()
	// This broker left Ollama out while it was managed-blocked. The peer
	// replaced that journal record with a configure record before this pass.
	b.blockManagedJournalLocked(engine)
	b.settingsRecoveryBlocked = map[string]bool{ordinaryBlocked: true}
	b.restoreLeftOut = map[string]bool{engine: true, other: true}
	b.engineConfigMu.Unlock()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered, allow := make(chan struct{}, 1), make(chan struct{})
	otherRestored := make(chan struct{}, 1)
	var contended, proceed chan struct{}
	if contend {
		contended, proceed = make(chan struct{}), make(chan struct{})
		b.testBeforeManagedHandoff = func(string) {
			close(contended)
			select {
			case <-proceed:
			case <-ctx.Done():
			}
		}
	}
	var restored, starts, bystanderCalls atomic.Int32
	fm.mu.Lock()
	fm.onNotify = func(method string, raw json.RawMessage) {
		if method != restoreEnabledEnginesMethod {
			return
		}
		var req settings.RestoreEnabled
		if json.Unmarshal(raw, &req) != nil || len(req.ExcludedEngines) != len(managedSettingsEngines)-1 {
			t.Error("deferred restore did not target exactly one engine")
			return
		}
		switch {
		case !slices.Contains(req.ExcludedEngines, other):
			select {
			case otherRestored <- struct{}{}:
			default:
				t.Error("duplicate restore of the other engine")
			}
		case !slices.Contains(req.ExcludedEngines, engine):
			restored.Add(1)
			// The fixture manager, like the real manager, consults its saved
			// choice. The broker must not turn a restore into a start request.
			raw, err := enginecoord.Read(parent, enginecoord.DesiredState)
			var state struct{ Engines map[string]bool }
			if err != nil || json.Unmarshal(raw, &state) != nil {
				t.Error("fixture manager could not read desired state")
				return
			}
			if state.Engines[engine] {
				starts.Add(1)
			}
		default:
			t.Error("refreshed an engine with no pending restore")
		}
	}
	fm.mu.Unlock()

	failure := ""
	if !succeeds {
		failure = "fixture configure failed"
	}
	fm.setHandler(func(_ context.Context, method string, raw json.RawMessage) (any, *RPCError) {
		switch method {
		case "worker/health":
			return nil, nil
		case "engine:configure-launch":
			var cfg settings.Configure
			if json.Unmarshal(raw, &cfg) != nil || cfg.Resume {
				t.Error("recovery did not configure with resume disabled")
			}
			if cfg.Engine != engine {
				bystanderCalls.Add(1)
				return nil, &RPCError{Code: -32000, Message: "no handoff"}
			}
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-allow:
			case <-ctx.Done():
				return nil, &RPCError{Code: -32000, Message: "fixture timed out"}
			}
			req := settings.Request{Engine: engine, RequestID: cfg.OperationID}
			if _, err := fm.relay("admit-attempt", req, ""); err != "" {
				t.Errorf("handoff recovery admission: %s", err)
			} else if _, err := fm.relay("settle-attempt", req, failure); err != "" {
				t.Errorf("handoff recovery settlement: %s", err)
			}
			return fm.defaultLaunch(engine, cfg.Settings.ServerPort, cfg.Settings.LaunchText, true), nil
		default:
			t.Errorf("unexpected worker call %s", method)
			return nil, &RPCError{Code: -32000, Message: "unexpected worker call"}
		}
	})
	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		b.refreshManagedJournalRecoveries(ctx)
	}()
	defer func() {
		cancel()
		select {
		case <-refreshDone:
		case <-time.After(5 * time.Second):
			t.Error("refresh did not exit")
		}
	}()
	if contend {
		select {
		case <-contended:
		case <-ctx.Done():
			t.Fatal("managed recovery did not hand off")
		}
		op := b.portOperation(engine)
		op.mu.Lock()
		close(proceed)
		joined := make(chan struct{})
		go func() { b.managedHandoffWork.Wait(); close(joined) }()
		select {
		case <-otherRestored:
		case <-ctx.Done():
			op.mu.Unlock()
			t.Fatal("waiting for the port operation prevented refresh of the other engine")
		}
		select {
		case <-joined:
			op.mu.Unlock()
			t.Fatal("handoff dropped configure recovery with the port operation held")
		case <-entered:
			op.mu.Unlock()
			t.Fatal("configure ran without owning the port operation")
		case <-time.After(100 * time.Millisecond):
			op.mu.Unlock()
		}
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("refresh did not try configure recovery after handoff")
	}
	if !contend {
		select {
		case <-otherRestored:
		case <-ctx.Done():
			t.Fatal("handoff recovery prevented refresh of the other engine")
		}
	}
	close(allow)
	// Both successful dispatch and a failed recovery's final refusal clear
	// the pending restore. Wait for that observable result, not elapsed time.
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		b.engineConfigMu.Lock()
		pending := b.restoreLeftOut[engine]
		b.engineConfigMu.Unlock()
		if !pending {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("handoff left the original restore pending")
		case <-tick.C:
		}
	}
	select {
	case <-refreshDone:
	case <-ctx.Done():
		t.Fatal("refresh did not finish after configure recovery")
	}
	b.refreshManagedJournalRecoveries(ctx)
	if _, rpcErr, err := fm.worker.Call(ctx, "worker/health", nil); rpcErr != nil || err != nil {
		t.Fatal("could not fence deferred restore notifications")
	}
	if fm.configureCalls.Load() != 1 || bystanderCalls.Load() != 0 {
		t.Errorf("configure calls=%d, calls without handoff=%d; want 1 and 0", fm.configureCalls.Load(), bystanderCalls.Load())
	}
	b.engineConfigMu.Lock()
	managed, normal := b.settingsManagedBlocked[engine], b.settingsRecoveryBlocked[engine]
	b.engineConfigMu.Unlock()
	if managed || normal == succeeds {
		t.Errorf("managed block=%v, ordinary block=%v after recovery success=%v", managed, normal, succeeds)
	}
	wantRestores, wantStarts := int32(0), int32(0)
	if succeeds {
		wantRestores = 1
		if on {
			wantStarts = 1
		}
	}
	if restored.Load() != wantRestores || starts.Load() != wantStarts {
		t.Errorf("restores=%d starts=%d; want %d and %d", restored.Load(), starts.Load(), wantRestores, wantStarts)
	}
	requireWorld(t, parent, settledFrom(phase, failure), bystander)
	if after, err := enginecoord.Read(parent, enginecoord.DesiredState); err != nil || string(after) != string(desired) {
		t.Error("recovery changed the saved on/off choice")
	}
}

func TestManagedJournalHandoffJoinsOnShutdown(t *testing.T) {
	const engine = "ollama"
	parent, ok := opStore(t, recordIn("applying"))
	if !ok {
		return
	}
	fm := newFakeBrokerManager(t, parent, 11002)
	b := fm.broker
	stop := make(chan struct{})
	b.stopping = stop
	b.ollamaPortReady, b.lmstudioPortReady = make(chan struct{}), make(chan struct{})
	b.markOllamaPortReady()
	b.markLMStudioPortReady()
	b.engineConfigMu.Lock()
	b.blockManagedJournalLocked(engine)
	b.restoreLeftOut = map[string]bool{engine: true}
	b.engineConfigMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	op := b.portOperation(engine)
	held := make(chan struct{})
	b.testBeforeManagedHandoff = func(string) {
		op.mu.Lock()
		close(held)
	}
	b.refreshManagedJournalRecoveries(ctx)
	select {
	case <-held:
		defer op.mu.Unlock()
	case <-ctx.Done():
		t.Fatal("handoff did not reach the contended operation")
	}
	joined := make(chan struct{})
	go func() { b.managedHandoffWork.Wait(); close(joined) }()
	select {
	case <-joined:
		t.Fatal("handoff did not wait for the contended operation")
	case <-time.After(100 * time.Millisecond):
	}
	close(stop)
	select {
	case <-joined:
	case <-ctx.Done():
		t.Fatal("shutdown did not join the waiting handoff")
	}
	b.engineConfigMu.Lock()
	active, pending := b.managedRecoveryActive[engine], b.restoreLeftOut[engine]
	b.engineConfigMu.Unlock()
	if active || !pending || fm.configureCalls.Load() != 0 {
		t.Error("canceled handoff did not release ownership or touched the pending restore")
	}
}

func untaggedManagedDocument(phase string) string {
	doc := strings.Replace(managedDocument, `,"managed":{"from":11001,"to":11003}`, "", 1)
	return strings.Replace(doc, `"phase":"applying"`, `"phase":"`+phase+`"`, 1)
}
