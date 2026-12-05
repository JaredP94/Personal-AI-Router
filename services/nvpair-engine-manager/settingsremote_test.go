// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"nvpair-shared/clustertrust"
	settings "nvpair-shared/enginesettings"
	"nvpair-shared/noderec"
)

func settingsMesh(t *testing.T, id string) (string, []byte) {
	t.Helper()
	dir := t.TempDir()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	uri, _ := url.Parse("urn:nvpair:node:" + id)
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: id},
		URIs:         []*url.URL{uri},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	for name, data := range map[string][]byte{"node.crt": certPEM, "node.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, certPEM
}

func settingsPin(t *testing.T, dir, id string, cert []byte) {
	t.Helper()
	path := filepath.Join(dir, "trusted")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]string{"nodeUuid": id, "certPem": string(cert)})
	if err := os.WriteFile(filepath.Join(path, id+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsPairedMutationPushObserversAndRevocation(t *testing.T) {
	a, certA := settingsMesh(t, "a")
	b, certB := settingsMesh(t, "b")
	c, certC := settingsMesh(t, "c")
	stranger, _ := settingsMesh(t, "stranger")
	settingsPin(t, a, "b", certB)
	settingsPin(t, a, "c", certC)
	for _, dir := range []string{b, c, stranger} {
		settingsPin(t, dir, "a", certA)
	}
	mesh := clustertrust.Open(a)
	exec := settingsExecutor(t, false)
	snapshot := settings.Snapshot{
		NodeID:   "a-host",
		Engine:   "ollama",
		Revision: 1,
		Epoch:    "epoch-a",
		Sequence: 1,
		Phase:    "idle",
		Settings: settings.Config{ServerPort: 12000, ProxyPort: 12001, LaunchText: "managed serve"},
	}
	exec.settingsHub.Publish([]settings.Snapshot{snapshot})
	var mu sync.Mutex
	callerSeen := ""
	exec.settingsParent = func(ctx context.Context, method string, p settings.Request, caller string) (json.RawMessage, error) {
		mu.Lock()
		defer mu.Unlock()
		callerSeen = caller
		if p.NodeID != "" {
			t.Error("forwarded another target through settings HTTP")
		}
		if method == "apply" {
			snapshot.Revision++
			snapshot.Sequence++
			snapshot.Settings = p.Settings
			exec.settingsHub.Publish([]settings.Snapshot{snapshot})
		}
		data, _ := json.Marshal(snapshot)
		return data, nil
	}
	server := httptest.NewUnstartedServer((&controlServer{exec: exec, mesh: mesh}).mux())
	server.TLS = mesh.ServerTLSConfig()
	server.StartTLS()
	defer server.Close()
	client := func(dir string) *http.Client {
		m := clustertrust.Open(dir)
		config, ok := m.ClientTLSConfig("a")
		if !ok {
			t.Fatal("pin unavailable")
		}
		tr := &http.Transport{TLSClientConfig: config}
		t.Cleanup(tr.CloseIdleConnections)
		return &http.Client{Transport: tr}
	}
	clientB, clientC := client(b), client(c)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	open := func(cl *http.Client) (*http.Response, *bufio.Scanner) {
		req, _ := http.NewRequestWithContext(ctx, "GET", server.URL+settingsPath+"events", nil)
		res, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = res.Body.Close() })
		return res, bufio.NewScanner(res.Body)
	}
	_, scanB := open(clientB)
	_, scanC := open(clientC)
	read := func(scan *bufio.Scanner, want uint64) {
		t.Helper()
		for scan.Scan() {
			var rows []settings.Snapshot
			if json.Unmarshal(scan.Bytes(), &rows) != nil {
				t.Fatal("invalid stream")
			}
			if len(rows) > 0 {
				if rows[0].Revision != want {
					t.Fatalf("revision=%d want=%d", rows[0].Revision, want)
				}
				return
			}
		}
		t.Fatalf("stream ended: %v", scan.Err())
	}
	read(scanB, 1)
	read(scanC, 1)
	config := settings.Config{ServerPort: 12002, ProxyPort: 12003, LaunchText: "managed serve --parallel 2"}
	body, _ := json.Marshal(settings.Request{NodeID: "forwarding-forbidden", Engine: "ollama", Settings: config})
	response, err := clientB.Post(server.URL+settingsPath+"apply", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("paired mutation rejected: %d", response.StatusCode)
	}
	read(scanB, 2)
	read(scanC, 2)
	mu.Lock()
	seen := callerSeen
	mu.Unlock()
	if seen != "b" {
		t.Fatalf("caller not authenticated: %q", seen)
	}
	response, err = client(stranger).Post(server.URL+settingsPath+"apply", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != 403 {
		t.Fatal("unpinned mutation accepted")
	}
	nextFrame := make(chan bool, 1)
	go func() { nextFrame <- scanC.Scan() }()
	select {
	case <-nextFrame:
		t.Fatal("idle authorization check wrote to settings stream")
	case <-time.After(1200 * time.Millisecond):
	}
	if err := os.Remove(filepath.Join(a, "trusted", "c.json")); err != nil {
		t.Fatal(err)
	}
	select {
	case ok := <-nextFrame:
		if ok {
			t.Fatal("frame delivered after revocation")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("revoked peer stream did not close")
	}
	// A reconnected remaining peer atomically receives the latest full state.
	_, again := open(clientB)
	read(again, 2)
}

// HTTP/2 ends a stream when its write deadline expires, even if no write
// is attempted then. Model that deadline without a 30-second wall-clock test.
type settingsDeadlineRecorder struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
	timer  *time.Timer
	writes []time.Time
}

func (w *settingsDeadlineRecorder) Write(p []byte) (int, error) {
	w.writes = append(w.writes, time.Now())
	return w.ResponseRecorder.Write(p)
}

func (w *settingsDeadlineRecorder) SetWriteDeadline(at time.Time) error {
	if w.timer != nil {
		w.timer.Stop()
	}
	if !at.IsZero() {
		w.timer = time.AfterFunc(time.Until(at), w.cancel)
	}
	return nil
}

func TestSettingsIdleStreamSurvivesToKeepalive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir, _ := settingsMesh(t, "owner")
		_, pemBytes := settingsMesh(t, "reader")
		settingsPin(t, dir, "reader", pemBytes)
		block, _ := pem.Decode(pemBytes)
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, "GET", settingsPath+"events", nil)
		req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}
		ex := &Executor{settingsParent: func(context.Context, string, settings.Request, string) (json.RawMessage, error) { return nil, nil }}
		rec := &settingsDeadlineRecorder{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
		server := &controlServer{exec: ex, mesh: clustertrust.Open(dir)}
		done := make(chan struct{})
		if settingsKeepalive >= 15*time.Second {
			t.Fatalf("settingsKeepalive = %v, must remain below pre-upgrade 15s consumer watchdog", settingsKeepalive)
		}
		go func() { defer close(done); server.streamSettings(rec, req) }()
		synctest.Wait()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		cancel()
		<-done
		if len(rec.writes) != 2 || rec.writes[1].Sub(rec.writes[0]) != 10*time.Second {
			t.Fatalf("unexpected idle write times: %v", rec.writes)
		}
		if got := rec.Body.String(); got != "[]\nnull\n" {
			t.Fatalf("missing keepalive after idle interval: %q", got)
		}
	})
}

