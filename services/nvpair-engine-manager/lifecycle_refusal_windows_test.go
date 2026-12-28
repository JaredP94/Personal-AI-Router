// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"nvpair-shared/enginecoord"
)

func TestWindowsEngineLifecycleRefusesChanges(t *testing.T) {
	bin := fakeEngineForTest(t)
	marker := filepath.Join(t.TempDir(), "server")
	port, err := freePort()
	if err != nil {
		t.Fatal(err)
	}
	m := testEngineManifest(bin)
	p := m.Platforms[hostKey()]
	p.Runtime.Mode = "command"
	p.Runtime.Port = port
	p.Runtime.Start = [][]string{{bin, "touch", marker + "-start"}}
	p.Runtime.Stop = &StopSpec{Cmd: []string{bin, "touch", marker + "-stop"}, GraceS: 1}
	p.Runtime.Health = nil
	m.Platforms[hostKey()] = p
	ex := newTestExecutor(t, m)
	assertRefused := func(operation string, err error) {
		t.Helper()
		if !errors.Is(err, enginecoord.ErrUnsupported) {
			t.Fatalf("%s: want unsupported engine change, got %v", operation, err)
		}
		for _, path := range []string{marker + "-start", marker + "-stop", filepath.Join(ex.baseDir, "engine-state.json")} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("%s: expected no %s, stat error %v", operation, filepath.Base(path), err)
			}
		}
	}
	assertRefused("start", ex.Start(t.Context(), "ollama"))
	if portServing(port) {
		t.Fatal("start opened the fixture port despite refusal")
	}

	// An already-serving engine is external to the manager. Adopt it through
	// Status, then verify the same process continues to own the same port.
	// The host consumes markers under its own prefix, so give it another one:
	// a refused command that ran anyway must leave its marker behind.
	cmd := exec.Command(bin, "persistent-host", marker+"-host", "127.0.0.1:"+strconv.Itoa(port))
	configureSysProcAttr(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	waitPortServing(t, port)
	status, err := ex.Status("ollama")
	if err != nil || !status.Running || !status.Healthy || status.Port != port {
		t.Fatalf("fixture engine was not observed on its port: %+v, %v", status, err)
	}
	assertServing := func(operation string) {
		t.Helper()
		if pid, image, ok := pidOnPort(port); !ok || pid != cmd.Process.Pid || !isOurEngineImage(image, bin) || !portServing(port) {
			t.Fatalf("%s: fixture engine no longer serves on its original port with PID %d", operation, cmd.Process.Pid)
		}
	}
	assertServing("before refusal")
	assertRefused("stop", ex.Stop("ollama"))
	assertServing("stop")
	assertRefused("restart", ex.Restart(t.Context(), "ollama"))
	assertServing("restart")
}

func TestWindowsE2EStdinCloseAfterRefusedStart(t *testing.T) {
	m := startStdinCloseFixture(t)
	send(t, m.stdin, 1, "engine:start", map[string]any{"engine": "ollama"})
	timeout := time.After(20 * time.Second)
	for {
		select {
		case f := <-m.frames:
			if string(f.ID) != "1" {
				continue
			}
			var reply RPCError
			if err := json.Unmarshal(f.Error, &reply); err != nil || reply.Message != engineUnsupportedMessage {
				t.Fatalf("start RPC did not return the expected unsupported message: %s", f.Error)
			}
			m.stop(t) // EOF must still make the process leave on its own, without a shutdown RPC.
			return
		case <-timeout:
			t.Fatal("timed out waiting for start refusal")
		}
	}
}
