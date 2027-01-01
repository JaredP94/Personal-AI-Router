// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"nvpair-shared/applog"
	"nvpair-shared/clustertrust"
	settings "nvpair-shared/enginesettings"
	"nvpair-shared/noderec"
	"nvpair-shared/reach"
	"nvpair-shared/workerhealth"
)

// Version is stamped at build time via -ldflags "-X main.Version=...".
// See versions.json at the repo root for the source of truth.
var Version = "dev"

// ReadyParams is the payload of the one-shot "engine:ready" notification.
type ReadyParams struct {
	Version string `json:"version"`
}

type engineParam struct {
	Engine string `json:"engine"`
	Port   int    `json:"port,omitempty"`
}

// opParam is the lifecycle-op input. Port (start) and Start (install) are
// optional, per-call overrides; no manifest mutation, no persistence.
type opParam struct {
	Engine string `json:"engine"`
	Port   int    `json:"port,omitempty"`
	Bind   string `json:"bind,omitempty"`
	Start  bool   `json:"start,omitempty"`
}

type actionParam struct {
	OpID   string          `json:"opId,omitempty"`
	Engine string          `json:"engine"`
	Action string          `json:"action"`
	Params json.RawMessage `json:"params,omitempty"`
}

// setPortParam is the engine:set-port input: the engine whose server port to
// change and the new port. The chosen port is persisted as a manifest
// override and applied (the engine is bounced onto it if running).
type setPortParam struct {
	Engine string `json:"engine"`
	Port   int    `json:"port"`
}

// Lifecycle methods the broker sends to this worker.
const (
	restoreEnabledMethod  = "engine:restore-enabled"
	prepareShutdownMethod = "engine:prepare-shutdown"
)

// Manager is the engine-manager's JSON-RPC front end. It dispatches the
// engine:* surface to the Executor. Long-running operations (install,
// start, stop, restart, action) run in their own goroutine so the read
// loop never blocks; the codec serializes the concurrent responses.
type Manager struct {
	trustChanges         *trustChangeHub
	peerSettingsInterval time.Duration
	peerSettingsWake     chan struct{}
	remotePullMu         sync.Mutex
	remotePulls          map[string]*remotePull
	codec                *Codec
	settingsRelay        settingsRelay
	callbackLimit        time.Duration // 0 means settingsCallbackLimit; tests shorten it
	managedPortsMu       sync.Mutex
	managedPorts         map[string]*managedPortMove
	exec                 *Executor
	peers                *peerDirectory
	addrs                *reach.Chooser
	mesh                 *clustertrust.Mesh // cluster identity + pins for dialing peers' ec surfaces
	// remoteHTTP / readyHTTP are long-lived per-peer mTLS pools. A throwaway
	// Transport per engine:remote-* call leaked the idle socket. readyHTTP
	// uses the longer header budget for start/delete (see waitsForEngineReadiness).
	remoteHTTP *clustertrust.PeerClientPool
	readyHTTP  *clustertrust.PeerClientPool
	// settingsHTTP waits as long as a peer's settings relay may take.
	settingsHTTP *clustertrust.PeerClientPool
	cancel       context.CancelFunc
}

func NewManager(codec *Codec, exec *Executor, mesh *clustertrust.Mesh) *Manager {
	// cancel defaults to a no-op so the "shutdown" handler is safe even if
	// handleMessage is reached before Run() installs the real CancelFunc
	// (e.g. a unit test calling it directly); Run overwrites it.
	m := &Manager{
		peerSettingsWake:     make(chan struct{}, 1),
		peerSettingsInterval: peerSettingsBackstopInterval,
		codec:                codec,
		settingsRelay:        settingsRelay{send: codec.Notify},
		exec:                 exec,
		peers:                newPeerDirectory(),
		addrs:                reach.NewChooser(),
		mesh:                 mesh,
		remoteHTTP: clustertrust.NewPeerClientPoolOpts(mesh, clustertrust.PeerClientOptions{
			ResponseHeaderTimeout: remoteResponseHeaderTimeout,
		}),
		readyHTTP: clustertrust.NewPeerClientPoolOpts(mesh, clustertrust.PeerClientOptions{
			ResponseHeaderTimeout: remoteReadyResponseHeaderTimeout,
		}),
		settingsHTTP: clustertrust.NewPeerClientPoolOpts(mesh, clustertrust.PeerClientOptions{
			ResponseHeaderTimeout: remoteSettingsResponseHeaderTimeout,
		}),
		cancel: func() {},
	}
	if exec != nil {
		exec.settingsParent = m.settingsRelay.call
		exec.appUpdateParent = m.settingsRelay.updateApp
	}
	return m
}