// Each test drives the real stream handler, with a recorder instead of a
// socket so a synctest bubble can become durably blocked between events.
func trustStreamFixture(t *testing.T, ctx context.Context) (string, *controlServer, *http.Request) {
	t.Helper()
	a, _ := settingsMesh(t, "a")
	_, leaf := settingsMesh(t, "c")
	settingsPin(t, a, "c", leaf)
	block, _ := pem.Decode(leaf)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(ctx, "GET", settingsPath+"events", nil)
	req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}
	ex := &Executor{settingsParent: func(context.Context, string, settings.Request, string) (json.RawMessage, error) { return nil, nil }}
	return a, &controlServer{exec: ex, mesh: clustertrust.Open(a)}, req
}

func TestSettingsStreamTrustHubKeepaliveAndInstantRevocation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a, s, req := trustStreamFixture(t, ctx)
		s.trustChanges = &trustChangeHub{}
		rec := &settingsDeadlineRecorder{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
		done := make(chan struct{})
		go func() { defer close(done); s.streamSettings(rec, req) }()
		synctest.Wait()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if rec.Body.String() != "[]\nnull\n" || len(rec.writes) != 2 || rec.writes[1].Sub(rec.writes[0]) != 10*time.Second {
			t.Fatalf("unexpected keepalive: %q at %v", rec.Body.String(), rec.writes)
		}
		if err := os.Remove(filepath.Join(a, "trusted", "c.json")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("polled for revocation while idle")
		default:
		}
		s.trustChanges.Notify()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("revocation did not end stream immediately")
		}
		if len(rec.writes) != 2 {
			t.Fatal("wrote a frame after revocation")
		}
	})
}

