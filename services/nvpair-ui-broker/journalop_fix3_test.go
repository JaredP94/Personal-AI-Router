// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	settings "nvpair-shared/enginesettings"
)

const applyingReason = "Settings are being applied."

// publicationCapture records what desktop and engine manager are told. A nil
// entry on either channel is the marker that drain sends.
type publicationCapture struct {
	t       *testing.T
	fm      *fakeBrokerManager
	desktop chan *settings.Snapshot
	engine  chan []settings.Snapshot
}

func capturePublications(t *testing.T, fm *fakeBrokerManager) *publicationCapture {
	t.Helper()
	c := &publicationCapture{
		t:       t,
		fm:      fm,
		desktop: make(chan *settings.Snapshot, 256),
		engine:  make(chan []settings.Snapshot, 256),
	}
	r, w := io.Pipe()
	done := make(chan struct{})
	reader := NewCodec(pipeRW{r, w})
	go func() {
		defer close(done)
		for {
			msg, err := reader.Read()
			if err != nil {
				return
			}
			switch msg.Method {
			case "test:marker":
				c.desktop <- nil
			case "engine:settings-changed":
				var s settings.Snapshot
				if err := json.Unmarshal(msg.Params, &s); err != nil {
					t.Errorf("desktop snapshot: %v", err)
					continue
				}
				c.desktop <- &s
			}
		}
	}()
	t.Cleanup(func() {
		_ = w.Close()
		_ = r.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("desktop reader did not stop")
		}
	})
	fm.broker.engineConfigMu.Lock()
	fm.broker.codec = NewCodec(pipeRW{r, w})
	fm.broker.engineConfigMu.Unlock()
	fm.mu.Lock()
	prev := fm.onNotify
	fm.onNotify = func(method string, params json.RawMessage) {
		if prev != nil {
			prev(method, params)
		}
		switch method {
		case "test:marker":
			c.engine <- nil
		case "engine:settings-projection":
			var all []settings.Snapshot
			if err := json.Unmarshal(params, &all); err != nil {
				t.Errorf("projection: %v", err)
				return
			}
			c.engine <- all
		}
	}
	fm.mu.Unlock()
	return c
}

// drain waits for the publisher to go idle, sends a marker on both channels and
// returns everything that arrived before it.
func (c *publicationCapture) drain() (desktop []settings.Snapshot, projections [][]settings.Snapshot) {
	c.t.Helper()
	b := c.fm.broker
	deadline := time.Now().Add(5 * time.Second)
	for {
		b.engineConfigMu.Lock()
		idle := !b.settingsPublishing && b.settingsPublication == nil
		codec := b.codec
		b.engineConfigMu.Unlock()
		if idle {
			if err := codec.Notify("test:marker", nil); err != nil {
				c.t.Fatalf("desktop marker: %v", err)
			}
			break
		}
		if time.Now().After(deadline) {
			c.t.Fatal("publisher did not go idle")
		}
		time.Sleep(time.Millisecond)
	}
	if err := c.fm.worker.Notify("test:marker", nil); err != nil {
		c.t.Fatalf("engine marker: %v", err)
	}
	timeout := time.After(5 * time.Second)
	for {
		select {
		case s := <-c.desktop:
			if s != nil {
				desktop = append(desktop, *s)
				continue
			}
		case <-timeout:
			c.t.Fatal("desktop marker did not arrive")
		}
		break
	}
	for {
		select {
		case all := <-c.engine:
			if all != nil {
				projections = append(projections, all)
				continue
			}
		case <-timeout:
			c.t.Fatal("engine marker did not arrive")
		}
		break
	}
	return desktop, projections
}

func (c *publicationCapture) requireNone(label string) {
	c.t.Helper()
	desktop, projections := c.drain()
	if len(desktop) != 0 || len(projections) != 0 {
		c.t.Fatalf("%s: expected no publication, got desktop=%d engine=%d", label, len(desktop), len(projections))
	}
}

