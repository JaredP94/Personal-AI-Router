// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	settings "nvpair-shared/enginesettings"
)

func TestJournalOpManagedSettleLostAcknowledgmentOrFailedWrite(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write bool
	}{{"lost-acknowledgment", true}, {"failed-write", false}} {
		t.Run(tc.name, func(t *testing.T) {
			parent, ok := opStore(t)
			if !ok {
				return
			}
			fm := newFakeBrokerManager(t, parent, 11002)
			b := fm.broker
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			if !tc.write {
				setSettingsJournalHook(b, func(op, _ string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
					if op == settings.SettleManagedMove {
						return nil, errors.New("fixture: journal write failed before replacement")
					}
					return run()
				})
			}
			var resolves atomic.Int32
			fm.setHandler(func(_ context.Context, method string, raw json.RawMessage) (any, *RPCError) {
				switch method {
				case "internal:set-port":
					var move settings.ManagedPortMove
					_ = json.Unmarshal(raw, &move)
					req := settings.Request{Engine: move.Engine, RequestID: move.OperationID, SourcePort: managedSource,
						Settings: settings.Config{ServerPort: managedTarget}}
					if _, err := fm.relay(settings.BeginManagedMove, req, ""); err != "" {
						t.Error("fixture begin was refused")
					}
					req.SourcePort = 0
					// Deliver the broker callback but drop its response. The manager
					// answers the enclosing RPC, unlike a lost worker reply.
					err := b.handleManagedJournalRelay(ctx, fm.worker, settings.Relay{Method: settings.SettleManagedMove, Request: req})
					if (err == nil) != tc.write {
						t.Error("settle callback produced the wrong durable result")
					}
					return settings.ManagedPortResult{Begun: true, SavedPort: managedTarget, Reason: "settlement not acknowledged"}, nil
				case "engine:saved-port":
					return map[string]int{"port": managedTarget}, nil
				case "internal:resolve-managed-port":
					resolves.Add(1)
					return settleFakeManagedResolve(t, fm, raw, managedTarget), nil
				default:
					t.Errorf("unexpected RPC %s", method)
					return nil, &RPCError{Code: -32000}
				}
			})
			out := b.journaledManagedMove(ctx, fm.worker, nil, settings.ManagedPortMove{Engine: "ollama", ExpectedSourcePort: managedSource, Port: managedTarget})
			before := readJournal(t, parent)["ollama"]
			if tc.write {
				if out.disposition != managedJournalSettled || before.Managed != nil || out.savedPort != managedTarget {
					t.Error("lost settle acknowledgment obscured a committed journal")
				}
			} else if out.disposition != managedJournalUnresolved || before.Managed == nil {
				t.Error("failed settle write did not leave a recoverable move")
			}
			setSettingsJournalHook(b, nil)
			b.refreshManagedJournalRecoveries(ctx)
			after := readJournal(t, parent)["ollama"]
			if after.Managed != nil || after.Snapshot.Revision != before.Snapshot.Revision || after.Snapshot.Settings.ServerPort != managedTarget || (resolves.Load() == 0) != tc.write {
				t.Error("refresh did not settle exactly the unresolved move")
			}
		})
	}
}

func TestJournalOpManagedTagWinsAtAccept(t *testing.T) {
	baseline := journalRecord("ollama", managedSource, 11002)
	parent, ok := opStore(t, baseline)
	if !ok {
		return
	}
	fm := newFakeBrokerManager(t, parent, 11002)
	b := fm.broker
	b.ollamaProxyStartupPort.Store(11009)
	standardApplyHandler(fm, fm.defaultLaunch("ollama", managedSource, "", true), func(settings.Configure) (settings.LaunchState, string, *RPCError) {
		t.Error("conflicting apply reached configure")
		return settings.LaunchState{}, "", &RPCError{Code: -32000}
	})
	var tagged []byte
	setSettingsJournalHook(b, func(op, engine string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
		if op == "accept" {
			if _, err := beginManagedMove(parent, "node", engine, baseline, baseline.Snapshot.Settings, managedSource, managedTarget, managedAttempt); err != nil {
				return nil, err
			}
			tagged = journalOpBytes(t, parent)
		}
		return run()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	p := settings.Request{Engine: "ollama", RequestID: "tag-between-read-and-accept", ExpectedRevision: 1, Settings: baseline.Snapshot.Settings}
	if _, err := b.applyEngineSettings(ctx, p, ""); !errors.Is(err, errSettingsConflict) || tagged == nil {
		t.Fatalf("apply did not lose the accept compare to the managed begin: %v", err)
	}
	requireUnchanged(t, parent, tagged)
	if fm.proxy.portWrites.Load() != 0 {
		t.Fatal("refused apply moved a proxy for an unsettled move")
	}
	fm.setHandler(func(_ context.Context, method string, raw json.RawMessage) (any, *RPCError) {
		switch method {
		case "engine:saved-port":
			return map[string]int{"port": managedTarget}, nil
		case "internal:resolve-managed-port":
			return settleFakeManagedResolve(t, fm, raw, managedTarget), nil
		default:
			t.Errorf("unexpected RPC %s", method)
			return nil, &RPCError{Code: -32000}
		}
	})
	b.refreshManagedJournalRecoveries(ctx)
	if fm.proxy.portWrites.Load() != 1 || fm.proxy.lastPort.Load() != 11009 {
		t.Error("managed recovery did not converge the proxy after refusal")
	}
}

func settleFakeManagedResolve(t *testing.T, fm *fakeBrokerManager, raw json.RawMessage, port int) settings.ManagedPortResult {
	t.Helper()
	var move settings.ManagedPortResolution
	_ = json.Unmarshal(raw, &move)
	req := settings.Request{Engine: move.Engine, RequestID: move.OperationID}
	if _, err := fm.relay(settings.ReclaimManagedMove, req, ""); err != "" {
		t.Error("fixture reclaim was refused")
		return settings.ManagedPortResult{Reason: "reclaim refused"}
	}
	req.Settings.ServerPort = port
	if _, err := fm.relay(settings.SettleManagedMove, req, ""); err != "" {
		t.Error("fixture settle was refused")
		return settings.ManagedPortResult{Begun: true, Reason: "settle refused"}
	}
	return settings.ManagedPortResult{Begun: true, Settled: true, SavedPort: port}
}
