// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"testing"
)

// loadWithOverrides builds a registry the same way buildRegistry does at
// startup: bundled manifests first, then the per-user override dir deep-merged
// on top. Used to prove a persisted port survives a "restart".
func loadWithOverrides(t *testing.T, overrideDir string) *Registry {
	t.Helper()
	reg := NewRegistry()
	if err := reg.LoadFS(bundledManifests, "manifests"); err != nil {
		t.Fatalf("LoadFS bundled: %v", err)
	}
	if err := reg.LoadOverrideDir(overrideDir); err != nil {
		t.Fatalf("LoadOverrideDir: %v", err)
	}
	return reg
}

func hostPort(t *testing.T, reg *Registry, engine string) int {
	t.Helper()
	m, ok := reg.Get(engine)
	if !ok {
		t.Fatalf("engine %q not in registry", engine)
	}
	p, ok := m.HostPlatform()
	if !ok {
		t.Fatalf("engine %q has no host platform block", engine)
	}
	return p.Runtime.Port
}

func newBundledExecutor(t *testing.T, overrideDir string) *Executor {
	t.Helper()
	reg := loadWithOverrides(t, overrideDir)
	ex := reconciledTestExecutor(NewExecutor(reg, NewReporter(nil), func(string, any) {}, privateDir(t)))
	ex.overrideDir = overrideDir
	return ex
}

func adoptedEngineFixture(t *testing.T, engine string, port int, rt Runtime) *Executor {
	t.Helper()
	m := testEngineManifest(fakeEngineForTest(t))
	m.Engine = engine
	m.DisplayName = engine
	for key, platform := range m.Platforms {
		platform.Runtime = rt
		m.Platforms[key] = platform
	}
	ex := newTestExecutor(t, m)
	ex.overrideDir = t.TempDir()
	st, err := ex.state(engine)
	if err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	st.installed = true
	st.running = true
	st.healthy = true
	st.adopted = true
	st.port = port
	st.mu.Unlock()
	return ex
}

func adoptedCommandEngineFixture(t *testing.T, engine string, port int) (*Executor, func() bool, func(int) bool) {
	t.Helper()
	dir := t.TempDir()
	stopMarker := filepath.Join(dir, "stopped-{port}")
	startMarker := filepath.Join(dir, "started-{port}")
	ex := adoptedEngineFixture(t, engine, port, Runtime{
		Mode:  "command",
		Port:  port,
		Start: [][]string{{fakeEngineForTest(t), "touch", startMarker}},
		Stop:  &StopSpec{Cmd: []string{fakeEngineForTest(t), "touch", stopMarker}},
	})
	return ex,
		func() bool { return fileExists(filepath.Join(dir, "stopped-"+strconv.Itoa(port))) },
		func(port int) bool { return fileExists(filepath.Join(dir, "started-"+strconv.Itoa(port))) }
}

func adoptedProcessEngineFixture(t *testing.T, engine string, port int) *Executor {
	t.Helper()
	return adoptedEngineFixture(t, engine, port, Runtime{
		Bin:  fakeEngineForTest(t),
		Port: port,
		Stop: &StopSpec{Signal: "term", GraceS: 3},
	})
}

func adoptedCommandEngineWithoutStopFixture(t *testing.T, engine string, port int) *Executor {
	t.Helper()
	return adoptedEngineFixture(t, engine, port, Runtime{
		Mode:  "command",
		Port:  port,
		Start: [][]string{{fakeEngineForTest(t), "echo", "up"}},
	})
}

