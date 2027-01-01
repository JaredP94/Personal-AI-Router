// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package enginesettings is the node-owned engine settings wire contract.
package enginesettings

import (
	"fmt"
	"time"
)

// UpdateAppMethod is the relay method by which engine-manager asks the broker
// whether this node accepts a paired node's app update request.
const UpdateAppMethod = "update-app"

const (
	// AppUpdateReplyBudget is how long the broker waits for the desktop.
	AppUpdateReplyBudget = 20 * time.Second
	// AppUpdateRelayBudget bounds the whole question, past the reply budget so
	// the broker's own answer still arrives.
	AppUpdateRelayBudget = AppUpdateReplyBudget + 5*time.Second
)

// RestoreEnabled is the broker-internal startup gate. Exclusions apply only to
// this restoration attempt and never overwrite the user's saved ON/OFF intent.
type RestoreEnabled struct {
	ExcludedEngines []string `json:"excludedEngines,omitempty"`
}

// ManagedPortMove is the internal broker-to-manager port change. The source
// must still match under the engine lock before the manager saves the move.
type ManagedPortMove struct {
	Engine               string `json:"engine"`
	Port                 int    `json:"port"`
	ExpectedSourcePort   int    `json:"expectedSourcePort"`
	ExpectedListenerPort int    `json:"expectedListenerPort,omitempty"`
	OperationID          string `json:"operationId"`
	Journaled            bool   `json:"journaled,omitempty"`
}

// ManagedPortResolution reclaims a previously begun move without replaying it.
type ManagedPortResolution struct {
	Engine      string `json:"engine"`
	OperationID string `json:"operationId"`
}

const (
	BeginManagedMove   = "begin-managed-move"
	SettleManagedMove  = "settle-managed-move"
	ReclaimManagedMove = "reclaim-managed-move"
)

// ManagedPortFailure describes an effect failure independently of settlement.
type ManagedPortFailure string

const (
	ManagedPortStopFailed    ManagedPortFailure = "stop"
	ManagedPortSaveFailed    ManagedPortFailure = "save"
	ManagedPortRestartFailed ManagedPortFailure = "restart"
	ManagedPortCanceled      ManagedPortFailure = "canceled"
	ManagedPortBusy          ManagedPortFailure = "busy"
)

// ManagedPortResult separates begin/reclaim acknowledgment from the on-disk
// port, settlement and effects. After an acknowledgment, !Settled means the
// journal still needs resolution. A zero SavedPort is not authoritative.
// Without an acknowledgment, an empty Reason means the move was a no-op.
type ManagedPortResult struct {
	Begun     bool               `json:"begun"`
	Settled   bool               `json:"settled"`
	SavedPort int                `json:"savedPort,omitempty"`
	Failure   ManagedPortFailure `json:"failure,omitempty"`
	Reason    string             `json:"reason,omitempty"`
}

type Config struct {
	ServerPort int `json:"serverPort"`
	ProxyPort  int `json:"proxyPort"`
	// Arguments and leading environment assignments; excludes the executable
	// and manifest-owned startup subcommand. Snapshot.Format identifies syntax.
	LaunchText string `json:"launchText"`
}

type Request struct {
	NodeID           string `json:"nodeId,omitempty"`
	Engine           string `json:"engine"`
	Model            string `json:"model,omitempty"`
	LoadText         string `json:"loadText,omitempty"`
	ExpectedRevision uint64 `json:"expectedRevision"`
	// BeginManagedMove supplies the saved source here and the target plus
	// saved launch text in Settings. SettleManagedMove puts the saved port
	// in Settings.ServerPort. The broker owns the proxy port.
	SourcePort int    `json:"sourcePort,omitempty"`
	RequestID  string `json:"requestId,omitempty"`
	Settings   Config `json:"settings"`
	Resolution string `json:"resolution,omitempty"`
	Format     string `json:"format,omitempty"`
}

type Snapshot struct {
	NodeID              string `json:"nodeId"`
	Engine              string `json:"engine"`
	Revision            uint64 `json:"revision"`
	AppliedRevision     uint64 `json:"appliedRevision"`
	Sequence            uint64 `json:"sequence"`
	Epoch               string `json:"epoch"`
	Settings            Config `json:"settings"`
	EffectiveServerPort int    `json:"effectiveServerPort"`
	EffectiveProxyPort  int    `json:"effectiveProxyPort"`
	Running             bool   `json:"running"`
	Adopted             bool   `json:"adopted"`
	Editable            bool   `json:"editable"`
	Reason              string `json:"reason,omitempty"`
	Format              string `json:"format"`
	Phase               string `json:"phase"`
	Error               string `json:"error,omitempty"`
	RequestID           string `json:"requestId,omitempty"`
}

type Conflict struct {
	ServerPort int `json:"serverPort"`
	LaunchPort int `json:"launchPort"`
}

type Preview struct {
	Settings Config            `json:"settings"`
	Revision uint64            `json:"revision"`
	Conflict *Conflict         `json:"conflict,omitempty"`
	Errors   map[string]string `json:"errors,omitempty"`
	Restart  bool              `json:"restart"`
	Rebind   bool              `json:"rebind"`
	// Named to match Runtime's persisted override keys: these carry the same
	// user-supplied launch content, and a log sink redacts them by key. Plain
	// "args"/"env" would collide with every worker-spawn diagnostic.
	Args []string `json:"launch_args"`
	Env  []string `json:"launch_env"`
}

// ValidationError selects one stable field error for mutation callers. Preview
// retains the field map so an editor can place each error beside its input.
func (p Preview) ValidationError() error {
	for _, field := range []string{"serverPort", "proxyPort", "launchText", "ports", "settings"} {
		if message := p.Errors[field]; message != "" {
			return fmt.Errorf("%s", message)
		}
	}
	if len(p.Errors) > 0 || p.Conflict != nil {
		return fmt.Errorf("resolve settings validation errors before applying")
	}
	return nil
}

type LaunchState struct {
	Engine        string `json:"engine"`
	ServerPort    int    `json:"serverPort"`
	EffectivePort int    `json:"effectivePort"`
	LaunchText    string `json:"launchText"`
	Running       bool   `json:"running"`
	Adopted       bool   `json:"adopted"`
	Editable      bool   `json:"editable"`
	Reason        string `json:"reason,omitempty"`
	Format        string `json:"format"`
}

type Configure struct {
	Engine      string `json:"engine"`
	Settings    Config `json:"settings"`
	OperationID string `json:"operationId"`
	Resume      bool   `json:"resume,omitempty"`
}

// Relay is a correlated worker-to-parent request. It never blocks a reader.
type Relay struct {
	ID      string  `json:"id"`
	Method  string  `json:"method"`
	Caller  string  `json:"caller,omitempty"`
	Version string  `json:"version,omitempty"` // UpdateAppMethod only
	Request Request `json:"request"`
	Failure string  `json:"failure,omitempty"`
}
