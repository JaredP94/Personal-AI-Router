// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// A canceled call is not a canceled write. Join the operation-ID fence on the
// captured worker before releasing port-op; if it cannot acknowledge, retire
// that worker rather than accepting more writes or late ready notifications.
func writeProxyPort(ctx context.Context, p *proxyProcess, params json.RawMessage) (json.RawMessage, *RPCError, error) {
	return writeProxyPortWithFence(ctx, p, params, portFenceTimeout)
}

func writeProxyPortWithFence(ctx context.Context, p *proxyProcess, params json.RawMessage, fenceBudget time.Duration) (json.RawMessage, *RPCError, error) {
	if p == nil || p.peer == nil {
		return nil, nil, fmt.Errorf("proxy unavailable")
	}
	p.readyMu.Lock()
	retired := p.portWritesRetired
	p.readyMu.Unlock()
	if retired {
		return nil, nil, fmt.Errorf("proxy port writes unavailable")
	}
	var request map[string]json.RawMessage
	if json.Unmarshal(params, &request) != nil || request == nil {
		return nil, nil, fmt.Errorf("invalid proxy port request")
	}
	id := settingsID()
	request["operationId"] = settingsJSON(id)
	callCtx, cancel := context.WithTimeout(ctx, proxyCallTimeout)
	defer cancel()
	result, rpcErr, err := p.peer.Call(callCtx, "set-port", settingsJSON(request))
	if err == nil {
		err = callCtx.Err()
	}
	if err != nil {
		fenceCtx, fenceCancel := context.WithTimeout(context.Background(), fenceBudget)
		defer fenceCancel()
		_, fenceErr, fenceCallErr := p.peer.Call(fenceCtx, "internal:cancel-set-port", settingsJSON(map[string]string{"operationId": id}))
		if fenceErr != nil || fenceCallErr != nil {
			p.retirePortWrites()
		}
		return nil, rpcErr, err
	}
	if rpcErr == nil {
		var ready proxyReadyParams
		if json.Unmarshal(result, &ready) == nil && ready.Port > 0 {
			p.readyMu.Lock()
			if p.portWritesRetired {
				p.readyMu.Unlock()
				return nil, nil, fmt.Errorf("proxy port writes unavailable")
			}
			p.port = ready.Port
			p.readyMu.Unlock()
		}
	}
	return result, rpcErr, err
}

// Cancellation has its own short budget: the caller may already be canceled.
// Use the normal control-plane deadline, not an engine restart budget.
const portFenceTimeout = proxyCallTimeout

// ollamaExitWait bounds the wait for a manager whose move could not be canceled.
var ollamaExitWait = 5 * time.Second

func (p *proxyProcess) retirePortWrites() {
	p.readyMu.Lock()
	p.portWritesRetired = true
	p.ready = false
	p.readyMu.Unlock()
	p.peer.Close()
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
}

// proxyGenerationIsCurrent reports whether an engine's proxy was not replaced
// since the given generation started.
func (b *Broker) proxyGenerationIsCurrent(engine string, generation uint64) bool {
	switch engine {
	case "ollama":
		return generation == b.currentOllamaProxyGeneration()
	case "lmstudio":
		return generation == b.lmstudioProxyGeneration.Load()
	case "omlx":
		return generation == b.omlxProxyGeneration.Load()
	case "llamacpp":
		return generation == b.llamacppProxyGeneration.Load()
	}
	return false
}

// Error readers only enqueue this operation; they never acquire port-op.
func (b *Broker) recoverProxyBindFailure(engine string, generation uint64, port int) {
	ended := func() bool {
		return b.isStopping() || !b.proxyGenerationIsCurrent(engine, generation)
	}
	if ended() {
		return
	}
	op := b.portOperation(engine)
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	limit := time.NewTimer(proxyCallTimeout)
	defer limit.Stop()
	for !op.mu.TryLock() {
		select {
		case <-b.stopping:
			return
		case <-limit.C:
			go b.retryProxyBindFailure(engine, generation, port)
			return
		case <-poll.C:
			if ended() {
				return
			}
		}
	}
	if ended() {
		op.mu.Unlock()
		return
	}
	finish := b.ownPortOperation(engine, op)
	defer func() {
		if ended() {
			// An obsolete handler must not block the replacement engine or
			// converge a port on its behalf.
			op.active.Store(false)
			op.mu.Unlock()
			return
		}
		finish()
	}()
	// Without the saved choice no fallback port may be picked. A replaced proxy
	// ends its own chain, also between two reads.
	var explicit bool
	err := b.retryJournalRead(func() (err error) {
		if ended() {
			return nil
		}
		_, explicit, err = b.explicitEngineSettings(engine)
		return err
	})
	if ended() {
		return
	}
	if err != nil {
		b.engineConfigMu.Lock()
		b.blockUnreadableSettingsLocked(engine)
		b.engineConfigMu.Unlock()
		go b.retryProxyBindFailure(engine, generation, port)
		return
	}
	if explicit {
		return
	}
	switch engine {
	case "ollama":
		if generation == b.currentOllamaProxyGeneration() && b.managedOllamaFacade.Load() {
			b.blockManagedOllamaFacade("another process acquired the compatibility port during startup")
		}
	case "lmstudio":
		if generation != b.lmstudioProxyGeneration.Load() {
			return
		}
		if b.managedLMStudioFacade.Load() && port == managedLMStudioFacadePort {
			_, _ = b.blockManagedLMStudioFacade("another process acquired the compatibility port during startup", nil)
		} else {
			b.setLMStudioProxyFallback(port)
		}
	case "omlx":
		if generation == b.omlxProxyGeneration.Load() {
			b.setOMLXProxyFallback(port)
		}
	case "llamacpp":
		if generation == b.llamacppProxyGeneration.Load() {
			b.setLlamaCPPProxyFallback(port)
		}
	}
}
