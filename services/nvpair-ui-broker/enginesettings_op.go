// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"sync"
	"time"
	"unicode/utf8"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
	"nvpair-shared/noderec"
)

const (
	settingsFailureFallback = "the settings change failed"
	settingsUnresolvedError = "The result of this settings change is not known. Reload the device before trying again."
)

var managedSettingsEngines = []string{"ollama", "lmstudio", "omlx", "llamacpp"}

func isManagedSettingsEngine(engine string) bool {
	return engine == "ollama" || engine == "lmstudio" || engine == "omlx" || engine == "llamacpp"
}

// settingsFailureText converts any error into a non-empty valid UTF-8 message.
func settingsFailureText(err error) string {
	if err == nil {
		return settingsFailureFallback
	}
	return settingsSanitizeFailure(err.Error())
}

func settingsSanitizeFailure(text string) string {
	if text == "" || !utf8.ValidString(text) {
		return settingsFailureFallback
	}
	return text
}

func cloneSettingsRecord(r *engineSettingsRecord) *engineSettingsRecord {
	if r == nil {
		return nil
	}
	copied := *r
	copied.Receipts = maps.Clone(r.Receipts)
	if copied.Receipts == nil {
		copied.Receipts = make(map[string]settingsReceipt)
	}
	return &copied
}

type settingsJournalHook func(op, engine string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error)

func setSettingsJournalHook(b *Broker, hook settingsJournalHook) {
	b.settingsJournalHook = hook
}

func (b *Broker) callSettingsJournal(op, engine string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
	if b.settingsJournalHook != nil {
		return b.settingsJournalHook(op, engine, run)
	}
	return run()
}

func (b *Broker) engineSettingsJournalDir() (string, error) {
	path, err := b.engineSettingsPath()
	if err != nil {
		return "", err
	}
	return filepath.Dir(path), nil
}

func (b *Broker) engineSettingsGenLocked(engine string) uint64 {
	return b.engineSettingsGen[engine]
}

// storeCachedSettingsLocked updates the display cache from a fresh read or a
// committed result. It preserves the local epoch and sequence, never rolls back
// to an older revision, and reports whether the cache entry was replaced.
func (b *Broker) storeCachedSettingsLocked(engine string, record *engineSettingsRecord) bool {
	if record == nil {
		return false
	}
	if b.engineSettings == nil {
		b.engineSettings = make(map[string]*engineSettingsRecord)
	}
	if b.engineSettingsEpoch == "" {
		b.engineSettingsEpoch = settingsID()
	}
	existing := b.engineSettings[engine]
	if existing != nil && record.Snapshot.Revision < existing.Snapshot.Revision {
		return false
	}
	copied := cloneSettingsRecord(record)
	copied.Snapshot.Epoch = b.engineSettingsEpoch
	if existing != nil {
		copied.Snapshot.Sequence = existing.Snapshot.Sequence
	} else {
		copied.Snapshot.Sequence = 0
	}
	b.engineSettings[engine] = copied
	if b.engineSettingsGen == nil {
		b.engineSettingsGen = make(map[string]uint64)
	}
	b.engineSettingsGen[engine]++
	return true
}

// storeCachedSettingsIfUnchangedLocked stores record only if the engine's cache
// entry has not changed since readGen was captured.
func (b *Broker) storeCachedSettingsIfUnchangedLocked(engine string, record *engineSettingsRecord, readGen uint64) bool {
	if b.engineSettingsGenLocked(engine) != readGen {
		return false
	}
	return b.storeCachedSettingsLocked(engine, record)
}

// finishPortOperationIfCleanOp converges the proxy port on exit from an *Op
// path if and only if the engine is not blocked and the latest fresh journal
// record is missing or clean (not applying and no attempt). A convergence error
// blocks the engine, matching finishPortOperationWithin callers.
func (b *Broker) finishPortOperationIfCleanOp(ctx context.Context, engine string, fenceBudget time.Duration) error {
	b.engineConfigMu.Lock()
	blocked := b.settingsRecoveryBlocked[engine]
	b.engineConfigMu.Unlock()
	if blocked {
		return nil
	}
	parent, err := b.engineSettingsJournalDir()
	if err != nil {
		return nil
	}
	fresh, err := readSettingsJournal(parent)
	if err != nil {
		return nil
	}
	if rec := fresh[engine]; rec != nil && (rec.Snapshot.Phase == "applying" || rec.Attempt != "") {
		return nil
	}
	if err := b.finishPortOperationWithin(ctx, engine, fenceBudget); err != nil {
		b.engineConfigMu.Lock()
		b.finishSettingsRecoveryLocked(engine, false)
		b.engineConfigMu.Unlock()
		return err
	}
	return nil
}

// publishSettingsSnapshot captures the current cached projection under
// engineConfigMu and relies on sendSettingsPublications to notify off lock.
func (b *Broker) publishSettingsSnapshot(changed bool) {
	b.engineConfigMu.Lock()
	b.queueSettingsPublicationLocked(changed)
	b.engineConfigMu.Unlock()
}

// E7 helper: check if a fresh read confirms a settle outcome after ErrUncertain.
func settleConfirmed(rec *engineSettingsRecord, attempt, failure string, isRecovery bool) bool {
	if rec == nil || rec.Attempt == attempt {
		return false
	}
	if rec.Attempt != "" {
		return false
	}
	if isRecovery {
		wantErr := failure
		if wantErr == "" {
			wantErr = settingsRestoredError
		}
		return rec.Snapshot.Phase == "failed" && rec.Snapshot.Error == wantErr
	}
	wantPhase := "succeeded"
	if failure != "" {
		wantPhase = "failed"
	}
	if rec.Snapshot.Phase == wantPhase && rec.Snapshot.Error == failure {
		return true
	}
	if receipt, ok := rec.Receipts[rec.Snapshot.RequestID]; ok && receipt.Phase == wantPhase {
		return true
	}
	return false
}

