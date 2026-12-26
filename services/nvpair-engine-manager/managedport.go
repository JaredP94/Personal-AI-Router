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
	ctx, cancel := context.WithCancel(context.WithValue(ctx, managedPortOperationKey{}, p.OperationID))
	move := &managedPortMove{cancel: cancel, done: make(chan struct{})}
	m.managedPortsMu.Lock()
	if m.managedPorts == nil {
		m.managedPorts = make(map[string]*managedPortMove)
	}
	if m.managedPorts[p.OperationID] != nil || len(m.managedPorts) >= 64 {
		m.managedPortsMu.Unlock()
		cancel()
		_ = m.codec.RespondError(msg.ID, -32000, "managed port operation unavailable")
		return
	}
	// Register synchronously on the reader, before a following cancel frame.
	m.managedPorts[p.OperationID] = move
	m.managedPortsMu.Unlock()
	go func() {
		st, err := m.exec.setPort(ctx, p.Engine, p.Port, p.ExpectedSourcePort)
		cancel()
		m.managedPortsMu.Lock()
		delete(m.managedPorts, p.OperationID)
		close(move.done)
		m.managedPortsMu.Unlock()
		m.respondOrErr(msg, st, err)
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
