// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

// This shape is decoded independently so the assertions run against the old
// manager, whose result only contains EngineStatus.
type managedJournalReply struct {
	EngineStatus
	Begun     bool
	Settled   bool
	SavedPort int
	Failure   string
	Reason    string
}

func managedJournalCall(t *testing.T, ctx context.Context, m *Manager, method string, params map[string]any) (managedJournalReply, bool) {
	t.Helper()
	reply := managedJournalResponse(t, ctx, m, method, params)
	var result managedJournalReply
	if reply.Error != nil {
		return result, false
	}
	if err := json.Unmarshal(reply.Result, &result); err != nil {
		t.Fatal("invalid result")
	}
	return result, true
}

func managedJournalResponse(t *testing.T, ctx context.Context, m *Manager, method string, params map[string]any) Message {
	t.Helper()
	ours, theirs := net.Pipe()
	defer ours.Close()
	defer theirs.Close()
	m.codec = NewCodec(ours)
	if err := theirs.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	id := json.RawMessage(`1`)
	dispatched := make(chan struct{})
	go func() {
		defer close(dispatched)
		m.handleMessage(ctx, &Message{JSONRPC: "2.0", ID: &id, Method: method, Params: raw})
	}()
	var reply Message
	if err := json.NewDecoder(theirs).Decode(&reply); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	select {
	case <-dispatched:
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("reader did not return")
	}
	return reply
}

func managedJournalArgs(engine string, source, target, listener int) map[string]any {
	return map[string]any{"engine": engine, "operationId": "managed-fixture", "port": target,
		"expectedSourcePort": source, "expectedListenerPort": listener, "journaled": true}
}

func assertManagedJournalLock(t *testing.T, f *opFix, engine string) {
	t.Helper()
	resource, err := engineResource(engine)
	if err != nil {
		t.Fatal(err)
	}
	if held, err := enginecoord.OpenEngine(f.e.baseDir, resource); !errors.Is(err, enginecoord.ErrBusy) {
		if held != nil {
			_ = held.Close()
		}
		t.Error("callback ran outside the engine lock")
	}
}

