// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

const (
	holderReady = "http://127.0.0.1:{port}/health"
	otherReady  = "http://127.0.0.1:{port}/v1/models"
)

// sharedPortEngines returns an executor that knows two engines whose manifests
// name the same backend port, as the bundled LM Studio and oMLX manifests do.
// "lmstudio" identifies itself at holderReady and "omlx" at otherReadyURL.
func sharedPortEngines(t *testing.T, port int, otherReadyURL string) *Executor {
	t.Helper()
	key := runtime.GOOS + "/" + runtime.GOARCH
	manifest := func(engine, ready string) *Manifest {
		return &Manifest{
			Engine: engine, DisplayName: engine, ManifestVersion: 1,
			Platforms: map[string]Platform{key: {
				Detect: []string{filepath.Join(t.TempDir(), "missing"+exeExt())},
				Runtime: Runtime{
					Bin:   filepath.Join(t.TempDir(), "does-not-exist"+exeExt()),
					Port:  port,
					Ready: &Probe{HTTP: ready, Status: http.StatusOK, TimeoutS: 5},
				},
			}},
		}
	}
	reg := NewRegistry()
	reg.engines["lmstudio"] = manifest("lmstudio", holderReady)
	reg.engines["omlx"] = manifest("omlx", otherReadyURL)
	return reconciledTestExecutor(NewExecutor(reg, NewReporter(nil), func(string, any) {}, privateDir(t)))
}

// sharedListener is one server on the shared port. It answers the holder's
// readiness request while servesHolder is set and the other engine's while
// servesOther is set, refuses the rest as an engine that wants an API key
// does, and counts what it was asked. While dropsOther is set it closes the
// connection on the other engine's request without answering it.
type sharedListener struct {
	servesHolder, servesOther atomic.Bool
	dropsOther                atomic.Bool
	holderAsked, otherAsked   atomic.Int32
}

func (l *sharedListener) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	served := false
	switch r.URL.Path {
	case "/health":
		l.holderAsked.Add(1)
		served = l.servesHolder.Load()
	case "/v1/models":
		l.otherAsked.Add(1)
		if l.dropsOther.Load() {
			if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		served = l.servesOther.Load()
	}
	if served {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusUnauthorized)
}

func startSharedListener(t *testing.T, servesHolder, servesOther bool) (*sharedListener, int) {
	t.Helper()
	listener := &sharedListener{}
	listener.servesHolder.Store(servesHolder)
	listener.servesOther.Store(servesOther)
	server := httptest.NewServer(listener)
	t.Cleanup(server.Close)
	return listener, portOf(t, server.URL)
}

func mustBeHealthy(t *testing.T, ex *Executor, engine string) {
	t.Helper()
	if st, err := ex.Status(engine); err != nil || !st.Running || !st.Healthy {
		t.Fatalf("%s was not recognized on its port: status=%+v err=%v", engine, st, err)
	}
}

func mustNotBeRunning(t *testing.T, ex *Executor, engine string) {
	t.Helper()
	if st, err := ex.Status(engine); err != nil || st.Running {
		t.Fatalf("%s reported running on a listener that refused it: status=%+v err=%v", engine, st, err)
	}
}

// A listener that refused one engine's readiness request, while another engine
// accounts for it, is not asked again on every status refresh: the request
// would only be refused and logged again by the engine that is really there.
func TestStatusAsksARefusingSharedListenerOnce(t *testing.T) {
	listener, port := startSharedListener(t, true, false)
	ex := sharedPortEngines(t, port, otherReady)

	mustBeHealthy(t, ex, "lmstudio")
	for range 3 {
		mustNotBeRunning(t, ex, "omlx")
	}
	ex.GetInstalled()
	if got := listener.otherAsked.Load(); got != 1 {
		t.Errorf("the listener was asked %d times on the other engine's behalf, want exactly 1", got)
	}
}

// Only an answer is a refusal. A request that got no answer says nothing about
// who is listening, so it is not remembered and the next read asks again.
func TestStatusAsksAgainWhenASharedListenerGaveNoAnswer(t *testing.T) {
	listener, port := startSharedListener(t, true, false)
	listener.dropsOther.Store(true)
	ex := sharedPortEngines(t, port, otherReady)

	mustBeHealthy(t, ex, "lmstudio")
	mustNotBeRunning(t, ex, "omlx")
	first := listener.otherAsked.Load()
	mustNotBeRunning(t, ex, "omlx")
	if first == 0 || listener.otherAsked.Load() == first {
		t.Errorf("requests on the other engine's behalf: %d after the first read, %d after the second; want the second read to ask again",
			first, listener.otherAsked.Load())
	}
}

