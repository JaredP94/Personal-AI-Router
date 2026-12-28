// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	settings "nvpair-shared/enginesettings"
)

// adoptedOn makes the manager believe it adopted the engine on port, as it did
// before another process saved a different one.
func (f *opFix) adoptedOn(engine string, port int) *engineState {
	f.t.Helper()
	st := f.state(engine)
	st.mu.Lock()
	defer st.mu.Unlock()
	st.running, st.healthy, st.adopted, st.stopping = true, true, true, false
	st.port, st.plat.Runtime.Port = port, port
	return st
}

func (f *opFix) isRunning(engine string) bool {
	st := f.state(engine)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.running
}

// The owner moved the engine and nothing listens any more: an action has no
// running engine to restart, whatever the saved choice is.
func TestSettingsOpMovedEngineIsNotStarted(t *testing.T) {
	for _, intent := range []string{"off", "on"} {
		for _, action := range []string{"delete_model", "restart after action"} {
			t.Run(action+", saved "+intent, func(t *testing.T) {
				f := newSettingsFix(t)
				f.installLMSActions(true)
				modelDir := f.setLMSDeleteRemovePath(filepath.Join(f.home, ".lmstudio", "models"), true)
				old, moved := f.ports["lmstudio"], fixturePort(t)
				t.Cleanup(func() { f.stopEnginesOnPorts("lmstudio", old, moved) })
				if code := f.settingsPeer("port", "lmstudio", moved); code != 0 {
					t.Fatalf("peer exit %d", code)
				}
				f.want("lmstudio", intent)
				st := f.adoptedOn("lmstudio", old)

				var err error
				if action == "delete_model" {
					_, err = f.e.lmsModelAction(context.Background(), st, action, st.manifest.Actions[action], json.RawMessage(`{"model":"demo/m"}`))
				} else {
					err = f.e.restartAfterAction(context.Background(), st, "lmstudio", "custom")
				}
				if err != nil || f.isRunning("lmstudio") || f.portOpen("lmstudio", moved) || f.portOpen("lmstudio", old) {
					t.Fatalf("err=%s running=%t moved port open=%t", plain(err), f.isRunning("lmstudio"), f.portOpen("lmstudio", moved))
				}
				if action == "delete_model" && exists(modelDir) {
					t.Fatal("the model was not deleted")
				}
			})
		}
	}
}

// One refused connection is not proof that the adopted engine is gone.
func TestSettingsOpMovedNeedsConfirmedRefusal(t *testing.T) {
	f := newSettingsFix(t)
	old, moved := f.ports["ollama"], fixturePort(t)
	if code := f.settingsPeer("port", "ollama", moved); code != 0 {
		t.Fatalf("peer exit %d", code)
	}
	st := f.adoptedOn("ollama", old)
	refused := false
	installOpPoint = func(p string) {
		if p != "unanswered" || refused {
			return
		}
		refused = true
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(old))
		if err != nil {
			t.Error("listen again on the old port")
			return
		}
		t.Cleanup(func() { _ = l.Close() })
	}
	err := f.e.syncOverride(st, "ollama")
	if !refused {
		t.Fatal("the first refusal was not reached")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if err == nil || err.Error() != changedElsewhere || !st.running || !st.adopted || st.port != old {
		t.Fatalf("err=%s running=%t adopted=%t port kept=%t", plain(err), st.running, st.adopted, st.port == old)
	}
}

