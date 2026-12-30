// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"sync"
	"time"

	settings "nvpair-shared/enginesettings"
	"nvpair-shared/noderec"
)

// appUpdateMemory is how many decided requests a repeat can still be answered from.
const appUpdateMemory = 8

// appUpdates holds the app update requests this node was asked to accept.
type appUpdates struct {
	mu        sync.Mutex
	replyWait time.Duration // zero means settings.AppUpdateReplyBudget
	open      *appUpdateQuestion
	recent    []*appUpdateQuestion // decided, oldest first
	accepted  *appUpdateQuestion   // the only request that passes the gate
}

// appUpdateQuestion is one request put to the desktop app.
type appUpdateQuestion struct {
	requestID, version, caller string
	reply                      chan noderec.AppUpdateAnswer
	done                       chan struct{}
	answer                     noderec.AppUpdateAnswer // set before done closes
}

// appUpdateRequested is the app:update-requested payload.
type appUpdateRequested struct {
	RequestID   string `json:"requestId"`
	Version     string `json:"version"`
	RequestedBy string `json:"requestedBy"`
	Local       bool   `json:"local"`
}

// find returns the question with requestID. The caller holds u.mu.
func (u *appUpdates) find(requestID string) *appUpdateQuestion {
	for _, q := range append([]*appUpdateQuestion{u.open, u.accepted}, u.recent...) {
		if q != nil && q.requestID == requestID {
			return q
		}
	}
	return nil
}

// requestAppUpdate asks this node's desktop app to update to version. caller is
// the paired node asking, from its certificate; empty means this Mac, which
// needs no permission.
func (b *Broker) requestAppUpdate(ctx context.Context, requestID, version, caller string) (accepted bool, reason string) {
	answer := b.decideAppUpdate(ctx, requestID, version, caller)
	slog.Info("app update request", "requestId", requestID, "accepted", answer.Accepted, "reason", answer.Reason)
	return answer.Accepted, answer.Reason
}

func (b *Broker) decideAppUpdate(ctx context.Context, requestID, version, caller string) noderec.AppUpdateAnswer {
	refuse := func(reason string) noderec.AppUpdateAnswer { return noderec.NewAppUpdateAnswer(false, reason) }
	if !noderec.ValidRequestID(requestID) || !noderec.ValidAppVersion(version) {
		return refuse(noderec.AppUpdateUnavailable)
	}
	if caller != "" && !b.mayUpdateApp(ctx, caller) {
		return refuse(noderec.AppUpdateDisabled)
	}
	b.appInfoMu.Lock()
	supported := b.appInfo != nil
	b.appInfoMu.Unlock()
	if !supported {
		return refuse(noderec.AppUpdateUnsupported)
	}

	u := &b.appUpdates
	u.mu.Lock()
	q := u.find(requestID)
	switch {
	case q != nil && (q.version != version || q.caller != caller):
		u.mu.Unlock()
		return refuse(noderec.AppUpdateUnavailable)
	case q == nil && u.open != nil:
		u.mu.Unlock()
		return refuse(noderec.AppUpdateUpdating)
	case q == nil:
		q = &appUpdateQuestion{requestID: requestID, version: version, caller: caller,
			reply: make(chan noderec.AppUpdateAnswer, 1), done: make(chan struct{})}
		u.open = q
		wait := u.replyWait
		if wait <= 0 {
			wait = settings.AppUpdateReplyBudget
		}
		// The decision outlives ctx: the desktop may act on it after the asking
		// connection has gone.
		go b.askDesktopToUpdate(q, wait)
	}
	u.mu.Unlock()

	select {
	case <-q.done:
		return q.answer
	case <-ctx.Done():
		return refuse(noderec.AppUpdateUnavailable)
	}
}

