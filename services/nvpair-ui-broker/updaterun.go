// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	settings "nvpair-shared/enginesettings"
	"nvpair-shared/noderec"
)

const (
	runPending    = "pending"
	runAsking     = "asking"
	runUpdating   = "updating"
	runUpdated    = "updated"
	runFailed     = "failed"
	runNotStarted = "not-started"

	runOffline  = "offline"
	runTimedOut = "timed-out"
	runUndone   = "undone"

	// updateInstallLimit runs from the first sight of the install.
	updateInstallLimit = 10 * time.Minute
	// updateAwayLimit bounds an absence of a node not seen installing.
	updateAwayLimit = 10 * time.Minute
	updateNodeLimit = 75 * time.Minute

	updateAskAttempts = 3
	updateAskGap      = 5 * time.Second
	// updateAskBudget outlasts engine-manager's own limit on the question.
	updateAskBudget = settings.AppUpdateRelayBudget + 20*time.Second

	updateNameRunes = 64
)

// UpdateRun updates paired nodes one at a time. It lives in memory only.
type UpdateRun struct {
	ID       string          `json:"id"`
	Version  string          `json:"version"`
	Nodes    []UpdateRunNode `json:"nodes"`
	Finished bool            `json:"finished"`
}

type UpdateRunNode struct {
	NodeID string `json:"nodeId"`
	Name   string `json:"name"`
	State  string `json:"state"`
	Reason string `json:"reason"`
}

// updateNode is what the run may know of a node: app counts only while reachable.
type updateNode struct {
	name      string
	reachable bool
	app       *noderec.AppInfo
}

type updateRuns struct {
	mu   sync.Mutex
	run  *UpdateRun
	wake chan struct{}
	// last closes when the latest run's goroutine has sent its last notification.
	last chan struct{}

	ctx context.Context // the broker's; nil means Background
	wg  sync.WaitGroup

	// Replaced by tests.
	lookup func(nodeID string) updateNode
	ask    func(ctx context.Context, nodeID, requestID, version string) (noderec.AppUpdateAnswer, error)
}

func (r *updateRuns) wakeups() chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.wake == nil {
		r.wake = make(chan struct{}, 1)
	}
	return r.wake
}

// signal makes an active run look at its node again.
func (r *updateRuns) signal() {
	select {
	case r.wakeups() <- struct{}{}:
	default:
	}
}

// snapshot requires r.mu.
func (r *updateRuns) snapshot() *UpdateRun {
	if r.run == nil {
		return nil
	}
	run := *r.run
	run.Nodes = slices.Clone(r.run.Nodes)
	return &run
}

func (b *Broker) updateLookup(nodeID string) updateNode {
	if b.updateRuns.lookup != nil {
		return b.updateRuns.lookup(nodeID)
	}
	self := nodeID == b.nodeID
	verified := map[string]bool{}
	rows := b.store.snapshotAvailable(func(n *EnrichedNode) bool {
		ok := b.verifiedPeer(n)
		verified[n.ID] = verified[n.ID] || ok
		return ok
	})
	node := updateNode{reachable: self}
	for _, row := range rows {
		if row.HostUUID != nodeID || (!self && !verified[row.ID]) {
			continue
		}
		node.name, node.reachable, node.app = row.Name, true, row.App
		break
	}
	if self {
		b.appInfoMu.Lock()
		defer b.appInfoMu.Unlock()
		node.app = nil
		if b.appInfo != nil {
			app := *b.appInfo
			node.app = &app
		}
	}
	return node
}

func (b *Broker) updateAsk(ctx context.Context, nodeID, requestID, version string) (noderec.AppUpdateAnswer, error) {
	if b.updateRuns.ask != nil {
		return b.updateRuns.ask(ctx, nodeID, requestID, version)
	}
	var none noderec.AppUpdateAnswer
	if nodeID == b.nodeID {
		accepted, reason, err := b.requestAppUpdate(ctx, requestID, version, "")
		return noderec.NewAppUpdateAnswer(accepted, reason), err
	}
	engines := b.getEngineMgr()
	if engines == nil {
		return none, errors.New("engine manager is not running")
	}
	params, err := json.Marshal(map[string]string{"node": nodeID, "requestId": requestID, "version": version})
	if err != nil {
		return none, err
	}
	raw, rpcErr, err := engines.CallNoTimeout(ctx, "engine:remote-update-app", params)
	if err != nil {
		return none, err
	}
	if rpcErr != nil {
		return none, errors.New(rpcErr.Message)
	}
	return noderec.ParseAppUpdateAnswer(raw)
}