// The engine answers on the port its owner saved. This manager has not seen it
// there, so it may not move or restart it on what it still believes.
func TestSettingsOpMovedEngineStillServes(t *testing.T) {
	for _, believed := range []string{"adopted", "stopped"} {
		for _, op := range []string{"set port", "delete_model", "restart", "configure launch"} {
			if believed == "stopped" && op == "delete_model" {
				continue // deleting never restarts an engine that is not running
			}
			t.Run(op+", believed "+believed, func(t *testing.T) {
				f := newSettingsFix(t)
				f.installLMSActions(true)
				modelDir := f.setLMSDeleteRemovePath(filepath.Join(f.home, ".lmstudio", "models"), true)
				old, moved, next := f.ports["lmstudio"], fixturePort(t), fixturePort(t)
				t.Cleanup(func() { f.stopEnginesOnPorts("lmstudio", old, moved, next) })
				if code := f.settingsPeer("port", "lmstudio", moved); code != 0 {
					t.Fatalf("peer exit %d", code)
				}
				f.ports["lmstudio"] = moved
				f.mustStartLMS()
				st := f.adoptedOn("lmstudio", old)
				if believed == "stopped" {
					st.mu.Lock()
					st.running, st.healthy, st.adopted = false, false, false
					st.mu.Unlock()
				}
				f.forget()
				saved := f.overrideContent("lmstudio")

				var err error
				switch op {
				case "set port":
					_, err = f.e.SetPort(context.Background(), "lmstudio", next)
				case "restart":
					err = f.e.Restart(context.Background(), "lmstudio")
				case "configure launch":
					_, err = f.e.ConfigureLaunch(context.Background(), settings.Configure{Engine: "lmstudio", OperationID: "op-moved",
						Settings: settings.Config{ServerPort: next, ProxyPort: fixturePort(t)}},
						func(context.Context, bool) error { t.Error("rebound"); return nil },
						func(context.Context) error { t.Error("admitted"); return nil },
						func(context.Context, string) error { t.Error("settled"); return nil })
				default:
					_, err = f.e.lmsModelAction(context.Background(), st, op, st.manifest.Actions[op], json.RawMessage(`{"model":"demo/m"}`))
				}
				if err == nil || err.Error() != changedElsewhere {
					t.Fatalf("not refused: %s", plain(err))
				}
				if f.overrideContent("lmstudio") != saved || f.effects() != "" || !exists(modelDir) || !f.portOpen("lmstudio", moved) || f.portOpen("lmstudio", next) {
					t.Fatal("the refused change had an effect")
				}
				if err := f.e.StartWith(context.Background(), "lmstudio", startOpts{}); err != nil || !f.isRunning("lmstudio") {
					t.Fatalf("start does not adopt it: %s", plain(err))
				}
			})
		}
	}
}

// An action waits for this process's own running operation instead of refusing,
// its caller can end that wait, and an engine that is off answers at once.
func TestSettingsOpActionWaitsForOperation(t *testing.T) {
	f := newSettingsFix(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("listen")
	}
	requests := make(chan string, 4)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests <- r.Method }))
	_ = server.Listener.Close()
	server.Listener = l
	server.Start()
	t.Cleanup(server.Close)
	st := f.adoptedOn("ollama", l.Addr().(*net.TCPAddr).Port)
	st.manifest.Actions = map[string]Action{"delete_model": {HTTP: &ActionHTTP{Method: "DELETE", Path: "/api/delete"}}}
	remove := func(ctx context.Context) error {
		_, err := f.e.Action(ctx, "ollama", "delete_model", json.RawMessage(`{"name":"demo"}`))
		return err
	}

	st.lockOperation()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := remove(ctx); !errors.Is(err, context.DeadlineExceeded) || len(requests) != 0 {
		t.Errorf("during an operation: err=%s requests=%d", plain(err), len(requests))
	}
	bounded, stop := context.WithTimeout(context.Background(), 20*time.Second)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- remove(bounded) }()
	st.unlockOperation()
	if err := <-done; err != nil || len(requests) != 1 {
		t.Errorf("after the operation: err=%s requests=%d", plain(err), len(requests))
	}

	st.mu.Lock()
	st.running, st.adopted = false, false
	st.mu.Unlock()
	st.lockOperation()
	defer st.unlockOperation()
	if err := remove(bounded); err == nil || !strings.Contains(err.Error(), "is not running") {
		t.Errorf("an engine that is off: %s", plain(err))
	}
}

