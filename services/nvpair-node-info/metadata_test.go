// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"nvpair-shared/applog"
	"nvpair-shared/clustertrust"
	"nvpair-shared/clustertrusttest"
	"nvpair-shared/noderec"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPeerMetadataAcceptsOnlyOwnedMatchingIdentity(t *testing.T) {
	metadata := &peerMetadata{}
	for _, body := range []string{`{`, `{"hostUuid":"other","services":{"ol":1}}`} {
		metadata.handle(applog.StdinMessage{Method: noderec.MethodSetPeerMetadata, Params: json.RawMessage(body)}, "self")
	}
	if metadata.get().HostUUID != "" {
		t.Fatal("malformed or mismatched metadata accepted")
	}
	data, _ := json.Marshal(noderec.PeerMetadataParams{HostUUID: "self", Name: "test-host", Services: map[noderec.ServiceKey]int{noderec.ServiceNodeInfo: 14318, noderec.ServiceOMLX: 1236}})
	metadata.handle(applog.StdinMessage{Method: noderec.MethodSetPeerMetadata, Params: data}, "self")
	for _, verified := range []bool{false, true} {
		response := NodeInfoResponse{HostUUID: "self", GPUs: []GPUInfo{}}
		metadata.decorateResponse(&response, "self", verified, false)
		if response.PeerMetadata == nil || response.PeerMetadata.Services[noderec.ServiceOMLX] != 1236 {
			t.Fatalf("broker metadata lost: %+v", response)
		}
		want := "unverified"
		if verified {
			want = "verified"
		}
		if response.IdentityVerification != want {
			t.Fatalf("response provenance=%q want %q", response.IdentityVerification, want)
		}
	}
}

