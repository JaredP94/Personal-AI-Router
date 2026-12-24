// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func desiredManifest(t *testing.T) *Manifest {
	m := testEngineManifest(fakeEngineForTest(t))
	m.Engine = "ollama"
	return m
}

func desiredTestExecutor(t *testing.T, manifest *Manifest, baseDir string) *Executor {
	t.Helper()
	reg := NewRegistry()
	reg.engines[manifest.Engine] = manifest
	return reconciledTestExecutor(NewExecutor(reg, NewReporter(nil), func(string, any) {}, baseDir))
}

func TestDesiredStateStoresExplicitOffAndLeavesLegacyUnknown(t *testing.T) {
	dir := privateDir(t)
	if enabled, known, err := readDesiredIntent(dir, "ollama"); err != nil || known || enabled {
		t.Fatalf("legacy state = (%v, %v, %v), want unknown", enabled, known, err)
	}
	for _, want := range []bool{false, true} {
		if err := writeDesiredIntent(dir, "ollama", want); err != nil {
			t.Fatal(err)
		}
		if enabled, known, err := readDesiredIntent(dir, "ollama"); err != nil || !known || enabled != want {
			t.Fatalf("saved = (%v, %v, %v), want known %v", enabled, known, err, want)
		}
	}
}

// The released PAIR wrote this form with mode 0600 in a folder others could read.
func TestReleasedIntentStoreKeepsChoices(t *testing.T) {
	dir := privateDir(t)
	base := filepath.Join(dir, "Personal AI Router", "engine-bin")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal("make released folder")
	}
	old := "{\n  \"engines\": {\n    \"lmstudio\": false,\n    \"ollama\": true\n  }\n}"
	if err := os.WriteFile(filepath.Join(base, desiredStateFileName), []byte(old), 0o600); err != nil {
		t.Fatal("write released store")
	}
	makeFoldersPrivate(base)
	for engine, want := range map[string]bool{"ollama": true, "lmstudio": false} {
		if enabled, known, err := readDesiredIntent(base, engine); err != nil || !known || enabled != want {
			t.Fatalf("%s: enabled=%v known=%v read=%v", engine, enabled, known, err == nil)
		}
	}
}

func TestDesiredOnSurvivesShutdownAndExplicitOffDoesNot(t *testing.T) {
	baseDir := privateDir(t)
	ctx := context.Background()

	first := desiredTestExecutor(t, desiredManifest(t), baseDir)
	if err := first.Start(ctx, "ollama"); err != nil {
		t.Fatalf("start: %v", err)
	}
	first.StopAll()

	second := desiredTestExecutor(t, desiredManifest(t), baseDir)
	t.Cleanup(second.StopAll)
	if err := second.RestoreEnabled(ctx); err != nil {
		t.Fatalf("restore ON: %v", err)
	}
	if st, err := second.Status("ollama"); err != nil || !st.Running {
		t.Fatalf("restored status = %+v, err=%v", st, err)
	}
	if err := second.Stop("ollama"); err != nil {
		t.Fatalf("explicit stop: %v", err)
	}

	third := desiredTestExecutor(t, desiredManifest(t), baseDir)
	if err := third.RestoreEnabled(ctx); err != nil {
		t.Fatalf("restore after OFF: %v", err)
	}
	if st, err := third.Status("ollama"); err != nil || st.Running {
		t.Fatalf("OFF status = %+v, err=%v", st, err)
	}
}

func TestRestoreEnabledExcludesUnreconciledEngineWithoutChangingIntent(t *testing.T) {
	baseDir := privateDir(t)
	exec := desiredTestExecutor(t, desiredManifest(t), baseDir)
	t.Cleanup(exec.StopAll)
	if err := writeDesiredIntent(exec.baseDir, "ollama", true); err != nil {
		t.Fatal(err)
	}
	if err := exec.RestoreEnabled(context.Background(), "ollama"); err != nil {
		t.Fatal(err)
	}
	if status, err := exec.Status("ollama"); err != nil || status.Running {
		t.Fatalf("excluded engine was restored: %+v, %v", status, err)
	}
	if enabled, known, err := readDesiredIntent(exec.baseDir, "ollama"); err != nil || !known || !enabled {
		t.Fatal("recovery exclusion overwrote saved ON intent")
	}
	// A different engine's failure does not suppress this engine's restore.
	if err := exec.RestoreEnabled(context.Background(), "other"); err != nil {
		t.Fatal(err)
	}
	if status, err := exec.Status("ollama"); err != nil || !status.Running {
		t.Fatalf("eligible engine was not restored: %+v, %v", status, err)
	}
}