// handleSettingsRelayOp answers admit-attempt, settle-attempt, admit-port, and
// commit-port. It never takes port-op, settingsApplyMu, or engineConfigMu, and
// never holds settingsRelayMu during journal work.
func (b *Broker) handleSettingsRelayOp(ctx context.Context, cancel context.CancelFunc, relay settings.Relay) error {
	reqID := relay.Request.RequestID
	engine := relay.Request.Engine
	if reqID == "" || engine == "" {
		return fmt.Errorf("unknown settings operation")
	}
	b.settingsRelayMu.Lock()
	operation, ok := b.activeSettings[reqID]
	if !ok || operation.Sealed || !operation.Arbitrated || operation.Engine != engine {
		b.settingsRelayMu.Unlock()
		return fmt.Errorf("unknown settings operation")
	}
	if operation.Callbacks != nil {
		operation.Callbacks.Add(1)
	}
	attempt := operation.Attempt
	baseline := cloneSettingsRecord(operation.Baseline)
	targetPort := operation.TargetPort
	managedMove := operation.ManagedMove
	admitted := operation.Admitted
	settled := operation.Settled
	opCtx := operation.Context
	b.settingsRelayMu.Unlock()

	if operation.Callbacks != nil {
		defer operation.Callbacks.Done()
	}
	stopCancel := func() bool { return false }
	if opCtx != nil {
		stopCancel = context.AfterFunc(opCtx, cancel)
		if opCtx.Err() != nil {
			cancel()
		}
	}
	defer stopCancel()

	// Validate method preconditions against the captured operation state.
	switch relay.Method {
	case "admit-attempt":
		if attempt == "" || managedMove || admitted || settled {
			return fmt.Errorf("settings operation cannot be admitted")
		}
	case "settle-attempt":
		if attempt == "" || managedMove || !admitted || settled {
			return fmt.Errorf("settings operation cannot be settled")
		}
	case "admit-port":
		if !managedMove && targetPort <= 0 {
			return fmt.Errorf("settings operation has no target port")
		}
		if admitted || settled {
			return fmt.Errorf("port operation already admitted")
		}
	case "commit-port":
		if !managedMove && (targetPort <= 0 || relay.Request.Settings.ServerPort != targetPort) {
			return fmt.Errorf("port commit does not match target port")
		}
		if !admitted || settled {
			return fmt.Errorf("port operation cannot be committed")
		}
	default:
		return fmt.Errorf("unsupported settings relay method")
	}

	// E3: re-check context and active operation right before the transaction.
	checkActive := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		b.settingsRelayMu.Lock()
		cur, active := b.activeSettings[reqID]
		valid := active && !cur.Sealed && cur.Arbitrated && cur.Engine == engine
		b.settingsRelayMu.Unlock()
		if !valid {
			return fmt.Errorf("settings operation is no longer active")
		}
		return nil
	}

	// Managed moves allow both port callbacks and record nothing (D4).
	if managedMove && (relay.Method == "admit-port" || relay.Method == "commit-port") {
		if err := checkActive(); err != nil {
			return err
		}
		b.settingsRelayMu.Lock()
		if cur, active := b.activeSettings[reqID]; active && !cur.Sealed {
			if relay.Method == "admit-port" {
				cur.Admitted = true
			} else {
				cur.Settled = true
			}
			b.activeSettings[reqID] = cur
		}
		b.settingsRelayMu.Unlock()
		return nil
	}

	parent, err := b.engineSettingsJournalDir()
	if err != nil {
		return err
	}
	if err := checkActive(); err != nil {
		return err
	}

	switch relay.Method {
	case "admit-attempt":
		isRecovery := baseline != nil
		var txErr error
		if isRecovery {
			_, txErr = b.callSettingsJournal("reclaim", engine, func() (*engineSettingsRecord, error) {
				return reclaimAttempt(parent, engine, baseline, attempt)
			})
			if errors.Is(txErr, enginecoord.ErrUncertain) {
				fresh, readErr := readSettingsJournal(parent)
				if readErr == nil && fresh[engine] != nil && fresh[engine].Attempt == attempt &&
					(fresh[engine].Snapshot.Phase == "applying" || fresh[engine].Snapshot.Phase == "failed") {
					txErr = nil
				}
			}
		} else {
			_, txErr = b.callSettingsJournal("admit", engine, func() (*engineSettingsRecord, error) {
				return admitAttempt(parent, engine, attempt)
			})
		}
		if txErr != nil {
			return txErr
		}
		// Mark admitted before the reply goes out.
		b.settingsRelayMu.Lock()
		if cur, active := b.activeSettings[reqID]; active {
			cur.Admitted = true
			b.activeSettings[reqID] = cur
		}
		b.settingsRelayMu.Unlock()
		return nil

	case "settle-attempt":
		failure := ""
		if relay.Failure != "" {
			failure = settingsSanitizeFailure(relay.Failure)
		}
		isRecovery := baseline != nil && baseline.Snapshot.Phase == "failed"
		_, txErr := b.callSettingsJournal("settle", engine, func() (*engineSettingsRecord, error) {
			return settleAttempt(parent, engine, attempt, failure)
		})
		if errors.Is(txErr, enginecoord.ErrUncertain) {
			fresh, readErr := readSettingsJournal(parent)
			if readErr == nil && settleConfirmed(fresh[engine], attempt, failure, isRecovery) {
				txErr = nil
			}
		}
		if txErr != nil {
			return txErr
		}
		// Mark settled before the reply goes out.
		b.settingsRelayMu.Lock()
		if cur, active := b.activeSettings[reqID]; active {
			cur.Settled = true
			b.activeSettings[reqID] = cur
		}
		b.settingsRelayMu.Unlock()
		return nil

	case "admit-port":
		portBaseline, txErr := b.callSettingsJournal("admit-port", engine, func() (*engineSettingsRecord, error) {
			return admitPort(parent, engine, targetPort)
		})
		if txErr != nil {
			return txErr
		}
		// Store baseline and mark admitted before the reply goes out.
		b.settingsRelayMu.Lock()
		if cur, active := b.activeSettings[reqID]; active {
			cur.Baseline = cloneSettingsRecord(portBaseline)
			cur.Admitted = true
			b.activeSettings[reqID] = cur
		}
		b.settingsRelayMu.Unlock()
		return nil

	case "commit-port":
		_, txErr := b.callSettingsJournal("commit-port", engine, func() (*engineSettingsRecord, error) {
			return commitLegacyPort(parent, engine, baseline, targetPort)
		})
		if errors.Is(txErr, enginecoord.ErrUncertain) {
			fresh, readErr := readSettingsJournal(parent)
			if readErr == nil && fresh[engine] != nil && baseline != nil &&
				fresh[engine].Snapshot.Settings.ServerPort == targetPort &&
				fresh[engine].Snapshot.Revision == baseline.Snapshot.Revision+1 &&
				fresh[engine].Attempt == "" {
				txErr = nil
			}
		}
		if txErr != nil {
			return txErr
		}
		// Mark settled before the reply goes out.
		b.settingsRelayMu.Lock()
		if cur, active := b.activeSettings[reqID]; active {
			cur.Settled = true
			b.activeSettings[reqID] = cur
		}
		b.settingsRelayMu.Unlock()
		return nil
	}
	return fmt.Errorf("unsupported settings relay method")
}

// applyEngineSettingsOp is the journal-arbitrated apply entry point (E12).
func (b *Broker) applyEngineSettingsOp(ctx context.Context, p settings.Request, caller string) (settingsReceipt, error) {
	return b.applyEngineSettingsOpWithinBudget(ctx, p, caller, settingsApplyTiming{
		total: settings.ApplyBudget, execution: settings.ArbitratedOperationBudget,
		cleanup: 2 * (proxyCallTimeout + portFenceTimeout),
	})
}

