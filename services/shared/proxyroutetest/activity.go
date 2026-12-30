// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package proxyroutetest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nvpair-shared/clustertrust"
	"nvpair-shared/clustertrusttest"
	"nvpair-shared/jsonrpc"
)

// TestProxyActivity exercises the real split listener and RPC dispatch of a
// proxy, with a loopback HTTP server in place of its engine.
func TestProxyActivity(t *testing.T, start func(*testing.T, *jsonrpc.Codec, *clustertrust.Mesh, net.Listener, string) func(*jsonrpc.Message)) {
	for _, ingress := range []string{"plain", "cluster"} {
		t.Run(ingress, func(t *testing.T) {
			for _, tc := range []struct {
				name, verb string
				busy       bool
			}{
				{"complete", http.MethodPost, true},
				{"disconnect", http.MethodPost, true},
				{"engine_failure", http.MethodPost, true},
				{"plain_get", http.MethodGet, false},
				{"upgrade", http.MethodGet, true},
				{"upgrade_rejected", http.MethodGet, true},
				{"upgrade_token_prefix", http.MethodGet, false},
			} {
				// The plain router wraps upstream bodies and cannot switch protocols.
				if tc.name == "upgrade" && ingress == "plain" {
					continue
				}
				t.Run(tc.name, func(t *testing.T) {
					const limit = 4 * time.Second
					ctx, cancel := context.WithTimeout(context.Background(), limit)
					defer cancel()
					release, ended := make(chan struct{}), make(chan struct{})
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						defer close(ended)
						if tc.name == "upgrade" {
							conn, rw, err := http.NewResponseController(w).Hijack()
							if err != nil {
								t.Error(err)
								return
							}
							defer conn.Close()
							_ = conn.SetDeadline(time.Now().Add(limit))
							_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test-protocol\r\n\r\nx")
							_ = rw.Flush()
							_, _ = io.Copy(io.Discard, conn)
							return
						}
						if tc.name == "engine_failure" {
							w.Header().Set("Content-Type", "text/event-stream")
							w.Header().Set("Content-Length", "10")
						}
						if tc.name == "upgrade_rejected" {
							w.WriteHeader(http.StatusBadRequest)
						}
						_, _ = io.WriteString(w, "x")
						if err := http.NewResponseController(w).Flush(); err != nil {
							t.Error(err)
							return
						}
						select {
						case <-release:
							if tc.name != "engine_failure" {
								_, _ = io.WriteString(w, "y")
							}
						case <-r.Context().Done():
						case <-ctx.Done():
						}
					}))
					t.Cleanup(upstream.Close)

					serverDir, peerDir := t.TempDir(), t.TempDir()
					clustertrusttest.Join(t, serverDir, "cluster", "server")
					transport := &http.Transport{}
					scheme := "http"
					if ingress == "cluster" {
						clustertrusttest.Join(t, peerDir, "cluster", "peer")
						pinActivityPeer(t, serverDir, peerDir, "peer")
						pinActivityPeer(t, peerDir, serverDir, "server")
						cfg, ok := clustertrust.Open(peerDir).ClientTLSConfig("server")
						if !ok {
							t.Fatal("could not load test peer's TLS config")
						}
						transport.TLSClientConfig = cfg
						scheme = "https"
					}
					t.Cleanup(transport.CloseIdleConnections)
					ln, err := net.Listen("tcp4", "127.0.0.1:0")
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = ln.Close() })
					local, remote := net.Pipe()
					t.Cleanup(func() { _ = local.Close(); _ = remote.Close() })
					_ = remote.SetReadDeadline(time.Now().Add(limit))
					codec, receive := jsonrpc.NewCodec(local), jsonrpc.NewCodec(remote)
					dispatch := start(t, codec, clustertrust.Open(serverDir), ln, upstream.URL)

					busy := func() bool {
						t.Helper()
						id := json.RawMessage(`1`)
						dispatch(&jsonrpc.Message{JSONRPC: "2.0", ID: &id, Method: "proxy/get-activity"})
						for {
							msg, err := receive.Read()
							if err != nil {
								t.Fatal(err)
							}
							if msg.ID == nil {
								continue
							}
							var result struct{ Busy *bool }
							if msg.Error != nil || json.Unmarshal(msg.Result, &result) != nil || result.Busy == nil {
								t.Fatalf("proxy/get-activity did not return a busy boolean: error=%v result=%s", msg.Error, msg.Result)
							}
							return *result.Busy
						}
					}

					req, err := http.NewRequestWithContext(ctx, tc.verb, scheme+"://"+ln.Addr().String()+"/api/pull", strings.NewReader(""))
					if err != nil {
						t.Fatal(err)
					}
					wantStatus := http.StatusOK
					switch tc.name {
					case "upgrade":
						req.Header.Set("Connection", "keep-alive, UpGrAdE")
						req.Header.Set("Upgrade", "test-protocol")
						wantStatus = http.StatusSwitchingProtocols
					case "upgrade_rejected":
						req.Header["Connection"] = []string{"keep-alive", "UpGrAdE, other"}
						req.Header.Set("Upgrade", "test-protocol")
						wantStatus = http.StatusBadRequest
					case "upgrade_token_prefix":
						req.Header.Set("Connection", "upgrade-extra")
						req.Header.Set("Upgrade", "test-protocol")
					}
					resp, err := (&http.Client{Transport: transport}).Do(req)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					if resp.StatusCode != wantStatus {
						t.Fatalf("HTTP %d, want %d", resp.StatusCode, wantStatus)
					}
					var first [1]byte
					if _, err := io.ReadFull(resp.Body, first[:]); err != nil || first[0] != 'x' {
						t.Fatalf("first flushed byte %q, error %v", first, err)
					}
					if got := busy(); got != tc.busy {
						t.Errorf("busy during held response = %v, want %v", got, tc.busy)
					}
					switch tc.name {
					case "disconnect", "upgrade":
						_ = resp.Body.Close()
					default:
						close(release)
						rest, err := io.ReadAll(resp.Body)
						if tc.name == "engine_failure" {
							if err != io.ErrUnexpectedEOF {
								t.Errorf("engine truncation: got %v, want unexpected EOF", err)
							}
						} else if err != nil || string(rest) != "y" {
							t.Errorf("final streamed bytes %q, error %v", rest, err)
						}
					}
					select {
					case <-ended:
					case <-ctx.Done():
						t.Fatal("upstream handler did not return")
					}
					for busy() {
						if ctx.Err() != nil {
							t.Fatal(fmt.Errorf("still busy after close: %w", ctx.Err()))
						}
						time.Sleep(time.Millisecond)
					}
				})
			}
		})
	}
}

func pinActivityPeer(t *testing.T, localDir, peerDir, id string) {
	t.Helper()
	cert, err := os.ReadFile(filepath.Join(peerDir, "node.crt"))
	if err != nil {
		t.Fatal(err)
	}
	pin, err := json.Marshal(map[string]string{"nodeUuid": id, "certPem": string(cert)})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(localDir, "trusted")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), pin, 0o600); err != nil {
		t.Fatal(err)
	}
}
