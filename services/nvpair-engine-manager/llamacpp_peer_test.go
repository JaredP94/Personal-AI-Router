// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"nvpair-shared/clustertrust"
)

func TestLoadedWatcherReusesValidatedDownloads(t *testing.T) {
	for _, tc := range []struct {
		name    string
		partial bool
	}{{"complete", false}, {"partial-live-inventory", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ex, cache := llamaDownloadExecutor(t, nil, nil)
			if err := pullLlamaTest(ex, "watch-inventory"); err != nil {
				t.Fatal(err)
			}
			mf := loadedActionManifest(t)
			if tc.partial {
				mf.Actions["list_models"].Result.Array = "missing"
			}
			ex.reg.engines["ollama"] = mf
			reconciledTestExecutor(ex)
			ctx := context.Background()
			t.Cleanup(func() { _ = ex.Stop("ollama") })
			if err := ex.Start(ctx, "ollama"); err != nil {
				t.Fatal(err)
			}
			setLoaded(t, ex, nil)
			_, baseline, initial := ex.sweepLoaded(ctx, nil)
			if got, ok := baseline["ollama"]; !ok || len(got) != 0 {
				t.Fatalf("expected live engine with empty residency, got %v", baseline)
			}
			if _, ok := initial.ByEngine["ollama"]; ok == tc.partial {
				t.Fatalf("unexpected served inventory: %v", initial.ByEngine)
			}
			if rows := initial.DownloadedByEngine["llamacpp"]; len(rows) != 1 || rows[0].ID != llamaTestID {
				t.Fatalf("initial downloaded inventory: %+v", initial)
			}

			initial.DownloadedByEngine["llamacpp"][0].ID = "caller-edit"

			// Every actual disk scan decodes this manifest. An in-place edit leaves
			// the directory stamp unchanged, so a fresh cache entry must mask it.
			path := filepath.Join(cache, llamaManifestName)
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("invalid"), 0600); err != nil {
				t.Fatal(err)
			}
			setLoaded(t, ex, []string{"now-resident"}) // external change, no mutation notification
			changed, _, next := ex.sweepLoaded(ctx, baseline)
			if len(changed) != 1 || changed[0] != "ollama" || len(next.LoadedByEngine["ollama"]) != 1 || next.LoadedByEngine["ollama"][0] != "now-resident" {
				t.Fatalf("watcher missed residency change: %+v", next)
			}
			if rows := next.DownloadedByEngine["llamacpp"]; len(rows) != 1 || rows[0].ID != llamaTestID {
				t.Fatalf("watcher rescanned unchanged directory: %+v", next)
			}

			ex.pokeLoaded() // same directory stamp, new inventory generation
			_, _, partial := ex.sweepLoaded(ctx, baseline)
			if partial.DownloadErrorsByEngine["llamacpp"] != "cache_unavailable" || len(partial.LoadedByEngine["ollama"]) != 1 {
				t.Fatalf("mutation did not expose disk failure alongside live inventory: %+v", partial)
			}
			if err := os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
			if rows := ex.ModelsResult(ctx).DownloadedByEngine["llamacpp"]; len(rows) != 1 {
				t.Fatal("failed disk inventory was cached")
			}
		})
	}
}

