// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"time"
	"unicode/utf8"

	"nvpair-shared/appdir"
	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
	"nvpair-shared/noderec"
)

const (
	settingsFailureFallback = "the settings change failed"
	settingsUnresolvedError = "The result of this settings change is not known. Reload the device before trying again."
)

// settingsSweepBudget allows up to four serial launch reads at 1.5 seconds each, plus overhead.
const settingsSweepBudget = 8 * time.Second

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

const settingsFailureLimit = 1000

func settingsSanitizeFailure(text string) string {
	if text == "" || !utf8.ValidString(text) {
		return settingsFailureFallback
	}
	if len(text) > settingsFailureLimit {
		cut := settingsFailureLimit
		for !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut]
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
	if hook == nil {
		b.settingsJournalHook.Store(nil)
		return
	}
	b.settingsJournalHook.Store(&hook)
}

func (b *Broker) callSettingsJournal(op, engine string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
	if hook := b.settingsJournalHook.Load(); hook != nil && *hook != nil {
		return (*hook)(op, engine, run)
	}
	return run()
}

func (b *Broker) engineSettingsJournalDir() (string, error) {
	path, err := b.engineSettingsPath()
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(path)
	return dir, prepareSettingsFolder(dir)
}

var (
	errSettingsFolder    = errors.New("the folder that holds the --cluster-dir folder must belong to the current user and be private (mode 0700)")
	errOwnSettingsFolder = errors.New("PAIR's data folder must belong to the current user and be private (mode 0700)")
)

// prepareSettingsFolder creates a missing journal folder and makes PAIR's own
// data folder private. The mode of any other folder is the user's choice.
func prepareSettingsFolder(dir string) error {
	own, ownErr := appdir.Dir()
	refused := errSettingsFolder
	if ownErr == nil && filepath.Clean(own) == filepath.Clean(dir) {
		refused = errOwnSettingsFolder
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		if refused == errOwnSettingsFolder {
			if folderErr := enginecoord.MakePrivate(dir); folderErr != nil {
				return settingsFolderFailure(folderErr)
			}
		}
		return refused
	}
	info, err := os.Stat(dir)
	if err != nil {
		return refused
	}
	if ownErr == nil {
		if ownInfo, err := os.Stat(own); err == nil && os.SameFile(info, ownInfo) {
			if err := enginecoord.MakePrivate(dir); err != nil {
				return settingsFolderFailure(err)
			}
			return nil
		}
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return refused
	}
	return nil
}

func settingsFolderFailure(err error) error {
	if errors.Is(err, enginecoord.ErrUnsupported) {
		return fmt.Errorf("engine settings require Apple silicon with local APFS and ownership enabled, or Linux with an EXT filesystem: %w", enginecoord.ErrUnsupported)
	}
	switch enginecoord.ClassifyUnsafe(err) {
	case enginecoord.UnsafeSymlink:
		return fmt.Errorf("PAIR’s data folder or a folder above it (including the home or configuration folder) is a symbolic link; use a real folder: %w", enginecoord.ErrUnsafe)
	case enginecoord.UnsafeDanglingLink:
		return fmt.Errorf("a symbolic link in the home or configuration folder has no target; fix the link by hand: %w", enginecoord.ErrUnsafe)
	case enginecoord.UnsafeUserDir:
		return fmt.Errorf("PAIR cannot make a folder used for other user data private; use a separate folder for PAIR: %w", enginecoord.ErrUnsafe)
	case enginecoord.UnsafePermissions:
		return fmt.Errorf("PAIR’s data folder needs private permissions (mode 0700): %w", enginecoord.ErrUnsafe)
	case enginecoord.UnsafeOwner:
		return fmt.Errorf("PAIR’s data folder must belong to the current user: %w", enginecoord.ErrUnsafe)
	default:
		return errOwnSettingsFolder
	}
}

func (b *Broker) engineSettingsGenLocked(engine string) uint64 {
	return b.engineSettingsGen[engine]
}

func canStoreCachedSettingsLocked(existing, record *engineSettingsRecord) bool {
	if record == nil {
		return false
	}
	if existing == nil {
		return true
	}
	if record.Snapshot.Revision < existing.Snapshot.Revision {
		return false
	}
	if record.Snapshot.Revision == existing.Snapshot.Revision &&
		record.Snapshot.RequestID == existing.Snapshot.RequestID &&
		record.Snapshot.Phase == "applying" &&
		existing.Snapshot.Phase != "applying" {
		return false
	}
	return true
}

// keepLaunchFacts carries the cached launch observations over a projection made
// without any launch state.
func keepLaunchFacts(dst *settings.Snapshot, cached *engineSettingsRecord) {
	if cached == nil {
		return
	}
	dst.EffectiveServerPort = cached.Snapshot.EffectiveServerPort
	dst.Running = cached.Snapshot.Running
	dst.Adopted = cached.Snapshot.Adopted
	dst.Format = cached.Snapshot.Format
}

