// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type healthProbeTransport func(*http.Request) (*http.Response, error)

func (f healthProbeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// Inventory must report a timeout as unavailable. A successful empty list
// would make clients discard models when only the status probe was slow.
func TestModelsHandler_RejectsSweepThatExpiresDuringStatusProbe(t *testing.T) {
	fixture := newBlockedReadinessFixture(t)
	ex := fixture.executor
	enableModelInventory(t, ex)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, modelsPath, nil).WithContext(ctx)
	response := httptest.NewRecorder()
	// Signal that the handler returned so its deadline can be checked separately.
	finished := make(chan struct{})
	go func() {
		modelsHandler(ex)(response, req)
		close(finished)
	}()
	awaitProbeStart(t, fixture.probeStarted)
	select {
	case <-finished:
	case <-time.After(time.Second):
		fixture.releaseProbe()
		require.FailNow(t, "inventory response ignored its deadline")
	}
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	fixture.releaseProbe()
}

// Model requests must stop waiting for an engine operation at the caller's
// deadline or the service's own limit, whichever expires first.
func TestModelsHandler_EnforcesDeadlinesDuringEngineOperation(t *testing.T) {
	test := func(name string, callerTimeout, wantElapsed time.Duration) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := testEngineManifest(filepath.Join(t.TempDir(), "missing"+exeExt()))
				platform := m.Platforms[runtime.GOOS+"/"+runtime.GOARCH]
				platform.Runtime.Ready = nil
				platform.Runtime.Health = nil
				m.Platforms[runtime.GOOS+"/"+runtime.GOARCH] = platform
				ex := newTestExecutor(t, m)
				enableModelInventory(t, ex)
				st, err := ex.state("ollama")
				require.NoError(t, err)
				_, err = ex.modelsResult(context.Background()) // prime the cache before the lifecycle transition
				require.NoError(t, err)
				st.lockOperation()
				defer st.unlockOperation()
				ctx := context.Background()
				if callerTimeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, callerTimeout)
					defer cancel()
				}
				req := httptest.NewRequest(http.MethodGet, modelsPath, nil).WithContext(ctx)
				response := httptest.NewRecorder()
				// Observe completion while the operation stays held. The outer
				// limit catches a handler that ignores its deadline.
				finished := make(chan struct{})
				started := time.Now()
				go func() {
					modelsHandler(ex)(response, req)
					close(finished)
				}()
				select {
				case <-finished:
				case <-time.After(wantElapsed + 2*time.Second):
					t.Fatal("model request kept waiting past its deadline")
				}
				require.Equal(t, wantElapsed, time.Since(started))
				require.Equal(t, http.StatusServiceUnavailable, response.Code)
			})
		})
	}
	test("honors shorter caller deadline", 50*time.Millisecond, 50*time.Millisecond)
	test("enforces service deadline without caller deadline", 0, 5*time.Second)
}

func TestModelInventoryPartialRetriesAndCompleteExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := testEngineManifest(filepath.Join(t.TempDir(), "missing"+exeExt()))
		p := m.Platforms[runtime.GOOS+"/"+runtime.GOARCH]
		p.Runtime.Ready, p.Runtime.Health = nil, nil
		m.Platforms[runtime.GOOS+"/"+runtime.GOARCH] = p
		ex := newTestExecutor(t, m)
		enableModelInventory(t, ex)
		m.Actions["loaded_models"] = Action{HTTP: &ActionHTTP{Method: "GET", Path: "/loaded"}, Result: &ActionResult{Array: "models", Field: "name"}}
		st, err := ex.state("ollama")
		require.NoError(t, err)
		st.running, st.healthy, st.adopted = true, true, true
		list, loaded := `{"models":[{"name":"first"}]}`, `{}`
		ex.client = &http.Client{Transport: healthProbeTransport(func(req *http.Request) (*http.Response, error) {
			body := list
			if req.URL.Path == "/loaded" {
				body = loaded
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
		})}
		read := func() ModelsResult {
			r, err := ex.modelsResult(context.Background())
			require.NoError(t, err)
			return r
		}
		partial := read()
		require.Equal(t, []string{"first"}, partial.Models)
		require.NotContains(t, partial.LoadedByEngine, "ollama")
		loaded = `{"models":[]}`
		full := read()
		require.Equal(t, []string{}, full.LoadedByEngine["ollama"])
		list = `{"models":[{"name":"second"}]}`
		full.Models[0] = "caller mutation"
		require.Equal(t, []string{"first"}, read().Models)
		time.Sleep(30 * time.Second)
		require.Equal(t, []string{"second"}, read().Models)
	})
}

// Keep the operation active until synctest confirms the model request is
// waiting. An in-memory engine response avoids network scheduling in the test.
func TestModelsHandler_ReturnsModelsAfterEngineOperation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := testEngineManifest(filepath.Join(t.TempDir(), "missing"+exeExt()))
		platform := m.Platforms[runtime.GOOS+"/"+runtime.GOARCH]
		platform.Runtime.Ready = nil
		platform.Runtime.Health = nil
		m.Platforms[runtime.GOOS+"/"+runtime.GOARCH] = platform
		ex := newTestExecutor(t, m)
		enableModelInventory(t, ex)
		ex.client = &http.Client{Transport: healthProbeTransport(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet || req.URL.Path != "/api/tags" {
				return nil, fmt.Errorf("unexpected model request: %s %s", req.Method, req.URL.Path)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"models":[{"name":"fixture-model"}]}`)),
			}, nil
		})}
		st, err := ex.state("ollama")
		require.NoError(t, err)
		st.mu.Lock()
		st.running = true
		st.healthy = true
		st.adopted = true
		st.mu.Unlock()
		st.lockOperation()
		var once sync.Once
		unlock := func() { once.Do(st.unlockOperation) }
		defer unlock()
		req := httptest.NewRequest(http.MethodGet, modelsPath, nil)
		response := httptest.NewRecorder()
		// Distinguish a request waiting for the operation from an early reply.
		finished := make(chan struct{})
		go func() {
			modelsHandler(ex)(response, req)
			close(finished)
		}()
		synctest.Wait()
		select {
		case <-finished:
			t.Fatal("model request returned before the operation finished")
		default:
		}
		unlock()
		awaitResult(t, finished)
		require.Equal(t, http.StatusOK, response.Code)
		require.Equal(t, "application/json", response.Header().Get("Content-Type"))
		var result ModelsResult
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
		require.Equal(t, []string{"fixture-model"}, result.Models)
		require.Equal(t, map[string][]string{"ollama": {"fixture-model"}}, result.ByEngine)
	})
}
