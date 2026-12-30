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
	mesh := clustertrust.Open(a)

	var mu sync.Mutex
	var asked []string
	answer := func() (json.RawMessage, error) { return json.RawMessage(`{"accepted":true}`), nil }
	wait := func(context.Context) {}
	ex := &Executor{}
	ex.appUpdateParent = func(ctx context.Context, requestID, version, caller string) (json.RawMessage, error) {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > settings.AppUpdateRelayBudget {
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
		`nonsense`:                                 `{"accepted":false,"reason":"unavailable"}`,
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
	mu.Lock()
	answer = func() (json.RawMessage, error) { return nil, errors.New("broker gone") }
	mu.Unlock()
	if code, got := send(peer, http.MethodPost, url, updateBody()); code != http.StatusOK || got != `{"accepted":false,"reason":"unavailable"}` {
		t.Errorf("broker failure: HTTP %d %s", code, got)
	}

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
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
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

	for _, tc := range []struct {
		status      int
		reply, want string
	}{
		{200, `{"accepted":true}`, `{"accepted":true}`},
		{200, `{"accepted":false,"reason":"updating"}`, `{"accepted":false,"reason":"updating"}`},
		{200, `{"accepted":true,"reason":"updating"}`, `{"accepted":true}`},
		{200, `{"accepted":false,"reason":"<b>"}`, `{"accepted":false,"reason":"unavailable"}`},
		{200, `{"accepted":true,"pad":"` + strings.Repeat("x", 4096) + `"}`, `{"accepted":false,"reason":"unavailable"}`},
		{200, `[]`, `{"accepted":false,"reason":"unavailable"}`},
		{404, `404 page not found`, `{"accepted":false,"reason":"unsupported"}`},
		{500, `{"accepted":true}`, ""},
		{307, ``, ""},
	} {
		mu.Lock()
		status, reply, received = tc.status, tc.reply, nil
		mu.Unlock()
		msg := ask(params)
		if tc.want == "" {
			if msg.Error == nil {
				t.Errorf("HTTP %d: result %s, want an error", tc.status, msg.Result)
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

func TestActivityCountsPeerWork(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("blocking fixtures use /bin/sh")
	}
	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	// The command runs until the test releases it, then succeeds or fails as asked.
	wait := func(code string) []string {
		return []string{"/bin/sh", "-c", `while [ ! -f "` + release + `" ]; do sleep 0.01; done; exit ` + code}
	}
	brew := filepath.Join(dir, "brew")
	writeToolFile(t, brew, "#!/bin/sh\nwhile [ ! -f \""+release+"\" ]; do sleep 0.01; done\nexit 1\n", 0o755)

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
	local := func(method, params string) func(context.Context) <-chan struct{} {
		return func(ctx context.Context) <-chan struct{} {
			m.handleMessage(ctx, request("5", method, params))
			return nil
		}
	}
	peer := func(path, body string) func(context.Context) <-chan struct{} {
		return func(ctx context.Context) <-chan struct{} {
			done := make(chan struct{})
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+path, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				defer close(done)
				res, err := client.Do(req)
				if err == nil {
					_, _ = io.Copy(io.Discard, res.Body)
					_ = res.Body.Close()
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
		start func(context.Context) <-chan struct{}
		// locked holds the engine so that admitted work waits.
		locked, cancel bool
	}{
		{name: "install here", start: local("engine:install", `{"engine":"ollama"}`), locked: true},
		{name: "install for a peer", start: peer(controlInstallPath, `{"opId":"a","engine":"ollama"}`), locked: true},
		{name: "uninstall here", start: local("engine:uninstall", `{"engine":"ollama"}`), locked: true},
		{name: "tool here, failing", start: local("engine:install-tool", `{"tool":"macmon"}`)},
		{name: "tool for a peer, failing", start: peer(controlToolInstallPath, `{"opId":"b","tool":"macmon"}`)},
		{name: "download here", start: local("engine:action", `{"engine":"omlx","action":"pull_model","params":{"model":"m"}}`)},
		{name: "download for a peer", start: peer(controlPullPath, `{"opId":"c","engine":"omlx","model":"m"}`)},
		{name: "failed download", start: local("engine:action", `{"engine":"ollama","action":"pull_model","params":{"model":"m"}}`)},
		{name: "canceled download", start: local("engine:action", `{"engine":"ollama","action":"pull_model","params":{"model":"m"}}`), cancel: true},
		{name: "canceled peer download", start: peer(controlPullPath, `{"opId":"d","engine":"ollama","model":"m"}`), cancel: true},
		{name: "delete here", start: local("engine:action", `{"engine":"omlx","action":"delete_model","params":{"model":"m"}}`)},
		{name: "delete for a peer", start: peer(controlDeletePath, `{"engine":"omlx","model":"m"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(release)
			if busy() {
				t.Fatal("busy before the work")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.locked {
				state.lockOperation()
			}
			done := tc.start(ctx)
			until(true)
			if tc.cancel {
				cancel()
			} else {
				writeToolFile(t, release, "", 0o600)
			}
			if tc.locked {
				state.unlockOperation()
			}
			until(false)
			if done != nil {
				<-done
			}
		})
	}
}
