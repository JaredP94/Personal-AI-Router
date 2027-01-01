// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	settings "nvpair-shared/enginesettings"
)

var winEnvRe = regexp.MustCompile(`%([^%]+)%`)

// engineResponseHeaderTimeout bounds how long a loopback action, download or
// probe waits for response headers before treating the engine as hung. It is
// also the default for an HTTP action that declares no timeout_s.
const engineResponseHeaderTimeout = 30 * time.Second
const defaultEngineActionTimeout = 30 * time.Minute

// EngineStatus is the snapshot returned by engine:status and
// engine:get-installed.
type EngineStatus struct {
	Engine         string       `json:"engine"`
	DisplayName    string       `json:"display_name"`
	Installed      bool         `json:"installed"`
	Running        bool         `json:"running"`
	Healthy        bool         `json:"healthy"`
	Port           int          `json:"port,omitempty"`
	Capabilities   Capabilities `json:"capabilities"`
	Blocked        bool         `json:"blocked,omitempty"`
	BlockReason    string       `json:"block_reason,omitempty"`
	RecoveryAction string       `json:"recovery_action,omitempty"`
}

// engineState is the per-engine runtime state.
type engineState struct {
	inspection     *inspectionSource
	inspectionBit  inspectionMask
	inventory      *modelInventoryCache // invalidate before model readers can skip this operation
	manifest       *Manifest
	plat           *Platform
	logs           *logBuffer
	installDir     string
	llamaCacheBusy bool // reservation only; no mutex held across I/O
	// modelsDir is the resolved {models_dir}: the engine's model store, which no
	// removal this service performs may delete. Empty when the manifest declares
	// none, in which case uninstall has nothing to preserve.
	modelsDir string

	// opMu serializes lifecycle operations. Passive status probes never take
	// it; lockOperation invalidates their observations before state can change.
	// Lock order is opMu → mu; background health only takes mu.
	opMu sync.Mutex

	mu sync.Mutex
	// revision changes at both ends of a lifecycle operation and on passive
	// state changes. A probe may only commit against its captured revision.
	revision   uint64
	opDone     chan struct{}
	statusRuns map[statusProbeKey]*statusProbeRun
	installed  bool
	running    bool
	healthy    bool
	stopping   bool
	adopted    bool  // started externally; we can't stop it
	gen        int64 // bumped each start; gates stale health loops
	port       int
	bind       string // effective address of the last PAIR-owned launch
	binPath    string
	proc       *managedProc
	healthStop context.CancelFunc
	// startCancel lets StopAll unblock doStart before waiting on opMu.
	startCancel context.CancelFunc
	// Observed load arguments are advisory, never evidence of instance ownership.
	// Cleared on disappearance/engine stop; protected by mu.
	loadModels map[string]lmsLoadedModel
	// Session-local restoration intent survives HTTP-server stop, unlike the
	// instance observations. Restoring never unloads a resident instance.
	restoreModels map[string]bool
	// refusal is the readiness request a shared listener last refused this
	// engine, or nil. Written only by a passive status commit; protected by
	// mu. See identifyListener.
	refusal *declinedProbe
}

// platformSnapshot copies the mutable platform under mu; callers must release
// mu before invoking it, and perform probes/I/O only after it returns.
// A shallow copy is safe: Detect/DetectRequires, Install/Uninstall, and Runtime's
// slices, maps and pointers (including Ready, Health, Stop and EditableLaunch)
// are immutable after publication. Settings replace LaunchArgs/LaunchEnv or the
// whole Runtime, never their referents; SetPort only replaces Runtime.Port.
// installDir (like modelsDir) is fixed when state is created; include it so
// consumers resolve paths from the same configuration snapshot.
func (st *engineState) platformSnapshot() (Platform, string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return *st.plat, st.installDir
}

func (st *engineState) isRunning() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.running
}

// lockOperation marks the entire serialized operation, including external I/O.
func (st *engineState) lockOperation() {
	st.opMu.Lock()
	st.beginOperation(true)
}

// beginOperation marks a successfully acquired opMu, including when acquired
// through the cancellable LM Studio path. Preserve each caller's inventory policy.
func (st *engineState) beginOperation(invalidateInventory bool) {
	st.mu.Lock()
	if invalidateInventory {
		st.inventory.invalidate()
	}
	st.opDone = make(chan struct{})
	st.revision++
	wake := st.inspection.commit(st.inspectionBit, inspectionOperationStarted)
	st.mu.Unlock()
	if wake {
		st.inspection.kick()
	}
}

