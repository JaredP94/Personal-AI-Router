// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin || linux

package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// outsideEngine answers on the engine's port like an engine that PAIR did not
// start, and counts every request that could change something.
func (f *switchFix) outsideEngine(name string) *atomic.Int32 {
	l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(f.ports[name]))
	if err != nil {
		f.t.Fatal("listen on the engine port")
	}
	changes := &atomic.Int32{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			changes.Add(1)
		}
		_, _ = io.WriteString(w, `{"data":[],"models":[]}`)
	}))
	_ = server.Listener.Close()
	server.Listener = l
	server.Start()
	f.t.Cleanup(server.Close)
	return changes
}

func (m *switchManager) action(engine, action string, params map[string]any) string {
	_, message := m.answer(m.post("engine:action", map[string]any{"engine": engine, "action": action, "params": params}))
	return message
}

// An action that changes an engine or its models does nothing while another
// manager installs that engine, or after that manager died half way.
func TestSwitchActionRefusedWhileEngineIsHeld(t *testing.T) {
	for _, tc := range []struct {
		engine, action string
		params         map[string]any
		clear          []string
	}{
		{"ollama", "delete_model", map[string]any{"name": "demo"}, nil},
		{"omlx", "load_model", map[string]any{"model": "demo"}, []string{"detect_requires", "install.fetch_variants",
			"install.disk_image", "install.creates", "runtime.start", "runtime.stop.cmd", "runtime.stop.wait_for_exit"}},
		{"llamacpp", "delete_model", map[string]any{"model": llamaTestID}, []string{"detect_requires", "install.archive",
			"models_dir", "uninstall", "runtime.editable_launch", "runtime.launch_args"}},
	} {
		for _, state := range []string{"busy", "unfinished"} {
			t.Run(tc.engine+" "+state, func(t *testing.T) {
				f := newSwitchFix(t)
				f.add(tc.engine, tc.clear)
				if err := os.Remove(f.binAt[tc.engine]); err != nil {
					t.Fatal("remove the engine")
				}
				model := filepath.Join(f.base, "llamacpp-models", llamaOwnedFilename(llamaTestID))
				if tc.engine == "llamacpp" {
					ex, cache := llamaDownloadExecutor(t, nil, nil)
					if err := pullLlamaTest(ex, "model"); err != nil {
						t.Fatal("download the test model")
					}
					if err := os.Rename(cache, filepath.Dir(model)); err != nil {
						t.Fatal("place the test model")
					}
				}

				a := f.manager()
				if state == "busy" {
					a.post("engine:install", map[string]any{"engine": tc.engine})
					f.await("/download") // the installing manager holds the engine
				} else {
					f.gate(f.installer(), "exit 1")
					f.serve.Store(true)
					a.post("engine:install", map[string]any{"engine": tc.engine})
					f.awaitGate("", "up") // the install command runs
					if err := a.cmd.Process.Kill(); err != nil {
						t.Fatal("kill manager")
					}
					_ = a.cmd.Wait()
					a.stopped = true
				}

				b := f.manager()
				changes := &atomic.Int32{}
				if tc.engine != "llamacpp" { // its models are deleted while it is off
					changes = f.outsideEngine(tc.engine)
					status, message := b.call("engine:status", tc.engine)
					if message != "" || status.Running != (state == "busy") || status.Blocked != (state == "unfinished") {
						t.Fatal("status did not distinguish a held engine from an unfinished installation")
					}
				}
				message := b.action(tc.engine, tc.action, tc.params)
				if state == "busy" {
					wantBusy(t, tc.action, message)
				} else if !strings.Contains(message, "did not finish") && !strings.Contains(message, "unfinished") {
					t.Errorf("%s was not refused as unfinished (refused: %v)", tc.action, message != "")
				}
				if n := changes.Load(); n != 0 {
					t.Errorf("the engine got %d requests", n)
				}
				if tc.engine == "llamacpp" && !exists(model) {
					t.Error("the model file is gone")
				}
				if tc.engine != "omlx" || state != "busy" {
					return
				}
				// Reading and chatting change nothing that the lock protects.
				if message := b.action("omlx", "list_models", nil); message != "" {
					t.Error("list_models was refused")
				}
				if message := b.action("omlx", "chat", map[string]any{"model": "demo"}); message != "" || changes.Load() != 1 {
					t.Errorf("chat was refused: %v, requests %d", message != "", changes.Load())
				}
			})
		}
	}
}

// A generation may take ten minutes. Its user must be able to stop the engine.
func TestSwitchStopDuringLongAction(t *testing.T) {
	f := newSwitchFix(t)
	a := f.manager()
	if _, message := a.call("engine:start", "ollama"); message != "" {
		t.Fatal("start failed")
	}
	run := a.post("engine:action", map[string]any{"engine": "ollama", "action": "run_model", "params": map[string]any{"model": "long", "prompt": "hang"}})
	client := &http.Client{Timeout: 5 * time.Second}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var loaded struct {
			Models []struct {
				Name string `json:"name"`
			} `json:"models"`
		}
		if resp, err := client.Get("http://127.0.0.1:" + strconv.Itoa(f.ports["ollama"]) + "/api/ps"); err == nil {
			_ = json.NewDecoder(resp.Body).Decode(&loaded)
			_ = resp.Body.Close()
		}
		working := false
		for _, m := range loaded.Models {
			working = working || m.Name == "long"
		}
		if working {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the generation never reached the engine")
		}
	}
	// The generation fails because its engine goes away, so its reply comes
	// before or after the one for Stop.
	stop := a.post("engine:stop", map[string]any{"engine": "ollama"})
	replies := map[string]bool{}
	for deadline := time.After(30 * time.Second); len(replies) < 2; {
		select {
		case fr := <-a.frames:
			if id := string(fr.ID); fr.Method == "" && (id == run || id == stop) {
				replies[id] = len(fr.Error) != 0
			}
		case <-deadline:
			t.Fatalf("only %d of 2 replies", len(replies))
		}
	}
	if replies[stop] || !replies[run] || f.listening("ollama") {
		t.Errorf("stop refused=%v generation failed=%v still listening=%v", replies[stop], replies[run], f.listening("ollama"))
	}
}
