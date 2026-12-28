// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	settings "nvpair-shared/enginesettings"
)

type blockedSettingsSink struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	frames  chan []byte
}

func (s *blockedSettingsSink) Read([]byte) (int, error) { return 0, io.EOF }
func (s *blockedSettingsSink) Write(frame []byte) (int, error) {
	s.once.Do(func() { close(s.entered); <-s.release })
	s.frames <- append([]byte(nil), frame...)
	return len(frame), nil
}

func TestSettingsPublicationWaitsForFirstObservation(t *testing.T) {
	b := &Broker{settingsPublishing: true} // capture the queue without starting its sender
	b.engineConfigMu.Lock()
	defer b.engineConfigMu.Unlock()
	journal := &engineSettingsRecord{Snapshot: settings.Snapshot{Engine: "ollama", Revision: 1, Phase: "applied"}}
	if b.storeJournalRecordLocked("ollama", journal, 0) {
		t.Fatal("first journal entry requested publication")
	}
	journal.Snapshot.Revision++
	b.storeJournalRecordLocked("ollama", journal, b.engineSettingsGenLocked("ollama"))
	if !b.storeCachedSettingsLocked("lmstudio", &engineSettingsRecord{Snapshot: settings.Snapshot{Engine: "lmstudio", Revision: 1}}) {
		t.Fatal("other projection not accepted")
	}
	b.queueSettingsPublicationLocked(true)
	if got := b.settingsPublication.all; len(got) != 1 || got[0].Engine != "lmstudio" {
		t.Error("another engine published an unobserved journal entry")
	}
	if !b.storeCachedSettingsLocked("ollama", journal) {
		t.Fatal("first observation not accepted")
	}
	b.queueSettingsPublicationLocked(true)
	if got := b.settingsPublication.all; len(got) != 2 || got[0].Engine != "ollama" || got[0].Sequence != 1 {
		t.Error("first observed entry was not published at sequence one")
	}
}

func TestEngineManagerReplacementDuringSettingsPublication(t *testing.T) {
	h := newSettingsHarness(t)
	b := h.b
	b.ollamaPortReady, b.lmstudioPortReady = make(chan struct{}), make(chan struct{})
	close(b.ollamaPortReady)
	close(b.lmstudioPortReady)
	sink := &blockedSettingsSink{entered: make(chan struct{}), release: make(chan struct{}), frames: make(chan []byte, 10)}
	b.codec = NewCodec(sink)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); b.refreshEngineSettings(ctx) }()
	var release sync.Once
	defer func() { release.Do(func() { close(sink.release) }); cancel(); <-done }()
	select {
	case <-sink.entered:
	case <-time.After(time.Second):
		t.Fatal("initial projection not queued")
	}

	// Keep launch facts unchanged across replacement, but observe the new
	// pipe independently. The original publication is still blocked at its
	// desktop sink while the replacement is reconciled.
	old := b.getEngineMgr()
	replacement, reader := newTestRPCWorkerPipe(t)
	reads := make(chan struct{}, 4)
	projections := make(chan *Message, 1)
	go func() {
		for {
			m, err := reader.Read()
			if err != nil {
				return
			}
			if m.Method == "engine:get-launch" {
				raw, rpcErr, err := old.Call(ctx, m.Method, m.Params)
				if err != nil || rpcErr != nil {
					return
				}
				_ = reader.Respond(m.ID, raw)
				reads <- struct{}{}
			} else if m.Method == "engine:settings-projection" {
				projections <- m
			}
		}
	}()
	b.setEngineMgr(replacement)
	for range 4 {
		select {
		case <-reads:
		case <-time.After(time.Second):
			t.Fatal("replacement was not reconciled")
		}
	}
	release.Do(func() { close(sink.release) })
	select {
	case m := <-projections:
		var rows []settings.Snapshot
		if json.Unmarshal(m.Params, &rows) != nil || len(rows) != 4 {
			t.Fatal("replacement missed full projection")
		}
		select {
		case initial := <-h.notifications:
			if string(initial.Params) != string(m.Params) {
				t.Fatal("replacement changed projection sequence")
			}
		case <-time.After(time.Second):
			t.Fatal("missing initial projection")
		}
	case <-time.After(time.Second):
		t.Fatal("old worker receipt suppressed replacement projection")
	}
}