// TestOverrideDeepMergePreservesBundled proves a partial port-only override
// file pins runtime.port while inheriting the rest of the bundled manifest
// (the single-source-of-truth merge that backs engine:set-port persistence).
func TestOverrideDeepMergePreservesBundled(t *testing.T) {
	dir := t.TempDir()
	override := []byte(`{"engine":"ollama","runtime":{"port":54321}}`)
	if err := os.WriteFile(filepath.Join(dir, "ollama.json"), override, 0o644); err != nil {
		t.Fatal(err)
	}
	reg := loadWithOverrides(t, dir)

	m, ok := reg.Get("ollama")
	if !ok {
		t.Fatal("ollama not loaded")
	}
	p, ok := m.HostPlatform()
	if !ok {
		t.Fatal("ollama has no host platform")
	}
	if p.Runtime.Port != 54321 {
		t.Errorf("override port: got %d, want 54321", p.Runtime.Port)
	}
	// Bundled fields untouched: the top-level runtime.args ["serve"] is
	// inherited by every platform, and the install fetch URL survives.
	if len(p.Runtime.Args) != 1 || p.Runtime.Args[0] != "serve" {
		t.Errorf("bundled runtime.args not preserved through merge: %v", p.Runtime.Args)
	}
	if p.Install == nil || p.Install.Fetch == nil || p.Install.Fetch.URL == "" {
		t.Errorf("bundled install fetch not preserved through merge: %+v", p.Install)
	}
}

// TestSetPortPersistsAndRestores covers the full engine:set-port contract for
// a bundled engine that isn't running: the chosen port is written as a
// manifest override and a fresh (startup-style) load comes back up on it.
func TestSetPortPersistsAndRestores(t *testing.T) {
	for _, tc := range []struct {
		engine  string
		port    int
		bundled int
	}{
		{"ollama", 12345, 11434},
		{"lmstudio", 4321, 1235},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			dir := t.TempDir()
			ex := newBundledExecutor(t, dir)

			st, err := ex.SetPort(context.Background(), tc.engine, tc.port)
			if err != nil {
				t.Fatalf("SetPort: %v", err)
			}
			if st.Port != tc.port {
				t.Errorf("returned status port: got %d, want %d", st.Port, tc.port)
			}

			// With no existing customizations, the override is a minimal port delta.
			data, err := os.ReadFile(filepath.Join(dir, tc.engine+".json"))
			if err != nil {
				t.Fatalf("override file not written: %v", err)
			}
			var got map[string]any
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("override file invalid JSON: %v", err)
			}
			rt, _ := got["runtime"].(map[string]any)
			if rt == nil || int(rt["port"].(float64)) != tc.port {
				t.Errorf("override file runtime.port: got %v, want %d", got["runtime"], tc.port)
			}

			// Restore: a fresh startup-style load comes up on the chosen port.
			if p := hostPort(t, loadWithOverrides(t, dir), tc.engine); p != tc.port {
				t.Errorf("restored port: got %d, want %d", p, tc.port)
			}

			// Reverting removes a port-only override, not unrelated customizations.
			if _, err := ex.SetPort(context.Background(), tc.engine, tc.bundled); err != nil {
				t.Fatalf("SetPort revert: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, tc.engine+".json")); !os.IsNotExist(err) {
				t.Errorf("override file should be removed when reverting to default, stat err = %v", err)
			}
			if p := hostPort(t, loadWithOverrides(t, dir), tc.engine); p != tc.bundled {
				t.Errorf("port after revert: got %d, want bundled default %d", p, tc.bundled)
			}
		})
	}
}