func updateRunName(name, fallback string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, name)
	runes := []rune(strings.TrimSpace(name))
	if len(runes) == 0 {
		return fallback
	}
	return string(runes[:min(len(runes), updateNameRunes)])
}

func newUpdateRunID() string {
	var id [16]byte
	_, _ = rand.Read(id[:]) // never fails
	return hex.EncodeToString(id[:])
}

func (b *Broker) handleGetUpdateRun(msg *Message) {
	r := &b.updateRuns
	r.mu.Lock()
	run := r.snapshot()
	r.mu.Unlock()
	_ = b.codec.Respond(msg.ID, map[string]*UpdateRun{"run": run})
}

func (b *Broker) handleUpdateNodes(msg *Message) {
	var params struct {
		Nodes   []string `json:"nodes"`
		Version string   `json:"version"`
	}
	refuse := func(code int, message string) { _ = b.codec.RespondError(msg.ID, code, message) }
	if json.Unmarshal(msg.Params, &params) != nil || len(params.Nodes) == 0 || !noderec.ValidAppVersion(params.Version) {
		refuse(-32602, "invalid update run")
		return
	}

	r := &b.updateRuns
	r.mu.Lock()
	active := r.run != nil && !r.run.Finished
	r.mu.Unlock()
	if active {
		refuse(-32000, "an update run is already active")
		return
	}

	run := &UpdateRun{ID: newUpdateRunID(), Version: params.Version}
	seen := map[string]bool{}
	for _, id := range params.Nodes {
		node := b.updateLookup(id)
		if id == "" || seen[id] || !node.reachable {
			refuse(-32602, "a node is repeated, unknown or unverified")
			return
		}
		seen[id] = true
		fallback := "Another computer"
		if id == b.nodeID {
			fallback = "This computer"
		}
		run.Nodes = append(run.Nodes, UpdateRunNode{NodeID: id, Name: updateRunName(node.name, fallback), State: runPending})
	}
	// This computer restarts the broker that holds the run, so it goes last.
	slices.SortFunc(run.Nodes, func(x, y UpdateRunNode) int {
		if (x.NodeID == b.nodeID) != (y.NodeID == b.nodeID) {
			if x.NodeID == b.nodeID {
				return 1
			}
			return -1
		}
		return cmp.Or(strings.Compare(x.Name, y.Name), strings.Compare(x.NodeID, y.NodeID))
	})

	ctx := r.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	done := make(chan struct{})
	r.mu.Lock()
	previous := r.last
	r.run, r.last = run, done
	answered := r.snapshot()
	r.mu.Unlock()
	_ = b.codec.Respond(msg.ID, answered)

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer close(done)
		if previous != nil {
			<-previous
		}
		b.runUpdates(ctx, answered)
	}()
}

// runUpdates works from its own copy of the run's fixed fields.
func (b *Broker) runUpdates(ctx context.Context, run *UpdateRun) {
	for i, node := range run.Nodes {
		requestID := newUpdateRunID()
		report := func(state, reason string) { b.reportUpdate(i, requestID, state, reason) }
		state, reason := b.updateOne(ctx, node.NodeID, requestID, run.Version, report)
		if ctx.Err() != nil {
			return
		}
		report(state, reason)
		if state != runUpdated {
			return
		}
	}
}

// reportUpdate records a node's state and notifies the client if it changed.
// Any end but updated ends the run.
func (b *Broker) reportUpdate(i int, requestID, state, reason string) {
	r := &b.updateRuns
	r.mu.Lock()
	node := &r.run.Nodes[i]
	if node.State == state && node.Reason == reason {
		r.mu.Unlock()
		return
	}
	node.State, node.Reason = state, reason
	if state == runFailed {
		for j := i + 1; j < len(r.run.Nodes); j++ {
			r.run.Nodes[j].State = runNotStarted
		}
	}
	r.run.Finished = state == runFailed || (state == runUpdated && i == len(r.run.Nodes)-1)
	run := r.snapshot()
	r.mu.Unlock()

	slog.Info("app update run", "runId", run.ID, "requestId", requestID, "state", state, "reason", reason)
	_ = b.codec.Notify("app:update-run", run)
}