// A listener that answers for both engines is reported for both, whichever
// engine is asked first. Neither answer is proof of identity, so neither may
// hide the other: the engine really running there must not go unreported.
func TestStatusReportsEveryEngineASharedListenerAnswersFor(t *testing.T) {
	for _, order := range [][]string{{"lmstudio", "omlx"}, {"omlx", "lmstudio"}} {
		t.Run(order[0]+" first", func(t *testing.T) {
			listener, port := startSharedListener(t, true, true)
			ex := sharedPortEngines(t, port, otherReady)

			for range 2 {
				for _, engine := range order {
					mustBeHealthy(t, ex, engine)
				}
			}
			if listener.holderAsked.Load() == 0 || listener.otherAsked.Load() == 0 {
				t.Errorf("readiness requests: holder=%d other=%d, want each engine to have asked",
					listener.holderAsked.Load(), listener.otherAsked.Load())
			}
		})
	}
}

// A refusal is remembered for a bounded time only. What is behind a port can
// change without the engine that accounts for it noticing, so the listener is
// asked again once the interval has passed.
func TestStatusAsksARefusingSharedListenerAgainAfterTheRecheckInterval(t *testing.T) {
	listener, port := startSharedListener(t, true, false)
	ex := sharedPortEngines(t, port, otherReady)
	now := time.Unix(1_700_000_000, 0)
	ex.clock = func() time.Time { return now }

	mustBeHealthy(t, ex, "lmstudio")
	mustNotBeRunning(t, ex, "omlx")
	now = now.Add(declinedProbeRecheck - time.Second)
	mustNotBeRunning(t, ex, "omlx")
	if got := listener.otherAsked.Load(); got != 1 {
		t.Fatalf("asked %d times within the recheck interval, want 1", got)
	}

	listener.servesOther.Store(true)
	now = now.Add(2 * time.Second)
	mustBeHealthy(t, ex, "omlx")
	if got := listener.otherAsked.Load(); got != 2 {
		t.Errorf("asked %d times after the recheck interval, want 2", got)
	}
}

// When the engine that accounted for the port stops identifying there, the
// refusal no longer stands: the engine that took the port over is recognized
// at once, not after the recheck interval.
func TestStatusRecognizesEngineThatTookOverSharedPort(t *testing.T) {
	listener, port := startSharedListener(t, true, false)
	ex := sharedPortEngines(t, port, otherReady)

	mustBeHealthy(t, ex, "lmstudio")
	mustNotBeRunning(t, ex, "omlx")

	listener.servesHolder.Store(false)
	listener.servesOther.Store(true)
	if st, err := ex.Status("lmstudio"); err != nil || st.Healthy {
		t.Fatalf("holder still reported healthy after its listener was replaced: status=%+v err=%v", st, err)
	}
	mustBeHealthy(t, ex, "omlx")
}

// An explicit check of a port is a question about that port now, so it is
// always put to the listener, remembered refusal or not.
func TestStatusAtPortAsksARefusingSharedListener(t *testing.T) {
	listener, port := startSharedListener(t, true, false)
	ex := sharedPortEngines(t, port, otherReady)

	mustBeHealthy(t, ex, "lmstudio")
	mustNotBeRunning(t, ex, "omlx")
	if _, err := ex.StatusAtPort("omlx", port); err != nil {
		t.Fatal(err)
	}
	if got := listener.otherAsked.Load(); got != 2 {
		t.Errorf("an explicit port check asked the listener %d times in total, want 2", got)
	}
}

// A port number is not a listener. Two engines on the same port number of
// different loopback addresses are separate services, and a refusal from one
// address is never held against the other engine by the engine on the first.
func TestStatusKeepsAskingAListenerOnAnotherAddress(t *testing.T) {
	_, port := startSharedListener(t, true, false)
	socket, err := net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(port)))
	if err != nil {
		t.Skipf("IPv6 loopback port %d unavailable: %v", port, err)
	}
	second := &sharedListener{}
	server := httptest.NewUnstartedServer(second)
	_ = server.Listener.Close()
	server.Listener = socket
	server.Start()
	t.Cleanup(server.Close)
	ex := sharedPortEngines(t, port, "http://[::1]:{port}/v1/models")

	mustBeHealthy(t, ex, "lmstudio")
	mustNotBeRunning(t, ex, "omlx")
	second.servesOther.Store(true)
	mustBeHealthy(t, ex, "omlx")
	mustBeHealthy(t, ex, "lmstudio")
}