// A port change must not discard custom paths/env, either for the one-shot
// resolver or for a restarted manager loading its registry from disk.
func TestSetPortPreservesCustomOverrides(t *testing.T) {
	for _, tc := range []struct {
		name string
		port int
	}{
		{"new port", 34567},
		{"bundled default", 11434},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolutionRoot(t)
			custom := filepath.Join(t.TempDir(), "custom engine")
			resolutionFile(t, custom)
			dir, _ := userPaths()
			path := filepath.Join(dir, "ollama.json")
			platform := runtime.GOOS + "/" + runtime.GOARCH
			override := map[string]any{
				"engine": "ollama", "display_name": "Custom Ollama",
				"runtime": map[string]any{
					"port": 23456, "bind": "0.0.0.0",
					"env": map[string]string{"CUSTOM_ENGINE_ENV": "retained"},
				},
				"platforms":       map[string]any{platform: map[string]any{"detect": []string{custom}}},
				"custom_metadata": json.RawMessage(`{"large_number":9007199254740993}`),
			}
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := writeJSONAtomic(path, override); err != nil {
				t.Fatal(err)
			}
			ex := newBundledExecutor(t, dir)
			if _, err := ex.SetPort(context.Background(), "ollama", tc.port); err != nil {
				t.Fatal(err)
			}

			// Reload independently of the executor: this is the one-shot and
			// engine-manager restart boundary where the old implementation lost data.
			fresh := loadWithOverrides(t, dir)
			m, _ := fresh.Get("ollama")
			p, ok := m.HostPlatform()
			if !ok || !reflect.DeepEqual(p.Detect, []string{custom}) || p.Runtime.Env["CUSTOM_ENGINE_ENV"] != "retained" || p.Runtime.Port != tc.port || m.DisplayName != "Custom Ollama" {
				t.Errorf("reloaded registry lost overrides: name=%q platform=%+v", m.DisplayName, p)
			}
			got, err := resolveEngine(fresh, "ollama", runtime.GOOS, runtime.GOARCH)
			if err != nil {
				t.Errorf("fresh resolution: %v", err)
			} else if got.Path != custom || got.Env["CUSTOM_ENGINE_ENV"] != "retained" || got.Env["OLLAMA_HOST"] != "127.0.0.1:"+strconv.Itoa(tc.port) {
				t.Errorf("fresh resolution lost custom executable/env/port: %+v", got)
			}

			// Check the persisted document too, including unknown fields. Only
			// runtime.port may change; restoring the default removes that key.
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var persisted map[string]json.RawMessage
			if err := json.Unmarshal(data, &persisted); err != nil {
				t.Fatal(err)
			}
			var metadata struct {
				LargeNumber int64 `json:"large_number"`
			}
			if err := json.Unmarshal(persisted["custom_metadata"], &metadata); err != nil || metadata.LargeNumber != 9007199254740993 {
				t.Errorf("unknown field changed: %s, %v", persisted["custom_metadata"], err)
			}
			var rt map[string]json.RawMessage
			if err := json.Unmarshal(persisted["runtime"], &rt); err != nil {
				t.Fatal(err)
			}
			if _, pinned := rt["port"]; pinned != (tc.port != 11434) {
				t.Errorf("runtime.port pin present=%v, want %v", pinned, tc.port != 11434)
			}
			if string(rt["bind"]) != `"0.0.0.0"` {
				t.Errorf("unrelated runtime field changed: %s", rt["bind"])
			}
		})
	}
}

// A host-platform pin wins over top-level defaults on reload. Changing only
// the latter would leave both a restarted manager and the CLI on the old port.
func TestSetPortPlatformPinPreservesOverrides(t *testing.T) {
	for _, directRevert := range []bool{false, true} {
		t.Run("direct_revert="+strconv.FormatBool(directRevert), func(t *testing.T) {
			resolutionRoot(t)
			custom := filepath.Join(t.TempDir(), "custom engine")
			resolutionFile(t, custom)
			dir, _ := userPaths()
			path := filepath.Join(dir, "ollama.json")
			host := runtime.GOOS + "/" + runtime.GOARCH
			other := "windows/amd64"
			if host == other {
				other = "linux/amd64"
			}
			topRuntime := map[string]any{"port": 22222, "bind": "0.0.0.0"}
			hostRuntime := map[string]any{
				"port": 23456, "env": map[string]string{"CUSTOM_ENGINE_ENV": "retained"},
				"unknown": json.RawMessage(`{"large_number":9007199254740993}`),
			}
			override := map[string]any{
				"engine": "ollama", "display_name": "Custom Ollama",
				"runtime": topRuntime,
				"platforms": map[string]any{
					host:  map[string]any{"detect": []string{custom}, "runtime": hostRuntime},
					other: json.RawMessage(`{"runtime":{"port":45678},"unknown":{"keep":true}}`),
				},
				"custom_metadata": json.RawMessage(`{"large_number":9007199254740993}`),
			}
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := writeJSONAtomic(path, override); err != nil {
				t.Fatal(err)
			}
			ex := newBundledExecutor(t, dir)
			if got := hostPort(t, ex.reg, "ollama"); got != 23456 {
				t.Fatalf("fixture port = %d, want 23456", got)
			}
			ports := []int{34567, 11434}
			if directRevert {
				ports = []int{11434}
			}
			for _, port := range ports {
				status, err := ex.SetPort(context.Background(), "ollama", port)
				if err != nil {
					t.Fatal(err)
				}
				if status.Port != port {
					t.Errorf("status port = %d, want %d", status.Port, port)
				}
				fresh := loadWithOverrides(t, dir)
				if got := hostPort(t, fresh, "ollama"); got != port {
					t.Errorf("fresh registry port = %d, want %d", got, port)
				}
				resolved, err := resolveEngine(fresh, "ollama", runtime.GOOS, runtime.GOARCH)
				if err != nil {
					t.Fatal(err)
				}
				if resolved.Path != custom || resolved.Env["CUSTOM_ENGINE_ENV"] != "retained" || resolved.Env["OLLAMA_HOST"] != "127.0.0.1:"+strconv.Itoa(port) {
					t.Errorf("fresh resolution for port %d: %+v", port, resolved)
				}
				// Update the independent expected document: setting a platform
				// pin must not change the top-level pin; reverting removes both.
				hostRuntime["port"] = port
				if port == 11434 {
					delete(hostRuntime, "port")
					delete(topRuntime, "port")
				}
				assertPortOverride(t, path, override)
			}
		})
	}
}

