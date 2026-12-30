// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"nvpair-shared/clustertrust"
	"nvpair-shared/clustertrusttest"
	settings "nvpair-shared/enginesettings"
	"nvpair-shared/noderec"
	"nvpair-ui-broker/workloadstore"
)

var testUpdateID = strings.Repeat("a1", 16)

type updateFixture struct {
	t          *testing.T
	b          *Broker
	out        *syncBuffer
	clusterDir string

	mu       sync.Mutex
	setting  string // node-settings result; "" rejects the read
	activity string // engine-manager result; "" rejects the read
}

func newUpdateFixture(t *testing.T) *updateFixture {
	t.Helper()
	f := &updateFixture{t: t, out: &syncBuffer{}, clusterDir: t.TempDir(), setting: `{"value":true}`, activity: `{"busy":false}`}
	clustertrusttest.Join(t, f.clusterDir, "fixture-cluster", "local-node", "peer")
	b := newManualTestBroker(t)
	b.mesh = clustertrust.Open(f.clusterDir)
	b.codec = NewCodec(writeOnlyReadWriter{f.out})
	b.workloads = workloadstore.New()
	b.appInfo = &noderec.AppInfo{Version: "1.4.0"}
	answer := func(want string, result *string) *rpcWorker {
		return &rpcWorker{peer: newTelemetryProxyPeer(t, func(c *Codec, msg *Message) {
			f.mu.Lock()
			reply := *result
			f.mu.Unlock()
			if msg.Method != want || reply == "" {
				_ = c.RespondError(msg.ID, -32000, "rejected")
				return
			}
			_ = c.Respond(msg.ID, json.RawMessage(reply))
		}).peer}
	}
	b.settings = answer("settings/get-remote-app-updates", &f.setting)
	b.engineMgr = answer("engine:get-activity", &f.activity)
	f.b = b
	return f
}

func (f *updateFixture) set(target *string, value string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	*target = value
}

func (f *updateFixture) unpair() {
	f.t.Helper()
	if err := os.Remove(filepath.Join(f.clusterDir, "trusted", "peer.json")); err != nil {
		f.t.Fatal(err)
	}
}

// notifications returns the app:update-requested payloads sent to the desktop.
func (f *updateFixture) notifications() []string {
	f.t.Helper()
	flushAppInfoTestCodec(f.t, f.b.codec)
	var out []string
	for _, frame := range f.out.Frames() {
		var msg Message
		if err := json.Unmarshal([]byte(frame), &msg); err != nil {
			f.t.Fatal(err)
		}
		if msg.Method == "app:update-requested" {
			out = append(out, string(msg.Params))
		}
	}
	return out
}

func (f *updateFixture) waitNotifications(n int) []string {
	f.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if got := f.notifications(); len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("desktop was not asked %d times: %v", n, f.out.Frames())
		}
	}
}

// call sends one desktop request and returns its reply.
func (f *updateFixture) call(method, params string) Message {
	f.t.Helper()
	id := json.RawMessage(`77`)
	f.out.Reset()
	f.b.handleMessage(&Message{JSONRPC: "2.0", ID: &id, Method: method, Params: json.RawMessage(params)})
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		for _, frame := range f.out.Frames() {
			var msg Message
			if json.Unmarshal([]byte(frame), &msg) == nil && msg.ID != nil && msg.Method == "" {
				return msg
			}
		}
	}
	f.t.Fatalf("no reply to %s", method)
	return Message{}
}

type updateOutcome struct {
	accepted bool
	reason   string
}

func (f *updateFixture) ask(ctx context.Context, requestID, version, caller string) <-chan updateOutcome {
	done := make(chan updateOutcome, 1)
	go func() {
		accepted, reason := f.b.requestAppUpdate(ctx, requestID, version, caller)
		done <- updateOutcome{accepted, reason}
	}()
	return done
}

func (f *updateFixture) outcome(done <-chan updateOutcome, want updateOutcome) {
	f.t.Helper()
	select {
	case got := <-done:
		if got != want {
			f.t.Errorf("answer %+v, want %+v", got, want)
		}
	case <-time.After(5 * time.Second):
		f.t.Fatal("no answer")
	}
}