func (m *Manager) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	m.cancel = cancel
	defer cancel()

	if err := m.codec.Notify("engine:ready", ReadyParams{Version: Version}); err != nil {
		return fmt.Errorf("failed to send ready notification: %w", err)
	}

	// Subscribe to the broker's discovery relay for ec peers (nodes exposing the
	// remote-control surface). They arrive as discovery:nodes snapshots handled
	// in handleMessage. Non-fatal: the directory just stays empty if the parent
	// isn't a relay-aware broker, and remote calls then resolve to no target.
	if err := m.codec.Notify(noderec.MethodSubscribe, noderec.SubscribeParams{Services: []noderec.ServiceKey{noderec.ServiceEngineControl}}); err != nil {
		slog.Warn("failed to subscribe to discovery relay for ec peers", "err", err)
	}

	// Inspection waits for explicit local interest; it has no watcher or poll.
	go m.exec.inspection.publish(ctx, func(snapshot inspectionSnapshot) {
		_ = m.codec.Notify(inspectionChanged, snapshot)
	})

	// Watch each running engine's loaded-model set and emit engine:models-changed
	// on change (load/unload, JIT auto-load, TTL eviction). Bound to ctx: stops
	// when the read loop exits below.
	go m.exec.watchLoaded(ctx)
	settingsDone := make(chan struct{})
	go func() {
		defer close(settingsDone)
		m.watchPeerSettings(ctx)
	}()

	err := m.readLoop(ctx)
	// Cancel first so any in-flight start aborts at its readiness wait,
	// then stop engines so the parent's exit doesn't orphan them.
	m.exec.shuttingDown.Store(true)
	cancel()
	m.exec.shutdown()
	<-settingsDone
	m.remoteHTTP.CloseIdle()
	m.readyHTTP.CloseIdle()
	m.settingsHTTP.CloseIdle()
	return err
}

func (m *Manager) readLoop(ctx context.Context) error {
	for {
		msg, err := m.codec.Read()
		if err != nil {
			if err == io.EOF || ctx.Err() != nil {
				return nil
			}
			var de *DecodeError
			if errors.As(err, &de) {
				log.Printf("JSON-RPC decode error (skipping frame): %v", err)
				continue
			}
			// Terminal transport/scanner error — stop instead of spinning.
			log.Printf("JSON-RPC read error (terminal): %v", err)
			return err
		}
		m.handleMessage(ctx, msg)
		if ctx.Err() != nil {
			return nil
		}
	}
}

