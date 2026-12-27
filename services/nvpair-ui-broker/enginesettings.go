// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"nvpair-shared/appdir"
	"nvpair-shared/clustertrust"
	settings "nvpair-shared/enginesettings"
	"nvpair-shared/noderec"
)

type settingsReceipt struct {
	Hash     string `json:"hash"`
	Revision uint64 `json:"revision"`
	Phase    string `json:"phase"`
}
type engineSettingsRecord struct {
	Snapshot settings.Snapshot          `json:"snapshot"`
	Previous settings.Config            `json:"previous"`
	Resume   bool                       `json:"resume"`
	Explicit bool                       `json:"explicit"`
	Receipts map[string]settingsReceipt `json:"receipts"`
	Attempt  string                     `json:"attempt,omitempty"`
	Managed  *managedSettingsMove       `json:"managed,omitempty"`

	unobserved bool // cache only: no projection has filled in observed facts yet
}

// A journal transaction copies the record shallowly; replace Managed, never
// mutate its value through the pointer.
type managedSettingsMove struct {
	From int `json:"from"`
	To   int `json:"to"`
}

type activeSettingsOperation struct {
	Engine       string
	Port         int
	PreviousPort int
	Callbacks    *sync.WaitGroup
	Context      context.Context
	Proxy        *proxyProcess
	// Arbitration fields, populated only for arbitrated operations and guarded
	// by settingsRelayMu. Legacy operations leave Arbitrated false.
	Arbitrated        bool
	Sealed            bool
	Attempt           string
	Baseline          *engineSettingsRecord
	SettingsRequestID string
	SettingsRevision  uint64
	Admitted          bool
	Settled           bool
	SettleFailed      bool
}

func settingsID() string                     { var id [16]byte; _, _ = rand.Read(id[:]); return hex.EncodeToString(id[:]) }
func settingsJSON(value any) json.RawMessage { data, _ := json.Marshal(value); return data }

func (b *Broker) engineSettingsPath() (string, error) {
	if base := b.clusterManagerConfigDir(); base != "" {
		return filepath.Join(base, "engine-settings-operations.json"), nil
	}
	return appdir.Path("engine-settings-operations.json")
}

func (b *Broker) settingsWorkerCall(ctx context.Context, method string, params any, target any) error {
	// A concurrent snapshot/preview must not hold engineConfigMu beyond the
	// active Apply's work deadline and consume its reserved finalization time.
	if deadline := b.settingsApplyWorkDeadline.Load(); deadline != 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.Unix(0, deadline))
		defer cancel()
	}
	w := b.getEngineMgr()
	if w == nil {
		return fmt.Errorf("engine manager unavailable")
	}
	result, rpcErr, err := w.CallNoTimeout(ctx, method, settingsJSON(params))
	if err != nil {
		return err
	}
	if rpcErr != nil {
		return fmt.Errorf("%s", rpcErr.Message)
	}
	if target != nil {
		return json.Unmarshal(result, target)
	}
	return nil
}

func (b *Broker) settingsProxy(engine string) *proxyProcess {
	if engine == "ollama" {
		return b.getProxy()
	}
	if engine == "lmstudio" {
		return b.getLMStudioProxy()
	}
	if engine == "omlx" {
		return b.getOMLXProxy()
	}
	if engine == "llamacpp" {
		return b.getLlamaCPPProxy()
	}
	return nil
}

type settingsPublication struct {
	all    []settings.Snapshot
	codec  *Codec
	worker *rpcWorker
}

// A replacement worker needs the current full projection, not a new revision
// or a desktop event. Normal state publications retain their sequencing.
func (b *Broker) queueSettingsPublicationLocked(changed bool) {
	all := make([]settings.Snapshot, 0, len(b.engineSettings))
	for _, engine := range []string{"ollama", "lmstudio", "omlx", "llamacpp"} {
		if record := b.engineSettings[engine]; record != nil && !record.unobserved {
			if changed {
				record.Snapshot.Sequence++
			}
			all = append(all, record.Snapshot)
		}
	}
	publication := &settingsPublication{all: all, worker: b.getEngineMgr()}
	if changed {
		publication.codec = b.codec
	} else if pending := b.settingsPublication; pending != nil {
		// Replacing the worker must not drop a queued desktop state change.
		publication.codec = pending.codec
	}
	b.engineProjectionWorker = publication.worker
	b.settingsPublication = publication
	if !b.settingsPublishing {
		b.settingsPublishing = true
		go b.sendSettingsPublications()
	}
}

func (b *Broker) sendSettingsPublications() {
	for {
		b.engineConfigMu.Lock()
		publication := b.settingsPublication
		b.settingsPublication = nil
		if publication == nil {
			b.settingsPublishing = false
			b.engineConfigMu.Unlock()
			return
		}
		b.engineConfigMu.Unlock()
		if publication.codec != nil {
			for _, snapshot := range publication.all {
				_ = publication.codec.Notify("engine:settings-changed", snapshot)
			}
		}
		if publication.worker != nil && publication.worker.Notify("engine:settings-projection", publication.all) != nil {
			b.engineConfigMu.Lock()
			// Retry on reconciliation, unless a newer projection is queued.
			if b.settingsPublication == nil && b.engineProjectionWorker == publication.worker {
				b.engineProjectionWorker = nil
			}
			b.engineConfigMu.Unlock()
		}
	}
}

