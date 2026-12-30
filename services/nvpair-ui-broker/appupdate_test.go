// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"nvpair-shared/clustertrust"
	"nvpair-shared/clustertrusttest"
	settings "nvpair-shared/enginesettings"
	"nvpair-shared/jsonrpc"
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
	onRead   func(method string)
	reads    map[string]int
}

func newUpdateFixture(t *testing.T) *updateFixture {
	t.Helper()
	f := &updateFixture{t: t, out: &syncBuffer{}, clusterDir: t.TempDir(), setting: `{"value":true}`, activity: `{"busy":false}`, reads: map[string]int{}}
	clustertrusttest.Join(t, f.clusterDir, "fixture-cluster", "local-node", "peer")
	b := newManualTestBroker(t)
	b.mesh = clustertrust.Open(f.clusterDir)
	b.codec = NewCodec(writeOnlyReadWriter{f.out})
	b.workloads = workloadstore.New()
	b.appInfo = &noderec.AppInfo{Version: "1.4.0"}
	answer := func(want string, result *string) *rpcWorker {
		return &rpcWorker{peer: newTelemetryProxyPeer(t, func(c *Codec, msg *Message) {
			f.mu.Lock()
			f.reads[msg.Method]++
			hook := f.onRead
			f.mu.Unlock()
			if hook != nil {
				hook(msg.Method)
			}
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

// hook runs once, during the next read of method and before its reply.
func (f *updateFixture) hook(method string, run func()) {
	var once sync.Once
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onRead = func(got string) {
		if got == method {
			once.Do(run)
		}
	}
}

func (f *updateFixture) readCount(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[method]
}

// revoke drops this node's membership and keeps the peer's pin.
func (f *updateFixture) revoke() {
	if err := os.Remove(filepath.Join(f.clusterDir, "admission.json")); err != nil {
		f.t.Error(err)
	}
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
	before := len(f.out.Frames())
	f.b.handleMessage(&Message{JSONRPC: "2.0", ID: &id, Method: method, Params: json.RawMessage(params)})
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		for _, frame := range f.out.Frames()[before:] {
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
	noAnswer bool // an error: the caller learned nothing about the decision
}

func (f *updateFixture) ask(ctx context.Context, requestID, version, caller string) <-chan updateOutcome {
	done := make(chan updateOutcome, 1)
	go func() {
		accepted, reason, err := f.b.requestAppUpdate(ctx, requestID, version, caller)
		done <- updateOutcome{accepted, reason, err != nil}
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
	f.outcome(done, updateOutcome{accepted: true, reason: ""})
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

// waitOpen returns once a question is open.
func (f *updateFixture) waitOpen(open bool) {
	f.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		f.b.appUpdates.mu.Lock()
		got := f.b.appUpdates.open != nil
		f.b.appUpdates.mu.Unlock()
		if got == open {
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("open question never became %v", open)
		}
	}
}

// waitNaming returns once a request is blocked looking up the caller's name.
func (f *updateFixture) waitNaming() {
	f.t.Helper()
	stacks := make([]byte, 1<<20)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		for _, g := range strings.Split(string(stacks[:runtime.Stack(stacks, true)]), "\n\n") {
			if strings.Contains(g, "(*Broker).peerName(") && strings.Contains(g, "(*RWMutex).RLock(") {
				return
			}
		}
		if time.Now().After(deadline) {
			f.t.Fatal("the caller's name was never looked up")
		}
	}
}

// joinWatcher reports when a request starts waiting on an open question.
type joinWatcher struct {
	context.Context
	once   sync.Once
	joined chan struct{}
}

func (w *joinWatcher) Done() <-chan struct{} {
	var pc [1]uintptr
	runtime.Callers(2, pc[:])
	if frame, _ := runtime.CallersFrames(pc[:]).Next(); strings.HasSuffix(frame.Function, ".decideAppUpdate") {
		w.once.Do(func() { close(w.joined) })
	}
	return w.Context.Done()
}

type failingWriter struct{}

func (failingWriter) Read([]byte) (int, error)  { return 0, io.EOF }
func (failingWriter) Write([]byte) (int, error) { return 0, errors.New(writerMarker) }

// writerMarker stands for transport error text, which must reach no log or reply.
const writerMarker = "writer-error-marker"

// heldWriter keeps a frame past the admission wait, then fails it.
type heldWriter struct {
	writing chan struct{}
	fail    chan struct{}
}

func (heldWriter) Read([]byte) (int, error) { return 0, io.EOF }

func (w heldWriter) Write([]byte) (int, error) {
	close(w.writing)
	<-w.fail
	return 0, errors.New(writerMarker)
}

type doneWatcher struct {
	context.Context
	once    sync.Once
	watched chan struct{}
}

func (w *doneWatcher) Done() <-chan struct{} {
	w.once.Do(func() { close(w.watched) })
	return w.Context.Done()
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
		"membership gone":         {change: (*updateFixture).revoke, want: "disabled"},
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
			f.outcome(f.ask(context.Background(), testUpdateID, "1.5.0", tc.caller), updateOutcome{accepted: false, reason: tc.want})
			if got := f.notifications(); len(got) != 0 {
				t.Errorf("desktop was asked: %v", got)
			}
			paired := tc.caller == "peer" && name != "caller unpaired" && name != "membership gone"
			if n := f.readCount("settings/get-remote-app-updates"); !paired && n != 0 {
				t.Errorf("permission read %d times for a caller that is not paired", n)
			}
		})
	}

	for name, change := range map[string]func(*updateFixture){
		"unpaired":        (*updateFixture).unpair,
		"membership gone": (*updateFixture).revoke,
	} {
		t.Run(name+" while the permission is read", func(t *testing.T) {
			f := newUpdateFixture(t)
			f.b.appUpdates.replyWait = 100 * time.Millisecond
			f.hook("settings/get-remote-app-updates", func() { change(f) })
			f.outcome(f.ask(context.Background(), testUpdateID, "1.5.0", "peer"), updateOutcome{accepted: false, reason: "disabled"})
			if got := f.notifications(); len(got) != 0 {
				t.Errorf("desktop was asked: %v", got)
			}
		})
	}

	t.Run("asking connection ends during the permission read", func(t *testing.T) {
		f := newUpdateFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		f.hook("settings/get-remote-app-updates", cancel)
		f.outcome(f.ask(ctx, testUpdateID, "1.5.0", "peer"), updateOutcome{noAnswer: true})
		if got := f.notifications(); len(got) != 0 {
			t.Errorf("desktop was asked: %v", got)
		}
	})

	t.Run("lost relay", func(t *testing.T) {
		f := newUpdateFixture(t)
		replies := make(chan json.RawMessage, 1)
		worker := &rpcWorker{peer: newTelemetryProxyPeer(t, func(_ *Codec, msg *Message) {
			if msg.Method == "engine:settings-reply" {
				replies <- msg.Params
			}
		}).peer}
		activity := f.b.engineMgr
		f.b.engineMgr = worker
		defer func() { f.b.engineMgr = activity }()
		f.b.handleEngineSettingsReadFrom(worker, json.RawMessage(`{"id":"r1","method":"update-app","caller":"peer","version":"1.5.0","request":{"requestId":"`+testUpdateID+`"}}`))
		f.waitNotifications(1)
		f.b.settingsRelayMu.Lock()
		f.b.settingsCancels["r1"]()
		f.b.settingsRelayMu.Unlock()
		select {
		case got := <-replies:
			if !strings.Contains(string(got), `"error":`) || strings.Contains(string(got), "accepted") {
				t.Errorf("reply %s", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no reply")
		}
		f.desktopReplies(testUpdateID, false, "updating")
	})

	t.Run("relay budgets", func(t *testing.T) {
		for method, want := range map[string]time.Duration{
			settings.UpdateAppMethod:             25 * time.Second,
			"settings/get-engine-allow-lan-bind": 2 * time.Second,
			"prepare-start":                      settings.RelayBudget,
		} {
			if got := settingsRelayBudget(method); got != want {
				t.Errorf("%s budget %s, want %s", method, got, want)
			}
		}
	})

	t.Run("setting turned off while the desktop decides", func(t *testing.T) {
		f := newUpdateFixture(t)
		done := f.ask(context.Background(), testUpdateID, "1.5.0", "peer")
		f.waitNotifications(1)
		f.set(&f.setting, `{"value":false}`)
		f.desktopReplies(testUpdateID, true, "")
		f.outcome(done, updateOutcome{accepted: false, reason: "disabled"})
		f.set(&f.setting, `{"value":true}`)
		if allowed, _ := f.gate(testUpdateID); allowed {
			t.Error("gate allows an acceptance made with the setting off")
		}
	})

	t.Run("name only from a verified record", func(t *testing.T) {
		ask := func(f *updateFixture, want string) {
			t.Helper()
			done := f.ask(context.Background(), testUpdateID, "1.5.0", "peer")
			if got := f.waitNotifications(1)[0]; !strings.Contains(got, `"requestedBy":"`+want+`"`) {
				t.Errorf("requestedBy is not %q: %s", want, got)
			}
			f.desktopReplies(testUpdateID, false, "updating")
			f.outcome(done, updateOutcome{accepted: false, reason: "updating"})
		}

		f := newUpdateFixture(t)
		f.b.store.Upsert(EnrichedNode{ID: "spoof", HostUUID: "peer", ClusterUUID: "peer", PeerRecordID: "stale", IdentityVerification: "verified"}, sourceScanner)
		ask(f, "")

		f = newUpdateFixture(t)
		f.b.mesh.Refresh()
		f.b.store.Upsert(EnrichedNode{ID: "aaa-preview", HostUUID: "peer", PeerRecordID: noderec.PreviewRecordID("aaa-preview", "peer"), IdentityVerification: "unverified"}, sourceScanner)
		f.b.store.Upsert(EnrichedNode{ID: "zzz-real", HostUUID: "peer", ClusterUUID: "peer", PeerRecordID: f.b.mesh.PeerRecordID("peer"), IdentityVerification: "verified"}, sourceScanner)
		if rows := f.b.store.Snapshot(); len(rows) != 2 || rows[0].ID != "aaa-preview" || rows[0].HostUUID != "peer" || rows[1].ID != "zzz-real" {
			t.Fatalf("snapshot %+v", rows)
		}
		ask(f, "zzz-real")
	})

	for name, tc := range map[string]struct {
		change func(*updateFixture)
		want   updateOutcome
	}{
		"unpaired":        {(*updateFixture).unpair, updateOutcome{reason: "disabled"}},
		"membership gone": {(*updateFixture).revoke, updateOutcome{reason: "disabled"}},
	} {
		t.Run(name+" before the question is sent", func(t *testing.T) {
			f := newUpdateFixture(t)
			// The name lookup waits on the discovery store.
			f.b.store.mu.Lock()
			release := sync.OnceFunc(f.b.store.mu.Unlock)
			defer release()
			done := f.ask(context.Background(), testUpdateID, "1.5.0", "peer")
			f.waitNaming()
			tc.change(f)
			release()
			f.outcome(done, tc.want)
			f.waitOpen(false)
			if got := f.notifications(); len(got) != 0 {
				t.Errorf("desktop was asked: %v", got)
			}
		})
	}

	t.Run("asking connection ends before the question is sent", func(t *testing.T) {
		f := newUpdateFixture(t)
		f.b.store.mu.Lock()
		release := sync.OnceFunc(f.b.store.mu.Unlock)
		defer release()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := f.ask(ctx, testUpdateID, "1.5.0", "peer")
		f.waitNaming()
		cancel()
		release()
		f.outcome(done, updateOutcome{noAnswer: true})
		f.waitOpen(false)
		if got := f.notifications(); len(got) != 0 {
			t.Errorf("desktop was asked: %v", got)
		}
		f.accept(testUpdateID, "peer")
	})

	t.Run("every waiter gets an error when the asking connection has ended", func(t *testing.T) {
		f := newUpdateFixture(t)
		q := &appUpdateQuestion{requestID: testUpdateID, version: "1.5.0", caller: "peer",
			reply: make(chan noderec.AppUpdateAnswer, 1), done: make(chan struct{}), deadline: time.Now().Add(time.Minute)}
		f.b.appUpdates.open = q
		joining := &joinWatcher{Context: context.Background(), joined: make(chan struct{})}
		waiter := f.ask(joining, testUpdateID, "1.5.0", "peer")
		select {
		case <-joining.joined:
		case <-time.After(5 * time.Second):
			t.Fatal("the second request is not waiting")
		}
		ended, cancel := context.WithCancel(context.Background())
		cancel()
		f.b.askDesktopToUpdate(ended, q, "", time.Minute)
		f.outcome(waiter, updateOutcome{noAnswer: true})
		if got := f.notifications(); len(got) != 0 {
			t.Errorf("desktop was asked: %v", got)
		}
		f.accept(testUpdateID, "peer")
	})

	t.Run("this Mac's request ends before the question is sent", func(t *testing.T) {
		f := newUpdateFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		f.outcome(f.ask(ctx, testUpdateID, "1.5.0", ""), updateOutcome{noAnswer: true})
		f.waitOpen(false)
		if got := f.notifications(); len(got) != 0 {
			t.Errorf("desktop was asked: %v", got)
		}
		f.accept(testUpdateID, "")
	})

	for name, broken := range map[string]func() *Codec{
		"failed notification": func() *Codec { return NewCodec(failingWriter{}) },
		"notification on a closed connection": func() *Codec {
			codec := NewCodec(writeOnlyReadWriter{&syncBuffer{}})
			_ = codec.Close()
			return codec
		},
	} {
		t.Run(name, func(t *testing.T) {
			var logs syncBuffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(old)
			f := newUpdateFixture(t)
			working := f.b.codec
			f.b.codec = broken()
			_, _, err := f.b.requestAppUpdate(context.Background(), testUpdateID, "1.5.0", "peer")
			if err == nil || err.Error() != "desktop notification failed" {
				t.Errorf("error %v", err)
			}
			if out := strings.Join(logs.Frames(), "\n"); strings.Contains(out, writerMarker) {
				t.Errorf("log %s", out)
			}
			f.waitOpen(false)
			f.b.codec = working
			f.accept(testUpdateID, "peer")
		})
	}

	t.Run("queued notification write fails", func(t *testing.T) {
		var logs syncBuffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		defer slog.SetDefault(old)
		f := newUpdateFixture(t)
		f.b.appUpdates.replyWait = time.Minute
		working := f.b.codec
		held := heldWriter{writing: make(chan struct{}), fail: make(chan struct{})}
		f.b.codec = NewCodec(held)
		release := sync.OnceFunc(func() { close(held.fail) })
		defer release()
		first := make(chan error, 1)
		go func() {
			_, _, err := f.b.requestAppUpdate(context.Background(), testUpdateID, "1.5.0", "peer")
			first <- err
		}()
		select {
		case <-held.writing:
		case <-time.After(5 * time.Second):
			t.Fatal("the desktop was never asked")
		}
		joining := &joinWatcher{Context: context.Background(), joined: make(chan struct{})}
		second := f.ask(joining, testUpdateID, "1.5.0", "peer")
		select {
		case <-joining.joined:
		case <-time.After(5 * time.Second):
			t.Fatal("the second request is not waiting")
		}
		// Past the admission wait, Notify has reported the frame accepted.
		time.Sleep(10 * jsonrpc.WriteAdmissionWait)
		release()
		select {
		case err := <-first:
			if err == nil || err.Error() != "desktop notification failed" {
				t.Errorf("error %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no answer after the write failed")
		}
		f.outcome(second, updateOutcome{noAnswer: true})
		f.b.appUpdates.mu.Lock()
		open, recent := f.b.appUpdates.open, len(f.b.appUpdates.recent)
		f.b.appUpdates.mu.Unlock()
		if open != nil || recent != 0 {
			t.Errorf("open %v, remembered %d", open, recent)
		}
		if out := strings.Join(logs.Frames(), "\n"); strings.Contains(out, writerMarker) {
			t.Errorf("log %s", out)
		}
		f.b.codec = working
		f.accept(testUpdateID, "peer")
	})

	t.Run("membership gone while the desktop refuses", func(t *testing.T) {
		f := newUpdateFixture(t)
		done := f.ask(context.Background(), testUpdateID, "1.5.0", "peer")
		f.waitNotifications(1)
		f.revoke()
		f.desktopReplies(testUpdateID, false, "already-current")
		f.outcome(done, updateOutcome{accepted: false, reason: "disabled"})
	})

	t.Run("desktop reply is exact", func(t *testing.T) {
		f := newUpdateFixture(t)
		done := f.ask(context.Background(), testUpdateID, "1.5.0", "peer")
		f.waitNotifications(1)
		id := `"requestId":"` + testUpdateID + `"`
		for _, params := range []string{
			`{` + id + `}`,
			`{` + id + `,"accepted":null}`,
			`{` + id + `,"accepted":"yes"}`,
			`{` + id + `,"accepted":false,"accepted":true}`,
			`{` + id + `,"Accepted":true}`,
			`{` + id + `,"accepted":true,"extra":1}`,
		} {
			if msg := f.call("app:update-reply", params); msg.Error == nil {
				t.Errorf("accepted the reply %s", params)
			}
		}
		f.desktopReplies(testUpdateID, false, "updating")
		f.outcome(done, updateOutcome{accepted: false, reason: "updating"})
	})

	t.Run("reply is acknowledged after the decision", func(t *testing.T) {
		f := newUpdateFixture(t)
		done := f.ask(context.Background(), testUpdateID, "1.5.0", "peer")
		f.waitNotifications(1)
		reading, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		f.hook("settings/get-remote-app-updates", func() { close(reading); <-release })
		before := len(f.out.Frames())
		id := json.RawMessage(`78`)
		f.b.handleMessage(&Message{JSONRPC: "2.0", ID: &id, Method: "app:update-reply",
			Params: json.RawMessage(`{"requestId":"` + testUpdateID + `","accepted":true}`)})
		select {
		case <-reading:
		case <-time.After(5 * time.Second):
			t.Fatal("the permission was not read again before accepting")
		}
		flushAppInfoTestCodec(t, f.b.codec)
		for _, frame := range f.out.Frames()[before:] {
			if strings.Contains(frame, `"id":78`) {
				t.Errorf("acknowledged before the decision: %s", frame)
			}
		}
		unblock()
		f.outcome(done, updateOutcome{accepted: true, reason: ""})
	})

	t.Run("reply after the deadline", func(t *testing.T) {
		f := newUpdateFixture(t)
		f.b.appUpdates.replyWait = 300 * time.Millisecond
		done := f.ask(context.Background(), testUpdateID, "1.5.0", "")
		f.waitNotifications(1)
		f.b.appUpdates.mu.Lock()
		f.b.appUpdates.open.deadline = time.Now().Add(-time.Second)
		f.b.appUpdates.mu.Unlock()
		f.desktopReplies(testUpdateID, true, "")
		f.outcome(done, updateOutcome{accepted: false, reason: "unavailable"})
	})

	t.Run("log", func(t *testing.T) {
		var logs syncBuffer
		old := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		defer slog.SetDefault(old)
		f := newUpdateFixture(t)
		f.outcome(f.ask(context.Background(), "typed by a peer", "1.5.0", "peer"), updateOutcome{accepted: false, reason: "unavailable"})
		out := strings.Join(logs.Frames(), "\n")
		if strings.Contains(out, "typed by a peer") || strings.Contains(out, "accepted=") {
			t.Errorf("log %s", out)
		}
	})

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
		f.b.mesh.Refresh()
		f.b.store.Upsert(EnrichedNode{ID: "studio", HostUUID: "peer", ClusterUUID: "peer", PeerRecordID: f.b.mesh.PeerRecordID("peer"), IdentityVerification: "verified"}, sourceScanner)
		f.accept(testUpdateID, "peer")
		f.out.Reset()
		done := f.ask(context.Background(), strings.Repeat("b", 32), "1.5.0", "")
		got := f.waitNotifications(1)
		want := `{"requestId":"` + strings.Repeat("b", 32) + `","version":"1.5.0","requestedBy":"","local":true}`
		if got[0] != want {
			t.Errorf("local notification %s, want %s", got[0], want)
		}
		f.desktopReplies(strings.Repeat("b", 32), false, "not-latest")
		f.outcome(done, updateOutcome{accepted: false, reason: "not-latest"})

		f.out.Reset()
		done = f.ask(context.Background(), strings.Repeat("c", 32), "1.5.0", "peer")
		got = f.waitNotifications(1)
		want = `{"requestId":"` + strings.Repeat("c", 32) + `","version":"1.5.0","requestedBy":"studio","local":false}`
		if got[0] != want {
			t.Errorf("peer notification %s, want %s", got[0], want)
		}
		f.desktopReplies(strings.Repeat("c", 32), false, "run this")
		f.outcome(done, updateOutcome{accepted: false, reason: "unavailable"})
	})

	t.Run("unpaired while the desktop decides", func(t *testing.T) {
		f := newUpdateFixture(t)
		done := f.ask(context.Background(), testUpdateID, "1.5.0", "peer")
		f.waitNotifications(1)
		f.unpair()
		f.desktopReplies(testUpdateID, true, "")
		f.outcome(done, updateOutcome{accepted: false, reason: "disabled"})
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
		f.outcome(f.ask(ctx, other, "1.5.0", "peer"), updateOutcome{accepted: false, reason: "updating"})
		f.outcome(f.ask(ctx, testUpdateID, "1.6.0", "peer"), updateOutcome{accepted: false, reason: "unavailable"})
		f.outcome(f.ask(ctx, testUpdateID, "1.5.0", ""), updateOutcome{accepted: false, reason: "unavailable"})
		// The asking connection ends; the desktop's decision still counts.
		cancel()
		f.outcome(first, updateOutcome{noAnswer: true})
		f.desktopReplies(testUpdateID, true, "")
		f.outcome(second, updateOutcome{accepted: true, reason: ""})
		f.outcome(f.ask(ctx, testUpdateID, "1.5.0", "peer"), updateOutcome{accepted: true, reason: ""})
		if got := f.notifications(); len(got) != 1 {
			t.Errorf("desktop was asked again: %v", got)
		}
		// A refused request does not replace the accepted one.
		done := f.ask(ctx, other, "1.5.0", "peer")
		f.waitNotifications(2)
		f.desktopReplies(other, false, "updating")
		f.outcome(done, updateOutcome{accepted: false, reason: "updating"})
		f.outcome(f.ask(ctx, other, "1.5.0", "peer"), updateOutcome{accepted: false, reason: "updating"})
		if got := f.notifications(); len(got) != 2 {
			t.Errorf("desktop was asked about a refused request again: %v", got)
		}
		if allowed, _ := f.gate(testUpdateID); !allowed {
			t.Error("the accepted request lost the gate")
		}
		if allowed, _ := f.gate(other); allowed {
			t.Error("a refused request passes the gate")
		}
	})

	t.Run("second waiter on an open question", func(t *testing.T) {
		f := newUpdateFixture(t)
		first := f.ask(ctx, testUpdateID, "1.5.0", "")
		f.waitNotifications(1)
		// A local request reads no permission, so only the wait asks for Done.
		waiting := &doneWatcher{Context: ctx, watched: make(chan struct{})}
		second := f.ask(waiting, testUpdateID, "1.5.0", "")
		select {
		case <-waiting.watched:
		case <-time.After(5 * time.Second):
			t.Fatal("the second request is not waiting")
		}
		f.desktopReplies(testUpdateID, true, "")
		f.outcome(first, updateOutcome{accepted: true, reason: ""})
		f.outcome(second, updateOutcome{accepted: true, reason: ""})
		if got := f.notifications(); len(got) != 1 {
			t.Errorf("desktop was asked again: %v", got)
		}
	})

	t.Run("no reply", func(t *testing.T) {
		if settings.AppUpdateReplyBudget != 20*time.Second {
			t.Errorf("desktop wait is %s", settings.AppUpdateReplyBudget)
		}
		f := newUpdateFixture(t)
		f.b.appUpdates.replyWait = 100 * time.Millisecond
		f.outcome(f.ask(ctx, testUpdateID, "1.5.0", "peer"), updateOutcome{accepted: false, reason: "unavailable"})
		f.desktopReplies(testUpdateID, true, "")
		if allowed, _ := f.gate(testUpdateID); allowed {
			t.Error("a late acceptance passes the gate")
		}
		f.out.Reset()
		f.outcome(f.ask(ctx, testUpdateID, "1.5.0", "peer"), updateOutcome{accepted: false, reason: "unavailable"})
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
			f.outcome(done, updateOutcome{accepted: false, reason: "check-failed"})
		}
		if len(f.b.appUpdates.recent) > appUpdateMemory {
			t.Errorf("%d answers kept", len(f.b.appUpdates.recent))
		}
		f.out.Reset()
		f.outcome(f.ask(ctx, testUpdateID, "1.5.0", "peer"), updateOutcome{accepted: true, reason: ""})
		if got := f.notifications(); len(got) != 0 {
			t.Errorf("desktop was asked again: %v", got)
		}
	})
}

// Update waits don't take any of the 128 slots of ordinary settings requests.
func TestAppUpdateRelayCapacity(t *testing.T) {
	f := newUpdateFixture(t)
	replies := make(chan string, 256)
	worker := &rpcWorker{peer: newTelemetryProxyPeer(t, func(_ *Codec, msg *Message) {
		if msg.Method == "engine:settings-reply" {
			replies <- string(msg.Params)
		}
	}).peer}
	f.b.engineMgr = worker // the broker replies to relayed settings requests here
	op := f.b.portOperation("ollama")
	op.mu.Lock()
	var running []string
	relay := func(id, method, request string) {
		f.b.handleEngineSettingsReadFrom(worker, json.RawMessage(`{"id":"`+id+`","method":"`+method+`","caller":"peer","version":"1.5.0","request":`+request+`}`))
	}
	next := func() string {
		t.Helper()
		select {
		case got := <-replies:
			return got
		case <-time.After(5 * time.Second):
			t.Fatal("no reply")
			return ""
		}
	}
	cancel := func(ids ...string) {
		t.Helper()
		f.b.settingsRelayMu.Lock()
		for _, id := range ids {
			if stop := f.b.settingsCancels[id]; stop != nil {
				stop()
			}
		}
		f.b.settingsRelayMu.Unlock()
	}
	defer func() {
		cancel(running...)
		deadline := time.Now().Add(10 * time.Second)
		for n := 1; n > 0 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			f.b.settingsRelayMu.Lock()
			n = len(f.b.settingsCancels)
			f.b.settingsRelayMu.Unlock()
		}
		op.mu.Unlock()
	}()
	update := func(id string) {
		running = append(running, id)
		relay(id, settings.UpdateAppMethod, `{"requestId":"`+testUpdateID+`"}`)
	}
	ordinary := func(id string) {
		running = append(running, id)
		relay(id, "apply", `{"engine":"ollama","requestId":"`+id+`","expectedRevision":1}`)
	}
	refused := func(id string) {
		t.Helper()
		if got := next(); !strings.Contains(got, `"id":"`+id+`"`) || !strings.Contains(got, "too many") {
			t.Errorf("%s was not refused: %s", id, got)
		}
	}
	// A slot is freed just after its reply is sent.
	waiting := func(want int) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			f.b.settingsRelayMu.Lock()
			n := len(f.b.settingsCancels)
			f.b.settingsRelayMu.Unlock()
			if n == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d requests waiting, want %d", n, want)
			}
		}
	}
	// The bind permission is read at once, so it shows whether a slot is free.
	bind := func(id string, full bool) {
		t.Helper()
		relay(id, "settings/get-engine-allow-lan-bind", `{}`)
		if got := next(); !strings.Contains(got, `"id":"`+id+`"`) || strings.Contains(got, "too many") != full {
			t.Errorf("bind read %s with the limit full=%v: %s", id, full, got)
		}
	}

	for i := range 4 {
		update(fmt.Sprintf("update-%d", i))
	}
	f.waitNotifications(1)
	update("update-over")
	refused("update-over")
	for i := range 127 {
		ordinary(fmt.Sprintf("apply-%d", i))
	}
	bind("bind-free", false)
	waiting(131)
	ordinary("apply-127")
	bind("bind-full", true)
	ordinary("apply-over")
	refused("apply-over")

	cancel("update-0", "update-1", "update-2", "update-3")
	for range 4 {
		if got := next(); !strings.Contains(got, `"id":"update-`) || strings.Contains(got, "accepted") {
			t.Errorf("canceled update: %s", got)
		}
	}
	waiting(128)
	ordinary("apply-after")
	refused("apply-after")
	bind("bind-after", true)
	update("update-again")
	cancel("update-again")
	if got := next(); !strings.Contains(got, `"id":"update-again"`) || strings.Contains(got, "too many") {
		t.Errorf("update after the slots were freed: %s", got)
	}
	f.desktopReplies(testUpdateID, false, "updating")
}

