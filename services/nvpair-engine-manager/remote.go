// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// remote.go implements the engine:remote-* methods: the local engine-manager
// acting as a client that drives a peer's ec surface on behalf of a UI. The
// broker relays engine:* verbatim, so these arrive here directly. Each resolves
// the target node in the ec peer directory, dials it over pinned mTLS, and (for
// the streaming ops) relays progress up as engine:remote-progress before
// settling the request with the terminal result.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	settings "nvpair-shared/enginesettings"
)

const remotePullReturnMargin = 50 * time.Second

// remoteParam is the shared input for the engine:remote-* methods. Fields not
// relevant to a given method are ignored.
type remoteParam struct {
	OpID   string          `json:"opId,omitempty"`
	Node   string          `json:"node"`
	Engine string          `json:"engine,omitempty"`
	Tool   string          `json:"tool,omitempty"`
	Start  bool            `json:"start,omitempty"`
	Port   int             `json:"port,omitempty"`
	Model  string          `json:"model,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

// remoteProgress is the engine:remote-progress notification payload the broker
// forwards to a subscribed UI.
type remoteProgress struct {
	Model     string `json:"model,omitempty"`
	CanCancel bool   `json:"canCancel,omitempty"`
	OpID      string `json:"opId"`
	Node      string `json:"node"`
	Engine    string `json:"engine,omitempty"`
	Op        string `json:"op,omitempty"`
	Stage     string `json:"stage,omitempty"`
	Percent   int    `json:"percent,omitempty"`
	Message   string `json:"message,omitempty"`
}

// newOpID mints a random correlation id for a remote operation.
func newOpID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// runRemote dispatches an engine:remote-* request. It runs on its own goroutine
// (like the other long ops) so the read loop stays responsive during a
// multi-minute remote install/pull.
func (m *Manager) runRemote(ctx context.Context, msg *Message) {
	var p remoteParam
	if !m.parse(msg, &p) {
		return
	}
	switch msg.Method {
	case "engine:remote-install", "engine:remote-install-tool", "engine:remote-pull-model", "engine:remote-delete-model":
		defer m.exec.working()()
	}

	if p.Engine == "lmstudio" && (msg.Method == "engine:remote-load-model" || msg.Method == "engine:remote-unload-model" || msg.Method == "engine:remote-delete-model") {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, settings.LMStudioModelRemoteBudget)
		defer cancel()
	}
	// Include peer resolution and transport in the same bounded operation.
	// The return margin covers the peer's bounded CLI stop after its action
	// deadline, while remaining below the broker's 31-minute envelope.
	if msg.Method == "engine:remote-cancel-pull" || msg.Method == "engine:remote-pull-model" {
		budget := pullCancelAcceptTimeout
		if msg.Method == "engine:remote-pull-model" {
			budget = m.exec.actionTimeout + remotePullReturnMargin
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, budget)
		defer cancel()
	}
	if p.Node == "" {
		m.codec.RespondError(msg.ID, -32602, "node is required")
		return
	}
	peer, ok := m.peers.lookup(p.Node)
	if !ok {
		m.codec.RespondError(msg.ID, -32000, "node "+p.Node+" is not a discovered ec peer")
		return
	}
	if !peer.verified {
		m.codec.RespondError(msg.ID, -32000, "remote operations require a verified peer")
		return
	}
	client, err := m.remoteClient(ctx, peer)
	if err != nil {
		m.codec.RespondError(msg.ID, -32000, err.Error())
		return
	}

	switch msg.Method {
	case "engine:remote-get-installed":
		res, err := client.getEngines(ctx)
		m.respondOrErr(msg, res, err)

	case "engine:remote-install":
		if p.Engine == "" {
			m.codec.RespondError(msg.ID, -32602, "engine is required")
			return
		}
		opID := newOpID()
		body := installRequest{OpID: opID, Engine: p.Engine, Start: p.Start}
		terminal, err := client.stream(ctx, controlInstallPath, body, m.remoteProgressFn(opID, peer.nodeID))
		if err != nil {
			m.codec.RespondError(msg.ID, -32000, err.Error())
			return
		}
		m.codec.Respond(msg.ID, map[string]any{"opId": opID, "status": terminal.Status})

	case "engine:remote-install-tool":
		if p.Tool == "" {
			m.codec.RespondError(msg.ID, -32602, "tool is required")
			return
		}
		opID := newOpID()
		body := toolInstallRequest{OpID: opID, Tool: p.Tool}
		terminal, err := client.stream(ctx, controlToolInstallPath, body, m.remoteProgressFn(opID, peer.nodeID))
		if err != nil {
			m.codec.RespondError(msg.ID, rpcCodeFor(err), err.Error())
			return
		}
		m.codec.Respond(msg.ID, map[string]any{"opId": opID, "result": terminal.Result})

	case "engine:remote-pull-model":
		if p.Engine == "" {
			m.codec.RespondError(msg.ID, -32602, "engine is required")
			return
		}
		if model := modelFromParams(p.Params); model != "" {
			p.Model = model
		}
		if p.Model == "" {
			m.codec.RespondError(msg.ID, -32602, "model or params is required")
			return
		}
		opID := p.OpID
		if opID == "" {
			opID = newOpID()
		}
		ctx, finish, err := m.trackRemotePull(ctx, opID, peer.nodeID)
		if err != nil {
			m.codec.RespondError(msg.ID, -32000, err.Error())
			return
		}
		defer finish()
		body := pullRequest{OpID: opID, Engine: p.Engine, Model: p.Model, Params: p.Params}
		relay := m.remoteProgressFn(opID, peer.nodeID)
		var terminalProgress streamFrame
		terminal, err := client.stream(ctx, controlPullPath, body, func(f streamFrame) {
			if p.Engine == "ollama" && terminalPullStage(f.Stage) {
				// Publish this detail only once the peer confirms the outcome.
				terminalProgress = f
				return
			}
			relay(f)
		})
		stage, message := "done", ""
		if err != nil {
			var frameError *remoteFrameError
			if errors.As(err, &frameError) && ctx.Err() == nil {
				stage, message = "error", err.Error()
			} else {
				stage, message = "interrupted", "Download interrupted — retry to resume"
			}
		} else {
			var result struct {
				Status string `json:"status"`
			}
			if json.Unmarshal(terminal.Result, &result) == nil && (result.Status == "cancelled" || result.Status == "interrupted") {
				stage = result.Status
			}
		}
		// Hub progress is lossy; the terminal stream result is authoritative.
		// Publish its state before replying, even if the hub's last frame dropped.
		final := streamFrame{Engine: p.Engine, Model: p.Model, Op: "pull", Stage: stage, Message: message}
		if stage == terminalProgress.Stage {
			final.Percent = terminalProgress.Percent
			if final.Message == "" {
				final.Message = terminalProgress.Message
			}
		}
		relay(final)
		if err != nil {
			m.codec.RespondError(msg.ID, -32000, err.Error())
			return
		}
		m.codec.Respond(msg.ID, map[string]any{"opId": opID, "result": terminal.Result})

	case "engine:remote-cancel-pull":
		if p.Engine == "" || p.Model == "" || p.OpID == "" {
			m.codec.RespondError(msg.ID, -32602, "engine, model and opId are required")
			return
		}
		res, err := client.postJSON(ctx, controlCancelPullPath, p.Engine, cancelPullRequest{Engine: p.Engine, Model: p.Model, OpID: p.OpID})
		m.respondOrErr(msg, res, err)

	case "engine:remote-load-model", "engine:remote-unload-model", "engine:remote-delete-model":
		if p.Engine == "" {
			m.codec.RespondError(msg.ID, -32602, "engine is required")
			return
		}
		if p.Model == "" {
			m.codec.RespondError(msg.ID, -32602, "model is required")
			return
		}
		path := controlLoadPath
		switch msg.Method {
		case "engine:remote-unload-model":
			path = controlUnloadPath
		case "engine:remote-delete-model":
			path = controlDeletePath
		}
		res, err := client.postJSON(ctx, path, p.Engine, modelActionRequest{Engine: p.Engine, Model: p.Model})
		m.respondOrErr(msg, res, err)

	case "engine:remote-start":
		if p.Engine == "" {
			m.codec.RespondError(msg.ID, -32602, "engine is required")
			return
		}
		res, err := client.postJSON(ctx, controlStartPath, p.Engine, startRequest{Engine: p.Engine, Port: p.Port})
		m.respondOrErr(msg, res, err)

	case "engine:remote-stop":
		if p.Engine == "" {
			m.codec.RespondError(msg.ID, -32602, "engine is required")
			return
		}
		res, err := client.postJSON(ctx, controlStopPath, p.Engine, stopRequest{Engine: p.Engine})
		m.respondOrErr(msg, res, err)

	default:
		m.codec.RespondError(msg.ID, -32601, "method not found: "+msg.Method)
	}
}

// remoteProgressFn returns an onProgress callback that relays a peer's stream
// frames up as engine:remote-progress notifications, stamped with our opId and
// the target node id.
func (m *Manager) remoteProgressFn(opID, node string) func(streamFrame) {
	return func(f streamFrame) {
		p := remoteProgress{
			OpID: opID, Node: node, Engine: f.Engine, Op: f.Op,
			Stage: f.Stage, Message: f.Message, Model: f.Model, CanCancel: f.CanCancel,
		}
		if wirePercentIncluded(f.Percent) {
			p.Percent = f.Percent
		}
		_ = m.codec.Notify("engine:remote-progress", p)
	}
}