func (b *Broker) validateSettingsPortsFresh(ctx context.Context, engine string, config settings.Config, current settings.Snapshot, fresh map[string]*engineSettingsRecord, restartingEngine bool) error {
	if config.ServerPort < 1 || config.ServerPort > 65535 || (config.ProxyPort < 1 || config.ProxyPort > 65535) {
		return fmt.Errorf("ports must be between 1 and 65535")
	}
	if config.ServerPort == config.ProxyPort {
		return fmt.Errorf("Server port and proxy port collide: both are %d. Choose different ports.", config.ServerPort)
	}
	reserved := map[int]bool{engineManagerHTTPPort: true, engineControlPort: true, nodeInfoHTTPPort: true, errorsHTTPPort: true, workloadHTTPPort: true, clusterManagerHTTPPort: true}
	if alias := b.currentOllamaHostAlias().Port; alias > 0 {
		reserved[alias] = true
	}
	if b.regCache != nil {
		for _, service := range b.regCache.Snapshot() {
			if service.Port > 0 && service.Service != engineSettingsService(engine) {
				reserved[service.Port] = true
			}
		}
	}
	if reserved[config.ServerPort] || reserved[config.ProxyPort] {
		return fmt.Errorf("a selected port is reserved by a PAIR service or proxy alias")
	}
	var installed struct {
		Engines []struct {
			Engine string `json:"engine"`
			Port   int    `json:"port"`
		} `json:"engines"`
	}
	if err := b.settingsWorkerCall(ctx, "engine:configured-ports", nil, &installed); err != nil {
		return err
	}
	for _, other := range installed.Engines {
		serverPortConflict := other.Port == config.ServerPort && config.ServerPort != current.Settings.ServerPort
		if other.Engine != engine && other.Port > 0 && (serverPortConflict || other.Port == config.ProxyPort) {
			return fmt.Errorf("a selected port is reserved by another configured engine")
		}
	}
	for _, other := range managedSettingsEngines {
		if other == engine {
			continue
		}
		if record := fresh[other]; record != nil {
			port := record.Snapshot.Settings.ProxyPort
			if port == config.ServerPort || port == config.ProxyPort {
				return fmt.Errorf("a selected port is reserved by another configured proxy")
			}
		}
		if proxy := b.settingsProxy(other); proxy != nil {
			_, port := proxy.Status()
			if port == config.ServerPort || port == config.ProxyPort {
				return fmt.Errorf("a selected port is already used by another proxy")
			}
		}
	}
	restartingOffListener := current.Running && restartingEngine && config.ServerPort != current.EffectiveServerPort
	if current.Running && current.EffectiveServerPort > 0 && config.ProxyPort == current.EffectiveServerPort && !restartingOffListener {
		return fmt.Errorf("port %d is already in use by the running engine", config.ProxyPort)
	}
	for _, candidate := range []struct {
		port int
		skip bool
	}{
		{
			port: config.ServerPort,
			skip: config.ServerPort == current.EffectiveProxyPort || (current.Running && config.ServerPort == current.EffectiveServerPort),
		},
		{
			port: config.ProxyPort,
			skip: config.ProxyPort == current.EffectiveProxyPort || (restartingOffListener && config.ProxyPort == current.EffectiveServerPort),
		},
	} {
		if candidate.port == 0 || candidate.skip {
			continue
		}
		if !tcpPortAvailable(candidate.port) {
			return fmt.Errorf("port %d is already in use", candidate.port)
		}
	}
	return nil
}

