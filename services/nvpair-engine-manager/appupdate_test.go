// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"nvpair-shared/clustertrust"
	"nvpair-shared/clustertrusttest"
	settings "nvpair-shared/enginesettings"
	"nvpair-shared/noderec"
)

var updateID = strings.Repeat("a1", 16)

func updateBody() string { return `{"requestId":"` + updateID + `","version":"1.5.0"}` }

// lockedBuffer collects the manager's JSON-RPC output from several goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Read([]byte) (int, error) { return 0, io.EOF }

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// reply waits for the response to request id.
func (b *lockedBuffer) reply(t *testing.T, id string) Message {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		for _, line := range strings.Split(b.String(), "\n") {
			var msg Message
			if json.Unmarshal([]byte(line), &msg) == nil && msg.ID != nil && string(*msg.ID) == id && msg.Method == "" {
				return msg
			}
		}
	}
	t.Fatalf("no reply to request %s: %s", id, b.String())
	return Message{}
}

func request(id, method, params string) *Message {
	raw := json.RawMessage(id)
	return &Message{JSONRPC: "2.0", ID: &raw, Method: method, Params: json.RawMessage(params)}
}

func TestAppUpdateNeedsPinnedPeer(t *testing.T) {
	a, certA := settingsMesh(t, "a")
	b, certB := settingsMesh(t, "b")
	stranger, _ := settingsMesh(t, "stranger")
	settingsPin(t, a, "b", certB)
	settingsPin(t, b, "a", certA)
	settingsPin(t, stranger, "a", certA)
	admit := func() { clustertrusttest.WriteAdmission(t, a, "fixture-cluster", 1) }
	admit()
	mesh := clustertrust.Open(a)

	var mu sync.Mutex
	var asked []string
	answer := func() (json.RawMessage, error) { return json.RawMessage(`{"accepted":true}`), nil }
	wait := func(context.Context) {}
	ex := &Executor{}
	ex.appUpdateParent = func(ctx context.Context, requestID, version, caller string) (json.RawMessage, error) {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > settings.AppUpdateRelayBudget ||
			time.Until(deadline) < settings.AppUpdateRelayBudget-2*time.Second {
			t.Errorf("broker wait is not bounded by %s", settings.AppUpdateRelayBudget)
		}
		mu.Lock()
		asked = append(asked, caller+" "+requestID+" "+version)
		reply, pause := answer, wait
		mu.Unlock()
		pause(ctx)
		return reply()
	}
	server := httptest.NewUnstartedServer((&controlServer{exec: ex, mesh: mesh}).mux())
	server.TLS = mesh.ServerTLSConfig()
	server.StartTLS()
	defer server.Close()

	send := func(client *http.Client, method, url, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, url, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer res.Body.Close()
		data, _ := io.ReadAll(res.Body)
		return res.StatusCode, strings.TrimSpace(string(data))
	}
	pinned := func(dir string) *http.Client {
		config, ok := clustertrust.Open(dir).ClientTLSConfig("a")
		if !ok {
			t.Fatal("pin unavailable")
		}
		transport := &http.Transport{TLSClientConfig: config}
		t.Cleanup(transport.CloseIdleConnections)
		return &http.Client{Transport: transport, Timeout: 10 * time.Second}
	}
	anonymous := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	url := server.URL + appUpdatePath
	refused := func(name string, code int) {
		t.Helper()
		if code == http.StatusOK {
			t.Errorf("%s was accepted", name)
		}
	}
	code, _ := send(http.DefaultClient, http.MethodPost, "http://"+strings.TrimPrefix(url, "https://"), updateBody())
	refused("plain HTTP", code)
	code, _ = send(anonymous, http.MethodPost, url, updateBody())
	refused("no client certificate", code)
	code, _ = send(pinned(stranger), http.MethodPost, url, updateBody())
	refused("unpinned certificate", code)

	peer := pinned(b)
	for name, bad := range map[string]string{
		"extra field":   `{"requestId":"` + updateID + `","version":"1.5.0","url":"https://example.invalid/x"}`,
		"wrong case":    `{"RequestID":"` + updateID + `","version":"1.5.0"}`,
		"trailing data": updateBody() + `{}`,
		"missing":       `{"version":"1.5.0"}`,
		"bad version":   `{"requestId":"` + updateID + `","version":"1.5"}`,
		"bad id":        `{"requestId":"ABC","version":"1.5.0"}`,
		"not an object": `[]`,
		"over 4 KiB":    updateBody() + strings.Repeat(" ", 4096),
		"duplicate key": `{"requestId":"` + updateID + `","version":"1.4.0","version":"1.5.0"}`,
	} {
		code, body := send(peer, http.MethodPost, url, bad)
		if code != http.StatusBadRequest {
			t.Errorf("%s: HTTP %d %s, want 400", name, code, body)
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		if code, _ := send(peer, method, url, updateBody()); code != http.StatusMethodNotAllowed {
			t.Errorf("%s: HTTP %d, want 405", method, code)
		}
	}
	if len(asked) != 0 {
		t.Fatalf("the broker was asked for a refused request: %v", asked)
	}

	for reply, want := range map[string]string{
		`{"accepted":true}`:                        `{"accepted":true}`,
		`{"accepted":true,"reason":"disabled"}`:    `{"accepted":true}`,
		`{"accepted":false,"reason":"not-latest"}`: `{"accepted":false,"reason":"not-latest"}`,
		`{"accepted":false,"reason":"run this"}`:   `{"accepted":false,"reason":"unavailable"}`,
		`{"accepted":false}`:                       `{"accepted":false,"reason":"unavailable"}`,
	} {
		mu.Lock()
		answer = func() (json.RawMessage, error) { return json.RawMessage(reply), nil }
		mu.Unlock()
		if code, got := send(peer, http.MethodPost, url, updateBody()); code != http.StatusOK || got != want {
			t.Errorf("broker reply %s: HTTP %d %s, want %s", reply, code, got, want)
		}
	}
	if asked[0] != "b "+updateID+" 1.5.0" {
		t.Fatalf("broker was asked %q, want the peer's own ID", asked[0])
	}
	for name, reply := range map[string]func() (json.RawMessage, error){
		"broker failure": func() (json.RawMessage, error) { return nil, errors.New("broker gone") },
		"nonsense":       func() (json.RawMessage, error) { return json.RawMessage(`nonsense`), nil },
		"no answer":      func() (json.RawMessage, error) { return json.RawMessage(`{}`), nil },
	} {
		mu.Lock()
		answer = reply
		mu.Unlock()
		if code, got := send(peer, http.MethodPost, url, updateBody()); code != http.StatusServiceUnavailable || strings.Contains(got, "accepted") || strings.Contains(got, "broker gone") {
			t.Errorf("%s: HTTP %d %s, want 503", name, code, got)
		}
	}

	// Repeats of an open question hold only a few relay slots.
	const limit = 4
	held4 := make(chan struct{})
	release := sync.OnceFunc(func() { close(held4) })
	defer release()
	mu.Lock()
	answer = func() (json.RawMessage, error) { return json.RawMessage(`{"accepted":true}`), nil }
	wait = func(context.Context) { <-held4 }
	held := len(asked)
	mu.Unlock()
	codes := make(chan int, limit)
	for range limit {
		go func() {
			code, _ := send(peer, http.MethodPost, url, updateBody())
			codes <- code
		}()
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		mu.Lock()
		n := len(asked) - held
		mu.Unlock()
		if n == limit {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d requests reached the broker", n)
		}
	}
	overflow := make(chan int, 1)
	go func() {
		code, _ := send(peer, http.MethodPost, url, updateBody())
		overflow <- code
	}()
	select {
	case code := <-overflow:
		if code != http.StatusServiceUnavailable {
			t.Errorf("one request too many: HTTP %d, want 503", code)
		}
	case <-time.After(3 * time.Second):
		t.Error("one request too many waited for the broker")
	}
	release()
	for range limit {
		if code := <-codes; code != http.StatusOK {
			t.Errorf("held request: HTTP %d", code)
		}
	}
	mu.Lock()
	wait = func(context.Context) {}
	mu.Unlock()
	if code, _ := send(peer, http.MethodPost, url, updateBody()); code != http.StatusOK {
		t.Errorf("after the held requests ended: HTTP %d", code)
	}

	// Membership lost while the broker decides, with the pin kept.
	for name, tc := range map[string]struct {
		reply func() (json.RawMessage, error)
		code  int
		body  string
	}{
		"accepted": {func() (json.RawMessage, error) { return json.RawMessage(`{"accepted":true}`), nil },
			http.StatusOK, `{"accepted":false,"reason":"disabled"}`},
		"refused": {func() (json.RawMessage, error) {
			return json.RawMessage(`{"accepted":false,"reason":"already-current"}`), nil
		}, http.StatusOK, `{"accepted":false,"reason":"disabled"}`},
		"no decision": {func() (json.RawMessage, error) { return nil, errors.New("broker gone") },
			http.StatusServiceUnavailable, "no answer yet"},
	} {
		admit()
		mu.Lock()
		answer = tc.reply
		wait = func(context.Context) {
			if err := os.Remove(filepath.Join(a, "admission.json")); err != nil {
				t.Error(err)
			}
		}
		mu.Unlock()
		if code, got := send(peer, http.MethodPost, url, updateBody()); code != tc.code || got != tc.body {
			t.Errorf("membership lost, %s: HTTP %d %s, want %d %s", name, code, got, tc.code, tc.body)
		}
	}
	admit()

	// A peer removed while the question is open gets no answer.
	mu.Lock()
	answer = func() (json.RawMessage, error) { return json.RawMessage(`{"accepted":true}`), nil }
	wait = func(ctx context.Context) {
		if err := os.Remove(filepath.Join(a, "trusted", "b.json")); err != nil {
			t.Error(err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			t.Error("removal did not cancel the wait")
		}
	}
	mu.Unlock()
	code, _ = send(peer, http.MethodPost, url, updateBody())
	refused("peer removed while waiting", code)
	mu.Lock()
	wait = func(context.Context) {}
	before := len(asked)
	mu.Unlock()
	code, _ = send(peer, http.MethodPost, url, updateBody())
	refused("removed peer", code)
	if len(asked) != before {
		t.Fatal("the broker was asked for a removed peer")
	}
}

func TestRemoteUpdateAppNeedsVerifiedPeer(t *testing.T) {
	serverCert, serverKey := mintLeaf(t, "uuid-server")
	callerCert, callerKey := mintLeaf(t, "uuid-caller")
	serverMesh := clustertrust.Open(clusterDirFor(t, serverCert, serverKey, map[string][]byte{"uuid-caller": callerCert}))
	callerMesh := clustertrust.Open(clusterDirFor(t, callerCert, callerKey, map[string][]byte{"uuid-server": serverCert}))

	var mu sync.Mutex
	var connections int
	var received []string
	status, reply := http.StatusOK, `{"accepted":true}`
	var stall bool
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		stalled := stall
		defer func() {
			mu.Unlock()
			if stalled {
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}
		}()
		received = append(received, r.Method+" "+r.URL.Path+" "+string(data))
		if status == http.StatusTemporaryRedirect {
			w.Header().Set("Location", "/elsewhere")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	srv.TLS = serverMesh.ServerTLSConfig()
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			mu.Lock()
			connections++
			mu.Unlock()
		}
	}
	srv.StartTLS()
	defer srv.Close()

	var out lockedBuffer
	m := NewManager(NewCodec(&out), &Executor{progress: newProgressHub()}, callerMesh)
	defer m.remoteHTTP.CloseIdle()
	setPeer := func(verification string) {
		m.peers.set([]noderec.DirectoryNode{{HostUUID: "target", ClusterUUID: "uuid-server", IP: "127.0.0.1", Trusted: true,
			PeerRecordID: "record", IdentityVerification: verification,
			Services: map[noderec.ServiceKey]noderec.ServiceStatus{noderec.ServiceEngineControl: {Port: listenerPort(t, srv)}}}})
	}
	next := 0
	ask := func(params string) Message {
		t.Helper()
		next++
		id := strings.Repeat("1", next)
		m.handleMessage(context.Background(), request(id, "engine:remote-update-app", params))
		return out.reply(t, id)
	}
	params := `{"node":"target","requestId":"` + updateID + `","version":"1.5.0"}`

	setPeer("verified")
	unknown := ask(strings.Replace(params, "target", "nobody", 1))
	setPeer("unverified")
	unverified := ask(params)
	setPeer("verified")
	for name, msg := range map[string]Message{
		"unknown":     unknown,
		"unverified":  unverified,
		"no node":     ask(`{"requestId":"` + updateID + `","version":"1.5.0"}`),
		"bad id":      ask(`{"node":"target","requestId":"x","version":"1.5.0"}`),
		"bad version": ask(`{"node":"target","requestId":"` + updateID + `","version":"v1.5.0"}`),
	} {
		if msg.Error == nil {
			t.Errorf("%s was not refused: %s", name, msg.Result)
		}
	}
	mu.Lock()
	if connections != 0 {
		t.Fatalf("refused requests opened %d connections", connections)
	}
	mu.Unlock()

	const (
		busy       = "update request failed: the device is busy, try again"
		unexpected = "update request failed: unexpected response"
	)
	for _, tc := range []struct {
		status             int
		reply, want, error string
	}{
		{200, `{"accepted":true}`, `{"accepted":true}`, ""},
		{200, `{"accepted":false,"reason":"updating"}`, `{"accepted":false,"reason":"updating"}`, ""},
		{200, `{"accepted":true,"reason":"updating"}`, `{"accepted":true}`, ""},
		{200, `{"accepted":false,"reason":"<b>"}`, `{"accepted":false,"reason":"unavailable"}`, ""},
		{200, `{"accepted":true,"pad":"` + strings.Repeat("x", 4096) + `"}`, "", unexpected},
		{200, `{"accepted":false,"accepted":true}`, "", unexpected},
		{200, `{"accepted":null}`, "", unexpected},
		{200, `{}`, "", unexpected},
		{200, `[]`, "", unexpected},
		{404, `404 page not found`, `{"accepted":false,"reason":"unsupported"}`, ""},
		{503, `secret detail`, "", busy},
		{500, `{"accepted":true}`, "", unexpected},
		{307, ``, "", unexpected},
	} {
		mu.Lock()
		status, reply, received = tc.status, tc.reply, nil
		mu.Unlock()
		msg := ask(params)
		if tc.want == "" {
			if msg.Error == nil || msg.Error.Message != tc.error {
				t.Errorf("HTTP %d %.40s: result %s error %+v, want error %q", tc.status, tc.reply, msg.Result, msg.Error, tc.error)
			}
		} else if string(msg.Result) != tc.want {
			t.Errorf("HTTP %d %.40s: result %s error %+v, want %s", tc.status, tc.reply, msg.Result, msg.Error, tc.want)
		}
		mu.Lock()
		if len(received) != 1 || received[0] != "POST "+appUpdatePath+" "+updateBody() {
			t.Errorf("HTTP %d: peer received %q", tc.status, received)
		}
		mu.Unlock()
	}

	// The answer arrives but the response never ends.
	mu.Lock()
	status, reply, stall = 200, `{"accepted":true}`, true
	mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	m.handleMessage(ctx, request("99999999999999999999", "engine:remote-update-app", params))
	if msg := out.reply(t, "99999999999999999999"); msg.Error == nil || msg.Error.Message != "update request failed: no answer from the device" {
		t.Errorf("unfinished response: result %s error %+v", msg.Result, msg.Error)
	}

	// Nothing listens: the error names no address.
	srv.Close()
	msg := ask(params)
	if msg.Error == nil || msg.Error.Message != "update request failed: no answer from the device" {
		t.Errorf("unreachable peer: result %s error %+v", msg.Result, msg.Error)
	}
}

func TestActivityCountsOutboundWork(t *testing.T) {
	serverCert, serverKey := mintLeaf(t, "uuid-server")
	callerCert, callerKey := mintLeaf(t, "uuid-caller")
	serverMesh := clustertrust.Open(clusterDirFor(t, serverCert, serverKey, map[string][]byte{"uuid-caller": callerCert}))
	callerMesh := clustertrust.Open(clusterDirFor(t, callerCert, callerKey, map[string][]byte{"uuid-server": serverCert}))

	entered := make(chan struct{}, 1)
	release := make(chan struct{}, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		entered <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	srv.TLS = serverMesh.ServerTLSConfig()
	srv.StartTLS()
	defer srv.Close()

	var out lockedBuffer
	ex := NewExecutor(NewRegistry(), NewReporter(nil), func(string, any) {}, privateDir(t))
	m := NewManager(NewCodec(&out), ex, callerMesh)
	defer m.remoteHTTP.CloseIdle()
	m.peers.set([]noderec.DirectoryNode{{HostUUID: "target", ClusterUUID: "uuid-server", IP: "127.0.0.1", Trusted: true,
		PeerRecordID: "record", IdentityVerification: "verified",
		Services: map[noderec.ServiceKey]noderec.ServiceStatus{noderec.ServiceEngineControl: {Port: listenerPort(t, srv)}}}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	next := 0
	for method, tc := range map[string]struct {
		params string
		counts bool
	}{
		"engine:remote-install":            {`{"node":"target","engine":"ollama"}`, true},
		"engine:remote-install-tool":       {`{"node":"target","tool":"macmon"}`, true},
		"engine:remote-pull-model":         {`{"node":"target","engine":"ollama","model":"m"}`, true},
		"engine:remote-delete-model":       {`{"node":"target","engine":"ollama","model":"m"}`, true},
		"engine:remote-apply-settings":     {`{"nodeId":"target","engine":"ollama","requestId":"a"}`, true},
		"engine:remote-apply-load-profile": {`{"nodeId":"target","engine":"lmstudio","requestId":"b"}`, true},
		"engine:remote-get-settings":       {`{"nodeId":"target","engine":"ollama"}`, false},
		"engine:remote-update-app":         {`{"node":"target","requestId":"` + updateID + `","version":"1.5.0"}`, false},
	} {
		next++
		id := fmt.Sprint(next)
		m.handleMessage(ctx, request(id, method, tc.params))
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s never reached the peer: %s", method, out.String())
		}
		if got := ex.activity.Load() > 0; got != tc.counts {
			t.Errorf("%s: busy %v, want %v", method, got, tc.counts)
		}
		release <- struct{}{}
		out.reply(t, id)
		for deadline := time.Now().Add(5 * time.Second); ex.activity.Load() != 0; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: still busy after the reply", method)
			}
		}
	}
}

func TestActivityCountsLoadProfileApply(t *testing.T) {
	ex := &Executor{baseDir: filepath.Join(t.TempDir(), "private")}
	if err := ex.lockLoadProfiles(context.Background()); err != nil {
		t.Fatal(err)
	}
	unlock := sync.OnceFunc(ex.loadProfilesMu.Unlock)
	defer unlock()
	done := make(chan error, 1)
	go func() {
		_, err := ex.ApplyLoadProfile(context.Background(), settings.Request{Engine: "lmstudio", Model: "owner/model", RequestID: "one", LoadText: "--gpu max"})
		done <- err
	}()
	for deadline := time.Now().Add(5 * time.Second); ex.activity.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Error("not busy while the load options wait to be saved")
			break
		}
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if ex.activity.Load() != 0 {
		t.Error("still busy after the save")
	}
}