// authorizeSettingsCallerLocked rejects a peer this node no longer pins. A
// local caller passes an empty caller and is always allowed.
func (b *Broker) authorizeSettingsCallerLocked(caller string) error {
	if caller == "" {
		return nil
	}
	if !clustertrust.Open(b.clusterDir).HasPin(caller) {
		return fmt.Errorf("the requesting device is no longer paired")
	}
	return nil
}

// Unexported timing seam keeps deadline regressions testable without real minutes.
// Admission may consume only the time left after reserving execution (including
// worker rollback) and cleanup (callback join plus fenced final convergence).
type settingsApplyTiming struct{ total, execution, cleanup time.Duration }

func lockSettingsWithin(ctx context.Context, mu *sync.Mutex) error {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if mu.TryLock() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// dispatchEngineSettings routes an RPC method name to its typed entry point.
// It exists only for the two edges that receive the method as a string — the
// client RPC surface and the peer relay — so no in-process caller has to
// recover a concrete result from an interface.
func (b *Broker) dispatchEngineSettings(ctx context.Context, method string, p settings.Request, caller string) (any, error) {
	switch method {
	case "get":
		return b.getEngineSettings(ctx, p, caller)
	case "preview":
		return b.previewEngineSettings(ctx, p, caller)
	case "apply":
		return b.applyEngineSettings(ctx, p, caller)
	default:
		return nil, fmt.Errorf("unsupported settings method")
	}
}

func (b *Broker) handleEngineSettings(msg *Message) {
	var p settings.Request
	if json.Unmarshal(msg.Params, &p) != nil {
		_ = b.codec.RespondError(msg.ID, -32602, "invalid settings request")
		return
	}
	if p.NodeID != "" && p.NodeID != b.nodeID {
		remote := "engine:remote-" + strings.TrimPrefix(msg.Method, "engine:")
		worker := b.getEngineMgr()
		if worker == nil {
			_ = b.codec.RespondError(msg.ID, -32000, "engine manager unavailable")
			return
		}
		err := worker.RelayRequest(remote, msg.Params, func(result json.RawMessage, rpcErr *RPCError, err error) {
			if err != nil {
				_ = b.codec.RespondError(msg.ID, -32000, err.Error())
			} else if rpcErr != nil {
				_ = b.codec.RespondError(msg.ID, rpcErr.Code, rpcErr.Message)
			} else {
				_ = b.codec.Respond(msg.ID, result)
			}
		})
		if err != nil {
			_ = b.codec.RespondError(msg.ID, -32000, err.Error())
		}
		return
	}
	method := strings.TrimSuffix(strings.TrimPrefix(msg.Method, "engine:"), "-settings")
	result, err := b.dispatchEngineSettings(context.Background(), method, p, "")
	if err != nil {
		_ = b.codec.RespondError(msg.ID, -32000, err.Error())
	} else {
		_ = b.codec.Respond(msg.ID, result)
	}
}

func (b *Broker) rebindSettingsProxy(ctx context.Context, engine string, port int) error {
	if err := b.rebindSettingsProxyOn(ctx, b.settingsProxy(engine), engine, port); err != nil {
		return err
	}
	b.settingsStartupPort(engine, port)
	return nil
}

func (b *Broker) rebindSettingsProxyOn(ctx context.Context, p *proxyProcess, engine string, port int) error {
	if p == nil {
		return fmt.Errorf("proxy unavailable")
	}
	// Disable automatic facade takeover before the ready event can race the
	// explicit rebind. The accepted journal restores these choices after restart.
	b.setExplicitSettings(engine, true)
	b.disableManagedSettingsFacade(engine)
	_, rpcErr, err := writeProxyPort(ctx, p, settingsJSON(map[string]int{"port": port}))
	if err != nil {
		return err
	}
	if rpcErr != nil {
		return fmt.Errorf("%s", rpcErr.Message)
	}
	return ctx.Err()
}

func engineSettingsService(engine string) noderec.ServiceKey {
	switch engine {
	case "ollama":
		return noderec.ServiceOllama
	case "lmstudio":
		return noderec.ServiceLMStudio
	case "omlx":
		return noderec.ServiceOMLX
	case "llamacpp":
		return noderec.ServiceLlamaCPP
	default:
		return ""
	}
}

func (b *Broker) setExplicitSettings(engine string, value bool) {
	switch engine {
	case "ollama":
		b.ollamaExplicitSettings.Store(value)
	case "lmstudio":
		b.lmstudioExplicitSettings.Store(value)
	case "omlx":
		b.omlxExplicitSettings.Store(value)
	case "llamacpp":
		b.llamacppExplicitSettings.Store(value)
	}
}

func (b *Broker) disableManagedSettingsFacade(engine string) {
	switch engine {
	case "ollama":
		b.managedOllamaFacade.Store(false)
		b.managedOllamaBackend.Store(0)
	case "lmstudio":
		b.managedLMStudioFacade.Store(false)
	}
}

func (b *Broker) settingsStartupPort(engine string, port int) {
	switch engine {
	case "ollama":
		b.ollamaProxyStartupPort.Store(int32(port))
	case "lmstudio":
		b.lmstudioProxyStartupPort.Store(int32(port))
	case "omlx":
		b.omlxProxyStartupPort.Store(int32(port))
	case "llamacpp":
		b.llamacppProxyStartupPort.Store(int32(port))
	}
}
