// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	settings "nvpair-shared/enginesettings"
	"nvpair-shared/noderec"
)

// appUpdateMemory is how many decided requests a repeat can still be answered from.
const appUpdateMemory = 8

// maxPeerUpdateRequests bounds the update requests from peers that wait at once.
const maxPeerUpdateRequests = 4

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
	err                        error                   // the desktop was never asked; set before done closes
	deadline                   time.Time               // desktop replies after this are ignored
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
// needs no permission. An error means there is no answer yet, not a refusal.
func (b *Broker) requestAppUpdate(ctx context.Context, requestID, version, caller string) (accepted bool, reason string, err error) {
	answer, err := b.decideAppUpdate(ctx, requestID, version, caller)
	// A peer learns a decision only while paired, and an acceptance only while permitted.
	if err == nil && caller != "" {
		var current bool
		if answer.Accepted {
			current = b.mayUpdateApp(ctx, caller)
		} else {
			current = b.stillPaired(caller)
		}
		if err = ctx.Err(); err == nil && !current {
			answer = noderec.NewAppUpdateAnswer(false, noderec.AppUpdateDisabled)
		}
	}
	logID := requestID
	if !noderec.ValidRequestID(logID) {
		logID = "invalid"
	}
	if err != nil {
		slog.Info("app update request unanswered", "requestId", logID, "err", err)
		return false, "", err
	}
	slog.Info("app update request", "requestId", logID, "outcome", cmp.Or(answer.Reason, "accepted"))
	return answer.Accepted, answer.Reason, nil
}

