// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"nvpair-shared/applog"
	"nvpair-shared/clustertrust"
	"nvpair-shared/noderec"
	"sync"
)

// peerMetadata is replaced atomically by our owning broker, never from the LAN.
// Once published, a snapshot and its referenced fields are read-only.
type peerMetadata struct {
	mu    sync.RWMutex
	value noderec.PeerMetadataParams
}

func (m *peerMetadata) get() noderec.PeerMetadataParams {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.value
}

func (m *peerMetadata) decorateResponse(response *NodeInfoResponse, hostUUID string, verified, includeApp bool) {
	response.IdentityVerification = "unverified"
	if verified {
		response.IdentityVerification = "verified"
	}
	response.PeerMetadata = nil
	meta := m.get()
	if meta.HostUUID == hostUUID {
		// Redact on this response's struct copy; never mutate the published
		// snapshot or the map, slice and app record it references.
		if !includeApp {
			meta.App = nil
		}
		response.PeerMetadata = &meta
	}
}

// nodeInfoHandler keeps plaintext previews public and uses the existing TLS
// pin gate. App disclosure also requires the same live admission binding before
// and after collecting stats, which can outlast a leave or a pin removal.
func nodeInfoHandler(mesh *clustertrust.Mesh, metadata *peerMetadata, hostUUID string, build func(*http.Request) NodeInfoResponse) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		const forbidden = "forbidden: not a pinned cluster peer"
		mesh.Refresh()
		var peer, binding string
		if r.TLS != nil && mesh.Clustered() {
			var pinned bool
			peer, pinned = mesh.VerifyClientPin(r)
			if !pinned {
				http.Error(w, forbidden, http.StatusForbidden)
				return
			}
			binding = mesh.PeerRecordID(peer)
		}

		response := build(r)

		includeApp := false
		if peer != "" {
			mesh.Refresh()
			if current, pinned := mesh.VerifyClientPin(r); !pinned || current != peer {
				http.Error(w, forbidden, http.StatusForbidden)
				return
			}
			includeApp = binding != "" && binding == mesh.PeerRecordID(peer)
		}
		metadata.decorateResponse(&response, hostUUID, peer != "", includeApp)
		body, err := json.Marshal(response)
		if err != nil {
			http.Error(w, "could not encode node info", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}
}

func (m *peerMetadata) handle(msg applog.StdinMessage, hostUUID string) {
	if msg.Method != noderec.MethodSetPeerMetadata {
		return
	}
	var value noderec.PeerMetadataParams
	if json.Unmarshal(msg.Params, &value) != nil || hostUUID == "" || value.HostUUID != hostUUID {
		return
	}
	m.mu.Lock()
	m.value = value
	m.mu.Unlock()
}
