// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"nvpair-shared/clustertrust"
	settings "nvpair-shared/enginesettings"
)

// Stay below pre-upgrade consumers' 15 s watchdog during rolling upgrades while
// cutting idle writes 10x from the former 1 s heartbeat; new consumers use 2x.
const settingsKeepalive = 10 * time.Second

const settingsPath = "/v1/engine-settings/"

func (s *controlServer) settingsRoutes(mux *http.ServeMux) {
	for _, method := range []string{"get", "preview", "apply", "get-load-profile", "preview-load-profile", "apply-load-profile"} {
		mux.HandleFunc(settingsPath+method, s.requirePinCaller(func(w http.ResponseWriter, r *http.Request, caller string) {
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			if !strings.HasSuffix(method, "-load-profile") && s.exec.settingsParent == nil {
				http.Error(w, "settings coordinator unavailable", http.StatusServiceUnavailable)
				return
			}
			var p settings.Request
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&p) != nil || decoder.Decode(&struct{}{}) != io.EOF {
				http.Error(w, "invalid settings request", http.StatusBadRequest)
				return
			}
			// A peer can only address this target node, never forward another hop.
			p.NodeID = ""
			ctx, cancel := s.whilePinned(r)
			defer cancel()
			var result json.RawMessage
			var err error
			if strings.HasSuffix(method, "-load-profile") {
				var value any
				value, err = s.exec.loadProfileOperation(ctx, method, p)
				if err == nil {
					result, err = json.Marshal(value)
				}
			} else {
				result, err = s.exec.settingsParent(ctx, method, p, caller)
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(result)
		}))
	}
	mux.HandleFunc(settingsPath+"events", s.requirePin(s.streamSettings))
}

// whilePinned is the request's context, cancelled once the caller is unpaired.
func (s *controlServer) whilePinned(r *http.Request) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(r.Context())
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.mesh.Refresh()
				if _, ok := s.mesh.VerifyClientPin(r); !ok {
					cancel()
					return
				}
			}
		}
	}()
	return ctx, cancel
}

func (s *controlServer) streamSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.exec.settingsParent == nil {
		http.Error(w, "settings coordinator unavailable", http.StatusServiceUnavailable)
		return
	}
	ch, closeSub, ok := s.exec.settingsHub.Subscribe()
	if !ok {
		http.Error(w, "too many settings subscriptions", http.StatusServiceUnavailable)
		return
	}
	defer closeSub()
	w.Header().Set("Content-Type", "application/x-ndjson")
	controller := http.NewResponseController(w)
	send := func(value any) bool {
		_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if json.NewEncoder(w).Encode(value) != nil {
			return false
		}
		if controller.Flush() != nil {
			return false
		}
		// Bound a blocked write, not the idle interval until the next frame.
		_ = controller.SetWriteDeadline(time.Time{})
		return true
	}
	var trustCh <-chan struct{}
	var poll, heartbeat <-chan time.Time
	lastWrite := time.Now()
	var keepalive *time.Timer
	var fallbackTicker *time.Ticker
	enableFallback := func() {
		if keepalive != nil {
			keepalive.Stop()
			keepalive = nil
			heartbeat = nil
		}
		if fallbackTicker == nil {
			fallbackTicker = time.NewTicker(time.Second)
			poll = fallbackTicker.C
		}
	}
	defer func() {
		if keepalive != nil {
			keepalive.Stop()
		}
		if fallbackTicker != nil {
			fallbackTicker.Stop()
		}
	}()
	if s.trustChanges != nil {
		if events, unsubscribe, ok := s.trustChanges.Subscribe(); ok {
			defer unsubscribe()
			trustCh = events
			keepalive = time.NewTimer(settingsKeepalive)
			heartbeat = keepalive.C
		}
	}
	if trustCh == nil {
		enableFallback()
	}
	for {
		var frame any // nil is the keepalive frame
		write := true
		select {
		case <-r.Context().Done():
			return
		case snapshot := <-ch:
			frame = snapshot
		case _, ok := <-trustCh:
			if !ok {
				trustCh = nil
				enableFallback()
			}
			write = false
		case <-poll:
			write = time.Since(lastWrite) >= settingsKeepalive
		case <-heartbeat:
		}
		s.mesh.Refresh()
		if _, ok := s.mesh.VerifyClientPin(r); !ok {
			return
		}
		if write {
			if !send(frame) {
				return
			}
			lastWrite = time.Now()
			if keepalive != nil {
				resetSettingsKeepalive(keepalive)
			}
		}
	}
}

func resetSettingsKeepalive(timer *time.Timer) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(settingsKeepalive)
}

