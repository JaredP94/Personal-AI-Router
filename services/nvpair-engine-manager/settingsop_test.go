// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

func allowAdmit(context.Context) error          { return nil }
func allowSettle(context.Context, string) error { return nil }

// setPort runs before where a port change is about to save.
func (f *opFix) setPort(ctx context.Context, engine string, port int, before func(context.Context) error) (EngineStatus, error) {
	old := installOpPoint
	installOpPoint = func(p string) {
		old(p)
		if p == "saving" {
			_ = before(ctx)
		}
	}
	defer func() { installOpPoint = old }()
	return f.e.SetPort(ctx, engine, port)
}

// cancelPort gives a port change up just before it saves.
func (f *opFix) cancelPort(port int) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := f.setPort(ctx, "ollama", port, func(context.Context) error { cancel(); return nil })
	return err
}

// spoilOverride returns an admit that writes an unusable override file, after
// the override check has passed.
func (f *opFix) spoilOverride() func(context.Context) error {
	return func(context.Context) error {
		if err := os.WriteFile(f.overridePath("ollama"), []byte(`{"engine":"wrong"}`), 0o600); err != nil {
			f.t.Fatal("spoil override")
		}
		return nil
	}
}

// effects is what the fixture saw, without the grant asked before any lock and
// installStartOp finding the engine installed, which precedes its launch.
func (f *opFix) effects() string {
	var lines []string
	for _, line := range strings.Split(f.seen(), "\n") {
		if !strings.HasPrefix(line, "prepare-start") && !strings.HasPrefix(line, "already-installed") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

func newSettingsFix(t *testing.T) *opFix {
	t.Helper()
	f := newLifeFix(t)
	f.e.overrideDir = f.root + "/overrides"
	if err := os.MkdirAll(f.e.overrideDir, 0o700); err != nil {
		t.Fatal("override dir")
	}
	f.want("ollama", "on")
	f.want("lmstudio", "on")
	f.want("llamacpp", "on")
	f.want("omlx", "on")
	f.enableEditableOllama()
	return f
}

// enableEditableOllama also gives the registry the bundled bytes the loader
// resolves override files onto, with the same editable definition.
func (f *opFix) enableEditableOllama() {
	f.t.Helper()
	policy := &EditableLaunch{
		FixedArgs: []string{},
		Controls: []LaunchControl{
			{Env: []string{"PAIR_PORT"}, Value: "{server.port}"},
			{Env: []string{"PAIR_HOST"}, Value: "{server.host}"},
		},
	}
	f.state("ollama").plat.Runtime.EditableLaunch = policy
	for _, name := range allEngines {
		data, err := os.ReadFile(f.root + "/manifests/" + name + ".json")
		if err != nil {
			f.t.Fatal("read manifest")
		}
		if name == "ollama" {
			var m map[string]any
			if err := json.Unmarshal(data, &m); err != nil {
				f.t.Fatal("decode manifest")
			}
			host := m["platforms"].(map[string]any)[runtime.GOOS+"/"+runtime.GOARCH].(map[string]any)
			host["runtime"].(map[string]any)["editable_launch"] = policy
			if data, err = json.Marshal(m); err != nil {
				f.t.Fatal("encode manifest")
			}
		}
		f.e.reg.bundledRaw[name] = data
	}
}

func (f *opFix) installOllamaWrapper() {
	f.t.Helper()
	f.ready("ollama")
	exe, err := os.Executable()
	if err != nil {
		f.t.Fatal("no executable")
	}
	script := "#!/bin/sh\n" +
		"printf 'ollama-args:%s\\n' \"$*\" >> '" + f.ctl + "/seen'\n" +
		"exec '" + exe + "' -test.run='^TestInstallOpEngine$' -- engine ollama \"${PAIR_PORT:-$1}\"\n"
	bin := f.dir("ollama") + "/Ollama.app/bin/ollama"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		f.t.Fatal("write ollama wrapper")
	}
	f.forget()
}

func (f *opFix) installLMSActions(restartAfter bool) {
	f.t.Helper()
	f.ready("lmstudio")
	exe, err := os.Executable()
	if err != nil {
		f.t.Fatal("no executable")
	}
	lms := f.home + "/.lmstudio/bin/lms"
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"ps\" ]; then echo '[]'; exit 0; fi\n" +
		"if [ \"$1\" = \"start\" ] || [ \"$1\" = \"stop\" ]; then\n" +
		"  exec '" + exe + "' -test.run='^TestInstallOpEngine$' -- engine lmstudio \"$@\"\n" +
		"fi\n" +
		"printf 'lms-%s:%s\\n' \"$1\" \"$2\" >> '" + f.ctl + "/seen'\n"
	if err := os.WriteFile(lms, []byte(script), 0o700); err != nil {
		f.t.Fatal("write lms wrapper")
	}
	st := f.state("lmstudio")
	st.manifest.Actions = map[string]Action{
		"load_model":   {Cmd: []string{lms, "load", "{model}"}},
		"unload_model": {Cmd: []string{lms, "unload", "{model}"}},
		"delete_model": {Cmd: []string{lms, "delete", "{model}"}, RestartAfter: restartAfter},
	}
	f.forget()
}

func (f *opFix) overridePath(engine string) string {
	return filepath.Join(f.e.overrideDir, engine+".json")
}

func (f *opFix) overrideContent(engine string) string {
	data, err := os.ReadFile(f.overridePath(engine))
	if err != nil {
		return ""
	}
	return string(data)
}

func (f *opFix) settingsSnapshot(engine string) string {
	st := f.state(engine)
	st.mu.Lock()
	defer st.mu.Unlock()
	args := "nil"
	if st.plat.Runtime.LaunchArgs != nil {
		args = strings.Join(*st.plat.Runtime.LaunchArgs, " ")
	}
	env := "nil"
	if st.plat.Runtime.LaunchEnv != nil {
		env = strings.Join(*st.plat.Runtime.LaunchEnv, " ")
	}
	return fmt.Sprintf("running=%t adopted=%t port=%d rtPort=%d bind=%s args=%s env=%s",
		st.running, st.adopted, st.port, st.plat.Runtime.Port, st.bind, args, env)
}

func (f *opFix) waitPeerExit(cmd *exec.Cmd) int {
	f.t.Helper()
	err := cmd.Wait()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	f.t.Fatalf("peer wait error: %s", plain(err))
	return -1
}

func (f *opFix) mustStartOllama() {
	f.t.Helper()
	if err := f.e.StartWith(context.Background(), "ollama", startOpts{}); err != nil {
		f.t.Fatalf("start ollama: %s", plain(err))
	}
	awaitOp(f.t, "ollama serving", func() bool { return f.serving("ollama") })
}

func (f *opFix) mustStartLMS() {
	f.t.Helper()
	if err := f.e.StartWith(context.Background(), "lmstudio", startOpts{}); err != nil {
		f.t.Fatalf("start lmstudio: %s", plain(err))
	}
	awaitOp(f.t, "lmstudio serving", func() bool { return f.serving("lmstudio") })
}

func (f *opFix) addGenericRestartAction(engine string) Action {
	act := Action{
		Cmd:          []string{"/bin/sh", "-c", "printf 'action-" + engine + "\\n' >> '" + f.ctl + "/seen'"},
		RestartAfter: true,
	}
	st := f.state(engine)
	if st.manifest.Actions == nil {
		st.manifest.Actions = map[string]Action{}
	}
	st.manifest.Actions["custom_restart"] = act
	return act
}

func (f *opFix) portOpen(engine string, port int) bool {
	orig := f.ports[engine]
	f.ports[engine] = port
	ok := f.serving(engine)
	f.ports[engine] = orig
	return ok
}

func (f *opFix) stopEnginesOnPorts(engine string, ports ...int) {
	f.t.Helper()
	f.set("quit")
	for _, p := range ports {
		awaitOp(f.t, fmt.Sprintf("%s port %d down", engine, p), func() bool { return !f.portOpen(engine, p) })
	}
}

func (f *opFix) norm(s string, oldPort, newPort int) string {
	s = strings.ReplaceAll(s, f.root, "<ROOT>")
	if newPort > 0 && newPort != oldPort {
		s = strings.ReplaceAll(s, strconv.Itoa(newPort), "<NEW>")
	}
	if oldPort > 0 {
		s = strings.ReplaceAll(s, strconv.Itoa(oldPort), "<OLD>")
	}
	return s
}

func (f *opFix) fullErr(err error, oldPort, newPort int) string {
	if err == nil {
		return "nil"
	}
	return f.norm(err.Error(), oldPort, newPort)
}

func (f *opFix) startRealInstallPeer(engine string) func() {
	f.t.Helper()
	exe, err := os.Executable()
	if err != nil {
		f.t.Fatal("no executable")
	}
	for _, name := range []string{"at", "started", "release", "ticks", "ended"} {
		_ = os.Remove(f.ctl + "/" + name)
	}
	f.set("hang-" + engine)
	cmd := exec.Command(exe, "-test.run=^TestInstallOpManager$", "--", "manager", "install", engine, "writing")
	if err := cmd.Start(); err != nil {
		f.t.Fatalf("start manager for %s: %s", engine, plain(err))
	}
	cleaned := false
	cleanup := func() {
		if cleaned {
			return
		}
		cleaned = true
		defer func() {
			_ = os.Remove(f.ctl + "/hang-" + engine)
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}()
		f.set("release")
		awaitOp(f.t, "child ended for "+engine, func() bool { return f.flag("ended") })
	}
	f.t.Cleanup(cleanup)
	awaitOp(f.t, "child started for "+engine, func() bool { return f.flag("started") })
	return cleanup
}

func (f *opFix) installEmitHook() *atomic.Pointer[func(method string, params any)] {
	var fn atomic.Pointer[func(method string, params any)]
	origEmit := f.e.emit
	f.e.emit = func(method string, params any) {
		if origEmit != nil {
			origEmit(method, params)
		}
		if cb := fn.Load(); cb != nil {
			(*cb)(method, params)
		}
	}
	return &fn
}

func (f *opFix) seedValidLoadProfile(t *testing.T, model string) (string, []byte) {
	t.Helper()
	profileFile := filepath.Join(f.base, "lmstudio-load-profiles.json")
	profileBytes := []byte(`{"revision":1,"profiles":{"` + model + `":{"revision":1,"loadText":""}}}`)
	writeFileChecked(t, profileFile, profileBytes, 0o600)
	state, err := f.e.readLoadProfiles()
	if err != nil {
		t.Fatalf("seeded load profile unreadable: %s", plain(err))
	}
	if _, ok := state.Profiles[model]; !ok {
		t.Fatalf("seeded load profile missing %q: %+v", model, state.Profiles)
	}
	return profileFile, profileBytes
}

func (f *opFix) setLMSDeleteRemovePath(modelsRoot string, restartAfter bool) string {
	st := f.state("lmstudio")
	st.manifest.Actions["delete_model"] = Action{
		RemovePath: &ActionRemovePath{
			Root: modelsRoot,
			Path: filepath.Join(modelsRoot, "{model}"),
		},
		RestartAfter: restartAfter,
	}
	modelDir := filepath.Join(modelsRoot, "demo", "m")
	writeFileChecked(f.t.(*testing.T), filepath.Join(modelDir, "weights.gguf"), []byte("lms-model"), 0o600)
	return modelDir
}

func (f *opFix) assertLocksFree(engine string) {
	f.t.Helper()
	st := f.state(engine)
	if !st.opMu.TryLock() {
		f.t.Fatalf("%s opMu still held", engine)
	}
	st.opMu.Unlock()
	held, err := enginecoord.TryLock(f.base, mustResource(engine))
	if err != nil {
		f.t.Fatalf("%s engine lock still held: %s", engine, plain(err))
	}
	if err := held.Close(); err != nil {
		f.t.Fatalf("%s close engine lock: %s", engine, plain(err))
	}
}

func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func writeFileChecked(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readBytesIfExists(path string) []byte {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return data
}

func TestSettingsOpSharedBodies(t *testing.T) {
	type outcome struct {
		errText  string
		result   string
		override string
		snap     string
		oldOpen  bool
		newOpen  bool
		seen     string
		rebinds  int
	}
	runSetPort := func(t *testing.T, running, failWrite bool) outcome {
		f := newSettingsFix(t)
		f.installOllamaWrapper()
		oldPort := f.ports["ollama"]
		if running {
			f.mustStartOllama()
		}
		newPort := fixturePort(t)
		t.Cleanup(func() {
			f.stopEnginesOnPorts("ollama", oldPort, newPort)
		})
		admit := allowAdmit
		if failWrite {
			admit = f.spoilOverride()
		}
		beforeIntent := f.saved()
		beforeSeen := f.seen()
		status, err := f.setPort(context.Background(), "ollama", newPort, admit)
		if f.saved() != beforeIntent {
			t.Fatalf("intent changed: got %q want %q", f.saved(), beforeIntent)
		}
		out := outcome{
			errText:  f.fullErr(err, oldPort, newPort),
			result:   f.norm(fmt.Sprintf("running=%t port=%d", status.Running, status.Port), oldPort, newPort),
			override: f.norm(f.overrideContent("ollama"), oldPort, newPort),
			snap:     f.norm(f.settingsSnapshot("ollama"), oldPort, newPort),
			oldOpen:  f.portOpen("ollama", oldPort),
			newOpen:  f.portOpen("ollama", newPort),
			seen:     f.norm(strings.TrimPrefix(f.seen(), beforeSeen), oldPort, newPort),
		}
		f.assertLocksFree("ollama")
		return out
	}

	for _, tc := range []struct {
		name      string
		running   bool
		failWrite bool
	}{
		{"port-stopped", false, false},
		{"port-running", true, false},
		{"port-write-fail", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newOut := runSetPort(t, tc.running, tc.failWrite)
			sigCount := strings.Count(newOut.seen, "signal-ollama")
			serveCount := strings.Count(newOut.seen, "serve-ollama")
			switch tc.name {
			case "port-stopped":
				if newOut.errText != "nil" || newOut.oldOpen || newOut.newOpen || !strings.Contains(newOut.override, "<NEW>") || newOut.rebinds != 0 || sigCount != 0 || serveCount != 0 {
					t.Fatalf("port-stopped concrete outcome mismatch: %+v sig=%d serve=%d", newOut, sigCount, serveCount)
				}
			case "port-running":
				if newOut.errText != "nil" || newOut.oldOpen || !newOut.newOpen || !strings.Contains(newOut.override, "<NEW>") || newOut.rebinds != 0 || sigCount != 1 || serveCount != 1 {
					t.Fatalf("port-running concrete outcome mismatch: %+v sig=%d serve=%d", newOut, sigCount, serveCount)
				}
			case "port-write-fail":
				if !strings.Contains(newOut.errText, "override engine does not match") || !newOut.oldOpen || newOut.newOpen || newOut.override != `{"engine":"wrong"}` || newOut.rebinds != 0 || sigCount != 1 || serveCount != 1 {
					t.Fatalf("port-write-fail concrete outcome mismatch: %+v sig=%d serve=%d", newOut, sigCount, serveCount)
				}
			}
		})
	}

	runConfigure := func(t *testing.T, mode string) outcome {
		f := newSettingsFix(t)
		f.installOllamaWrapper()
		oldPort := f.ports["ollama"]
		if mode != "stopped" && mode != "unchanged" {
			f.mustStartOllama()
		}
		newPort := oldPort
		launchText := ""
		if mode != "unchanged" {
			newPort = fixturePort(t)
			launchText = "--ctx-size 4096"
		}
		t.Cleanup(func() {
			f.stopEnginesOnPorts("ollama", oldPort, newPort)
		})
		admit := allowAdmit
		if mode == "write-fail" {
			admit = f.spoilOverride()
		}
		if mode == "start-fail" || mode == "comp-fail" || mode == "rollback-rebind-fail" {
			f.set("crash-ollama")
		}
		rebinds := 0
		rebind := func(_ context.Context, rollback bool) error {
			rebinds++
			if !rollback && mode == "rebind-fail" {
				return errors.New("rebind boom")
			}
			if rollback && mode == "start-fail" {
				_ = os.Remove(f.ctl + "/crash-ollama")
			}
			if rollback && mode == "rollback-rebind-fail" {
				return errors.New("rollback boom")
			}
			return nil
		}
		beforeIntent := f.saved()
		beforeSeen := f.seen()
		cfg := settings.Configure{
			Engine:      "ollama",
			OperationID: "op-1",
			Settings: settings.Config{
				ServerPort: newPort,
				ProxyPort:  fixturePort(t),
				LaunchText: launchText,
			},
		}
		var (
			res settings.LaunchState
			err error
		)
		res, err = f.e.ConfigureLaunch(context.Background(), cfg, rebind, admit, allowSettle)
		if f.saved() != beforeIntent {
			t.Fatalf("intent changed: got %q want %q", f.saved(), beforeIntent)
		}
		out := outcome{
			errText:  f.fullErr(err, oldPort, newPort),
			result:   f.norm(fmt.Sprintf("running=%t serverPort=%d effPort=%d launchText=%q", res.Running, res.ServerPort, res.EffectivePort, res.LaunchText), oldPort, newPort),
			override: f.norm(f.overrideContent("ollama"), oldPort, newPort),
			snap:     f.norm(f.settingsSnapshot("ollama"), oldPort, newPort),
			oldOpen:  f.portOpen("ollama", oldPort),
			newOpen:  f.portOpen("ollama", newPort),
			seen:     f.norm(strings.TrimPrefix(f.seen(), beforeSeen), oldPort, newPort),
			rebinds:  rebinds,
		}
		f.assertLocksFree("ollama")
		return out
	}

	for _, mode := range []string{"stopped", "running", "unchanged", "write-fail", "rebind-fail", "start-fail", "comp-fail", "rollback-rebind-fail"} {
		t.Run("launch-"+mode, func(t *testing.T) {
			newOut := runConfigure(t, mode)
			sigCount := strings.Count(newOut.seen, "signal-ollama")
			serveCount := strings.Count(newOut.seen, "serve-ollama")
			switch mode {
			case "stopped":
				if newOut.errText != "nil" || newOut.oldOpen || newOut.newOpen || !strings.Contains(newOut.override, "<NEW>") || !strings.Contains(newOut.override, "--ctx-size") || newOut.rebinds != 1 || sigCount != 0 || serveCount != 0 {
					t.Fatalf("launch-stopped concrete outcome mismatch: %+v sig=%d serve=%d", newOut, sigCount, serveCount)
				}
			case "running":
				if newOut.errText != "nil" || newOut.oldOpen || !newOut.newOpen || !strings.Contains(newOut.override, "<NEW>") || !strings.Contains(newOut.override, "--ctx-size") || newOut.rebinds != 1 || sigCount != 1 || serveCount != 1 {
					t.Fatalf("launch-running concrete outcome mismatch: %+v sig=%d serve=%d", newOut, sigCount, serveCount)
				}
			case "unchanged":
				if newOut.errText != "nil" || newOut.oldOpen || newOut.newOpen || newOut.rebinds != 1 || sigCount != 0 || serveCount != 0 {
					t.Fatalf("launch-unchanged concrete outcome mismatch: %+v sig=%d serve=%d", newOut, sigCount, serveCount)
				}
			case "write-fail":
				if !strings.Contains(newOut.errText, "previous settings were restored") || !newOut.oldOpen || newOut.newOpen || newOut.override != `{"engine":"wrong"}` || newOut.rebinds != 1 || sigCount != 1 || serveCount != 1 {
					t.Fatalf("launch-write-fail concrete outcome mismatch: %+v sig=%d serve=%d", newOut, sigCount, serveCount)
				}
			case "rebind-fail":
				if !strings.Contains(newOut.errText, "previous settings were restored") || !newOut.oldOpen || newOut.newOpen || newOut.override != "" || newOut.rebinds != 2 || sigCount != 1 || serveCount != 1 {
					t.Fatalf("launch-rebind-fail concrete outcome mismatch: %+v sig=%d serve=%d", newOut, sigCount, serveCount)
				}
			case "start-fail":
				if !strings.Contains(newOut.errText, "previous settings were restored") || !newOut.oldOpen || newOut.newOpen || newOut.override != "" || newOut.rebinds != 2 || sigCount < 1 || serveCount != 2 {
					t.Fatalf("launch-start-fail concrete outcome mismatch: %+v sig=%d serve=%d", newOut, sigCount, serveCount)
				}
			case "comp-fail":
				if !strings.Contains(newOut.errText, "left stopped") || newOut.oldOpen || newOut.newOpen || newOut.override != "" || newOut.rebinds != 2 || serveCount != 2 {
					t.Fatalf("launch-comp-fail concrete outcome mismatch: %+v sig=%d serve=%d", newOut, sigCount, serveCount)
				}
			case "rollback-rebind-fail":
				if !strings.Contains(newOut.errText, "left stopped") || newOut.oldOpen || newOut.newOpen || newOut.override != "" || newOut.rebinds != 2 || serveCount != 1 {
					t.Fatalf("launch-rollback-rebind-fail concrete outcome mismatch: %+v sig=%d serve=%d", newOut, sigCount, serveCount)
				}
			}
		})
	}
}

func TestSettingsOpSetPortRefusedLaunch(t *testing.T) {
	f := newSettingsFix(t)
	f.installOllamaWrapper()
	emitHook := f.installEmitHook()
	oldPort := f.ports["ollama"]
	newPort := fixturePort(t)
	f.mustStartOllama()
	t.Cleanup(func() {
		f.stopEnginesOnPorts("ollama", oldPort, newPort)
	})
	var emitted atomic.Int32
	onEmit := func(method string, _ any) {
		if method == "engine:state-changed" {
			emitted.Add(1)
		}
	}
	emitHook.Store(&onEmit)
	ctx, err := f.e.prepareStart(context.Background(), "ollama")
	if err != nil {
		t.Fatalf("prepareStart: %s", plain(err))
	}
	st := f.state("ollama")
	st.lockOperation()
	defer st.unlockOperation()
	wantCause := errors.New("desired state changed to off")
	_, err = f.e.setPortLocked(ctx, st, "ollama", newPort, func() error {
		emitted.Store(0)
		return wantCause
	}, func() {})
	if !errors.Is(err, wantCause) {
		t.Fatalf("P2 setPortLocked: want wrapped cause, got %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "saved") || !strings.Contains(err.Error(), "left stopped") {
		t.Fatalf("P2 setPortLocked: error must say port saved and left stopped, got %v", err)
	}
	if emitted.Load() == 0 {
		t.Fatal("P2 setPortLocked: emitState was not called")
	}
	st.mu.Lock()
	gotPort, gotRTPort := st.port, st.plat.Runtime.Port
	st.mu.Unlock()
	if gotPort != newPort || gotRTPort != newPort {
		t.Fatalf("P2 setPortLocked: port not kept: st.port=%d rtPort=%d want=%d", gotPort, gotRTPort, newPort)
	}
	if f.portOpen("ollama", oldPort) || f.portOpen("ollama", newPort) {
		t.Fatal("P2 setPortLocked: engine must remain stopped")
	}
}

func TestSettingsOpBusyFromPeer(t *testing.T) {
	f := newSettingsFix(t)
	f.installOllamaWrapper()
	f.installLMSActions(true)
	f.addGenericRestartAction("ollama")
	oldOllamaPort := f.ports["ollama"]
	oldLMSPort := f.ports["lmstudio"]
	newLMSPort := fixturePort(t)
	t.Cleanup(func() {
		f.stopEnginesOnPorts("ollama", oldOllamaPort)
		f.stopEnginesOnPorts("lmstudio", oldLMSPort, newLMSPort)
	})

	// installOp refuses to run when portInUse, so start the real install peer
	// with the detect binary absent and the engine stopped (reported in Q2).
	if err := os.Remove(f.dir("ollama") + "/Ollama.app/bin/ollama"); err != nil {
		t.Fatalf("remove ollama binary: %v", err)
	}
	modelsRoot := filepath.Join(f.home, ".lmstudio", "models")
	modelDir := f.setLMSDeleteRemovePath(modelsRoot, true)
	profileFile, _ := f.seedValidLoadProfile(t, "demo/m")

	var callbackCount atomic.Int32
	emitHook := f.installEmitHook()
	onEmit := func(string, any) {
		callbackCount.Add(1)
	}
	emitHook.Store(&onEmit)

	releaseOllama := f.startRealInstallPeer("ollama")
	ollamaRecPath := f.base + "/engine-operation-ollama.json"
	beforeIntent := f.saved()
	beforeOverride := f.overrideContent("ollama")
	beforeSnap := f.settingsSnapshot("ollama")
	beforeRec := readBytesIfExists(ollamaRecPath)
	beforeProfiles := readBytesIfExists(profileFile)
	beforeReporter := len(f.e.reporter.snapshot())
	beforeSeen := f.seen()
	beforeCB := callbackCount.Load()
	rebindCalled := false

	_, err := f.e.SetPort(context.Background(), "ollama", fixturePort(t))
	if !errors.Is(err, enginecoord.ErrBusy) {
		t.Fatalf("setPortOp: want ErrBusy, got %s", plain(err))
	}
	_, err = f.e.ConfigureLaunch(context.Background(), settings.Configure{
		Engine:      "ollama",
		OperationID: "op-busy",
		Settings:    settings.Config{ServerPort: fixturePort(t), ProxyPort: fixturePort(t), LaunchText: "--busy"},
	}, func(context.Context, bool) error { rebindCalled = true; return nil }, allowAdmit, allowSettle)
	if !errors.Is(err, enginecoord.ErrBusy) || rebindCalled {
		t.Fatalf("ConfigureLaunch: want ErrBusy and no rebind, got %s rebind=%t", plain(err), rebindCalled)
	}
	err = f.e.restartAfterAction(context.Background(), f.state("ollama"), "ollama", "custom_restart")
	if !errors.Is(err, enginecoord.ErrBusy) {
		t.Fatalf("restartAfterActionOp: want ErrBusy, got %s", plain(err))
	}
	addedSeen := strings.TrimPrefix(f.seen(), beforeSeen)
	for _, bad := range []string{"signal-", "serve-", "stopcmd-", "startcmd-", "lms-", "action-", "ollama-args:"} {
		if strings.Contains(addedSeen, bad) {
			t.Fatalf("busy ollama op had effect %q: %s", bad, addedSeen)
		}
	}
	if f.saved() != beforeIntent ||
		f.overrideContent("ollama") != beforeOverride ||
		f.settingsSnapshot("ollama") != beforeSnap ||
		!bytes.Equal(readBytesIfExists(ollamaRecPath), beforeRec) ||
		!bytes.Equal(readBytesIfExists(profileFile), beforeProfiles) ||
		len(f.e.reporter.snapshot()) != beforeReporter ||
		callbackCount.Load() != beforeCB ||
		f.portOpen("ollama", oldOllamaPort) {
		t.Fatalf("busy ollama op mutated state: snap=%q seen=%s", f.settingsSnapshot("ollama"), addedSeen)
	}

	// Independent engine can still change while ollama is locked in a real install.
	if _, err := f.e.SetPort(context.Background(), "lmstudio", newLMSPort); err != nil {
		t.Fatalf("lmstudio setPortOp blocked by ollama peer: %s", plain(err))
	}
	releaseOllama()
	f.assertLocksFree("ollama")

	// Hold lmstudio in a real install (stopped, as installOp requires !portInUse).
	if err := os.Remove(f.home + "/.lmstudio/bin/lms"); err != nil {
		t.Fatalf("remove lms binary: %v", err)
	}
	releaseLMS := f.startRealInstallPeer("lmstudio")
	defer releaseLMS()

	lmsRecPath := f.base + "/engine-operation-lmstudio.json"
	beforeLMSRec := readBytesIfExists(lmsRecPath)
	beforeLMSIntent := f.saved()
	beforeLMSSeen := f.seen()
	beforeLMSCB := callbackCount.Load()
	beforeLMSProfiles := readBytesIfExists(profileFile)
	beforeLMSModel := readBytesIfExists(filepath.Join(modelDir, "weights.gguf"))

	for _, action := range []string{"load_model", "unload_model", "delete_model"} {
		_, err = f.e.lmsModelAction(context.Background(), f.state("lmstudio"), action, f.state("lmstudio").manifest.Actions[action], json.RawMessage(`{"model":"demo/m"}`))
		if !errors.Is(err, enginecoord.ErrBusy) {
			t.Fatalf("lmsModelAction(%s): want ErrBusy, got %s", action, plain(err))
		}
	}
	addedLMSSeen := strings.TrimPrefix(f.seen(), beforeLMSSeen)
	for _, bad := range []string{"signal-", "serve-", "stopcmd-", "startcmd-", "lms-", "action-"} {
		if strings.Contains(addedLMSSeen, bad) {
			t.Fatalf("busy lmstudio op had effect %q: %s", bad, addedLMSSeen)
		}
	}
	if !bytes.Equal(readBytesIfExists(lmsRecPath), beforeLMSRec) ||
		f.saved() != beforeLMSIntent ||
		callbackCount.Load() != beforeLMSCB ||
		!bytes.Equal(readBytesIfExists(profileFile), beforeLMSProfiles) ||
		!exists(modelDir) ||
		!bytes.Equal(readBytesIfExists(filepath.Join(modelDir, "weights.gguf")), beforeLMSModel) ||
		f.portOpen("lmstudio", newLMSPort) {
		t.Fatalf("busy lmstudio op mutated state")
	}
}

func TestSettingsOpHoldsLockAcrossRebindAndCompensation(t *testing.T) {
	f := newSettingsFix(t)
	f.installOllamaWrapper()
	oldPort := f.ports["ollama"]
	newPort := fixturePort(t)
	f.mustStartOllama()

	inRebind := make(chan struct{})
	releaseRebind := make(chan struct{})
	inRollback := make(chan struct{})
	releaseRollback := make(chan struct{})
	var rebindOnce, rollbackOnce sync.Once
	closeRebind := func() { rebindOnce.Do(func() { close(releaseRebind) }) }
	closeRollback := func() { rollbackOnce.Do(func() { close(releaseRollback) }) }

	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, err := f.e.ConfigureLaunch(context.Background(), settings.Configure{
			Engine:      "ollama",
			OperationID: "op-hold",
			Settings:    settings.Config{ServerPort: newPort, ProxyPort: fixturePort(t), LaunchText: "--hold"},
		}, func(_ context.Context, rollback bool) error {
			if !rollback {
				close(inRebind)
				<-releaseRebind
				return errors.New("force rollback")
			}
			close(inRollback)
			<-releaseRollback
			return nil
		}, allowAdmit, allowSettle)
		done <- err
	}()
	t.Cleanup(func() {
		closeRebind()
		closeRollback()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
		}
		f.stopEnginesOnPorts("ollama", oldPort, newPort)
	})

	select {
	case <-inRebind:
	case err := <-done:
		t.Fatalf("ConfigureLaunch returned before rebind: %s", plain(err))
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for rebind")
	}
	for _, op := range []string{"start", "stop", "install"} {
		beforeSeen := f.seen()
		p := f.peer(op, "ollama")
		if code := f.waitPeerExit(p); code != peerExitBusy {
			t.Fatalf("peer %s during rebind exited %d, want %d", op, code, peerExitBusy)
		}
		added := strings.TrimPrefix(f.seen(), beforeSeen)
		for _, bad := range []string{"serve-ollama", "signal-ollama", "installcmd-ollama", "ollama-args:"} {
			if strings.Contains(added, bad) {
				t.Fatalf("peer %s during rebind had effect %q: %s", op, bad, added)
			}
		}
	}
	closeRebind()

	select {
	case <-inRollback:
	case err := <-done:
		t.Fatalf("ConfigureLaunch returned before rollback: %s", plain(err))
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for rollback")
	}
	for _, op := range []string{"start", "stop", "install"} {
		beforeSeen := f.seen()
		p := f.peer(op, "ollama")
		if code := f.waitPeerExit(p); code != peerExitBusy {
			t.Fatalf("peer %s during rollback exited %d, want %d", op, code, peerExitBusy)
		}
		added := strings.TrimPrefix(f.seen(), beforeSeen)
		for _, bad := range []string{"serve-ollama", "signal-ollama", "installcmd-ollama", "ollama-args:"} {
			if strings.Contains(added, bad) {
				t.Fatalf("peer %s during rollback had effect %q: %s", op, bad, added)
			}
		}
	}
	closeRollback()

	if err := <-done; err == nil {
		t.Fatal("expected rollback error")
	}
	f.assertLocksFree("ollama")
}

