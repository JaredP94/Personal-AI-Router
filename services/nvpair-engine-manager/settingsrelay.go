// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	settings "nvpair-shared/enginesettings"
)

// settingsCallbackLimit bounds each admit and settle, which run while
// the engine lock is held.
const settingsCallbackLimit = 15 * time.Second

// launchPresenceBudget gives get-launch time to confirm a refused listener without waiting on a silent one.
const launchPresenceBudget = 3 * presenceRefusalWindow

// Only this read is relayed upward; the worker cannot mutate node settings.
const lanBindSettingMethod = "settings/get-engine-allow-lan-bind"

type settingsReply struct {
	ID     string          `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  string          `json:"error,omitempty"`
}

type settingsRelay struct {
	mu      sync.Mutex
	pending map[string]chan settingsReply
	updates int // entries of pending that are app update waits
	send    func(string, any) error
}

func (r *settingsRelay) call(ctx context.Context, method string, request settings.Request, caller string) (json.RawMessage, error) {
	return r.roundTrip(ctx, settings.Relay{Method: method, Request: request, Caller: caller})
}

// roundTrip sends message under a new id and waits for its reply.
func (r *settingsRelay) roundTrip(ctx context.Context, message settings.Relay) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, settings.RelayBudget)
	defer cancel()
	id := newOpID()
	message.ID = id
	ch := make(chan settingsReply, 1)
	// Update waits are bounded where they arrive and don't use up ordinary requests.
	update := message.Method == settings.UpdateAppMethod
	r.mu.Lock()
	if !update && len(r.pending)-r.updates >= 64 {
		r.mu.Unlock()
		return nil, fmt.Errorf("too many settings requests")
	}
	if r.pending == nil {
		r.pending = make(map[string]chan settingsReply)
	}
	r.pending[id] = ch
	if update {
		r.updates++
	}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.pending, id)
		if update {
			r.updates--
		}
	}()
	if err := r.send("engine:settings-request", message); err != nil {
		return nil, err
	}
	select {
	case reply := <-ch:
		if reply.Error != "" {
			return nil, fmt.Errorf("%s", reply.Error)
		}
		return reply.Result, nil
	case <-ctx.Done():
		_ = r.send("engine:settings-cancel", map[string]string{"id": id})
		return nil, ctx.Err()
	}
}

// lanBindAllowed reads through on each non-loopback override. Missing settings,
// malformed values, transport failures and timeouts all deny permission.
func (m *Manager) lanBindAllowed(parent context.Context) bool {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	if ctx.Err() != nil {
		return false
	}
	r := &m.settingsRelay
	id := newOpID()
	ch := make(chan settingsReply, 1)
	r.mu.Lock()
	if len(r.pending)-r.updates >= 64 {
		r.mu.Unlock()
		return false
	}
	if r.pending == nil {
		r.pending = make(map[string]chan settingsReply)
	}
	r.pending[id] = ch
	r.mu.Unlock()
	defer func() { r.mu.Lock(); delete(r.pending, id); r.mu.Unlock() }()
	if err := r.send("engine:settings-request", map[string]string{"id": id, "method": lanBindSettingMethod}); err != nil {
		return false
	}
	select {
	case reply := <-ch:
		var result struct {
			Value *bool `json:"value"`
		}
		return reply.Error == "" && json.Unmarshal(reply.Result, &result) == nil && result.Value != nil && *result.Value
	case <-ctx.Done():
		return false
	}
}

func (r *settingsRelay) reply(raw json.RawMessage) {
	var reply settingsReply
	if json.Unmarshal(raw, &reply) != nil {
		return
	}
	r.mu.Lock()
	ch := r.pending[reply.ID]
	r.mu.Unlock()
	if ch != nil {
		select {
		case ch <- reply:
		default:
		}
	}
}

func (m *Manager) handleSettingsMessage(ctx context.Context, msg *Message) bool {
	if msg.Method == "engine:settings-reply" && msg.IsNotification() {
		m.settingsRelay.reply(msg.Params)
		return true
	}
	if msg.Method == "engine:settings-projection" && msg.IsNotification() {
		var snapshots []settings.Snapshot
		if json.Unmarshal(msg.Params, &snapshots) == nil {
			m.exec.settingsHub.Publish(snapshots)
		}
		return true
	}
	if !msg.IsRequest() {
		return false
	}
	switch msg.Method {
	case "engine:get-load-profile", "engine:preview-load-profile", "engine:apply-load-profile":
		go func() {
			var p settings.Request
			if !m.parse(msg, &p) {
				return
			}
			result, err := m.exec.loadProfileOperation(ctx, strings.TrimPrefix(msg.Method, "engine:"), p)
			m.respondOrErr(msg, result, err)
		}()
		return true
	case "engine:configured-ports":
		go func() {
			type port struct {
				Engine string `json:"engine"`
				Port   int    `json:"port"`
			}
			ports := []port{}
			for _, name := range m.exec.reg.Names() {
				if launch, err := m.exec.LaunchSettings(name); err == nil {
					ports = append(ports, port{name, launch.ServerPort})
				}
			}
			m.respondOrErr(msg, map[string]any{"engines": ports}, nil)
		}()
		return true
	case "engine:saved-port":
		go func() {
			var p settings.Request
			if !m.parse(msg, &p) {
				return
			}
			port, err := m.exec.savedOverridePort(p.Engine)
			m.respondOrErr(msg, map[string]int{"port": port}, err)
		}()
		return true
	case "engine:get-launch", "engine:preview-launch", "engine:configure-launch":
		go func() {
			var p settings.Request
			if !m.parse(msg, &p) {
				return
			}
			switch msg.Method {
			case "engine:get-launch":
				m.refreshAdoptedLaunch(ctx, p.Engine)
				result, err := m.exec.LaunchSettings(p.Engine)
				m.respondOrErr(msg, result, err)
			case "engine:preview-launch":
				result, err := m.exec.PreviewLaunch(p)
				m.respondOrErr(msg, result, err)
			case "engine:configure-launch":
				configureCtx, cancel := context.WithTimeout(ctx, settings.ConfigureBudget)
				defer cancel()
				var configure settings.Configure
				if !m.parse(msg, &configure) {
					return
				}
				result, err := m.configureLaunchSettings(configureCtx, configure)
				m.respondOrErr(msg, result, err)
			}
		}()
		return true
	case "engine:remote-get-settings", "engine:remote-preview-settings", "engine:remote-apply-settings":
		go m.remoteSettings(ctx, msg)
		return true
	case "engine:remote-get-load-profile", "engine:remote-preview-load-profile", "engine:remote-apply-load-profile":
		go m.remoteSettings(ctx, msg)
		return true
	}
	return false
}

func (m *Manager) refreshAdoptedLaunch(ctx context.Context, engine string) {
	st, err := m.exec.state(engine)
	if err != nil {
		return
	}
	st.mu.Lock()
	refresh := st.running && st.adopted
	st.mu.Unlock()
	if !refresh {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, launchPresenceBudget)
	defer cancel()
	_, _ = m.exec.statusWithContext(probeCtx, engine, 0, false)
}

func (m *Manager) rebindCallback(configure settings.Configure) func(context.Context, bool) error {
	return func(ctx context.Context, rollback bool) error {
		method := "rebind"
		if rollback {
			method = "rollback"
		}
		_, err := m.settingsRelay.call(ctx, method, settings.Request{Engine: configure.Engine, RequestID: configure.OperationID, Settings: configure.Settings}, "")
		return err
	}
}

// settingsCallback asks the broker to admit or record a change. A timeout, a
// lost broker and an error reply all count as refused.
func (m *Manager) settingsCallback(ctx context.Context, message settings.Relay) error {
	limit := m.callbackLimit
	if limit == 0 {
		limit = settingsCallbackLimit
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	_, err := m.settingsRelay.roundTrip(ctx, message)
	return err
}

func (m *Manager) managedPortCallback(ctx context.Context, method string, request settings.Request) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return m.settingsCallback(ctx, settings.Relay{Method: method, Request: request})
}

// configureLaunchSettings is ConfigureLaunch with the broker answering.
func (m *Manager) configureLaunchSettings(ctx context.Context, p settings.Configure) (settings.LaunchState, error) {
	request := settings.Request{Engine: p.Engine, RequestID: p.OperationID}
	return m.exec.ConfigureLaunch(ctx, p, m.rebindCallback(p),
		func(ctx context.Context) error {
			return m.settingsCallback(ctx, settings.Relay{Method: "admit-attempt", Request: request})
		},
		func(ctx context.Context, failure string) error {
			return m.settingsCallback(ctx, settings.Relay{Method: "settle-attempt", Request: request, Failure: failure})
		})
}