func (m *Manager) handleMessage(ctx context.Context, msg *Message) {
	if m.handleSettingsMessage(ctx, msg) {
		return
	}
	if msg.Method == applog.SetLevelMethod {
		resolved, err := applog.HandleSetLevelParams(msg.Params)
		if msg.IsRequest() {
			if err != nil {
				m.codec.RespondError(msg.ID, -32602, err.Error())
				return
			}
			m.codec.Respond(msg.ID, map[string]string{"level": resolved})
		}
		if err != nil {
			slog.Warn("log/set-level rejected", "err", err)
		} else {
			slog.Info("log level changed", "level", resolved)
		}
		return
	}

	if msg.Method == noderec.NotifyNodes {
		m.applyDiscovery(msg)
		return
	}
	if msg.Method == restoreEnabledMethod && msg.IsNotification() {
		var p settings.RestoreEnabled
		if len(msg.Params) > 0 && json.Unmarshal(msg.Params, &p) != nil {
			slog.Warn("invalid enabled-engine restoration gate; restoration skipped")
			return
		}
		go func() {
			m.exec.reportCompletedRepairs()
			if err := m.exec.RestoreEnabled(ctx, p.ExcludedEngines...); err != nil {
				if m.exec.inspectIntent().CanReset {
					m.exec.reportDamagedIntent()
				}
				slog.Warn("one or more enabled engines could not be restored", "cause", m.exec.lifecycleMessage("", err))
			}
		}()
		return
	}

	if !msg.IsRequest() {
		if msg.IsNotification() {
			log.Printf("ignoring incoming notification: %s", msg.Method)
		}
		return
	}

	switch msg.Method {
	case workerhealth.Method:
		if err := m.codec.Respond(msg.ID, workerhealth.OK()); err != nil {
			slog.Error("failed to respond to worker/health", "err", err)
		}

	case "shutdown":
		if err := m.codec.Respond(msg.ID, nil); err != nil {
			log.Printf("failed to respond to shutdown: %v", err)
		}
		log.Println("shutdown requested via JSON-RPC")
		m.cancel()

	case inspectionMethod:
		if !validInspectionParams(msg.Params) {
			m.codec.RespondError(msg.ID, -32602, "expected empty object")
			return
		}
		go func() {
			snapshot, err := m.exec.inspectUpdates(ctx)
			if err != nil {
				m.codec.RespondError(msg.ID, -32000, "inspection unavailable")
				return
			}
			m.codec.Respond(msg.ID, snapshot)
		}()

	case "engine:get-installed":
		go func() {
			m.codec.Respond(msg.ID, map[string]any{"engines": m.exec.GetInstalled()})
		}()

	case prepareShutdownMethod:
		go func() {
			m.exec.shutdown()
			m.codec.Respond(msg.ID, nil)
		}()

	case "engine:describe":
		var p engineParam
		if !m.parse(msg, &p) {
			return
		}
		mf, ok := m.exec.reg.Get(p.Engine)
		if !ok {
			m.codec.RespondError(msg.ID, -32602, fmt.Sprintf("unknown engine %q", p.Engine))
			return
		}
		m.codec.Respond(msg.ID, mf)

	case "engine:status":
		var p engineParam
		if !m.parse(msg, &p) {
			return
		}
		go func() {
			st, err := m.exec.StatusAtPort(p.Engine, p.Port)
			m.respondOrErr(msg, st, err)
		}()

	case "engine:logs":
		var p engineParam
		if !m.parse(msg, &p) {
			return
		}
		lines, err := m.exec.Logs(p.Engine)
		m.respondOrErr(msg, map[string]any{"lines": lines}, err)

	case "engine:errors":
		m.codec.Respond(msg.ID, map[string]any{"errors": m.exec.Errors()})

	case "engine:model-catalog":
		var p struct {
			Query string `json:"query,omitempty"`
		}
		if !m.parse(msg, &p) {
			return
		}
		go func() {
			rows, err := m.exec.llamaHub.catalog(ctx, p.Query)
			m.respondOrErr(msg, map[string]any{"models": rows}, err)
		}()

	case "engine:models":
		go m.runModels(ctx, msg)

	case "engine:install", "engine:uninstall", "engine:start", "engine:stop", "engine:restart":
		go m.runOp(ctx, msg)

	case "engine:repair":
		go m.runRepair(msg)

	case "engine:intent-status", "engine:reset-intent":
		if !validInspectionParams(msg.Params) {
			m.codec.RespondError(msg.ID, -32602, "expected empty object")
			return
		}
		if msg.Method == "engine:intent-status" {
			go func() { m.codec.Respond(msg.ID, m.exec.inspectIntent()) }()
		} else {
			go m.runResetIntent(msg)
		}

	case "engine:install-tool":
		go m.runInstallTool(ctx, msg)

	case "engine:set-port":
		go m.runSetPort(ctx, msg)

	case "internal:set-port":
		m.startManagedPort(ctx, msg)

	case "internal:resolve-managed-port":
		m.startManagedPortResolution(ctx, msg)

	case "internal:cancel-set-port":
		m.cancelManagedPort(msg)

	case "internal:set-reserved-port":
		var p struct {
			Port int `json:"port"`
		}
		if !m.parse(msg, &p) {
			return
		}
		if err := m.exec.SetReservedPort(p.Port); err != nil {
			m.codec.RespondError(msg.ID, -32602, err.Error())
			return
		}
		m.codec.Respond(msg.ID, map[string]int{"port": p.Port})

	case "engine:cancel-pull":
		var p cancelPullRequest
		if !m.parse(msg, &p) {
			return
		}
		if p.Engine == "" || p.Model == "" || p.OpID == "" {
			m.codec.RespondError(msg.ID, -32602, "engine, model and opId are required")
			return
		}
		m.codec.Respond(msg.ID, map[string]bool{"accepted": m.exec.CancelModelPull(p.Engine, p.Model, p.OpID)})

	case "engine:action":
		go m.runAction(ctx, msg)

	case "engine:get-activity":
		m.codec.Respond(msg.ID, map[string]bool{"busy": m.exec.activity.Load() > 0})

	case "engine:remote-update-app":
		go m.remoteUpdateApp(ctx, msg)

	case "engine:remote-get-installed", "engine:remote-install", "engine:remote-install-tool", "engine:remote-pull-model",
		"engine:remote-load-model", "engine:remote-unload-model", "engine:remote-delete-model",
		"engine:remote-start", "engine:remote-stop", "engine:remote-cancel-pull":
		go m.runRemote(ctx, msg)

	default:
		m.codec.RespondError(msg.ID, -32601, fmt.Sprintf("method not found: %s", msg.Method))
	}
}

