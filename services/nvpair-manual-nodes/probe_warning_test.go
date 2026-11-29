// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"nvpair-shared/errors"
)

func TestClusterSeedProbeWarningIsAddressScoped(t *testing.T) {
	for _, end := range []string{"roster removal", "address recovery"} {
		t.Run(end, func(t *testing.T) {
			m, rw, rt := newTestManager(t)
			const uuid = "22222222-2222-2222-2222-222222222222"
			peer := newInventoryPeer(t, m, rt, "peer", uuid)
			configureHealthyNode(rt, "peer", []string{"llama3"}, sampleInfo())

			// Model an existing roster seed and a separate saved address for the
			// same peer. Use the fixture port for both; only the seed's address
			// fails node-info so no probe can dial a real machine.
			saved := peer.entry
			saved.Kind, saved.Name, saved.Address = "pair", "saved-peer", "localhost"
			seed := peer.entry
			seed.Kind, seed.Name = "pair", "roster-peer"
			m.nodes[saved.Name] = &trackedNode{entry: saved}
			m.nodes[seed.Name] = &trackedNode{entry: seed, fromCluster: true, status: ManualNodeStatus{ClusterUUID: uuid}}
			seedHost := net.JoinHostPort(seed.Address, strconv.Itoa(seed.TLSPort))
			rt.set(http.MethodGet, "peer:14318", "/v1/node-info", func(req *http.Request) (*http.Response, error) {
				if req.Host == seedHost {
					return httpJSON(http.StatusServiceUnavailable, `{}`)
				}
				return httpJSON(http.StatusOK, `{}`)
			})

			m.probeNode(saved)
			verified := m.nodes[saved.Name].status
			if verified.IdentityVerification != "verified" || verified.PeerRecordID == "" || verified.HostUUID != uuid || verified.ClusterUUID != uuid {
				t.Fatalf("saved address did not verify: %+v", verified)
			}
			assertEntries := func(wantSeed string) {
				t.Helper()
				statuses := make(map[string]ManualNodeStatus)
				for _, status := range m.listNodes() {
					statuses[status.ID] = status
				}
				status := statuses[saved.Name]
				if status.Address != saved.Address || status.FromCluster || !status.NodeInfoUp || status.IdentityVerification != "verified" ||
					status.PeerRecordID != verified.PeerRecordID || status.HostUUID != uuid || status.ClusterUUID != uuid || m.nodes[saved.Name].entry != saved {
					t.Fatalf("saved entry or verified identity changed: %+v", status)
				}
				if wantSeed == "" {
					if len(statuses) != 1 {
						t.Fatalf("want only the saved entry, got %+v", statuses)
					}
				} else if status := statuses[seed.Name]; len(statuses) != 2 || status.Address != seed.Address || !status.FromCluster || status.IdentityVerification != wantSeed {
					t.Fatalf("want separate %s roster seed, got %+v", wantSeed, statuses)
				}
			}

			for range 2 {
				m.probeAll(t.Context())
			}
			if got := probeWarningFrames(t, rw); len(got) != 0 {
				t.Fatalf("probe warnings before threshold: %+v", got)
			}
			m.probeAll(t.Context())
			frames := probeWarningFrames(t, rw)
			if len(frames) != 1 || frames[0].Method != "errors:report" {
				t.Fatalf("want one report for the roster seed, got %+v", frames)
			}
			const warningID = "manual-nodes:probe-failed:roster-peer"
			warning := decodeParams[errors.ServiceError](t, frames[0])
			if warning.ID != warningID || warning.Severity != "warning" || warning.Action != "none" {
				t.Fatalf("unexpected roster warning: %+v", warning)
			}
			const wantMessage = `Cluster roster address "127.0.0.1" for "roster-peer" has not responded to probes for 3 consecutive cycles (30s)`
			if warning.Message != wantMessage {
				t.Errorf("warning = %q, want %q", warning.Message, wantMessage)
			}
			assertEntries("unverified")
			m.probeAll(t.Context())
			if got := probeWarningFrames(t, rw); len(got) != 0 {
				t.Fatalf("additional warning frames in the same failure episode: %+v", got)
			}

			if end == "roster removal" {
				m.clusterDir = t.TempDir()
				if err := os.WriteFile(filepath.Join(m.clusterDir, "members.json"), []byte(`[]`), 0600); err != nil {
					t.Fatal(err)
				}
				m.syncClusterMembers()
				assertEntries("")
			} else {
				configureHealthyNode(rt, "peer", []string{"llama3"}, sampleInfo())
				m.probeAll(t.Context())
				m.probeAll(t.Context())
				assertEntries("verified")
			}
			frames = probeWarningFrames(t, rw)
			if len(frames) != 1 || frames[0].Method != "errors:clear" || decodeParams[errors.ClearParams](t, frames[0]).ID != warningID {
				t.Fatalf("want exactly one clear for %q, got %+v", warningID, frames)
			}
		})
	}
}

func TestSavedAddressProbeWarningPreservesIPGuidance(t *testing.T) {
	for _, address := range []string{"192.0.2.20", "peer.example"} {
		t.Run(address, func(t *testing.T) {
			m, rw, _ := newTestManager(t)
			entry := ManualEntry{Kind: "pair", Address: address, Name: "saved-peer"}
			m.nodes[entry.Name] = &trackedNode{entry: entry}
			for range 3 {
				m.probeNode(entry)
			}
			frames := probeWarningFrames(t, rw)
			if len(frames) != 1 || frames[0].Method != "errors:report" {
				t.Fatalf("want one saved-address warning, got %+v", frames)
			}
			msg := decodeParams[errors.ServiceError](t, frames[0]).Message
			if !strings.HasPrefix(msg, `Manual node "saved-peer" has not responded to probes for 3 consecutive cycles (30s)`) ||
				strings.Contains(msg, "re-add it with the current address") != (address == "192.0.2.20") {
				t.Fatalf("unexpected saved-address warning: %q", msg)
			}
		})
	}
}

// All relevant operations in these tests publish synchronously.
func probeWarningFrames(t *testing.T, rw *captureRW) []Message {
	t.Helper()
	var frames []Message
	for len(rw.frames) > 0 {
		frame := readCaptureFrame(t, rw)
		if frame.Method == "errors:report" || frame.Method == "errors:clear" {
			frames = append(frames, frame)
		}
	}
	return frames
}