func (f *updateFixture) desktopReplies(requestID string, accepted bool, reason string) {
	f.t.Helper()
	data, err := json.Marshal(map[string]any{"requestId": requestID, "accepted": accepted, "reason": reason})
	if err != nil {
		f.t.Fatal(err)
	}
	if msg := f.call("app:update-reply", string(data)); msg.Error != nil {
		f.t.Fatalf("app:update-reply: %+v", msg.Error)
	}
}

// accept runs one request through to the desktop's acceptance.
func (f *updateFixture) accept(requestID, caller string) {
	f.t.Helper()
	before := len(f.notifications())
	done := f.ask(context.Background(), requestID, "1.5.0", caller)
	f.waitNotifications(before + 1)
	f.desktopReplies(requestID, true, "")
	f.outcome(done, updateOutcome{true, ""})
}

func (f *updateFixture) gate(requestID string) (allowed, busy bool) {
	f.t.Helper()
	msg := f.call("app:get-update-gate", `{"requestId":"`+requestID+`"}`)
	var result struct {
		Allowed *bool `json:"allowed"`
		Busy    *bool `json:"busy"`
	}
	if err := json.Unmarshal(msg.Result, &result); err != nil || result.Allowed == nil || result.Busy == nil {
		f.t.Fatalf("gate reply %s %+v", msg.Result, msg.Error)
	}
	return *result.Allowed, *result.Busy
}

