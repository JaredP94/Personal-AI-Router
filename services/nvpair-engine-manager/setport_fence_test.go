// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	settings "nvpair-shared/enginesettings"
)

func TestManagedPortDoesNotOverwritePeerApply(t *testing.T) {
	for _, engine := range []string{"ollama", "lmstudio"} {
		for _, peerApplies := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/peer-applies=%t", engine, peerApplies), func(t *testing.T) {
				dir := t.TempDir()
				e := newBundledExecutor(t, dir)
				peer := newBundledExecutor(t, dir)
				peer.baseDir = e.baseDir
				state, err := e.state(engine)
				if err != nil {
					t.Fatal("could not find the test engine")
				}
				base, err := peer.LaunchSettings(engine)
				if err != nil || !base.Editable {
					t.Fatal("the test engine is not editable")
				}
				client, server := net.Pipe()
				defer client.Close()
				defer server.Close()
				m := NewManager(NewCodec(server), e, nil)
				prepared := make(chan struct{})
				e.settingsParent = func(_ context.Context, method string, _ settings.Request, _ string) (json.RawMessage, error) {
					if method == "prepare-start" {
						close(prepared)
						return json.RawMessage(`"managed-grant"`), nil
					}
					return json.RawMessage(`null`), nil
				}
				state.lockOperation()
				locked := true
				defer func() {
					if locked {
						state.unlockOperation()
					}
				}()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				id := json.RawMessage(`1`)
				destination := fixturePort(t)
				params, _ := json.Marshal(map[string]any{"engine": engine, "port": destination, "expectedSourcePort": base.ServerPort, "operationId": "move"})
				m.handleMessage(ctx, &Message{JSONRPC: "2.0", ID: &id, Method: "internal:set-port", Params: params})
				select {
				case <-prepared:
				case <-ctx.Done():
					t.Fatal("the move did not reach the start grant")
				}
				want := destination
				if peerApplies {
					want = fixturePort(t)
					cfg := settings.Configure{Engine: engine, OperationID: "peer-apply", Settings: settings.Config{ServerPort: want, ProxyPort: 12345, LaunchText: base.LaunchText}}
					if _, err := peer.ConfigureLaunch(ctx, cfg, func(context.Context, bool) error { return nil }, allowAdmit, allowSettle); err != nil {
						t.Fatal("the peer could not apply its port before the move locked the engine")
					}
				}
				// Give up the operation lock without depending on scheduling or a delay.
				state.unlockOperation()
				locked = false
				_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
				msg, err := NewCodec(client).Read()
				if err != nil || msg == nil || msg.ID == nil {
					t.Fatal("could not read the managed move result")
				}
				if (msg.Error != nil) != peerApplies {
					t.Fatal("the managed move did not honor the changed saved source")
				}
				rt, found, err := e.reg.resolveOverride(dir, engine)
				if err != nil || !found || rt.Port != want {
					t.Fatal("the saved override has the wrong port after the move")
				}
			})
		}
	}
}

func TestManagedPortCancelJoinsQueuedMove(t *testing.T) {
	e := newBundledExecutor(t, t.TempDir())
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	m := NewManager(NewCodec(server), e, nil)
	prepared := make(chan struct{})
	e.settingsParent = func(_ context.Context, method string, _ settings.Request, _ string) (json.RawMessage, error) {
		if method == "prepare-start" {
			close(prepared)
			return json.RawMessage(`"generation"`), nil
		}
		return json.RawMessage(`null`), nil
	}
	st, err := e.state("ollama")
	if err != nil {
		t.Fatal(err)
	}
	before := e.snapshot("ollama", st).Port
	st.lockOperation()
	locked := true
	defer func() {
		if locked {
			st.unlockOperation()
		}
	}()
	id, cancelID := json.RawMessage(`1`), json.RawMessage(`2`)
	params, _ := json.Marshal(settings.ManagedPortMove{Engine: "ollama", Port: 11439, ExpectedSourcePort: before, OperationID: "queued"})
	m.handleMessage(context.Background(), &Message{JSONRPC: "2.0", ID: &id, Method: "internal:set-port", Params: params})
	select {
	case <-prepared:
	case <-time.After(3 * time.Second):
		t.Fatal("the move did not prepare")
	}
	m.handleMessage(context.Background(), &Message{JSONRPC: "2.0", ID: &cancelID, Method: "internal:cancel-set-port", Params: json.RawMessage(`{"operationId":"queued"}`)})
	responses := make(chan *Message, 2)
	go func() {
		codec := NewCodec(client)
		for range 2 {
			msg, _ := codec.Read()
			responses <- msg
		}
	}()
	select {
	case msg := <-responses:
		t.Fatalf("cancellation acknowledged before queued operation joined: %+v", msg)
	case <-time.After(50 * time.Millisecond):
	}
	st.unlockOperation()
	locked = false
	for range 2 {
		select {
		case msg := <-responses:
			if msg == nil {
				t.Fatal("missing cancellation/result response")
			}
			if string(*msg.ID) == "1" && msg.Error == nil {
				t.Fatal("canceled move succeeded")
			}
			if string(*msg.ID) == "2" && msg.Error != nil {
				t.Fatal("cancellation failed")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("cancel did not join")
		}
	}
	if got := e.snapshot("ollama", st).Port; got != before {
		t.Fatalf("canceled move changed port to %d", got)
	}
}

func TestSetPortRejectsCanceledOrStaleQueuedMove(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprint("stale=", stale), func(t *testing.T) {
			dir := t.TempDir()
			e := newBundledExecutor(t, dir)
			st, err := e.state("ollama")
			if err != nil {
				t.Fatal(err)
			}
			before := e.snapshot("ollama", st).Port
			prepared := make(chan struct{})
			var revoked atomic.Bool
			e.settingsParent = func(_ context.Context, method string, _ settings.Request, _ string) (json.RawMessage, error) {
				if method == "prepare-start" {
					close(prepared)
					return json.RawMessage(`"generation"`), nil
				}
				if revoked.Load() {
					return nil, fmt.Errorf("revoked")
				}
				return json.RawMessage(`null`), nil
			}
			st.lockOperation()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := e.SetPort(ctx, "ollama", 11439); done <- err }()
			<-prepared
			if stale {
				revoked.Store(true)
			} else {
				cancel()
			}
			st.unlockOperation()
			select {
			case err := <-done:
				if err == nil {
					t.Error("invalidated queued move succeeded")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("queued move did not finish")
			}
			if got := e.snapshot("ollama", st).Port; got != before {
				t.Errorf("invalidated move changed port: %d -> %d", before, got)
			}
			if _, err := os.Stat(filepath.Join(dir, "ollama.json")); !os.IsNotExist(err) {
				t.Errorf("invalidated move persisted an override: %v", err)
			}
		})
	}
}