func (b *Broker) applyEngineSettingsOpWithinBudget(ctx context.Context, p settings.Request, caller string, timing settingsApplyTiming) (receipt settingsReceipt, resultErr error) {
	deadline := time.Now().Add(timing.total)
	admissionCtx, cancel := context.WithDeadline(ctx, deadline.Add(-timing.execution-timing.cleanup))
	defer cancel()
	op := b.portOperation(p.Engine)
	if err := lockSettingsWithin(admissionCtx, &op.mu); err != nil {
		return settingsReceipt{}, err
	}
	if err := lockSettingsWithin(admissionCtx, &b.settingsApplyMu); err != nil {
		op.mu.Unlock()
		return settingsReceipt{}, err
	}
	defer b.settingsApplyMu.Unlock()
	b.settingsApplyWorkDeadline.Store(deadline.Add(-timing.cleanup).UnixNano())
	defer b.settingsApplyWorkDeadline.Store(0)
	fenceBudget := min(portFenceTimeout, timing.cleanup/4)
	convergenceCtx, cancelConvergence := context.WithDeadline(context.Background(), deadline.Add(-fenceBudget))
	defer cancelConvergence()
	op.active.Store(true)
	journalAdmitted := false
	defer func() {
		defer op.mu.Unlock()
		defer op.active.Store(false)
		if !journalAdmitted {
			return
		}
		if err := b.finishPortOperationIfCleanOp(convergenceCtx, p.Engine, fenceBudget); err != nil {
			resultErr = fmt.Errorf("settings convergence could not be confirmed")
		}
	}()
	if err := lockSettingsWithin(admissionCtx, &b.engineConfigMu); err != nil {
		return settingsReceipt{}, err
	}
	journalAdmitted = true
	if err := admissionCtx.Err(); err != nil {
		b.engineConfigMu.Unlock()
		return settingsReceipt{}, err
	}
	if err := b.authorizeSettingsCallerLocked(caller); err != nil {
		b.engineConfigMu.Unlock()
		return settingsReceipt{}, err
	}
	if !isManagedSettingsEngine(p.Engine) {
		b.engineConfigMu.Unlock()
		return settingsReceipt{}, fmt.Errorf("this engine does not support settings")
	}
	if p.RequestID == "" || len(p.RequestID) > 128 {
		b.engineConfigMu.Unlock()
		return settingsReceipt{}, fmt.Errorf("a request identifier is required")
	}
	readGen := b.engineSettingsGenLocked(p.Engine)
	b.engineConfigMu.Unlock()

	parent, err := b.engineSettingsJournalDir()
	if err != nil {
		return settingsReceipt{}, err
	}
	fresh, err := readSettingsJournal(parent)
	if err != nil {
		return settingsReceipt{}, err
	}
	fingerprint := sha256.Sum256(settingsJSON(struct {
		Caller  string
		Request settings.Request
	}{caller, p}))
	hash := hex.EncodeToString(fingerprint[:])
	if record := fresh[p.Engine]; record != nil {
		if existing, exists := record.Receipts[p.RequestID]; exists {
			if existing.Hash != hash {
				return settingsReceipt{}, requestReusedError{}
			}
			b.engineConfigMu.Lock()
			b.storeCachedSettingsIfUnchangedLocked(p.Engine, record, readGen)
			b.engineConfigMu.Unlock()
			return existing, nil
		}
	}

	// Read observed launch state and preview OFF engineConfigMu (D7).
	var launch settings.LaunchState
	if err := b.settingsWorkerCall(admissionCtx, "engine:get-launch", map[string]string{"engine": p.Engine}, &launch); err != nil {
		return settingsReceipt{}, err
	}
	proxyReady, proxyPort := false, 0
	if proxy := b.settingsProxy(p.Engine); proxy != nil {
		proxyReady, proxyPort = proxy.Status()
	}
	record := fresh[p.Engine]
	if record == nil {
		record, err = seedSettings(parent, b.nodeID, p.Engine, settings.Config{
			ServerPort: launch.ServerPort,
			ProxyPort:  configuredProxyPort(p.Engine),
			LaunchText: launch.LaunchText,
		})
		if err != nil {
			return settingsReceipt{}, err
		}
		fresh[p.Engine] = record
	}
	current := projectSettings(record, launch, proxyReady, proxyPort)
	if current.Revision != p.ExpectedRevision {
		return settingsReceipt{}, fmt.Errorf("settings changed on this device; reload before applying")
	}
	var preview settings.Preview
	if err := b.settingsWorkerCall(admissionCtx, "engine:preview-launch", p, &preview); err != nil {
		return settingsReceipt{}, err
	}
	preview.Revision = current.Revision
	preview.Rebind = preview.Settings.ProxyPort != current.EffectiveProxyPort
	if preview.Errors == nil {
		preview.Errors = make(map[string]string)
	}
	if !current.Editable {
		preview.Errors["settings"] = current.Reason
	}
	if len(preview.Errors) == 0 && preview.Conflict == nil {
		if err := b.validateSettingsPortsFresh(admissionCtx, p.Engine, preview.Settings, current, fresh, preview.Restart); err != nil {
			preview.Errors["ports"] = err.Error()
		}
	}
	if err := preview.ValidationError(); err != nil {
		return settingsReceipt{}, err
	}

	// Accept the candidate with a fresh attempt id.
	attempt := settingsID()
	accepted, err := b.callSettingsJournal("accept", p.Engine, func() (*engineSettingsRecord, error) {
		return acceptSettings(parent, p.Engine, p.RequestID, hash, p.ExpectedRevision, preview.Settings, preview.Restart, attempt)
	})
	if errors.Is(err, enginecoord.ErrUncertain) {
		b.engineConfigMu.Lock()
		afterGen := b.engineSettingsGenLocked(p.Engine)
		b.engineConfigMu.Unlock()
		after, readErr := readSettingsJournal(parent)
		if readErr == nil && after[p.Engine] != nil {
			rec := after[p.Engine]
			if rec.Attempt == attempt && rec.Snapshot.Phase == "applying" {
				accepted, err = rec, nil
			} else if existing, ok := rec.Receipts[p.RequestID]; ok {
				if existing.Hash != hash {
					return settingsReceipt{}, requestReusedError{}
				}
				b.engineConfigMu.Lock()
				b.storeCachedSettingsIfUnchangedLocked(p.Engine, rec, afterGen)
				b.engineConfigMu.Unlock()
				return existing, nil
			}
		}
	}
	if err != nil {
		return settingsReceipt{}, err
	}
	if accepted == nil {
		return settingsReceipt{}, errSettingsConflict
	}
	projectedAccepted := cloneSettingsRecord(accepted)
	projectedAccepted.Snapshot = projectSettings(accepted, launch, proxyReady, proxyPort)
	b.engineConfigMu.Lock()
	b.storeCachedSettingsLocked(p.Engine, projectedAccepted)
	b.queueSettingsPublicationLocked(true)
	b.engineConfigMu.Unlock()

	// Effects ONLY if the returned record carries our attempt and is applying.
	if accepted.Attempt != attempt || accepted.Snapshot.Phase != "applying" {
		return accepted.Receipts[p.RequestID], nil
	}

	operationCtx, operationCancel := context.WithDeadline(context.Background(), deadline.Add(-timing.cleanup))
	defer operationCancel()
	joinBudget := min(proxyCallTimeout+portFenceTimeout, timing.cleanup/2)
	return b.runSettingsOp(operationCtx, parent, p.Engine, p.RequestID, attempt, accepted, current.EffectiveServerPort, joinBudget)
}

