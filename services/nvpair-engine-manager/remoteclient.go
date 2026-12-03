// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// remoteclient.go is the outbound half of remote engine management: dialing a
// peer's ec surface over pin-based mTLS. It presents this node's cluster leaf
// and pins the peer's exact server cert (nvpair-shared/clustertrust), so a call
// only succeeds against a peer we hold a pin for — the same trust decision the
// server side enforces with a 403.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	settings "nvpair-shared/enginesettings"
)

const (
	remoteResponseHeaderTimeout      = 30 * time.Second
	remoteReadyResponseHeaderTimeout = 11 * time.Minute
	// remoteSettingsResponseHeaderTimeout covers a peer's settings call, which
	// answers only after its broker finishes (ApplyBudget) and its relay
	// returns (RelayBudget). A shorter wait would report failure while the
	// accepted change carried on. Desktop's envelope is longer still.
	remoteSettingsResponseHeaderTimeout = settings.RelayBudget
	// remoteStreamFrameBytes caps one NDJSON progress or result frame.
	remoteStreamFrameBytes = 1 << 20
)

// remoteFrameError preserves an optional JSON-RPC code from an ec error frame.
type remoteFrameError struct {
	Code int
	Msg  string
}

func (e *remoteFrameError) Error() string { return e.Msg }

// remoteClient talks to one peer's ec surface.
type remoteClient struct {
	http *http.Client
	// readyHTTP serves endpoints whose peer may withhold response headers during
	// engine readiness or model loading. See waitsForEngineReadiness.
	readyHTTP *http.Client
	// settingsHTTP serves the peer's settings endpoints. See
	// remoteSettingsResponseHeaderTimeout.
	settingsHTTP *http.Client
	base         string // https://<ip>:<port>
	forget       func()
}

// waitsForEngineReadiness reports whether a peer may only answer after an
// engine is healthy or a model is loaded, which the ordinary 30s
// response-header budget cannot cover. Every engine's load can wait on a cold
// model: the bundled load actions declare a 600 s header wait (timeout_s), and
// the peer's own action timeout still bounds the call.
//
// Cutting such a call off is worse than slow. The initiator's cancellation
// propagates into the peer's in-flight handler, so bringUpCommand tears the
// engine back down — for a delete that means the files are gone, the engine is
// left stopped, and the caller is told the delete failed.
func waitsForEngineReadiness(path string) bool {
	// controlDeletePath: LM Studio's delete_model declares restart_after, so the
	// peer replies only after the post-delete restart is ready.
	return path == controlLoadPath || path == controlStartPath || path == controlDeletePath
}

func newRemoteHTTPClient(base *http.Transport, responseHeaderTimeout time.Duration) *http.Client {
	tr := base.Clone()
	tr.ResponseHeaderTimeout = responseHeaderTimeout
	return &http.Client{Transport: tr}
}

// remoteClient builds a pinned-mTLS client for a target peer. It fails when this
// node isn't clustered or the peer isn't a pinned cluster member. Membership is
// re-derived per call, so remote management becomes available as soon as this
// node joins a cluster and stops the moment it leaves.
func (m *Manager) remoteClient(ctx context.Context, peer ecPeer) (*remoteClient, error) {
	m.mesh.Refresh()
	if !m.mesh.Clustered() {
		return nil, fmt.Errorf("this node is not clustered; remote engine management is unavailable")
	}
	m.remoteHTTP.DropUnpinned()
	m.readyHTTP.DropUnpinned()
	m.settingsHTTP.DropUnpinned()
	httpClient, ok := m.remoteHTTP.Client(peer.clusterUUID)
	if !ok {
		return nil, fmt.Errorf("node %q is not a pinned cluster peer", peer.nodeID)
	}
	readyClient, ok := m.readyHTTP.Client(peer.clusterUUID)
	if !ok {
		return nil, fmt.Errorf("node %q is not a pinned cluster peer", peer.nodeID)
	}
	settingsClient, ok := m.settingsHTTP.Client(peer.clusterUUID)
	if !ok {
		return nil, fmt.Errorf("node %q is not a pinned cluster peer", peer.nodeID)
	}
	// No total client timeout: install/pull run for minutes, bounded on the
	// server by the executor's action ceiling. ResponseHeaderTimeout still
	// guards a peer that accepts the connection but never replies (ordinary
	// vs readiness budgets live on the two pools).
	candidates := make([]string, 0, len(peer.addresses))
	for _, address := range peer.addresses {
		candidates = append(candidates, net.JoinHostPort(address, strconv.Itoa(peer.port)))
	}
	hostport := m.addrs.ChooseWithin(ctx, peer.nodeID, candidates)
	return &remoteClient{
		http:         httpClient,
		readyHTTP:    readyClient,
		settingsHTTP: settingsClient,
		base:         "https://" + hostport,
		forget:       func() { m.addrs.Forget(peer.nodeID) },
	}, nil
}

func (c *remoteClient) forgetAddress() {
	if c.forget != nil {
		c.forget()
	}
}

// getEngines fetches the peer's engine status list (GET /v1/engines), returning
// the raw {"engines":[...]} object.
func (c *remoteClient) getEngines(ctx context.Context) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+controlEnginesPath, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.forgetAddress()
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("remote engines: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return json.RawMessage(data), nil
}

// postJSON POSTs body to a non-streaming ec endpoint and returns the raw JSON
// response (e.g. an EngineStatus from start/stop).
func (c *remoteClient) postJSON(ctx context.Context, path, engine string, body any) (json.RawMessage, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := c.http
	switch {
	case strings.HasPrefix(path, settingsPath) && c.settingsHTTP != nil:
		client = c.settingsHTTP
	case waitsForEngineReadiness(path) && c.readyHTTP != nil:
		client = c.readyHTTP
	}
	resp, err := client.Do(req)
	if err != nil {
		c.forgetAddress()
		return nil, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("remote %s: HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return json.RawMessage(data), nil
}

// stream POSTs body to a streaming ec endpoint and consumes its NDJSON frames,
// calling onProgress for each progress frame and returning the terminal result
// frame. An error frame (or a stream that ends without a result) is an error.
func (c *remoteClient) stream(ctx context.Context, path string, body any, onProgress func(streamFrame)) (streamFrame, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return streamFrame{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(b))
	if err != nil {
		return streamFrame{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		c.forgetAddress()
		return streamFrame{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return streamFrame{}, fmt.Errorf("remote %s: HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(data)))
	}

	// The limit applies per frame, so a long operation can report progress
	// for as long as it runs while no single frame can grow without bound.
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 4096), remoteStreamFrameBytes)
	var result streamFrame
	haveResult := false
	for scanner.Scan() {
		// Scan can yield a buffered frame even after the caller cancels.
		if err := ctx.Err(); err != nil {
			return streamFrame{}, err
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var f streamFrame
		if derr := json.Unmarshal(line, &f); derr != nil {
			return streamFrame{}, fmt.Errorf("remote %s: decode frame: %w", path, derr)
		}
		switch f.Type {
		case "progress":
			if onProgress != nil {
				onProgress(f)
			}
		case "result":
			result = f
			haveResult = true
		case "error":
			return streamFrame{}, &remoteFrameError{Code: f.Code, Msg: f.Message}
		}
	}
	if err := ctx.Err(); err != nil {
		return streamFrame{}, err
	}
	if err := scanner.Err(); err != nil {
		return streamFrame{}, fmt.Errorf("remote %s: read frame: %w", path, err)
	}
	if !haveResult {
		return streamFrame{}, fmt.Errorf("remote %s: stream ended without a result", path)
	}
	return result, nil
}