func TestWatcherRevalidatesDownloadedInventory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := testEngineManifest("not-installed")
		m.Engine = "llamacpp"
		platform := m.Platforms[runtime.GOOS+"/"+runtime.GOARCH]
		platform.Runtime.Ready, platform.Runtime.Health = nil, nil
		m.Platforms[runtime.GOOS+"/"+runtime.GOARCH] = platform
		m.Actions["loaded_models"] = Action{HTTP: &ActionHTTP{Method: "GET", Path: "/loaded"}, Result: &ActionResult{Array: "models", Field: "name"}}
		ex := newTestExecutor(t, m)
		st, err := ex.state("llamacpp")
		if err != nil {
			t.Fatal(err)
		}
		st.running, st.healthy, st.adopted = true, true, true
		var duringLiveQuery func()
		ex.client = &http.Client{Transport: healthProbeTransport(func(*http.Request) (*http.Response, error) {
			if duringLiveQuery != nil {
				duringLiveQuery()
				duringLiveQuery = nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"models":[]}`))}, nil
		})}
		dir := st.installDir + "-models"
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "manual.gguf")
		if err := os.WriteFile(path, llamaTestBytes(), 0600); err != nil {
			t.Fatal(err)
		}
		read := func(watching bool, want int) {
			t.Helper()
			res, err := ex.readModelInventory(context.Background(), watching)
			rows, ok := res.DownloadedByEngine["llamacpp"]
			if err != nil || !ok || len(rows) != want {
				t.Fatalf("want %d disk rows: %+v, err=%v", want, res, err)
			}
		}
		read(false, 1)
		if err := os.Truncate(path, 0); err != nil {
			t.Fatal(err)
		}
		time.Sleep(29 * time.Second)
		read(true, 1) // refresh live inventory, preserve disk scan deadline
		time.Sleep(time.Second)
		read(false, 0) // neither the disk nor aggregate result may outlive it

		if err := os.WriteFile(path, llamaTestBytes(), 0600); err != nil {
			t.Fatal(err)
		}
		// Change only the directory timestamp during the live query. Checking
		// the stamp before the query would return the old empty disk inventory.
		duringLiveQuery = func() {
			if err := os.Chtimes(dir, time.Now(), time.Now()); err != nil {
				t.Error(err)
			}
		}
		read(true, 1)
		if err := os.Truncate(path, 0); err != nil {
			t.Fatal(err)
		}
		duringLiveQuery = ex.pokeLoaded
		read(true, 0) // mutation signal during I/O, unchanged directory stamp
		if err := os.WriteFile(path, llamaTestBytes(), 0600); err != nil {
			t.Fatal(err)
		}
		read(false, 1) // the invalidated in-flight sweep could not repopulate the cache
	})
}

func TestLlamaPeerInventoryIncludesStoppedCache(t *testing.T) {
	ex, cache := llamaDownloadExecutor(t, nil, nil)
	if err := pullLlamaTest(ex, "peer-inventory"); err != nil {
		t.Fatal(err)
	}
	if before := ex.ModelsResult(context.Background()); len(before.DownloadedByEngine["llamacpp"]) != 1 {
		t.Fatalf("unexpected initial inventory: %+v", before)
	}
	if err := os.WriteFile(filepath.Join(cache, "manual.gguf"), llamaTestBytes(), 0600); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	modelsHandler(ex)(rec, httptest.NewRequest(http.MethodGet, modelsPath, nil))
	var body struct {
		Downloaded map[string][]struct {
			ID    string `json:"id"`
			File  string `json:"file"`
			Size  int64  `json:"size"`
			Owned bool   `json:"owned"`
		} `json:"downloadedByEngine"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	rows := body.Downloaded["llamacpp"]
	if len(rows) != 2 || rows[0].ID != llamaTestID || rows[0].File != llamaOwnedFilename(llamaTestID) || rows[0].Size != int64(len(llamaTestBytes())) || !rows[0].Owned || rows[1].ID != "manual.gguf" || rows[1].Owned {
		t.Fatalf("cache inventory: %s", rec.Body.String())
	}
	if len(ex.Models(context.Background())) != 0 {
		t.Fatal("stopped cache leaked into served routing inventory")
	}
}

func TestLlamaPeerInventoryBeforeCacheParentExists(t *testing.T) {
	ex, _ := llamaDownloadExecutor(t, nil, nil)
	state, err := ex.state("llamacpp")
	if err != nil {
		t.Fatal(err)
	}
	state.installDir = filepath.Join(t.TempDir(), "not-created", "engine-bin", "llamacpp")
	rec := httptest.NewRecorder()
	modelsHandler(ex)(rec, httptest.NewRequest(http.MethodGet, modelsPath, nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"downloadedByEngine":{"llamacpp":[]}`) {
		t.Fatalf("fresh cache unavailable: %d %s", rec.Code, rec.Body.String())
	}
}

func TestLlamaCacheFailurePreservesOtherEngineInventory(t *testing.T) {
	ex, cache := llamaDownloadExecutor(t, nil, nil)
	if err := os.MkdirAll(cache, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, llamaManifestName), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	mf := testEngineManifest(fakeEngineForTest(t))
	mf.Actions["list_models"] = Action{HTTP: &ActionHTTP{Method: "GET", Path: "/api/tags"}, Result: &ActionResult{Array: "models", Field: "name"}}
	ex.reg.engines["ollama"] = mf
	reconciledTestExecutor(ex)
	t.Cleanup(func() { _ = ex.Stop("ollama") })
	if err := ex.Start(context.Background(), "ollama"); err != nil {
		t.Fatal(err)
	}
	result, err := ex.modelsResult(context.Background())
	if len(result.ByEngine["ollama"]) != 1 || result.ByEngine["ollama"][0] != "llama3.2:1b" {
		t.Fatalf("cache failure erased served inventory: %+v %v", result, err)
	}
	selfCert, selfKey := mintLeaf(t, "inventory-owner")
	peerCert, peerKey := mintLeaf(t, "inventory-caller")
	owner := clustertrust.Open(clusterDirFor(t, selfCert, selfKey, map[string][]byte{"inventory-caller": peerCert}))
	caller := clustertrust.Open(clusterDirFor(t, peerCert, peerKey, map[string][]byte{"inventory-owner": selfCert}))
	_, mux := emSurface(ex, owner)
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = owner.ServerTLSConfig()
	srv.StartTLS()
	defer srv.Close()
	cfg, _ := caller.ClientTLSConfig("inventory-owner")
	transport := &http.Transport{TLSClientConfig: cfg}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	resp, err := client.Get(srv.URL + modelsPath)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Models []string          `json:"models"`
		Errors map[string]string `json:"downloadErrorsByEngine"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || resp.StatusCode != http.StatusOK || len(body.Models) != 1 || body.Errors["llamacpp"] != "cache_unavailable" || len(body.Errors) != 1 {
		t.Fatalf("cache error failed pinned HTTP inventory: status=%d body=%+v err=%v", resp.StatusCode, body, err)
	}
}

func TestLlamaRemoteDeleteUsesIdentityAndRunningGuard(t *testing.T) {
	for _, mode := range []string{"delete", "running", "replacement", "unpinned"} {
		t.Run(mode, func(t *testing.T) {
			ex, cache := llamaDownloadExecutor(t, nil, nil)
			if err := pullLlamaTest(ex, "peer-delete"); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(cache, llamaOwnedFilename(llamaTestID))
			if mode == "running" {
				st, _ := ex.state("llamacpp")
				st.mu.Lock()
				st.running = true
				st.mu.Unlock()
			}
			if mode == "replacement" {
				if err := os.Rename(file, file+".original"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, llamaTestBytes(), 0600); err != nil {
					t.Fatal(err)
				}
			}
			selfCert, selfKey := mintLeaf(t, "delete-owner")
			peerCert, peerKey := mintLeaf(t, "delete-caller")
			pins := map[string][]byte{"delete-caller": peerCert}
			if mode == "unpinned" {
				pins = nil
			}
			owner := clustertrust.Open(clusterDirFor(t, selfCert, selfKey, pins))
			caller := clustertrust.Open(clusterDirFor(t, peerCert, peerKey, map[string][]byte{"delete-owner": selfCert}))
			server := &controlServer{exec: ex, mesh: owner}
			srv := httptest.NewUnstartedServer(server.mux())
			srv.TLS = owner.ServerTLSConfig()
			srv.StartTLS()
			defer srv.Close()
			cfg, ok := caller.ClientTLSConfig("delete-owner")
			if !ok {
				t.Fatal("missing peer pin")
			}
			transport := &http.Transport{TLSClientConfig: cfg}
			defer transport.CloseIdleConnections()
			client := &http.Client{Transport: transport}
			remote := &remoteClient{http: client, readyHTTP: client, base: srv.URL}
			result, err := remote.postJSON(context.Background(), controlDeletePath, "llamacpp", modelActionRequest{Engine: "llamacpp", Model: llamaTestID})
			_, statErr := os.Stat(file)
			if mode == "delete" {
				if err != nil || !os.IsNotExist(statErr) {
					t.Fatalf("delete: %s %v %v", result, err, statErr)
				}
			} else if err == nil || statErr != nil {
				t.Fatalf("unsafe delete: %s %v %v", result, err, statErr)
			}
			if mode == "running" && !strings.Contains(err.Error(), "stop the engine") {
				t.Fatalf("missing refusal reason: %v", err)
			}
			if mode == "unpinned" && !strings.Contains(err.Error(), "403") {
				t.Fatalf("missing peer refusal: %v", err)
			}
		})
	}
}