func (b *Broker) decideAppUpdate(ctx context.Context, requestID, version, caller string) (noderec.AppUpdateAnswer, error) {
	refuse := func(reason string) (noderec.AppUpdateAnswer, error) {
		return noderec.NewAppUpdateAnswer(false, reason), nil
	}
	if !noderec.ValidRequestID(requestID) || !noderec.ValidAppVersion(version) {
		return refuse(noderec.AppUpdateUnavailable)
	}
	if caller != "" {
		allowed := b.mayUpdateApp(ctx, caller)
		if err := ctx.Err(); err != nil {
			return noderec.AppUpdateAnswer{}, err
		}
		if !allowed {
			return refuse(noderec.AppUpdateDisabled)
		}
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
	name := ""
	if q == nil && u.open == nil {
		// The name lookup can block, so it comes before the question is opened.
		u.mu.Unlock()
		name = b.peerName(caller)
		u.mu.Lock()
		q = u.find(requestID)
	}
	switch {
	case q != nil && (q.version != version || q.caller != caller):
		u.mu.Unlock()
		return refuse(noderec.AppUpdateUnavailable)
	case q == nil && u.open != nil:
		u.mu.Unlock()
		return refuse(noderec.AppUpdateUpdating)
	case q == nil:
		wait := u.replyWait
		if wait <= 0 {
			wait = settings.AppUpdateReplyBudget
		}
		q = &appUpdateQuestion{requestID: requestID, version: version, caller: caller,
			reply: make(chan noderec.AppUpdateAnswer, 1), done: make(chan struct{}), deadline: time.Now().Add(wait)}
		u.open = q
		go b.askDesktopToUpdate(ctx, q, name, wait)
	}
	u.mu.Unlock()

	select {
	case <-q.done:
		return q.answer, q.err
	case <-ctx.Done():
		return noderec.AppUpdateAnswer{}, ctx.Err()
	}
}

// errDesktopNotification stands in for the writer's error, whose text may hold
// message contents.
var errDesktopNotification = errors.New("desktop notification failed")

// askDesktopToUpdate sends q to the desktop app unless the caller or ctx has
// gone. After that the decision outlives ctx: the desktop may act on it once
// the asking connection has closed.
func (b *Broker) askDesktopToUpdate(ctx context.Context, q *appUpdateQuestion, name string, wait time.Duration) {
	paired := q.caller == "" || b.stillPaired(q.caller)
	if err := ctx.Err(); err != nil {
		b.dropQuestion(q, noderec.AppUpdateAnswer{}, err)
		return
	}
	if !paired {
		b.dropQuestion(q, noderec.NewAppUpdateAnswer(false, noderec.AppUpdateDisabled), nil)
		return
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	u := &b.appUpdates
	if err := b.codec.Notify("app:update-requested", appUpdateRequested{
		RequestID: q.requestID, Version: q.version, RequestedBy: name, Local: q.caller == "",
	}); err != nil {
		b.dropQuestion(q, noderec.AppUpdateAnswer{}, errDesktopNotification)
		return
	}
	answer := noderec.NewAppUpdateAnswer(false, noderec.AppUpdateUnavailable)
	select {
	case answer = <-q.reply:
	case <-b.codec.Done():
		// The queued notification was never written, unless a reply proves it was.
		select {
		case answer = <-q.reply:
		default:
			b.dropQuestion(q, noderec.AppUpdateAnswer{}, errDesktopNotification)
			return
		}
	case <-timer.C:
		// A reply that beat the deadline may still be queued.
		u.mu.Lock()
		select {
		case answer = <-q.reply:
		default:
			q.deadline = time.Time{}
		}
		u.mu.Unlock()
	}
	if answer.Accepted && q.caller != "" && !b.mayUpdateApp(context.Background(), q.caller) {
		answer = noderec.NewAppUpdateAnswer(false, noderec.AppUpdateDisabled)
	}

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

// dropQuestion closes a question the desktop never received, without
// remembering it, so the same ID can be asked again.
func (b *Broker) dropQuestion(q *appUpdateQuestion, answer noderec.AppUpdateAnswer, err error) {
	b.appUpdates.mu.Lock()
	defer b.appUpdates.mu.Unlock()
	q.answer, q.err = answer, err
	b.appUpdates.open = nil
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
	allowed := err == nil && rpcErr == nil && json.Unmarshal(raw, &result) == nil && result.Value
	// The caller may have been removed while the setting was read.
	return allowed && b.stillPaired(caller)
}

// peerName is the name this node's own discovery gives caller, or "".
func (b *Broker) peerName(caller string) string {
	if caller == "" {
		return ""
	}
	for _, node := range b.store.Snapshot() {
		if node.HostUUID == caller && node.IdentityVerification == "verified" && b.currentPeerProof(caller, node.PeerRecordID) {
			return node.Name
		}
	}
	return ""
}

// handleAppUpdateReply answers only once the decision is recorded, so the
// desktop may ask for the gate as soon as it hears back.
func (b *Broker) handleAppUpdateReply(msg *Message) {
	fields, ok := noderec.ExactFields(msg.Params, "requestId", "accepted", "reason")
	var requestID string
	var answer noderec.AppUpdateAnswer
	if ok {
		answer, ok = noderec.AnswerFromFields(fields)
	}
	if !ok || json.Unmarshal(fields["requestId"], &requestID) != nil || !noderec.ValidRequestID(requestID) {
		_ = b.codec.RespondError(msg.ID, -32602, "invalid app update reply")
		return
	}
	u := &b.appUpdates
	u.mu.Lock()
	var pending chan struct{}
	if q := u.open; q != nil && q.requestID == requestID {
		pending = q.done
		if time.Now().Before(q.deadline) {
			select {
			case q.reply <- answer:
			default:
			}
		}
	}
	u.mu.Unlock()
	id := msg.ID
	acknowledge := func() { _ = b.codec.Respond(id, map[string]bool{"ok": true}) }
	if pending == nil {
		acknowledge()
		return
	}
	go func() { <-pending; acknowledge() }()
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
	current := func() *appUpdateQuestion {
		b.appUpdates.mu.Lock()
		defer b.appUpdates.mu.Unlock()
		return b.appUpdates.accepted
	}
	accepted := current()
	// Permission is checked after the slower activity read, so it is current.
	busy := b.busyForUpdate(context.Background())
	allowed := accepted != nil && accepted.requestID == p.RequestID &&
		(accepted.caller == "" || b.mayUpdateApp(context.Background(), accepted.caller)) &&
		current() == accepted
	_ = b.codec.Respond(msg.ID, map[string]bool{"allowed": allowed, "busy": busy})
}

// busyForUpdate reports work a restart would interrupt: jobs this node runs or
// sent elsewhere, settings, engine operations, and requests on any proxy.
func (b *Broker) busyForUpdate(ctx context.Context) bool {
	engines := b.getEngineMgr()
	proxies := [...]*proxyProcess{b.getProxy(), b.getLMStudioProxy(), b.getOMLXProxy(), b.getLlamaCPPProxy()}
	// Each worker uses its usual call timeout, concurrently. In particular, a
	// running proxy with broken stdio must not make the next proxy wait to probe.
	var calls sync.WaitGroup
	engineBusy := true // missing engine-manager is not evidence of idle
	if engines != nil {
		calls.Go(func() { engineBusy = activityBusy(engines.Call(ctx, "engine:get-activity", nil)) })
	}
	var proxyBusy [len(proxies)]bool
	for i, proxy := range proxies {
		if proxy == nil {
			continue
		}
		select {
		case <-proxy.Done():
			continue // an exited process cannot still be serving HTTP
		default:
		}
		calls.Go(func() { proxyBusy[i] = activityBusy(proxy.Call(ctx, "proxy/get-activity", nil)) })
	}
	calls.Wait()
	if engineBusy || slices.Contains(proxyBusy[:], true) {
		return true
	}
	if b.workloads != nil && len(b.workloads.ActiveForNode(b.nodeID)) > 0 {
		return true
	}
	b.settingsRelayMu.Lock()
	defer b.settingsRelayMu.Unlock()
	return b.settingsChanges.Load() > 0 || len(b.activeSettings) > 0
}

func activityBusy(raw json.RawMessage, rpcErr *RPCError, err error) bool {
	var result map[string]json.RawMessage
	return err != nil || rpcErr != nil || json.Unmarshal(raw, &result) != nil || string(result["busy"]) != "false"
}