func TestUpdateGateProxyActivity(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		busy        bool
	}{
		{"busy", `{"busy":true}`, true},
		{"idle", `{"busy":false}`, false},
		{"missing_boolean", `{}`, true},
		{"null_boolean", `{"busy":null}`, true},
		{"error", "", true},
		{"absent", "", false},
		{"exited", "", false},
		{"disconnected_but_running", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpdateFixture(t)
			switch tc.name {
			case "absent":
			case "exited":
				done := make(chan struct{})
				close(done)
				f.b.proxy = &proxyProcess{done: done}
			case "disconnected_but_running":
				f.b.proxy = &proxyProcess{done: make(chan struct{})}
			default:
				f.b.proxy = newTelemetryProxyPeer(t, func(c *Codec, msg *Message) {
					if msg.Method != "proxy/get-activity" {
						t.Errorf("unexpected proxy request %q", msg.Method)
						_ = c.RespondError(msg.ID, -32601, "unknown request")
					} else if tc.reply == "" {
						_ = c.RespondError(msg.ID, -32000, "not available")
					} else {
						_ = c.Respond(msg.ID, json.RawMessage(tc.reply))
					}
				})
			}
			if got := f.b.busyForUpdate(context.Background()); got != tc.busy {
				t.Errorf("busyForUpdate = %v, want %v", got, tc.busy)
			}
		})
	}
}