func TestAppUpdatePermission(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*updateFixture)
		caller string
		want   string
	}{
		"setting off":             {change: func(f *updateFixture) { f.set(&f.setting, `{"value":false}`) }, want: "disabled"},
		"setting unreadable":      {change: func(f *updateFixture) { f.set(&f.setting, "") }, want: "disabled"},
		"setting malformed":       {change: func(f *updateFixture) { f.set(&f.setting, `{"value":"yes"}`) }, want: "disabled"},
		"settings worker missing": {change: func(f *updateFixture) { f.b.settings = nil }, want: "disabled"},
		"caller not paired":       {caller: "stranger", want: "disabled"},
		"caller unpaired":         {change: (*updateFixture).unpair, want: "disabled"},
		"no app record":           {change: func(f *updateFixture) { f.b.appInfo = nil }, want: "unsupported"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUpdateFixture(t)
			if tc.change != nil {
				tc.change(f)
			}
			if tc.caller == "" {
				tc.caller = "peer"
			}
			f.outcome(f.ask(context.Background(), testUpdateID, "1.5.0", tc.caller), updateOutcome{false, tc.want})
			if got := f.notifications(); len(got) != 0 {
				t.Errorf("desktop was asked: %v", got)
			}
		})
	}

	t.Run("relayed request without a caller", func(t *testing.T) {
		f := newUpdateFixture(t)
		replies := make(chan json.RawMessage, 1)
		f.b.engineMgr = &rpcWorker{peer: newTelemetryProxyPeer(t, func(_ *Codec, msg *Message) {
			if msg.Method == "engine:settings-reply" {
				replies <- msg.Params
			}
		}).peer}
		raw := `{"id":"r1","method":"update-app","version":"1.5.0","request":{"requestId":"` + testUpdateID + `"}}`
		f.b.handleEngineSettingsReadFrom(f.b.engineMgr, json.RawMessage(raw))
		select {
		case got := <-replies:
			if !strings.Contains(string(got), `"result":{"accepted":false,"reason":"disabled"}`) {
				t.Errorf("reply %s", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no reply")
		}
		if got := f.notifications(); len(got) != 0 {
			t.Errorf("desktop was asked: %v", got)
		}
	})

	t.Run("notification", func(t *testing.T) {
		f := newUpdateFixture(t)
		f.b.store.Upsert(EnrichedNode{ID: "studio", HostUUID: "peer", ClusterUUID: "peer", PeerRecordID: "record", IdentityVerification: "verified"}, sourceScanner)
		f.accept(testUpdateID, "peer")
		f.out.Reset()
		done := f.ask(context.Background(), strings.Repeat("b", 32), "1.5.0", "")
		got := f.waitNotifications(1)
		want := `{"requestId":"` + strings.Repeat("b", 32) + `","version":"1.5.0","requestedBy":"","local":true}`
		if got[0] != want {
			t.Errorf("local notification %s, want %s", got[0], want)
		}
		f.desktopReplies(strings.Repeat("b", 32), false, "not-latest")
		f.outcome(done, updateOutcome{false, "not-latest"})

		f.out.Reset()
		done = f.ask(context.Background(), strings.Repeat("c", 32), "1.5.0", "peer")
		got = f.waitNotifications(1)
		want = `{"requestId":"` + strings.Repeat("c", 32) + `","version":"1.5.0","requestedBy":"studio","local":false}`
		if got[0] != want {
			t.Errorf("peer notification %s, want %s", got[0], want)
		}
		f.desktopReplies(strings.Repeat("c", 32), false, "run this")
		f.outcome(done, updateOutcome{false, "unavailable"})
	})

	t.Run("unpaired while the desktop decides", func(t *testing.T) {
		f := newUpdateFixture(t)
		done := f.ask(context.Background(), testUpdateID, "1.5.0", "peer")
		f.waitNotifications(1)
		f.unpair()
		f.desktopReplies(testUpdateID, true, "")
		f.outcome(done, updateOutcome{false, "disabled"})
		if allowed, _ := f.gate(testUpdateID); allowed {
			t.Error("gate allows the unpaired caller")
		}
	})
}

func TestAppUpdateRepeatAndTimeout(t *testing.T) {
	ctx := context.Background()
	other := strings.Repeat("d", 32)

	t.Run("repeat", func(t *testing.T) {
		f := newUpdateFixture(t)
		asking, cancel := context.WithCancel(ctx)
		first := f.ask(asking, testUpdateID, "1.5.0", "peer")
		f.waitNotifications(1)
		second := f.ask(ctx, testUpdateID, "1.5.0", "peer")
		f.outcome(f.ask(ctx, other, "1.5.0", "peer"), updateOutcome{false, "updating"})
		f.outcome(f.ask(ctx, testUpdateID, "1.6.0", "peer"), updateOutcome{false, "unavailable"})
		f.outcome(f.ask(ctx, testUpdateID, "1.5.0", ""), updateOutcome{false, "unavailable"})
		// The asking connection ends; the desktop's decision still counts.
		cancel()
		f.outcome(first, updateOutcome{false, "unavailable"})
		notified := f.notifications()
		f.desktopReplies(testUpdateID, true, "")
		f.outcome(second, updateOutcome{true, ""})
		f.out.Reset()
		f.outcome(f.ask(ctx, testUpdateID, "1.5.0", "peer"), updateOutcome{true, ""})
		if len(notified) != 1 || len(f.notifications()) != 0 {
			t.Errorf("desktop was asked again: %v %v", notified, f.notifications())
		}
		// A refused request does not replace the accepted one.
		done := f.ask(ctx, other, "1.5.0", "peer")
		f.waitNotifications(1)
		f.desktopReplies(other, false, "updating")
		f.outcome(done, updateOutcome{false, "updating"})
		if allowed, _ := f.gate(testUpdateID); !allowed {
			t.Error("the accepted request lost the gate")
		}
		if allowed, _ := f.gate(other); allowed {
			t.Error("a refused request passes the gate")
		}
	})

	t.Run("no reply", func(t *testing.T) {
		if settings.AppUpdateReplyBudget != 20*time.Second {
			t.Errorf("desktop wait is %s", settings.AppUpdateReplyBudget)
		}
		f := newUpdateFixture(t)
		f.b.appUpdates.replyWait = 100 * time.Millisecond
		f.outcome(f.ask(ctx, testUpdateID, "1.5.0", "peer"), updateOutcome{false, "unavailable"})
		f.desktopReplies(testUpdateID, true, "")
		if allowed, _ := f.gate(testUpdateID); allowed {
			t.Error("a late acceptance passes the gate")
		}
		f.out.Reset()
		f.outcome(f.ask(ctx, testUpdateID, "1.5.0", "peer"), updateOutcome{false, "unavailable"})
		if got := f.notifications(); len(got) != 0 {
			t.Errorf("desktop was asked again: %v", got)
		}
	})

	t.Run("accepted answer outlives many refusals", func(t *testing.T) {
		f := newUpdateFixture(t)
		f.accept(testUpdateID, "peer")
		for i := range 2 * appUpdateMemory {
			id := fmt.Sprintf("%032x", i+1)
			f.out.Reset()
			done := f.ask(ctx, id, "1.5.0", "peer")
			f.waitNotifications(1)
			f.desktopReplies(id, false, "check-failed")
			f.outcome(done, updateOutcome{false, "check-failed"})
		}
		if len(f.b.appUpdates.recent) > appUpdateMemory {
			t.Errorf("%d answers kept", len(f.b.appUpdates.recent))
		}
		f.out.Reset()
		f.outcome(f.ask(ctx, testUpdateID, "1.5.0", "peer"), updateOutcome{true, ""})
		if got := f.notifications(); len(got) != 0 {
			t.Errorf("desktop was asked again: %v", got)
		}
	})
}

func TestUpdateGate(t *testing.T) {
	t.Run("allowed", func(t *testing.T) {
		f := newUpdateFixture(t)
		if allowed, busy := f.gate(testUpdateID); allowed || busy {
			t.Errorf("unknown request: allowed %v busy %v", allowed, busy)
		}
		f.accept(testUpdateID, "peer")
		allowed := func() bool { a, _ := f.gate(testUpdateID); return a }
		if !allowed() {
			t.Fatal("accepted request is not allowed")
		}
		f.set(&f.setting, `{"value":false}`)
		if allowed() {
			t.Error("allowed with the setting off")
		}
		f.set(&f.setting, "")
		if allowed() {
			t.Error("allowed with the setting unreadable")
		}
		f.set(&f.setting, `{"value":true}`)
		f.unpair()
		if allowed() {
			t.Error("allowed for an unpaired caller")
		}
		restarted := newUpdateFixture(t)
		if a, _ := restarted.gate(testUpdateID); a {
			t.Error("allowed after a restart")
		}
		if msg := f.call("app:get-update-gate", `{"requestId":"x"}`); msg.Error == nil {
			t.Errorf("bad ID accepted: %s", msg.Result)
		}
	})

	t.Run("local", func(t *testing.T) {
		f := newUpdateFixture(t)
		f.set(&f.setting, `{"value":false}`)
		f.accept(testUpdateID, "")
		if allowed, _ := f.gate(testUpdateID); !allowed {
			t.Error("this Mac's own request needs the setting")
		}
	})

	t.Run("busy", func(t *testing.T) {
		f := newUpdateFixture(t)
		busy := func() bool { _, b := f.gate(testUpdateID); return b }
		job := func(id, origin, target, state string) {
			f.b.workloads.Apply(workloadstore.Incoming{Origin: origin, Engine: "ollama", RunID: "run", ID: id, State: state, CreatedAt: 1, ScheduledOn: target})
		}
		job("other", "peer", "third", "running")
		job("done", "local-node", "local-node", "completed")
		if busy() {
			t.Error("busy with no work of its own")
		}
		for id, nodes := range map[string][2]string{"here": {"peer", "local-node"}, "elsewhere": {"local-node", "peer"}} {
			job(id, nodes[0], nodes[1], "running")
			if !busy() {
				t.Errorf("not busy with a job %s", id)
			}
			job(id, nodes[0], nodes[1], "completed")
		}
		if busy() {
			t.Error("still busy after the jobs finished")
		}
		// A model download or engine install, as engine-manager reports them.
		f.set(&f.activity, `{"busy":true}`)
		if !busy() {
			t.Error("not busy during engine work")
		}
		for _, unreadable := range []string{"", `{}`, `{"busy":"no"}`} {
			f.set(&f.activity, unreadable)
			if !busy() {
				t.Errorf("not busy when engine-manager answers %q", unreadable)
			}
		}
		f.set(&f.activity, `{"busy":false}`)
		f.b.activeSettings = map[string]activeSettingsOperation{"op": {}}
		if !busy() {
			t.Error("not busy during a setting change")
		}
		f.b.activeSettings = nil
		if busy() {
			t.Error("busy with nothing running")
		}
		f.b.engineMgr = nil
		if !busy() {
			t.Error("not busy without engine-manager")
		}
	})
}