func (b *Broker) askDesktopToUpdate(q *appUpdateQuestion, wait time.Duration) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	answer := noderec.NewAppUpdateAnswer(false, noderec.AppUpdateUnavailable)
	err := b.codec.Notify("app:update-requested", appUpdateRequested{
		RequestID: q.requestID, Version: q.version, RequestedBy: b.peerName(q.caller), Local: q.caller == "",
	})
	if err == nil {
		select {
		case answer = <-q.reply:
		case <-timer.C:
		}
	}
	if answer.Accepted && q.caller != "" && !b.stillPaired(q.caller) {
		answer = noderec.NewAppUpdateAnswer(false, noderec.AppUpdateDisabled)
	}

	u := &b.appUpdates
	u.mu.Lock()
	defer u.mu.Unlock()
	q.answer = answer
	u.open = nil
	if answer.Accepted {
		u.accepted = q
	}
	u.recent = append(u.recent, q)
	if len(u.recent) > appUpdateMemory {
		u.recent = slices.Delete(u.recent, 0, 1)
	}
	close(q.done)
}

func (b *Broker) stillPaired(caller string) bool {
	if b.mesh == nil {
		return false
	}
	b.mesh.Refresh()
	return b.mesh.HasPin(caller) && b.mesh.PeerRecordID(caller) != ""
}

// mayUpdateApp reports whether caller is paired and the permission is on. A
// setting that can't be read counts as off.
func (b *Broker) mayUpdateApp(ctx context.Context, caller string) bool {
	nodeSettings := b.getSettings()
	if !b.stillPaired(caller) || nodeSettings == nil {
		return false
	}
	raw, rpcErr, err := nodeSettings.Call(ctx, "settings/get-remote-app-updates", nil)
	var result struct {
		Value bool `json:"value"`
	}
	return err == nil && rpcErr == nil && json.Unmarshal(raw, &result) == nil && result.Value
}

// peerName is the name this node's own discovery gives caller, or "".
func (b *Broker) peerName(caller string) string {
	if caller == "" {
		return ""
	}
	for _, node := range b.store.Snapshot() {
		if node.HostUUID == caller {
			return node.Name
		}
	}
	return ""
}

func (b *Broker) handleAppUpdateReply(msg *Message) {
	var p struct {
		RequestID string `json:"requestId"`
		noderec.AppUpdateAnswer
	}
	if json.Unmarshal(msg.Params, &p) != nil || !noderec.ValidRequestID(p.RequestID) {
		_ = b.codec.RespondError(msg.ID, -32602, "invalid app update reply")
		return
	}
	u := &b.appUpdates
	u.mu.Lock()
	if u.open != nil && u.open.requestID == p.RequestID {
		select {
		case u.open.reply <- noderec.NewAppUpdateAnswer(p.Accepted, p.Reason):
		default:
		}
	}
	u.mu.Unlock()
	_ = b.codec.Respond(msg.ID, map[string]bool{"ok": true})
}

// handleGetUpdateGate tells the desktop app whether an accepted update may still
// go ahead, and whether a restart now would interrupt anything.
func (b *Broker) handleGetUpdateGate(msg *Message) {
	var p struct {
		RequestID string `json:"requestId"`
	}
	if json.Unmarshal(msg.Params, &p) != nil || !noderec.ValidRequestID(p.RequestID) {
		_ = b.codec.RespondError(msg.ID, -32602, "invalid app update gate request")
		return
	}
	b.appUpdates.mu.Lock()
	accepted := b.appUpdates.accepted
	b.appUpdates.mu.Unlock()
	allowed := accepted != nil && accepted.requestID == p.RequestID &&
		(accepted.caller == "" || b.mayUpdateApp(context.Background(), accepted.caller))
	_ = b.codec.Respond(msg.ID, map[string]bool{"allowed": allowed, "busy": b.busyForUpdate(context.Background())})
}

// busyForUpdate reports work a restart would interrupt: jobs this node runs or
// sent elsewhere, setting changes, and engine installs or model downloads.
func (b *Broker) busyForUpdate(ctx context.Context) bool {
	if b.workloads != nil && len(b.workloads.ActiveForNode(b.nodeID)) > 0 {
		return true
	}
	b.settingsRelayMu.Lock()
	changing := len(b.activeSettings) > 0
	b.settingsRelayMu.Unlock()
	if changing {
		return true
	}
	engines := b.getEngineMgr()
	if engines == nil {
		return true
	}
	raw, rpcErr, err := engines.Call(ctx, "engine:get-activity", nil)
	var result struct {
		Busy *bool `json:"busy"`
	}
	return err != nil || rpcErr != nil || json.Unmarshal(raw, &result) != nil || result.Busy == nil || *result.Busy
}
