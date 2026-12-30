// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	settings "nvpair-shared/enginesettings"
	"nvpair-shared/noderec"
)

const appUpdatePath = "/v1/app-update"

// appUpdateRemoteBudget outlasts the peer's own wait and its response header limit.
const appUpdateRemoteBudget = settings.AppUpdateRelayBudget + 10*time.Second

type appUpdateRequest struct {
	RequestID string `json:"requestId"`
	Version   string `json:"version"`
}

func (r appUpdateRequest) valid() bool {
	return noderec.ValidRequestID(r.RequestID) && noderec.ValidAppVersion(r.Version)
}

func (r *settingsRelay) updateApp(ctx context.Context, requestID, version, caller string) (json.RawMessage, error) {
	return r.roundTrip(ctx, settings.Relay{Method: settings.UpdateAppMethod, Caller: caller, Version: version,
		Request: settings.Request{RequestID: requestID}})
}

// parseAppUpdateRequest accepts exactly the two fields, spelled as written.
func parseAppUpdateRequest(body io.Reader) (appUpdateRequest, bool) {
	var p appUpdateRequest
	data, err := io.ReadAll(body)
	if err != nil {
		return p, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || len(fields) != 2 ||
		json.Unmarshal(fields["requestId"], &p.RequestID) != nil ||
		json.Unmarshal(fields["version"], &p.Version) != nil {
		return p, false
	}
	return p, p.valid()
}

// handleAppUpdate asks this node's broker whether the calling peer may update
// the app here. The caller's identity comes only from its certificate.
func (s *controlServer) handleAppUpdate(w http.ResponseWriter, r *http.Request, caller string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.exec.appUpdateParent == nil {
		http.Error(w, "update coordinator unavailable", http.StatusServiceUnavailable)
		return
	}
	p, ok := parseAppUpdateRequest(http.MaxBytesReader(w, r.Body, noderec.MaxAppUpdateBytes))
	if !ok {
		http.Error(w, "invalid update request", http.StatusBadRequest)
		return
	}
	pinned, cancel := s.whilePinned(r)
	defer cancel()
	ctx, cancelWait := context.WithTimeout(pinned, settings.AppUpdateRelayBudget)
	defer cancelWait()
	result, err := s.exec.appUpdateParent(ctx, p.RequestID, p.Version, caller)
	s.mesh.Refresh()
	if _, ok := s.mesh.VerifyClientPin(r); !ok {
		http.Error(w, "forbidden: not a pinned cluster peer", http.StatusForbidden)
		return
	}
	answer := noderec.NewAppUpdateAnswer(false, noderec.AppUpdateUnavailable)
	if err == nil {
		answer = noderec.ParseAppUpdateAnswer(result)
	}
	data, err := json.Marshal(answer)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func (m *Manager) remoteUpdateApp(ctx context.Context, msg *Message) {
	var p struct {
		Node string `json:"node"`
		appUpdateRequest
	}
	if !m.parse(msg, &p) {
		return
	}
	if p.Node == "" || !p.valid() {
		m.codec.RespondError(msg.ID, -32602, "node, requestId and version are required")
		return
	}
	answer, err := m.askPeerToUpdate(ctx, p.Node, p.appUpdateRequest)
	if err != nil {
		m.codec.RespondError(msg.ID, -32000, err.Error())
		return
	}
	m.codec.Respond(msg.ID, answer)
}

func (m *Manager) askPeerToUpdate(ctx context.Context, node string, request appUpdateRequest) (noderec.AppUpdateAnswer, error) {
	var none noderec.AppUpdateAnswer
	peer, ok := m.peers.lookup(node)
	if !ok || !peer.verified || m.mesh == nil {
		return none, fmt.Errorf("update unavailable: device is offline or not paired")
	}
	client, err := m.remoteClient(ctx, peer)
	if err != nil {
		return none, err
	}
	body, err := json.Marshal(request)
	if err != nil {
		return none, err
	}
	ctx, cancel := context.WithTimeout(ctx, appUpdateRemoteBudget)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, client.base+appUpdatePath, bytes.NewReader(body))
	if err != nil {
		return none, err
	}
	req.Header.Set("Content-Type", "application/json")
	httpClient := *client.http
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := httpClient.Do(req)
	if err != nil {
		client.forgetAddress()
		return none, err
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return noderec.NewAppUpdateAnswer(false, noderec.AppUpdateUnsupported), nil
	default:
		return none, fmt.Errorf("remote update: HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, noderec.MaxAppUpdateBytes+1))
	if err != nil {
		return none, err
	}
	return noderec.ParseAppUpdateAnswer(data), nil
}
