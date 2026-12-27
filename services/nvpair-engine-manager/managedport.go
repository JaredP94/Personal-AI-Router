// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"

	settings "nvpair-shared/enginesettings"
)

type managedPortOperationKey struct{}

type managedPortMove struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Managed moves use a broker correlation ID. Cancellation joins the move,
// including one queued on opMu or waiting for the prepare-start relay.
func (m *Manager) startManagedPort(ctx context.Context, msg *Message) {
	var p settings.ManagedPortMove
	if !m.parse(msg, &p) {
		return
	}
	if p.Engine == "" || p.Port < 1 || p.Port > 65535 || p.ExpectedSourcePort < 1 || p.ExpectedSourcePort > 65535 || p.OperationID == "" {
		_ = m.codec.RespondError(msg.ID, -32602, "engine, destination port, source port and operationId are required")
		return
	}
	if p.Journaled && (p.ExpectedListenerPort < 0 || p.ExpectedListenerPort > 65535) {
		_ = m.codec.RespondError(msg.ID, -32602, "expected listener port must be zero or a valid port")
		return
	}
	m.startManagedPortOperation(ctx, msg, p.OperationID, func(ctx context.Context) (any, error) {
		if p.Journaled {
			return m.exec.moveManagedPort(ctx, p, m.managedPortCallback), nil
		}
		return m.exec.setPort(ctx, p.Engine, p.Port, p.ExpectedSourcePort)
	})
}

func (m *Manager) startManagedPortResolution(ctx context.Context, msg *Message) {
	var p settings.ManagedPortResolution
	if !m.parse(msg, &p) {
		return
	}
	if p.Engine == "" || p.OperationID == "" {
		_ = m.codec.RespondError(msg.ID, -32602, "engine and operationId are required")
		return
	}
	m.startManagedPortOperation(ctx, msg, p.OperationID, func(ctx context.Context) (any, error) {
		return m.exec.resolveManagedPort(ctx, p, m.managedPortCallback), nil
	})
}

func (m *Manager) startManagedPortOperation(ctx context.Context, msg *Message, id string, run func(context.Context) (any, error)) {
	ctx, cancel := context.WithCancel(context.WithValue(ctx, managedPortOperationKey{}, id))
	move := &managedPortMove{cancel: cancel, done: make(chan struct{})}
	m.managedPortsMu.Lock()
	if m.managedPorts == nil {
		m.managedPorts = make(map[string]*managedPortMove)
	}
	if m.managedPorts[id] != nil || len(m.managedPorts) >= 64 {
		m.managedPortsMu.Unlock()
		cancel()
		_ = m.codec.RespondError(msg.ID, -32000, "managed port operation unavailable")
		return
	}
	// Register synchronously on the reader, before a following cancel frame.
	m.managedPorts[id] = move
	m.managedPortsMu.Unlock()
	go func() {
		result, err := run(ctx)
		cancel()
		m.managedPortsMu.Lock()
		delete(m.managedPorts, id)
		close(move.done)
		m.managedPortsMu.Unlock()
		m.respondOrErr(msg, result, err)
	}()
}

func (m *Manager) cancelManagedPort(msg *Message) {
	var p struct {
		OperationID string `json:"operationId"`
	}
	if !m.parse(msg, &p) {
		return
	}
	if p.OperationID == "" {
		_ = m.codec.RespondError(msg.ID, -32602, "operationId is required")
		return
	}
	m.managedPortsMu.Lock()
	move := m.managedPorts[p.OperationID]
	if move != nil {
		move.cancel()
	}
	m.managedPortsMu.Unlock()
	go func() {
		if move != nil {
			<-move.done
		}
		_ = m.codec.Respond(msg.ID, nil)
	}()
}