func TestSettingsStreamFallsBackToOneSecondCheckWhenTrustHubCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		hub := &trustChangeHub{}
		for _, state := range []string{"open", "already closed"} {
			a, s, req := trustStreamFixture(t, ctx)
			s.trustChanges = hub
			rec := httptest.NewRecorder()
			done := make(chan struct{})
			go func() { defer close(done); s.streamSettings(rec, req) }()
			synctest.Wait()
			if state == "open" {
				hub.close()
				synctest.Wait() // Process closure while the pin is still valid.
			}
			select {
			case <-done:
				t.Fatalf("%s hub: closed a still-authorized stream", state)
			default:
			}
			if err := os.Remove(filepath.Join(a, "trusted", "c.json")); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second)
			synctest.Wait()
			select {
			case <-done:
			default:
				t.Fatalf("%s hub: revoked stream still open after one second", state)
			}
			if got := rec.Body.String(); got != "[]\n" {
				t.Fatalf("%s hub: unexpected frames %q", state, got)
			}
		}
	})
}

func TestSettingsStreamRechecksPinOnHubClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a, s, req := trustStreamFixture(t, ctx)
		s.trustChanges = &trustChangeHub{}
		done := make(chan struct{})
		go func() { defer close(done); s.streamSettings(httptest.NewRecorder(), req) }()
		synctest.Wait()
		if err := os.Remove(filepath.Join(a, "trusted", "c.json")); err != nil {
			t.Fatal(err)
		}
		s.trustChanges.close()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("did not recheck revoked pin on watcher closure")
		}
	})
}

type firstFlushRecorder struct {
	*httptest.ResponseRecorder
	first chan struct{}
	once  sync.Once
}

func (w *firstFlushRecorder) Flush() {
	w.ResponseRecorder.Flush()
	w.once.Do(func() { close(w.first) })
}

func TestSettingsStreamOSWatcherRevokesWithoutOneSecondTicker(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("no native watcher")
	}
	ctx, cancel := context.WithCancel(t.Context())
	a, s, req := trustStreamFixture(t, ctx)
	defer cancel()
	s.trustChanges = startTrustChangeHub(ctx, a)
	if s.trustChanges == nil {
		t.Fatal("watch unavailable")
	}
	rec := &firstFlushRecorder{ResponseRecorder: httptest.NewRecorder(), first: make(chan struct{})}
	done := make(chan struct{})
	go func() { defer close(done); s.streamSettings(rec, req) }()
	defer func() { cancel(); <-done }()
	select {
	case <-rec.first:
	case <-time.After(time.Second):
		t.Fatal("stream did not start")
	}
	if err := os.Remove(filepath.Join(a, "trusted", "c.json")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(900 * time.Millisecond):
		t.Fatal("revocation did not close idle stream in under a second")
	}
	if rec.Body.String() != "[]\n" {
		t.Fatalf("unexpected frames: %q", rec.Body.String())
	}
}

func TestWatchPeerSettingsWakesOnDiscoveryAndTrustChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a, _ := settingsMesh(t, "a")
		_, leaf := settingsMesh(t, "c")
		settingsPin(t, a, "c", leaf)
		var disconnected []string
		exec := &Executor{emit: func(method string, params any) {
			if method == "engine:settings-disconnected" {
				disconnected = append(disconnected, params.(map[string]string)["nodeId"])
			}
		}}
		m := NewManager(NewCodec(&bytes.Buffer{}), exec, clustertrust.Open(a))
		m.trustChanges = &trustChangeHub{}
		m.peerSettingsInterval = 0 // A zero interval uses the normal backstop.
		client, ok := m.remoteHTTP.Client("c")
		if !ok {
			t.Fatal("peer not pinned")
		}
		// Keep real selection, authorization and HTTP request context; only the
		// remote host is simulated so the test needs no OS fd or wall-clock timeout.
		opened := make(chan struct{}, 2)
		loseFirst := make(chan struct{}, 1)
		closed := make(chan struct{})
		client.Transport = healthProbeTransport(func(r *http.Request) (*http.Response, error) {
			opened <- struct{}{}
			select {
			case <-loseFirst:
				return nil, io.EOF
			case <-r.Context().Done():
			}
			close(closed)
			return nil, r.Context().Err()
		})
		go m.watchPeerSettings(ctx)
		synctest.Wait()
		m.updateDownloadPeers([]noderec.DirectoryNode{{HostUUID: "peer", PeerRecordID: "record", IdentityVerification: "verified", Trusted: true, IP: "192.0.2.1", ClusterUUID: "c", Services: map[noderec.ServiceKey]noderec.ServiceStatus{noderec.ServiceEngineControl: {Port: 14323}}}})
		synctest.Wait()
		select {
		case <-opened:
		default:
			t.Fatal("discovery did not open peer stream immediately")
		}
		loseFirst <- struct{}{}
		synctest.Wait()
		if !slices.Equal(disconnected, []string{"peer"}) {
			t.Fatalf("disconnects after connection loss = %v, want [peer]", disconnected)
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		select {
		case <-opened:
		default:
			t.Fatal("lost connection was not retried")
		}
		if err := os.Remove(filepath.Join(a, "trusted", "c.json")); err != nil {
			t.Fatal(err)
		}
		m.trustChanges.Notify()
		synctest.Wait()
		select {
		case <-closed:
		default:
			t.Fatal("trust change did not cancel peer stream immediately")
		}
		if !slices.Equal(disconnected, []string{"peer", "peer"}) {
			t.Fatalf("disconnects after connection loss and revocation = %v, want [peer peer]", disconnected)
		}
	})
}

