// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"nvpair-shared/applog"
	"nvpair-shared/clustertrust"
	"nvpair-shared/clustertrusttest"
	"nvpair-shared/noderec"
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
		var response NodeInfoResponse
		if err := json.Unmarshal(metadata.decorate([]byte(`{"hostUuid":"self","GPUs":[]}`), "self", verified), &response); err != nil {
			t.Fatal(err)
		}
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
	handler := nodeInfoHandler(clustertrust.Open(dir), func(*http.Request, bool) []byte {
		return []byte(`{"GPUs":[{"name":"preview"}],"identityVerification":"unverified"}`)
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
	metadata.decorateResponse(&resp, "self", true)
	if resp.IdentityVerification != "verified" || resp.PeerMetadata == nil || resp.PeerMetadata.Name != "test-host" {
		t.Fatalf("unexpected decorated response: %+v", resp)
	}

	// Mismatched host metadata is excluded, while provenance still records unverified.
	unowned := NodeInfoResponse{HostUUID: "other", GPUs: []GPUInfo{}}
	metadata.decorateResponse(&unowned, "other", false)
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

	newMux := func(mesh *clustertrust.Mesh) *http.ServeMux {
		mux := http.NewServeMux()
		mux.HandleFunc(route, nodeInfoHandler(mesh, func(_ *http.Request, verified bool) []byte {
			resp := NodeInfoResponse{HostUUID: self, GPUs: []GPUInfo{}}
			meta.decorateResponse(&resp, self, verified)
			body, _ := json.Marshal(resp)
			return body
		}))
		return mux
	}
	selfCert, selfKey := genLeaf(t, self)
	pinnedCert, pinnedKey := genLeaf(t, "pinned")
	otherCert, otherKey := genLeaf(t, "other")
	mesh := clustertrust.Open(setupNode(t, selfCert, selfKey, map[string][]byte{"pinned": pinnedCert}))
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
				if tc.name == "no-client-cert" && resp == nil {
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
			if !tc.verified && bytes.Contains(body, []byte(`"app"`)) {
				t.Fatal("unverified response contains app record")
			}
			if resp.StatusCode != http.StatusOK {
				return
			}
			var got NodeInfoResponse
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatal(err)
			}
			wantVerification := "unverified"
			if tc.verified {
				wantVerification = "verified"
			}
			if got.IdentityVerification != wantVerification || got.PeerMetadata == nil || got.PeerMetadata.Name != "test-host" {
				t.Fatal("incorrect response provenance or missing public metadata")
			}
			if tc.verified && (got.PeerMetadata.App == nil || *got.PeerMetadata.App != app) {
				t.Fatalf("app=%+v want %+v", got.PeerMetadata.App, app)
			}
		})
	}

	t.Run("joins-after-gate", func(t *testing.T) {
		dir := t.TempDir()
		joining := clustertrust.Open(dir)
		handler := nodeInfoHandler(joining, func(_ *http.Request, verified bool) []byte {
			clustertrusttest.Join(t, dir, "new-cluster", self, "pinned")
			joining.Refresh()
			if !joining.Clustered() {
				t.Fatal("fixture did not join after entering handler")
			}
			return meta.decorate([]byte(`{"hostUuid":"node-info","GPUs":[]}`), self, verified)
		})
		// Model an existing TLS connection across a leave and rejoin. No pin
		// was checked for this request while the mesh was unclustered.
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, httptest.NewRequest(http.MethodGet, "https://node"+route, nil))
		if out.Code != http.StatusOK || bytes.Contains(out.Body.Bytes(), []byte(`"app"`)) ||
			!bytes.Contains(out.Body.Bytes(), []byte(`"identityVerification":"unverified"`)) {
			t.Fatal("joining during response construction authenticated an unchecked request")
		}
	})
}