func TestUpdateGateParallelHungProxies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newUpdateFixture(t)
		arrived := make(chan string, 4)
		makeProxy := func(name string, hung bool) *proxyProcess {
			return newTelemetryProxyPeer(t, func(c *Codec, msg *Message) {
				if msg.Method != "proxy/get-activity" {
					t.Errorf("unexpected proxy request %q", msg.Method)
				}
				arrived <- name
				if !hung {
					_ = c.Respond(msg.ID, map[string]bool{"busy": false})
				}
			})
		}
		f.b.proxy = makeProxy("ollama", true)
		f.b.lmstudioProxy = makeProxy("lmstudio", true)
		f.b.omlxProxy = makeProxy("omlx", false)
		f.b.llamacppProxy = makeProxy("llamacpp", false)
		const limit = 50 * time.Millisecond
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		started := time.Now()
		result := make(chan bool, 1)
		go func() { result <- f.b.busyForUpdate(ctx) }()
		synctest.Wait()
		if n := len(arrived); n != 4 {
			t.Errorf("contacted %d proxies before the deadline, want 4", n)
		}
		if !<-result || time.Since(started) != limit {
			t.Errorf("hung proxies did not report busy at the single %s deadline", limit)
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

	for name, change := range map[string]struct {
		during string
		change func(*updateFixture)
	}{
		"unpaired during the activity read":    {"engine:get-activity", (*updateFixture).unpair},
		"setting off during the activity read": {"engine:get-activity", func(f *updateFixture) { f.set(&f.setting, `{"value":false}`) }},
		"unpaired during the permission read":  {"settings/get-remote-app-updates", (*updateFixture).unpair},
		"replaced during the permission read": {"settings/get-remote-app-updates", func(f *updateFixture) {
			f.b.appUpdates.mu.Lock()
			f.b.appUpdates.accepted = &appUpdateQuestion{requestID: strings.Repeat("e", 32)}
			f.b.appUpdates.mu.Unlock()
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUpdateFixture(t)
			f.accept(testUpdateID, "peer")
			f.hook(change.during, func() { change.change(f) })
			if allowed, _ := f.gate(testUpdateID); allowed {
				t.Error("allowed")
			}
		})
	}

	t.Run("a later acceptance replaces the first", func(t *testing.T) {
		f := newUpdateFixture(t)
		later := strings.Repeat("f", 32)
		f.accept(testUpdateID, "peer")
		f.accept(later, "peer")
		if allowed, _ := f.gate(testUpdateID); allowed {
			t.Error("the replaced request passes")
		}
		if allowed, _ := f.gate(later); !allowed {
			t.Error("the latest request does not pass")
		}
	})

	t.Run("job starting during the activity read", func(t *testing.T) {
		f := newUpdateFixture(t)
		f.hook("engine:get-activity", func() {
			f.b.workloads.Apply(workloadstore.Incoming{Origin: "peer", Engine: "ollama", RunID: "run", ID: "late", State: "running", CreatedAt: 1, ScheduledOn: "local-node"})
		})
		if _, busy := f.gate(testUpdateID); !busy {
			t.Error("not busy with a job that started during the check")
		}
	})

	t.Run("setting change waiting to start", func(t *testing.T) {
		f := newUpdateFixture(t)
		op := f.b.portOperation("ollama")
		op.mu.Lock()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := f.b.applyEngineSettings(ctx, settings.Request{Engine: "ollama", RequestID: "r", ExpectedRevision: 1}, "")
			done <- err
		}()
		defer func() {
			cancel()
			if err := <-done; err == nil {
				t.Error("the blocked change succeeded")
			}
			op.mu.Unlock()
			if _, busy := f.gate(testUpdateID); busy {
				t.Error("still busy after the change ended")
			}
		}()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			if _, busy := f.gate(testUpdateID); busy {
				return
			}
			if time.Now().After(deadline) {
				t.Error("not busy during a setting change")
				return
			}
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
