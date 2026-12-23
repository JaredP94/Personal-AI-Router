// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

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

func (f *opFix) enableEditableOllama() {
	f.t.Helper()
	st := f.state("ollama")
	st.plat.Runtime.EditableLaunch = &EditableLaunch{
		FixedArgs: []string{},
		Controls: []LaunchControl{
			{Env: []string{"PAIR_PORT"}, Value: "{server.port}"},
		},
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
	if err := f.e.startOp(context.Background(), "ollama", startOpts{}); err != nil {
		f.t.Fatalf("start ollama: %s", plain(err))
	}
	waitFor(f.t, "ollama serving", func() bool { return f.serving("ollama") })
}

func (f *opFix) mustStartLMS() {
	f.t.Helper()
	if err := f.e.startOp(context.Background(), "lmstudio", startOpts{}); err != nil {
		f.t.Fatalf("start lmstudio: %s", plain(err))
	}
	waitFor(f.t, "lmstudio serving", func() bool { return f.serving("lmstudio") })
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
		waitFor(f.t, fmt.Sprintf("%s port %d down", engine, p), func() bool { return !f.portOpen(engine, p) })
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
		f.set("release")
		waitFor(f.t, "child ended for "+engine, func() bool { return f.flag("ended") })
		_ = os.Remove(f.ctl + "/hang-" + engine)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	f.t.Cleanup(cleanup)
	waitFor(f.t, "child started for "+engine, func() bool { return f.flag("started") })
	return cleanup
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
	runSetPort := func(t *testing.T, useNew, running, failWrite bool) outcome {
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
		if failWrite {
			writeFileChecked(t, f.overridePath("ollama"), []byte(`{"engine":"wrong"}`), 0o600)
		}
		beforeIntent := f.saved()
		var (
			status EngineStatus
			err    error
		)
		if useNew {
			status, err = f.e.setPortOp(context.Background(), "ollama", newPort)
		} else {
			status, err = f.e.SetPort(context.Background(), "ollama", newPort)
		}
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
			seen:     f.norm(f.seen(), oldPort, newPort),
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
			oldOut := runSetPort(t, false, tc.running, tc.failWrite)
			newOut := runSetPort(t, true, tc.running, tc.failWrite)
			if oldOut != newOut {
				t.Fatalf("mismatch:\nold=%+v\nnew=%+v", oldOut, newOut)
			}
			if tc.failWrite {
				if newOut.errText == "nil" || !newOut.oldOpen || newOut.newOpen {
					t.Fatalf("port-write-fail expected error and restored old port: %+v", newOut)
				}
			}
		})
	}

	runConfigure := func(t *testing.T, useNew bool, mode string) outcome {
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
		if mode == "write-fail" {
			writeFileChecked(t, f.overridePath("ollama"), []byte(`{"engine":"wrong"}`), 0o600)
		}
		if mode == "start-fail" || mode == "comp-fail" {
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
			if rollback && mode == "comp-fail" {
				return errors.New("rollback boom")
			}
			return nil
		}
		beforeIntent := f.saved()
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
		if useNew {
			res, err = f.e.configureLaunchOp(context.Background(), cfg, rebind)
		} else {
			res, err = f.e.ConfigureLaunch(context.Background(), cfg, rebind)
		}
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
			seen:     f.norm(f.seen(), oldPort, newPort),
			rebinds:  rebinds,
		}
		f.assertLocksFree("ollama")
		return out
	}

	for _, mode := range []string{"stopped", "running", "unchanged", "write-fail", "rebind-fail", "start-fail", "comp-fail"} {
		t.Run("launch-"+mode, func(t *testing.T) {
			oldOut := runConfigure(t, false, mode)
			newOut := runConfigure(t, true, mode)
			if oldOut != newOut {
				t.Fatalf("mismatch:\nold=%+v\nnew=%+v", oldOut, newOut)
			}
			switch mode {
			case "write-fail", "rebind-fail", "start-fail":
				if !strings.Contains(newOut.errText, "previous settings were restored") || !newOut.oldOpen || newOut.newOpen {
					t.Fatalf("launch-%s expected restored old port: %+v", mode, newOut)
				}
			case "comp-fail":
				if !strings.Contains(newOut.errText, "left stopped") || newOut.oldOpen || newOut.newOpen {
					t.Fatalf("launch-comp-fail expected left stopped: %+v", newOut)
				}
			}
		})
	}
}

