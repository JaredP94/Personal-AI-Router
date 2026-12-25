// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

// fakeProxy attaches a ready proxyProcess over an in-memory codec and counts
// every port-write RPC received from the broker.
type fakeProxy struct {
	proc       *proxyProcess
	portWrites atomic.Int32
	lastPort   atomic.Int32
	done       chan struct{}
	closeOnce  sync.Once
	writers    []*io.PipeWriter
	readers    []*io.PipeReader
}

type pipeRW struct {
	*io.PipeReader
	*io.PipeWriter
}

func newFakeProxy(t *testing.T, name string, port int) *fakeProxy {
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
				var p struct {
					Port int `json:"port"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				fp.portWrites.Add(1)
				if p.Port > 0 {
					fp.lastPort.Store(int32(p.Port))
					fp.proc.readyMu.Lock()
					fp.proc.port = p.Port
					fp.proc.readyMu.Unlock()
				}
				_ = proxyCodec.Respond(msg.ID, map[string]int{"port": p.Port})
				continue
			}
			_ = proxyCodec.Respond(msg.ID, map[string]bool{"ok": true})
		}
	}()
	t.Cleanup(fp.Close)
	return fp
}

func (fp *fakeProxy) Close() {
	fp.closeOnce.Do(func() {
		for _, w := range fp.writers {
			_ = w.Close()
		}
		for _, r := range fp.readers {
			_ = r.Close()
		}
		select {
		case <-fp.done:
		case <-time.After(3 * time.Second):
		}
	})
}

type relayReplyMsg struct {
	result json.RawMessage
	errMsg string
}

// fakeBrokerManager connects a Broker to a test-controlled engine manager over
// the real JSON-RPC codec.
type fakeBrokerManager struct {
	t      *testing.T
	broker *Broker
	worker *rpcWorker
	codec  *Codec
	proxy  *fakeProxy

	mu             sync.Mutex
	onCall         func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError)
	onReply        func(id string, result json.RawMessage, errMsg string)
	onNotify       func(method string, params json.RawMessage)
	replyWait      map[string]chan relayReplyMsg
	configureCalls atomic.Int32
	setPortCalls   atomic.Int32
	getLaunchCalls atomic.Int32
	done           chan struct{}
	brokerDone     chan struct{}
	closeOnce      sync.Once
	ctx            context.Context // ends handlers when the fake closes
	cancel         context.CancelFunc
	handlers       sync.WaitGroup
	writers        []*io.PipeWriter
	readers        []*io.PipeReader
}

func newFakeBrokerManager(t *testing.T, journalDir string, proxyPort int) *fakeBrokerManager {
	t.Helper()
	bToMgrR, bToMgrW := io.Pipe()
	mgrToBR, mgrToBW := io.Pipe()
	brokerCodec := NewCodec(pipeRW{mgrToBR, bToMgrW})
	mgrCodec := NewCodec(pipeRW{bToMgrR, mgrToBW})

	b := &Broker{
		nodeID:     "node-1",
		clusterDir: filepath.Join(journalDir, "cluster"),
	}
	fp := newFakeProxy(t, "proxy", proxyPort)
	b.workersMu.Lock()
	b.proxy = fp.proc
	b.workersMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	fm := &fakeBrokerManager{
		t:          t,
		broker:     b,
		codec:      mgrCodec,
		proxy:      fp,
		replyWait:  make(map[string]chan relayReplyMsg),
		done:       make(chan struct{}),
		brokerDone: make(chan struct{}),
		ctx:        ctx,
		cancel:     cancel,
		writers:    []*io.PipeWriter{bToMgrW, mgrToBW},
		readers:    []*io.PipeReader{mgrToBR, bToMgrR},
	}
	w := &rpcWorker{
		name: "engine-manager",
		peer: NewPeer(brokerCodec),
	}
	fm.worker = w
	b.workersMu.Lock()
	b.engineMgr = w
	b.workersMu.Unlock()

	go func() {
		defer close(fm.brokerDone)
		w.peer.Serve(nil, func(method string, params json.RawMessage) {
			b.forwardEngineNotification(method, params)
		})
	}()

	go func() {
		defer close(fm.done)
		for {
			msg, err := mgrCodec.Read()
			if err != nil {
				return
			}
			if msg.IsNotification() {
				fm.mu.Lock()
				notifyHook := fm.onNotify
				fm.mu.Unlock()
				if notifyHook != nil {
					notifyHook(msg.Method, msg.Params)
				}
				if msg.Method == "engine:settings-reply" {
					var reply struct {
						ID     string          `json:"id"`
						Result json.RawMessage `json:"result"`
						Error  string          `json:"error,omitempty"`
					}
					if json.Unmarshal(msg.Params, &reply) == nil {
						fm.mu.Lock()
						hook := fm.onReply
						ch := fm.replyWait[reply.ID]
						delete(fm.replyWait, reply.ID)
						fm.mu.Unlock()
						if hook != nil {
							hook(reply.ID, reply.Result, reply.Error)
						}
						if ch != nil {
							ch <- relayReplyMsg{reply.Result, reply.Error}
						}
					}
				}
				continue
			}
			if msg.IsRequest() {
				fm.handlers.Add(1)
				go func(m *Message) {
					defer fm.handlers.Done()
					switch m.Method {
					case "engine:configure-launch":
						fm.configureCalls.Add(1)
					case "internal:set-port":
						fm.setPortCalls.Add(1)
					case "engine:get-launch":
						fm.getLaunchCalls.Add(1)
					}
					fm.mu.Lock()
					handler := fm.onCall
					fm.mu.Unlock()
					if handler == nil {
						_ = mgrCodec.RespondError(m.ID, -32000, "unexpected call: "+m.Method)
						return
					}
					res, rpcErr := handler(ctx, m.Method, m.Params)
					if rpcErr != nil {
						_ = mgrCodec.RespondError(m.ID, rpcErr.Code, rpcErr.Message)
						return
					}
					_ = mgrCodec.Respond(m.ID, res)
				}(msg)
			}
		}
	}()

	t.Cleanup(fm.Close)
	return fm
}

func (fm *fakeBrokerManager) Close() {
	fm.closeOnce.Do(func() {
		fm.cancel()
		for _, w := range fm.writers {
			_ = w.Close()
		}
		for _, r := range fm.readers {
			_ = r.Close()
		}
		handled := make(chan struct{})
		go func() {
			<-fm.done // no handler starts after the reader ends
			fm.handlers.Wait()
			close(handled)
		}()
		for _, ch := range []chan struct{}{fm.done, fm.brokerDone, handled} {
			select {
			case <-ch:
			case <-time.After(10 * time.Second):
				fm.t.Error("the fake engine manager did not stop")
				return
			}
		}
	})
}

func (fm *fakeBrokerManager) setHandler(fn func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError)) {
	fm.mu.Lock()
	fm.onCall = fn
	fm.mu.Unlock()
}

func (fm *fakeBrokerManager) setReplyHook(fn func(id string, result json.RawMessage, errMsg string)) {
	fm.mu.Lock()
	fm.onReply = fn
	fm.mu.Unlock()
}

func (fm *fakeBrokerManager) relay(method string, req settings.Request, failure string) (json.RawMessage, string) {
	fm.t.Helper()
	id := settingsID()
	ch := make(chan relayReplyMsg, 1)
	fm.mu.Lock()
	fm.replyWait[id] = ch
	fm.mu.Unlock()
	if err := fm.codec.Notify("engine:settings-request", settings.Relay{
		ID:      id,
		Method:  method,
		Request: req,
		Failure: failure,
	}); err != nil {
		return nil, err.Error()
	}
	select {
	case got := <-ch:
		return got.result, got.errMsg
	case <-fm.ctx.Done():
		return nil, "the fake engine manager closed"
	case <-time.After(5 * time.Second):
		// relay runs in handlers, so it must not stop the test goroutine.
		msg := "timeout waiting for relay reply to " + method
		fm.t.Error(msg)
		return nil, msg
	}
}

func (fm *fakeBrokerManager) defaultLaunch(engine string, port int, text string, editable bool) settings.LaunchState {
	return settings.LaunchState{
		Engine:        engine,
		ServerPort:    port,
		EffectivePort: port,
		LaunchText:    text,
		Running:       false,
		Editable:      editable,
		Format:        "shell",
	}
}

func standardApplyHandler(fm *fakeBrokerManager, launch settings.LaunchState, afterAdmit func(settings.Configure) (settings.LaunchState, string, *RPCError)) {
	fm.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
		switch method {
		case "engine:get-launch":
			return launch, nil
		case "engine:configured-ports":
			return map[string]any{"engines": []map[string]any{}}, nil
		case "engine:preview-launch":
			var req settings.Request
			_ = json.Unmarshal(params, &req)
			return settings.Preview{
				Settings: req.Settings,
				Revision: req.ExpectedRevision,
				Restart:  false,
				Errors:   map[string]string{},
			}, nil
		case "engine:configure-launch":
			var cfg settings.Configure
			_ = json.Unmarshal(params, &cfg)
			req := settings.Request{Engine: cfg.Engine, RequestID: cfg.OperationID}
			if _, errMsg := fm.relay("admit-attempt", req, ""); errMsg != "" {
				return nil, &RPCError{Code: -32000, Message: errMsg}
			}
			out, failure, rpcErr := afterAdmit(cfg)
			if failure != "__NO_SETTLE__" {
				_, _ = fm.relay("settle-attempt", req, failure)
			}
			if rpcErr != nil {
				return nil, rpcErr
			}
			return out, nil
		default:
			return nil, &RPCError{Code: -32000, Message: "unexpected: " + method}
		}
	})
}

// awaitOffTest is waitBarrier for any goroutine but the test's own.
func awaitOffTest(t *testing.T, ch <-chan struct{}, label string) error {
	select {
	case <-ch:
		return nil
	case <-t.Context().Done(): // ends before the fakes are closed
		return t.Context().Err()
	case <-time.After(5 * time.Second):
		t.Errorf("timeout waiting for %s", label)
		return fmt.Errorf("timeout waiting for %s", label)
	}
}

func recordOffTest(t *testing.T, parent, engine string) (*engineSettingsRecord, error) {
	view, err := readSettingsJournal(parent)
	if err == nil && view[engine] == nil {
		err = fmt.Errorf("no journal record for %s", engine)
	}
	if err != nil {
		t.Errorf("journal read: %v", err)
		return nil, err
	}
	return view[engine], nil
}

func writeOffTest(t *testing.T, parent string, rec *engineSettingsRecord) error {
	_, err := updateSettingsRecord(parent, rec.Snapshot.Engine, false, func(_ *engineSettingsRecord) (*engineSettingsRecord, error) {
		return rec, nil
	})
	if err != nil {
		t.Errorf("journal write: %v", err)
	}
	return err
}

func waitBarrier(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timeout waiting for %s", label)
	}
}

func TestJournalOpTimeBudget(t *testing.T) {
	minOp := settings.ConfigureBudget + 60*time.Second
	if settings.ArbitratedOperationBudget < minOp {
		t.Fatalf("ArbitratedOperationBudget=%v < ConfigureBudget+60s=%v", settings.ArbitratedOperationBudget, minOp)
	}
	cleanup := 2 * (proxyCallTimeout + portFenceTimeout)
	admission := settings.ApplyBudget - settings.ArbitratedOperationBudget - cleanup
	if admission <= 0 {
		t.Fatalf("no admission headroom left: %v", admission)
	}
}

func TestJournalOpPausedAfterAdmit(t *testing.T) {
	parent, supported := opStore(t)
	if !supported {
		return
	}
	rec := seeded()
	rec.Snapshot.Settings = settings.Config{ServerPort: 18081, ProxyPort: 18082, LaunchText: "old"}
	rec.Previous = rec.Snapshot.Settings
	rec.Snapshot.Revision, rec.Snapshot.AppliedRevision = 1, 1
	rec.Snapshot.Phase = "idle"
	rec.Attempt = ""
	writeRecordForTest(t, parent, rec)

	fmA := newFakeBrokerManager(t, parent, 18082)
	fmB := newFakeBrokerManager(t, parent, 18082)
	// Ensure finishPortOperationWithin would send a port write if called while not admitted.
	fmB.broker.ollamaProxyStartupPort.Store(19999)
	var aHoldsLock atomic.Bool
	fmB.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
		if method == "engine:get-launch" {
			return fmB.defaultLaunch("ollama", 18081, "old", true), nil
		}
		if method == "engine:configure-launch" {
			if aHoldsLock.Load() {
				return nil, &RPCError{Code: -32000, Message: enginecoord.ErrBusy.Error()}
			}
			var cfg settings.Configure
			_ = json.Unmarshal(params, &cfg)
			req := settings.Request{Engine: cfg.Engine, RequestID: cfg.OperationID}
			if _, errMsg := fmB.relay("admit-attempt", req, ""); errMsg != "" {
				return nil, &RPCError{Code: -32000, Message: errMsg}
			}
			_, _ = fmB.relay("settle-attempt", req, "")
			return fmB.defaultLaunch("ollama", 18083, "new", true), nil
		}
		return nil, &RPCError{Code: -32000, Message: "unexpected: " + method}
	})

	admitted := make(chan struct{})
	release := make(chan struct{})
	standardApplyHandler(fmA, fmA.defaultLaunch("ollama", 18081, "old", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
		aHoldsLock.Store(true)
		close(admitted)
		if err := awaitOffTest(t, release, "release A"); err != nil {
			return settings.LaunchState{}, "", &RPCError{Code: -32000, Message: err.Error()}
		}
		aHoldsLock.Store(false)
		return fmA.defaultLaunch("ollama", 18083, "new", true), "", nil
	})

	applyDone := make(chan struct {
		r   settingsReceipt
		err error
	}, 1)
	go func() {
		r, err := fmA.broker.applyEngineSettings(context.Background(), settings.Request{
			Engine:           "ollama",
			ExpectedRevision: 1,
			RequestID:        "req-pause",
			Settings:         settings.Config{ServerPort: 18083, ProxyPort: 18082, LaunchText: "new"},
		}, "")
		applyDone <- struct {
			r   settingsReceipt
			err error
		}{r, err}
	}()

	waitBarrier(t, admitted, "A admitted")
	before := journalOpBytes(t, parent)
	pwBefore := fmB.proxy.portWrites.Load()

	excluded := fmB.broker.recoverEngineSettings()
	if !containsString(excluded, "ollama") {
		t.Fatalf("B recovery did not exclude ollama while A was admitted: %v", excluded)
	}
	requireUnchanged(t, parent, before)
	if fmB.proxy.portWrites.Load() != pwBefore {
		t.Fatal("B recovery wrote proxy port although not admitted")
	}
	if grant, err := fmB.broker.prepareEngineStart(context.Background(), "ollama", ""); err == nil || grant != "" {
		t.Fatalf("B prepare-start granted while A was admitted: grant=%q err=%v", grant, err)
	}
	requireUnchanged(t, parent, before)

	close(release)
	res := <-applyDone
	if res.err != nil || res.r.Phase != "succeeded" {
		t.Fatalf("A apply failed: phase=%q err=%v", res.r.Phase, res.err)
	}

	// Next prepare-start on B sees succeeded and grants.
	grant, err := fmB.broker.prepareEngineStart(context.Background(), "ollama", "")
	if err != nil || grant == "" {
		t.Fatalf("B prepare-start refused after A settled: grant=%q err=%v", grant, err)
	}
}

func TestJournalOpOvertakenBeforeAdmission(t *testing.T) {
	parent, supported := opStore(t)
	if !supported {
		return
	}
	rec := seeded()
	rec.Snapshot.Settings = settings.Config{ServerPort: 18101, ProxyPort: 18102, LaunchText: "old"}
	rec.Previous = rec.Snapshot.Settings
	rec.Snapshot.Revision, rec.Snapshot.AppliedRevision = 1, 1
	rec.Snapshot.Phase = "idle"
	writeRecordForTest(t, parent, rec)

	fmA := newFakeBrokerManager(t, parent, 18102)
	beforeAdmit := make(chan struct{})
	proceedAdmit := make(chan struct{})
	effectsRan := atomic.Bool{}

	fmA.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
		switch method {
		case "engine:get-launch":
			return fmA.defaultLaunch("ollama", 18101, "old", true), nil
		case "engine:configured-ports":
			return map[string]any{"engines": []map[string]any{}}, nil
		case "engine:preview-launch":
			var req settings.Request
			_ = json.Unmarshal(params, &req)
			return settings.Preview{Settings: req.Settings, Revision: req.ExpectedRevision, Errors: map[string]string{}}, nil
		case "engine:configure-launch":
			var cfg settings.Configure
			_ = json.Unmarshal(params, &cfg)
			close(beforeAdmit)
			if err := awaitOffTest(t, proceedAdmit, "proceed A admit"); err != nil {
				return nil, &RPCError{Code: -32000, Message: err.Error()}
			}
			req := settings.Request{Engine: cfg.Engine, RequestID: cfg.OperationID}
			if _, errMsg := fmA.relay("admit-attempt", req, ""); errMsg == "" {
				effectsRan.Store(true)
				return fmA.defaultLaunch("ollama", 18103, "a", true), nil
			}
			// Even if A tries to settle, it must be refused and not touch B's record.
			_, _ = fmA.relay("settle-attempt", req, "should be ignored")
			return nil, &RPCError{Code: -32000, Message: "admit refused"}
		default:
			return nil, &RPCError{Code: -32000, Message: "unexpected: " + method}
		}
	})

	done := make(chan error, 1)
	go func() {
		_, err := fmA.broker.applyEngineSettings(context.Background(), settings.Request{
			Engine:           "ollama",
			ExpectedRevision: 1,
			RequestID:        "req-a",
			Settings:         settings.Config{ServerPort: 18103, ProxyPort: 18102, LaunchText: "a"},
		}, "")
		done <- err
	}()

	waitBarrier(t, beforeAdmit, "A before admit")
	cur := readJournal(t, parent)["ollama"]
	reclaimed, err := reclaimAttempt(parent, "ollama", cur, "attempt-b")
	if err != nil || reclaimed.Attempt != "attempt-b" {
		t.Fatalf("B reclaim failed: %v", err)
	}
	close(proceedAdmit)

	err = <-done
	if err == nil {
		t.Fatal("A should not succeed when overtaken before admission")
	}
	if effectsRan.Load() {
		t.Fatal("effects ran for a receipt of another attempt")
	}
	after := readJournal(t, parent)["ollama"]
	if after.Attempt != "attempt-b" || after.Snapshot.Phase != "applying" {
		t.Fatalf("A touched B's record: phase=%s attempt=%s", after.Snapshot.Phase, after.Attempt)
	}
}

func TestJournalOpLateReclaim(t *testing.T) {
	parent, supported := opStore(t)
	if !supported {
		return
	}
	rec := seeded()
	rec.Snapshot.Settings = settings.Config{ServerPort: 18201, ProxyPort: 18202, LaunchText: "old"}
	rec.Previous = rec.Snapshot.Settings
	rec.Snapshot.Revision, rec.Snapshot.AppliedRevision = 1, 1
	rec.Snapshot.Phase = "idle"
	writeRecordForTest(t, parent, rec)

	fmB := newFakeBrokerManager(t, parent, 18202)
	fmA := newFakeBrokerManager(t, parent, 18202)

	admitted := make(chan struct{})
	reclaimed := make(chan struct{})
	standardApplyHandler(fmB, fmB.defaultLaunch("ollama", 18201, "old", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
		close(admitted)
		if err := awaitOffTest(t, reclaimed, "A late reclaim"); err != nil {
			return settings.LaunchState{}, "", &RPCError{Code: -32000, Message: err.Error()}
		}
		return fmB.defaultLaunch("ollama", 18203, "new", true), "", nil
	})

	doneB := make(chan struct {
		r   settingsReceipt
		err error
	}, 1)
	go func() {
		r, err := fmB.broker.applyEngineSettings(context.Background(), settings.Request{
			Engine:           "ollama",
			ExpectedRevision: 1,
			RequestID:        "req-late",
			Settings:         settings.Config{ServerPort: 18203, ProxyPort: 18202, LaunchText: "new"},
		}, "")
		doneB <- struct {
			r   settingsReceipt
			err error
		}{r, err}
	}()

	waitBarrier(t, admitted, "B admitted")
	cur := readJournal(t, parent)["ollama"]
	if _, err := reclaimAttempt(parent, "ollama", cur, "late-a"); err != nil {
		t.Fatalf("simulate late reclaim: %v", err)
	}
	close(reclaimed)

	res := <-doneB
	if res.err == nil {
		t.Fatal("B reported success despite late reclaim conflicting its settle")
	}
	msg := strings.ToLower(res.err.Error())
	if !strings.Contains(msg, "not known") || !strings.Contains(msg, "reload") {
		t.Fatalf("B did not return unresolved error: %v", res.err)
	}
	fmB.broker.engineConfigMu.Lock()
	blocked := fmB.broker.settingsRecoveryBlocked["ollama"]
	fmB.broker.engineConfigMu.Unlock()
	if !blocked {
		t.Fatal("B did not block ollama after unresolved settle")
	}

	// A later recovery on A repairs it.
	fmA.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
		if method == "engine:get-launch" {
			return fmA.defaultLaunch("ollama", 18203, "new", true), nil
		}
		if method == "engine:configure-launch" {
			var cfg settings.Configure
			_ = json.Unmarshal(params, &cfg)
			req := settings.Request{Engine: cfg.Engine, RequestID: cfg.OperationID}
			if _, errMsg := fmA.relay("admit-attempt", req, ""); errMsg != "" {
				return nil, &RPCError{Code: -32000, Message: errMsg}
			}
			_, _ = fmA.relay("settle-attempt", req, "")
			return fmA.defaultLaunch("ollama", 18203, "new", true), nil
		}
		return nil, &RPCError{Code: -32000, Message: "unexpected: " + method}
	})
	if !fmA.broker.recoverEngineSettingsForEngine("ollama") {
		t.Fatal("later recovery did not repair unresolved record")
	}
	after := readJournal(t, parent)["ollama"]
	if after.Snapshot.Phase != "succeeded" || after.Attempt != "" {
		t.Fatalf("unexpected record after recovery: phase=%s attempt=%s", after.Snapshot.Phase, after.Attempt)
	}
}

func TestJournalOpManagerCrashAndGiveUp(t *testing.T) {
	t.Run("dies-before-admit", func(t *testing.T) {
		parent, supported := opStore(t)
		if !supported {
			return
		}
		rec := seeded()
		rec.Snapshot.Settings = settings.Config{ServerPort: 18301, ProxyPort: 18302, LaunchText: "old"}
		rec.Previous = rec.Snapshot.Settings
		rec.Snapshot.Revision, rec.Snapshot.AppliedRevision, rec.Snapshot.Phase = 1, 1, "idle"
		writeRecordForTest(t, parent, rec)

		fm := newFakeBrokerManager(t, parent, 18302)
		fm.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
			if method == "engine:get-launch" {
				return fm.defaultLaunch("ollama", 18301, "old", true), nil
			}
			if method == "engine:configured-ports" {
				return map[string]any{"engines": []map[string]any{}}, nil
			}
			if method == "engine:preview-launch" {
				var req settings.Request
				_ = json.Unmarshal(params, &req)
				return settings.Preview{Settings: req.Settings, Revision: req.ExpectedRevision, Errors: map[string]string{}}, nil
			}
			if method == "engine:configure-launch" {
				return nil, &RPCError{Code: -32000, Message: "manager died"}
			}
			return nil, &RPCError{Code: -32000, Message: "unexpected: " + method}
		})
		r, err := fm.broker.applyEngineSettings(context.Background(), settings.Request{
			Engine:           "ollama",
			ExpectedRevision: 1,
			RequestID:        "req-die-before",
			Settings:         settings.Config{ServerPort: 18303, ProxyPort: 18302, LaunchText: "new"},
		}, "")
		if err != nil {
			t.Fatalf("expected settled failed receipt, got err: %v", err)
		}
		if r.Phase != "failed" {
			t.Fatalf("expected failed receipt, got phase=%q", r.Phase)
		}
		after := readJournal(t, parent)["ollama"]
		if after.Snapshot.Phase != "failed" || after.Attempt != "" || after.Snapshot.Error == "" {
			t.Fatalf("never-admitted attempt was not settled as failed: %+v", after)
		}
	})

	t.Run("admit-granted-manager-gave-up", func(t *testing.T) {
		parent, supported := opStore(t)
		if !supported {
			return
		}
		rec := seeded()
		rec.Snapshot.Settings = settings.Config{ServerPort: 18311, ProxyPort: 18312, LaunchText: "old"}
		rec.Previous = rec.Snapshot.Settings
		rec.Snapshot.Revision, rec.Snapshot.AppliedRevision, rec.Snapshot.Phase = 1, 1, "idle"
		writeRecordForTest(t, parent, rec)

		fm := newFakeBrokerManager(t, parent, 18312)
		standardApplyHandler(fm, fm.defaultLaunch("ollama", 18311, "old", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
			return settings.LaunchState{}, "__NO_SETTLE__", &RPCError{Code: -32000, Message: "gave up after admit"}
		})
		_, err := fm.broker.applyEngineSettings(context.Background(), settings.Request{
			Engine:           "ollama",
			ExpectedRevision: 1,
			RequestID:        "req-giveup",
			Settings:         settings.Config{ServerPort: 18313, ProxyPort: 18312, LaunchText: "new"},
		}, "")
		if err == nil {
			t.Fatal("expected unresolved error")
		}
		msg := strings.ToLower(err.Error())
		if !strings.Contains(msg, "not known") || !strings.Contains(msg, "reload") {
			t.Fatalf("unresolved reported as failed/other: %v", err)
		}
		after := readJournal(t, parent)["ollama"]
		if after.Snapshot.Phase != "applying" || after.Attempt == "" {
			t.Fatalf("journal should remain applying after un-settled admit: %+v", after)
		}
	})

	t.Run("dies-after-settle-before-rpc-result", func(t *testing.T) {
		parent, supported := opStore(t)
		if !supported {
			return
		}
		rec := seeded()
		rec.Snapshot.Settings = settings.Config{ServerPort: 18321, ProxyPort: 18322, LaunchText: "old"}
		rec.Previous = rec.Snapshot.Settings
		rec.Snapshot.Revision, rec.Snapshot.AppliedRevision, rec.Snapshot.Phase = 1, 1, "idle"
		writeRecordForTest(t, parent, rec)

		fm := newFakeBrokerManager(t, parent, 18322)
		standardApplyHandler(fm, fm.defaultLaunch("ollama", 18321, "old", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
			return settings.LaunchState{}, "", &RPCError{Code: -32000, Message: "manager died after settle"}
		})
		r, err := fm.broker.applyEngineSettings(context.Background(), settings.Request{
			Engine:           "ollama",
			ExpectedRevision: 1,
			RequestID:        "req-after-settle",
			Settings:         settings.Config{ServerPort: 18323, ProxyPort: 18322, LaunchText: "new"},
		}, "")
		if err != nil {
			t.Fatalf("journal succeeded should win over RPC error: %v", err)
		}
		if r.Phase != "succeeded" {
			t.Fatalf("expected succeeded receipt from journal, got phase=%q", r.Phase)
		}
	})
}

func TestJournalOpSettleErrorsAndUncertain(t *testing.T) {
	t.Run("settle-fails", func(t *testing.T) {
		parent, supported := opStore(t)
		if !supported {
			return
		}
		rec := seeded()
		rec.Snapshot.Settings = settings.Config{ServerPort: 18401, ProxyPort: 18402, LaunchText: "old"}
		rec.Previous = rec.Snapshot.Settings
		rec.Snapshot.Revision, rec.Snapshot.AppliedRevision, rec.Snapshot.Phase = 1, 1, "idle"
		writeRecordForTest(t, parent, rec)

		fm := newFakeBrokerManager(t, parent, 18402)
		setSettingsJournalHook(fm.broker, func(op, engine string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
			if op == "settle" {
				return nil, errors.New("disk full")
			}
			return run()
		})
		defer setSettingsJournalHook(fm.broker, nil)

		standardApplyHandler(fm, fm.defaultLaunch("ollama", 18401, "old", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
			return fm.defaultLaunch("ollama", 18403, "new", true), "", nil
		})
		_, err := fm.broker.applyEngineSettings(context.Background(), settings.Request{
			Engine:           "ollama",
			ExpectedRevision: 1,
			RequestID:        "req-settle-fail",
			Settings:         settings.Config{ServerPort: 18403, ProxyPort: 18402, LaunchText: "new"},
		}, "")
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "not known") {
			t.Fatalf("expected unresolved error on settle failure, got: %v", err)
		}
	})

	t.Run("settle-uncertain-written", func(t *testing.T) {
		parent, supported := opStore(t)
		if !supported {
			return
		}
		rec := seeded()
		rec.Snapshot.Settings = settings.Config{ServerPort: 18411, ProxyPort: 18412, LaunchText: "old"}
		rec.Previous = rec.Snapshot.Settings
		rec.Snapshot.Revision, rec.Snapshot.AppliedRevision, rec.Snapshot.Phase = 1, 1, "idle"
		writeRecordForTest(t, parent, rec)

		fm := newFakeBrokerManager(t, parent, 18412)
		var calls atomic.Int32
		setSettingsJournalHook(fm.broker, func(op, engine string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
			if op == "settle" {
				calls.Add(1)
				_, _ = run() // actually written, then returns ErrUncertain
				return nil, enginecoord.ErrUncertain
			}
			return run()
		})
		defer setSettingsJournalHook(fm.broker, nil)

		standardApplyHandler(fm, fm.defaultLaunch("ollama", 18411, "old", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
			return fm.defaultLaunch("ollama", 18413, "new", true), "", nil
		})
		r, err := fm.broker.applyEngineSettings(context.Background(), settings.Request{
			Engine:           "ollama",
			ExpectedRevision: 1,
			RequestID:        "req-unc-written",
			Settings:         settings.Config{ServerPort: 18413, ProxyPort: 18412, LaunchText: "new"},
		}, "")
		if err != nil || r.Phase != "succeeded" {
			t.Fatalf("uncertain-but-written settle should resolve from fresh read: r=%+v err=%v", r, err)
		}
		if calls.Load() != 1 {
			t.Fatalf("blind retry occurred after uncertain settle: calls=%d", calls.Load())
		}
	})

	t.Run("settle-uncertain-not-written", func(t *testing.T) {
		parent, supported := opStore(t)
		if !supported {
			return
		}
		rec := seeded()
		rec.Snapshot.Settings = settings.Config{ServerPort: 18421, ProxyPort: 18422, LaunchText: "old"}
		rec.Previous = rec.Snapshot.Settings
		rec.Snapshot.Revision, rec.Snapshot.AppliedRevision, rec.Snapshot.Phase = 1, 1, "idle"
		writeRecordForTest(t, parent, rec)

		fm := newFakeBrokerManager(t, parent, 18422)
		var calls atomic.Int32
		setSettingsJournalHook(fm.broker, func(op, engine string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
			if op == "settle" {
				calls.Add(1)
				return nil, enginecoord.ErrUncertain
			}
			return run()
		})
		defer setSettingsJournalHook(fm.broker, nil)

		standardApplyHandler(fm, fm.defaultLaunch("ollama", 18421, "old", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
			return fm.defaultLaunch("ollama", 18423, "new", true), "", nil
		})
		_, err := fm.broker.applyEngineSettings(context.Background(), settings.Request{
			Engine:           "ollama",
			ExpectedRevision: 1,
			RequestID:        "req-unc-unwritten",
			Settings:         settings.Config{ServerPort: 18423, ProxyPort: 18422, LaunchText: "new"},
		}, "")
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "not known") {
			t.Fatalf("uncertain-not-written settle should be unresolved: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("blind retry occurred after uncertain settle: calls=%d", calls.Load())
		}
	})

	t.Run("empty-and-invalid-failure-text", func(t *testing.T) {
		parent, supported := opStore(t)
		if !supported {
			return
		}
		rec := seeded()
		rec.Snapshot.Settings = settings.Config{ServerPort: 18431, ProxyPort: 18432, LaunchText: "old"}
		rec.Previous = rec.Snapshot.Settings
		rec.Snapshot.Revision, rec.Snapshot.AppliedRevision, rec.Snapshot.Phase = 1, 1, "idle"
		writeRecordForTest(t, parent, rec)

		fm := newFakeBrokerManager(t, parent, 18432)
		fm.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
			if method == "engine:get-launch" {
				return fm.defaultLaunch("ollama", 18431, "old", true), nil
			}
			if method == "engine:configured-ports" {
				return map[string]any{"engines": []map[string]any{}}, nil
			}
			if method == "engine:preview-launch" {
				var req settings.Request
				_ = json.Unmarshal(params, &req)
				return settings.Preview{Settings: req.Settings, Revision: req.ExpectedRevision, Errors: map[string]string{}}, nil
			}
			if method == "engine:configure-launch" {
				return nil, &RPCError{Code: -32000, Message: string([]byte{0xff, 0xfe})}
			}
			return nil, &RPCError{Code: -32000, Message: "unexpected"}
		})
		r, err := fm.broker.applyEngineSettings(context.Background(), settings.Request{
			Engine:           "ollama",
			ExpectedRevision: 1,
			RequestID:        "req-bad-utf8",
			Settings:         settings.Config{ServerPort: 18433, ProxyPort: 18432, LaunchText: "new"},
		}, "")
		if err != nil || r.Phase != "failed" {
			t.Fatalf("expected failed receipt, got phase=%q err=%v", r.Phase, err)
		}
		after := readJournal(t, parent)["ollama"]
		if after.Snapshot.Error == "" || !utf8.ValidString(after.Snapshot.Error) {
			t.Fatalf("invalid or empty failure text stored: %q", after.Snapshot.Error)
		}
	})
}

func TestJournalOpApplyIdempotentAndNoChange(t *testing.T) {
	parent, supported := opStore(t)
	if !supported {
		return
	}
	rec := seeded()
	rec.Snapshot.Settings = settings.Config{ServerPort: 18501, ProxyPort: 18502, LaunchText: "same"}
	rec.Previous = rec.Snapshot.Settings
	rec.Snapshot.Revision, rec.Snapshot.AppliedRevision, rec.Snapshot.Phase = 1, 1, "idle"
	writeRecordForTest(t, parent, rec)

	fm := newFakeBrokerManager(t, parent, 18502)
	standardApplyHandler(fm, fm.defaultLaunch("ollama", 18501, "same", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
		t.Error("manager configure must not be called for idempotent/no-change apply")
		return settings.LaunchState{}, "", &RPCError{Code: -32000, Message: "unexpected configure"}
	})
	req := settings.Request{
		Engine:           "ollama",
		ExpectedRevision: 1,
		RequestID:        "req-same",
		Settings:         settings.Config{ServerPort: 18501, ProxyPort: 18502, LaunchText: "same"},
	}
	r, err := fm.broker.applyEngineSettings(context.Background(), req, "")
	if err != nil || r.Phase != "succeeded" {
		t.Fatalf("no-change apply failed: r=%+v err=%v", r, err)
	}
	// Replay same request id -> same receipt, no manager call.
	r2, err := fm.broker.applyEngineSettings(context.Background(), req, "")
	if err != nil || r2 != r {
		t.Fatalf("idempotent replay mismatch: r2=%+v r=%+v err=%v", r2, r, err)
	}
	// Changed request with same request id -> refused.
	reqChanged := req
	reqChanged.Settings.LaunchText = "different"
	if _, err := fm.broker.applyEngineSettings(context.Background(), reqChanged, ""); err == nil {
		t.Fatal("changed request with reused id should be refused")
	}
	if fm.configureCalls.Load() != 0 {
		t.Fatalf("configure was called %d times", fm.configureCalls.Load())
	}
}

func TestJournalOpFailedReplayedByTwoBrokersPrepareStart(t *testing.T) {
	parent, supported := opStore(t)
	if !supported {
		return
	}
	rec := recordIn("failed")
	rec.Snapshot.Settings = settings.Config{ServerPort: 18601, ProxyPort: 18602, LaunchText: "prev"}
	rec.Previous = rec.Snapshot.Settings
	rec.Resume = true // must be sent as false by recovery (E6, E8)
	writeRecordForTest(t, parent, rec)

	var seenResumes []bool
	var mu sync.Mutex
	makeHandler := func(fm *fakeBrokerManager) {
		fm.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
			if method == "engine:configure-launch" {
				var cfg settings.Configure
				_ = json.Unmarshal(params, &cfg)
				mu.Lock()
				seenResumes = append(seenResumes, cfg.Resume)
				mu.Unlock()
				req := settings.Request{Engine: cfg.Engine, RequestID: cfg.OperationID}
				if _, errMsg := fm.relay("admit-attempt", req, ""); errMsg != "" {
					return nil, &RPCError{Code: -32000, Message: errMsg}
				}
				_, _ = fm.relay("settle-attempt", req, "")
				return fm.defaultLaunch("ollama", 18601, "prev", true), nil
			}
			return fm.defaultLaunch("ollama", 18601, "prev", true), nil
		})
	}
	fmA := newFakeBrokerManager(t, parent, 18602)
	fmB := newFakeBrokerManager(t, parent, 18602)
	makeHandler(fmA)
	makeHandler(fmB)

	if grant, err := fmA.broker.prepareEngineStart(context.Background(), "ollama", ""); err != nil || grant == "" {
		t.Fatalf("broker A prepare-start failed: grant=%q err=%v", grant, err)
	}
	if grant, err := fmB.broker.prepareEngineStart(context.Background(), "ollama", ""); err != nil || grant == "" {
		t.Fatalf("broker B prepare-start failed: grant=%q err=%v", grant, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenResumes) < 2 {
		t.Fatalf("expected both brokers to replay failed record, got %d calls", len(seenResumes))
	}
	for i, resume := range seenResumes {
		if resume {
			t.Fatalf("call %d passed Resume=true despite E6", i)
		}
	}

	t.Run("prepare-start-reads-fresh-not-cache", func(t *testing.T) {
		p2, ok := opStore(t, seeded())
		if !ok {
			return
		}
		fm := newFakeBrokerManager(t, p2, 18612)
		// Warm cache with idle record, then put applying on disk.
		fm.broker.engineConfigMu.Lock()
		fm.broker.storeCachedSettingsLocked("ollama", seeded())
		fm.broker.engineConfigMu.Unlock()
		applying := recordIn("applying")
		applying.Attempt = "live-other"
		writeRecordForTest(t, p2, applying)
		fm.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
			return nil, &RPCError{Code: -32000, Message: enginecoord.ErrBusy.Error()}
		})
		if grant, err := fm.broker.prepareEngineStart(context.Background(), "ollama", ""); err == nil || grant != "" {
			t.Fatalf("prepare-start granted from stale cache: grant=%q err=%v", grant, err)
		}
	})

	t.Run("prepare-start-second-read-blocks-grant", func(t *testing.T) {
		p2, ok := opStore(t, recordIn("applying"))
		if !ok {
			return
		}
		fm := newFakeBrokerManager(t, p2, 18622)
		fm.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
			if method == "engine:configure-launch" {
				var cfg settings.Configure
				_ = json.Unmarshal(params, &cfg)
				req := settings.Request{Engine: cfg.Engine, RequestID: cfg.OperationID}
				if _, errMsg := fm.relay("admit-attempt", req, ""); errMsg != "" {
					return nil, &RPCError{Code: -32000, Message: errMsg}
				}
				_, _ = fm.relay("settle-attempt", req, "")
				// Immediately start another applying record before the second fresh read.
				next, err := recordOffTest(t, p2, "ollama")
				if err != nil {
					return nil, &RPCError{Code: -32000, Message: err.Error()}
				}
				next.Snapshot.Revision++
				next.Snapshot.Phase = "applying"
				next.Attempt = "new-live"
				if err := writeOffTest(t, p2, next); err != nil {
					return nil, &RPCError{Code: -32000, Message: err.Error()}
				}
				return fm.defaultLaunch("ollama", 18621, "ok", true), nil
			}
			return fm.defaultLaunch("ollama", 18621, "ok", true), nil
		})
		if grant, err := fm.broker.prepareEngineStart(context.Background(), "ollama", ""); err == nil || grant != "" {
			t.Fatalf("prepare-start granted despite second read seeing applying: grant=%q err=%v", grant, err)
		}
	})
}

func TestJournalOpViewAndTwoBrokersTwoEngines(t *testing.T) {
	t.Run("observed-facts-never-written", func(t *testing.T) {
		records := make([]*engineSettingsRecord, 0, len(managedSettingsEngines))
		for i, eng := range managedSettingsEngines {
			r := seeded()
			r.Snapshot.Engine = eng
			r.Snapshot.Settings = settings.Config{ServerPort: 18801 + i*2, ProxyPort: 18802 + i*2, LaunchText: "saved"}
			r.Previous = r.Snapshot.Settings
			records = append(records, r)
		}
		parent, supported := opStore(t, records...)
		if !supported {
			return
		}
		before := journalOpBytes(t, parent)
		fm := newFakeBrokerManager(t, parent, 19999)
		fm.setHandler(func(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
			if method == "engine:get-launch" {
				var p struct {
					Engine string `json:"engine"`
				}
				_ = json.Unmarshal(params, &p)
				return fm.defaultLaunch(p.Engine, 18888, "observed", true), nil
			}
			return nil, &RPCError{Code: -32000, Message: "unexpected"}
		})
		snap, err := fm.broker.getEngineSettings(context.Background(), settings.Request{Engine: "ollama"}, "")
		if err != nil {
			t.Fatalf("getEngineSettings failed: %v", err)
		}
		if snap.Settings.ServerPort != 18801 || snap.EffectiveServerPort != 18888 {
			t.Fatalf("observed port leaked into saved settings: serverPort=%d proxyPort=%d", snap.Settings.ServerPort, snap.Settings.ProxyPort)
		}
		requireUnchanged(t, parent, before)
		fm.broker.ollamaPortReady = make(chan struct{})
		fm.broker.lmstudioPortReady = make(chan struct{})
		close(fm.broker.ollamaPortReady)
		close(fm.broker.lmstudioPortReady)
		callsBefore := fm.getLaunchCalls.Load()
		refreshCtx, cancelRefresh := context.WithCancel(context.Background())
		refreshDone := make(chan struct{})
		go func() { defer close(refreshDone); fm.broker.refreshEngineSettings(refreshCtx) }()
		deadline := time.Now().Add(5 * time.Second)
		for fm.getLaunchCalls.Load() < callsBefore+4 && time.Now().Before(deadline) {
			fm.broker.wakeEngineRefresh("")
			time.Sleep(10 * time.Millisecond)
		}
		cancelRefresh()
		<-refreshDone
		if fm.getLaunchCalls.Load() < callsBefore+1 {
			t.Fatal("refreshEngineSettings never queried launch state")
		}
		requireUnchanged(t, parent, before)
	})

	t.Run("cache-never-goes-back-to-older-revision", func(t *testing.T) {
		b := &Broker{nodeID: "node-1"}
		newer := seeded()
		newer.Snapshot.Revision = 5
		older := seeded()
		older.Snapshot.Revision = 3
		b.engineConfigMu.Lock()
		b.storeCachedSettingsLocked("ollama", newer)
		b.storeCachedSettingsLocked("ollama", older)
		got := b.engineSettings["ollama"].Snapshot.Revision
		b.engineConfigMu.Unlock()
		if got != 5 {
			t.Fatalf("cache rolled back to revision %d", got)
		}
	})

	t.Run("two-brokers-two-engines", func(t *testing.T) {
		ol := seeded()
		ol.Snapshot.Engine = "ollama"
		ol.Snapshot.Settings = settings.Config{ServerPort: 18901, ProxyPort: 18902, LaunchText: "o"}
		lm := seeded()
		lm.Snapshot.Engine = "lmstudio"
		lm.Snapshot.Settings = settings.Config{ServerPort: 18911, ProxyPort: 18912, LaunchText: "l"}
		parent, supported := opStore(t, ol, lm)
		if !supported {
			return
		}
		fm1 := newFakeBrokerManager(t, parent, 18902)
		fm2 := newFakeBrokerManager(t, parent, 18912)
		fm2.broker.workersMu.Lock()
		fm2.broker.proxy = nil
		fm2.broker.lmstudioProxy = fm2.proxy.proc
		fm2.broker.workersMu.Unlock()

		olAdmitted := make(chan struct{})
		lmDone := make(chan struct{})
		standardApplyHandler(fm1, fm1.defaultLaunch("ollama", 18901, "o", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
			close(olAdmitted)
			if err := awaitOffTest(t, lmDone, "lmstudio done"); err != nil {
				return settings.LaunchState{}, "", &RPCError{Code: -32000, Message: err.Error()}
			}
			return fm1.defaultLaunch("ollama", 18903, "o2", true), "", nil
		})
		standardApplyHandler(fm2, fm2.defaultLaunch("lmstudio", 18911, "l", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
			return fm2.defaultLaunch("lmstudio", 18913, "l2", true), "", nil
		})
		var err1, err2 error
		olDone := make(chan struct{})
		go func() {
			defer close(olDone)
			_, err1 = fm1.broker.applyEngineSettings(context.Background(), settings.Request{
				Engine: "ollama", ExpectedRevision: 1, RequestID: "ol-1",
				Settings: settings.Config{ServerPort: 18903, ProxyPort: 18902, LaunchText: "o2"},
			}, "")
		}()
		waitBarrier(t, olAdmitted, "ollama admitted")
		_, err2 = fm2.broker.applyEngineSettings(context.Background(), settings.Request{
			Engine: "lmstudio", ExpectedRevision: 1, RequestID: "lm-1",
			Settings: settings.Config{ServerPort: 18913, ProxyPort: 18912, LaunchText: "l2"},
		}, "")
		close(lmDone)
		<-olDone
		if err1 != nil || err2 != nil {
			t.Fatalf("two-broker applies failed: err1=%v err2=%v", err1, err2)
		}
		view := readJournal(t, parent)
		if view["ollama"].Snapshot.Settings.ServerPort != 18903 || view["lmstudio"].Snapshot.Settings.ServerPort != 18913 {
			t.Fatalf("lost record across two brokers: olPresent=%v lmPresent=%v", view["ollama"] != nil, view["lmstudio"] != nil)
		}
	})
}

func TestJournalOpOldOperationsRefused(t *testing.T) {
	parent, supported := opStore(t, seeded())
	if !supported {
		return
	}
	fm := newFakeBrokerManager(t, parent, 11002)
	fm.broker.settingsRelayMu.Lock()
	fm.broker.activeSettings = map[string]activeSettingsOperation{
		"old-op": {Engine: "ollama", Port: 11002, PreviousPort: 11002, Proxy: fm.proxy.proc},
	}
	fm.broker.settingsRelayMu.Unlock()

	for _, method := range []string{"admit-attempt", "settle-attempt"} {
		if _, errMsg := fm.relay(method, settings.Request{Engine: "ollama", RequestID: "old-op"}, ""); errMsg == "" {
			t.Fatalf("old operation accepted %s", method)
		}
	}
	for _, method := range []string{"admit-port", "commit-port"} {
		_, errMsg := fm.relay(method, settings.Request{Engine: "ollama", RequestID: "old-op"}, "")
		if errMsg != "unsupported settings method" {
			t.Fatalf("%s was not refused as unknown method: %q", method, errMsg)
		}
	}
	// Existing relay methods still work on the old operation.
	if _, errMsg := fm.relay("authorize-start", settings.Request{Engine: "ollama", RequestID: "old-op"}, ""); errMsg != "" {
		t.Fatalf("authorize-start broke on old operation: %s", errMsg)
	}
	if _, errMsg := fm.relay("rebind", settings.Request{Engine: "ollama", RequestID: "old-op", Settings: settings.Config{ProxyPort: 11002}}, ""); errMsg != "" {
		t.Fatalf("rebind broke on old operation: %s", errMsg)
	}

	// settle-attempt before admit-attempt is refused even when the journal carries the attempt.
	unadmitted := recordIn("applying")
	unadmitted.Attempt = "a1"
	writeRecordForTest(t, parent, unadmitted)
	fm.broker.settingsRelayMu.Lock()
	fm.broker.activeSettings["new-op"] = activeSettingsOperation{Engine: "ollama", Arbitrated: true, Attempt: "a1"}
	fm.broker.settingsRelayMu.Unlock()
	if _, errMsg := fm.relay("settle-attempt", settings.Request{Engine: "ollama", RequestID: "new-op"}, "err"); errMsg == "" {
		t.Fatal("settle-attempt accepted before admit-attempt")
	}

	// admitted must be set BEFORE the reply goes out.
	rec := cloneSettingsRecord(unadmitted)
	rec.Attempt = "a2"
	writeRecordForTest(t, parent, rec)
	fm.broker.settingsRelayMu.Lock()
	fm.broker.activeSettings["admit-op"] = activeSettingsOperation{Engine: "ollama", Arbitrated: true, Attempt: "a2"}
	fm.broker.settingsRelayMu.Unlock()
	var sawAdmitted atomic.Bool
	fm.setReplyHook(func(id string, result json.RawMessage, errMsg string) {
		fm.broker.settingsRelayMu.Lock()
		sawAdmitted.Store(fm.broker.activeSettings["admit-op"].Admitted)
		fm.broker.settingsRelayMu.Unlock()
	})
	if _, errMsg := fm.relay("admit-attempt", settings.Request{Engine: "ollama", RequestID: "admit-op"}, ""); errMsg != "" {
		t.Fatalf("admit-attempt failed: %s", errMsg)
	}
	if !sawAdmitted.Load() {
		t.Fatal("admitted was not set before reply went out")
	}
}

func TestJournalOpTwoProcessCrash(t *testing.T) {
	if os.Getenv("PAIR_JOURNALOP_CHILD") == "1" {
		parent := os.Getenv("PAIR_JOURNALOP_DIR")
		signalPath := os.Getenv("PAIR_JOURNALOP_SIGNAL")
		fm := newFakeBrokerManager(t, parent, 20902)
		standardApplyHandler(fm, fm.defaultLaunch("ollama", 20901, "old", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
			// Signal the parent immediately after admit-attempt was answered.
			if err := os.WriteFile(signalPath, []byte("admitted"), 0o600); err != nil {
				return settings.LaunchState{}, "", &RPCError{Code: -32000, Message: err.Error()}
			}
			// Wait forever until parent kills this child process.
			select {}
		})
		_, _ = fm.broker.applyEngineSettings(context.Background(), settings.Request{
			Engine:           "ollama",
			ExpectedRevision: 1,
			RequestID:        "req-child-crash",
			Settings:         settings.Config{ServerPort: 20903, ProxyPort: 20902, LaunchText: "new"},
		}, "")
		os.Exit(2)
	}
	rec := seeded()
	rec.Snapshot.Settings = settings.Config{ServerPort: 20901, ProxyPort: 20902, LaunchText: "old"}
	rec.Previous = rec.Snapshot.Settings
	parent, supported := opStore(t, rec)
	if !supported {
		return
	}
	signalPath := filepath.Join(parent, "child-admitted")
	cmdCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, os.Args[0], "-test.run=^TestJournalOpTwoProcessCrash$")
	cmd.Env = append(os.Environ(),
		"PAIR_JOURNALOP_CHILD=1",
		"PAIR_JOURNALOP_DIR="+parent,
		"PAIR_JOURNALOP_SIGNAL="+signalPath,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start child process: %v", err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	reaped := false
	defer func() {
		if !reaped {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			<-waitCh
		}
	}()

	// Wait until the child signals that admit-attempt was answered.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(signalPath); err == nil {
			break
		}
		select {
		case err := <-waitCh:
			reaped = true
			t.Fatalf("child exited before signaling admit: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("timeout waiting for child to signal admit")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Kill the child immediately after admit.
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("failed to kill child: %v", err)
	}
	<-waitCh
	reaped = true

	// Parent sees applying with the child's attempt.
	afterKill := readJournal(t, parent)["ollama"]
	if afterKill == nil || afterKill.Snapshot.Phase != "applying" || afterKill.Attempt == "" {
		t.Fatal("expected applying record with child attempt after kill")
	}
	childAttempt := afterKill.Attempt

	// Prepare-start without recovery gives no grant.
	fm := newFakeBrokerManager(t, parent, 20902)
	if grant, err := fm.broker.prepareEngineStart(context.Background(), "ollama", ""); err == nil || grant != "" {
		t.Fatalf("expected no grant before recovery, got grant=%q err=%v", grant, err)
	}

	// Recovery through a fake manager reclaims and settles the child's attempt.
	standardApplyHandler(fm, fm.defaultLaunch("ollama", 20901, "old", true), func(cfg settings.Configure) (settings.LaunchState, string, *RPCError) {
		return fm.defaultLaunch("ollama", 20903, "new", true), "", nil
	})
	if !fm.broker.recoverEngineSettingsForEngine("ollama") {
		t.Fatal("recovery failed to reclaim and settle child attempt")
	}
	afterRec := readJournal(t, parent)["ollama"]
	if afterRec == nil || afterRec.Snapshot.Phase != "succeeded" || afterRec.Attempt != "" || afterRec.Attempt == childAttempt {
		t.Fatal("expected succeeded record with cleared attempt after recovery")
	}

	// Next prepare-start is granted.
	if grant, err := fm.broker.prepareEngineStart(context.Background(), "ollama", ""); err != nil || grant == "" {
		t.Fatalf("expected grant after recovery, got grant=%q err=%v", grant, err)
	}
}

func writeRecordForTest(t *testing.T, parent string, rec *engineSettingsRecord) {
	t.Helper()
	_, err := updateSettingsRecord(parent, rec.Snapshot.Engine, false, func(_ *engineSettingsRecord) (*engineSettingsRecord, error) {
		return rec, nil
	})
	if err != nil {
		t.Fatalf("seed test record: %v", err)
	}
}

func containsString(items []string, target string) bool {
	for _, s := range items {
		if s == target {
			return true
		}
	}
	return false
}
