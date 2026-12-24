// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestStopAllStopsEveryEngine guards the concurrent StopAll: with more than one
// engine running, every engine must be stopped — a regression guard for the old
// sequential loop where a slow first engine could leave later engines running.
func TestStopAllStopsEveryEngine(t *testing.T) {
	reg := NewRegistry()
	names := []string{"ollama", "lmstudio"}
	for _, name := range names {
		m := testEngineManifest(fakeEngineForTest(t))
		m.Engine = name
		reg.engines[name] = m
	}
	ex := reconciledTestExecutor(NewExecutor(reg, NewReporter(nil), func(string, any) {}, privateDir(t)))
	ctx := context.Background()

	ports := make([]int, len(names))
	for i, name := range names {
		if err := ex.Start(ctx, name); err != nil {
			t.Fatalf("start %s: %v", name, err)
		}
		st, _ := ex.Status(name)
		if !st.Running || st.Port == 0 {
			t.Fatalf("%s not running: %+v", name, st)
		}
		ports[i] = st.Port
	}

	ex.StopAll()

	for i, name := range names {
		if !waitPortClosed(ports[i], 5*time.Second) {
			t.Fatalf("engine %s still serving on port %d after StopAll", name, ports[i])
		}
	}
	if err := ex.Start(ctx, names[0]); !errors.Is(err, context.Canceled) {
		t.Fatalf("start after StopAll error = %v, want context canceled", err)
	}
}

func TestStopAllCancelsCommandStartWithoutError(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "fake.pid")
	t.Setenv("FAKE_PID_FILE", pidFile)

	manifest := testEngineManifest(fakeEngineForTest(t))
	platform := manifest.Platforms[hostKey()]
	platform.Runtime.Mode = "command"
	platform.Runtime.Bin = ""
	bin := fakeEngineForTest(t)
	platform.Runtime.Start = [][]string{{bin}}
	platform.Runtime.Ready = nil
	platform.Runtime.Health = nil
	platform.Runtime.Stop = nil
	manifest.Platforms[hostKey()] = platform
	ex := newTestExecutor(t, manifest)

	started := make(chan error, 1)
	go func() { started <- ex.Start(context.Background(), "ollama") }()

	var pid int
	deadline := time.Now().Add(5 * time.Second)
	for pid == 0 && time.Now().Before(deadline) {
		if data, err := os.ReadFile(pidFile); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		}
		if pid == 0 {
			time.Sleep(25 * time.Millisecond)
		}
	}
	if pid == 0 {
		t.Fatal("command-mode fake engine did not publish its PID")
	}
	t.Cleanup(func() { killOwnedTestPID(pid, bin) })

	ex.StopAll()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("command-mode start did not return after StopAll")
	}
	if pidAlive(pid) {
		t.Fatalf("command-mode fake engine PID %d survived StopAll", pid)
	}
	if hasErr(ex.Errors(), startFailedID("ollama")) {
		t.Fatalf("shutdown cancellation retained a command-mode start-failed error: %+v", ex.Errors())
	}
}

func TestStopAllStopsDetachedCommandDaemonBeforeReadiness(t *testing.T) {
	testStopAllDetachedCommandDaemon(t, "touch")
}

// The CLI can launch its daemon before returning. Cancellation in that window
// must run the stop CLI too, even though the start command exits unsuccessfully.
func TestStopAllStopsDetachedCommandDaemonBeforeCLIExit(t *testing.T) {
	testStopAllDetachedCommandDaemon(t, "touchwait")
}