// updateOne asks one node to update and follows its record to an end. It
// returns runUpdated or runFailed with a reason; nothing once ctx is done.
func (b *Broker) updateOne(ctx context.Context, nodeID, requestID, version string, report func(state, reason string)) (string, string) {
	if !b.updateLookup(nodeID).reachable {
		return runFailed, runOffline
	}
	report(runAsking, "")

	type result struct {
		answer noderec.AppUpdateAnswer
		err    error
	}
	var (
		replies                    chan result // nil when no question is waiting
		cancel                     context.CancelFunc
		attempts                   int
		unanswered, accepted       bool
		sawTarget                  bool
		away, installing, askAgain time.Time
	)
	send := func() {
		attempts++
		unanswered, askAgain = false, time.Time{}
		askCtx, stop := context.WithTimeout(ctx, updateAskBudget)
		ch := make(chan result, 1)
		replies, cancel = ch, stop
		b.updateRuns.wg.Add(1)
		go func() {
			defer b.updateRuns.wg.Done()
			defer stop()
			answer, err := b.updateAsk(askCtx, nodeID, requestID, version)
			ch <- result{answer, err}
		}()
	}
	wake := b.updateRuns.wakeups()
	start := time.Now()
	send()
	defer func() { cancel() }()

	for {
		// The record first: it may show what a lost reply did not.
		node := b.updateLookup(nodeID)
		now := time.Now()
		if !node.reachable {
			if away.IsZero() {
				away = now
			}
		} else {
			away = time.Time{}
			if app := node.app; app != nil {
				ours := app.RequestID == requestID
				accepted = accepted || (ours && app.UpdateStep != "")
				if ours && app.UpdateStep == "installing" && installing.IsZero() {
					installing = now
				}
				atTarget := noderec.CompareAppVersions(app.Version, version) >= 0
				sawTarget = sawTarget || atTarget
				if accepted {
					failed := ours && app.UpdateStep == "failed"
					switch {
					case sawTarget && (failed || !atTarget):
						return runFailed, runUndone
					case failed:
						return runFailed, app.StepReason
					case atTarget && app.UpdateStep != "installing":
						return runUpdated, ""
					}
				}
			}
		}

		if accepted {
			cancel()
			replies, askAgain = nil, time.Time{}
			report(runUpdating, "")
		}

		deadline := start.Add(updateNodeLimit)
		var limit time.Time
		if !installing.IsZero() {
			limit = installing.Add(updateInstallLimit)
		} else if !away.IsZero() {
			limit = away.Add(updateAwayLimit)
		}
		if !limit.IsZero() && limit.Before(deadline) {
			deadline = limit
		}
		if !now.Before(deadline) {
			return runFailed, runTimedOut
		}

		if !accepted && unanswered {
			switch {
			case askAgain.IsZero() && attempts < updateAskAttempts:
				askAgain = now.Add(updateAskGap)
			case askAgain.IsZero():
				if !node.reachable {
					return runFailed, runOffline
				}
				return runFailed, noderec.AppUpdateUnavailable
			case !now.Before(askAgain):
				send()
			}
		}
		if !askAgain.IsZero() && askAgain.Before(deadline) {
			deadline = askAgain
		}

		timer := time.NewTimer(time.Until(deadline))
		select {
		case <-ctx.Done():
		case <-wake:
		case <-timer.C:
		case got := <-replies:
			replies = nil
			switch {
			case got.err != nil:
				unanswered = true
			case got.answer.Accepted:
				accepted = true
			case got.answer.Reason == noderec.AppUpdateAlreadyCurrent:
				timer.Stop()
				return runUpdated, ""
			default:
				timer.Stop()
				return runFailed, got.answer.Reason
			}
		}
		timer.Stop()
		if ctx.Err() != nil {
			return "", ""
		}
	}
}