func (b *Broker) runSettingsOp(ctx context.Context, parent, engine, requestID, attempt string, accepted *engineSettingsRecord, observedServerPort int, joinBudget time.Duration) (settingsReceipt, error) {
	service := engineSettingsService(engine)
	b.engineConfigMu.Lock()
	if b.regCache != nil && service != "" {
		b.unregisterService(service)
	}
	b.setProxyLocalBackend(b.settingsProxy(engine), engine, observedServerPort, false)
	b.engineConfigMu.Unlock()

	id := settingsID()
	callbackProxy := b.settingsProxy(engine)
	callbacks := &sync.WaitGroup{}
	callbackCtx, cancelCallbacks := context.WithCancel(ctx)
	defer cancelCallbacks()
	b.settingsRelayMu.Lock()
	if b.activeSettings == nil {
		b.activeSettings = make(map[string]activeSettingsOperation)
	}
	delete(b.settingsStartGrants, engine)
	b.activeSettings[id] = activeSettingsOperation{
		Engine:       engine,
		Port:         accepted.Snapshot.Settings.ProxyPort,
		PreviousPort: accepted.Previous.ProxyPort,
		Callbacks:    callbacks,
		Context:      callbackCtx,
		Proxy:        callbackProxy,
		Arbitrated:   true,
		Attempt:      attempt,
	}
	b.settingsRelayMu.Unlock()

	configure := settings.Configure{Engine: engine, Settings: accepted.Snapshot.Settings, OperationID: id, Resume: accepted.Resume}
	var launch settings.LaunchState
	rpcErr := b.settingsWorkerCall(ctx, "engine:configure-launch", configure, &launch)
	if rpcErr != nil {
		launch = settings.LaunchState{}
		_ = b.settingsWorkerCall(ctx, "engine:get-launch", map[string]string{"engine": engine}, &launch)
	}

	// Seal first so callbacks stop starting, then join, then read admitted/settled.
	b.settingsRelayMu.Lock()
	if cur, ok := b.activeSettings[id]; ok {
		cur.Sealed = true
		b.activeSettings[id] = cur
	}
	b.settingsRelayMu.Unlock()
	cancelCallbacks()

	joined := make(chan struct{})
	go func() { callbacks.Wait(); close(joined) }()
	joinTimer := time.NewTimer(joinBudget)
	joinOK := true
	select {
	case <-joined:
	case <-joinTimer.C:
		joinOK = false
		if callbackProxy != nil {
			callbackProxy.retirePortWrites()
		}
	}
	joinTimer.Stop()

	b.settingsRelayMu.Lock()
	opState := b.activeSettings[id]
	delete(b.activeSettings, id)
	b.settingsRelayMu.Unlock()

	admitted, settled := opState.Admitted, opState.Settled
	if !joinOK || (admitted && !settled) {
		// Unresolved: write nothing, block the engine, report unknown result.
		b.engineConfigMu.Lock()
		b.finishSettingsRecoveryLocked(engine, false)
		b.engineConfigMu.Unlock()
		return settingsReceipt{}, errors.New(settingsUnresolvedError)
	}

	var finalRec *engineSettingsRecord
	if !admitted {
		failure := settingsFailureText(rpcErr)
		settledRec, settleErr := b.callSettingsJournal("settle", engine, func() (*engineSettingsRecord, error) {
			return settleAttempt(parent, engine, attempt, failure)
		})
		if errors.Is(settleErr, enginecoord.ErrUncertain) {
			fresh, readErr := readSettingsJournal(parent)
			if readErr == nil && settleConfirmed(fresh[engine], attempt, failure, false) {
				settledRec, settleErr = fresh[engine], nil
			}
		}
		if settleErr != nil || settledRec == nil {
			b.engineConfigMu.Lock()
			b.finishSettingsRecoveryLocked(engine, false)
			b.engineConfigMu.Unlock()
			return settingsReceipt{}, errors.New(settingsUnresolvedError)
		}
		finalRec = settledRec
	} else {
		// Admitted and settled: the journal is the result, whatever the RPC returned.
		fresh, readErr := readSettingsJournal(parent)
		if readErr != nil || fresh[engine] == nil {
			b.engineConfigMu.Lock()
			b.finishSettingsRecoveryLocked(engine, false)
			b.engineConfigMu.Unlock()
			return settingsReceipt{}, errors.New(settingsUnresolvedError)
		}
		finalRec = fresh[engine]
	}

	// Update observed facts, proxy state, and advertisement following today's rules.
	// Use the fresh record only if it still carries our own request id.
	proxyReady, proxyPort, retired := false, 0, false
	if proxy := b.settingsProxy(engine); proxy != nil {
		proxyReady, proxyPort = proxy.Status()
		proxy.readyMu.Lock()
		retired = proxy.portWritesRetired
		proxy.readyMu.Unlock()
	}
	ownReceipt, hasReceipt := finalRec.Receipts[requestID]
	if !hasReceipt {
		b.engineConfigMu.Lock()
		b.finishSettingsRecoveryLocked(engine, false)
		b.engineConfigMu.Unlock()
		return settingsReceipt{}, errors.New(settingsUnresolvedError)
	}
	isOwnRequest := finalRec.Snapshot.RequestID == requestID
	projected := cloneSettingsRecord(finalRec)
	projected.Snapshot = projectSettings(finalRec, launch, proxyReady, proxyPort)
	b.engineConfigMu.Lock()
	if isOwnRequest && finalRec.Snapshot.Phase == "failed" {
		b.settingsStartupPort(engine, finalRec.Previous.ProxyPort)
	}
	if launch.Engine != "" {
		if engine == "ollama" {
			b.ollamaBackendPort.Store(int32(launch.EffectivePort))
		} else if engine == "lmstudio" {
			b.lmstudioBackendPort.Store(int32(launch.EffectivePort))
		}
	}
	if retired {
		b.finishSettingsRecoveryLocked(engine, false)
	}
	if !retired && isOwnRequest && finalRec.Snapshot.Phase == "succeeded" && b.settingsRecoveryBlocked[engine] {
		b.finishSettingsRecoveryLocked(engine, true)
	}
	if !b.settingsRecoveryBlocked[engine] && isOwnRequest && finalRec.Snapshot.Phase != "applying" && proxyReady && launch.Running && launch.EffectivePort > 0 && proxyPort > 0 && launch.EffectivePort != proxyPort {
		b.setProxyLocalBackend(b.settingsProxy(engine), engine, launch.EffectivePort, true)
		if b.regCache != nil && service != "" {
			b.registerService(noderec.RegisterParams{Service: service, Port: proxyPort})
		}
	}
	b.storeCachedSettingsLocked(engine, projected)
	b.queueSettingsPublicationLocked(true)
	b.engineConfigMu.Unlock()
	return ownReceipt, nil
}

// recoverEngineSettingsOp recovers all engines at startup from a fresh journal
// read and returns the engines that remain excluded.
func (b *Broker) recoverEngineSettingsOp() []string {
	b.engineConfigMu.Lock()
	readGens := make(map[string]uint64, len(managedSettingsEngines))
	for _, engine := range managedSettingsEngines {
		readGens[engine] = b.engineSettingsGenLocked(engine)
	}
	b.engineConfigMu.Unlock()
	parent, err := b.engineSettingsJournalDir()
	var fresh map[string]*engineSettingsRecord
	if err == nil {
		fresh, err = readSettingsJournal(parent)
	}
	b.engineConfigMu.Lock()
	b.settingsRecoveryBlocked = make(map[string]bool)
	for _, engine := range managedSettingsEngines {
		record := fresh[engine]
		if err != nil || (record != nil && (record.Snapshot.Phase == "failed" || record.Snapshot.Phase == "applying")) {
			b.settingsRecoveryBlocked[engine] = true
			b.settingsAvailabilityBlockedLocked(engine)
		} else if record != nil {
			b.storeCachedSettingsIfUnchangedLocked(engine, record, readGens[engine])
		}
	}
	b.engineConfigMu.Unlock()
	if err != nil {
		return append([]string(nil), managedSettingsEngines...)
	}
	var excluded []string
	for _, engine := range managedSettingsEngines {
		if !b.recoverEngineSettingsForEngineOp(engine) {
			excluded = append(excluded, engine)
		}
	}
	return excluded
}

func (b *Broker) recoverEngineSettingsForEngineOp(engine string) bool {
	op := b.portOperation(engine)
	op.mu.Lock()
	op.active.Store(true)
	defer func() {
		defer op.mu.Unlock()
		defer op.active.Store(false)
		_ = b.finishPortOperationIfCleanOp(context.Background(), engine, portFenceTimeout)
	}()
	recovered, _ := b.recoverEngineSettingsInOperationOp(engine)
	b.engineConfigMu.Lock()
	recovered = recovered && !b.settingsRecoveryBlocked[engine]
	b.engineConfigMu.Unlock()
	return recovered
}

func (b *Broker) tryRecoverEngineSettingsForStartOp(engine string) bool {
	op := b.portOperation(engine)
	if !op.mu.TryLock() {
		return false
	}
	op.active.Store(true)
	defer func() {
		defer op.mu.Unlock()
		defer op.active.Store(false)
		_ = b.finishPortOperationIfCleanOp(context.Background(), engine, portFenceTimeout)
	}()
	recovered, _ := b.recoverEngineSettingsInOperationOp(engine)
	b.engineConfigMu.Lock()
	recovered = recovered && !b.settingsRecoveryBlocked[engine]
	b.engineConfigMu.Unlock()
	return recovered
}