func testStopAllDetachedCommandDaemon(t *testing.T, command string) {
	dir := t.TempDir()
	startMarker := filepath.Join(dir, "started")
	stopMarker := filepath.Join(dir, "stopped")
	port, err := freePort()
	if err != nil {
		t.Fatalf("free port: %v", err)
	}

	manifest := testEngineManifest(fakeEngineForTest(t))
	platform := manifest.Platforms[hostKey()]
	platform.Runtime.Mode = "command"
	platform.Runtime.Bin = ""
	platform.Runtime.Port = port
	platform.Runtime.Start = [][]string{{fakeEngineForTest(t), command, startMarker}}
	platform.Runtime.Stop = &StopSpec{Cmd: []string{fakeEngineForTest(t), "touch", stopMarker}, GraceS: 1}
	platform.Runtime.Ready = &Probe{
		HTTP:     "http://127.0.0.1:{port}/",
		Status:   http.StatusOK,
		TimeoutS: 60,
	}
	platform.Runtime.Health = nil
	manifest.Platforms[hostKey()] = platform
	ex := newTestExecutor(t, manifest)
	// This must run even if fixture setup/readiness fails before explicit StopAll.
	t.Cleanup(ex.StopAll)

	// Model a control CLI that launches a detached daemon and returns before
	// that daemon becomes ready. The daemon deliberately answers 503 until its
	// stop CLI runs, which keeps Start inside waitReady.
	readinessStarted := make(chan struct{})
	var readyOnce sync.Once
	daemon := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		readyOnce.Do(func() { close(readinessStarted) })
		w.WriteHeader(http.StatusServiceUnavailable)
	})}
	t.Cleanup(func() { _ = daemon.Close() })
	daemonStarted := make(chan error, 1)
	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for !fileExists(startMarker) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if !fileExists(startMarker) {
			daemonStarted <- errors.New("start command did not run")
			return
		}
		ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			daemonStarted <- err
			return
		}
		daemonStarted <- nil
		_ = daemon.Serve(ln)
	}()

	watchCtx, cancelWatch := context.WithCancel(context.Background())
	defer cancelWatch()
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-ticker.C:
				if fileExists(stopMarker) {
					_ = daemon.Close()
					return
				}
			}
		}
	}()

	started := make(chan error, 1)
	go func() { started <- ex.Start(context.Background(), "ollama") }()
	if err := <-daemonStarted; err != nil {
		t.Fatalf("detached command daemon: %v", err)
	}
	waitPortServing(t, port)
	if command == "touch" {
		// A marker written by the CLI does not prove cmd.Wait has returned.
		// Observe readiness I/O to synchronize with the intended startup phase.
		select {
		case <-readinessStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("start did not enter readiness wait")
		}
	}

	ex.StopAll()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("command-mode start did not return after StopAll")
	}
	if !fileExists(stopMarker) {
		t.Fatal("StopAll skipped the command-mode stop CLI after start detached")
	}
	if !waitPortClosed(port, 5*time.Second) {
		t.Fatalf("detached command daemon remained on port %d after StopAll", port)
	}
	if hasErr(ex.Errors(), startFailedID("ollama")) {
		t.Fatalf("shutdown cancellation retained a command-mode start-failed error: %+v", ex.Errors())
	}
}

func TestFailedCommandSpawnDoesNotRunStopCLI(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "stopped")
	manifest := testEngineManifest(fakeEngineForTest(t))
	p := manifest.Platforms[hostKey()]
	p.Runtime.Mode = "command"
	p.Runtime.Bin = ""
	p.Runtime.Start = [][]string{{filepath.Join(t.TempDir(), "nonexistent")}}
	p.Runtime.Stop = &StopSpec{Cmd: []string{fakeEngineForTest(t), "touch", marker}}
	p.Runtime.Ready, p.Runtime.Health = nil, nil
	manifest.Platforms[hostKey()] = p
	ex := newTestExecutor(t, manifest)
	if err := ex.Start(context.Background(), "ollama"); err == nil {
		t.Fatal("expected spawn failure")
	}
	if fileExists(marker) {
		t.Fatal("spawn failure invoked stop CLI despite no started process")
	}
}

// TestE2EStdinCloseStopsEngine drives the real engine-manager binary and stops
// it the way the broker now does on shutdown: by closing stdin (EOF), with no
// prepare-shutdown or shutdown RPC. The EOF path must run StopAll and take the
// engine's port down — this is the backstop the broker relies on now that it no
// longer force-kills engine-manager on a timeout.
func TestE2EStdinCloseStopsEngine(t *testing.T) {
	cfg := privateDir(t)
	home := privateDir(t)
	for _, dir := range []string{
		filepath.Join(cfg, "Nvidia Corporation", "Personal AI Router", "engines"),
		filepath.Join(home, "Library", "Application Support", "Nvidia Corporation", "Personal AI Router", "engines"),
	} {
		writeFakeManifest(t, dir)
	}

	m := startE2EManager(t, cfg, home)
	send(t, m.stdin, 1, "engine:start", map[string]any{"engine": "ollama"})
	var started EngineStatus
	if err := json.Unmarshal(waitResult(t, m.frames, "1", 20*time.Second), &started); err != nil || !started.Running {
		t.Fatalf("start status=%+v err=%v", started, err)
	}

	// stop() closes stdin and waits for the process to exit on its own.
	m.stop(t)

	if !waitPortClosed(started.Port, 5*time.Second) {
		t.Fatalf("engine port %d remained open after stdin close", started.Port)
	}
}

// waitPortClosed polls until nothing is serving on the port or the timeout
// elapses. The process is gone by the time StopAll returns, but the listener
// socket can take a beat to be reclaimed by the OS.
func waitPortClosed(port int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !portServing(port) {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return !portServing(port)
}
