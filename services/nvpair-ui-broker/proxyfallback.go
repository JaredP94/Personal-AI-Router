// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"
)

// Called under the target engine's port-operation serialiser. Snapshot local
// settings under their short lock, then release it BEFORE any worker call.
// Stopped engines reserve their configured ports just as running ones do.
func (b *Broker) proxyFallbackExclusions(engine string, excluded []int) []int {
	// Engine-server defaults are never proxy candidates, even for their owner.
	excluded = append(excluded, 11435, 1235, 8082,
		engineManagerHTTPPort, engineControlPort, nodeInfoHTTPPort, errorsHTTPPort, workloadHTTPPort, clusterManagerHTTPPort)
	if port := b.currentOllamaHostAlias().Port; port > 0 {
		excluded = append(excluded, port)
	}
	b.engineConfigMu.Lock()
	for other, record := range b.engineSettings {
		if record != nil {
			excluded = append(excluded, record.Snapshot.Settings.ServerPort, record.Previous.ServerPort)
			if other != engine {
				excluded = append(excluded, record.Snapshot.Settings.ProxyPort, record.Previous.ProxyPort)
			}
		}
	}
	b.engineConfigMu.Unlock()
	for other, defaultPort := range map[string]int{"ollama": 11434, "lmstudio": 1234, "omlx": 1236, "llamacpp": 1237} {
		if other == engine {
			continue
		}
		excluded = append(excluded, defaultPort, b.proxyStartupPort(other), configuredProxyPort(other))
		if proxy := b.settingsProxy(other); proxy != nil {
			_, port := proxy.Status()
			excluded = append(excluded, port)
		}
	}
	if b.regCache != nil {
		for _, service := range b.regCache.Snapshot() {
			if service.Service != engineSettingsService(engine) {
				excluded = append(excluded, service.Port)
			}
		}
	}
	// The control peer can disconnect before the process is reaped.
	if em := b.getEngineMgr(); em != nil && !em.disconnected() {
		var configured struct {
			Engines []struct {
				Port int `json:"port"`
			} `json:"engines"`
		}
		ctx := context.Background()
		if deadline := b.settingsApplyWorkDeadline.Load(); deadline != 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, time.Unix(0, deadline))
			defer cancel()
		}
		// Call imposes rpcWorkerCallTimeout. Use the same peer throughout so
		// a replacement manager cannot change how this call's error is handled.
		result, rpcErr, err := em.Call(ctx, "engine:configured-ports", settingsJSON(nil))
		if err == nil {
			if rpcErr != nil {
				err = errors.New(rpcErr.Message)
			} else {
				err = json.Unmarshal(result, &configured)
			}
		}
		if err == nil {
			for _, configuredEngine := range configured.Engines {
				excluded = append(excluded, configuredEngine.Port)
			}
		} else if !errors.Is(err, errPeerClosed) || !em.disconnected() {
			slog.Warn("cannot verify configured engine ports for proxy fallback", "engine", engine, "err", err)
			// A live manager with an unsuccessful inventory read supplies no
			// safe candidate. The next supervised attempt can retry.
			return nil
		}
	}
	return excluded
}

func (b *Broker) nextProxyFallbackPort(engine string, start int, excluded []int, available func(int) bool) int {
	ports := b.proxyFallbackExclusions(engine, excluded)
	if ports == nil {
		return 0
	}
	// Startup overrides must not discard a usable saved choice. A bind-failure
	// caller explicitly excludes the failed port, so recovery still moves on.
	if saved := persistedProxyPort(engine); saved > 0 && !slices.Contains(ports, saved) && available(saved) {
		return saved
	}
	port := nextAvailablePortExcluding(start, ports, available)
	if port > 0 {
		slog.Info("selected proxy fallback port", "engine", engine, "port", port)
	}
	return port
}