func TestSettingsOpSetPortRefusedLaunch(t *testing.T) {
	f := newSettingsFix(t)
	f.installOllamaWrapper()
	oldPort := f.ports["ollama"]
	newPort := fixturePort(t)
	f.mustStartOllama()
	t.Cleanup(func() {
		f.stopEnginesOnPorts("ollama", oldPort, newPort)
	})
	var emitted atomic.Int32
	origEmit := f.e.emit
	f.e.emit = func(method string, params any) {
		if method == "engine:state-changed" {
			emitted.Add(1)
		}
		if origEmit != nil {
			origEmit(method, params)
		}
	}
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
	})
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
	modelFile := filepath.Join(f.models, "kept.gguf")
	writeFileChecked(t, modelFile, []byte("keep-model"), 0o600)
	profileFile := filepath.Join(f.base, "lmstudio-load-profiles.json")
	writeFileChecked(t, profileFile, []byte(`{"profiles":{"demo/m":{}}}`), 0o600)

	var callbackCount atomic.Int32
	origEmit := f.e.emit
	f.e.emit = func(method string, params any) {
		callbackCount.Add(1)
		if origEmit != nil {
			origEmit(method, params)
		}
	}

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

	_, err := f.e.setPortOp(context.Background(), "ollama", fixturePort(t))
	if !errors.Is(err, enginecoord.ErrBusy) {
		t.Fatalf("setPortOp: want ErrBusy, got %s", plain(err))
	}
	_, err = f.e.configureLaunchOp(context.Background(), settings.Configure{
		Engine:      "ollama",
		OperationID: "op-busy",
		Settings:    settings.Config{ServerPort: fixturePort(t), ProxyPort: fixturePort(t), LaunchText: "--busy"},
	}, func(context.Context, bool) error { rebindCalled = true; return nil })
	if !errors.Is(err, enginecoord.ErrBusy) || rebindCalled {
		t.Fatalf("configureLaunchOp: want ErrBusy and no rebind, got %s rebind=%t", plain(err), rebindCalled)
	}
	err = f.e.restartAfterActionOp(context.Background(), f.state("ollama"), "ollama", "custom_restart")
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
	if _, err := f.e.setPortOp(context.Background(), "lmstudio", newLMSPort); err != nil {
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
	beforeLMSModel := readBytesIfExists(modelFile)

	for _, action := range []string{"load_model", "unload_model", "delete_model"} {
		_, err = f.e.lmsModelActionOp(context.Background(), f.state("lmstudio"), action, f.state("lmstudio").manifest.Actions[action], json.RawMessage(`{"model":"demo/m"}`))
		if !errors.Is(err, enginecoord.ErrBusy) {
			t.Fatalf("lmsModelActionOp(%s): want ErrBusy, got %s", action, plain(err))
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
		!bytes.Equal(readBytesIfExists(modelFile), beforeLMSModel) ||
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
	go func() {
		_, err := f.e.configureLaunchOp(context.Background(), settings.Configure{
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
		})
		done <- err
	}()
	t.Cleanup(func() {
		closeRebind()
		closeRollback()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
		f.stopEnginesOnPorts("ollama", oldPort, newPort)
	})

	select {
	case <-inRebind:
	case err := <-done:
		t.Fatalf("configureLaunchOp returned before rebind: %s", plain(err))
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
		t.Fatalf("configureLaunchOp returned before rollback: %s", plain(err))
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

	modelFile := filepath.Join(shared.home, ".lmstudio", "models", "demo-model.gguf")
	writeFileChecked(t, modelFile, []byte("lms-model"), 0o600)
	profileFile := filepath.Join(shared.base, "lmstudio-load-profiles.json")
	profileBytes := []byte(`{"profiles":{"demo/m":{}}}`)
	writeFileChecked(t, profileFile, profileBytes, 0o600)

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

			if _, err := f.e.setPortOp(context.Background(), "ollama", fixturePort(t)); !errors.Is(err, wantErr) {
				t.Fatalf("setPortOp %s: %s", how, plain(err))
			}
			if _, err := f.e.configureLaunchOp(context.Background(), settings.Configure{
				Engine:      "ollama",
				OperationID: "op-blk",
				Settings:    settings.Config{ServerPort: fixturePort(t), ProxyPort: fixturePort(t), LaunchText: "--blk"},
			}, func(context.Context, bool) error { rebindCalled = true; return nil }); !errors.Is(err, wantErr) || rebindCalled {
				t.Fatalf("configureLaunchOp %s: %s rebind=%t", how, plain(err), rebindCalled)
			}
			if err := f.e.restartAfterActionOp(context.Background(), f.state("ollama"), "ollama", "custom_restart"); !errors.Is(err, wantErr) {
				t.Fatalf("restartAfterActionOp %s: %s", how, plain(err))
			}
			for _, action := range []string{"load_model", "unload_model", "delete_model"} {
				if _, err := f.e.lmsModelActionOp(context.Background(), f.state("lmstudio"), action, f.state("lmstudio").manifest.Actions[action], json.RawMessage(`{"model":"demo/m"}`)); !errors.Is(err, wantErr) {
					t.Fatalf("lmsModelActionOp(%s) %s: %s", action, how, plain(err))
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
			if !exists(modelFile) || !bytes.Equal(readBytesIfExists(profileFile), profileBytes) {
				t.Fatalf("blocked delete_model %s removed model or load profile", how)
			}
			f.assertLocksFree("ollama")
			f.assertLocksFree("lmstudio")
		})
	}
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
				_, err := f.e.configureLaunchOp(context.Background(), settings.Configure{
					Engine:      "ollama",
					OperationID: "op-resume",
					Resume:      true,
					Settings:    settings.Config{ServerPort: newPort, ProxyPort: fixturePort(t), LaunchText: "--resume"},
				}, func(context.Context, bool) error { rebindCalled = true; return nil })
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
				_, err := f.e.configureLaunchOp(context.Background(), settings.Configure{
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
				})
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
				_, err := f.e.configureLaunchOp(context.Background(), settings.Configure{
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
				})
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
				oldPort := f.ports["ollama"]
				newPort := fixturePort(t)
				f.mustStartOllama()
				t.Cleanup(func() { f.stopEnginesOnPorts("ollama", oldPort, newPort) })
				beforeSeen := f.seen()
				st := f.state("ollama")
				var flipped atomic.Bool
				origEmit := f.e.emit
				f.e.emit = func(method string, params any) {
					if origEmit != nil {
						origEmit(method, params)
					}
					if method == "engine:state-changed" && flipped.CompareAndSwap(false, true) {
						if flip == "off" {
							f.want("ollama", "off")
						} else {
							writeFileChecked(t, f.base+"/engine-state.json", []byte("damaged"), 0o600)
						}
					}
				}
				_, err := f.e.setPortOp(context.Background(), "ollama", newPort)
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
				oldPort := f.ports["ollama"]
				newPort := fixturePort(t)
				f.mustStartOllama()
				t.Cleanup(func() { f.stopEnginesOnPorts("ollama", oldPort, newPort) })
				writeFileChecked(t, f.overridePath("ollama"), []byte(`{"engine":"wrong"}`), 0o600)
				beforeSeen := f.seen()
				var flipped atomic.Bool
				origEmit := f.e.emit
				f.e.emit = func(method string, params any) {
					if origEmit != nil {
						origEmit(method, params)
					}
					if method == "engine:state-changed" && flipped.CompareAndSwap(false, true) {
						if flip == "off" {
							f.want("ollama", "off")
						} else {
							writeFileChecked(t, f.base+"/engine-state.json", []byte("damaged"), 0o600)
						}
					}
				}
				_, err := f.e.setPortOp(context.Background(), "ollama", newPort)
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
			_, err := f.e.lmsModelActionOp(context.Background(), f.state("lmstudio"), tc.action, f.state("lmstudio").manifest.Actions[tc.action], json.RawMessage(`{"model":"demo/m"}`))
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
			_, err := f.e.lmsModelActionOp(context.Background(), f.state("lmstudio"), "delete_model", f.state("lmstudio").manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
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
			_, err := f.e.lmsModelActionOp(context.Background(), f.state("lmstudio"), "delete_model", f.state("lmstudio").manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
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
			_, err := f.e.lmsModelActionOp(context.Background(), st, "delete_model", st.manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
			if err == nil || f.serving("lmstudio") {
				t.Fatalf("newer-off delete: want refused restart and stopped engine, got err=%s serving=%t", plain(err), f.serving("lmstudio"))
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
			if err := f.e.restartAfterActionOp(context.Background(), f.state("ollama"), "ollama", "custom_restart"); err != nil {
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
			err := f.e.restartAfterActionOp(context.Background(), f.state("ollama"), "ollama", "custom_restart")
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
			err := f.e.restartAfterActionOp(context.Background(), f.state("ollama"), "ollama", "custom_restart")
			newSeen := strings.TrimPrefix(f.seen(), beforeSeen)
			if err == nil || strings.Contains(newSeen, "signal-ollama") || !f.serving("ollama") {
				t.Fatalf("damaged restartAfterActionOp: want error before stop, got err=%s serving=%t seen=%s", plain(err), f.serving("ollama"), newSeen)
			}
			f.assertLocksFree("ollama")
		})
		t.Run("newer-off-before-launch", func(t *testing.T) {
			f := newSettingsFix(t)
			f.installOllamaWrapper()
			f.mustStartOllama()
			t.Cleanup(func() { f.stopEnginesOnPorts("ollama", f.ports["ollama"]) })
			beforeSeen := f.seen()
			var flipped atomic.Bool
			origEmit := f.e.emit
			f.e.emit = func(method string, params any) {
				if origEmit != nil {
					origEmit(method, params)
				}
				if method == "engine:state-changed" && flipped.CompareAndSwap(false, true) {
					f.want("ollama", "off")
				}
			}
			err := f.e.restartAfterActionOp(context.Background(), f.state("ollama"), "ollama", "custom_restart")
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
		entered := make(chan struct{})
		f.hook = func(method, engine string) {
			if method == "prepare-start" && engine == "lmstudio" {
				close(entered)
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := f.e.lmsModelActionOp(ctx, st, "delete_model", st.manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			st.unlockOperation()
			t.Fatal("lmsModelActionOp did not reach prepare-start")
		}
		cancel()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("expected cancel error")
			}
		case <-time.After(5 * time.Second):
			st.unlockOperation()
			t.Fatal("lmsModelActionOp did not cancel while waiting for opMu")
		}
		st.unlockOperation()
		f.assertLocksFree("lmstudio")
	})

	t.Run("wait-for-op-lock-withEngine-no-effects", func(t *testing.T) {
		f := newSettingsFix(t)
		f.installOllamaWrapper()
		f.mustStartOllama()
		t.Cleanup(func() { f.stopEnginesOnPorts("ollama", f.ports["ollama"]) })
		st := f.state("ollama")
		for _, tc := range []struct {
			name string
			run  func(context.Context) error
		}{
			{"setPortOp", func(ctx context.Context) error {
				_, err := f.e.setPortOp(ctx, "ollama", fixturePort(t))
				return err
			}},
			{"configureLaunchOp", func(ctx context.Context) error {
				_, err := f.e.configureLaunchOp(ctx, settings.Configure{
					Engine:      "ollama",
					OperationID: "op-cancel",
					Settings:    settings.Config{ServerPort: fixturePort(t), ProxyPort: fixturePort(t), LaunchText: "--c"},
				}, func(context.Context, bool) error { return errors.New("rebind should not run") })
				return err
			}},
			{"restartAfterActionOp", func(ctx context.Context) error {
				return f.e.restartAfterActionOp(ctx, st, "ollama", "custom_restart")
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				beforeSeen := f.seen()
				st.lockOperation()
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				go func() { done <- tc.run(ctx) }()
				cancel()
				st.unlockOperation()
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
			_, err := f.e.setPortOp(context.Background(), "ollama", fixturePort(t))
			return err
		})
	})
	t.Run("restartAfterActionOp", func(t *testing.T) {
		checkBeforeLocks(t, "ollama", func(f *opFix) error {
			return f.e.restartAfterActionOp(context.Background(), f.state("ollama"), "ollama", "custom_restart")
		})
	})
	t.Run("lmsModelActionOp-with-restart", func(t *testing.T) {
		checkBeforeLocks(t, "lmstudio", func(f *opFix) error {
			st := f.state("lmstudio")
			_, err := f.e.lmsModelActionOp(context.Background(), st, "delete_model", st.manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
			return err
		})
	})
	t.Run("configureLaunchOp-no-prepareStart", func(t *testing.T) {
		f := newSettingsFix(t)
		f.installOllamaWrapper()
		called := false
		f.hook = func(method, _ string) {
			if method == "prepare-start" {
				called = true
			}
		}
		if _, err := f.e.configureLaunchOp(context.Background(), settings.Configure{
			Engine:      "ollama",
			OperationID: "op-no-prep",
			Settings:    settings.Config{ServerPort: fixturePort(t), ProxyPort: fixturePort(t), LaunchText: "--np"},
		}, func(context.Context, bool) error { return nil }); err != nil {
			t.Fatalf("configureLaunchOp: %s", plain(err))
		}
		if called {
			t.Fatal("configureLaunchOp must not call prepare-start")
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