// Returns (recovered, admitted). When not admitted, it writes nothing and
// performs no proxy port write; the engine stays blocked.
func (b *Broker) recoverEngineSettingsInOperationOp(engine string) (bool, bool) {
	b.settingsApplyMu.Lock()
	defer b.settingsApplyMu.Unlock()

	if proxy := b.settingsProxy(engine); proxy != nil {
		proxy.readyMu.Lock()
		retired := proxy.portWritesRetired
		proxy.readyMu.Unlock()
		if retired {
			b.engineConfigMu.Lock()
			b.finishSettingsRecoveryLocked(engine, false)
			b.engineConfigMu.Unlock()
			return false, false
		}
	}
	b.engineConfigMu.Lock()
	readGen := b.engineSettingsGenLocked(engine)
	b.engineConfigMu.Unlock()
	parent, err := b.engineSettingsJournalDir()
	var fresh map[string]*engineSettingsRecord
	if err == nil {
		fresh, err = readSettingsJournal(parent)
	}
	if err != nil {
		b.engineConfigMu.Lock()
		b.finishSettingsRecoveryLocked(engine, false)
		b.engineConfigMu.Unlock()
		return false, false
	}
	record := fresh[engine]
	if record == nil || (record.Snapshot.Phase != "failed" && record.Snapshot.Phase != "applying") {
		b.engineConfigMu.Lock()
		if record != nil {
			b.storeCachedSettingsIfUnchangedLocked(engine, record, readGen)
		}
		b.finishSettingsRecoveryLocked(engine, true)
		b.engineConfigMu.Unlock()
		return true, false
	}

	b.engineConfigMu.Lock()
	if b.settingsRecoveryBlocked == nil {
		b.settingsRecoveryBlocked = make(map[string]bool)
	}
	b.settingsRecoveryBlocked[engine] = true
	b.settingsAvailabilityBlockedLocked(engine)
	b.engineConfigMu.Unlock()

	attempt := settingsID()
	baseline := cloneSettingsRecord(record)
	ctx, cancel := context.WithTimeout(context.Background(), settings.ArbitratedOperationBudget)
	defer cancel()

	id := settingsID()
	callbackProxy := b.settingsProxy(engine)
	callbacks := &sync.WaitGroup{}
	callbackCtx, cancelCallbacks := context.WithCancel(ctx)
	defer cancelCallbacks()
	b.settingsRelayMu.Lock()
	if b.activeSettings == nil {
		b.activeSettings = make(map[string]activeSettingsOperation)
	}
	delete(b.settingsStartGrants, engine)
	b.activeSettings[id] = activeSettingsOperation{
		Engine:       engine,
		Port:         baseline.Snapshot.Settings.ProxyPort,
		PreviousPort: baseline.Previous.ProxyPort,
		Callbacks:    callbacks,
		Context:      callbackCtx,
		Proxy:        callbackProxy,
		Arbitrated:   true,
		Attempt:      attempt,
		Baseline:     baseline,
	}
	b.settingsRelayMu.Unlock()

	// E6: recovery always configures with Resume false.
	configure := settings.Configure{Engine: engine, Settings: baseline.Snapshot.Settings, OperationID: id, Resume: false}
	var launch settings.LaunchState
	_ = b.settingsWorkerCall(ctx, "engine:configure-launch", configure, &launch)

	b.settingsRelayMu.Lock()
	if cur, ok := b.activeSettings[id]; ok {
		cur.Sealed = true
		b.activeSettings[id] = cur
	}
	b.settingsRelayMu.Unlock()
	cancelCallbacks()

	joined := make(chan struct{})
	go func() { callbacks.Wait(); close(joined) }()
	joinTimer := time.NewTimer(proxyCallTimeout + portFenceTimeout)
	joinOK := true
	select {
	case <-joined:
	case <-joinTimer.C:
		joinOK = false
		if callbackProxy != nil {
			callbackProxy.retirePortWrites()
		}
	}
	joinTimer.Stop()

	b.settingsRelayMu.Lock()
	opState := b.activeSettings[id]
	delete(b.activeSettings, id)
	b.settingsRelayMu.Unlock()

	if !joinOK || !opState.Admitted || !opState.Settled {
		b.engineConfigMu.Lock()
		b.finishSettingsRecoveryLocked(engine, false)
		b.engineConfigMu.Unlock()
		return false, opState.Admitted
	}

	after, readErr := readSettingsJournal(parent)
	if readErr != nil || after[engine] == nil {
		b.engineConfigMu.Lock()
		b.finishSettingsRecoveryLocked(engine, false)
		b.engineConfigMu.Unlock()
		return false, true
	}
	finalRec := after[engine]
	recovered := false
	if baseline.Snapshot.Phase == "applying" {
		recovered = finalRec.Snapshot.Phase == "succeeded" && finalRec.Attempt == ""
	} else {
		recovered = finalRec.Snapshot.Phase == "failed" && finalRec.Snapshot.Error == settingsRestoredError && finalRec.Attempt == ""
	}
	if launch.Engine == "" {
		_ = b.settingsWorkerCall(ctx, "engine:get-launch", map[string]string{"engine": engine}, &launch)
	}
	proxyReady, proxyPort := false, 0
	if proxy := b.settingsProxy(engine); proxy != nil {
		proxyReady, proxyPort = proxy.Status()
	}
	projected := cloneSettingsRecord(finalRec)
	projected.Snapshot = projectSettings(finalRec, launch, proxyReady, proxyPort)
	b.engineConfigMu.Lock()
	b.storeCachedSettingsLocked(engine, projected)
	b.finishSettingsRecoveryLocked(engine, recovered)
	b.queueSettingsPublicationLocked(true)
	b.engineConfigMu.Unlock()
	return recovered, true
}

