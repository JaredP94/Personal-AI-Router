// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
)

// sharedPortEngines returns an executor that knows two engines whose manifests
// name the same backend port, as the bundled LM Studio and oMLX manifests do.
// "holder" identifies itself on /health; "other" would identify itself on
// /v1/models.
func sharedPortEngines(t *testing.T, port int) *Executor {
	t.Helper()
	key := runtime.GOOS + "/" + runtime.GOARCH
	manifest := func(engine, readyPath string) *Manifest {
		return &Manifest{
			Engine: engine, DisplayName: engine, ManifestVersion: 1,
			Platforms: map[string]Platform{key: {
				Detect: []string{filepath.Join(t.TempDir(), "missing"+exeExt())},
				Runtime: Runtime{
					Bin:   filepath.Join(t.TempDir(), "does-not-exist"+exeExt()),
					Port:  port,
					Ready: &Probe{HTTP: "http://127.0.0.1:{port}" + readyPath, Status: http.StatusOK, TimeoutS: 5},
				},
			}},
		}
	}
	reg := NewRegistry()
	reg.engines["holder"] = manifest("holder", "/health")
	reg.engines["other"] = manifest("other", "/v1/models")
	return reconciledTestExecutor(NewExecutor(reg, NewReporter(nil), func(string, any) {}, t.TempDir()))
}

// While one engine is running on a port, the other engine configured for that
// port is not there. Asking the listener anyway only makes the running engine
// reject and log a request that was never meant for it.
func TestStatusDoesNotQueryPortHeldByAnotherEngine(t *testing.T) {
	var strayRequests atomic.Int32
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		strayRequests.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer engine.Close()
	ex := sharedPortEngines(t, portOf(t, engine.URL))

	if st, err := ex.Status("holder"); err != nil || !st.Running || !st.Healthy {
		t.Fatalf("holder was not recognized on its port: status=%+v err=%v", st, err)
	}
	for range 3 {
		if st, err := ex.Status("other"); err != nil || st.Running {
			t.Fatalf("other reported running on a port held by holder: status=%+v err=%v", st, err)
		}
	}
	ex.GetInstalled()
	if got := strayRequests.Load(); got != 0 {
		t.Errorf("holder's listener received %d request(s) meant for the other engine, want 0", got)
	}
}

// A listener that would answer the other engine's probe (an OpenAI-compatible
// server with authentication off) must not be taken for that engine while a
// running engine already accounts for the port.
func TestStatusDoesNotAdoptPortHeldByAnotherEngine(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer engine.Close()
	ex := sharedPortEngines(t, portOf(t, engine.URL))

	if st, err := ex.Status("holder"); err != nil || !st.Running {
		t.Fatalf("holder was not recognized on its port: status=%+v err=%v", st, err)
	}
	if st, err := ex.Status("other"); err != nil || st.Running || st.Healthy {
		t.Fatalf("other was adopted on a port held by holder: status=%+v err=%v", st, err)
	}
	if st, err := ex.Status("holder"); err != nil || !st.Running || !st.Healthy {
		t.Fatalf("holder lost its port: status=%+v err=%v", st, err)
	}
}

// With no running engine accounting for the port, the probe still runs: this
// is how an externally started engine is found.
func TestStatusStillAdoptsEngineOnSharedPortWhenPortIsUnclaimed(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer engine.Close()
	ex := sharedPortEngines(t, portOf(t, engine.URL))

	if st, err := ex.Status("holder"); err != nil || st.Running {
		t.Fatalf("holder adopted a listener that is not it: status=%+v err=%v", st, err)
	}
	if st, err := ex.Status("other"); err != nil || !st.Running || !st.Healthy {
		t.Fatalf("other was not recognized on its own port: status=%+v err=%v", st, err)
	}
}

// When the engine that held the port goes away and the other one starts
// there, the newcomer must still be recognized: a holder whose listener no
// longer identifies as it does not keep the port to itself.
func TestStatusRecognizesEngineThatTookOverSharedPort(t *testing.T) {
	var otherIsUp atomic.Bool
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		servesOther := otherIsUp.Load()
		if (r.URL.Path == "/health" && !servesOther) || (r.URL.Path == "/v1/models" && servesOther) {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer engine.Close()
	ex := sharedPortEngines(t, portOf(t, engine.URL))

	if st, err := ex.Status("holder"); err != nil || !st.Running || !st.Healthy {
		t.Fatalf("holder was not recognized on its port: status=%+v err=%v", st, err)
	}
	otherIsUp.Store(true)
	if st, err := ex.Status("holder"); err != nil || st.Healthy {
		t.Fatalf("holder still reported healthy after its listener was replaced: status=%+v err=%v", st, err)
	}
	if st, err := ex.Status("other"); err != nil || !st.Running || !st.Healthy {
		t.Fatalf("other was not recognized after taking over the port: status=%+v err=%v", st, err)
	}
}