func TestWatchPeerSettingsNotificationOrderOnPinRotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a, _ := settingsMesh(t, "a")
		_, leaf1 := settingsMesh(t, "c")
		settingsPin(t, a, "c", leaf1)
		events := make(chan string, 16)
		exec := &Executor{emit: func(method string, params any) {
			if method == "engine:settings-changed" {
				events <- params.(settings.Snapshot).Epoch
			} else {
				events <- method
			}
		}}
		m := NewManager(NewCodec(&bytes.Buffer{}), exec, clustertrust.Open(a))
		m.trustChanges = &trustChangeHub{}
		client1, ok := m.remoteHTTP.Client("c")
		if !ok {
			t.Fatal("initial peer not pinned")
		}
		// Each body delivers one live frame and holds back a buffered tail,
		// even if its request has already been canceled.
		stream := func(client *http.Client, epoch string) (*io.PipeWriter, <-chan context.Context) {
			gate, release := io.Pipe()
			opened := make(chan context.Context, 1)
			frame := func(epoch string) io.Reader {
				return strings.NewReader(`[{"engine":"ollama","epoch":"` + epoch + `"}]` + "\n")
			}
			client.Transport = healthProbeTransport(func(r *http.Request) (*http.Response, error) {
				opened <- r.Context()
				body := io.MultiReader(frame(epoch), gate, frame("obsolete"))
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
			})
			return release, opened
		}
		old, opened := stream(client1, "old")
		defer old.Close()
		m.updateDownloadPeers([]noderec.DirectoryNode{{HostUUID: "peer", PeerRecordID: "record", IdentityVerification: "verified", Trusted: true, IP: "192.0.2.1", ClusterUUID: "c", Services: map[noderec.ServiceKey]noderec.ServiceStatus{noderec.ServiceEngineControl: {Port: 14323}}}})
		go m.watchPeerSettings(ctx)
		synctest.Wait()
		if len(events) != 1 || <-events != "old" {
			t.Fatal("missing initial snapshot")
		}
		_, leaf2 := settingsMesh(t, "c")
		settingsPin(t, a, "c", leaf2)
		m.mesh.Refresh()
		client2, ok := m.remoteHTTP.Client("c")
		if !ok || client2 == client1 {
			t.Fatal("pool did not replace client after pin rotation")
		}
		live, newOpened := stream(client2, "new")
		defer live.Close()
		m.trustChanges.Notify()
		synctest.Wait() // Let the replacement deliver first if streams overlap.
		if (<-opened).Err() == nil {
			t.Error("old request still live after pin rotation")
		}
		old.Close()
		synctest.Wait()
		var got []string
		for len(events) > 0 {
			got = append(got, <-events)
		}
		// The retired generation can disconnect before, never after, the replacement.
		if !slices.Equal(got, []string{"new"}) && !slices.Equal(got, []string{"engine:settings-disconnected", "new"}) {
			t.Errorf("events after pin rotation = %v, want new snapshot last and no obsolete frame", got)
		}
		if len(newOpened) != 1 {
			t.Fatal("replacement did not connect")
		}
		<-newOpened
		cancel()
		live.Close()
		synctest.Wait()
		time.Sleep(4 * time.Second) // Beyond the reconnect delay.
		synctest.Wait()
		if len(opened) != 0 || len(newOpened) != 0 {
			t.Error("stream reconnected after cancellation")
		}
		for len(events) > 0 {
			t.Errorf("unexpected event after shutdown: %s", <-events)
		}
	})
}