func TestAppUpdateRelayCarriesCallerAndVersion(t *testing.T) {
	var out lockedBuffer
	ex := NewExecutor(NewRegistry(), NewReporter(nil), nil, t.TempDir())
	m := NewManager(NewCodec(&out), ex, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := ex.appUpdateParent(ctx, updateID, "1.5.0", "peer")
		done <- err
	}()
	var sent settings.Relay
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		var msg Message
		if json.Unmarshal([]byte(strings.SplitN(out.String(), "\n", 2)[0]), &msg) == nil && msg.Method == "engine:settings-request" {
			if err := json.Unmarshal(msg.Params, &sent); err != nil {
				t.Fatal(err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no relay request")
		}
	}
	if sent.Method != settings.UpdateAppMethod || sent.Caller != "peer" || sent.Version != "1.5.0" || sent.Request.RequestID != updateID {
		t.Fatalf("relayed %+v", sent)
	}
	m.settingsRelay.reply(json.RawMessage(`{"id":"` + sent.ID + `","result":{"accepted":true}}`))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Update waits don't take any of the 64 slots of ordinary settings requests.
func TestSettingsRelayUpdateCapacity(t *testing.T) {
	var out lockedBuffer
	ex := NewExecutor(NewRegistry(), NewReporter(nil), nil, t.TempDir())
	m := NewManager(NewCodec(&out), ex, nil)
	r := &m.settingsRelay
	// The bind permission is answered at once, so it shows whether a slot is free.
	send := r.send
	r.send = func(method string, v any) error {
		if p, ok := v.(map[string]string); ok && p["method"] == lanBindSettingMethod {
			r.reply(json.RawMessage(`{"id":"` + p["id"] + `","result":{"value":true}}`))
			return nil
		}
		return send(method, v)
	}
	var held sync.WaitGroup
	defer held.Wait()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updates, cancelUpdates := context.WithCancel(ctx)
	defer cancelUpdates()
	update := func(ctx context.Context) {
		held.Go(func() { _, _ = ex.appUpdateParent(ctx, updateID, "1.5.0", "peer") })
	}
	ordinary := func() {
		held.Go(func() { _, _ = r.call(ctx, "get", settings.Request{}, "peer") })
	}
	pending := func(want int) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			r.mu.Lock()
			n := len(r.pending)
			r.mu.Unlock()
			if n == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d requests waiting, want %d", n, want)
			}
		}
	}
	full := func(when string) {
		t.Helper()
		short, stop := context.WithTimeout(ctx, time.Second)
		defer stop()
		if _, err := r.call(short, "get", settings.Request{}, "peer"); err == nil || !strings.Contains(err.Error(), "too many") {
			t.Errorf("%s: request 65 was not refused: %v", when, err)
		}
		if m.lanBindAllowed(ctx) {
			t.Errorf("%s: the bind permission was read past the limit", when)
		}
	}

	for range 4 {
		update(updates)
	}
	pending(4)
	for range 63 {
		ordinary()
	}
	pending(67)
	if !m.lanBindAllowed(ctx) {
		t.Error("the bind permission was refused with a slot free")
	}
	ordinary()
	pending(68)
	full("with updates waiting")
	cancelUpdates()
	pending(64)
	full("after the updates ended")
	update(ctx)
	pending(65)
}