// Compare the entire persisted document, including unknown large numbers,
// without depending on JSON formatting or losing precision through float64.
func assertPortOverride(t *testing.T, path string, want map[string]any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	decode := func(data []byte) any {
		d := json.NewDecoder(bytes.NewReader(data))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if !reflect.DeepEqual(decode(data), decode(expected)) {
		t.Errorf("persisted override = %s, want %s", data, expected)
	}
}

func TestSetPortPlatformPinPrunesOnlyEmptiedObjects(t *testing.T) {
	host := runtime.GOOS + "/" + runtime.GOARCH
	for _, tc := range []struct {
		name     string
		top      map[string]any
		platform map[string]any
		want     map[string]any // nil means the port-only file must disappear
	}{
		{"port only", map[string]any{"port": 22222}, map[string]any{"runtime": map[string]any{"port": 23456}}, nil},
		{"keep platform fields", nil, map[string]any{"runtime": map[string]any{"port": 23456}, "unknown": true},
			map[string]any{"engine": "ollama", "platforms": map[string]any{host: map[string]any{"unknown": true}}}},
		{"keep preexisting empty runtime", map[string]any{}, map[string]any{"runtime": map[string]any{"port": 23456}},
			map[string]any{"engine": "ollama", "runtime": map[string]any{}}},
		{"keep preexisting empty platform runtime", map[string]any{"port": 22222}, map[string]any{"runtime": map[string]any{}},
			map[string]any{"engine": "ollama", "platforms": map[string]any{host: map[string]any{"runtime": map[string]any{}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "ollama.json")
			override := map[string]any{"engine": "ollama", "platforms": map[string]any{host: tc.platform}}
			if tc.top != nil {
				override["runtime"] = tc.top
			}
			if err := writeJSONAtomic(path, override); err != nil {
				t.Fatal(err)
			}
			ex := newBundledExecutor(t, dir)
			if _, err := ex.SetPort(context.Background(), "ollama", 11434); err != nil {
				t.Fatal(err)
			}
			if got := hostPort(t, loadWithOverrides(t, dir), "ollama"); got != 11434 {
				t.Errorf("fresh port = %d, want bundled default 11434", got)
			}
			if tc.want == nil {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("port-only override not removed: %v", err)
				}
			} else {
				assertPortOverride(t, path, tc.want)
			}
		})
	}
}

func TestSetPortDoesNotClobberInvalidOverride(t *testing.T) {
	for _, invalid := range []string{`{"engine":"ollama",`, `{"engine":"ollama","runtime":"invalid"}`} {
		t.Run(invalid, func(t *testing.T) {
			dir := t.TempDir()
			ex := newBundledExecutor(t, dir)
			path := filepath.Join(dir, "ollama.json")
			if err := os.WriteFile(path, []byte(invalid), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, port := range []int{34567, 11434} {
				if _, err := ex.SetPort(context.Background(), "ollama", port); err == nil {
					t.Errorf("SetPort(%d) accepted unreadable override", port)
				}
				data, err := os.ReadFile(path)
				if err != nil || string(data) != invalid {
					t.Fatalf("SetPort(%d) clobbered invalid override: %q, %v", port, data, err)
				}
			}
		})
	}
}

// TestSetPortRejectsOutOfRange guards the validation boundary.
func TestSetPortRejectsOutOfRange(t *testing.T) {
	ex := newBundledExecutor(t, t.TempDir())
	for _, bad := range []int{0, -1, 70000} {
		if _, err := ex.SetPort(context.Background(), "ollama", bad); err == nil {
			t.Errorf("SetPort(%d) should have been rejected", bad)
		}
	}
}

func TestSetPortMovesAdoptedCommandEngine(t *testing.T) {
	ex, stopped, started := adoptedCommandEngineFixture(t, "lmstudio", 1234)
	status, err := ex.SetPort(context.Background(), "lmstudio", 1235)
	if err != nil {
		t.Fatal(err)
	}
	if !stopped() || !started(1235) {
		t.Fatal("identified command engine was not stopped on 1234 and restarted on 1235")
	}
	if status.Port != 1235 || !status.Running {
		t.Fatalf("moved status = %+v, want running on 1235", status)
	}
}

func TestSetPortStillRejectsAdoptedProcessEngine(t *testing.T) {
	ex := adoptedProcessEngineFixture(t, "ollama", 11434)
	if _, err := ex.SetPort(context.Background(), "ollama", 11435); err == nil {
		t.Fatal("adopted process engine unexpectedly moved")
	}
	if status, err := ex.Status("ollama"); err != nil || status.Port != 11434 || !status.Running {
		t.Fatalf("rejected process engine changed: status=%+v err=%v", status, err)
	}
	if _, err := os.Stat(filepath.Join(ex.overrideDir, "ollama.json")); !os.IsNotExist(err) {
		t.Fatalf("rejected process engine persisted an override: %v", err)
	}
}

func TestSetPortRejectsCommandEngineWithoutStopCommand(t *testing.T) {
	ex := adoptedCommandEngineWithoutStopFixture(t, "lmstudio", 1234)
	if _, err := ex.SetPort(context.Background(), "lmstudio", 1235); err == nil {
		t.Fatal("command engine without official stop unexpectedly moved")
	}
	if status, err := ex.Status("lmstudio"); err != nil || status.Port != 1234 || !status.Running {
		t.Fatalf("rejected command engine changed: status=%+v err=%v", status, err)
	}
	if _, err := os.Stat(filepath.Join(ex.overrideDir, "external.json")); !os.IsNotExist(err) {
		t.Fatalf("rejected command engine persisted an override: %v", err)
	}
}

func TestSetPortRestartsOldPortWhenPersistenceFails(t *testing.T) {
	ex, stopped, started := adoptedCommandEngineFixture(t, "lmstudio", 1234)
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocked, []byte("blocked"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Only the save fails: the settings are readable when the change begins.
	old := installOpPoint
	t.Cleanup(func() { installOpPoint = old })
	installOpPoint = func(p string) {
		old(p)
		if p == "saving" {
			ex.overrideDir = blocked
		}
	}

	if _, err := ex.SetPort(context.Background(), "lmstudio", 1235); err == nil {
		t.Fatal("expected persistence failure")
	}
	if !stopped() || !started(1234) || started(1235) {
		t.Fatal("persistence failure did not stop and restore the engine on 1234")
	}
	if status, err := ex.Status("lmstudio"); err != nil || status.Port != 1234 || !status.Running {
		t.Fatalf("restored status = %+v err=%v, want running on 1234", status, err)
	}
}