func TestPeerSettingsStreamIncludesLlamaCppUpdates(t *testing.T) {
	authority := &Executor{progress: newProgressHub()}
	authority.settingsParent = func(context.Context, string, settings.Request, string) (json.RawMessage, error) {
		return nil, nil
	}
	rows := []settings.Snapshot{}
	for _, engine := range []string{"ollama", "lmstudio", "omlx", "llamacpp", "unsupported"} {
		rows = append(rows, settings.Snapshot{NodeID: "authority-claim", Engine: engine, Epoch: "peer-epoch", Sequence: 1,
			Settings: settings.Config{ServerPort: 8082, ProxyPort: 1237}, EffectiveProxyPort: 1238})
	}
	authority.settingsHub.Publish(rows)
	server, mesh := newToolControlPeer(t, authority, true)
	received := make(chan settings.Snapshot, 10)
	observer := &Executor{emit: func(method string, value any) {
		if method != "engine:settings-changed" {
			t.Errorf("unexpected method %s", method)
			return
		}
		raw, _ := json.Marshal(value)
		var snapshot settings.Snapshot
		if err := json.Unmarshal(raw, &snapshot); err != nil {
			t.Error(err)
		}
		received <- snapshot
	}}
	manager := NewManager(NewCodec(&bytes.Buffer{}), observer, mesh)
	defer manager.remoteHTTP.CloseIdle()
	defer manager.readyHTTP.CloseIdle()
	defer manager.settingsHTTP.CloseIdle()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		manager.consumeSettingsStream(ctx, ecPeer{nodeID: "host-server", clusterUUID: "uuid-server", addresses: []string{"127.0.0.1"}, port: listenerPort(t, server)})
	}()
	read := func(sequence uint64, proxyPort int) {
		t.Helper()
		seen := map[string]bool{}
		for len(seen) < 4 {
			select {
			case snapshot := <-received:
				if snapshot.NodeID != "host-server" || snapshot.Epoch != "peer-epoch" || snapshot.Sequence != sequence || snapshot.EffectiveProxyPort != proxyPort || snapshot.Engine == "unsupported" {
					t.Fatalf("incorrect peer snapshot: %+v", snapshot)
				}
				seen[snapshot.Engine] = true
			case <-ctx.Done():
				t.Fatalf("missing peer engine snapshots at sequence %d: %v", sequence, seen)
			}
		}
		if !seen["llamacpp"] {
			t.Fatal("missing llama.cpp settings")
		}
	}
	read(1, 1238)
	for i := range rows {
		rows[i].Sequence = 2
		rows[i].EffectiveProxyPort = 1240
	}
	authority.settingsHub.Publish(rows)
	read(2, 1240)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("peer settings stream did not cancel")
	}
}

func TestSettingsRelayCorrelationCancellationAndCleanup(t *testing.T) {
	sent := make(chan settings.Relay, 2)
	canceled := make(chan string, 1)
	relay := &settingsRelay{send: func(method string, value any) error {
		data, _ := json.Marshal(value)
		if method == "engine:settings-request" {
			var p settings.Relay
			_ = json.Unmarshal(data, &p)
			sent <- p
		} else {
			var p struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(data, &p)
			canceled <- p.ID
		}
		return nil
	}}
	results := make(chan string, 2)
	for _, name := range []string{"one", "two"} {
		go func(name string) {
			result, err := relay.call(context.Background(), "preview", settings.Request{Engine: name}, "")
			if err != nil {
				results <- "error"
			} else {
				results <- string(result)
			}
		}(name)
	}
	first, second := <-sent, <-sent
	for _, request := range []settings.Relay{second, first} {
		data, _ := json.Marshal(settingsReply{ID: request.ID, Result: json.RawMessage(`"` + request.Request.Engine + `"`)})
		relay.reply(data)
	}
	got := map[string]bool{<-results: true, <-results: true}
	if !got[`"one"`] || !got[`"two"`] {
		t.Fatal("responses were not correlated")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := relay.call(ctx, "apply", settings.Request{}, ""); done <- err }()
	request := <-sent
	cancel()
	if err := <-done; err == nil {
		t.Fatal("cancellation ignored")
	}
	if <-canceled != request.ID {
		t.Fatal("wrong canceled correlation")
	}
	relay.mu.Lock()
	pending := len(relay.pending)
	relay.mu.Unlock()
	if pending != 0 {
		t.Fatal("relay leaked requests")
	}
}