func TestActivityCountsPeerWork(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("blocking fixtures use /bin/sh")
	}
	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	started := filepath.Join(dir, "started")
	// The command runs until the test releases it, then succeeds or fails as asked.
	wait := func(code string) []string {
		return []string{"/bin/sh", "-c", `: > "` + started + `"; while [ ! -f "` + release + `" ]; do sleep 0.01; done; exit ` + code}
	}
	brew := filepath.Join(dir, "brew")
	writeToolFile(t, brew, "#!/bin/sh\n: > \""+started+"\"\nwhile [ ! -f \""+release+"\" ]; do sleep 0.01; done\nexit 1\n", 0o755)

	manifest := testEngineManifest(fakeEngineForTest(t))
	manifest.Engine = "omlx"
	manifest.Actions["pull_model"] = Action{Cmd: wait("0")}
	manifest.Actions["delete_model"] = Action{Cmd: wait("0")}
	failing := testEngineManifest(fakeEngineForTest(t))
	failing.Actions["pull_model"] = Action{Cmd: wait("1")}
	reg := NewRegistry()
	reg.engines[manifest.Engine] = manifest
	reg.engines[failing.Engine] = failing
	ex := reconciledTestExecutor(NewExecutor(reg, NewReporter(nil), func(string, any) {}, privateDir(t)))
	ex.tools = toolEnv{InstallTimeout: time.Minute, Platform: "darwin/arm64", BrewPaths: []string{brew},
		Tools: map[string]toolSpec{"macmon": {Platforms: []string{"darwin/arm64"}, Detect: []string{filepath.Join(dir, "macmon")}, Formula: "macmon"}}}

	var out lockedBuffer
	m := NewManager(NewCodec(&out), ex, nil)
	srv, mesh := newToolControlPeer(t, ex, true)
	config, ok := mesh.ClientTLSConfig("uuid-server")
	if !ok {
		t.Fatal("caller must pin server")
	}
	transport := &http.Transport{TLSClientConfig: config}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}

	polls := 0
	busy := func() bool {
		t.Helper()
		polls++
		id := fmt.Sprint(1000 + polls)
		m.handleMessage(context.Background(), request(id, "engine:get-activity", `{}`))
		var result struct {
			Busy *bool `json:"busy"`
		}
		msg := out.reply(t, id)
		if err := json.Unmarshal(msg.Result, &result); err != nil || result.Busy == nil {
			t.Fatalf("activity reply %s %+v", msg.Result, msg.Error)
		}
		return *result.Busy
	}
	until := func(want bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); busy() != want; time.Sleep(2 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("busy did not become %v", want)
			}
		}
	}
	// Each starter returns a channel carrying the work's final outcome, "" for success.
	nextID := 0
	local := func(method, params string) func(context.Context) <-chan string {
		return func(ctx context.Context) <-chan string {
			nextID++
			id := fmt.Sprint(nextID)
			m.handleMessage(ctx, request(id, method, params))
			done := make(chan string, 1)
			go func() {
				for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
					for _, line := range strings.Split(out.String(), "\n") {
						var msg Message
						if json.Unmarshal([]byte(line), &msg) == nil && msg.ID != nil && string(*msg.ID) == id && msg.Method == "" {
							if msg.Error != nil {
								done <- msg.Error.Message
							} else {
								done <- ""
							}
							return
						}
					}
					time.Sleep(time.Millisecond)
				}
			}()
			return done
		}
	}
	peer := func(path, body string) func(context.Context) <-chan string {
		return func(ctx context.Context) <-chan string {
			done := make(chan string, 1)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+path, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				res, err := client.Do(req)
				if err != nil {
					done <- err.Error()
					return
				}
				defer res.Body.Close()
				data, err := io.ReadAll(res.Body)
				switch {
				case err != nil:
					done <- err.Error()
				case res.StatusCode != http.StatusOK || strings.Contains(string(data), `"error"`):
					done <- fmt.Sprintf("HTTP %d %s", res.StatusCode, data)
				default:
					done <- ""
				}
			}()
			return done
		}
	}

	state, err := ex.state("ollama")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		start func(context.Context) <-chan string
		// locked holds the engine so that admitted work waits.
		locked, cancel bool
		// want is part of the final outcome; empty means success.
		want string
	}{
		{name: "install here", start: local("engine:install", `{"engine":"ollama"}`), locked: true},
		{name: "install for a peer", start: peer(controlInstallPath, `{"opId":"a","engine":"ollama"}`), locked: true},
		{name: "uninstall here", start: local("engine:uninstall", `{"engine":"ollama"}`), locked: true, want: "PAIR cannot uninstall Fake Engine on this computer."},
		{name: "tool here, failing", start: local("engine:install-tool", `{"tool":"macmon"}`), want: "install tool macmon: exit status 1"},
		{name: "tool for a peer, failing", start: peer(controlToolInstallPath, `{"opId":"b","tool":"macmon"}`), want: "install tool macmon: exit status 1"},
		{name: "download here", start: local("engine:action", `{"engine":"omlx","action":"pull_model","params":{"model":"m"}}`)},
		{name: "download for a peer", start: peer(controlPullPath, `{"opId":"c","engine":"omlx","model":"m"}`)},
		{name: "failed download", start: local("engine:action", `{"engine":"ollama","action":"pull_model","params":{"model":"m"}}`), want: "error while downloading a model: exit status 1"},
		{name: "canceled download", start: local("engine:action", `{"engine":"ollama","action":"pull_model","params":{"model":"m"}}`), cancel: true, want: "error while downloading a model: signal: killed"},
		{name: "canceled peer download", start: peer(controlPullPath, `{"opId":"d","engine":"ollama","model":"m"}`), cancel: true, want: "context canceled"},
		{name: "delete here", start: local("engine:action", `{"engine":"omlx","action":"delete_model","params":{"model":"m"}}`)},
		{name: "delete for a peer", start: peer(controlDeletePath, `{"engine":"omlx","model":"m"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(release)
			_ = os.Remove(started)
			if busy() {
				t.Fatal("busy before the work")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			unlock := func() {}
			if tc.locked {
				state.lockOperation()
				unlock = sync.OnceFunc(state.unlockOperation)
			}
			defer unlock()
			done := tc.start(ctx)
			until(true)
			if !tc.locked {
				for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(2 * time.Millisecond) {
					if _, err := os.Stat(started); err == nil {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("the command never started")
					}
				}
				if !busy() {
					t.Error("not busy while the command runs")
				}
			}
			if tc.cancel {
				cancel()
			} else {
				writeToolFile(t, release, "", 0o600)
			}
			unlock()
			until(false)
			select {
			case outcome := <-done:
				if (tc.want == "") != (outcome == "") || !strings.Contains(outcome, tc.want) {
					t.Errorf("outcome %q, want %q", outcome, tc.want)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("no final result")
			}
		})
	}
}
