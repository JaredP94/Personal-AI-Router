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
	runUnpaired = "unpaired"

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
	// source is the one app came from; held is what each source has.
	source nodeSource
	held   [2]*noderec.AppInfo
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
	paired func(nodeID string) bool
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
	b.store.mu.RLock()
	sn := b.store.nodes[nodeID]
	b.store.mu.RUnlock()
	// Name, record and verification all come from the one row that is shown.
	chosen := sn.chosen()
	var node updateNode
	if nodeID == b.nodeID {
		node.reachable = true
		if chosen != nil && chosen.IdentityVerification == "local" && chosen.HostUUID == nodeID {
			node.name = chosen.ID
		}
		b.appInfoMu.Lock()
		defer b.appInfoMu.Unlock()
		if b.appInfo != nil {
			app := *b.appInfo
			node.app, node.held[node.source] = &app, &app
		}
		return node
	}
	if chosen == nil || chosen.HostUUID != nodeID || !b.verifiedPeer(chosen) {
		return node
	}
	node.name, node.reachable, node.app = chosen.ID, true, chosen.App
	if sn.scanner != nil {
		node.held[sourceScanner] = sn.scanner.App
	} else {
		node.source = sourceManual
	}
	if sn.manual != nil {
		node.held[sourceManual] = sn.manual.App
	}
	return node
}

// updatePaired reports whether this Mac still has the node's pin and admission.
func (b *Broker) updatePaired(nodeID string) bool {
	if nodeID == b.nodeID {
		return true
	}
	if b.updateRuns.paired != nil {
		return b.updateRuns.paired(nodeID)
	}
	return b.stillPaired(nodeID)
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
	previousRun, previous := r.run, r.last
	r.mu.Unlock()
	// The finished run's last notification goes out before this run is answered.
	if previous != nil {
		<-previous
	}
	r.mu.Lock()
	r.run, r.last = run, done
	answered := r.snapshot()
	r.mu.Unlock()
	if b.codec.Respond(msg.ID, answered) != nil {
		r.mu.Lock()
		r.run, r.last = previousRun, previous
		r.mu.Unlock()
		return
	}

	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer close(done)
		b.runUpdates(ctx, answered)
	}()
}

// runUpdates works from its own copy of the run's fixed fields.
func (b *Broker) runUpdates(ctx context.Context, run *UpdateRun) {
	for i, node := range run.Nodes {
		requestID := newUpdateRunID()
		report := func(state, reason string) bool { return b.reportUpdate(i, requestID, state, reason) }
		state, reason := b.updateOne(ctx, node.NodeID, requestID, run.Version, report)
		if state == "" || b.updateStopped(ctx) || !report(state, reason) || state != runUpdated {
			return
		}
	}
}

// updateStopped reports whether nothing more may be asked: the broker is
// stopping or its client can't be written to.
func (b *Broker) updateStopped(ctx context.Context) bool {
	select {
	case <-b.codec.Done():
		return true
	default:
		return ctx.Err() != nil
	}
}