func (st *engineState) unlockOperation() {
	st.mu.Lock()
	st.revision++
	close(st.opDone)
	st.opDone = nil
	wake := st.inspection.commit(st.inspectionBit, inspectionOperationEnded)
	st.mu.Unlock()
	st.opMu.Unlock()
	if wake {
		st.inspection.kick()
	}
}

// Executor owns engine lifecycle for every engine known on this host.
// Methods are synchronous and safe for concurrent use; the JSON-RPC
// layer runs the long ones (install, start) in goroutines so the read
// loop stays responsive.
type Executor struct {
	inspection     *inspectionSource
	inventory      modelInventoryCache
	llamaHub       *llamaHub
	llamaFreeSpace func(*os.File) (uint64, error)
	llamaCommit    func(*os.File, string, string) error
	loadProfilesMu sync.Mutex // disk state only; never held across engine calls or notifications
	settingsHub    settings.Hub
	settingsParent func(context.Context, string, settings.Request, string) (json.RawMessage, error)
	// appUpdateParent asks the broker whether to accept a peer's app update request.
	appUpdateParent func(ctx context.Context, requestID, version, caller string) (json.RawMessage, error)
	activity        atomic.Int32 // installs, uninstalls, downloads and deletes in progress
	reg             *Registry
	tools           toolEnv
	toolInstallMu   sync.Mutex // serialize tool installs and recheck detection after waiting
	reporter        *Reporter
	emit            func(method string, params any)
	client          *http.Client
	// actionClients caches one client per non-default response-header
	// timeout an action declares in timeout_s, so a manifest value is
	// honored without building a client per call.
	actionClientsMu sync.Mutex
	actionClients   map[time.Duration]*http.Client
	// progress fans install/pull progress to transient subscribers (the ec
	// streaming handlers) in addition to the local engine:install-progress
	// notification path. See progress.go.
	pullMu   sync.Mutex
	pulls    map[string]*activePull
	progress *progressHub
	baseDir  string // user-scoped install base
	// overrideDir is the per-user manifest-override directory (the same
	// engines/ dir buildRegistry overlays). engine:set-port persists the
	// chosen port here as a manifest override. Empty disables persistence.
	overrideDir string
	// detectTimeout bounds the post-install/uninstall detect poll
	// (installers finish their file work asynchronously). Overridable.
	detectTimeout time.Duration
	// actionTimeout bounds a single engine:action call (HTTP or CLI) so a
	// hung engine can't park the goroutine or starve the caller forever.
	actionTimeout time.Duration
	// engineNativeTimeout bounds one fetch of the engine's own admin API
	// (enginenative.go), so a slow engine can't hold the em surface open.
	// Overridable.
	engineNativeTimeout time.Duration
	// loadedPollInterval is the cadence of the loaded-model watcher
	// (loadedwatch.go), which polls each running engine's resident set and emits
	// engine:models-changed on change. 0 disables it. Overridable via
	// --loaded-poll-interval.
	loadedPollInterval time.Duration
	// loadedPoke lets an explicit action (load/unload/pull/…) request an
	// immediate out-of-cycle loaded-set check instead of waiting for the next
	// tick. Buffered depth 1: a coalesced signal is enough.
	loadedPoke chan struct{}

	reservedPort atomic.Int32
	// StopAll is terminal for an Executor; the gate closes its start/snapshot race.
	shuttingDown atomic.Bool
	// All shutdown entry points join one concurrent sweep. Only actionable
	// process/command stop failures are retained for a later retry.
	stopAllOnce sync.Once
	retryMu     sync.Mutex
	failedStops []string
	mu          sync.Mutex
	engines     map[string]*engineState

	// clock is time.Now outside tests.
	clock func() time.Time
}