// requireOne requires exactly one publication to both receivers and returns it
// by engine.
func (c *publicationCapture) requireOne(label string) map[string]settings.Snapshot {
	c.t.Helper()
	desktop, projections := c.drain()
	if len(projections) != 1 || len(desktop) != len(projections[0]) {
		c.t.Fatalf("%s: expected one publication, got desktop=%d engine=%d", label, len(desktop), len(projections))
	}
	byEngine := make(map[string]settings.Snapshot, len(desktop))
	for _, s := range projections[0] {
		byEngine[s.Engine] = s
	}
	for _, s := range desktop {
		if byEngine[s.Engine] != s {
			c.t.Fatalf("%s: desktop and engine manager differ for %s", label, s.Engine)
		}
	}
	return byEngine
}

// refreshOnce runs the real refreshEngineSettingsOp until one whole pass is
// done: the first launch query of the second pass proves that.
func refreshOnce(t *testing.T, fm *fakeBrokerManager) {
	t.Helper()
	b := fm.broker
	if b.ollamaPortReady == nil {
		b.ollamaPortReady = make(chan struct{})
		b.lmstudioPortReady = make(chan struct{})
		close(b.ollamaPortReady)
		close(b.lmstudioPortReady)
	}
	want := fm.getLaunchCalls.Load() + int32(len(managedSettingsEngines)) + 1
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.refreshEngineSettingsOp(ctx)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for fm.getLaunchCalls.Load() < want && time.Now().Before(deadline) {
		b.wakeEngineRefresh("")
		time.Sleep(time.Millisecond)
	}
	got := fm.getLaunchCalls.Load()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("refreshEngineSettingsOp did not stop")
	}
	if got < want {
		t.Fatalf("refresh pass did not finish: %d launch queries, want %d", got, want)
	}
}

var publicationPorts = map[string]settings.Config{
	"ollama":   {ServerPort: 21101, ProxyPort: 21102},
	"lmstudio": {ServerPort: 21111, ProxyPort: 21112},
	"omlx":     {ServerPort: 21121, ProxyPort: 21122},
	"llamacpp": {ServerPort: 21131, ProxyPort: 21132},
}

func runningLaunch(fm *fakeBrokerManager, engine string) settings.LaunchState {
	ls := fm.defaultLaunch(engine, publicationPorts[engine].ServerPort, "saved", true)
	ls.Running = true
	ls.Adopted = true
	ls.Format = "argv"
	return ls
}