// runOp executes a lifecycle op asynchronously and responds with the
// engine's resulting status (or an error).
func (m *Manager) runOp(ctx context.Context, msg *Message) {
	var p opParam
	if !m.parse(msg, &p) {
		return
	}
	if p.Engine == "" {
		m.codec.RespondError(msg.ID, -32602, "engine is required")
		return
	}
	if p.Port < 0 || p.Port > 65535 {
		m.codec.RespondError(msg.ID, -32602, "port must be between 0 and 65535")
		return
	}
	if p.Bind != "" {
		ip := net.ParseIP(p.Bind)
		if ip == nil {
			m.codec.RespondError(msg.ID, -32602, "bind must be a valid IP address")
			return
		}
		if !ip.IsLoopback() && !m.lanBindAllowed(ctx) {
			m.codec.RespondError(msg.ID, -32602, "bind must be a loopback address unless engine_allow_lan_bind is enabled")
			return
		}
	}
	if _, exists := m.exec.reg.Get(p.Engine); !exists {
		m.codec.RespondError(msg.ID, -32000, errUnknownEngine.Error())
		return
	}
	if _, err := engineResource(p.Engine); err != nil {
		m.codec.RespondError(msg.ID, -32000, err.Error())
		return
	}
	opts := startOpts{Port: p.Port, Bind: p.Bind}
	var err error
	switch msg.Method {
	case "engine:install":
		err = m.exec.Install(ctx, p.Engine, p.Start, opts)
	case "engine:uninstall":
		err = m.exec.Uninstall(ctx, p.Engine)
	case "engine:start":
		err = m.exec.StartWith(ctx, p.Engine, opts)
	case "engine:stop":
		err = m.exec.Stop(p.Engine)
	case "engine:restart":
		err = m.exec.Restart(ctx, p.Engine)
	}
	if err != nil {
		m.codec.RespondError(msg.ID, -32000, m.exec.lifecycleMessage(p.Engine, err))
		return
	}
	st, err := m.exec.Status(p.Engine)
	m.respondOrErr(msg, st, err)
}