func TestFailedRestoreRetainsDesiredOnForRetry(t *testing.T) {
	baseDir := privateDir(t)
	seed := desiredTestExecutor(t, desiredManifest(t), baseDir)
	if err := seed.Start(context.Background(), "ollama"); err != nil {
		t.Fatalf("seed start: %v", err)
	}
	seed.StopAll()

	failing := desiredManifest(t)
	key := runtime.GOOS + "/" + runtime.GOARCH
	platform := failing.Platforms[key]
	platform.Runtime.Args = []string{"noserve"}
	platform.Runtime.Ready.TimeoutS = 1
	failing.Platforms[key] = platform
	if err := desiredTestExecutor(t, failing, baseDir).RestoreEnabled(context.Background()); err == nil {
		t.Fatal("expected restore failure")
	}

	retry := desiredTestExecutor(t, desiredManifest(t), baseDir)
	t.Cleanup(retry.StopAll)
	if err := retry.RestoreEnabled(context.Background()); err != nil {
		t.Fatalf("retry restore: %v", err)
	}
	if st, err := retry.Status("ollama"); err != nil || !st.Running {
		t.Fatalf("retry status = %+v, err=%v (state file %s)", st, err, filepath.Join(baseDir, desiredStateFileName))
	}
}

// TestDeclinedAdoptedStopStillPersistsOffIntent proves a user Stop that is
// declined because the adopted listener is a genuinely foreign process (its
// image is not our managed binary) still records the OFF intent, so a later
// RestoreEnabled honors it rather than flipping the engine back on.
func TestDeclinedAdoptedStopStillPersistsOffIntent(t *testing.T) {
	baseDir := privateDir(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}

	// The httptest listener runs in this test process, whose image is not the
	// fake engine binary, so the stop is declined (never terminated).
	m := desiredManifest(t)
	key := runtime.GOOS + "/" + runtime.GOARCH
	p := m.Platforms[key]
	p.Runtime.Port = port
	p.Runtime.Ready = &Probe{HTTP: srv.URL, Status: http.StatusOK}
	p.Runtime.Health = nil
	m.Platforms[key] = p

	first := desiredTestExecutor(t, m, baseDir)
	if st, err := first.Status("ollama"); err != nil || !st.Running {
		t.Fatalf("adopt foreign listener: status=%+v err=%v", st, err)
	}
	if err := first.Stop("ollama"); err == nil || !strings.Contains(err.Error(), "external management") {
		t.Fatalf("stop error = %v, want external-management decline", err)
	}
	if enabled, known, err := readDesiredIntent(first.baseDir, "ollama"); err != nil || !known || enabled {
		t.Fatalf("desired after declined stop = (%v, %v, %v), want known OFF", enabled, known, err)
	}

	srv.Close()
	fresh := desiredTestExecutor(t, m, baseDir)
	if err := fresh.RestoreEnabled(context.Background()); err != nil {
		t.Fatalf("restore after declined OFF: %v", err)
	}
	if st, err := fresh.Status("ollama"); err != nil || st.Running {
		t.Fatalf("declined-OFF engine was restarted: status=%+v err=%v", st, err)
	}
}

func TestConfirmedStopPersistsOffDespiteCommandExitError(t *testing.T) {
	baseDir := privateDir(t)
	marker := filepath.Join(t.TempDir(), "stop-attempted")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}

	manifest := desiredManifest(t)
	key := runtime.GOOS + "/" + runtime.GOARCH
	platform := manifest.Platforms[key]
	platform.Runtime = Runtime{
		Mode:  "command",
		Port:  port,
		Ready: &Probe{HTTP: srv.URL, Status: http.StatusOK},
		Stop:  &StopSpec{Cmd: []string{fakeEngineForTest(t), "failmark", marker}, GraceS: 2},
	}
	manifest.Platforms[key] = platform

	first := desiredTestExecutor(t, manifest, baseDir)
	if err := first.Start(context.Background(), "ollama"); err != nil {
		t.Fatalf("adopt and save ON: %v", err)
	}
	closed := make(chan struct{})
	go func() {
		for !fileExists(marker) {
			time.Sleep(10 * time.Millisecond)
		}
		srv.Close()
		close(closed)
	}()
	if err := first.Stop("ollama"); err != nil {
		t.Fatalf("endpoint-down stop should succeed despite command exit: %v", err)
	}
	<-closed
	if enabled, known, err := readDesiredIntent(first.baseDir, "ollama"); err != nil || !known || enabled {
		t.Fatalf("saved state after confirmed stop = (%v, %v, %v), want known OFF", enabled, known, err)
	}

	fresh := desiredTestExecutor(t, manifest, baseDir)
	if err := fresh.RestoreEnabled(context.Background()); err != nil {
		t.Fatalf("restore after confirmed OFF: %v", err)
	}
	if st, err := fresh.Status("ollama"); err != nil || st.Running {
		t.Fatalf("confirmed OFF was restored unexpectedly: status=%+v err=%v", st, err)
	}
}