func copyObservedFacts(dst *settings.Snapshot, src settings.Snapshot) {
	dst.EffectiveServerPort = src.EffectiveServerPort
	dst.EffectiveProxyPort = src.EffectiveProxyPort
	dst.Running = src.Running
	dst.Adopted = src.Adopted
	dst.Format = src.Format
	// An applying entry's editability does not describe a settled record.
	if src.Phase != "applying" || dst.Phase == "applying" {
		dst.Editable = src.Editable
		dst.Reason = src.Reason
	}
	if dst.Phase == "applying" {
		dst.Editable = false
		dst.Reason = "Settings are being applied."
	}
}

func sameCachedEntry(a, b *engineSettingsRecord) bool {
	if a == nil || b == nil {
		return false
	}
	if a.unobserved != b.unobserved || !sameDurableRecord(a, b) {
		return false
	}
	sa, sb := a.Snapshot, b.Snapshot
	sa.Epoch, sb.Epoch = "", ""
	sa.Sequence, sb.Sequence = 0, 0
	return reflect.DeepEqual(sa, sb)
}

// storeCachedSettingsLocked updates the display cache from a projected record
// or committed result. It preserves the local epoch and sequence, never rolls
// back to an older revision or from settled to applying at the same revision
// and request, bumps the change counter only when the entry really changes, and
// reports whether the record was accepted.
func (b *Broker) storeCachedSettingsLocked(engine string, record *engineSettingsRecord) bool {
	return b.storeSettingsEntryLocked(engine, record, false)
}

func (b *Broker) storeSettingsEntryLocked(engine string, record *engineSettingsRecord, unobserved bool) bool {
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
	if !canStoreCachedSettingsLocked(existing, record) {
		return false
	}
	copied := cloneSettingsRecord(record)
	copied.unobserved = unobserved
	copied.Snapshot.Epoch = b.engineSettingsEpoch
	if existing != nil {
		copied.Snapshot.Sequence = existing.Snapshot.Sequence
	} else {
		copied.Snapshot.Sequence = 0
	}
	if existing != nil && sameCachedEntry(existing, copied) {
		return true
	}
	b.engineSettings[engine] = copied
	if b.engineSettingsGen == nil {
		b.engineSettingsGen = make(map[string]uint64)
	}
	b.engineSettingsGen[engine]++
	return true
}

// storeCachedSettingsIfUnchangedLocked stores a fresh journal record as
// storeJournalRecordLocked does and publishes a visible change.
func (b *Broker) storeCachedSettingsIfUnchangedLocked(engine string, record *engineSettingsRecord, readGen uint64) {
	if b.storeJournalRecordLocked(engine, record, readGen) {
		b.queueSettingsPublicationLocked(true)
	}
}

// storeJournalRecordLocked stores a fresh journal record only if the engine's
// cache entry has not changed since readGen was captured, keeping the observed
// facts already in the cache. It reports whether the visible snapshot of an
// existing entry changed, which the caller must publish. A first entry has no
// observed facts and is left to the next refresh.
func (b *Broker) storeJournalRecordLocked(engine string, record *engineSettingsRecord, readGen uint64) bool {
	if b.engineSettingsGenLocked(engine) != readGen || record == nil {
		return false
	}
	existing := b.engineSettings[engine]
	unobserved := existing == nil || existing.unobserved
	copied := cloneSettingsRecord(record)
	if existing != nil {
		copyObservedFacts(&copied.Snapshot, existing.Snapshot)
	}
	return b.storeSettingsEntryLocked(engine, copied, unobserved) && !unobserved &&
		!reflect.DeepEqual(existing.Snapshot, b.engineSettings[engine].Snapshot)
}