// A cancel during the probe must not leave the saved port in memory: the next
// change would not probe again and would report a change that did not happen.
func TestSettingsOpCanceledProbeChecksAgain(t *testing.T) {
	f := newSettingsFix(t)
	f.installLMSActions(true)
	old, moved, next := f.ports["lmstudio"], fixturePort(t), fixturePort(t)
	if code := f.settingsPeer("port", "lmstudio", moved); code != 0 {
		t.Fatalf("peer exit %d", code)
	}
	l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(moved))
	if err != nil {
		t.Fatal("listen on the moved port")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var cut atomic.Bool
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cut.CompareAndSwap(false, true) {
			cancel()
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	_ = server.Listener.Close()
	server.Listener = l
	server.Start()
	t.Cleanup(server.Close)
	st := f.adoptedOn("lmstudio", old)

	if _, err := f.e.SetPort(ctx, "lmstudio", next); !errors.Is(err, context.Canceled) {
		t.Fatalf("not canceled: %s", plain(err))
	}
	st.mu.Lock()
	port, configured := st.port, st.plat.Runtime.Port
	st.mu.Unlock()
	if port != old || configured != old {
		t.Errorf("the moved port stayed in memory: listener old=%t configured old=%t", port == old, configured == old)
	}
	again, stop := context.WithTimeout(context.Background(), 20*time.Second)
	defer stop()
	if _, err := f.e.SetPort(again, "lmstudio", next); err == nil || err.Error() != changedElsewhere {
		t.Errorf("the next call: %s", plain(err))
	}
}

// The desktop gives up on a model action after two minutes, so an action may not
// wait that long for this process's own operation and then run.
func TestSettingsOpActionWaitIsBounded(t *testing.T) {
	f := newSettingsFix(t)
	previous := actionLockWait
	actionLockWait = 200 * time.Millisecond
	t.Cleanup(func() { actionLockWait = previous })
	if previous != time.Minute {
		t.Errorf("the wait is %s", previous)
	}
	st := f.adoptedOn("ollama", fixturePort(t))
	st.manifest.Actions = map[string]Action{"delete_model": {HTTP: &ActionHTTP{Method: "DELETE", Path: "/api/delete"}}}
	st.lockOperation()
	defer st.unlockOperation()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := f.e.Action(ctx, "ollama", "delete_model", json.RawMessage(`{"name":"demo"}`))
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("the caller's own limit ended the wait: %t, err=%s", ctx.Err() != nil, plain(err))
	}
}

// The broker's request must run under the engine lock and ask to be admitted.
func TestSettingsOpConfigureLaunchRequestAsksToBeAdmitted(t *testing.T) {
	f := newSettingsFix(t)
	f.installOllamaWrapper()
	port := fixturePort(t)
	t.Cleanup(func() { f.stopEnginesOnPorts("ollama", f.ports["ollama"], port) })
	b := newFakeBroker(f)
	ours, theirs := net.Pipe()
	defer ours.Close()
	defer theirs.Close()
	b.m.codec = NewCodec(ours)
	if err := theirs.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatal("deadline")
	}
	id := json.RawMessage(`1`)
	params, err := json.Marshal(launchRequest(port, "--request"))
	if err != nil {
		t.Fatal("encode request")
	}
	if !b.m.handleSettingsMessage(context.Background(), &Message{JSONRPC: "2.0", ID: &id, Method: "engine:configure-launch", Params: params}) {
		t.Fatal("not handled")
	}
	var reply Message
	if err := json.NewDecoder(theirs).Decode(&reply); err != nil || reply.Error != nil {
		t.Fatalf("no result: decoded=%t", err == nil)
	}
	if b.methods() != "admit-attempt rebind settle-attempt" || !b.carried("ollama", "op-arb") {
		t.Fatalf("the request sent %q", b.methods())
	}
}