func runningHandler(fm *fakeBrokerManager) func(context.Context, string, json.RawMessage) (any, *RPCError) {
	return func(_ context.Context, method string, params json.RawMessage) (any, *RPCError) {
		if method != "engine:get-launch" {
			return nil, &RPCError{Code: -32000, Message: "unexpected: " + method}
		}
		var p struct {
			Engine string `json:"engine"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &RPCError{Code: -32000, Message: err.Error()}
		}
		return runningLaunch(fm, p.Engine), nil
	}
}

func publicationRecord(engine string) *engineSettingsRecord {
	r := seeded()
	r.Snapshot.Engine = engine
	r.Snapshot.Revision, r.Snapshot.AppliedRevision, r.Snapshot.Phase = 1, 1, "idle"
	r.Snapshot.Settings = publicationPorts[engine]
	r.Snapshot.Settings.LaunchText = "saved"
	r.Previous = r.Snapshot.Settings
	r.Explicit = true
	return r
}

// publicationFixture has a clean record and a ready proxy for all four engines.
func publicationFixture(t *testing.T, ollama *engineSettingsRecord) (string, *fakeBrokerManager, bool) {
	t.Helper()
	parent, supported := opStore(t, ollama)
	if !supported {
		return "", nil, false
	}
	for _, engine := range managedSettingsEngines {
		if engine == "ollama" {
			continue
		}
		record := publicationRecord(engine)
		// The bystander's receipt must survive.
		if existing := readJournal(t, parent)[engine]; existing != nil {
			record.Receipts = existing.Receipts
		}
		writeRecordForTest(t, parent, record)
	}
	fm := newFakeBrokerManager(t, parent, publicationPorts["ollama"].ProxyPort)
	for _, engine := range managedSettingsEngines {
		if engine != "ollama" {
			attachProxyForEngine(t, fm.broker, engine, publicationPorts[engine].ProxyPort)
		}
	}
	fm.setHandler(runningHandler(fm))
	return parent, fm, true
}

// changeLaunchText is another PAIR process editing only the launch text.
func changeLaunchText(t *testing.T, parent, engine, text string) uint64 {
	t.Helper()
	rec := readJournal(t, parent)[engine]
	rec.Snapshot.Revision++
	rec.Snapshot.AppliedRevision = rec.Snapshot.Revision
	rec.Snapshot.Settings.LaunchText = text
	rec.Previous = rec.Snapshot.Settings
	writeRecordForTest(t, parent, rec)
	return rec.Snapshot.Revision
}

func cachedSnapshot(t *testing.T, b *Broker, engine string) settings.Snapshot {
	t.Helper()
	b.engineConfigMu.Lock()
	defer b.engineConfigMu.Unlock()
	rec := b.engineSettings[engine]
	if rec == nil {
		t.Fatalf("no cached entry for %s", engine)
		return settings.Snapshot{}
	}
	return rec.Snapshot
}

func requireObservedFacts(t *testing.T, label, engine string, s settings.Snapshot) {
	t.Helper()
	want := publicationPorts[engine]
	if !s.Running || !s.Adopted || s.Format != "argv" || s.EffectiveServerPort != want.ServerPort || s.EffectiveProxyPort != want.ProxyPort {
		t.Fatalf("%s: %s lost observed facts: running=%v adopted=%v format=%q server=%d proxy=%d", label, engine, s.Running, s.Adopted, s.Format, s.EffectiveServerPort, s.EffectiveProxyPort)
	}
}

func TestJournalOpN1ForeignChangeIsPublished(t *testing.T) {
	ollama := publicationRecord("ollama")
	req := settings.Request{Engine: "ollama", ExpectedRevision: 1, RequestID: "req-n1", Settings: ollama.Snapshot.Settings}
	sum := sha256.Sum256(settingsJSON(struct {
		Caller  string
		Request settings.Request
	}{"", req}))
	ollama.Receipts[req.RequestID] = settingsReceipt{Hash: hex.EncodeToString(sum[:]), Revision: 1, Phase: "succeeded"}

	actions := map[string]func(*testing.T, *fakeBrokerManager){
		"prepare-start": func(t *testing.T, fm *fakeBrokerManager) {
			if _, err := fm.broker.prepareEngineStartOp(context.Background(), "ollama", ""); err != nil {
				t.Fatalf("prepare-start: %v", err)
			}
		},
		"known-request": func(t *testing.T, fm *fakeBrokerManager) {
			if _, err := fm.broker.applyEngineSettingsOp(context.Background(), req, ""); err != nil {
				t.Fatalf("known request: %v", err)
			}
		},
		"recover": func(t *testing.T, fm *fakeBrokerManager) {
			if excluded := fm.broker.recoverEngineSettingsOp(); len(excluded) != 0 {
				t.Fatalf("recovery excluded %v", excluded)
			}
		},
	}
	for _, name := range []string{"prepare-start", "known-request", "recover"} {
		t.Run(name, func(t *testing.T) {
			parent, fm, ok := publicationFixture(t, cloneSettingsRecord(ollama))
			if !ok {
				return
			}
			capture := capturePublications(t, fm)
			refreshOnce(t, fm)
			capture.drain()

			actions[name](t, fm)
			refreshOnce(t, fm)
			capture.requireNone("without a foreign change")

			before := cachedSnapshot(t, fm.broker, "ollama")
			revision := changeLaunchText(t, parent, "ollama", "foreign")
			actions[name](t, fm)
			refreshOnce(t, fm)
			got := capture.requireOne("foreign change")["ollama"]
			if got.Revision != revision || got.Settings.LaunchText != "foreign" {
				t.Fatalf("published revision=%d text=%q, want revision=%d", got.Revision, got.Settings.LaunchText, revision)
			}
			if got.Sequence != before.Sequence+1 {
				t.Fatalf("sequence=%d, want %d", got.Sequence, before.Sequence+1)
			}
			requireObservedFacts(t, "publication", "ollama", got)
		})
	}

	t.Run("recover-two-engines-one-publication", func(t *testing.T) {
		parent, fm, ok := publicationFixture(t, cloneSettingsRecord(ollama))
		if !ok {
			return
		}
		capture := capturePublications(t, fm)
		refreshOnce(t, fm)
		capture.drain()

		engines := []string{"ollama", "lmstudio"}
		before := make(map[string]uint64, len(engines))
		revisions := make(map[string]uint64, len(engines))
		for _, engine := range engines {
			before[engine] = cachedSnapshot(t, fm.broker, engine).Sequence
			revisions[engine] = changeLaunchText(t, parent, engine, "foreign")
		}
		actions["recover"](t, fm)
		got := capture.requireOne("recovery of two changed engines")
		for _, engine := range engines {
			if got[engine].Revision != revisions[engine] || got[engine].Sequence != before[engine]+1 {
				t.Fatalf("%s: revision=%d sequence=%d, want revision=%d sequence=%d", engine, got[engine].Revision, got[engine].Sequence, revisions[engine], before[engine]+1)
			}
			requireObservedFacts(t, "publication", engine, got[engine])
		}
	})

	t.Run("first-entry-is-published-by-the-next-refresh", func(t *testing.T) {
		rec := publicationRecord("ollama")
		rec.Snapshot.EffectiveProxyPort = publicationPorts["ollama"].ProxyPort
		parent, fm, ok := publicationFixture(t, rec)
		if !ok {
			return
		}
		capture := capturePublications(t, fm)
		// The launch facts add nothing to the journal record.
		handler := runningHandler(fm)
		fm.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
			result, rpcErr := handler(ctx, method, params)
			if ls, isLaunch := result.(settings.LaunchState); isLaunch && ls.Engine == "ollama" {
				return settings.LaunchState{Engine: "ollama"}, nil
			}
			return result, rpcErr
		})
		// The other engines are already known, so they cannot cause the publication.
		refreshOnce(t, fm)
		capture.drain()
		raw := readJournal(t, parent)["ollama"]
		fm.broker.engineConfigMu.Lock()
		delete(fm.broker.engineSettings, "ollama")
		fm.broker.storeCachedSettingsIfUnchangedLocked("ollama", raw, fm.broker.engineSettingsGenLocked("ollama"))
		fm.broker.engineConfigMu.Unlock()
		capture.requireNone("first entry without observed facts")

		refreshOnce(t, fm)
		got := capture.requireOne("first refresh")["ollama"]
		if got.Sequence == 0 {
			t.Fatal("first entry published without a sequence")
		}
	})
}

func TestJournalOpN2BothLaunchCallsFailKeepFacts(t *testing.T) {
	const freshProxyPort = 21199
	requireKept := func(t *testing.T, label, phase string, s settings.Snapshot) {
		t.Helper()
		want := publicationPorts["ollama"]
		if !s.Running || !s.Adopted || s.Format != "argv" || s.EffectiveServerPort != want.ServerPort {
			t.Fatalf("%s wiped launch facts: running=%v adopted=%v format=%q server=%d", label, s.Running, s.Adopted, s.Format, s.EffectiveServerPort)
		}
		if s.EffectiveProxyPort != freshProxyPort || s.Phase != phase {
			t.Fatalf("%s: proxy=%d phase=%q, want proxy=%d phase=%q", label, s.EffectiveProxyPort, s.Phase, freshProxyPort, phase)
		}
	}
	// failingHandler lets launch queries succeed until configure-launch is called.
	failingHandler := func(fm *fakeBrokerManager, configure func(settings.Configure)) {
		running := runningHandler(fm)
		failed := make(chan struct{})
		var once sync.Once
		fm.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
			switch method {
			case "engine:configure-launch":
				var cfg settings.Configure
				if err := json.Unmarshal(params, &cfg); err != nil {
					return nil, &RPCError{Code: -32000, Message: err.Error()}
				}
				fm.proxy.proc.readyMu.Lock()
				fm.proxy.proc.port = freshProxyPort
				fm.proxy.proc.readyMu.Unlock()
				once.Do(func() { close(failed) })
				configure(cfg)
				return nil, &RPCError{Code: -32000, Message: "configure failed"}
			case "engine:configured-ports":
				return map[string]any{"engines": []map[string]any{}}, nil
			case "engine:preview-launch":
				var req settings.Request
				if err := json.Unmarshal(params, &req); err != nil {
					return nil, &RPCError{Code: -32000, Message: err.Error()}
				}
				return settings.Preview{Settings: req.Settings, Revision: req.ExpectedRevision, Errors: map[string]string{}}, nil
			}
			select {
			case <-failed:
				return nil, &RPCError{Code: -32000, Message: "get-launch failed"}
			default:
				return running(ctx, method, params)
			}
		})
	}

	t.Run("apply", func(t *testing.T) {
		_, fm, ok := publicationFixture(t, publicationRecord("ollama"))
		if !ok {
			return
		}
		capture := capturePublications(t, fm)
		refreshOnce(t, fm)
		capture.drain()
		failingHandler(fm, func(settings.Configure) {})

		next := publicationPorts["ollama"]
		next.LaunchText = "next"
		if _, err := fm.broker.applyEngineSettingsOp(context.Background(), settings.Request{
			Engine: "ollama", ExpectedRevision: 1, RequestID: "req-n2", Settings: next,
		}, ""); err != nil {
			t.Fatalf("apply: %v", err)
		}
		requireKept(t, "cache", "failed", cachedSnapshot(t, fm.broker, "ollama"))
		_, projections := capture.drain()
		if len(projections) == 0 {
			t.Fatal("apply published nothing")
		}
		for _, s := range projections[len(projections)-1] {
			if s.Engine == "ollama" {
				requireKept(t, "publication", "failed", s)
			}
		}
	})

	t.Run("recovery", func(t *testing.T) {
		rec := publicationRecord("ollama")
		rec.Snapshot.Revision, rec.Snapshot.Phase = 2, "applying"
		rec.Snapshot.RequestID = "req-n2"
		rec.Attempt = "dead-attempt"
		rec.Receipts["req-n2"] = settingsReceipt{Hash: "h", Revision: 2, Phase: "applying"}
		_, fm, ok := publicationFixture(t, rec)
		if !ok {
			return
		}
		capture := capturePublications(t, fm)
		refreshOnce(t, fm)
		capture.drain()
		failingHandler(fm, func(cfg settings.Configure) {
			relay := settings.Request{Engine: cfg.Engine, RequestID: cfg.OperationID}
			if _, errMsg := fm.relay("admit-attempt", relay, ""); errMsg != "" {
				t.Errorf("admit: %s", errMsg)
			}
			if _, errMsg := fm.relay("settle-attempt", relay, ""); errMsg != "" {
				t.Errorf("settle: %s", errMsg)
			}
		})

		if !fm.broker.recoverEngineSettingsForEngineOp("ollama") {
			t.Fatal("recovery failed")
		}
		requireKept(t, "cache", "succeeded", cachedSnapshot(t, fm.broker, "ollama"))
		_, projections := capture.drain()
		if len(projections) == 0 {
			t.Fatal("recovery published nothing")
		}
		for _, s := range projections[len(projections)-1] {
			if s.Engine == "ollama" {
				requireKept(t, "publication", "succeeded", s)
			}
		}
	})
}

func TestJournalOpN3ApplyingTextNotCarriedToSettled(t *testing.T) {
	rec := publicationRecord("ollama")
	rec.Snapshot.Revision, rec.Snapshot.Phase = 2, "applying"
	rec.Attempt = "other-attempt"
	parent, fm, ok := publicationFixture(t, rec)
	if !ok {
		return
	}
	capture := capturePublications(t, fm)
	refreshOnce(t, fm)
	capture.drain()
	if got := cachedSnapshot(t, fm.broker, "ollama"); got.Editable || got.Reason != applyingReason {
		t.Fatalf("setup: editable=%v reason=%q", got.Editable, got.Reason)
	}

	settled := readJournal(t, parent)["ollama"]
	settled.Attempt = ""
	settled.Snapshot.Phase = "succeeded"
	settled.Snapshot.AppliedRevision = settled.Snapshot.Revision
	writeRecordForTest(t, parent, settled)
	fm.broker.engineConfigMu.Lock()
	readGen := fm.broker.engineSettingsGenLocked("ollama")
	fm.broker.storeCachedSettingsIfUnchangedLocked("ollama", readJournal(t, parent)["ollama"], readGen)
	fm.broker.engineConfigMu.Unlock()

	got := capture.requireOne("settled record")["ollama"]
	if got.Phase != "succeeded" || got.Reason == applyingReason {
		t.Fatalf("applying text carried over: phase=%q reason=%q", got.Phase, got.Reason)
	}
	requireObservedFacts(t, "settled record", "ollama", got)

	refreshOnce(t, fm)
	got = capture.requireOne("refresh")["ollama"]
	if !got.Editable || got.Reason != "" {
		t.Fatalf("not editable after refresh: editable=%v reason=%q", got.Editable, got.Reason)
	}
}