// runSetPort persists an engine's server port (as a manifest override) and
// applies it, responding with the engine's resulting status.
func (m *Manager) runSetPort(ctx context.Context, msg *Message) {
	var p setPortParam
	if !m.parse(msg, &p) {
		return
	}
	if p.Engine == "" {
		m.codec.RespondError(msg.ID, -32602, "engine is required")
		return
	}
	if p.Port < 1 || p.Port > 65535 {
		m.codec.RespondError(msg.ID, -32602, "port must be between 1 and 65535")
		return
	}
	st, err := m.exec.SetPort(ctx, p.Engine, p.Port)
	if err != nil {
		m.codec.RespondError(msg.ID, -32000, m.exec.lifecycleMessage(p.Engine, err))
		return
	}
	m.codec.Respond(msg.ID, st)
}

// runModels answers engine:models with the union of running engines' model
// lists plus per-engine attribution (modelsByEngine). It runs async (like
// engine:action) because it makes one loopback HTTP call per running engine and
// must not block the read loop.
func (m *Manager) runModels(ctx context.Context, msg *Message) {
	m.codec.Respond(msg.ID, m.exec.ModelsResult(ctx))
}

func (m *Manager) runAction(ctx context.Context, msg *Message) {
	var p actionParam
	if !m.parse(msg, &p) {
		return
	}
	if p.Engine == "" || p.Action == "" {
		m.codec.RespondError(msg.ID, -32602, "engine and action are required")
		return
	}
	// A model pull is routed through the streaming path so a local pull emits
	// live engine:pull-progress just like a remote pull relays
	// engine:remote-progress; the response is still the action's terminal result
	// rather than a buffered progress blob.
	var res json.RawMessage
	var err error
	if p.Action == pullModelAction {
		model := modelFromParams(p.Params)
		res, err = m.exec.PullModelStream(ctx, p.Engine, model, p.Params, p.OpID)
		if err != nil {
			// trackedPull already emitted the attributed terminal state. Do
			// not publish another, model-less error against a concurrent pull.
			userMsg := formatEnginePullError(m.exec.engineDisplayName(p.Engine), err)
			m.codec.RespondError(msg.ID, -32000, userMsg)
			return
		}
	} else {
		res, err = m.exec.Action(ctx, p.Engine, p.Action, p.Params)
	}
	if err != nil {
		message := m.exec.coordinationMessage(p.Engine, err)
		if i := strings.Index(err.Error(), "failed to restart: "); message != "" && i >= 0 {
			// The action itself ran: keep saying so before the safe cause.
			message = err.Error()[:i] + "failed to restart: " + message
		}
		if message == "" {
			message = err.Error()
		}
		m.codec.RespondError(msg.ID, -32000, message)
		return
	}
	// An action may have changed what's resident (load/unload/pull/delete/run, or
	// a chat that JIT-loads); nudge the loaded watcher so engine:models-changed
	// fires promptly instead of waiting for the next poll tick. Pure reads
	// (list_models/loaded_models/list_downloaded) can't move residency, so skip
	// the nudge and its wasted sweep for them.
	if !residencyNeutralActions[p.Action] {
		m.exec.pokeLoaded()
	}
	m.codec.Respond(msg.ID, res)
}

// applyDiscovery folds a discovery:nodes snapshot (the broker relay's full
// filtered ec set) into the peer directory, replacing it wholesale.
func (m *Manager) applyDiscovery(msg *Message) {
	var res noderec.GetNodesResult
	if err := json.Unmarshal(msg.Params, &res); err != nil {
		slog.Debug("invalid discovery:nodes snapshot", "err", err)
		return
	}
	m.updateDownloadPeers(res.Nodes)
}

func (m *Manager) parse(msg *Message, v any) bool {
	if err := json.Unmarshal(msg.Params, v); err != nil {
		m.codec.RespondError(msg.ID, -32602, "invalid params: "+err.Error())
		return false
	}
	return true
}

func (m *Manager) respondOrErr(msg *Message, result any, err error) {
	if err != nil {
		m.codec.RespondError(msg.ID, -32000, err.Error())
		return
	}
	m.codec.Respond(msg.ID, result)
}