// With no engine accounting for the port, every status refresh asks: this is
// how an externally started engine is found.
func TestStatusKeepsAskingAnUnclaimedListener(t *testing.T) {
	listener, port := startSharedListener(t, false, false)
	ex := sharedPortEngines(t, port, otherReady)

	if st, err := ex.Status("lmstudio"); err != nil || st.Running {
		t.Fatalf("holder adopted a listener that refused it: status=%+v err=%v", st, err)
	}
	mustNotBeRunning(t, ex, "omlx")
	listener.servesOther.Store(true)
	mustBeHealthy(t, ex, "omlx")
}

// A lifecycle operation that identifies the engine settles the question. A
// refusal remembered from before it must not be held against the engine it
// just started.
func TestStartSupersedesARememberedRefusal(t *testing.T) {
	listener, port := startSharedListener(t, true, false)
	ex := sharedPortEngines(t, port, otherReady)

	mustBeHealthy(t, ex, "lmstudio")
	mustNotBeRunning(t, ex, "omlx")
	listener.servesOther.Store(true)
	if err := ex.Start(context.Background(), "omlx"); err != nil {
		t.Fatal(err)
	}
	mustBeHealthy(t, ex, "omlx")
	mustBeHealthy(t, ex, "omlx")
}

// A refusal belongs to the state it was observed in. Once the engine that
// accounted for the listener was seen to leave and return, what the listener
// said before proves nothing about what is there now.
func TestStatusAsksAgainAfterTheHolderWasSeenToChange(t *testing.T) {
	listener, port := startSharedListener(t, true, false)
	ex := sharedPortEngines(t, port, otherReady)

	mustBeHealthy(t, ex, "lmstudio")
	mustNotBeRunning(t, ex, "omlx")
	listener.servesHolder.Store(false)
	if st, err := ex.Status("lmstudio"); err != nil || st.Healthy {
		t.Fatalf("holder still reported healthy after its listener stopped answering for it: status=%+v err=%v", st, err)
	}
	listener.servesHolder.Store(true)
	listener.servesOther.Store(true)
	mustBeHealthy(t, ex, "lmstudio")
	mustBeHealthy(t, ex, "omlx")
}

// Refusals are remembered only for an engine that is not running. An engine
// this manager considers running is asked on every read: that request is its
// health check, and it must see the engine come back.
func TestStatusKeepsAskingForAnEngineItConsidersRunning(t *testing.T) {
	listener, port := startSharedListener(t, true, true)
	ex := sharedPortEngines(t, port, otherReady)

	mustBeHealthy(t, ex, "lmstudio")
	mustBeHealthy(t, ex, "omlx")
	listener.servesOther.Store(false)
	for range 2 {
		if st, err := ex.Status("omlx"); err != nil || st.Healthy {
			t.Fatalf("other still reported healthy on a listener that refuses it: status=%+v err=%v", st, err)
		}
	}
	listener.servesOther.Store(true)
	mustBeHealthy(t, ex, "omlx")
}

// Any lifecycle operation on the engine voids what was remembered about it,
// whether or not the operation left it running: the next read asks afresh.
func TestStatusAsksAgainAfterAnOperationOnTheEngine(t *testing.T) {
	listener, port := startSharedListener(t, true, false)
	ex := sharedPortEngines(t, port, otherReady)

	mustBeHealthy(t, ex, "lmstudio")
	mustNotBeRunning(t, ex, "omlx")
	mustNotBeRunning(t, ex, "omlx")
	if got := listener.otherAsked.Load(); got != 1 {
		t.Fatalf("asked %d times before the operation, want 1", got)
	}
	if err := ex.Stop("omlx"); err != nil {
		t.Fatal(err)
	}
	before := listener.otherAsked.Load()
	mustNotBeRunning(t, ex, "omlx")
	if listener.otherAsked.Load() == before {
		t.Error("the read after a lifecycle operation relied on a refusal from before it")
	}
}
