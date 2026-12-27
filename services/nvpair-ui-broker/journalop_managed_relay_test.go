// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

func TestJournalOpManagedRelay(t *testing.T) {
	parent, ok := opStore(t)
	if !ok {
		return
	}
	fm := newFakeBrokerManager(t, parent, 11002)
	fm.setHandler(func(_ context.Context, method string, raw json.RawMessage) (any, *RPCError) {
		if method != "internal:set-port" {
			t.Errorf("unexpected worker call %s", method)
			return nil, &RPCError{Code: -32000}
		}
		var move settings.ManagedPortMove
		if json.Unmarshal(raw, &move) != nil || !move.Journaled || move.OperationID == "" {
			t.Error("journaled dispatch did not carry its ID")
		}
		req := settings.Request{Engine: "ollama", RequestID: move.OperationID, SourcePort: managedSource,
			Settings: settings.Config{ServerPort: managedTarget, LaunchText: "custom"}}
		auth := settings.Request{Engine: req.Engine, RequestID: req.RequestID}
		if _, err := fm.relay("authorize-start", auth, ""); err == "" {
			t.Error("start authorized before begin")
		}
		if _, err := fm.relay(settings.BeginManagedMove, req, ""); err != "" {
			t.Error("matching begin was refused")
		}
		doc := journalOpBytes(t, parent)
		writeJournalDocument(t, parent, `{`)
		if _, err := fm.relay("authorize-start", auth, ""); err != "" {
			t.Error("acknowledged move was not authorized with an unreadable journal")
		}
		writeJournalDocument(t, parent, string(doc))
		auth.Settings.ServerPort = managedTarget
		if _, err := fm.relay(settings.SettleManagedMove, auth, ""); err != "" {
			t.Error("matching settle was refused")
		}
		return settings.ManagedPortResult{Begun: true, Settled: true, SavedPort: managedTarget}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	out := fm.broker.journaledManagedMove(ctx, fm.worker, nil, settings.ManagedPortMove{Engine: "ollama", ExpectedSourcePort: managedSource, Port: managedTarget})
	if out.disposition != managedJournalSettled || out.savedPort != managedTarget {
		t.Error("broker did not confirm the settled move")
	}
	r := readJournal(t, parent)["ollama"]
	if r == nil || r.Snapshot.Revision != 2 || r.Snapshot.Settings.ServerPort != managedTarget || r.Snapshot.Settings.LaunchText != "custom" || r.Managed != nil {
		t.Error("move did not write a settled first record")
	}
}

func TestJournalOpManagedRelayRejectsInvalidCallback(t *testing.T) {
	for _, method := range []string{settings.BeginManagedMove, settings.ReclaimManagedMove, settings.SettleManagedMove} {
		for _, fault := range []string{"engine", "worker", "source", "target", "kind", "order", "sealed", "baseline", "unreadable"} {
			if (method == settings.SettleManagedMove && (fault == "kind" || fault == "baseline")) || (method == settings.ReclaimManagedMove && fault == "target") {
				continue // these callbacks do not supply or compare these facts
			}
			t.Run(method+"/"+fault, func(t *testing.T) {
				parent, ok := opStore(t)
				if !ok {
					return
				}
				w := &rpcWorker{}
				b := &Broker{engineMgr: w, clusterDir: filepath.Join(parent, "cluster")}
				const engine = "ollama"
				op := &managedJournalOperation{engine: engine, worker: w, attempt: "test-attempt", revision: 2,
					from: managedSource, to: managedTarget, proxyPort: 11002}
				req := settings.Request{Engine: engine, RequestID: op.attempt}
				switch method {
				case settings.BeginManagedMove:
					req.SourcePort, req.Settings.ServerPort = managedSource, managedTarget
				case settings.ReclaimManagedMove, settings.SettleManagedMove:
					writeJournalDocument(t, parent, managedDocument)
					op.baseline = readJournal(t, parent)[engine]
					if method == settings.ReclaimManagedMove {
						op.kind = managedJournalResolve
					} else {
						op.begun, op.attempt, req.RequestID = true, managedAttempt, managedAttempt
						req.Settings.ServerPort = managedTarget
					}
				}
				b.managedJournalOperations = map[string]*managedJournalOperation{op.attempt: op}
				sender := w
				switch fault {
				case "engine":
					req.Engine = "lmstudio"
				case "worker":
					sender = &rpcWorker{}
				case "source":
					req.SourcePort = managedSource + 7
				case "target":
					req.Settings.ServerPort = managedTarget + 7
				case "kind":
					op.kind ^= 1
				case "order":
					op.begun = !op.begun
				case "sealed":
					op.sealed = true
				case "baseline":
					if op.baseline != nil {
						op.baseline.Attempt = "different"
					} else if _, err := seedSettings(parent, "node", engine, opConfig); err != nil {
						t.Fatal(err)
					}
				case "unreadable":
					writeJournalDocument(t, parent, `{`)
				}
				before := journalOpBytes(t, parent)
				if err := b.handleManagedJournalRelay(context.Background(), sender, settings.Relay{Method: method, Request: req}); err == nil {
					t.Error("invalid callback accepted")
				}
				if !bytes.Equal(before, journalOpBytes(t, parent)) {
					t.Error("invalid callback changed the journal")
				}
			})
		}
	}
}

func TestJournalOpManagedRelayLostWorkerReply(t *testing.T) {
	for _, settle := range []bool{false, true} {
		name := "after-begin"
		if settle {
			name = "after-settle"
		}
		t.Run(name, func(t *testing.T) {
			parent, ok := opStore(t)
			if !ok {
				return
			}
			fm := newFakeBrokerManager(t, parent, 11002)
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			joined := make(chan struct{})
			fm.setHandler(func(fixture context.Context, method string, raw json.RawMessage) (any, *RPCError) {
				if method == "internal:cancel-set-port" {
					close(joined)
					return nil, nil
				}
				var move settings.ManagedPortMove
				_ = json.Unmarshal(raw, &move)
				req := settings.Request{Engine: move.Engine, RequestID: move.OperationID, SourcePort: managedSource, Settings: settings.Config{ServerPort: managedTarget}}
				if _, err := fm.relay(settings.BeginManagedMove, req, ""); err != "" {
					t.Error("begin was refused")
				}
				if settle {
					req.SourcePort = 0
					if _, err := fm.relay(settings.SettleManagedMove, req, ""); err != "" {
						t.Error("settle was refused")
					}
				}
				// The caller loses the RPC reply only after the broker has
				// processed the last callback. Join must still run.
				cancel()
				select {
				case <-joined:
				case <-fixture.Done():
				case <-time.After(12 * time.Second):
					t.Error("lost reply was not joined")
				}
				return nil, &RPCError{Code: -32000}
			})
			out := fm.broker.journaledManagedMove(ctx, fm.worker, nil, settings.ManagedPortMove{Engine: "ollama", ExpectedSourcePort: managedSource, Port: managedTarget})
			want := managedJournalUnresolved
			if settle {
				want = managedJournalSettled
			}
			if out.disposition != want {
				t.Errorf("outcome after lost reply = %d, want %d", out.disposition, want)
			}
			select {
			case <-joined:
			default:
				t.Error("returned before cancellation joined")
			}
		})
	}
}

func TestJournalOpManagedRelayUncertainResult(t *testing.T) {
	for _, method := range []string{settings.BeginManagedMove, settings.SettleManagedMove} {
		for _, written := range []bool{true, false} {
			name := method + "/not-written"
			if written {
				name = method + "/written"
			}
			t.Run(name, func(t *testing.T) {
				parent, ok := opStore(t)
				if !ok {
					return
				}
				fm := newFakeBrokerManager(t, parent, 11002)
				setSettingsJournalHook(fm.broker, func(op, _ string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
					if op != method {
						return run()
					}
					if written {
						if _, err := run(); err != nil {
							return nil, err
						}
					}
					return nil, enginecoord.ErrUncertain
				})
				fm.setHandler(func(_ context.Context, _ string, raw json.RawMessage) (any, *RPCError) {
					var move settings.ManagedPortMove
					_ = json.Unmarshal(raw, &move)
					req := settings.Request{Engine: move.Engine, RequestID: move.OperationID, SourcePort: managedSource, Settings: settings.Config{ServerPort: managedTarget}}
					_, beginErr := fm.relay(settings.BeginManagedMove, req, "")
					if (beginErr == "") != (written || method != settings.BeginManagedMove) {
						t.Error("broker answered begin without the required confirmation")
					}
					if beginErr != "" {
						return settings.ManagedPortResult{Reason: "begin not acknowledged"}, nil
					}
					req.SourcePort = 0
					_, settleErr := fm.relay(settings.SettleManagedMove, req, "")
					if (settleErr == "") != written {
						t.Error("broker answered settle without the required confirmation")
					}
					return settings.ManagedPortResult{Begun: true, Settled: settleErr == ""}, nil
				})
				ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
				defer cancel()
				out := fm.broker.journaledManagedMove(ctx, fm.worker, nil, settings.ManagedPortMove{Engine: "ollama", ExpectedSourcePort: managedSource, Port: managedTarget})
				want := managedJournalUnresolved
				if written {
					want = managedJournalSettled
				}
				if out.disposition != want {
					t.Errorf("outcome %d, want %d", out.disposition, want)
				}
			})
		}
	}
}