func TestPublicHardwarePreviewRemainsAvailableAfterPairing(t *testing.T) {
	dir := t.TempDir()
	clustertrusttest.Join(t, dir, "test-cluster", "self", "peer")
	handler := nodeInfoHandler(clustertrust.Open(dir), &peerMetadata{}, "self", func(*http.Request) NodeInfoResponse {
		return NodeInfoResponse{HostUUID: "self", GPUs: []GPUInfo{{Name: "preview"}}}
	})
	req := httptest.NewRequest(http.MethodGet, "http://node/v1/node-info", nil)
	out := httptest.NewRecorder()
	handler.ServeHTTP(out, req)
	if out.Code != http.StatusOK {
		t.Fatalf("public preview status=%d", out.Code)
	}
	var response NodeInfoResponse
	if err := json.Unmarshal(out.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.IdentityVerification != "unverified" || len(response.GPUs) != 1 {
		t.Fatalf("preview=%+v", response)
	}
}

func TestPeerMetadataDecorateResponseInPlace(t *testing.T) {
	metadata := &peerMetadata{}
	data, _ := json.Marshal(noderec.PeerMetadataParams{
		HostUUID: "self",
		Name:     "test-host",
		Services: map[noderec.ServiceKey]int{noderec.ServiceNodeInfo: 14318},
	})
	metadata.handle(applog.StdinMessage{Method: noderec.MethodSetPeerMetadata, Params: data}, "self")

	resp := NodeInfoResponse{HostUUID: "self", GPUs: []GPUInfo{}}
	metadata.decorateResponse(&resp, "self", true, true)
	if resp.IdentityVerification != "verified" || resp.PeerMetadata == nil || resp.PeerMetadata.Name != "test-host" {
		t.Fatalf("unexpected decorated response: %+v", resp)
	}

	// Mismatched host metadata is excluded, while provenance still records unverified.
	unowned := NodeInfoResponse{HostUUID: "other", GPUs: []GPUInfo{}}
	metadata.decorateResponse(&unowned, "other", false, false)
	if unowned.IdentityVerification != "unverified" || unowned.PeerMetadata != nil {
		t.Fatalf("unexpected unowned decorated response: %+v", unowned)
	}
}

func TestAppInfoOnlyInVerifiedResponse(t *testing.T) {
	const self = "node-info"
	const route = "/v1/node-info"
	app := noderec.AppInfo{Version: "1.4.0", LatestVersion: "1.5.0", UpdateStep: "downloading"}
	meta := &peerMetadata{}
	data, err := json.Marshal(noderec.PeerMetadataParams{HostUUID: self, Name: "test-host", App: &app})
	if err != nil {
		t.Fatal(err)
	}
	meta.handle(applog.StdinMessage{Method: noderec.MethodSetPeerMetadata, Params: data}, self)

	assertPreview := func(t *testing.T, status int, body []byte, wantVerification string, wantApp bool) {
		t.Helper()
		if status != http.StatusOK {
			t.Fatalf("status=%d want 200", status)
		}
		var parsed NodeInfoResponse
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatal(err)
		}
		if parsed.IdentityVerification != wantVerification || parsed.PeerMetadata == nil || parsed.PeerMetadata.Name != "test-host" {
			t.Fatalf("wrong provenance or missing public metadata; want %s", wantVerification)
		}
		if present := bytes.Contains(body, []byte(`"app"`)); present != wantApp {
			t.Fatalf("app present=%v, want %v", present, wantApp)
		}
		if wantApp && (parsed.PeerMetadata.App == nil || *parsed.PeerMetadata.App != app) {
			t.Fatal("exact app record not returned")
		}
	}

	newMux := func(mesh *clustertrust.Mesh) *http.ServeMux {
		mux := http.NewServeMux()
		mux.HandleFunc(route, nodeInfoHandler(mesh, meta, self, func(*http.Request) NodeInfoResponse {
			return NodeInfoResponse{HostUUID: self, GPUs: []GPUInfo{}}
		}))
		return mux
	}
	selfCert, selfKey := genLeaf(t, self)
	pinnedCert, pinnedKey := genLeaf(t, "pinned")
	otherCert, otherKey := genLeaf(t, "other")
	dir := setupNode(t, selfCert, selfKey, map[string][]byte{"pinned": pinnedCert})
	clustertrusttest.WriteAdmission(t, dir, "test-cluster", 1)
	mesh := clustertrust.Open(dir)
	mux := newMux(mesh)
	plain := httptest.NewServer(mux)
	t.Cleanup(plain.Close)
	secure := httptest.NewUnstartedServer(mux)
	secure.TLS = mesh.ServerTLSConfig()
	secure.StartTLS()
	t.Cleanup(secure.Close)
	standalone := httptest.NewTLSServer(newMux(clustertrust.Open("")))
	t.Cleanup(standalone.Close)

	peerClient := func(uuid string, cert, key []byte, sendCert bool) *http.Client {
		t.Helper()
		peer := clustertrust.Open(setupNode(t, cert, key, map[string][]byte{self: selfCert}))
		cfg, ok := peer.ClientTLSConfig(self)
		if !ok {
			t.Fatal("no peer TLS configuration")
		}
		if !sendCert {
			cfg.Certificates = nil
			cfg.MinVersion = tls.VersionTLS13 // Provides the certificate-required alert.
		}
		transport := &http.Transport{TLSClientConfig: cfg}
		t.Cleanup(transport.CloseIdleConnections)
		return &http.Client{Timeout: 5 * time.Second, Transport: transport}
	}
	pinned := peerClient("pinned", pinnedCert, pinnedKey, true)
	other := peerClient("other", otherCert, otherKey, true)
	noCert := peerClient("pinned", pinnedCert, pinnedKey, false)
	for _, tc := range []struct {
		name     string
		client   *http.Client
		baseURL  string
		status   int
		verified bool
	}{
		{"pinned", pinned, secure.URL, http.StatusOK, true},
		{"plain", plain.Client(), plain.URL, http.StatusOK, false},
		{"no-client-cert", noCert, secure.URL, http.StatusForbidden, false},
		{"unpinned", other, secure.URL, http.StatusForbidden, false},
		{"standalone-tls", standalone.Client(), standalone.URL, http.StatusOK, false},
		{"pinned-again", pinned, secure.URL, http.StatusOK, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := tc.client.Get(tc.baseURL + route)
			if err != nil {
				if tc.name == "no-client-cert" && resp == nil && strings.Contains(err.Error(), "remote error: tls: certificate required") {
					return // The mTLS handshake refuses a missing client certificate.
				}
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.status {
				t.Fatalf("status=%d want %d", resp.StatusCode, tc.status)
			}
			if resp.StatusCode != http.StatusOK {
				if bytes.Contains(body, []byte(`"app"`)) {
					t.Fatal("forbidden response contains app record")
				}
				return
			}
			wantVerification := "unverified"
			if tc.verified {
				wantVerification = "verified"
			}
			assertPreview(t, resp.StatusCode, body, wantVerification, tc.verified)
		})
	}

	pinPath := filepath.Join(dir, "trusted", "pinned.json")
	admissionPath := filepath.Join(dir, "admission.json")
	admission, err := os.ReadFile(admissionPath)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := os.ReadFile(pinPath)
	if err != nil {
		t.Fatal(err)
	}
	mustChange := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	readPooled := func(t *testing.T) (int, []byte, bool) {
		t.Helper()
		var reused atomic.Bool
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { reused.Store(info.Reused) },
		})
		outbound, err := http.NewRequestWithContext(ctx, http.MethodGet, secure.URL+route, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := pinned.Do(outbound)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, body, reused.Load()
	}
	warmConnection := func(t *testing.T) {
		t.Helper()
		pinned.CloseIdleConnections()
		mustChange(t, os.WriteFile(pinPath, pin, 0600))
		mustChange(t, os.WriteFile(admissionPath, admission, 0600))
		status, body, _ := readPooled(t)
		assertPreview(t, status, body, "verified", true)
	}
	readSameConnection := func(t *testing.T, verification string, wantApp bool) {
		t.Helper()
		status, body, reused := readPooled(t)
		if !reused {
			t.Fatal("expected the open TLS connection to be reused")
		}
		assertPreview(t, status, body, verification, wantApp)
	}
	for _, state := range []struct{ name, admission string }{
		{"absent", ""},
		{"cleared", `{"counter":1,"retired":true}`},
		{"retired", `{"counter":1,"clusterId":"test-cluster","epoch":1,"retired":true}`},
	} {
		t.Run("pin-with-admission-"+state.name, func(t *testing.T) {
			warmConnection(t)
			if state.admission == "" {
				mustChange(t, os.Remove(admissionPath))
			} else {
				mustChange(t, os.WriteFile(admissionPath, []byte(state.admission), 0600))
			}
			readSameConnection(t, "verified", false)
		})
	}
	t.Run("leave-and-rejoin", func(t *testing.T) {
		warmConnection(t)
		mustChange(t, os.Remove(pinPath))
		mustChange(t, os.Remove(admissionPath))
		readSameConnection(t, "unverified", false)
		mustChange(t, os.WriteFile(pinPath, pin, 0600))
		clustertrusttest.WriteAdmission(t, dir, "test-cluster", 2)
		readSameConnection(t, "verified", true)
	})

	pemBlock, _ := pem.Decode(pinnedCert)
	if pemBlock == nil {
		t.Fatal("fixture certificate is not PEM")
	}
	leaf, err := x509.ParseCertificate(pemBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	inFlight := func(t *testing.T, change func(), wantStatus int, verification string) {
		t.Helper()
		handler := nodeInfoHandler(mesh, meta, self, func(*http.Request) NodeInfoResponse {
			change()
			return NodeInfoResponse{HostUUID: self, GPUs: []GPUInfo{{Name: "collected"}}}
		})
		req := httptest.NewRequest(http.MethodGet, "https://node"+route, nil)
		req.TLS.PeerCertificates = []*x509.Certificate{leaf}
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != wantStatus {
			t.Fatalf("status=%d want %d", out.Code, wantStatus)
		}
		if wantStatus == http.StatusForbidden {
			if bytes.Contains(out.Body.Bytes(), []byte(`"app"`)) || bytes.Contains(out.Body.Bytes(), []byte("collected")) {
				t.Fatal("forbidden response included collected data")
			}
			return
		}
		assertPreview(t, out.Code, out.Body.Bytes(), verification, false)
		if !bytes.Contains(out.Body.Bytes(), []byte("collected")) {
			t.Fatal("collected data not returned")
		}
	}
	for _, change := range []struct {
		name   string
		apply  func(*testing.T)
		status int
	}{
		{"pin-removed", func(t *testing.T) { mustChange(t, os.Remove(pinPath)) }, http.StatusForbidden},
		{"admission-cleared", func(t *testing.T) {
			mustChange(t, os.WriteFile(admissionPath, []byte(`{"counter":1,"retired":true}`), 0600))
		}, http.StatusOK},
		{"record-id-changed", func(t *testing.T) { clustertrusttest.WriteAdmission(t, dir, "test-cluster", 2) }, http.StatusOK},
	} {
		t.Run(change.name+"-while-building", func(t *testing.T) {
			mustChange(t, os.WriteFile(pinPath, pin, 0600))
			mustChange(t, os.WriteFile(admissionPath, admission, 0600))
			inFlight(t, func() { change.apply(t) }, change.status, "verified")
		})
	}
	t.Run("joins-after-gate", func(t *testing.T) {
		mustChange(t, os.Remove(pinPath))
		mustChange(t, os.Remove(admissionPath))
		// No pin was checked at entry, even though this request presents the
		// very leaf that will become pinned once the node rejoins.
		inFlight(t, func() {
			mustChange(t, os.WriteFile(pinPath, pin, 0600))
			clustertrusttest.WriteAdmission(t, dir, "test-cluster", 3)
			mesh.Refresh()
			if mesh.PeerRecordID("pinned") == "" {
				t.Fatal("fixture did not join after entering handler")
			}
		}, http.StatusOK, "unverified")
	})
}
