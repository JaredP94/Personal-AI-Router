// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The locked stores open only a private, link-free folder.
func privateDir(t testing.TB) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err == nil {
		err = os.Chmod(d, 0o700)
	}
	if err != nil {
		t.Fatal("make a private test folder")
	}
	return d
}

func TestHealthLoopWritesNothingAfterStop(t *testing.T) {
	for _, how := range []string{"canceled", "stopping"} {
		t.Run(how, func(t *testing.T) {
			probed, release := make(chan struct{}), make(chan struct{})
			var first sync.Once
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				first.Do(func() { close(probed) })
				<-release
				w.WriteHeader(http.StatusInternalServerError)
			}))
			t.Cleanup(server.Close)
			var released sync.Once
			free := func() { released.Do(func() { close(release) }) }
			t.Cleanup(free)

			m := testEngineManifest(fakeEngineForTest(t))
			m.Engine = "ollama"
			ex := newTestExecutor(t, m)
			st, err := ex.state("ollama")
			if err != nil {
				t.Fatal("fixture engine")
			}
			st.plat.Runtime.Health = &Probe{HTTP: server.URL + "/", Status: 200, IntervalS: 1}
			st.running, st.healthy, st.gen = true, true, 1

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			go func() { ex.runHealth(ctx, st, "ollama", 1, 1); close(done) }()
			t.Cleanup(func() { cancel(); free(); <-done })

			select {
			case <-probed:
			case <-time.After(10 * time.Second):
				t.Fatal("no health probe")
			}
			if how == "canceled" {
				cancel()
			} else {
				st.mu.Lock()
				st.stopping = true
				st.mu.Unlock()
				free()
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("the health loop kept running")
			}
			st.mu.Lock()
			defer st.mu.Unlock()
			if !st.healthy {
				t.Error("a finished run wrote health")
			}
		})
	}
}

func TestSyncOverrideAdoptedEngineMovedByItsOwner(t *testing.T) {
	for _, tc := range []struct {
		name             string
		adopted, listens bool
		moves            bool
	}{
		{"nothing on the old port", true, false, true},
		{"old port still served", true, true, false},
		{"started by this manager", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := testEngineManifest(fakeEngineForTest(t))
			m.Engine = "ollama"
			ex := newTestExecutor(t, m)
			bundleTestManifest(t, ex, m)
			ex.overrideDir = privateDir(t)
			old, moved := fixturePort(t), fixturePort(t)
			if tc.listens {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
				t.Cleanup(server.Close)
				old = server.Listener.Addr().(*net.TCPAddr).Port
			}
			if err := ex.persistPort("ollama", moved); err != nil {
				t.Fatal("save the fixture override")
			}
			st, err := ex.state("ollama")
			if err != nil {
				t.Fatal("fixture engine")
			}
			st.running, st.adopted = true, tc.adopted
			st.port, st.plat.Runtime.Port = old, old

			err = ex.syncOverride(st, "ollama")
			want := old
			if tc.moves {
				want = moved
			}
			if (err == nil) != tc.moves || st.running == tc.moves || st.port != want || st.plat.Runtime.Port != want {
				t.Fatalf("refused=%v running=%v port moved=%v", err != nil, st.running, st.port == moved)
			}
			if !tc.moves && !strings.Contains(err.Error(), "changed by another PAIR process") {
				t.Fatal("refused for another reason")
			}
		})
	}
}
