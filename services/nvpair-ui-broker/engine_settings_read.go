// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	settings "nvpair-shared/enginesettings"
	"nvpair-shared/noderec"
)

func settingsRelayBudget(method string) time.Duration {
	if method == "settings/get-engine-allow-lan-bind" {
		return 2 * time.Second
	} else if method == settings.UpdateAppMethod {
		return settings.AppUpdateRelayBudget
	}
	return settings.RelayBudget
}

// handleEngineSettingsRead demultiplexes the live bind-permission read and
// engine settings operations through one captured worker and reply path.
func (b *Broker) handleEngineSettingsRead(raw json.RawMessage) {
	b.handleEngineSettingsReadFrom(b.getEngineMgr(), raw)
}

func (b *Broker) handleEngineSettingsReadFrom(worker *rpcWorker, raw json.RawMessage) {
	var relay settings.Relay
	if json.Unmarshal(raw, &relay) != nil || relay.ID == "" {
		return
	}
	managed := relay.Method == settings.BeginManagedMove || relay.Method == settings.ReclaimManagedMove || relay.Method == settings.SettleManagedMove
	if !managed && !((relay.Method == "authorize-start" || relay.Method == "prepare-start") && b.hasManagedJournalOperation(relay.Request.RequestID)) {
		// Leave legacy callbacks (including bind permission) on the existing
		// worker selection path. Journaled callbacks use the actual sender.
		worker = b.getEngineMgr()
	}
	if worker == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), settingsRelayBudget(relay.Method))
	b.settingsRelayMu.Lock()
	if b.settingsCancels == nil {
		b.settingsCancels = make(map[string]context.CancelFunc)
	}
	// Update waits are bounded apart, so they never use up ordinary requests.
	update := relay.Method == settings.UpdateAppMethod
	waiting, limit := len(b.settingsCancels)-b.settingsUpdates, 128
	if update {
		waiting, limit = b.settingsUpdates, maxPeerUpdateRequests
	}
	if waiting >= limit {
		b.settingsRelayMu.Unlock()
		cancel()
		_ = worker.Notify("engine:settings-reply", map[string]string{"id": relay.ID, "error": "too many settings requests"})
		return
	}
	b.settingsCancels[relay.ID] = cancel
	if update {
		b.settingsUpdates++
	}
	b.settingsRelayMu.Unlock()
	go func() {
		defer cancel()
		defer func() {
			b.settingsRelayMu.Lock()
			defer b.settingsRelayMu.Unlock()
			delete(b.settingsCancels, relay.ID)
			if update {
				b.settingsUpdates--
			}
		}()
		var result any
		var err error
		if relay.Method == "settings/get-engine-allow-lan-bind" {
			nodeSettings := b.getSettings()
			if nodeSettings == nil {
				err = fmt.Errorf("node-settings unavailable")
			} else {
				var rpcErr *RPCError
				result, rpcErr, err = nodeSettings.Call(ctx, relay.Method, nil)
				if rpcErr != nil {
					err = fmt.Errorf("node-settings read rejected")
				}
			}
		} else if relay.Method == settings.UpdateAppMethod {
			// Only a peer asks this way; an empty caller would mean this Mac.
			answer := noderec.NewAppUpdateAnswer(false, noderec.AppUpdateDisabled)
			if relay.Caller != "" {
				var accepted bool
				var reason string
				accepted, reason, err = b.requestAppUpdate(ctx, relay.Request.RequestID, relay.Version, relay.Caller)
				answer = noderec.NewAppUpdateAnswer(accepted, reason)
			}
			if err == nil {
				result = answer
			}
		} else if relay.Method == "prepare-start" {
			result, err = b.prepareEngineStart(ctx, relay.Request.Engine, relay.Request.RequestID)
		} else if relay.Method == "authorize-start" {
			err = b.authorizeEngineStartFrom(worker, relay.Request)
		} else if managed {
			err = b.handleManagedJournalRelay(ctx, worker, relay)
		} else if relay.Method == "admit-attempt" || relay.Method == "settle-attempt" {
			err = b.handleSettingsRelayOp(ctx, cancel, relay)
		} else if relay.Method == "rebind" || relay.Method == "rollback" {
			b.settingsRelayMu.Lock()
			operation, ok := b.activeSettings[relay.Request.RequestID]
			if ok && !operation.Sealed && operation.Callbacks != nil {
				operation.Callbacks.Add(1)
			}
			b.settingsRelayMu.Unlock()
			stopCancel := func() bool { return false }
			if ok && !operation.Sealed && operation.Context != nil {
				stopCancel = context.AfterFunc(operation.Context, cancel)
				if operation.Context.Err() != nil {
					cancel()
				}
			}
			defer stopCancel()
			if !ok || operation.Sealed || operation.Engine != relay.Request.Engine || operation.Port != relay.Request.Settings.ProxyPort {
				err = fmt.Errorf("unknown settings operation")
			} else {
				port := operation.Port
				if relay.Method == "rollback" {
					// Only the broker's captured previous port is authorized;
					// the worker cannot nominate an arbitrary recovery binding.
					port = operation.PreviousPort
				}
				err = b.rebindSettingsProxyOn(ctx, operation.Proxy, operation.Engine, port)
				if err == nil {
					// A bounded parent join may have sealed this callback while
					// it was descheduled. Never publish intent after that fence.
					b.settingsRelayMu.Lock()
					if cur, active := b.activeSettings[relay.Request.RequestID]; active && !cur.Sealed && ctx.Err() == nil {
						b.settingsStartupPort(operation.Engine, port)
					} else {
						err = fmt.Errorf("settings operation is no longer active")
					}
					b.settingsRelayMu.Unlock()
				}
			}
			if ok && !operation.Sealed && operation.Callbacks != nil {
				operation.Callbacks.Done()
			}
		} else {
			result, err = b.dispatchEngineSettings(ctx, relay.Method, relay.Request, relay.Caller)
		}
		reply := struct {
			ID     string `json:"id"`
			Result any    `json:"result"`
			Error  string `json:"error,omitempty"`
		}{ID: relay.ID, Result: result}
		if err != nil {
			reply.Error = err.Error()
		}
		_ = worker.Notify("engine:settings-reply", reply)
	}()
}