// finishPortOperationWithin converges the proxy port on exit from an *Op
// path if and only if the engine is not blocked and the latest fresh journal
// record is missing or clean (not applying and no attempt). The port comes from
// that fresh record (ProxyPort when Explicit, else proxyStartupPort), never
// from the cache. An unreadable journal or convergence error blocks the engine
// and returns an error.
func (b *Broker) finishPortOperationWithin(ctx context.Context, engine string, fenceBudget time.Duration) error {
	b.engineConfigMu.Lock()
	blocked := b.settingsRecoveryBlocked[engine]
	b.engineConfigMu.Unlock()
	if blocked {
		return nil
	}
	parent, err := b.engineSettingsJournalDir()
	if err != nil {
		b.engineConfigMu.Lock()
		b.blockUnreadableSettingsLocked(engine)
		b.engineConfigMu.Unlock()
		return err
	}
	fresh, err := readSettingsJournal(parent)
	if err != nil {
		b.engineConfigMu.Lock()
		b.blockUnreadableSettingsLocked(engine)
		b.engineConfigMu.Unlock()
		return err
	}
	rec := fresh[engine]
	if rec != nil && (rec.Snapshot.Phase == "applying" || rec.Attempt != "") {
		return nil
	}
	port := b.proxyStartupPort(engine)
	if rec != nil && rec.Explicit {
		port = rec.Snapshot.Settings.ProxyPort
	}
	if err := b.convergeProxyPortWithin(ctx, engine, port, fenceBudget); err != nil {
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
// Only the journal's own request confirms: for an apply and for the recovery
// of an applying record, the receipt of that record's request id with the
// wanted phase and error text; for the recovery of a failed record, the same
// request id and revision as the baseline, attempt gone, and the wanted error.
func settleConfirmed(rec *engineSettingsRecord, expectedRequestID string, expectedRevision uint64, failure string, isFailedRecovery bool) bool {
	if rec == nil || rec.Attempt != "" {
		return false
	}
	if expectedRequestID == "" || rec.Snapshot.RequestID != expectedRequestID || rec.Snapshot.Revision != expectedRevision {
		return false
	}
	if isFailedRecovery {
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
	receipt, ok := rec.Receipts[rec.Snapshot.RequestID]
	return ok && receipt.Phase == wantPhase && rec.Snapshot.Phase == wantPhase && rec.Snapshot.Error == failure
}

// handleSettingsRelayOp answers admit-attempt and settle-attempt. It never
// takes port-op, settingsApplyMu, or engineConfigMu, and never holds
// settingsRelayMu during journal work.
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
	settingsReqID := operation.SettingsRequestID
	settingsRev := operation.SettingsRevision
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
		if attempt == "" || admitted || settled {
			return fmt.Errorf("settings operation cannot be admitted")
		}
	case "settle-attempt":
		if attempt == "" || !admitted || settled {
			return fmt.Errorf("settings operation cannot be settled")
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
		// Mark admitted before the reply goes out. If the operation was sealed
		// or its context ended while the journal was written, keep Admitted set
		// (the journal carries the attempt) and answer with an error so the
		// manager starts nothing.
		var postErr error
		b.settingsRelayMu.Lock()
		if cur, active := b.activeSettings[reqID]; active {
			cur.Admitted = true
			b.activeSettings[reqID] = cur
			if cur.Sealed || !cur.Arbitrated || cur.Engine != engine {
				postErr = fmt.Errorf("settings operation is no longer active")
			}
		} else {
			postErr = fmt.Errorf("settings operation is no longer active")
		}
		b.settingsRelayMu.Unlock()
		if postErr != nil {
			return postErr
		}
		if opCtx != nil && opCtx.Err() != nil {
			return opCtx.Err()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil

	case "settle-attempt":
		failure := ""
		if relay.Failure != "" {
			failure = settingsSanitizeFailure(relay.Failure)
		}
		isFailedRecovery := baseline != nil && baseline.Snapshot.Phase == "failed"
		expectedReqID, expectedRev := settingsReqID, settingsRev
		if baseline != nil {
			expectedReqID = baseline.Snapshot.RequestID
			expectedRev = baseline.Snapshot.Revision
		}
		_, txErr := b.callSettingsJournal("settle", engine, func() (*engineSettingsRecord, error) {
			return settleAttempt(parent, engine, attempt, failure)
		})
		if errors.Is(txErr, enginecoord.ErrUncertain) {
			fresh, readErr := readSettingsJournal(parent)
			if readErr == nil && settleConfirmed(fresh[engine], expectedReqID, expectedRev, failure, isFailedRecovery) {
				txErr = nil
			}
		}
		if txErr != nil {
			return txErr
		}
		// Mark settled before the reply goes out.
		b.settingsRelayMu.Lock()
		if cur, active := b.activeSettings[reqID]; active {
			cur.Settled, cur.SettleFailed = true, failure != ""
			b.activeSettings[reqID] = cur
		}
		b.settingsRelayMu.Unlock()
		return nil
	}
	return fmt.Errorf("unsupported settings relay method")
}

// applyEngineSettings is the journal-arbitrated apply entry point (E12).
func (b *Broker) applyEngineSettings(ctx context.Context, p settings.Request, caller string) (settingsReceipt, error) {
	b.settingsChanges.Add(1)
	defer b.settingsChanges.Add(-1)
	return b.applyEngineSettingsWithinBudget(ctx, p, caller, settingsApplyTiming{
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

// checkSettingsCandidate previews p against the observed engine and a fresh
// journal. It writes nothing.
func (b *Broker) checkSettingsCandidate(ctx context.Context, p settings.Request, current settings.Snapshot, fresh map[string]*engineSettingsRecord) (settings.Preview, error) {
	var preview settings.Preview
	if err := b.settingsWorkerCall(ctx, "engine:preview-launch", p, &preview); err != nil {
		return preview, err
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
		if err := b.validateSettingsPortsFresh(ctx, p.Engine, preview.Settings, current, fresh, preview.Restart); err != nil {
			preview.Errors["ports"] = err.Error()
		}
	}
	return preview, nil
}

const settingsRevisionChanged = "settings changed on this device; reload before applying"

func (b *Broker) previewEngineSettings(ctx context.Context, p settings.Request, caller string) (settings.Preview, error) {
	if !b.portMigrationOver(p.Engine) || b.liveManagedMove(p.Engine) {
		return settings.Preview{}, errors.New(portSetupInProgress)
	}
	if p.ExpectedRevision == 0 {
		return settings.Preview{}, errors.New(settingsRevisionChanged)
	}
	ctx, cancel := context.WithTimeout(ctx, settings.CallBudget)
	defer cancel()
	b.engineConfigMu.Lock()
	err := ctx.Err()
	if err == nil {
		err = b.authorizeSettingsCallerLocked(caller)
	}
	b.engineConfigMu.Unlock()
	if err != nil {
		return settings.Preview{}, err
	}
	if !isManagedSettingsEngine(p.Engine) {
		return settings.Preview{}, fmt.Errorf("this engine does not support settings")
	}
	parent, err := b.engineSettingsJournalDir()
	if err != nil {
		return settings.Preview{}, err
	}
	fresh, err := readSettingsJournal(parent)
	if err != nil {
		return settings.Preview{}, err
	}
	if record := fresh[p.Engine]; b.liveManagedMove(p.Engine) || record != nil && record.Managed != nil {
		return settings.Preview{}, errors.New(portSetupInProgress)
	}
	var launch settings.LaunchState
	if err := b.settingsWorkerCall(ctx, "engine:get-launch", map[string]string{"engine": p.Engine}, &launch); err != nil {
		return settings.Preview{}, err
	}
	proxyReady, proxyPort := false, 0
	if proxy := b.settingsProxy(p.Engine); proxy != nil {
		proxyReady, proxyPort = proxy.Status()
	}
	record := fresh[p.Engine]
	if record == nil {
		record = &engineSettingsRecord{Snapshot: settings.Snapshot{NodeID: b.nodeID, Engine: p.Engine, Revision: 1, AppliedRevision: 1, Phase: "idle",
			Settings: settings.Config{ServerPort: launch.ServerPort, ProxyPort: configuredProxyPort(p.Engine), LaunchText: launch.LaunchText}}}
	}
	current := projectSettings(record, launch, proxyReady, proxyPort)
	if current.Revision != p.ExpectedRevision {
		return settings.Preview{}, errors.New(settingsRevisionChanged)
	}
	return b.checkSettingsCandidate(ctx, p, current, fresh)
}

func (b *Broker) applyEngineSettingsWithinBudget(ctx context.Context, p settings.Request, caller string, timing settingsApplyTiming) (receipt settingsReceipt, resultErr error) {
	if !b.portMigrationOver(p.Engine) || b.liveManagedMove(p.Engine) {
		return settingsReceipt{}, errors.New(portSetupInProgress)
	}
	if p.ExpectedRevision == 0 {
		return settingsReceipt{}, errors.New(settingsRevisionChanged)
	}
	deadline := time.Now().Add(timing.total)
	admissionCtx, cancel := context.WithDeadline(ctx, deadline.Add(-timing.execution-timing.cleanup))
	defer cancel()
	if p.Engine == "ollama" && b.ollamaMoveIsPending() {
		return settingsReceipt{}, errors.New(ollamaPendingRefusal)
	}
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
		if err := b.finishPortOperationWithin(convergenceCtx, p.Engine, fenceBudget); err != nil && resultErr == nil {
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
	if record := fresh[p.Engine]; b.liveManagedMove(p.Engine) || record != nil && record.Managed != nil {
		journalAdmitted = false // leave proxy convergence to managed recovery
		return settingsReceipt{}, errors.New(portSetupInProgress)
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

	// A change saved now would hold the port PAIR is about to move away from.
	if p.Engine == "ollama" && b.ollamaMoveIsPending() {
		return settingsReceipt{}, errors.New(ollamaPendingRefusal)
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
	first := record == nil
	if first {
		record = firstSettingsRecord(b.nodeID, p.Engine, settings.Config{
			ServerPort: launch.ServerPort,
			ProxyPort:  configuredProxyPort(p.Engine),
			LaunchText: launch.LaunchText,
		})
		fresh[p.Engine] = record
	}
	current := projectSettings(record, launch, proxyReady, proxyPort)
	if current.Revision != p.ExpectedRevision {
		return settingsReceipt{}, errors.New(settingsRevisionChanged)
	}
	preview, err := b.checkSettingsCandidate(admissionCtx, p, current, fresh)
	if err != nil {
		return settingsReceipt{}, err
	}
	if err := preview.ValidationError(); err != nil {
		return settingsReceipt{}, err
	}

	// A refused candidate saves no first record.
	if first {
		seeded, err := seedSettings(parent, b.nodeID, p.Engine, current.Settings)
		if err != nil {
			return settingsReceipt{}, err
		}
		if seeded == nil || seeded.Snapshot.Settings != current.Settings {
			return settingsReceipt{}, errSettingsConflict
		}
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
	proxy := b.settingsProxy(engine)
	var withdrawal uint64
	if proxy != nil {
		withdrawal = proxy.backendSeq.Add(1)
	}
	b.engineConfigMu.Unlock()
	if proxy != nil {
		b.pushProxyLocalBackend(proxy, engine, observedServerPort, false, withdrawal)
	}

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
		Engine:            engine,
		Port:              accepted.Snapshot.Settings.ProxyPort,
		PreviousPort:      accepted.Previous.ProxyPort,
		Callbacks:         callbacks,
		Context:           callbackCtx,
		Proxy:             callbackProxy,
		Arbitrated:        true,
		Attempt:           attempt,
		SettingsRequestID: requestID,
		SettingsRevision:  accepted.Snapshot.Revision,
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
			if readErr == nil && settleConfirmed(fresh[engine], requestID, accepted.Snapshot.Revision, failure, false) {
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
	if launch.Engine == "" {
		keepLaunchFacts(&projected.Snapshot, b.engineSettings[engine])
	}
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
	pushBackend := false
	if !b.engineSettingsBlockedLocked(engine) && isOwnRequest && finalRec.Snapshot.Phase != "applying" && proxyReady && launch.Running && launch.EffectivePort > 0 && proxyPort > 0 && launch.EffectivePort != proxyPort {
		pushBackend = true
		if b.regCache != nil && service != "" {
			b.registerService(noderec.RegisterParams{Service: service, Port: proxyPort})
		}
	}
	b.storeCachedSettingsLocked(engine, projected)
	b.queueSettingsPublicationLocked(true)
	pushProxy := b.settingsProxy(engine)
	var seq uint64
	if pushBackend && pushProxy != nil {
		seq = pushProxy.backendSeq.Add(1)
	}
	b.engineConfigMu.Unlock()
	if pushBackend && pushProxy != nil {
		b.beforeBackendPush(true)
		b.pushProxyLocalBackend(pushProxy, engine, launch.EffectivePort, true, seq)
	}
	return ownReceipt, nil
}

// recoverEngineSettings recovers all engines at startup from a fresh journal
// read and returns the engines that remain excluded.
func (b *Broker) recoverEngineSettings() []string {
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
	if b.settingsRecoveryBlocked == nil {
		b.settingsRecoveryBlocked = make(map[string]bool)
	}
	changed := false
	for _, engine := range managedSettingsEngines {
		record := fresh[engine]
		if b.liveManagedMove(engine) {
			continue
		}
		if err != nil {
			b.blockUnreadableSettingsLocked(engine)
		} else if record != nil && record.Managed != nil {
			b.blockManagedJournalLocked(engine)
		} else if record != nil && (record.Snapshot.Phase == "failed" || record.Snapshot.Phase == "applying") {
			b.settingsRecoveryBlocked[engine] = true
			b.withdrawAvailabilityLocked(engine)
		} else if record != nil {
			changed = b.storeJournalRecordLocked(engine, record, readGens[engine]) || changed
		}
	}
	if changed {
		b.queueSettingsPublicationLocked(true)
	}
	b.engineConfigMu.Unlock()
	if err != nil {
		return append([]string(nil), managedSettingsEngines...)
	}
	var excluded []string
	for _, engine := range managedSettingsEngines {
		if !b.recoverEngineSettingsForEngine(engine) {
			excluded = append(excluded, engine)
		}
	}
	return excluded
}

func (b *Broker) recoverEngineSettingsForEngine(engine string) (recovered bool) {
	if managed, recovered := b.recoverManagedJournal(context.Background(), engine); managed {
		return recovered
	}
	op := b.portOperation(engine)
	op.mu.Lock()
	op.active.Store(true)
	defer func() {
		defer op.mu.Unlock()
		defer op.active.Store(false)
		err := b.finishPortOperationWithin(context.Background(), engine, portFenceTimeout)
		b.engineConfigMu.Lock()
		recovered = recovered && err == nil && !b.engineSettingsBlockedLocked(engine)
		b.engineConfigMu.Unlock()
	}()
	recovered, _ = b.recoverEngineSettingsInOperation(engine)
	return recovered
}

func (b *Broker) tryRecoverEngineSettingsForStart(engine string) (recovered bool) {
	if managed, recovered := b.recoverManagedJournal(context.Background(), engine); managed {
		return recovered
	}
	op := b.portOperation(engine)
	if !op.mu.TryLock() {
		return false
	}
	op.active.Store(true)
	defer func() {
		defer op.mu.Unlock()
		defer op.active.Store(false)
		err := b.finishPortOperationWithin(context.Background(), engine, portFenceTimeout)
		b.engineConfigMu.Lock()
		recovered = recovered && err == nil && !b.engineSettingsBlockedLocked(engine)
		b.engineConfigMu.Unlock()
	}()
	recovered, _ = b.recoverEngineSettingsInOperation(engine)
	return recovered
}

// A managed handoff already transferred the block to configure recovery.
// Wait for this engine's port operation rather than dropping the handoff.
func (b *Broker) recoverEngineSettingsWithin(ctx context.Context, engine string) bool {
	op := b.portOperation(engine)
	if err := lockSettingsWithin(ctx, &op.mu); err != nil {
		return false
	}
	op.active.Store(true)
	defer op.mu.Unlock()
	defer op.active.Store(false)

	recovered, _ := b.recoverEngineSettingsInOperationContext(ctx, engine)
	err := b.finishPortOperationWithin(ctx, engine, portFenceTimeout)
	b.engineConfigMu.Lock()
	defer b.engineConfigMu.Unlock()
	return recovered && err == nil && !b.engineSettingsBlockedLocked(engine)
}

func (b *Broker) recoverEngineSettingsInOperation(engine string) (bool, bool) {
	return b.recoverEngineSettingsInOperationContext(context.Background(), engine)
}

// Returns (recovered, admitted). When not admitted, it writes nothing and
// performs no proxy port write; the engine stays blocked.
func (b *Broker) recoverEngineSettingsInOperationContext(ctx context.Context, engine string) (bool, bool) {
	if err := lockSettingsWithin(ctx, &b.settingsApplyMu); err != nil {
		return false, false
	}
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
	if b.liveManagedMove(engine) {
		return false, false
	}
	parent, err := b.engineSettingsJournalDir()
	var fresh map[string]*engineSettingsRecord
	if err == nil {
		fresh, err = readSettingsJournal(parent)
	}
	if b.liveManagedMove(engine) {
		return false, false
	}
	if err != nil {
		b.engineConfigMu.Lock()
		b.blockUnreadableSettingsLocked(engine)
		b.engineConfigMu.Unlock()
		return false, false
	}
	record := fresh[engine]
	if record != nil && record.Managed != nil {
		// Another process began after the caller's read. Never route this
		// record into configure recovery, even on this fresh-read path.
		b.engineConfigMu.Lock()
		b.blockManagedJournalLocked(engine)
		b.engineConfigMu.Unlock()
		b.wakeEngineRefresh("")
		return false, false
	}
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
	delete(b.settingsReadBlocked, engine)
	b.settingsRecoveryBlocked[engine] = true
	withdrawn := b.withdrawAvailabilityLocked(engine)
	b.engineConfigMu.Unlock()
	// Stop local routing before the engine is reconfigured. Queued pushes to a
	// hung proxy can take longer than one call, so the wait has its own limit.
	if withdrawn != nil {
		select {
		case <-withdrawn:
		case <-time.After(proxyCallTimeout):
		}
	}

	attempt := settingsID()
	baseline := cloneSettingsRecord(record)
	ctx, cancel := context.WithTimeout(ctx, settings.ArbitratedOperationBudget)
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
	// A rolled-back configure settles with the same text a finished recovery
	// stores, so only the manager's own report tells them apart.
	finalRec := after[engine]
	recovered := false
	if baseline.Snapshot.Phase == "applying" {
		recovered = finalRec.Snapshot.Phase == "succeeded" && finalRec.Attempt == ""
	} else {
		recovered = !opState.SettleFailed && finalRec.Snapshot.Phase == "failed" && finalRec.Snapshot.Error == settingsRestoredError && finalRec.Attempt == ""
	}
	if launch.Engine == "" {
		_ = b.settingsWorkerCall(ctx, "engine:get-launch", map[string]string{"engine": engine}, &launch)
	}
	proxyReady, proxyPort, retired := false, 0, false
	if proxy := b.settingsProxy(engine); proxy != nil {
		proxyReady, proxyPort = proxy.Status()
		proxy.readyMu.Lock()
		retired = proxy.portWritesRetired
		proxy.readyMu.Unlock()
	}
	if retired {
		recovered = false
	}
	projected := cloneSettingsRecord(finalRec)
	projected.Snapshot = projectSettings(finalRec, launch, proxyReady, proxyPort)
	b.engineConfigMu.Lock()
	if launch.Engine == "" {
		keepLaunchFacts(&projected.Snapshot, b.engineSettings[engine])
	}
	b.storeCachedSettingsLocked(engine, projected)
	b.finishSettingsRecoveryLocked(engine, recovered)
	b.queueSettingsPublicationLocked(true)
	b.engineConfigMu.Unlock()
	return recovered, true
}

// prepareEngineStart serves ordinary starts only. It reads the journal fresh,
// runs any needed recovery separately, and grants only after a second read.
func (b *Broker) prepareEngineStart(ctx context.Context, engine, operationID string) (string, error) {
	if operationID != "" || b.liveManagedMove(engine) {
		return "", errors.New(settingsRecoveryError) // journaled moves use authorize-start only
	}
	b.engineConfigMu.Lock()
	if ctx.Err() != nil {
		b.engineConfigMu.Unlock()
		return "", fmt.Errorf("%s", settingsRecoveryError)
	}
	blocked := b.engineSettingsBlockedLocked(engine)
	b.engineConfigMu.Unlock()

	if isManagedSettingsEngine(engine) {
		parent, err := b.engineSettingsJournalDir()
		var fresh map[string]*engineSettingsRecord
		if err == nil {
			fresh, err = readSettingsJournal(parent)
		}
		record := fresh[engine]
		if b.liveManagedMove(engine) {
			return "", errors.New(settingsRecoveryError)
		}
		needsRecovery := err != nil || blocked || (record != nil && (record.Snapshot.Phase == "failed" || record.Snapshot.Phase == "applying"))
		var recovered bool
		if needsRecovery {
			if b.portOperation(engine).active.Load() && (record == nil || record.Managed == nil) {
				return "", fmt.Errorf("%s", settingsRecoveryError)
			}
			done := make(chan bool, 1)
			go func() {
				if record != nil && record.Managed != nil {
					if handled, recovered := b.recoverManagedJournal(ctx, engine); handled {
						done <- recovered
						return
					}
				}
				done <- b.tryRecoverEngineSettingsForStart(engine)
			}()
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
			if rec2.Snapshot.Phase == "failed" && !(recovered && rec2.Attempt == "" && rec2.Snapshot.Error == settingsRestoredError) {
				return "", fmt.Errorf("%s", settingsRecoveryError)
			}
			b.engineConfigMu.Lock()
			b.storeCachedSettingsIfUnchangedLocked(engine, rec2, gen2)
			b.engineConfigMu.Unlock()
		}
	}

	b.engineConfigMu.Lock()
	if ctx.Err() != nil || b.engineSettingsBlockedLocked(engine) {
		b.engineConfigMu.Unlock()
		return "", fmt.Errorf("%s", settingsRecoveryError)
	}
	defer b.engineConfigMu.Unlock()

	// Publish the grant before a concurrent block can revoke it.
	b.settingsRelayMu.Lock()
	defer b.settingsRelayMu.Unlock()
	if b.liveManagedMoveLocked(engine) {
		return "", errors.New(settingsRecoveryError)
	}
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

func (b *Broker) settingsSnapshotOp(ctx context.Context, parent, engine string, fresh map[string]*engineSettingsRecord, readGen uint64) (settings.Snapshot, bool, error) {
	if !isManagedSettingsEngine(engine) {
		return settings.Snapshot{}, false, fmt.Errorf("this engine does not support settings")
	}
	// Decided before the port is read: a move may finish in between.
	savesFirst := b.portMigrationOver(engine)
	var launch settings.LaunchState
	if err := b.settingsWorkerCall(ctx, "engine:get-launch", map[string]string{"engine": engine}, &launch); err != nil {
		return settings.Snapshot{}, false, err
	}
	proxyReady, proxyPort := false, 0
	if proxy := b.settingsProxy(engine); proxy != nil {
		proxyReady, proxyPort = proxy.Status()
	}
	record := fresh[engine]
	provisional := record == nil && !savesFirst && (engine == "ollama" || engine == "lmstudio")
	if record == nil {
		config := settings.Config{
			ServerPort: launch.ServerPort,
			ProxyPort:  configuredProxyPort(engine),
			LaunchText: launch.LaunchText,
		}
		if savesFirst {
			var err error
			if record, err = seedSettings(parent, b.nodeID, engine, config); err != nil {
				return settings.Snapshot{}, false, err
			}
		} else {
			record = firstSettingsRecord(b.nodeID, engine, config)
		}
	}
	projected := cloneSettingsRecord(record)
	projected.unobserved = false
	projected.Snapshot = projectSettings(record, launch, proxyReady, proxyPort)
	if provisional {
		projected.Snapshot.Revision, projected.Snapshot.AppliedRevision = 0, 0
	}
	if !savesFirst || record.Managed != nil {
		projected.Snapshot.Editable = false
		projected.Snapshot.Reason = portSetupInProgress
	}

	b.engineConfigMu.Lock()
	existing := b.engineSettings[engine]
	if b.engineSettingsGenLocked(engine) != readGen {
		var current settings.Snapshot
		if existing != nil {
			current = existing.Snapshot
		} else {
			current = projected.Snapshot
		}
		b.engineConfigMu.Unlock()
		return current, false, nil
	}
	if !canStoreCachedSettingsLocked(existing, projected) {
		var current settings.Snapshot
		if existing != nil {
			current = existing.Snapshot
		} else {
			current = projected.Snapshot
		}
		b.engineConfigMu.Unlock()
		return current, false, nil
	}
	if b.engineSettings == nil {
		b.engineSettings = make(map[string]*engineSettingsRecord)
	}
	if b.engineSettingsEpoch == "" {
		b.engineSettingsEpoch = settingsID()
	}
	var before settings.Snapshot
	if existing != nil {
		before = existing.Snapshot
	}
	projected.Snapshot.Epoch = b.engineSettingsEpoch
	if existing != nil {
		projected.Snapshot.Sequence = existing.Snapshot.Sequence
	} else {
		projected.Snapshot.Sequence = 0
	}
	// Sequence zero was never published, even if the facts add nothing to it.
	changed := existing == nil || before.Sequence == 0 || !reflect.DeepEqual(before, projected.Snapshot)
	if changed {
		projected.Snapshot.Sequence++
	}
	if existing == nil || !sameCachedEntry(existing, projected) {
		b.engineSettings[engine] = projected
		if b.engineSettingsGen == nil {
			b.engineSettingsGen = make(map[string]uint64)
		}
		b.engineSettingsGen[engine]++
	}
	snapshot := projected.Snapshot
	b.engineConfigMu.Unlock()
	return snapshot, changed, nil
}

func (b *Broker) getEngineSettings(ctx context.Context, p settings.Request, caller string) (settings.Snapshot, error) {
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

func (b *Broker) refreshEngineSettings(ctx context.Context) {
	// Neither migration waits for the other engine or its proxy gate.
	// Serve joins this owner, which in turn joins both canceled checks.
	var migrations sync.WaitGroup
	defer migrations.Wait()
	for _, engine := range []string{"ollama", "lmstudio"} {
		migrations.Go(func() {
			b.runEngineRefresh(ctx, engine+"-migration", func() { b.checkSavedPort(ctx, engine) })
		})
	}
	if !b.waitForManagedPortOwnership(ctx) {
		return
	}
	b.runEngineRefresh(ctx, "settings", func() {
		readCtx, cancel := context.WithTimeout(ctx, settingsSweepBudget)
		defer cancel()
		changed, read := b.refreshSettingsSnapshots(readCtx, managedSettingsEngines)
		if read {
			b.recoverReadBlockedEngines()
		}
		if !read || changed {
			return
		}
		b.engineConfigMu.Lock()
		worker := b.getEngineMgr()
		if worker != nil && worker != b.engineProjectionWorker && len(b.engineSettings) != 0 {
			b.queueSettingsPublicationLocked(false)
		}
		b.engineConfigMu.Unlock()
	})
}

// refreshSettingsSnapshots projects the observed state of the engines over a
// fresh journal read and publishes changes. Observations are never saved.
func (b *Broker) refreshSettingsSnapshots(ctx context.Context, engines []string) (changed, read bool) {
	b.engineConfigMu.Lock()
	readGens := make(map[string]uint64, len(engines))
	for _, engine := range engines {
		readGens[engine] = b.engineSettingsGenLocked(engine)
	}
	b.engineConfigMu.Unlock()
	parent, err := b.engineSettingsJournalDir()
	if err != nil {
		return false, false
	}
	fresh, err := readSettingsJournal(parent)
	if err != nil {
		return false, false
	}
	for _, engine := range engines {
		if _, engineChanged, err := b.settingsSnapshotOp(ctx, parent, engine, fresh, readGens[engine]); err == nil && engineChanged {
			changed = true
		}
	}
	if changed {
		b.publishSettingsSnapshot(true)
	}
	return changed, true
}

// refreshCachedSettings refreshes what a client already sees after a lifecycle
// or port call. It takes no broker lock across the manager call.
func (b *Broker) refreshCachedSettings() {
	b.engineConfigMu.Lock()
	var engines []string
	for _, engine := range managedSettingsEngines {
		if b.engineSettings[engine] != nil {
			engines = append(engines, engine)
		}
	}
	b.engineConfigMu.Unlock()
	if len(engines) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), settingsSweepBudget)
	defer cancel()
	b.refreshSettingsSnapshots(ctx, engines)
}