func TestSettingsProjectionBackpressureDoesNotHoldApplyMutex(t *testing.T) {
	sink := &blockedSettingsSink{entered: make(chan struct{}), release: make(chan struct{}), frames: make(chan []byte, 10)}
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(sink.release) })
	b := &Broker{engineSettings: map[string]*engineSettingsRecord{
		"ollama": {Snapshot: settings.Snapshot{Engine: "ollama", Epoch: "fixture"}},
	}}
	b.setEngineMgr(&rpcWorker{peer: NewPeer(NewCodec(sink))})
	captured := make(chan struct{})
	go func() {
		b.settingsApplyMu.Lock()
		b.engineConfigMu.Lock()
		b.queueSettingsPublicationLocked(true)
		b.engineConfigMu.Unlock()
		b.settingsApplyMu.Unlock()
		close(captured)
	}()
	select {
	case <-sink.entered:
	case <-time.After(time.Second):
		t.Fatal("worker projection did not block")
	}
	if !b.settingsApplyMu.TryLock() {
		t.Fatal("worker Notify retained Apply mutex")
	}
	b.settingsApplyMu.Unlock()
	<-captured
	// The shared worker's writer is backpressured, so validation fails safely,
	// but another engine can enter and leave Apply without waiting on Notify.
	done := make(chan error, 1)
	go func() {
		_, err := b.applyEngineSettingsWithinBudget(context.Background(), settings.Request{Engine: "lmstudio", RequestID: "other"}, "", settingsApplyTiming{total: 200 * time.Millisecond, execution: 100 * time.Millisecond, cleanup: 50 * time.Millisecond})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("blocked validation succeeded")
		}
	case <-time.After(200 * time.Millisecond * 14 / 12):
		t.Fatal("worker Notify blocked another Apply")
	}
	b.engineConfigMu.Lock()
	b.queueSettingsPublicationLocked(true)
	b.engineConfigMu.Unlock()
	releaseOnce.Do(func() { close(sink.release) })
	var previous uint64
	for count := 0; count < 2; count++ {
		select {
		case frame := <-sink.frames:
			var msg struct {
				Method string              `json:"method"`
				Params []settings.Snapshot `json:"params"`
			}
			if err := json.Unmarshal(frame, &msg); err != nil {
				t.Fatal(err)
			}
			if msg.Method != "engine:settings-projection" || len(msg.Params) != 1 || msg.Params[0].Sequence <= previous {
				t.Fatal("worker projections out of order")
			}
			previous = msg.Params[0].Sequence
		case <-time.After(time.Second):
			t.Fatal("worker projection did not resume")
		}
	}
}

func TestSettingsPublicationBackpressureDoesNotHoldApplyMutex(t *testing.T) {
	h := newSettingsHarness(t)
	_ = h.request(t)
	other := settings.Request{Engine: "lmstudio", RequestID: settingsID()}
	snapshot, err := h.b.getEngineSettings(context.Background(), other, "")
	if err != nil {
		t.Fatal(err)
	}
	other.Settings, other.ExpectedRevision = snapshot.Settings, snapshot.Revision
	sink := &blockedSettingsSink{entered: make(chan struct{}), release: make(chan struct{}), frames: make(chan []byte, 100)}
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(sink.release) })
	captured := make(chan struct{})
	go func() {
		h.b.settingsApplyMu.Lock()
		h.b.engineConfigMu.Lock()
		h.b.codec = NewCodec(sink)
		h.b.queueSettingsPublicationLocked(true)
		h.b.engineConfigMu.Unlock()
		h.b.settingsApplyMu.Unlock()
		close(captured)
	}()
	select {
	case <-sink.entered:
	case <-time.After(time.Second):
		t.Fatal("notification did not block")
	}
	done := make(chan error, 1)
	go func() { _, err := h.b.applyEngineSettings(context.Background(), other, ""); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked notification retained settingsApplyMu")
	}
	<-captured
	releaseOnce.Do(func() { close(sink.release) })
	// Full projections can coalesce, but each engine must advance, never regress.
	var previous uint64
	for count := 0; count < 2; {
		select {
		case frame := <-sink.frames:
			var msg struct {
				Method string            `json:"method"`
				Params settings.Snapshot `json:"params"`
			}
			if err := json.Unmarshal(frame, &msg); err != nil {
				t.Fatal(err)
			}
			if msg.Method != "engine:settings-changed" || msg.Params.Engine != "lmstudio" {
				continue
			}
			if msg.Params.Sequence <= previous {
				t.Fatal("settings publication arrived out of order")
			}
			previous = msg.Params.Sequence
			count++
		case <-time.After(time.Second):
			t.Fatal("queued publication did not arrive")
		}
	}
	// Verify the worker's full projections as well as desktop notifications.
	// The same single sender must not let a later sequence overtake a blocked one.
	previous = 0
	for {
		select {
		case msg := <-h.notifications:
			if msg.Method != "engine:settings-projection" {
				continue
			}
			var snapshots []settings.Snapshot
			if err := json.Unmarshal(msg.Params, &snapshots); err != nil {
				t.Fatal(err)
			}
			for _, projected := range snapshots {
				if projected.Engine != "lmstudio" {
					continue
				}
				if projected.Sequence <= previous {
					t.Fatal("worker projections arrived out of order")
				}
				previous = projected.Sequence
				if projected.RequestID == other.RequestID && projected.Phase == "succeeded" {
					return
				}
			}
		case <-time.After(time.Second):
			t.Fatal("final worker projection did not arrive")
		}
	}
}