func NewExecutor(reg *Registry, reporter *Reporter, emit func(string, any), baseDir string) *Executor {
	e := &Executor{
		inspection:          newInspectionSource(),
		llamaHub:            newLlamaHub(),
		llamaFreeSpace:      llamaCacheFree,
		llamaCommit:         llamaCacheCommit,
		reg:                 reg,
		tools:               defaultToolEnv(),
		reporter:            reporter,
		emit:                emit,
		client:              newEngineHTTPClient(engineResponseHeaderTimeout),
		actionClients:       make(map[time.Duration]*http.Client),
		progress:            newProgressHub(),
		baseDir:             baseDir,
		detectTimeout:       30 * time.Second,
		actionTimeout:       defaultEngineActionTimeout,
		engineNativeTimeout: defaultEngineNativeTimeout,
		loadedPollInterval:  defaultLoadedPollSeconds * time.Second,
		loadedPoke:          make(chan struct{}, 1),
		engines:             make(map[string]*engineState),
		clock:               time.Now,
	}
	e.inspection.sample = e.sampleInspection
	return e
}

func (e *Executor) SetReservedPort(port int) error {
	if port < 0 || port > 65535 {
		return fmt.Errorf("reserved port must be between 0 and 65535")
	}
	e.reservedPort.Store(int32(port))
	return nil
}

func (e *Executor) reservedPortError(port int) error {
	if port > 0 && int(e.reservedPort.Load()) == port {
		return reservedAliasError(port)
	}
	return nil
}

// newEngineHTTPClient builds a client used for downloads, loopback actions,
// and probes. The ordinary shared client keeps a 30s response-header bound;
// Ollama's cold-load action gets a separate 10m client. Both set NO total
// http.Client.Timeout: a multi-GB engine download can legitimately run
// for many minutes and every call site already bounds total time with a
// context deadline (download 30m, action actionTimeout, probe 3s). What
// it adds over the zero-value client is (a) a bounded response-header
// wait so a peer that accepts the connection but never replies can't park
// a goroutine even inside a long context, and (b) a redirect policy that
// refuses an https->plaintext downgrade so a checksum-pinned download URL
// can't be silently bounced onto http before its bytes are verified.
func newEngineHTTPClient(responseHeaderTimeout time.Duration) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// DefaultTransport already bounds dial (30s), TLS handshake (10s), and
	// idle conns; it does NOT bound the response-header wait, so add that.
	tr.ResponseHeaderTimeout = responseHeaderTimeout
	return &http.Client{
		Transport:     tr,
		CheckRedirect: noDowngradeRedirect,
	}
}

// noDowngradeRedirect caps the redirect chain and forbids a redirect that
// drops from https to a non-https scheme. Loopback action/probe calls use
// http and never redirect, so they are unaffected; only an https download
// being bounced onto plaintext is rejected.
func noDowngradeRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after %d redirects", len(via))
	}
	if len(via) > 0 && via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("refusing redirect from https to %q (downgrade)", req.URL.Scheme)
	}
	return nil
}

func (e *Executor) notify(method string, params any) {
	if e.emit != nil {
		e.emit(method, params)
	}
}

// state returns (lazily creating) the per-engine state for a known
// engine that has a block for the host os/arch.
func (e *Executor) state(engine string) (*engineState, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if st, ok := e.engines[engine]; ok {
		return st, nil
	}
	m, ok := e.reg.Get(engine)
	if !ok {
		return nil, errUnknownEngine
	}
	plat, ok := m.HostPlatform()
	if !ok {
		return nil, fmt.Errorf("engine %q has no platform block for %s/%s", engine, runtime.GOOS, runtime.GOARCH)
	}
	st := &engineState{
		inspection:    e.inspection,
		inspectionBit: inspectionBit(engine),
		inventory:     &e.inventory,
		manifest:      m,
		plat:          plat,
		logs:          newLogBuffer(),
		port:          plat.Runtime.Port,
		installDir:    filepath.Join(e.baseDir, engine),
	}
	if plat.ModelsDir != "" {
		if plat.Install != nil && plat.Install.Archive != nil && plat.ModelsDir == "{install_dir}-models" {
			st.modelsDir = st.installDir + "-models"
		} else {
			st.modelsDir = expandPath(plat.ModelsDir)
		}
	}
	e.engines[engine] = st
	return st, nil
}

// pathVars are the directory placeholders a templated manifest path can use.
// models_dir is omitted rather than empty when the manifest declares no store,
// so a template that references it fails to resolve instead of quietly
// becoming a path rooted at "/".
func (st *engineState) pathVars() map[string]string {
	vars := map[string]string{"install_dir": st.installDir}
	if st.modelsDir != "" {
		vars["models_dir"] = st.modelsDir
	}
	return vars
}