func TestSettingsOpBlockedRecords(t *testing.T) {
	shared := newSettingsFix(t)
	shared.installOllamaWrapper()
	shared.installLMSActions(true)
	shared.addGenericRestartAction("ollama")
	shared.mustStartOllama()
	shared.mustStartLMS()
	shared.t.Cleanup(func() {
		shared.stopEnginesOnPorts("ollama", shared.ports["ollama"])
		shared.stopEnginesOnPorts("lmstudio", shared.ports["lmstudio"])
	})
	ollamaRecPath := shared.base + "/engine-operation-ollama.json"
	lmsRecPath := shared.base + "/engine-operation-lmstudio.json"
	ollamaRec := content(ollamaRecPath)
	lmsRec := content(lmsRecPath)

	modelsRoot := filepath.Join(shared.home, ".lmstudio", "models")
	modelDir := shared.setLMSDeleteRemovePath(modelsRoot, true)
	profileFile, profileBytes := shared.seedValidLoadProfile(t, "demo/m")

	for _, how := range []string{"this-boot", "earlier-boot", "unreadable"} {
		t.Run(how, func(t *testing.T) {
			sub := *shared
			f := &sub
			f.t = t
			writeFileChecked(t, ollamaRecPath, []byte(ollamaRec), 0o600)
			writeFileChecked(t, lmsRecPath, []byte(lmsRec), 0o600)
			f.load()
			f.enableEditableOllama()
			f.e.overrideDir = shared.e.overrideDir
			f.state("lmstudio").manifest.Actions = shared.state("lmstudio").manifest.Actions
			f.state("ollama").manifest.Actions = shared.state("ollama").manifest.Actions
			f.forget()
			// Keep running state reflected in the reloaded fixture.
			f.state("ollama").running = true
			f.state("lmstudio").running = true
			f.want("ollama", "on")
			f.want("lmstudio", "on")
			f.block("ollama", how)
			f.block("lmstudio", how)
			wantErr := enginecoord.ErrUnfinished
			if how == "unreadable" {
				wantErr = enginecoord.ErrUncertain
			}
			var authStartCalls atomic.Int32
			f.hook = func(method, _ string) {
				if method == "authorize-start" {
					authStartCalls.Add(1)
				}
			}
			beforeIntent := f.saved()
			beforeSeen := f.seen()
			rebindCalled := false

			if _, err := f.e.SetPort(context.Background(), "ollama", fixturePort(t)); !errors.Is(err, wantErr) {
				t.Fatalf("setPortOp %s: %s", how, plain(err))
			}
			if _, err := f.e.ConfigureLaunch(context.Background(), settings.Configure{
				Engine:      "ollama",
				OperationID: "op-blk",
				Settings:    settings.Config{ServerPort: fixturePort(t), ProxyPort: fixturePort(t), LaunchText: "--blk"},
			}, func(context.Context, bool) error { rebindCalled = true; return nil }, allowAdmit, allowSettle); !errors.Is(err, wantErr) || rebindCalled {
				t.Fatalf("ConfigureLaunch %s: %s rebind=%t", how, plain(err), rebindCalled)
			}
			if err := f.e.restartAfterAction(context.Background(), f.state("ollama"), "ollama", "custom_restart"); !errors.Is(err, wantErr) {
				t.Fatalf("restartAfterActionOp %s: %s", how, plain(err))
			}
			for _, action := range []string{"load_model", "unload_model", "delete_model"} {
				if _, err := f.e.lmsModelAction(context.Background(), f.state("lmstudio"), action, f.state("lmstudio").manifest.Actions[action], json.RawMessage(`{"model":"demo/m"}`)); !errors.Is(err, wantErr) {
					t.Fatalf("lmsModelAction(%s) %s: %s", action, how, plain(err))
				}
			}
			if authStartCalls.Load() != 0 {
				t.Fatalf("blocked op %s called authorize-start %d times", how, authStartCalls.Load())
			}
			addedSeen := strings.TrimPrefix(f.seen(), beforeSeen)
			for _, bad := range []string{"authorize-start", "signal-", "serve-", "stopcmd-", "startcmd-", "lms-", "action-", "ollama-args:"} {
				if strings.Contains(addedSeen, bad) {
					t.Fatalf("blocked op %s had effect %q: %s", how, bad, addedSeen)
				}
			}
			if f.saved() != beforeIntent || f.overrideContent("ollama") != "" {
				t.Fatalf("blocked op %s had effects: intent=%q override=%q", how, f.saved(), f.overrideContent("ollama"))
			}
			if !exists(modelDir) || !bytes.Equal(readBytesIfExists(profileFile), profileBytes) {
				t.Fatalf("blocked delete_model %s removed model or load profile", how)
			}
			f.assertLocksFree("ollama")
			f.assertLocksFree("lmstudio")
		})
	}

	t.Run("unblocked-delete-removes-folder-and-profile", func(t *testing.T) {
		f := newSettingsFix(t)
		f.installLMSActions(false)
		posModelsRoot := filepath.Join(f.home, ".lmstudio", "models")
		posModelDir := f.setLMSDeleteRemovePath(posModelsRoot, false)
		posProfileFile, _ := f.seedValidLoadProfile(t, "demo/m")
		st := f.state("lmstudio")
		if _, err := f.e.lmsModelAction(context.Background(), st, "delete_model", st.manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`)); err != nil {
			t.Fatalf("unblocked delete_model: %s", plain(err))
		}
		if exists(posModelDir) {
			t.Fatalf("unblocked delete_model left model folder %s", posModelDir)
		}
		afterProfiles, err := f.e.readLoadProfiles()
		if err != nil {
			t.Fatalf("readLoadProfiles after delete: %s", plain(err))
		}
		if _, ok := afterProfiles.Profiles["demo/m"]; ok {
			t.Fatalf("unblocked delete_model left profile demo/m in %s", posProfileFile)
		}
		f.assertLocksFree("lmstudio")
	})
}

func TestSettingsOpIntentRules(t *testing.T) {
	t.Run("resume-on-off-absent-damaged", func(t *testing.T) {
		for _, state := range []string{"on", "off", "absent", "damaged"} {
			t.Run(state, func(t *testing.T) {
				f := newSettingsFix(t)
				f.installOllamaWrapper()
				switch state {
				case "on":
					f.want("ollama", "on")
				case "off":
					f.want("ollama", "off")
				case "absent":
					writeFileChecked(t, f.base+"/engine-state.json", []byte(`{"engines":{}}`), 0o600)
				case "damaged":
					writeFileChecked(t, f.base+"/engine-state.json", []byte("damaged"), 0o600)
				}
				before := f.saved()
				newPort := fixturePort(t)
				t.Cleanup(func() { f.stopEnginesOnPorts("ollama", f.ports["ollama"], newPort) })
				rebindCalled := false
				_, err := f.e.ConfigureLaunch(context.Background(), settings.Configure{
					Engine:      "ollama",
					OperationID: "op-resume",
					Resume:      true,
					Settings:    settings.Config{ServerPort: newPort, ProxyPort: fixturePort(t), LaunchText: "--resume"},
				}, func(context.Context, bool) error { rebindCalled = true; return nil }, allowAdmit, allowSettle)
				if state == "damaged" {
					if err == nil || rebindCalled || f.overrideContent("ollama") != "" || f.portOpen("ollama", newPort) {
						t.Fatalf("damaged should fail without effects: err=%s rebind=%t override=%q", plain(err), rebindCalled, f.overrideContent("ollama"))
					}
				} else {
					if err != nil {
						t.Fatalf("state=%s err=%s", state, plain(err))
					}
					wantServing := state == "on"
					if f.portOpen("ollama", newPort) != wantServing {
						t.Fatalf("state=%s serving=%t want=%t", state, f.portOpen("ollama", newPort), wantServing)
					}
					if f.overrideContent("ollama") == "" {
						t.Fatalf("state=%s override not saved", state)
					}
				}
				if f.saved() != before {
					t.Fatalf("state=%s intent changed", state)
				}
				f.assertLocksFree("ollama")
			})
		}
	})

	t.Run("newer-off-or-damaged-before-candidate-launch", func(t *testing.T) {
		for _, flip := range []string{"off", "damaged"} {
			t.Run(flip, func(t *testing.T) {
				logs := captureSlog(t)
				f := newSettingsFix(t)
				f.installOllamaWrapper()
				oldPort := f.ports["ollama"]
				newPort := fixturePort(t)
				f.mustStartOllama()
				t.Cleanup(func() { f.stopEnginesOnPorts("ollama", oldPort, newPort) })
				beforeSeen := f.seen()
				var flipped, rollbackCalled atomic.Bool
				_, err := f.e.ConfigureLaunch(context.Background(), settings.Configure{
					Engine:      "ollama",
					OperationID: "op-flip",
					Settings:    settings.Config{ServerPort: newPort, ProxyPort: fixturePort(t), LaunchText: "--flip"},
				}, func(_ context.Context, rollback bool) error {
					if rollback {
						rollbackCalled.Store(true)
						return nil
					}
					if flipped.CompareAndSwap(false, true) {
						if flip == "off" {
							f.want("ollama", "off")
						} else {
							writeFileChecked(t, f.base+"/engine-state.json", []byte("damaged"), 0o600)
						}
					}
					return nil
				}, allowAdmit, allowSettle)
				if err == nil || !strings.Contains(err.Error(), "left stopped") {
					t.Fatalf("flip=%s want left stopped error, got %s", flip, plain(err))
				}
				if !rollbackCalled.Load() || f.overrideContent("ollama") != "" {
					t.Fatalf("flip=%s expected rollback rebind and restored override, got rollback=%t override=%q", flip, rollbackCalled.Load(), f.overrideContent("ollama"))
				}
				if f.state("ollama").port != oldPort {
					t.Fatalf("flip=%s port not restored: got %d want %d", flip, f.state("ollama").port, oldPort)
				}
				newSeen := strings.TrimPrefix(f.seen(), beforeSeen)
				if strings.Contains(newSeen, "serve-ollama") || f.portOpen("ollama", newPort) || f.portOpen("ollama", oldPort) {
					t.Fatalf("flip=%s candidate or compensation launched: %s", flip, newSeen)
				}
				if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "engine=ollama") || !strings.Contains(logs.String(), "err=") {
					t.Fatalf("P3 flip=%s expected slog.Warn with engine and err, got %q", flip, logs.String())
				}
				f.assertLocksFree("ollama")
			})
		}
	})

	t.Run("newer-off-or-damaged-before-compensation-launch", func(t *testing.T) {
		for _, flip := range []string{"off", "damaged"} {
			t.Run(flip, func(t *testing.T) {
				logs := captureSlog(t)
				f := newSettingsFix(t)
				f.installOllamaWrapper()
				oldPort := f.ports["ollama"]
				newPort := fixturePort(t)
				f.mustStartOllama()
				t.Cleanup(func() { f.stopEnginesOnPorts("ollama", oldPort, newPort) })
				f.set("crash-ollama")
				var afterCrashSeen string
				_, err := f.e.ConfigureLaunch(context.Background(), settings.Configure{
					Engine:      "ollama",
					OperationID: "op-comp-flip",
					Settings:    settings.Config{ServerPort: newPort, ProxyPort: fixturePort(t), LaunchText: "--comp"},
				}, func(_ context.Context, rollback bool) error {
					if rollback {
						afterCrashSeen = f.seen()
						_ = os.Remove(f.ctl + "/crash-ollama")
						if flip == "off" {
							f.want("ollama", "off")
						} else {
							writeFileChecked(t, f.base+"/engine-state.json", []byte("damaged"), 0o600)
						}
					}
					return nil
				}, allowAdmit, allowSettle)
				if err == nil || !strings.Contains(err.Error(), "left stopped") {
					t.Fatalf("comp flip=%s want left stopped error, got %s", flip, plain(err))
				}
				if f.overrideContent("ollama") != "" || f.state("ollama").port != oldPort {
					t.Fatalf("comp flip=%s expected restored override and port, got override=%q port=%d", flip, f.overrideContent("ollama"), f.state("ollama").port)
				}
				compSeen := strings.TrimPrefix(f.seen(), afterCrashSeen)
				if strings.Contains(compSeen, "serve-ollama") || f.portOpen("ollama", newPort) || f.portOpen("ollama", oldPort) {
					t.Fatalf("comp flip=%s compensation launched: %s", flip, compSeen)
				}
				if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "engine=ollama") || !strings.Contains(logs.String(), "err=") {
					t.Fatalf("P3 comp flip=%s expected slog.Warn with engine and err, got %q", flip, logs.String())
				}
				f.assertLocksFree("ollama")
			})
		}
	})

	t.Run("setport-newer-off-or-damaged-before-launch", func(t *testing.T) {
		for _, flip := range []string{"off", "damaged"} {
			t.Run(flip, func(t *testing.T) {
				f := newSettingsFix(t)
				f.installOllamaWrapper()
				emitHook := f.installEmitHook()
				oldPort := f.ports["ollama"]
				newPort := fixturePort(t)
				f.mustStartOllama()
				t.Cleanup(func() { f.stopEnginesOnPorts("ollama", oldPort, newPort) })
				beforeSeen := f.seen()
				st := f.state("ollama")
				var flipped atomic.Bool
				onEmit := func(method string, _ any) {
					if method == "engine:state-changed" && flipped.CompareAndSwap(false, true) {
						if flip == "off" {
							f.want("ollama", "off")
						} else {
							writeFileChecked(t, f.base+"/engine-state.json", []byte("damaged"), 0o600)
						}
					}
				}
				emitHook.Store(&onEmit)
				_, err := f.e.SetPort(context.Background(), "ollama", newPort)
				if err == nil || !strings.Contains(err.Error(), "saved") || !strings.Contains(err.Error(), "left stopped") {
					t.Fatalf("setPortOp %s: want saved+left-stopped error, got %v", flip, err)
				}
				newSeen := strings.TrimPrefix(f.seen(), beforeSeen)
				if strings.Contains(newSeen, "serve-ollama") || f.portOpen("ollama", newPort) || f.portOpen("ollama", oldPort) {
					t.Fatalf("setPortOp %s launched after %s: %s", flip, flip, newSeen)
				}
				st.mu.Lock()
				gotPort := st.port
				st.mu.Unlock()
				if gotPort != newPort {
					t.Fatalf("setPortOp %s port=%d want %d", flip, gotPort, newPort)
				}
				f.assertLocksFree("ollama")
			})
		}
	})

	t.Run("setport-newer-off-or-damaged-before-compensation-launch", func(t *testing.T) {
		for _, flip := range []string{"off", "damaged"} {
			t.Run(flip, func(t *testing.T) {
				f := newSettingsFix(t)
				f.installOllamaWrapper()
				emitHook := f.installEmitHook()
				oldPort := f.ports["ollama"]
				newPort := fixturePort(t)
				f.mustStartOllama()
				t.Cleanup(func() { f.stopEnginesOnPorts("ollama", oldPort, newPort) })
				beforeSeen := f.seen()
				var flipped atomic.Bool
				onEmit := func(method string, _ any) {
					if method == "engine:state-changed" && flipped.CompareAndSwap(false, true) {
						if flip == "off" {
							f.want("ollama", "off")
						} else {
							writeFileChecked(t, f.base+"/engine-state.json", []byte("damaged"), 0o600)
						}
					}
				}
				emitHook.Store(&onEmit)
				_, err := f.setPort(context.Background(), "ollama", newPort, f.spoilOverride())
				if err == nil {
					t.Fatalf("setPortOp comp %s: expected error", flip)
				}
				newSeen := strings.TrimPrefix(f.seen(), beforeSeen)
				if strings.Contains(newSeen, "serve-ollama") || f.portOpen("ollama", newPort) || f.portOpen("ollama", oldPort) {
					t.Fatalf("setPortOp comp %s launched: %s", flip, newSeen)
				}
				f.assertLocksFree("ollama")
			})
		}
	})

	t.Run("lms-load-and-unload-success", func(t *testing.T) {
		f := newSettingsFix(t)
		f.installLMSActions(true)
		f.mustStartLMS()
		t.Cleanup(func() { f.stopEnginesOnPorts("lmstudio", f.ports["lmstudio"]) })
		beforeIntent := f.saved()
		for _, tc := range []struct {
			action string
			marker string
		}{
			{"load_model", "lms-load:demo/m"},
			{"unload_model", "lms-unload:demo/m"},
		} {
			_, err := f.e.lmsModelAction(context.Background(), f.state("lmstudio"), tc.action, f.state("lmstudio").manifest.Actions[tc.action], json.RawMessage(`{"model":"demo/m"}`))
			if err != nil || !strings.Contains(f.seen(), tc.marker) || !f.serving("lmstudio") || f.saved() != beforeIntent {
				t.Fatalf("Q6 %s: err=%s serving=%t seen=%s", tc.action, plain(err), f.serving("lmstudio"), f.seen())
			}
		}
		f.assertLocksFree("lmstudio")
	})

	t.Run("lms-delete-running-stopped-newer-off", func(t *testing.T) {
		t.Run("stopped", func(t *testing.T) {
			f := newSettingsFix(t)
			f.installLMSActions(true)
			before := f.saved()
			_, err := f.e.lmsModelAction(context.Background(), f.state("lmstudio"), "delete_model", f.state("lmstudio").manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
			if err != nil || f.serving("lmstudio") || !strings.Contains(f.seen(), "lms-delete:demo/m") || f.saved() != before {
				t.Fatalf("stopped delete: err=%s serving=%t seen=%s", plain(err), f.serving("lmstudio"), f.seen())
			}
			f.assertLocksFree("lmstudio")
		})
		t.Run("running", func(t *testing.T) {
			f := newSettingsFix(t)
			f.installLMSActions(true)
			f.mustStartLMS()
			t.Cleanup(func() { f.stopEnginesOnPorts("lmstudio", f.ports["lmstudio"]) })
			before := f.saved()
			beforeSeen := f.seen()
			_, err := f.e.lmsModelAction(context.Background(), f.state("lmstudio"), "delete_model", f.state("lmstudio").manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
			newSeen := strings.TrimPrefix(f.seen(), beforeSeen)
			if err != nil || !f.serving("lmstudio") || !strings.Contains(newSeen, "lms-delete:demo/m") || !strings.Contains(newSeen, "stopcmd-lmstudio") || !strings.Contains(newSeen, "startcmd-lmstudio") || f.saved() != before {
				t.Fatalf("running delete: err=%s serving=%t seen=%s", plain(err), f.serving("lmstudio"), newSeen)
			}
			f.assertLocksFree("lmstudio")
		})
		t.Run("newer-off", func(t *testing.T) {
			f := newSettingsFix(t)
			f.installLMSActions(true)
			f.mustStartLMS()
			t.Cleanup(func() { f.stopEnginesOnPorts("lmstudio", f.ports["lmstudio"]) })
			st := f.state("lmstudio")
			// Action writes OFF directly to the store before the restart launches.
			st.manifest.Actions["delete_model"] = Action{
				Cmd:          []string{"/bin/sh", "-c", "printf '{\"engines\":{\"lmstudio\":false}}' > '" + f.base + "/engine-state.json' && printf 'lms-delete:%s\\n' \"$1\" >> '" + f.ctl + "/seen'", "sh", "{model}"},
				RestartAfter: true,
			}
			beforeSeen := f.seen()
			_, err := f.e.lmsModelAction(context.Background(), st, "delete_model", st.manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
			newSeen := strings.TrimPrefix(f.seen(), beforeSeen)
			if err == nil || !strings.Contains(err.Error(), "desired state changed to off") || f.serving("lmstudio") {
				t.Fatalf("newer-off delete: want refused restart and stopped engine, got err=%s serving=%t seen=%s", plain(err), f.serving("lmstudio"), newSeen)
			}
			if !strings.Contains(newSeen, "lms-delete:demo/m") || !strings.Contains(newSeen, "stopcmd-lmstudio") || strings.Contains(newSeen, "startcmd-lmstudio") {
				t.Fatalf("newer-off delete commands mismatch: seen=%s", newSeen)
			}
			f.assertLocksFree("lmstudio")
		})
	})

	t.Run("restart-after-action-intent-cases", func(t *testing.T) {
		t.Run("stopped", func(t *testing.T) {
			f := newSettingsFix(t)
			f.installOllamaWrapper()
			f.addGenericRestartAction("ollama")
			beforeSeen := f.seen()
			if err := f.e.restartAfterAction(context.Background(), f.state("ollama"), "ollama", "custom_restart"); err != nil {
				t.Fatalf("stopped restartAfterActionOp: %s", plain(err))
			}
			newSeen := strings.TrimPrefix(f.seen(), beforeSeen)
			if strings.Contains(newSeen, "signal-ollama") || strings.Contains(newSeen, "serve-ollama") || f.serving("ollama") {
				t.Fatalf("stopped restartAfterActionOp ran stop/start: %s", newSeen)
			}
			f.assertLocksFree("ollama")
		})
		t.Run("saved-off-does-not-write-on", func(t *testing.T) {
			f := newSettingsFix(t)
			f.installOllamaWrapper()
			f.mustStartOllama()
			t.Cleanup(func() { f.stopEnginesOnPorts("ollama", f.ports["ollama"]) })
			f.want("ollama", "off")
			before := f.saved()
			beforeSeen := f.seen()
			err := f.e.restartAfterAction(context.Background(), f.state("ollama"), "ollama", "custom_restart")
			newSeen := strings.TrimPrefix(f.seen(), beforeSeen)
			if err != nil || !f.serving("ollama") || f.saved() != before || !strings.Contains(newSeen, "signal-ollama") || !strings.Contains(newSeen, "serve-ollama") {
				t.Fatalf("restartAfterActionOp with saved OFF: err=%s serving=%t intent=%q seen=%s", plain(err), f.serving("ollama"), f.saved(), newSeen)
			}
			f.assertLocksFree("ollama")
		})
		t.Run("damaged", func(t *testing.T) {
			f := newSettingsFix(t)
			f.installOllamaWrapper()
			f.mustStartOllama()
			t.Cleanup(func() { f.stopEnginesOnPorts("ollama", f.ports["ollama"]) })
			writeFileChecked(t, f.base+"/engine-state.json", []byte("damaged"), 0o600)
			beforeSeen := f.seen()
			err := f.e.restartAfterAction(context.Background(), f.state("ollama"), "ollama", "custom_restart")
			newSeen := strings.TrimPrefix(f.seen(), beforeSeen)
			if err == nil || strings.Contains(newSeen, "signal-ollama") || !f.serving("ollama") {
				t.Fatalf("damaged restartAfterActionOp: want error before stop, got err=%s serving=%t seen=%s", plain(err), f.serving("ollama"), newSeen)
			}
			f.assertLocksFree("ollama")
		})
		t.Run("newer-off-before-launch", func(t *testing.T) {
			f := newSettingsFix(t)
			f.installOllamaWrapper()
			emitHook := f.installEmitHook()
			f.mustStartOllama()
			t.Cleanup(func() { f.stopEnginesOnPorts("ollama", f.ports["ollama"]) })
			beforeSeen := f.seen()
			var flipped atomic.Bool
			onEmit := func(method string, _ any) {
				if method == "engine:state-changed" && flipped.CompareAndSwap(false, true) {
					f.want("ollama", "off")
				}
			}
			emitHook.Store(&onEmit)
			err := f.e.restartAfterAction(context.Background(), f.state("ollama"), "ollama", "custom_restart")
			newSeen := strings.TrimPrefix(f.seen(), beforeSeen)
			if err == nil || !strings.Contains(newSeen, "signal-ollama") || strings.Contains(newSeen, "serve-ollama") || f.serving("ollama") {
				t.Fatalf("newer-off restartAfterActionOp: err=%s serving=%t seen=%s", plain(err), f.serving("ollama"), newSeen)
			}
			f.assertLocksFree("ollama")
		})
	})
}

func TestSettingsOpCancel(t *testing.T) {
	t.Run("restartUnderLock-before-stop", func(t *testing.T) {
		f := newSettingsFix(t)
		f.installOllamaWrapper()
		f.mustStartOllama()
		t.Cleanup(func() { f.stopEnginesOnPorts("ollama", f.ports["ollama"]) })
		st := f.state("ollama")
		st.lockOperation()
		defer st.unlockOperation()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		beforeSeen := f.seen()
		err := f.e.restartUnderLock(ctx, st, "ollama", func() error { return nil })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("P1 restartUnderLock: want context.Canceled, got %v", err)
		}
		if strings.Contains(strings.TrimPrefix(f.seen(), beforeSeen), "signal-ollama") || !f.serving("ollama") {
			t.Fatalf("P1 restartUnderLock stopped engine after cancel: %s", f.seen())
		}
	})

	t.Run("wait-for-op-lock-lms", func(t *testing.T) {
		f := newSettingsFix(t)
		f.installLMSActions(true)
		st := f.state("lmstudio")
		st.lockOperation()
		var unlockOnce sync.Once
		unlock := func() { unlockOnce.Do(st.unlockOperation) }
		entered := make(chan struct{})
		f.hook = func(method, engine string) {
			if method == "prepare-start" && engine == "lmstudio" {
				close(entered)
			}
		}
		beforeSeen := f.seen()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			_, err := f.e.lmsModelAction(ctx, st, "delete_model", st.manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
			done <- err
		}()
		t.Cleanup(func() {
			cancel()
			unlock()
			select {
			case <-finished:
			case <-time.After(10 * time.Second):
			}
		})
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("lmsModelActionOp did not reach prepare-start")
		}
		cancel()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("expected cancel error")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("lmsModelActionOp did not cancel while waiting for opMu")
		}
		unlock()
		newSeen := strings.TrimPrefix(f.seen(), beforeSeen)
		if strings.Contains(newSeen, "lms-delete") || strings.Contains(newSeen, "stopcmd-lmstudio") {
			t.Fatalf("wait-for-op-lock-lms ran delete or stop: %s", newSeen)
		}
		f.assertLocksFree("lmstudio")
	})

	t.Run("wait-for-op-lock-withEngine-no-effects", func(t *testing.T) {
		f := newSettingsFix(t)
		f.installOllamaWrapper()
		f.mustStartOllama()
		t.Cleanup(func() { f.stopEnginesOnPorts("ollama", f.ports["ollama"]) })
		st := f.state("ollama")
		for _, tc := range []struct {
			name        string
			waitForPrep bool
			run         func(context.Context) error
		}{
			{"setPortOp", true, func(ctx context.Context) error {
				_, err := f.e.SetPort(ctx, "ollama", fixturePort(t))
				return err
			}},
			// ConfigureLaunch does not call prepareStart and reads ctx only
			// after taking both locks, which we release after cancel.
			{"ConfigureLaunch", false, func(ctx context.Context) error {
				_, err := f.e.ConfigureLaunch(ctx, settings.Configure{
					Engine:      "ollama",
					OperationID: "op-cancel",
					Settings:    settings.Config{ServerPort: fixturePort(t), ProxyPort: fixturePort(t), LaunchText: "--c"},
				}, func(context.Context, bool) error { return errors.New("rebind should not run") }, allowAdmit, allowSettle)
				return err
			}},
			{"restartAfterActionOp", true, func(ctx context.Context) error {
				return f.e.restartAfterAction(ctx, st, "ollama", "custom_restart")
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				beforeSeen := f.seen()
				st.lockOperation()
				var unlockOnce sync.Once
				unlock := func() { unlockOnce.Do(st.unlockOperation) }
				entered := make(chan struct{})
				if tc.waitForPrep {
					var enteredOnce sync.Once
					f.hook = func(method, engine string) {
						if method == "prepare-start" && engine == "ollama" {
							enteredOnce.Do(func() { close(entered) })
						}
					}
				} else {
					f.hook = nil
				}
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				finished := make(chan struct{})
				go func() {
					defer close(finished)
					done <- tc.run(ctx)
				}()
				t.Cleanup(func() {
					cancel()
					unlock()
					select {
					case <-finished:
					case <-time.After(10 * time.Second):
					}
				})
				if tc.waitForPrep {
					select {
					case <-entered:
					case <-time.After(5 * time.Second):
						t.Fatalf("%s did not reach prepare-start", tc.name)
					}
				}
				cancel()
				unlock()
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("%s: want context.Canceled, got %v", tc.name, err)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("%s did not return after unlock", tc.name)
				}
				if strings.Contains(strings.TrimPrefix(f.seen(), beforeSeen), "signal-ollama") || !f.serving("ollama") {
					t.Fatalf("%s stopped engine after cancel: %s", tc.name, f.seen())
				}
				f.assertLocksFree("ollama")
			})
		}
	})

	t.Run("setport-after-stop-before-save", func(t *testing.T) {
		run := func(t *testing.T) (error, string, bool, bool, bool, string) {
			f := newSettingsFix(t)
			f.installOllamaWrapper()
			emitHook := f.installEmitHook()
			oldPort := f.ports["ollama"]
			newPort := fixturePort(t)
			f.mustStartOllama()
			t.Cleanup(func() { f.stopEnginesOnPorts("ollama", oldPort, newPort) })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var canceled atomic.Bool
			onEmit := func(method string, _ any) {
				if method == "engine:state-changed" && canceled.CompareAndSwap(false, true) {
					cancel()
				}
			}
			emitHook.Store(&onEmit)
			_, err := f.e.SetPort(ctx, "ollama", newPort)
			st := f.state("ollama")
			st.mu.Lock()
			keptOldPort := st.port == oldPort && st.plat.Runtime.Port == oldPort
			st.mu.Unlock()
			f.assertLocksFree("ollama")
			return err, f.fullErr(err, oldPort, newPort), f.portOpen("ollama", oldPort), f.portOpen("ollama", newPort), keptOldPort, f.overrideContent("ollama")
		}
		errNew, textNew, oldOpenNew, newOpenNew, portNew, ovNew := run(t)
		if !errors.Is(errNew, context.Canceled) {
			t.Fatalf("want context.Canceled: %s", textNew)
		}
		if oldOpenNew || newOpenNew || !portNew || ovNew != "" {
			t.Fatalf("expected stopped, old port, no override; oldOpen=%t newOpen=%t keptOldPort=%t ov=%q", oldOpenNew, newOpenNew, portNew, ovNew)
		}
	})

	t.Run("setport-after-save-before-launch", func(t *testing.T) {
		run := func(t *testing.T) (error, string, bool, bool, bool, bool) {
			f := newSettingsFix(t)
			f.installOllamaWrapper()
			emitHook := f.installEmitHook()
			oldPort := f.ports["ollama"]
			newPort := fixturePort(t)
			f.mustStartOllama()
			t.Cleanup(func() { f.stopEnginesOnPorts("ollama", oldPort, newPort) })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var stopped, canceled atomic.Bool
			onEmit := func(method string, _ any) {
				if method == "engine:state-changed" {
					stopped.Store(true)
				}
			}
			emitHook.Store(&onEmit)
			f.hook = func(method, engine string) {
				if method == "authorize-start" && engine == "ollama" && stopped.Load() && canceled.CompareAndSwap(false, true) {
					cancel()
				}
			}
			_, err := f.e.SetPort(ctx, "ollama", newPort)
			st := f.state("ollama")
			st.mu.Lock()
			keptPort := st.port == newPort && st.plat.Runtime.Port == newPort
			st.mu.Unlock()
			ov := f.overrideContent("ollama")
			keptOverride := strings.Contains(ov, strconv.Itoa(newPort))
			f.assertLocksFree("ollama")
			return err, f.fullErr(err, oldPort, newPort), f.portOpen("ollama", oldPort), f.portOpen("ollama", newPort), keptPort, keptOverride
		}
		errNew, textNew, oldOpenNew, newOpenNew, keptPortNew, keptOvNew := run(t)
		if errNew == nil || oldOpenNew || newOpenNew || !keptPortNew || !keptOvNew {
			t.Fatalf("expected stopped with new port and override kept: err=%s oldOpen=%t newOpen=%t keptPort=%t keptOv=%t", textNew, oldOpenNew, newOpenNew, keptPortNew, keptOvNew)
		}
	})

	t.Run("configure-launch-cancel-in-forward-rebind", func(t *testing.T) {
		run := func(t *testing.T) (string, bool, bool, bool, string, int) {
			f := newSettingsFix(t)
			f.installOllamaWrapper()
			oldPort := f.ports["ollama"]
			newPort := fixturePort(t)
			f.mustStartOllama()
			t.Cleanup(func() { f.stopEnginesOnPorts("ollama", oldPort, newPort) })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			rebinds := 0
			rebind := func(_ context.Context, rollback bool) error {
				rebinds++
				if !rollback {
					cancel()
					return ctx.Err()
				}
				return nil
			}
			cfg := settings.Configure{
				Engine:      "ollama",
				OperationID: "op-cancel-fwd",
				Settings:    settings.Config{ServerPort: newPort, ProxyPort: fixturePort(t), LaunchText: "--cf"},
			}
			var err error
			_, err = f.e.ConfigureLaunch(ctx, cfg, rebind, allowAdmit, allowSettle)
			st := f.state("ollama")
			st.mu.Lock()
			portRestored := st.port == oldPort && st.plat.Runtime.Port == oldPort
			st.mu.Unlock()
			f.assertLocksFree("ollama")
			return f.fullErr(err, oldPort, newPort), f.portOpen("ollama", oldPort), f.portOpen("ollama", newPort), portRestored, f.overrideContent("ollama"), rebinds
		}
		textNew, oldOpenNew, newOpenNew, portNew, ovNew, rbNew := run(t)
		if !strings.Contains(textNew, "previous settings were restored") || !oldOpenNew || newOpenNew || !portNew || ovNew != "" || rbNew != 2 {
			t.Fatalf("expected rollback restored old port/override: err=%s oldOpen=%t newOpen=%t portRestored=%t ov=%q rebinds=%d", textNew, oldOpenNew, newOpenNew, portNew, ovNew, rbNew)
		}
	})

	t.Run("restart-after-action-cancel-after-stop", func(t *testing.T) {
		run := func(t *testing.T) (string, bool, bool, string) {
			f := newSettingsFix(t)
			f.installOllamaWrapper()
			emitHook := f.installEmitHook()
			oldPort := f.ports["ollama"]
			f.mustStartOllama()
			t.Cleanup(func() { f.stopEnginesOnPorts("ollama", oldPort) })
			beforeIntent := f.saved()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var canceled atomic.Bool
			onEmit := func(method string, _ any) {
				if method == "engine:state-changed" && canceled.CompareAndSwap(false, true) {
					cancel()
				}
			}
			emitHook.Store(&onEmit)
			st := f.state("ollama")
			err := f.e.restartAfterAction(ctx, st, "ollama", "custom_restart")
			st.mu.Lock()
			portUnchanged := st.port == oldPort && st.plat.Runtime.Port == oldPort
			st.mu.Unlock()
			if !portUnchanged {
				t.Fatalf("port changed: got %d/%d want %d", st.port, st.plat.Runtime.Port, oldPort)
			}
			f.assertLocksFree("ollama")
			return f.fullErr(err, oldPort, oldPort), f.portOpen("ollama", oldPort), f.saved() == beforeIntent, f.overrideContent("ollama")
		}
		textNew, openNew, intentNew, ovNew := run(t)
		if textNew == "nil" || openNew || !intentNew || ovNew != "" {
			t.Fatalf("expected stopped, unchanged intent/override, error: err=%s open=%t intentOK=%t ov=%q", textNew, openNew, intentNew, ovNew)
		}
	})

	t.Run("restartOp-cancel-after-stop", func(t *testing.T) {
		f := newSettingsFix(t)
		f.installOllamaWrapper()
		emitHook := f.installEmitHook()
		oldPort := f.ports["ollama"]
		f.mustStartOllama()
		t.Cleanup(func() { f.stopEnginesOnPorts("ollama", oldPort) })
		beforeIntent := f.saved()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var canceled atomic.Bool
		onEmit := func(method string, _ any) {
			if method == "engine:state-changed" && canceled.CompareAndSwap(false, true) {
				cancel()
			}
		}
		emitHook.Store(&onEmit)
		err := f.e.Restart(ctx, "ollama")
		st := f.state("ollama")
		st.mu.Lock()
		portUnchanged := st.port == oldPort && st.plat.Runtime.Port == oldPort
		st.mu.Unlock()
		if err == nil || f.portOpen("ollama", oldPort) || !portUnchanged || f.saved() != beforeIntent || f.overrideContent("ollama") != "" {
			t.Fatalf("restartOp cancel after stop: err=%s open=%t portOK=%t intentOK=%t ov=%q", plain(err), f.portOpen("ollama", oldPort), portUnchanged, f.saved() == beforeIntent, f.overrideContent("ollama"))
		}
		f.assertLocksFree("ollama")
	})

	t.Run("lms-delete-cancel-after-stop", func(t *testing.T) {
		f := newSettingsFix(t)
		f.installLMSActions(true)
		emitHook := f.installEmitHook()
		modelsRoot := filepath.Join(f.home, ".lmstudio", "models")
		modelDir := f.setLMSDeleteRemovePath(modelsRoot, true)
		f.seedValidLoadProfile(t, "demo/m")
		oldPort := f.ports["lmstudio"]
		f.mustStartLMS()
		t.Cleanup(func() { f.stopEnginesOnPorts("lmstudio", oldPort) })
		beforeIntent := f.saved()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var canceled atomic.Bool
		onEmit := func(method string, _ any) {
			if method == "engine:state-changed" && canceled.CompareAndSwap(false, true) {
				cancel()
			}
		}
		emitHook.Store(&onEmit)
		st := f.state("lmstudio")
		_, err := f.e.lmsModelAction(ctx, st, "delete_model", st.manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
		st.mu.Lock()
		portUnchanged := st.port == oldPort && st.plat.Runtime.Port == oldPort
		st.mu.Unlock()
		if err == nil || f.portOpen("lmstudio", oldPort) || !portUnchanged || f.saved() != beforeIntent || f.overrideContent("lmstudio") != "" {
			t.Fatalf("lms delete cancel after stop: err=%s open=%t portOK=%t intentOK=%t ov=%q", plain(err), f.portOpen("lmstudio", oldPort), portUnchanged, f.saved() == beforeIntent, f.overrideContent("lmstudio"))
		}
		if exists(modelDir) {
			t.Fatalf("lms delete cancel after stop restored deleted model %s", modelDir)
		}
		profiles, readErr := f.e.readLoadProfiles()
		if readErr != nil {
			t.Fatalf("readLoadProfiles: %s", plain(readErr))
		}
		if _, ok := profiles.Profiles["demo/m"]; ok {
			t.Fatal("lms delete cancel after stop restored deleted profile")
		}
		f.assertLocksFree("lmstudio")
	})

	t.Run("lms-cancel-under-lock-before-stop", func(t *testing.T) {
		f := newSettingsFix(t)
		f.installLMSActions(true)
		oldPort := f.ports["lmstudio"]
		f.mustStartLMS()
		t.Cleanup(func() { f.stopEnginesOnPorts("lmstudio", oldPort) })
		st := f.state("lmstudio")
		inAction := f.ctl + "/in-action"
		goAction := f.ctl + "/go-action"
		st.manifest.Actions["delete_model"] = Action{
			Cmd: []string{"/bin/sh", "-c",
				"touch '" + inAction + "'; while [ ! -f '" + goAction + "' ]; do sleep 0.01; done; printf 'lms-delete:%s\\n' \"$1\" >> '" + f.ctl + "/seen'",
				"sh", "{model}",
			},
			RestartAfter: true,
		}
		beforeSeen := f.seen()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			_, err := f.e.lmsModelAction(ctx, st, "delete_model", st.manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
			done <- err
		}()
		t.Cleanup(func() {
			cancel()
			_ = os.WriteFile(goAction, []byte("1"), 0o600)
			select {
			case <-finished:
			case <-time.After(10 * time.Second):
			}
		})
		awaitOp(t, "lms action entered under lock", func() bool { return exists(inAction) })
		cancel()
		writeFileChecked(t, goAction, []byte("1"), 0o600)
		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("lms cancel before stop: expected error, got nil")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("lms cancel before stop did not return")
		}
		newSeen := strings.TrimPrefix(f.seen(), beforeSeen)
		if strings.Contains(newSeen, "stopcmd-lmstudio") || !f.serving("lmstudio") {
			t.Fatalf("lms cancel before stop stopped engine: serving=%t seen=%s", f.serving("lmstudio"), newSeen)
		}
		f.assertLocksFree("lmstudio")
	})
}

func TestSettingsOpPrepareStartBeforeLocks(t *testing.T) {
	checkBeforeLocks := func(t *testing.T, engine string, run func(*opFix) error) {
		t.Helper()
		f := newSettingsFix(t)
		if engine == "ollama" {
			f.installOllamaWrapper()
		} else {
			f.installLMSActions(true)
		}
		st := f.state(engine)
		checked := false
		f.hook = func(method, eng string) {
			if method != "prepare-start" || eng != engine {
				return
			}
			checked = true
			if !st.opMu.TryLock() {
				t.Errorf("%s opMu already held during prepare-start", engine)
			} else {
				st.opMu.Unlock()
			}
			held, err := enginecoord.TryLock(f.base, mustResource(engine))
			if err != nil {
				t.Errorf("%s engine lock already held during prepare-start: %s", engine, plain(err))
			} else {
				_ = held.Close()
			}
		}
		if err := run(f); err != nil {
			t.Fatalf("run: %s", plain(err))
		}
		if !checked {
			t.Fatalf("prepare-start was not called for %s", engine)
		}
		f.assertLocksFree(engine)
	}

	t.Run("setPortOp", func(t *testing.T) {
		checkBeforeLocks(t, "ollama", func(f *opFix) error {
			_, err := f.e.SetPort(context.Background(), "ollama", fixturePort(t))
			return err
		})
	})
	t.Run("restartAfterActionOp", func(t *testing.T) {
		checkBeforeLocks(t, "ollama", func(f *opFix) error {
			return f.e.restartAfterAction(context.Background(), f.state("ollama"), "ollama", "custom_restart")
		})
	})
	t.Run("lmsModelActionOp-with-restart", func(t *testing.T) {
		checkBeforeLocks(t, "lmstudio", func(f *opFix) error {
			st := f.state("lmstudio")
			_, err := f.e.lmsModelAction(context.Background(), st, "delete_model", st.manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
			return err
		})
	})
	t.Run("ConfigureLaunch-no-prepareStart", func(t *testing.T) {
		f := newSettingsFix(t)
		f.installOllamaWrapper()
		called := false
		f.hook = func(method, _ string) {
			if method == "prepare-start" {
				called = true
			}
		}
		if _, err := f.e.ConfigureLaunch(context.Background(), settings.Configure{
			Engine:      "ollama",
			OperationID: "op-no-prep",
			Settings:    settings.Config{ServerPort: fixturePort(t), ProxyPort: fixturePort(t), LaunchText: "--np"},
		}, func(context.Context, bool) error { return nil }, allowAdmit, allowSettle); err != nil {
			t.Fatalf("ConfigureLaunch: %s", plain(err))
		}
		if called {
			t.Fatal("ConfigureLaunch must not call prepare-start")
		}
		f.assertLocksFree("ollama")
	})
}

func TestSettingsOpStopEnginesDoesNotRetryUnfinished(t *testing.T) {
	f := newSettingsFix(t)
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"unfinished", enginecoord.ErrUnfinished, 0},
		{"uncertain", enginecoord.ErrUncertain, 0},
		{"busy", enginecoord.ErrBusy, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failed := f.e.stopEngines([]string{"lmstudio"}, func(*engineState, string) error {
				return tc.err
			})
			if len(failed) != tc.want {
				t.Fatalf("stopEngines(%s): got %v, want len %d", tc.name, failed, tc.want)
			}
		})
	}
}

// TestSettingsOpPeer is a second manager process over the same folders.
func TestSettingsOpPeer(t *testing.T) {
	args := flag.Args()
	if len(args) != 4 || args[0] != "settingsop-peer" {
		return
	}
	mode, engine := args[1], args[2]
	port, _ := strconv.Atoi(args[3])
	f := &opFix{t: t, opEnv: opEnv{root: os.Getenv("INSTALLOP_ROOT"), base: os.Getenv("INSTALLOP_BASE"), ctl: os.Getenv("INSTALLOP_CTL"),
		apps: os.Getenv("INSTALLOP_APPS"), home: os.Getenv("HOME"), models: os.Getenv("INSTALLOP_MODELS")}}
	f.load()
	f.e.overrideDir = f.root + "/overrides"
	f.enableEditableOllama()
	var err error
	switch mode {
	case "probe":
		resource, _ := engineResource(engine)
		held, lockErr := enginecoord.OpenEngine(f.base, resource)
		if errors.Is(lockErr, enginecoord.ErrBusy) {
			os.Exit(peerExitBusy)
		}
		if err = lockErr; err == nil {
			err = held.Close()
		}
	case "launch":
		_, err = f.e.ConfigureLaunch(context.Background(), settings.Configure{Engine: engine, OperationID: "op-peer",
			Settings: settings.Config{ServerPort: port, ProxyPort: 1, LaunchText: "--peer"}},
			func(context.Context, bool) error { return nil }, allowAdmit, allowSettle)
	case "port":
		_, err = f.e.SetPort(context.Background(), engine, port)
	}
	if err != nil {
		os.Exit(5)
	}
	os.Exit(0)
}

func (f *opFix) settingsPeer(mode, engine string, port int) int {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSettingsOpPeer$", "--", "settingsop-peer", mode, engine, strconv.Itoa(port))
	if err := cmd.Start(); err != nil {
		f.t.Fatal("start settings peer")
	}
	return f.waitPeerExit(cmd)
}

// world is what is true of an ollama change from oldPort to newPort right now.
func (f *opFix) world(oldPort, newPort int) string {
	return fmt.Sprintf("old=%t new=%t saved=%t launched=%t", f.portOpen("ollama", oldPort), f.portOpen("ollama", newPort),
		strings.Contains(f.overrideContent("ollama"), strconv.Itoa(newPort)),
		strings.Contains(f.seen(), "serve-ollama"))
}

func launchRequest(port int, text string) settings.Configure {
	return settings.Configure{Engine: "ollama", OperationID: "op-arb",
		Settings: settings.Config{ServerPort: port, ProxyPort: 1, LaunchText: text}}
}

func allowRebind(context.Context, bool) error { return nil }

func TestSettingsOpArbitrationOrder(t *testing.T) {
	f := newSettingsFix(t)
	f.installOllamaWrapper()
	oldPort, newPort, thirdPort := f.ports["ollama"], fixturePort(t), fixturePort(t)
	t.Cleanup(func() { f.stopEnginesOnPorts("ollama", oldPort, newPort, thirdPort) })
	f.mustStartOllama()
	f.forget()

	var events []string
	note := func(name string, from, to int) {
		busy := f.settingsPeer("probe", "ollama", 0) == peerExitBusy
		events = append(events, fmt.Sprintf("%s %s held=%t", name, f.world(from, to), busy))
	}
	_, err := f.e.ConfigureLaunch(context.Background(), launchRequest(newPort, "--order"),
		func(context.Context, bool) error { note("rebind", oldPort, newPort); return nil },
		func(context.Context) error { note("admit", oldPort, newPort); return nil },
		func(_ context.Context, failure string) error {
			note("settle("+failure+")", oldPort, newPort)
			return nil
		})
	if err != nil {
		t.Fatalf("configure: %s", plain(err))
	}
	want := []string{
		"admit old=true new=false saved=false launched=false held=true",
		"rebind old=false new=false saved=true launched=false held=true",
		"settle() old=false new=true saved=true launched=true held=true",
	}
	if strings.Join(events, ", ") != strings.Join(want, ", ") {
		t.Fatalf("configure order: %s", strings.Join(events, ", "))
	}
	f.assertLocksFree("ollama")

	events = nil
	f.forget()
	_, err = f.setPort(context.Background(), "ollama", thirdPort,
		func(context.Context) error { note("saving", newPort, thirdPort); return nil })
	note("returned", newPort, thirdPort)
	if err != nil {
		t.Fatalf("set port: %s", plain(err))
	}
	want = []string{
		"saving old=true new=false saved=false launched=false held=true",
		"returned old=false new=true saved=true launched=true held=false",
	}
	if strings.Join(events, ", ") != strings.Join(want, ", ") {
		t.Fatalf("set port order: %s", strings.Join(events, ", "))
	}
	f.assertLocksFree("ollama")

	// The blocked check comes before admit.
	f.block("ollama", "this-boot")
	events = nil
	admit := func(context.Context) error { events = append(events, "admit"); return nil }
	_, err = f.e.ConfigureLaunch(context.Background(), launchRequest(oldPort, "--b"), allowRebind, admit, allowSettle)
	_, portErr := f.setPort(context.Background(), "ollama", oldPort, admit)
	if !errors.Is(err, enginecoord.ErrUnfinished) || !errors.Is(portErr, enginecoord.ErrUnfinished) || len(events) != 0 {
		t.Fatalf("blocked engine: admits=%d", len(events))
	}
}

func TestSettingsOpAdmitRefused(t *testing.T) {
	f := newSettingsFix(t)
	f.installOllamaWrapper()
	oldPort, newPort := f.ports["ollama"], fixturePort(t)
	t.Cleanup(func() { f.stopEnginesOnPorts("ollama", oldPort, newPort) })
	refused := errors.New("refused by the broker")
	for _, running := range []bool{false, true} {
		if running {
			f.mustStartOllama()
		}
		after := 0
		admit := func(context.Context) error { return refused }
		snap, file, intent, seen := f.settingsSnapshot("ollama"), f.overrideContent("ollama"), f.saved(), f.effects()
		_, err := f.e.ConfigureLaunch(context.Background(), launchRequest(newPort, "--no"),
			func(context.Context, bool) error { after++; return nil }, admit,
			func(context.Context, string) error { after++; return nil })
		if !errors.Is(err, refused) || after != 0 {
			t.Fatalf("configure running=%t: refused=%t callbacks=%d", running, errors.Is(err, refused), after)
		}
		if f.settingsSnapshot("ollama") != snap || f.overrideContent("ollama") != file || f.saved() != intent || f.effects() != seen {
			t.Fatalf("configure running=%t had an effect", running)
		}
		if f.portOpen("ollama", oldPort) != running || f.portOpen("ollama", newPort) {
			t.Fatalf("configure running=%t changed the listener", running)
		}
		f.assertLocksFree("ollama")
	}
	// A caller already gone asks for no admission.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	asked := 0
	admit := func(context.Context) error { asked++; return nil }
	_, _ = f.e.ConfigureLaunch(ctx, launchRequest(newPort, "--gone"), allowRebind, admit, allowSettle)
	_, _ = f.setPort(ctx, "ollama", newPort, admit)
	if asked != 0 {
		t.Fatalf("canceled operation asked for admission %d times", asked)
	}
}

// failingContext reports its error only once failed is set.
type failingContext struct {
	context.Context
	failed *bool
	err    error
}

func (c failingContext) Err() error {
	if *c.failed {
		return c.err
	}
	return nil
}

func TestSettingsOpSettle(t *testing.T) {
	f := newSettingsFix(t)
	f.installOllamaWrapper()
	oldPort := f.ports["ollama"]
	ports := []int{oldPort}
	t.Cleanup(func() { f.stopEnginesOnPorts("ollama", ports...) })
	type run struct {
		calls   int
		failure string
		live    bool
		err     error
	}
	configure := func(ctx context.Context, text string, port int, rebind func(context.Context, bool) error, admit func(context.Context) error, settleErr error) run {
		var r run
		_, r.err = f.e.ConfigureLaunch(ctx, launchRequest(port, text), rebind, admit, func(sctx context.Context, failure string) error {
			r.calls++
			r.failure = failure
			deadline, ok := sctx.Deadline()
			left := time.Until(deadline)
			r.live = sctx.Err() == nil && ok && left > 10*time.Second && left <= 15*time.Second
			return settleErr
		})
		f.assertLocksFree("ollama")
		return r
	}
	port := func() int {
		p := fixturePort(t)
		ports = append(ports, p)
		return p
	}
	failed := func(name string, r run) {
		if r.calls != 1 || r.err == nil || r.failure != r.err.Error() || !r.live {
			t.Fatalf("%s: calls=%d err=%t same=%t live=%t", name, r.calls, r.err != nil, r.err != nil && r.failure == r.err.Error(), r.live)
		}
	}
	bg := context.Background()
	rebindFails := func(_ context.Context, rollback bool) error {
		if rollback {
			return nil
		}
		return errors.New("rebind failed")
	}
	alwaysFails := func(context.Context, bool) error { return errors.New("rebind failed") }

	if r := configure(bg, "--ok", port(), allowRebind, allowAdmit, nil); r.calls != 1 || r.err != nil || r.failure != "" || !r.live {
		t.Fatalf("success: calls=%d err=%t empty=%t live=%t", r.calls, r.err != nil, r.failure == "", r.live)
	}
	failed("validation", configure(bg, "--v", -1, allowRebind, allowAdmit, nil))
	failed("rebind", configure(bg, "--r", port(), rebindFails, allowAdmit, nil))
	failed("compensation", configure(bg, "--c", port(), alwaysFails, allowAdmit, nil))

	for _, text := range []string{"", "bad\xff"} {
		var set bool
		ctx := failingContext{Context: bg, failed: &set, err: errors.New(text)}
		r := configure(ctx, "--e", port(), allowRebind, func(context.Context) error { set = true; return nil }, nil)
		if r.calls != 1 || r.err == nil || r.failure == "" || !utf8.ValidString(r.failure) {
			t.Fatalf("unusable text of length %d: calls=%d failure length %d", len(text), r.calls, len(r.failure))
		}
	}

	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	failed("cancel before stop", configure(ctx, "--cb", port(), allowRebind, func(context.Context) error { cancel(); return nil }, nil))

	after := port()
	if r := configure(bg, "--ok2", after, allowRebind, allowAdmit, errors.New("disk full")); r.calls != 1 || r.err == nil ||
		!strings.Contains(r.err.Error(), "could not be saved; reload the device") {
		t.Fatalf("settle failed after success: calls=%d err=%t", r.calls, r.err != nil)
	}
	if f.state("ollama").port != after {
		t.Fatal("settle failed after success: effects undone")
	}
	if r := configure(bg, "--r2", port(), rebindFails, allowAdmit, errors.New("disk full")); r.calls != 1 || r.err == nil ||
		!strings.Contains(r.err.Error(), "previous settings were restored") || !strings.Contains(r.err.Error(), "could not be saved; reload the device") {
		t.Fatalf("settle failed after failure: calls=%d err=%t", r.calls, r.err != nil)
	}

	f.mustStartOllamaOn(after)
	f.set("crash-ollama")
	failed("start", configure(bg, "--s", port(), func(_ context.Context, rollback bool) error {
		if rollback {
			_ = os.Remove(f.ctl + "/crash-ollama")
		}
		return nil
	}, allowAdmit, nil))
	_ = os.Remove(f.ctl + "/crash-ollama")

	f.mustStartOllamaOn(after)
	ctx2, cancel2 := context.WithCancel(bg)
	defer cancel2()
	failed("cancel after stop", configure(ctx2, "--ca", port(), func(_ context.Context, rollback bool) error {
		if rollback {
			return nil
		}
		cancel2()
		return ctx2.Err()
	}, allowAdmit, nil))
}

func (f *opFix) mustStartOllamaOn(port int) {
	f.t.Helper()
	if err := f.e.StartWith(context.Background(), "ollama", startOpts{}); err != nil {
		f.t.Fatalf("start ollama: %s", plain(err))
	}
	awaitOp(f.t, "ollama serving", func() bool { return f.portOpen("ollama", port) })
}

func TestSettingsOpCommit(t *testing.T) {
	f := newSettingsFix(t)
	f.installOllamaWrapper()
	ports := []int{f.ports["ollama"]}
	t.Cleanup(func() { f.stopEnginesOnPorts("ollama", ports...) })
	port := func() int {
		p := fixturePort(t)
		ports = append(ports, p)
		return p
	}
	apply := func(ctx context.Context, p int, before func(context.Context) error) error {
		_, err := f.setPort(ctx, "ollama", p, before)
		f.assertLocksFree("ollama")
		return err
	}
	committed := func(name string, p int) {
		if f.state("ollama").port != p || !strings.Contains(f.overrideContent("ollama"), strconv.Itoa(p)) {
			t.Fatalf("%s: the port was not saved", name)
		}
	}
	bg := context.Background()

	p := port()
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	hook := f.installEmitHook()
	cancelNow := func(string, any) { cancel() }
	hook.Store(&cancelNow)
	err := apply(ctx, p, allowAdmit)
	hook.Store(nil)
	committed("stopped", p)
	if err != nil {
		t.Fatalf("stopped: %s", plain(err))
	}

	f.mustStartOllamaOn(p)
	p = port()
	err = apply(bg, p, allowAdmit)
	committed("running", p)
	if err != nil || !f.portOpen("ollama", p) {
		t.Fatalf("running: %s", plain(err))
	}

	p = port()
	f.set("crash-ollama")
	err = apply(bg, p, allowAdmit)
	_ = os.Remove(f.ctl + "/crash-ollama")
	committed("launch failed", p)
	if err == nil {
		t.Fatal("launch failed: no error")
	}

	f.mustStartOllamaOn(p)
	p = port()
	err = apply(bg, p, func(context.Context) error { f.want("ollama", "off"); return nil })
	committed("launch refused", p)
	if err == nil || !strings.Contains(err.Error(), "left stopped") {
		t.Fatalf("launch refused: %s", plain(err))
	}
	f.want("ollama", "on")

	err = apply(bg, port(), func(context.Context) error {
		writeFileChecked(t, f.overridePath("ollama"), []byte("damaged"), 0o600)
		return nil
	})
	if err == nil {
		t.Fatal("save failed: no error")
	}
}

const changedElsewhere = "settings changed by another PAIR process; stop the engine and try again"

// ollamaOps runs each operation that applies the override check to ollama.
func (f *opFix) ollamaOps(port int, admitted *int) map[string]func() error {
	bg := context.Background()
	admit := func(context.Context) error {
		if admitted != nil {
			*admitted++
		}
		return nil
	}
	return map[string]func() error{
		"setPort": func() error {
			_, err := f.setPort(bg, "ollama", port, admit)
			return err
		},
		"configure": func() error {
			_, err := f.e.ConfigureLaunch(bg, launchRequest(port, "--mine"), allowRebind, admit, allowSettle)
			return err
		},
		"start":        func() error { return f.e.StartWith(bg, "ollama", startOpts{}) },
		"restart":      func() error { return f.e.Restart(bg, "ollama") },
		"restore":      func() error { return f.e.restoreEnabled(bg, "ollama") },
		"installStart": func() error { return f.e.Install(bg, "ollama", true, startOpts{}) },
		"restartAfterAction": func() error {
			return f.e.restartAfterAction(bg, f.state("ollama"), "ollama", "custom_restart")
		},
	}
}

func TestSettingsOpOverrideStopped(t *testing.T) {
	shared := newSettingsFix(t)
	shared.installOllamaWrapper()
	for _, name := range []string{"setPort", "configure", "start", "restart", "restore", "installStart"} {
		t.Run(name, func(t *testing.T) {
			sub := *shared
			f := &sub
			f.t = t
			// A fresh manager over the one installed engine, on bundled values.
			_ = os.Remove(f.overridePath("ollama"))
			f.load()
			f.e.overrideDir = shared.e.overrideDir
			f.enableEditableOllama()
			f.want("ollama", "on")
			peerPort, minePort := fixturePort(t), fixturePort(t)
			t.Cleanup(func() {
				_ = f.e.Stop("ollama")
				for _, p := range []int{f.ports["ollama"], peerPort, minePort} {
					awaitOp(t, "ollama down", func() bool { return !f.portOpen("ollama", p) })
				}
			})
			if code := f.settingsPeer("launch", "ollama", peerPort); code != 0 {
				t.Fatalf("peer exit %d", code)
			}
			f.forget()
			if err := f.ollamaOps(minePort, nil)[name](); err != nil {
				t.Fatalf("%s: %s", name, plain(err))
			}
			want, wantText := peerPort, "--peer"
			switch name {
			case "setPort":
				want = minePort
				f.mustStartOllamaOn(want)
			case "configure":
				want, wantText = minePort, "--mine"
				f.mustStartOllamaOn(want)
			default:
				awaitOp(t, "ollama serving", func() bool { return f.portOpen("ollama", want) })
			}
			launched := "ollama-args:" + wantText
			if !strings.Contains(f.seen(), launched) || f.portOpen("ollama", f.ports["ollama"]) {
				t.Fatalf("%s did not launch with the file values", name)
			}
		})
	}
}

func TestSettingsOpOverrideRunning(t *testing.T) {
	f := newSettingsFix(t)
	f.installOllamaWrapper()
	f.addGenericRestartAction("ollama")
	oldPort, peerPort, minePort := f.ports["ollama"], fixturePort(t), fixturePort(t)
	t.Cleanup(func() { f.stopEnginesOnPorts("ollama", oldPort, peerPort, minePort) })
	f.mustStartOllama()
	if code := f.settingsPeer("launch", "ollama", peerPort); code != 0 {
		t.Fatalf("peer exit %d", code)
	}
	admitted := 0
	ops := f.ollamaOps(minePort, &admitted)
	for _, name := range []string{"setPort", "configure", "start", "restart", "restore", "installStart", "restartAfterAction"} {
		t.Run(name, func(t *testing.T) {
			snap, file, intent, seen := f.settingsSnapshot("ollama"), f.overrideContent("ollama"), f.saved(), f.effects()
			err := ops[name]()
			if err == nil || !strings.HasSuffix(err.Error(), changedElsewhere) || admitted != 0 {
				t.Fatalf("%s: not refused admits=%d", name, admitted)
			}
			if f.settingsSnapshot("ollama") != snap || f.overrideContent("ollama") != file || f.saved() != intent ||
				f.effects() != seen || !f.portOpen("ollama", oldPort) {
				t.Fatalf("%s had an effect", name)
			}
			f.assertLocksFree("ollama")
		})
	}
	if err := f.e.Stop("ollama"); err != nil {
		t.Fatalf("stop must not use the check: %s", plain(err))
	}
}

func TestSettingsOpOverrideLMSModelAction(t *testing.T) {
	f := newSettingsFix(t)
	f.installLMSActions(true)
	oldPort, peerPort := f.ports["lmstudio"], fixturePort(t)
	t.Cleanup(func() { f.stopEnginesOnPorts("lmstudio", oldPort, peerPort) })
	modelDir := f.setLMSDeleteRemovePath(filepath.Join(f.home, ".lmstudio", "models"), true)
	profileFile, profileBytes := f.seedValidLoadProfile(t, "demo/m")
	f.mustStartLMS()
	if code := f.settingsPeer("port", "lmstudio", peerPort); code != 0 {
		t.Fatalf("peer exit %d", code)
	}
	st := f.state("lmstudio")
	_, err := f.e.lmsModelAction(context.Background(), st, "delete_model", st.manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
	if err == nil || !strings.HasSuffix(err.Error(), changedElsewhere) {
		t.Fatalf("delete: not refused err=%t", err != nil)
	}
	if !exists(modelDir) || string(readBytesIfExists(profileFile)) != string(profileBytes) || !f.portOpen("lmstudio", oldPort) {
		t.Fatal("delete had an effect")
	}
}

func TestSettingsOpOverridePerCallPort(t *testing.T) {
	f := newSettingsFix(t)
	f.installOllamaWrapper()
	f.addGenericRestartAction("ollama")
	other, next := fixturePort(t), fixturePort(t)
	t.Cleanup(func() { f.stopEnginesOnPorts("ollama", f.ports["ollama"], other, next) })
	perCall := func() {
		if err := f.e.Stop("ollama"); err != nil {
			t.Fatalf("stop: %s", plain(err))
		}
		awaitOp(t, "ollama down", func() bool { return !f.portOpen("ollama", other) && !f.portOpen("ollama", next) })
		if err := f.e.StartWith(context.Background(), "ollama", startOpts{Port: other}); err != nil {
			t.Fatalf("start: %s", plain(err))
		}
		awaitOp(t, "ollama serving", func() bool { return f.portOpen("ollama", other) })
	}
	meets := func(name string) {
		st := f.state("ollama")
		st.mu.Lock()
		ok := st.running && st.port == other && st.plat.Runtime.Port != other
		st.mu.Unlock()
		if !ok || !f.portOpen("ollama", other) {
			t.Fatalf("%s does not meet an engine on a per-call port", name)
		}
	}
	perCall()
	ops := f.ollamaOps(next, nil)
	for _, name := range []string{"start", "restore", "installStart", "restart", "restartAfterAction", "configure", "setPort"} {
		if name == "setPort" {
			perCall()
		}
		meets(name)
		if err := ops[name](); err != nil {
			t.Fatalf("%s on a per-call port: %s", name, plain(err))
		}
	}

	// A save that fails leaves both ports as they were.
	perCall()
	meets("failed save")
	configured := f.state("ollama").plat.Runtime.Port
	if _, err := f.setPort(context.Background(), "ollama", fixturePort(t), f.spoilOverride()); err == nil {
		t.Fatal("spoiled save succeeded")
	}
	st := f.state("ollama")
	st.mu.Lock()
	listener, saved := st.port, st.plat.Runtime.Port
	st.mu.Unlock()
	awaitOp(t, "ollama serving", func() bool { return f.portOpen("ollama", other) })
	if listener != other || saved != configured {
		t.Fatalf("failed save: listener kept=%t configured kept=%t", listener == other, saved == configured)
	}
	if err := os.Remove(f.overridePath("ollama")); err != nil {
		t.Fatal("remove spoiled file")
	}
	f.want("ollama", "on")
	writeFileChecked(t, f.overridePath("ollama"), []byte(fmt.Sprintf(
		`{"engine":"ollama","platforms":{%q:{"runtime":{"port":%d,"launch_args":["--mine"]}}}}`,
		runtime.GOOS+"/"+runtime.GOARCH, configured)), 0o600)
	st.mu.Lock()
	args := []string{"--mine"}
	st.plat.Runtime.LaunchArgs, st.plat.Runtime.LaunchEnv = &args, nil
	st.mu.Unlock()
	if err := ops["start"](); err != nil {
		t.Fatalf("after a failed save: %s", plain(err))
	}
}

func TestSettingsOpOverrideFiles(t *testing.T) {
	host := runtime.GOOS + "/" + runtime.GOARCH
	t.Run("refused", func(t *testing.T) {
		f := newSettingsFix(t)
		f.installOllamaWrapper()
		f.addGenericRestartAction("ollama")
		t.Cleanup(func() { f.stopEnginesOnPorts("ollama", f.ports["ollama"]) })
		for how, data := range map[string]string{
			"malformed":  "damaged",
			"wrongName":  `{"engine":"lmstudio"}`,
			"invalid":    `{"engine":"ollama","runtime":{"mode":"other"}}`,
			"unreadable": "",
		} {
			_ = os.Remove(f.overridePath("ollama"))
			if how == "unreadable" {
				if err := os.Mkdir(f.overridePath("ollama"), 0o700); err != nil {
					t.Fatal("make folder")
				}
			} else {
				writeFileChecked(t, f.overridePath("ollama"), []byte(data), 0o600)
			}
			admitted := 0
			ops := f.ollamaOps(fixturePort(t), &admitted)
			for _, name := range []string{"setPort", "configure", "start", "restart", "restore", "installStart"} {
				snap, intent, seen := f.settingsSnapshot("ollama"), f.saved(), f.effects()
				if err := ops[name](); err == nil || admitted != 0 {
					t.Fatalf("%s %s: not refused admits=%d", how, name, admitted)
				}
				if f.settingsSnapshot("ollama") != snap || f.saved() != intent || f.effects() != seen || f.serving("ollama") {
					t.Fatalf("%s %s had an effect", how, name)
				}
			}
		}
	})
	t.Run("missing", func(t *testing.T) {
		f := newSettingsFix(t)
		f.installOllamaWrapper()
		moved := fixturePort(t)
		t.Cleanup(func() { f.stopEnginesOnPorts("ollama", f.ports["ollama"], moved) })
		if _, err := f.e.SetPort(context.Background(), "ollama", moved); err != nil {
			t.Fatalf("move: %s", plain(err))
		}
		if err := os.Remove(f.overridePath("ollama")); err != nil {
			t.Fatal("remove override")
		}
		f.mustStartOllama()
		if f.portOpen("ollama", moved) {
			t.Fatal("missing file kept the old override")
		}
	})
	t.Run("platform", func(t *testing.T) {
		f := newSettingsFix(t)
		f.installOllamaWrapper()
		shared, mine := fixturePort(t), fixturePort(t)
		t.Cleanup(func() { f.stopEnginesOnPorts("ollama", f.ports["ollama"], shared, mine) })
		writeFileChecked(t, f.overridePath("ollama"), []byte(fmt.Sprintf(
			`{"engine":"ollama","runtime":{"port":%d},"platforms":{%q:{"runtime":{"port":%d,"launch_args":["%d","--plat"]}}}}`,
			shared, host, mine, mine)), 0o600)
		if err := f.e.StartWith(context.Background(), "ollama", startOpts{}); err != nil {
			t.Fatalf("start: %s", plain(err))
		}
		awaitOp(t, "ollama serving", func() bool { return f.portOpen("ollama", mine) })
		if !strings.Contains(f.seen(), "--plat") {
			t.Fatal("platform launch arguments not used")
		}
	})
}

// reloadedManager is a new manager over the installed engine that loaded the
// override folder as at startup.
func (f *opFix) reloadedManager() {
	f.t.Helper()
	dir := f.e.overrideDir
	f.load()
	f.e.overrideDir = dir
	f.enableEditableOllama()
	if err := f.e.reg.LoadOverrideDir(dir); err != nil {
		f.t.Fatal("load overrides")
	}
	delete(f.e.engines, "ollama")
}

func (f *opFix) writeOverride(name, runtimeJSON string) {
	f.t.Helper()
	writeFileChecked(f.t.(*testing.T), filepath.Join(f.e.overrideDir, name), []byte(fmt.Sprintf(
		`{"engine":"ollama","platforms":{%q:{"runtime":{%s}}}}`, runtime.GOOS+"/"+runtime.GOARCH, runtimeJSON)), 0o600)
}

// ownCopy gives a subtest its own view of the one installed engine, with no
// override files, saved intent on and everything stopped afterwards.
func (f *opFix) ownCopy(t *testing.T, ports ...int) *opFix {
	t.Helper()
	sub := *f
	sub.t = t
	if err := os.RemoveAll(sub.e.overrideDir); err != nil {
		t.Fatal("clear overrides")
	}
	if err := os.MkdirAll(sub.e.overrideDir, 0o700); err != nil {
		t.Fatal("override dir")
	}
	sub.want("ollama", "on")
	sub.forget()
	t.Cleanup(func() {
		_ = sub.e.Stop("ollama")
		for _, p := range append(ports, sub.ports["ollama"]) {
			awaitOp(t, "ollama down", func() bool { return !sub.portOpen("ollama", p) })
		}
	})
	return &sub
}

func TestSettingsOpOverrideOtherNames(t *testing.T) {
	shared := newSettingsFix(t)
	shared.installOllamaWrapper()
	const marker = "ollama-args:--extra"
	for _, withOwn := range []bool{false, true} {
		for _, running := range []bool{false, true} {
			for _, op := range []string{"start", "setPort"} {
				t.Run(fmt.Sprintf("own=%t running=%t %s", withOwn, running, op), func(t *testing.T) {
					theirs, moved, next := fixturePort(t), fixturePort(t), fixturePort(t)
					f := shared.ownCopy(t, theirs, moved, next)
					f.writeOverride("my-ollama.json", fmt.Sprintf(`"port":%d,"launch_args":["--extra"]`, theirs))
					f.reloadedManager()
					want := theirs
					if running {
						if err := f.e.Start(context.Background(), "ollama"); err != nil {
							t.Fatalf("start: %s", plain(err))
						}
						awaitOp(t, "ollama serving", func() bool { return f.portOpen("ollama", theirs) })
					}
					if withOwn {
						if _, err := f.e.SetPort(context.Background(), "ollama", moved); err != nil {
							t.Fatalf("move: %s", plain(err))
						}
						want = moved
					}
					var err error
					if op == "start" {
						err = f.e.StartWith(context.Background(), "ollama", startOpts{})
					} else {
						want = next
						_, err = f.e.SetPort(context.Background(), "ollama", next)
						if err == nil && !running {
							err = f.e.Start(context.Background(), "ollama")
						}
					}
					if err != nil {
						t.Fatalf("%s: %s", op, plain(err))
					}
					awaitOp(t, "ollama serving", func() bool { return f.portOpen("ollama", want) })
					args := f.state("ollama").plat.Runtime.LaunchArgs
					if args == nil || !slices.Equal(*args, []string{"--extra"}) || !strings.Contains(f.seen(), marker) {
						t.Fatalf("%s lost the other file's launch arguments", op)
					}
					if f.state("ollama").plat.Runtime.Port != want {
						t.Fatalf("%s lost the port", op)
					}
				})
			}
		}
	}
	// None of these switches the check off, so they can share one folder.
	for _, running := range []bool{false, true} {
		t.Run(fmt.Sprintf("uncounted files running=%t", running), func(t *testing.T) {
			peers := fixturePort(t)
			f := shared.ownCopy(t, peers)
			f.reloadedManager()
			if running {
				f.mustStartOllama()
			}
			for name, data := range map[string]string{"damaged.json": "damaged", "lm.json": `{"engine":"lmstudio"}`,
				"unnamed.json": `{}`, "ollama.json.bak": `{"engine":"ollama"}`} {
				writeFileChecked(t, filepath.Join(f.e.overrideDir, name), []byte(data), 0o600)
			}
			if err := os.Mkdir(filepath.Join(f.e.overrideDir, "folder.json"), 0o700); err != nil {
				t.Fatal("make folder")
			}
			f.writeOverride("ollama.json", fmt.Sprintf(`"port":%d`, peers))
			err := f.e.StartWith(context.Background(), "ollama", startOpts{})
			if running && (err == nil || !strings.HasSuffix(err.Error(), changedElsewhere)) {
				t.Fatal("peer change not refused")
			}
			if !running && (err != nil || f.state("ollama").plat.Runtime.Port != peers) {
				t.Fatalf("peer change not reloaded: %s", plain(err))
			}
		})
	}
	t.Run("folder cannot be listed", func(t *testing.T) {
		f := shared.ownCopy(t)
		f.reloadedManager()
		if err := os.Chmod(f.e.overrideDir, 0o300); err != nil {
			t.Fatal("chmod")
		}
		t.Cleanup(func() { _ = os.Chmod(f.e.overrideDir, 0o700) })
		if _, err := os.ReadDir(f.e.overrideDir); err == nil {
			t.Fatal("folder is still listable")
		}
		err := f.e.StartWith(context.Background(), "ollama", startOpts{})
		if err == nil || !strings.Contains(err.Error(), "could not be read") {
			t.Fatalf("unlistable folder: %s", plain(err))
		}
	})
}

func TestSettingsOpOverrideEmits(t *testing.T) {
	f := newSettingsFix(t)
	var ports []int
	var held []bool
	hook := f.installEmitHook()
	record := func(method string, params any) {
		if status, ok := params.(EngineStatus); ok && method == "engine:state-changed" {
			ports = append(ports, status.Port)
			held = append(held, f.settingsPeer("probe", "ollama", 0) == peerExitBusy)
		}
	}
	hook.Store(&record)
	apply := func() {
		err := f.cancelPort(fixturePort(t))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("set port: %s", plain(err))
		}
	}
	apply()
	if len(ports) != 0 {
		t.Fatalf("no reload emitted %d states", len(ports))
	}
	peers := fixturePort(t)
	f.writeOverride("ollama.json", fmt.Sprintf(`"port":%d`, peers))
	apply()
	if len(ports) != 1 || ports[0] != peers || !held[0] {
		t.Fatalf("reload: states=%d", len(ports))
	}
	apply()
	if len(ports) != 1 {
		t.Fatalf("second check emitted %d states", len(ports)-1)
	}
}

func TestSettingsOpOverrideEnvironment(t *testing.T) {
	shared := newSettingsFix(t)
	shared.installOllamaWrapper()
	const assignment = "PAIR_MARK=peer"
	has := func(f *opFix) bool {
		env := f.state("ollama").plat.Runtime.LaunchEnv
		return env != nil && slices.Contains(*env, assignment)
	}
	for _, running := range []bool{false, true} {
		t.Run(fmt.Sprintf("running=%t", running), func(t *testing.T) {
			f := shared.ownCopy(t)
			f.reloadedManager()
			if running {
				f.mustStartOllama()
			}
			f.writeOverride("ollama.json", `"launch_env":["`+assignment+`"]`)
			err := f.e.StartWith(context.Background(), "ollama", startOpts{})
			if running {
				if err == nil || !strings.HasSuffix(err.Error(), changedElsewhere) || has(f) {
					t.Fatal("environment change not refused")
				}
				return
			}
			if err != nil || !has(f) {
				t.Fatalf("environment not reloaded: %s", plain(err))
			}
			awaitOp(t, "ollama serving", func() bool { return f.serving("ollama") })
		})
	}
}

func TestSettingsOpFailureText(t *testing.T) {
	for _, c := range []struct {
		text string
		keep int
	}{
		{strings.Repeat("a", 1000), 1000},
		{strings.Repeat("a", 1001), 1000},
		{"a" + strings.Repeat("é", 600), 999},
		{"aaa" + strings.Repeat("\U0001F600", 300), 999},
	} {
		got := failureText(errors.New(c.text))
		if len(got) != c.keep || !utf8.ValidString(got) || !strings.HasPrefix(c.text, got) {
			t.Fatalf("length %d kept %d valid=%t", len(c.text), len(got), utf8.ValidString(got))
		}
	}

	f := newSettingsFix(t)
	f.installLMSActions(false)
	f.state("lmstudio").plat.Runtime.EditableLaunch = &EditableLaunch{FixedArgs: []string{}, Controls: []LaunchControl{
		{Env: []string{"PAIR_PORT"}, Value: "{server.port}"},
		{Env: []string{"PAIR_HOST"}, Value: "{server.host}"},
	}}
	port := f.ports["lmstudio"]
	t.Cleanup(func() { f.stopEnginesOnPorts("lmstudio", port) })
	f.mustStartLMS()
	// Without a probe the failed command's own output is what gets reported.
	f.state("lmstudio").plat.Runtime.Ready = nil
	writeFileChecked(t, f.home+"/.lmstudio/bin/lms", []byte("#!/bin/sh\n"+
		"i=0; while [ $i -lt 200 ]; do printf 'sortie \\303\\251chou\\303\\251e '; i=$((i+1)); done\nexit 1\n"), 0o700)
	var failure string
	_, err := f.e.ConfigureLaunch(context.Background(), settings.Configure{Engine: "lmstudio", OperationID: "op-stop",
		Settings: settings.Config{ServerPort: fixturePort(t), ProxyPort: 1}}, allowRebind, allowAdmit,
		func(_ context.Context, text string) error { failure = text; return nil })
	if err == nil || len(err.Error()) <= 1000 {
		t.Fatalf("stop did not fail with long output: %s", plain(err))
	}
	if failure == "" || len(failure) > 1000 || !utf8.ValidString(failure) || !strings.HasPrefix(err.Error(), failure) {
		t.Fatalf("failure length %d", len(failure))
	}
}

// fakeBroker answers the manager's settings requests on the calling goroutine.
type fakeBroker struct {
	m        *Manager
	requests []settings.Relay
	cancels  int
	answer   func(settings.Relay) (reply bool, failure string)
}

func newFakeBroker(f *opFix) *fakeBroker {
	b := &fakeBroker{m: &Manager{exec: f.e}, answer: func(settings.Relay) (bool, string) { return true, "" }}
	b.m.settingsRelay.send = func(method string, params any) error {
		if method == "engine:settings-cancel" {
			b.cancels++
			return nil
		}
		request, ok := params.(settings.Relay)
		if !ok {
			return errors.New("unexpected message")
		}
		b.requests = append(b.requests, request)
		if reply, failure := b.answer(request); reply {
			b.reply(request.ID, failure)
		}
		return nil
	}
	return b
}

func (b *fakeBroker) reply(id, failure string) {
	raw, _ := json.Marshal(settingsReply{ID: id, Result: json.RawMessage(`{}`), Error: failure})
	b.m.settingsRelay.reply(raw)
}

func (b *fakeBroker) methods() string {
	var names []string
	for _, r := range b.requests {
		names = append(names, r.Method)
	}
	return strings.Join(names, " ")
}

func (b *fakeBroker) carried(engine, id string) bool {
	for _, r := range b.requests {
		if r.Request.Engine != engine || r.Request.RequestID != id || r.ID == "" {
			return false
		}
	}
	return true
}

func TestSettingsOpRelayCallbacks(t *testing.T) {
	f := newSettingsFix(t)
	f.installOllamaWrapper()
	ports := []int{f.ports["ollama"]}
	t.Cleanup(func() { f.stopEnginesOnPorts("ollama", ports...) })
	port := func() int {
		p := fixturePort(t)
		ports = append(ports, p)
		return p
	}
	bg := context.Background()
	b := newFakeBroker(f)

	p := port()
	if _, err := b.m.configureLaunchSettings(bg, launchRequest(p, "--relay")); err != nil {
		t.Fatalf("configure: %s", plain(err))
	}
	if b.methods() != "admit-attempt rebind settle-attempt" || !b.carried("ollama", "op-arb") || b.requests[2].Failure != "" {
		t.Fatalf("configure sent %s", b.methods())
	}

	b = newFakeBroker(f)
	b.answer = func(r settings.Relay) (bool, string) {
		if r.Method == "rebind" {
			return true, "no proxy"
		}
		return true, ""
	}
	_, err := b.m.configureLaunchSettings(bg, launchRequest(port(), "--relay2"))
	if err == nil || b.methods() != "admit-attempt rebind rollback settle-attempt" || b.requests[3].Failure != err.Error() {
		t.Fatalf("failed configure sent %s", b.methods())
	}

	run := func(method string) error {
		_, err := b.m.configureLaunchSettings(bg, launchRequest(port(), "--relay3"))
		return err
	}
	for _, method := range []string{"admit-attempt", "settle-attempt"} {
		for _, how := range []string{"error", "lost", "silent"} {
			b = newFakeBroker(f)
			released := false
			var silent string
			release := make(chan struct{})
			var watchdog *time.Timer
			if how == "silent" {
				b.m.callbackLimit = 100 * time.Millisecond
			}
			send := b.m.settingsRelay.send
			b.m.settingsRelay.send = func(m string, params any) error {
				if r, ok := params.(settings.Relay); ok && r.Method == method && how == "lost" {
					return errors.New("broker gone")
				}
				return send(m, params)
			}
			b.answer = func(r settings.Relay) (bool, string) {
				if r.Method != method {
					return true, ""
				}
				if how == "error" {
					return true, "not admitted"
				}
				silent = r.ID
				// Releases a call that ignores its limit, so the test fails instead of hanging.
				watchdog = time.AfterFunc(3*time.Second, func() { b.reply(r.ID, ""); close(release) })
				return false, ""
			}
			before := f.overrideContent("ollama")
			err := run(method)
			if watchdog != nil && !watchdog.Stop() {
				<-release
				released = true
			}
			if err == nil || released {
				t.Fatalf("%s %s: refused=%t limit ignored=%t", method, how, err != nil, released)
			}
			if strings.HasPrefix(method, "admit") && f.overrideContent("ollama") != before {
				t.Fatalf("%s %s had an effect", method, how)
			}
			if how == "silent" {
				if b.cancels != 1 {
					t.Fatalf("%s: cancels=%d", method, b.cancels)
				}
				b.reply(silent, "")
				if len(b.m.settingsRelay.pending) != 0 {
					t.Fatalf("%s: late reply left a pending call", method)
				}
			}
			f.assertLocksFree("ollama")
		}
	}
}

func TestSettingsOpOverrideCaseVariant(t *testing.T) {
	shared := newSettingsFix(t)
	shared.installOllamaWrapper()
	isSameAsLower := func(t *testing.T, dir string) bool {
		t.Helper()
		upper, err := os.Stat(filepath.Join(dir, "Ollama.json"))
		if err != nil {
			t.Fatalf("stat Ollama.json: %v", err)
		}
		lower, err := os.Stat(filepath.Join(dir, "ollama.json"))
		same := err == nil && os.SameFile(upper, lower)
		if runtime.GOOS == "darwin" && !same {
			t.Fatal("expected case-insensitive volume on macOS")
		}
		if runtime.GOOS == "linux" && same {
			t.Fatal("expected case-sensitive volume on Linux")
		}
		return same
	}
	t.Run("stopped and after port change", func(t *testing.T) {
		f := shared.ownCopy(t)
		f.reloadedManager()
		peers := fixturePort(t)
		f.writeOverride("Ollama.json", fmt.Sprintf(`"port":%d`, peers))
		same := isSameAsLower(t, f.e.overrideDir)
		if !same {
			// Load Ollama.json so memory holds a non-default port, then change it.
			f.reloadedManager()
			initial := peers
			later := fixturePort(t)
			f.writeOverride("Ollama.json", fmt.Sprintf(`"port":%d`, later))
			err := f.cancelPort(fixturePort(t))
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("stopped separate file: got %s, want a cancel before the save", plain(err))
			}
			if got := f.state("ollama").plat.Runtime.Port; got != initial {
				t.Fatalf("stopped separate file: port=%d, want %d", got, initial)
			}
			return
		}
		err := f.cancelPort(fixturePort(t))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stopped check: got %s, want a cancel before the save", plain(err))
		}
		if got := f.state("ollama").plat.Runtime.Port; got != peers {
			t.Fatalf("stopped same file: port=%d, want %d", got, peers)
		}
		moved := fixturePort(t)
		if _, err := f.e.SetPort(context.Background(), "ollama", moved); err != nil {
			t.Fatalf("set port: %s", plain(err))
		}
		later := fixturePort(t)
		f.writeOverride("Ollama.json", fmt.Sprintf(`"port":%d`, later))
		err = f.cancelPort(fixturePort(t))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("after setPort check: got %s, want a cancel before the save", plain(err))
		}
		if got := f.state("ollama").plat.Runtime.Port; got != later {
			t.Fatalf("after setPort: port=%d, want %d", got, later)
		}
	})
	t.Run("running", func(t *testing.T) {
		peers := fixturePort(t)
		f := shared.ownCopy(t, peers)
		f.reloadedManager()
		f.writeOverride("Ollama.json", fmt.Sprintf(`"port":%d`, peers))
		same := isSameAsLower(t, f.e.overrideDir)
		if same {
			_ = os.Remove(filepath.Join(f.e.overrideDir, "Ollama.json"))
			f.mustStartOllama()
			f.writeOverride("Ollama.json", fmt.Sprintf(`"port":%d`, peers))
			err := f.e.StartWith(context.Background(), "ollama", startOpts{})
			if err == nil || !strings.HasSuffix(err.Error(), changedElsewhere) {
				t.Fatalf("running same file: got %s, want %s", plain(err), changedElsewhere)
			}
		} else {
			f.reloadedManager()
			initial := peers
			if err := f.e.Start(context.Background(), "ollama"); err != nil {
				t.Fatalf("start: %s", plain(err))
			}
			awaitOp(t, "ollama serving", func() bool { return f.portOpen("ollama", initial) })
			f.writeOverride("Ollama.json", fmt.Sprintf(`"port":%d`, fixturePort(t)))
			err := f.cancelPort(fixturePort(t))
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("running separate file: got %s, want a cancel before the save", plain(err))
			}
			if got := f.state("ollama").plat.Runtime.Port; got != initial {
				t.Fatalf("running separate file: port=%d, want %d", got, initial)
			}
		}
	})
	t.Run("differently named link stays another file", func(t *testing.T) {
		f := shared.ownCopy(t)
		f.reloadedManager()
		peers := fixturePort(t)
		f.writeOverride("ollama.json", fmt.Sprintf(`"port":%d`, peers))
		link := filepath.Join(f.e.overrideDir, "alias.json")
		if err := os.Symlink("ollama.json", link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		_, found, err := f.e.reg.resolveOverride(f.e.overrideDir, "ollama")
		if err != nil || found {
			t.Fatalf("link: found=%t err=%v, want false nil", found, err)
		}
	})
}

func TestSettingsOpSavedPortReadsOnlyTheAuthoritativeFile(t *testing.T) {
	f := newSettingsFix(t)
	const engine = "ollama"
	st := f.state(engine)
	old := st.plat.Runtime.Port
	if port, err := f.e.savedOverridePort(engine); port != old || err != nil {
		t.Fatal("an absent override did not supply the bundled port")
	}
	saved := fixturePort(t)
	f.writeOverride("ollama.json", fmt.Sprintf(`"port":%d`, saved))
	// A port observation must not wait on an operation or touch state.
	st.lockOperation()
	defer st.unlockOperation()
	if err := f.e.underEngineLock(engine, func(_ *enginecoord.EngineLock, lockErr error) error {
		if lockErr != nil {
			return lockErr
		}
		result := make(chan bool, 1)
		go func() {
			port, err := f.e.savedOverridePort(engine)
			result <- port == saved && err == nil
		}()
		select {
		case ok := <-result:
			if !ok {
				t.Error("the observation did not return the saved port")
			}
		case <-time.After(2 * time.Second):
			t.Error("a saved port read waited for the operation")
		}
		return nil
	}); err != nil {
		t.Fatal("could not hold the engine lock")
	}
	if got := st.plat.Runtime.Port; got != old {
		t.Fatal("a saved port read changed manager memory")
	}
	f.writeOverride("alias.json", fmt.Sprintf(`"port":%d`, fixturePort(t)))
	if port, err := f.e.savedOverridePort(engine); port != 0 || err != nil {
		t.Fatal("an override with a competing file supplied a port")
	}
	if os.Remove(filepath.Join(f.e.overrideDir, "alias.json")) != nil ||
		os.WriteFile(f.overridePath(engine), []byte("{"), 0o600) != nil {
		t.Fatal("could not damage the test override")
	}
	if port, err := f.e.savedOverridePort(engine); port != 0 || err == nil {
		t.Fatal("a malformed override did not refuse the read")
	}
}

func TestSettingsOpOverrideInvalidOthers(t *testing.T) {
	shared := newSettingsFix(t)
	shared.installOllamaWrapper()
	plat := runtime.GOOS + "/" + runtime.GOARCH
	cases := []struct {
		name      string
		file      string
		data      string
		wantLoad  bool
		wantFound bool
	}{
		{
			name:      "bad runtime mode",
			file:      "bad-mode.json",
			data:      fmt.Sprintf(`{"engine":"ollama","platforms":{%q:{"runtime":{"mode":"bogus","port":%%d}}}}`, plat),
			wantLoad:  false,
			wantFound: true,
		},
		{
			name:      "capitalized Engine key with only a port",
			file:      "cap-engine.json",
			data:      fmt.Sprintf(`{"Engine":"ollama","platforms":{%q:{"runtime":{"port":%%d}}}}`, plat),
			wantLoad:  false,
			wantFound: true,
		},
		{
			name:      "valid partial override",
			file:      "valid-other.json",
			data:      fmt.Sprintf(`{"engine":"ollama","platforms":{%q:{"runtime":{"port":%%d}}}}`, plat),
			wantLoad:  true,
			wantFound: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := shared.ownCopy(t)
			f.reloadedManager()
			otherPort := fixturePort(t)
			ownPort := fixturePort(t)
			writeFileChecked(t, filepath.Join(f.e.overrideDir, tc.file), []byte(fmt.Sprintf(tc.data, otherPort)), 0o600)
			// Verify what LoadOverrideDir does with the file on a fresh registry.
			loader := NewRegistry()
			if err := loader.LoadFS(bundledManifests, "manifests"); err != nil {
				t.Fatalf("load bundled: %v", err)
			}
			defaultPort, _ := loader.bundledDefaultPort("ollama")
			if err := loader.LoadOverrideDir(f.e.overrideDir); err != nil {
				t.Fatalf("LoadOverrideDir: %v", err)
			}
			loaded, _ := loader.Get("ollama")
			lp, _ := loaded.HostPlatform()
			if tc.wantLoad && lp.Runtime.Port != otherPort {
				t.Fatalf("LoadOverrideDir port=%d, want %d (loaded)", lp.Runtime.Port, otherPort)
			}
			if !tc.wantLoad && lp.Runtime.Port != defaultPort {
				t.Fatalf("LoadOverrideDir port=%d, want %d (skipped)", lp.Runtime.Port, defaultPort)
			}
			// Now check resolveOverride against a changed ollama.json.
			f.writeOverride("ollama.json", fmt.Sprintf(`"port":%d`, ownPort))
			rt, found, err := f.e.reg.resolveOverride(f.e.overrideDir, "ollama")
			if err != nil {
				t.Fatalf("resolveOverride: %v", err)
			}
			if found != tc.wantFound {
				t.Fatalf("resolveOverride found=%t, want %t", found, tc.wantFound)
			}
			if tc.wantFound && rt.Port != ownPort {
				t.Fatalf("resolveOverride port=%d, want %d", rt.Port, ownPort)
			}
		})
	}
	t.Run("running refuses peer change past invalid other", func(t *testing.T) {
		peers := fixturePort(t)
		f := shared.ownCopy(t, peers)
		f.reloadedManager()
		f.mustStartOllama()
		writeFileChecked(t, filepath.Join(f.e.overrideDir, "bad-mode.json"),
			[]byte(fmt.Sprintf(`{"engine":"ollama","platforms":{%q:{"runtime":{"mode":"bogus","port":%d}}}}`, plat, fixturePort(t))), 0o600)
		f.writeOverride("ollama.json", fmt.Sprintf(`"port":%d`, peers))
		err := f.e.StartWith(context.Background(), "ollama", startOpts{})
		if err == nil || !strings.HasSuffix(err.Error(), changedElsewhere) {
			t.Fatalf("running with invalid other: got %s, want %s", plain(err), changedElsewhere)
		}
	})
}