// reportUpdate records a node's state and notifies the client if it changed.
// Any end but updated ends the run. It returns false if the client can't be told.
func (b *Broker) reportUpdate(i int, requestID, state, reason string) bool {
	r := &b.updateRuns
	r.mu.Lock()
	node := &r.run.Nodes[i]
	if node.State == state && node.Reason == reason {
		r.mu.Unlock()
		return true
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
	return b.codec.Notify("app:update-run", run) == nil
}

// updateOne asks one node to update and follows its record to an end. It
// returns runUpdated or runFailed with a reason; nothing once the run must stop.
func (b *Broker) updateOne(ctx context.Context, nodeID, requestID, version string, report func(state, reason string) bool) (string, string) {
	if !b.updatePaired(nodeID) {
		return runFailed, runUnpaired
	}
	if !b.updateLookup(nodeID).reachable {
		return runFailed, runOffline
	}
	if !report(runAsking, "") {
		return "", ""
	}

	type result struct {
		answer noderec.AppUpdateAnswer
		err    error
	}
	var (
		replies                    chan result // nil when no question is waiting
		got                        *result
		cancel                     context.CancelFunc
		asked                      chan struct{}
		attempts                   int
		unanswered, accepted       bool
		sawTarget                  bool
		away, installing, askAgain time.Time
		// Records held before the first question. One is no evidence until its
		// source holds a different one.
		before [2]*noderec.AppInfo
	)
	send := func() {
		if b.updateStopped(ctx) {
			return
		}
		if attempts == 0 {
			before = b.updateLookup(nodeID).held
		}
		attempts++
		unanswered, askAgain = false, time.Time{}
		askCtx, stop := context.WithTimeout(ctx, updateAskBudget)
		ch, done := make(chan result, 1), make(chan struct{})
		replies, cancel, asked = ch, stop, done
		b.updateRuns.wg.Add(1)
		go func() {
			defer b.updateRuns.wg.Done()
			defer close(done)
			defer stop()
			answer, err := b.updateAsk(askCtx, nodeID, requestID, version)
			ch <- result{answer, err}
		}()
	}
	wake := b.updateRuns.wakeups()
	start := time.Now()
	send()
	// No turn ends with its question still open.
	defer func() {
		if cancel != nil {
			cancel()
			<-asked
		}
	}()
	limit := func() time.Time {
		end := start.Add(updateNodeLimit)
		var clock time.Time
		if !installing.IsZero() {
			clock = installing.Add(updateInstallLimit)
		} else if !away.IsZero() {
			clock = away.Add(updateAwayLimit)
		}
		if !clock.IsZero() && clock.Before(end) {
			return clock
		}
		return end
	}

	for {
		if b.updateStopped(ctx) {
			return "", ""
		}
		node := b.updateLookup(nodeID)
		now := time.Now()
		// A limit already running wins over what is only seen now.
		if !now.Before(limit()) {
			return runFailed, runTimedOut
		}
		if !b.updatePaired(nodeID) {
			return runFailed, runUnpaired
		}
		if got != nil {
			switch {
			case got.err != nil:
				unanswered = true
			case got.answer.Accepted:
				accepted = true
			case got.answer.Reason == noderec.AppUpdateAlreadyCurrent:
				return runUpdated, ""
			default:
				return runFailed, got.answer.Reason
			}
			got = nil
		}

		// The record before any retry: it may show what a lost reply did not.
		if !node.reachable {
			if away.IsZero() {
				away = now
			}
		} else {
			away = time.Time{}
			for source, app := range node.held {
				if app != nil && before[source] != nil && *app != *before[source] {
					before[source] = nil
				}
			}
			if app := node.app; app != nil && before[node.source] == nil {
				ours := app.RequestID == requestID
				accepted = accepted || (ours && app.UpdateStep != "")
				if ours && app.UpdateStep == "installing" && installing.IsZero() {
					installing = now
				}
				atTarget := noderec.CompareAppVersions(app.Version, version) >= 0
				sawTarget = sawTarget || atTarget
				if accepted {
					failed := app.UpdateStep == "failed"
					switch {
					case sawTarget && ((ours && failed) || !atTarget):
						return runFailed, runUndone
					case ours && failed:
						return runFailed, app.StepReason
					case atTarget && failed:
						return runFailed, ""
					case atTarget && app.UpdateStep != "installing":
						return runUpdated, ""
					}
				}
			}
		}

		if accepted {
			cancel()
			replies, askAgain = nil, time.Time{}
			if !report(runUpdating, "") {
				return "", ""
			}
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
		deadline := limit()
		if !askAgain.IsZero() && askAgain.Before(deadline) {
			deadline = askAgain
		}

		timer := time.NewTimer(time.Until(deadline))
		select {
		case <-ctx.Done():
		case <-b.codec.Done():
		case <-wake:
		case <-timer.C:
		case reply := <-replies:
			replies, got = nil, &reply
		}
		timer.Stop()
	}
}