// prepareEngineStartOp reads the journal fresh on every call, triggers recovery
// as a separate operation when needed (never when an operation id is given), and
// grants only after a second fresh read passes. A registered user port operation
// is granted when the fresh record is clean or failed with settingsRestoredError
// and no attempt, and the engine is not blocked. Managed moves keep today's rule.
func (b *Broker) prepareEngineStartOp(ctx context.Context, engine, operationID string) (string, error) {
	b.engineConfigMu.Lock()
	if ctx.Err() != nil || !b.managedPortAuthorizedLocked(engine, operationID) {
		b.engineConfigMu.Unlock()
		return "", fmt.Errorf("%s", settingsRecoveryError)
	}
	blocked := b.settingsRecoveryBlocked[engine]
	isUserPort := operationID != "" && b.managedPortOperations[operationID].UserPort
	b.engineConfigMu.Unlock()

	if isManagedSettingsEngine(engine) {
		parent, err := b.engineSettingsJournalDir()
		var fresh map[string]*engineSettingsRecord
		if err == nil {
			fresh, err = readSettingsJournal(parent)
		}
		record := fresh[engine]
		var needsRecovery bool
		if isUserPort {
			if err != nil || blocked || (record != nil && (record.Snapshot.Phase == "applying" || (record.Snapshot.Phase == "failed" && !(record.Attempt == "" && record.Snapshot.Error == settingsRestoredError)))) {
				return "", fmt.Errorf("%s", settingsRecoveryError)
			}
		} else {
			needsRecovery = err != nil || blocked || (record != nil && (record.Snapshot.Phase == "failed" || record.Snapshot.Phase == "applying"))
		}
		var recovered bool
		if needsRecovery {
			if operationID != "" || b.portOperation(engine).active.Load() {
				return "", fmt.Errorf("%s", settingsRecoveryError)
			}
			done := make(chan bool, 1)
			go func() { done <- b.tryRecoverEngineSettingsForStartOp(engine) }()
			select {
			case recovered = <-done:
			case <-ctx.Done():
			}
			if !recovered {
				return "", fmt.Errorf("%s", settingsRecoveryError)
			}
		}
		// Second fresh read before granting.
		b.engineConfigMu.Lock()
		gen2 := b.engineSettingsGenLocked(engine)
		b.engineConfigMu.Unlock()
		fresh2, err2 := readSettingsJournal(parent)
		if err2 != nil {
			return "", fmt.Errorf("%s", settingsRecoveryError)
		}
		rec2 := fresh2[engine]
		if rec2 != nil {
			if rec2.Snapshot.Phase == "applying" {
				return "", fmt.Errorf("%s", settingsRecoveryError)
			}
			if rec2.Snapshot.Phase == "failed" && !((recovered || isUserPort) && rec2.Attempt == "" && rec2.Snapshot.Error == settingsRestoredError) {
				return "", fmt.Errorf("%s", settingsRecoveryError)
			}
			if operationID == "" {
				b.engineConfigMu.Lock()
				b.storeCachedSettingsIfUnchangedLocked(engine, rec2, gen2)
				b.engineConfigMu.Unlock()
			}
		}
	}

	b.engineConfigMu.Lock()
	if ctx.Err() != nil || b.settingsRecoveryBlocked[engine] || !b.managedPortAuthorizedLocked(engine, operationID) {
		b.engineConfigMu.Unlock()
		return "", fmt.Errorf("%s", settingsRecoveryError)
	}
	b.engineConfigMu.Unlock()

	b.settingsRelayMu.Lock()
	defer b.settingsRelayMu.Unlock()
	if b.settingsStartGrants == nil {
		b.settingsStartGrants = make(map[string]string)
	}
	if b.settingsStartGrants[engine] == "" {
		if len(b.settingsStartGrants) >= 128 {
			return "", fmt.Errorf("%s", settingsRecoveryError)
		}
		b.settingsStartGrants[engine] = settingsID()
	}
	return b.settingsStartGrants[engine], nil
}

// setPortOp seeds a missing record from observed facts, registers the active
// port operation with its target port, authorizes prepare-start via
// managedPortOperations, calls internal:set-port, fences on failed/timed-out
// calls before sealing, and joins callbacks.
//
// Ownership: a user port change (managedMove == false) acquires port-op and
// then settingsApplyMu itself (waiting only as long as ctx allows), recovers
// an applying/failed record or blocked engine first (while holding port-op,
// before acquiring settingsApplyMu), and converges the proxy on exit per J6.
// A managed move (managedMove == true) acquires neither lock because its caller
// already owns port-op.
func (b *Broker) setPortOp(ctx context.Context, engine string, port int, managedMove bool) (result json.RawMessage, retErr error) {
	parent, err := b.engineSettingsJournalDir()
	if err != nil {
		return nil, err
	}
	if !managedMove {
		op := b.portOperation(engine)
		if err := lockSettingsWithin(ctx, &op.mu); err != nil {
			return nil, err
		}
		op.active.Store(true)
		defer func() {
			defer op.mu.Unlock()
			defer op.active.Store(false)
			if err := b.finishPortOperationIfCleanOp(context.Background(), engine, portFenceTimeout); err != nil {
				retErr = fmt.Errorf("settings convergence could not be confirmed")
			}
		}()

		// Recover an applying/failed record or blocked engine before taking
		// settingsApplyMu (recoverEngineSettingsInOperationOp takes it itself).
		fresh, err := readSettingsJournal(parent)
		if err != nil {
			return nil, err
		}
		b.engineConfigMu.Lock()
		blocked := b.settingsRecoveryBlocked[engine]
		b.engineConfigMu.Unlock()
		rec := fresh[engine]
		if blocked || (rec != nil && (rec.Snapshot.Phase == "applying" || rec.Snapshot.Phase == "failed")) {
			recovered, _ := b.recoverEngineSettingsInOperationOp(engine)
			b.engineConfigMu.Lock()
			blocked = b.settingsRecoveryBlocked[engine]
			b.engineConfigMu.Unlock()
			if !recovered || blocked {
				return nil, fmt.Errorf("%s", settingsRecoveryError)
			}
			fresh, err = readSettingsJournal(parent)
			if err != nil {
				return nil, err
			}
		}

		if err := lockSettingsWithin(ctx, &b.settingsApplyMu); err != nil {
			return nil, err
		}
		defer b.settingsApplyMu.Unlock()

		if fresh[engine] == nil {
			var launch settings.LaunchState
			if err := b.settingsWorkerCall(ctx, "engine:get-launch", map[string]string{"engine": engine}, &launch); err != nil {
				return nil, err
			}
			seededRec, err := seedSettings(parent, b.nodeID, engine, settings.Config{
				ServerPort: launch.ServerPort,
				ProxyPort:  configuredProxyPort(engine),
				LaunchText: launch.LaunchText,
			})
			if err != nil {
				return nil, err
			}
			b.engineConfigMu.Lock()
			b.storeCachedSettingsLocked(engine, seededRec)
			b.engineConfigMu.Unlock()
		}
	}

	id := settingsID()
	worker := b.getEngineMgr()
	if worker == nil {
		return nil, fmt.Errorf("engine manager unavailable")
	}
	b.engineConfigMu.Lock()
	if b.managedPortOperations == nil {
		b.managedPortOperations = make(map[string]managedPortAuthorization)
	}
	b.managedPortOperations[id] = managedPortAuthorization{
		Engine:   engine,
		Worker:   worker,
		State:    b.ollamaPortReconcileStateLocked(),
		UserPort: !managedMove,
	}
	b.engineConfigMu.Unlock()
	defer func() {
		b.engineConfigMu.Lock()
		delete(b.managedPortOperations, id)
		b.engineConfigMu.Unlock()
	}()

	callbackProxy := b.settingsProxy(engine)
	callbacks := &sync.WaitGroup{}
	// Callback context must outlive the caller's context so a commit sent
	// during cancelManagedPortWrite can still land before the operation is sealed.
	callbackCtx, cancelCallbacks := context.WithCancel(context.Background())
	defer cancelCallbacks()
	b.settingsRelayMu.Lock()
	if b.activeSettings == nil {
		b.activeSettings = make(map[string]activeSettingsOperation)
	}
	b.activeSettings[id] = activeSettingsOperation{
		Engine:      engine,
		TargetPort:  port,
		ManagedMove: managedMove,
		Arbitrated:  true,
		Callbacks:   callbacks,
		Context:     callbackCtx,
		Proxy:       callbackProxy,
	}
	b.settingsRelayMu.Unlock()

	callResult, rpcErr, callErr := worker.Call(ctx, "internal:set-port", settingsJSON(struct {
		Engine      string `json:"engine"`
		Port        int    `json:"port"`
		OperationID string `json:"operationId"`
	}{engine, port, id}))

	fenceOK := true
	if callErr != nil {
		fenceOK = cancelManagedPortWrite(worker, id)
	}

	b.settingsRelayMu.Lock()
	if cur, ok := b.activeSettings[id]; ok {
		cur.Sealed = true
		b.activeSettings[id] = cur
	}
	b.settingsRelayMu.Unlock()
	cancelCallbacks()

	joined := make(chan struct{})
	go func() { callbacks.Wait(); close(joined) }()
	joinTimer := time.NewTimer(proxyCallTimeout + portFenceTimeout)
	joinOK := true
	select {
	case <-joined:
	case <-joinTimer.C:
		joinOK = false
		if callbackProxy != nil {
			callbackProxy.retirePortWrites()
		}
	}
	joinTimer.Stop()

	b.settingsRelayMu.Lock()
	opState := b.activeSettings[id]
	delete(b.activeSettings, id)
	b.settingsRelayMu.Unlock()

	if !fenceOK || !joinOK {
		b.engineConfigMu.Lock()
		b.finishSettingsRecoveryLocked(engine, false)
		b.engineConfigMu.Unlock()
		return nil, errors.New(settingsUnresolvedError)
	}

	if !managedMove && opState.Settled {
		if fresh, readErr := readSettingsJournal(parent); readErr == nil && fresh[engine] != nil {
			b.engineConfigMu.Lock()
			b.storeCachedSettingsLocked(engine, fresh[engine])
			b.queueSettingsPublicationLocked(true)
			b.engineConfigMu.Unlock()
		}
	}
	// E14: no commit after an admit is not a journal error; return the RPC result.
	if callErr != nil {
		return nil, callErr
	}
	if rpcErr != nil {
		return nil, fmt.Errorf("%s", rpcErr.Message)
	}
	return callResult, nil
}