func (m *Manager) remoteSettings(ctx context.Context, msg *Message) {
	var p settings.Request
	if !m.parse(msg, &p) {
		return
	}
	method := strings.TrimSuffix(strings.TrimPrefix(msg.Method, "engine:remote-"), "-settings")
	if method == "apply" || method == "apply-load-profile" {
		defer m.exec.working()()
	}
	peer, ok := m.peers.lookup(p.NodeID)
	if !ok || !peer.verified || m.mesh == nil {
		m.respondOrErr(msg, nil, fmt.Errorf("settings unavailable: device is offline or does not support settings"))
		return
	}
	client, err := m.remoteClient(ctx, peer)
	if err != nil {
		m.respondOrErr(msg, nil, err)
		return
	}
	p.NodeID = ""
	// Bound the whole call by the peer's relay budget, which its own broker
	// and relay already stay within.
	budget := remoteSettingsResponseHeaderTimeout
	if strings.HasSuffix(method, "-load-profile") {
		budget = settings.LoadProfileRemoteBudget
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	result, err := client.postJSON(ctx, settingsPath+method, p.Engine, p)
	m.respondOrErr(msg, result, err)
}

const peerSettingsBackstopInterval = clustertrust.RefreshInterval

func (m *Manager) wakePeerSettings() {
	select {
	case m.peerSettingsWake <- struct{}{}:
	default:
	}
}

// Discovery and trust changes manage connection lifetimes. Each authority pushes
// its own configuration; the periodic backstop never polls peers for settings.
func (m *Manager) watchPeerSettings(ctx context.Context) {
	type activeSettingsStream struct {
		cancel      context.CancelFunc
		done        chan struct{}
		clusterUUID string
		client      *http.Client
	}
	active := map[string]activeSettingsStream{}
	defer func() {
		// On shutdown ctx has canceled every stream; drain in-flight notifications.
		for _, stream := range active {
			<-stream.done
		}
	}()
	reconcile := func() {
		if ctx.Err() != nil || m.mesh == nil || m.remoteHTTP == nil {
			return
		}
		m.mesh.Refresh()
		clustered := m.mesh.Clustered()
		m.peers.mu.RLock()
		peers := make(map[string]ecPeer, len(m.peers.peers))
		for k, v := range m.peers.peers {
			peers[k] = v
		}
		m.peers.mu.RUnlock()
		for node, stream := range active {
			select {
			case <-stream.done:
				delete(active, node)
				continue
			default:
			}
			p, exists := peers[node]
			if clustered && exists && p.verified && p.clusterUUID == stream.clusterUUID {
				// The pool replaces the client when either side's certificate rotates.
				if client, pinned := m.remoteHTTP.Client(p.clusterUUID); pinned && client == stream.client {
					continue
				}
			}
			// Keep this node's slot until its last notification has returned.
			// Its exit wakes reconciliation; other nodes never wait for it.
			stream.cancel()
		}
		if !clustered {
			return
		}
		for node, peer := range peers {
			if _, exists := active[node]; exists || len(active) >= 64 || !peer.verified {
				continue
			}
			client, pinned := m.remoteHTTP.Client(peer.clusterUUID)
			if !pinned {
				continue
			}
			streamCtx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			active[node] = activeSettingsStream{cancel: cancel, done: done, clusterUUID: peer.clusterUUID, client: client}
			go func(node string) {
				defer func() {
					cancel()
					close(done)
					if ctx.Err() == nil {
						m.wakePeerSettings()
					}
				}()
				for streamCtx.Err() == nil {
					current, exists := m.peers.lookup(node)
					if !exists || !current.verified || current.clusterUUID != peer.clusterUUID {
						return
					}
					m.consumeSettingsStream(streamCtx, current)
					if ctx.Err() != nil {
						return // The manager is shutting down, not losing one peer.
					}
					m.exec.notify("engine:settings-disconnected", map[string]string{"nodeId": node})
					select {
					case <-streamCtx.Done():
						return
					case <-time.After(3 * time.Second):
					}
				}
			}(node)
		}
	}
	var trustCh <-chan struct{}
	if m.trustChanges != nil {
		if events, unsubscribe, ok := m.trustChanges.Subscribe(); ok {
			defer unsubscribe()
			trustCh = events
		}
	}
	interval := m.peerSettingsInterval
	if interval <= 0 {
		interval = peerSettingsBackstopInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	reconcile()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.peerSettingsWake:
		case _, ok := <-trustCh:
			if !ok {
				trustCh = nil
				continue
			}
		case <-ticker.C:
		}
		reconcile()
	}
}

func (m *Manager) consumeSettingsStream(parent context.Context, peer ecPeer) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	client, err := m.remoteClient(ctx, peer)
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, client.base+settingsPath+"events", nil)
	if err != nil {
		return
	}
	response, err := client.http.Do(req)
	if err != nil {
		client.forgetAddress()
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return
	}
	watchdog := time.AfterFunc(2*settingsKeepalive, cancel)
	defer watchdog.Stop()
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 4096), 256*1024)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return // Scan may still return a buffered frame after cancellation.
		}
		watchdog.Reset(2 * settingsKeepalive)
		var snapshots []settings.Snapshot
		if json.Unmarshal(scanner.Bytes(), &snapshots) != nil {
			return
		}
		for _, snapshot := range snapshots {
			if ctx.Err() != nil {
				return
			}
			if snapshot.Engine != "ollama" && snapshot.Engine != "lmstudio" && snapshot.Engine != "omlx" && snapshot.Engine != "llamacpp" {
				continue
			}
			snapshot.NodeID = peer.nodeID
			m.exec.notify("engine:settings-changed", snapshot)
		}
	}
}