func TestSettingsOpManagedJournalBeginRefusals(t *testing.T) {
	for _, tc := range []string{"source", "listener", "stopped listener", "external", "intent", "damaged", "alias", "blocked", "refused", "timeout", "lost", "refused after reload", "adopted gone", "cancel before begin", "cancel waiting for begin"} {
		t.Run(tc, func(t *testing.T) {
			const engine = "ollama"
			f := newSettingsFix(t)
			f.installOllamaWrapper()
			old, target := f.ports[engine], fixturePort(t)
			t.Cleanup(func() { f.stopEnginesOnPorts(engine, old, target) })
			running := tc != "stopped listener" && tc != "refused after reload" && tc != "adopted gone"
			if running {
				f.mustStartOllama()
			}
			listener := old
			source := old
			switch tc {
			case "source":
				source = target
			case "listener":
				listener = target
			case "external":
				st := f.state(engine)
				st.mu.Lock()
				st.adopted = true
				st.mu.Unlock()
			case "intent":
				if err := os.WriteFile(filepath.Join(f.base, "engine-state.json"), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "damaged":
				if err := os.WriteFile(f.overridePath(engine), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "alias":
				f.writeOverride("alias.json", fmt.Sprintf(`"port":%d`, old))
			case "blocked":
				held := f.lock(engine)
				defer held.Close()
			case "refused after reload", "adopted gone":
				source = fixturePort(t)
				if tc == "adopted gone" {
					f.adoptedOn(engine, old)
				} else {
					listener = 0
				}
				f.writeOverride("ollama.json", fmt.Sprintf(`"port":%d`, source))
			}
			f.forget()
			before := f.overrideContent(engine)
			memory := f.settingsSnapshot(engine)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc == "cancel before begin" {
				cancel()
			}
			b := newFakeBroker(f)
			if tc == "timeout" {
				b.m.callbackLimit = 75 * time.Millisecond
			}
			b.answer = func(r settings.Relay) (bool, string) {
				assertManagedJournalLock(t, f, engine)
				if tc == "cancel waiting for begin" {
					cancel()
					return false, ""
				}
				return tc != "timeout", "refuse begin"
			}
			if tc == "lost" {
				b.m.settingsRelay.send = func(_ string, params any) error {
					if r, ok := params.(settings.Relay); ok {
						b.requests = append(b.requests, r)
					}
					return errors.New("broker lost")
				}
			}
			r, ok := managedJournalCall(t, ctx, b.m, "internal:set-port", managedJournalArgs(engine, source, target, listener))
			want := ""
			if tc == "refused" || tc == "timeout" || tc == "lost" || tc == "refused after reload" || tc == "cancel waiting for begin" {
				want = "begin-managed-move"
			}
			if !ok || r.Begun || r.Settled || r.Reason == "" || b.methods() != want {
				t.Errorf("refused move: RPC result=%t begun=%t settled=%t reason=%t methods=%q, want %q", ok, r.Begun, r.Settled, r.Reason != "", b.methods(), want)
			}
			if (r.Failure == "busy") != (tc == "blocked") {
				t.Errorf("move refusal incorrectly classified engine-lock busy: %q", r.Failure)
			}
			if f.overrideContent(engine) != before || f.serving(engine) != running || f.portOpen(engine, target) || f.seen() != "" {
				t.Error("refused move had a lifecycle or file effect")
			}
			if tc == "refused after reload" || tc == "adopted gone" {
				if launch, err := f.e.LaunchSettings(engine); err != nil || launch.ServerPort != source || launch.Running {
					t.Error("memory did not catch up to the saved file")
				}
			} else if f.settingsSnapshot(engine) != memory {
				t.Error("refusal took over a new value in memory")
			}
		})
	}
}

func TestSettingsOpManagedJournalResolveBusyOnlyForEngineLock(t *testing.T) {
	const engine = "ollama"
	f := newSettingsFix(t)
	b := newFakeBroker(f)
	b.answer = func(settings.Relay) (bool, string) { return true, "fixture: reclaim refused" }
	args := map[string]any{"engine": engine, "operationId": "managed-fixture"}
	held := f.lock(engine)
	busy, ok := managedJournalCall(t, context.Background(), b.m, "internal:resolve-managed-port", args)
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	if !ok || busy.Failure != "busy" || busy.Begun || b.methods() != "" {
		t.Errorf("held engine lock did not return a definite busy refusal: %q, methods %q", busy.Failure, b.methods())
	}
	refused, ok := managedJournalCall(t, context.Background(), b.m, "internal:resolve-managed-port", args)
	if !ok || refused.Failure == "busy" || refused.Begun || b.methods() != "reclaim-managed-move" {
		t.Errorf("reclaim refusal was not distinguished from a busy lock: %q, methods %q", refused.Failure, b.methods())
	}
}

func TestSettingsOpRestoreAfterManagedResolveUsesSavedIntent(t *testing.T) {
	for _, intent := range []string{"on", "off", "absent"} {
		t.Run(intent, func(t *testing.T) {
			const engine = "ollama"
			f := newSettingsFix(t)
			f.installOllamaWrapper()
			target := fixturePort(t)
			f.writeOverride("ollama.json", fmt.Sprintf(`"port":%d`, target))
			t.Cleanup(func() { f.stopEnginesOnPorts(engine, target) })
			if err := enginecoord.Update(f.base, enginecoord.DesiredState, func([]byte) ([]byte, error) {
				switch intent {
				case "on":
					return []byte(`{"engines":{"ollama":true}}`), nil
				case "off":
					return []byte(`{"engines":{"ollama":false}}`), nil
				default:
					return []byte(`{"engines":{}}`), nil
				}
			}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			r := f.e.resolveManagedPort(ctx, settings.ManagedPortResolution{Engine: engine, OperationID: "left-out"}, func(context.Context, string, settings.Request) error { return nil })
			if !r.Settled || r.SavedPort != target || f.seen() != "" {
				t.Fatal("resolve did not leave the engine stopped at the saved port")
			}
			if err := f.e.RestoreEnabled(ctx, "lmstudio", "llamacpp", "omlx"); err != nil {
				t.Fatal(err)
			}
			want := 0
			if intent == "on" {
				want = 1
			}
			if got := strings.Count(f.seen(), "ollama-args:"); got != want || f.portOpen(engine, target) != (want == 1) {
				t.Errorf("restore for saved %s made %d starts, want %d", intent, got, want)
			}
		})
	}
}

func TestSettingsOpManagedJournalAllowsUnformattableLaunch(t *testing.T) {
	const engine = "lmstudio"
	f := newSettingsFix(t)
	f.installLMSActions(false)
	f.state(engine).plat.Runtime.EditableLaunch = nil
	old, target := f.ports[engine], fixturePort(t)
	b := newFakeBroker(f)
	b.answer = func(relay settings.Relay) (bool, string) {
		if relay.Method == settings.BeginManagedMove && relay.Request.Settings.LaunchText != "" {
			t.Error("unformattable launch must be sent as empty text")
		}
		return true, ""
	}
	r, ok := managedJournalCall(t, context.Background(), b.m, "internal:set-port", managedJournalArgs(engine, old, target, 0))
	if !ok || !r.Begun || !r.Settled || r.SavedPort != target || r.Failure != "" || b.methods() != "begin-managed-move settle-managed-move" {
		t.Errorf("unformattable launch prevented move: begun=%t settled=%t saved=%d methods=%q", r.Begun, r.Settled, r.SavedPort, b.methods())
	}
	if saved, err := f.e.savedOverridePort(engine); err != nil || saved != target {
		t.Error("move did not save the target")
	}
}

func TestSettingsOpManagedJournalSettle(t *testing.T) {
	for _, tc := range []string{"success", "stop failed", "save failed", "save uncertain", "restart failed", "newer OFF", "cancel before stop", "cancel before save", "cancel before start", "cancel during settle", "unreadable after save", "settle refused", "settle timeout", "settle lost"} {
		t.Run(tc, func(t *testing.T) {
			const engine = "lmstudio"
			f := newSettingsFix(t)
			f.installLMSActions(false)
			f.state(engine).plat.Runtime.EditableLaunch = &EditableLaunch{FixedArgs: []string{"start"}}
			f.mustStartLMS()
			old, target := f.ports[engine], fixturePort(t)
			t.Cleanup(func() { f.stopEnginesOnPorts(engine, old, target) })
			f.forget()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			b := newFakeBroker(f)
			if tc == "settle timeout" {
				b.m.callbackLimit = 75 * time.Millisecond
			}
			var sequence []string
			f.e.settingsParent = func(_ context.Context, method string, r settings.Request, _ string) (json.RawMessage, error) {
				sequence = append(sequence, method)
				assertManagedJournalLock(t, f, engine)
				if r.RequestID != "managed-fixture" || r.Engine != engine {
					t.Error("restart did not carry the managed operation id")
				}
				if tc == "restart failed" {
					return nil, errors.New("refuse restart")
				}
				return nil, nil
			}
			b.answer = func(r settings.Relay) (bool, string) {
				sequence = append(sequence, r.Method)
				assertManagedJournalLock(t, f, engine)
				if r.Method == "begin-managed-move" {
					if !f.serving(engine) || f.seen() != "" || f.overrideContent(engine) != "" || r.Request.Settings.ServerPort != target {
						t.Error("begin did not precede the stop and save with the target")
					}
					if tc == "stop failed" {
						f.set("stopfail")
					}
					return true, ""
				}
				if r.Method != "settle-managed-move" {
					t.Error("unexpected callback")
				}
				if tc == "cancel during settle" {
					cancel()
				}
				if tc == "settle refused" {
					return true, "refused"
				}
				return tc != "settle timeout", ""
			}
			if tc == "settle lost" {
				send := b.m.settingsRelay.send
				b.m.settingsRelay.send = func(method string, params any) error {
					if r, ok := params.(settings.Relay); ok && r.Method == "settle-managed-move" {
						b.requests = append(b.requests, r)
						return errors.New("broker lost")
					}
					return send(method, params)
				}
			}
			oldHook := installOpPoint
			installOpPoint = func(p string) {
				oldHook(p)
				switch p {
				case "managed-before-stop":
					if tc == "cancel before stop" {
						cancel()
					}
				case "managed-before-save":
					assertManagedJournalLock(t, f, engine)
					sequence = append(sequence, "save")
					if f.serving(engine) || !strings.Contains(f.seen(), "stopcmd-lmstudio") {
						t.Error("save was reached before the old listener stopped")
					}
					if tc == "cancel before save" {
						cancel()
					}
				case "managed-before-start":
					if tc == "newer OFF" {
						f.want(engine, "off")
					}
					if tc == "cancel before start" {
						cancel()
					}
					if tc == "unreadable after save" {
						if err := os.WriteFile(f.overridePath(engine), []byte("{"), 0o600); err != nil {
							t.Error("could not damage saved file")
						}
					}
				}
			}
			defer func() { installOpPoint = oldHook }()
			// This fixture uses an injected write result only for scenarios that
			// the atomic writer cannot produce deterministically on demand.
			undo := managedJournalTestSave(tc)
			defer undo()
			r, ok := managedJournalCall(t, ctx, b.m, "internal:set-port", managedJournalArgs(engine, old, target, old))
			want := target
			failure := ""
			switch tc {
			case "stop failed":
				want, failure = old, "stop"
			case "save failed":
				want, failure = old, "save"
			case "save uncertain":
				failure = "save"
			case "restart failed", "newer OFF":
				failure = "restart"
			case "cancel before stop", "cancel before save":
				want, failure = old, "canceled"
			case "cancel before start":
				failure = "canceled"
			case "unreadable after save":
				want = 0
			}
			settled := want != 0 && !strings.HasPrefix(tc, "settle ")
			if !ok || !r.Begun || r.Settled != settled || r.Failure != failure || r.SavedPort != want {
				t.Errorf("move: ok=%t begun=%t settled=%t failure=%q saved=%d; want settled=%t failure=%q saved=%d", ok, r.Begun, r.Settled, r.Failure, r.SavedPort, settled, failure, want)
			}
			if want == 0 {
				if b.methods() != "begin-managed-move" || r.Reason == "" {
					t.Error("an unreadable file did not leave the move unresolved without settling")
				}
			} else if len(b.requests) != 2 || b.methods() != "begin-managed-move settle-managed-move" || !b.carried(engine, "managed-fixture") || b.requests[1].Request.Settings.ServerPort != want {
				t.Errorf("expected one settle with saved port %d, got methods %q", want, b.methods())
			}
			if tc == "stop failed" || tc == "cancel before stop" {
				if !f.serving(engine) || f.overrideContent(engine) != "" {
					t.Error("failed or canceled stop did not preserve the listener and save")
				}
			}
			if tc == "restart failed" || tc == "newer OFF" || tc == "cancel before start" {
				if f.serving(engine) || f.portOpen(engine, target) {
					t.Error("refused restart left an engine running")
				}
			}
			if tc == "success" || strings.HasPrefix(tc, "settle ") {
				if !f.portOpen(engine, target) || f.serving(engine) {
					t.Error("the move did not keep serving on the target")
				}
			}
			if tc == "success" && strings.Join(sequence, " ") != "begin-managed-move save authorize-start settle-managed-move" {
				t.Errorf("move order = %q", sequence)
			}
		})
	}
}

func managedJournalTestSave(scenario string) func() {
	original := managedPortPersist
	managedPortPersist = func(e *Executor, engine string, port int) error {
		if scenario == "save failed" {
			return errors.New("write failed before rename")
		}
		err := original(e, engine, port)
		if err == nil && scenario == "save uncertain" {
			return errors.New("write returned an error after rename")
		}
		return err
	}
	return func() { managedPortPersist = original }
}

func TestSettingsOpManagedJournalAdoptedLMStudio(t *testing.T) {
	for _, name := range []string{"bundled", "saved"} {
		t.Run(name, func(t *testing.T) {
			const engine, listener, configured = "lmstudio", 1234, 1235
			f := newSettingsFix(t)
			f.installLMSActions(false)
			f.state(engine).plat.Runtime.EditableLaunch = &EditableLaunch{FixedArgs: []string{"start"}}
			if name == "bundled" {
				old := strconv.Itoa(f.ports[engine])
				f.e.reg.bundledRaw[engine] = []byte(strings.ReplaceAll(string(f.e.reg.bundledRaw[engine]), old, "1235"))
			} else if err := f.e.persistPort(engine, configured); err != nil {
				t.Fatal(err)
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			processCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(processCtx, exe, "-test.run=^TestInstallOpEngine$", "--", "engine", engine, "1234")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
			t.Cleanup(func() { f.stopEnginesOnPorts(engine, listener, configured) })
			awaitOp(t, "external LM Studio", func() bool { return f.portOpen(engine, listener) })
			if err := f.e.StartWith(context.Background(), engine, startOpts{Port: listener}); err != nil {
				t.Fatal("adopt LM Studio", err)
			}
			launch, err := f.e.LaunchSettings(engine)
			if err != nil || !launch.Adopted || launch.ServerPort != configured || launch.EffectivePort != listener {
				t.Fatalf("fixture did not adopt the different listener: %+v", launch)
			}
			if name == "bundled" {
				f.want(engine, "off") // an existing OFF does not veto this move
			}
			before := f.saved()
			b := newFakeBroker(f)
			args := managedJournalArgs(engine, configured, configured, listener)
			result, ok := managedJournalCall(t, context.Background(), b.m, "internal:set-port", args)
			if !ok || !result.Begun || !result.Settled || result.Failure != "" || result.Port != configured || !result.Running || !f.portOpen(engine, configured) || f.portOpen(engine, listener) {
				t.Error("the adopted listener did not move to the already saved port")
			}
			if len(b.requests) != 2 || b.requests[0].Request.SourcePort != configured || b.requests[0].Request.Settings.ServerPort != configured || b.requests[0].Request.Settings.LaunchText != "1235" || f.saved() != before {
				t.Error("begin did not carry the saved configuration or the move changed desired intent")
			}
			b = newFakeBroker(f)
			args["expectedListenerPort"] = configured
			result, ok = managedJournalCall(t, context.Background(), b.m, "internal:set-port", args)
			if !ok || result.Begun || result.Reason != "" || result.Port != configured || !result.Running || b.methods() != "" {
				t.Error("already in place move was not a no-op")
			}
		})
	}
}

func TestSettingsOpRejectsNonJournaledManagedMove(t *testing.T) {
	const engine = "ollama"
	f := newSettingsFix(t)
	f.ready(engine)
	b := newFakeBroker(f)
	old, target := f.ports[engine], fixturePort(t)
	f.writeOverride("ollama.json", fmt.Sprintf(`"port":%d`, old))
	memory, file, intent := f.settingsSnapshot(engine), f.overrideContent(engine), f.saved()
	args := managedJournalArgs(engine, old, target, old)
	args["journaled"] = false
	reply := managedJournalResponse(t, t.Context(), b.m, "internal:set-port", args)
	if reply.Error == nil || reply.Error.Code != -32602 {
		t.Error("non-journaled move did not return invalid params")
	}
	if b.methods() != "" || f.seen() != "" {
		t.Error("rejected move invoked a callback")
	}
	if f.settingsSnapshot(engine) != memory || f.overrideContent(engine) != file || f.saved() != intent || f.portOpen(engine, old) || f.portOpen(engine, target) {
		t.Error("rejected move changed engine state or the override")
	}
}

func TestSettingsOpManagedJournalResolve(t *testing.T) {
	for _, tc := range []string{"source", "target", "another", "damaged", "alias", "missing", "busy", "cancel before reclaim", "cancel after reclaim"} {
		t.Run(tc, func(t *testing.T) {
			const engine = "ollama"
			f := newSettingsFix(t)
			f.ready(engine)
			old, target, other := f.ports[engine], fixturePort(t), fixturePort(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			want := target
			switch tc {
			case "source", "missing":
				want = old
			case "another":
				want = other
			case "damaged", "alias", "busy", "cancel before reclaim":
				want = 0
			}
			switch tc {
			case "damaged":
				if err := os.WriteFile(f.overridePath(engine), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "alias":
				f.writeOverride("alias.json", fmt.Sprintf(`"port":%d`, target))
			case "busy":
				held := f.lock(engine)
				defer held.Close()
			case "cancel before reclaim":
				cancel()
			case "missing":
			default:
				f.writeOverride("ollama.json", fmt.Sprintf(`"port":%d`, want))
			}
			f.forget()
			memory, file, intent := f.settingsSnapshot(engine), f.overrideContent(engine), f.saved()
			st := f.state(engine)
			revision := st.revision
			b := newFakeBroker(f)
			b.answer = func(r settings.Relay) (bool, string) {
				assertManagedJournalLock(t, f, engine)
				if r.Method == "settle-managed-move" && tc == "another" {
					return true, "outside endpoints"
				}
				return true, ""
			}
			previous := installOpPoint
			installOpPoint = func(p string) {
				previous(p)
				if p == "managed-after-reclaim" && tc == "cancel after reclaim" {
					cancel()
				}
			}
			defer func() { installOpPoint = previous }()
			result, ok := managedJournalCall(t, ctx, b.m, "internal:resolve-managed-port", map[string]any{"engine": engine, "operationId": "managed-fixture"})
			reclaimed := tc != "busy" && tc != "cancel before reclaim"
			settled := want != 0 && tc != "another"
			if !ok || result.Begun != reclaimed || result.Settled != settled || result.SavedPort != want {
				t.Errorf("resolve: result=%t reclaimed=%t settled=%t port=%d; want reclaimed=%t settled=%t port=%d", ok, result.Begun, result.Settled, result.SavedPort, reclaimed, settled, want)
			}
			methods := ""
			if reclaimed {
				methods = "reclaim-managed-move"
			}
			if want != 0 {
				methods += " settle-managed-move"
			}
			if b.methods() != methods || !b.carried(engine, "managed-fixture") {
				t.Errorf("resolve callbacks = %q, want %q", b.methods(), methods)
			}
			if f.settingsSnapshot(engine) != memory || st.revision != revision || f.overrideContent(engine) != file || f.saved() != intent || f.seen() != "" || f.portOpen(engine, old) || f.portOpen(engine, target) {
				t.Error("resolve changed process, memory, or file")
			}
			if data, err := os.ReadFile(filepath.Join(f.e.overrideDir, "alias.json")); tc == "alias" && (err != nil || len(data) == 0) {
				t.Error("resolve removed competing file")
			}
		})
	}
}