func (b *Broker) settingsSnapshotOp(ctx context.Context, parent, engine string, fresh map[string]*engineSettingsRecord, readGen uint64) (settings.Snapshot, bool, error) {
	if !isManagedSettingsEngine(engine) {
		return settings.Snapshot{}, false, fmt.Errorf("this engine does not support settings")
	}
	var launch settings.LaunchState
	if err := b.settingsWorkerCall(ctx, "engine:get-launch", map[string]string{"engine": engine}, &launch); err != nil {
		return settings.Snapshot{}, false, err
	}
	proxyReady, proxyPort := false, 0
	if proxy := b.settingsProxy(engine); proxy != nil {
		proxyReady, proxyPort = proxy.Status()
	}
	record := fresh[engine]
	if record == nil {
		var err error
		record, err = seedSettings(parent, b.nodeID, engine, settings.Config{
			ServerPort: launch.ServerPort,
			ProxyPort:  configuredProxyPort(engine),
			LaunchText: launch.LaunchText,
		})
		if err != nil {
			return settings.Snapshot{}, false, err
		}
	}
	snapshot := projectSettings(record, launch, proxyReady, proxyPort)

	b.engineConfigMu.Lock()
	existing := b.engineSettings[engine]
	if b.engineSettingsGenLocked(engine) != readGen {
		var current settings.Snapshot
		if existing != nil {
			current = existing.Snapshot
		} else {
			current = snapshot
		}
		b.engineConfigMu.Unlock()
		return current, false, nil
	}
	var before settings.Snapshot
	if existing != nil {
		before = existing.Snapshot
	}
	if !b.storeCachedSettingsLocked(engine, record) {
		var current settings.Snapshot
		if existing != nil {
			current = existing.Snapshot
		} else {
			current = snapshot
		}
		b.engineConfigMu.Unlock()
		return current, false, nil
	}
	cached := b.engineSettings[engine]
	snapshot.Epoch = cached.Snapshot.Epoch
	snapshot.Sequence = cached.Snapshot.Sequence
	changed := !reflect.DeepEqual(before, snapshot)
	if changed {
		snapshot.Sequence++
		cached.Snapshot = snapshot
	}
	b.engineConfigMu.Unlock()
	return snapshot, changed, nil
}

func (b *Broker) getEngineSettingsOp(ctx context.Context, p settings.Request, caller string) (settings.Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, settings.CallBudget)
	defer cancel()
	b.engineConfigMu.Lock()
	if err := ctx.Err(); err != nil {
		b.engineConfigMu.Unlock()
		return settings.Snapshot{}, err
	}
	if err := b.authorizeSettingsCallerLocked(caller); err != nil {
		b.engineConfigMu.Unlock()
		return settings.Snapshot{}, err
	}
	readGen := b.engineSettingsGenLocked(p.Engine)
	b.engineConfigMu.Unlock()

	parent, err := b.engineSettingsJournalDir()
	if err != nil {
		return settings.Snapshot{}, err
	}
	fresh, err := readSettingsJournal(parent)
	if err != nil {
		return settings.Snapshot{}, err
	}
	snapshot, changed, err := b.settingsSnapshotOp(ctx, parent, p.Engine, fresh, readGen)
	if err != nil {
		return settings.Snapshot{}, err
	}
	if changed {
		b.publishSettingsSnapshot(true)
	}
	return snapshot, nil
}

func (b *Broker) refreshEngineSettingsOp(ctx context.Context) {
	if !b.waitForManagedPortOwnership(ctx) {
		return
	}
	b.runEngineRefresh(ctx, "settings", func() {
		parent, err := b.engineSettingsJournalDir()
		if err != nil {
			return
		}
		b.engineConfigMu.Lock()
		readGens := make(map[string]uint64, len(managedSettingsEngines))
		for _, engine := range managedSettingsEngines {
			readGens[engine] = b.engineSettingsGenLocked(engine)
		}
		b.engineConfigMu.Unlock()
		fresh, err := readSettingsJournal(parent)
		if err != nil {
			return
		}
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		changed := false
		for _, engine := range managedSettingsEngines {
			if _, engineChanged, err := b.settingsSnapshotOp(readCtx, parent, engine, fresh, readGens[engine]); err == nil && engineChanged {
				changed = true
			}
		}
		if changed {
			b.publishSettingsSnapshot(true)
		} else {
			b.engineConfigMu.Lock()
			worker := b.getEngineMgr()
			needProjection := worker != nil && worker != b.engineProjectionWorker && len(b.engineSettings) != 0
			if needProjection {
				b.queueSettingsPublicationLocked(false)
			}
			b.engineConfigMu.Unlock()
		}
	})
}