// emitInstallProgress reports one install-progress step to both consumers: the
// local engine:install-progress notification (this node's UI) and the progress
// hub (so an ec streaming handler can relay it to a remote initiator). A pct of
// 0 marks a step with no measurable progress and is omitted from the wire.
func (e *Executor) emitInstallProgress(engine, stage string, pct int) {
	e.emitInstallFrame(engine, stage, pct, "")
}

// emitInstallFrame is emitInstallProgress with an optional failure reason,
// carried as "error" on the notification and Message on the hub event.
func (e *Executor) emitInstallFrame(engine, stage string, pct int, errMsg string) {
	params := map[string]any{"engine": engine, "stage": stage}
	if wirePercentIncluded(pct) {
		params["percent"] = pct
	}
	if errMsg != "" {
		params["error"] = errMsg
	}
	e.notify("engine:install-progress", params)
	e.progress.publish(ProgressEvent{Engine: engine, Op: "install", Stage: stage, Percent: pct, Message: errMsg})
}

// emitPullProgress reports one model-pull step to both consumers: the local
// engine:pull-progress notification (this node's UI) and the progress hub (so an
// ec streaming handler can relay it to a remote initiator). It mirrors
// emitInstallProgress; pull carries op/message so a local UI renders the same
// "Pulling · %" feed a remote pull already gets via engine:remote-progress.
func (e *Executor) emitPullProgress(ev ProgressEvent) {
	params := map[string]any{
		"engine": ev.Engine, "op": ev.Op, "stage": ev.Stage, "message": ev.Message,
		"model": ev.Model, "opId": ev.OpID, "canCancel": ev.CanCancel,
	}
	if wirePercentIncluded(ev.Percent) {
		params["percent"] = ev.Percent
	}
	e.notify("engine:pull-progress", params)
	e.progress.publish(ev)
}

// expandPath resolves OS environment references in a path: Windows
// %VAR%, Unix $VAR/${VAR}, and a leading ~ for the home directory.
func expandPath(s string) string {
	return expandPathForOS(s, runtime.GOOS)
}

func expandPathForOS(s, goos string) string {
	if goos == "windows" {
		s = winEnvRe.ReplaceAllStringFunc(s, func(tok string) string {
			return os.Getenv(tok[1 : len(tok)-1])
		})
	} else {
		s = os.ExpandEnv(s)
	}
	switch {
	case s == "~":
		if h, err := os.UserHomeDir(); err == nil {
			return h
		}
	case strings.HasPrefix(s, "~/") || strings.HasPrefix(s, `~\`):
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, s[2:])
		}
	}
	return s
}

func installFailedID(engine string) string { return "engine-manager:install-failed:" + engine }

func uninstallFailedID(engine string) string { return "engine-manager:uninstall-failed:" + engine }

func pullFailedID(engine, model string) string {
	return "engine-manager:pull-failed:" + engine + ":" + model
}

func startFailedID(engine string) string { return "engine-manager:start-failed:" + engine }

func unhealthyID(engine string) string { return "engine-manager:unhealthy:" + engine }

func exitedID(engine string) string { return "engine-manager:exited:" + engine }

// actionClient returns the client for an action's declared response-header
// timeout: the shared client when the action declares none, otherwise a cached
// client built for the declared value. The timeout is a property of the action
// in the manifest, not of the engine's name, so any engine can declare a slow
// action. The whole call stays bounded by the executor's action timeout.
func (e *Executor) actionClient(timeoutS int) *http.Client {
	d := time.Duration(timeoutS) * time.Second
	if d <= 0 || d == engineResponseHeaderTimeout {
		return e.client
	}
	e.actionClientsMu.Lock()
	defer e.actionClientsMu.Unlock()
	if c, ok := e.actionClients[d]; ok {
		return c
	}
	if e.actionClients == nil {
		e.actionClients = make(map[time.Duration]*http.Client)
	}
	c := newEngineHTTPClient(d)
	e.actionClients[d] = c
	return c
}

// working counts one piece of work toward engine:get-activity until the
// returned function is called.
func (e *Executor) working() func() {
	e.activity.Add(1)
	return func() { e.activity.Add(-1) }
}
