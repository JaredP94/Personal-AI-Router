// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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

// runPeerOp runs TestInstallOpPeer for hold/stop/start-stop.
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

func (f *opFix) portOpen(port int) bool {
	orig := f.ports["ollama"]
	f.ports["ollama"] = port
	ok := f.serving("ollama")
	f.ports["ollama"] = orig
	return ok
}

func TestSettingsOpSharedBodies(t *testing.T) {
	type outcome struct {
		errText  string
		override string
		snap     string
		rebinds  int
	}
	runSetPort := func(t *testing.T, useNew, running, failWrite bool) outcome {
		f := newSettingsFix(t)
		f.installOllamaWrapper()
		if running {
			f.mustStartOllama()
		}
		if failWrite {
			if err := os.RemoveAll(f.e.overrideDir); err != nil {
				t.Fatal("remove overrideDir")
			}
			if err := os.WriteFile(f.e.overrideDir, []byte("file-not-dir"), 0o600); err != nil {
				t.Fatal("block overrideDir")
			}
		}
		newPort := fixturePort(t)
		beforeIntent := f.saved()
		var err error
		if useNew {
			_, err = f.e.setPortOp(context.Background(), "ollama", newPort)
		} else {
			_, err = f.e.SetPort(context.Background(), "ollama", newPort)
		}
		if f.saved() != beforeIntent {
			t.Fatalf("intent changed: got %q want %q", f.saved(), beforeIntent)
		}
		f.free("ollama")
		// Stop the engine on the new port if it moved there.
		f.set("quit")
		waitFor(t, "old port down", func() bool { return !f.portOpen(f.ports["ollama"]) })
		waitFor(t, "new port down", func() bool { return !f.portOpen(newPort) })
		errText := "nil"
		if err != nil {
			errText = plain(errors.New(strings.ReplaceAll(err.Error(), f.root, "<ROOT>")))
		}
		return outcome{
			errText:  errText,
			override: strings.ReplaceAll(f.overrideContent("ollama"), strconv.Itoa(newPort), "<NEW>"),
			snap:     strings.ReplaceAll(strings.ReplaceAll(f.settingsSnapshot("ollama"), strconv.Itoa(newPort), "<NEW>"), strconv.Itoa(f.ports["ollama"]), "<OLD>"),
		}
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
		})
	}

	runConfigure := func(t *testing.T, useNew bool, mode string) outcome {
		f := newSettingsFix(t)
		f.installOllamaWrapper()
		if mode != "stopped" && mode != "unchanged" {
			f.mustStartOllama()
		}
		newPort := f.ports["ollama"]
		launchText := ""
		if mode != "unchanged" {
			newPort = fixturePort(t)
			launchText = "--ctx-size 4096"
		}
		if mode == "write-fail" {
			_ = os.RemoveAll(f.e.overrideDir)
			if err := os.WriteFile(f.e.overrideDir, []byte("file-not-dir"), 0o600); err != nil {
				t.Fatal("block overrideDir")
			}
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
		var err error
		if useNew {
			_, err = f.e.configureLaunchOp(context.Background(), cfg, rebind)
		} else {
			_, err = f.e.ConfigureLaunch(context.Background(), cfg, rebind)
		}
		if f.saved() != beforeIntent {
			t.Fatalf("intent changed: got %q want %q", f.saved(), beforeIntent)
		}
		f.free("ollama")
		f.set("quit")
		waitFor(t, "old port down", func() bool { return !f.portOpen(f.ports["ollama"]) })
		waitFor(t, "new port down", func() bool { return !f.portOpen(newPort) })
		return outcome{
			errText:  plain(err),
			override: strings.ReplaceAll(f.overrideContent("ollama"), strconv.Itoa(newPort), "<NEW>"),
			snap:     strings.ReplaceAll(strings.ReplaceAll(f.settingsSnapshot("ollama"), strconv.Itoa(newPort), "<NEW>"), strconv.Itoa(f.ports["ollama"]), "<OLD>"),
			rebinds:  rebinds,
		}
	}

	for _, mode := range []string{"stopped", "running", "unchanged", "write-fail", "rebind-fail", "start-fail", "comp-fail"} {
		t.Run("launch-"+mode, func(t *testing.T) {
			oldOut := runConfigure(t, false, mode)
			newOut := runConfigure(t, true, mode)
			if oldOut != newOut {
				t.Fatalf("mismatch:\nold=%+v\nnew=%+v", oldOut, newOut)
			}
		})
	}
}

func TestSettingsOpBusyFromPeer(t *testing.T) {
	f := newSettingsFix(t)
	f.installOllamaWrapper()
	f.installLMSActions(true)
	f.addGenericRestartAction("ollama")

	beforeIntent := f.saved()
	beforeOverride := f.overrideContent("ollama")
	beforeSnap := f.settingsSnapshot("ollama")
	rebindCalled := false

	holder := f.peer("hold", "ollama")
	waitFor(t, "peer holds ollama lock", func() bool { return f.flag("held") })
	defer func() {
		f.set("release")
		_ = holder.Wait()
		f.free("ollama")
	}()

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
	if f.saved() != beforeIntent || f.overrideContent("ollama") != beforeOverride || f.settingsSnapshot("ollama") != beforeSnap || f.ran() {
		t.Fatalf("busy op mutated state: intent=%q override=%q snap=%q seen=%s", f.saved(), f.overrideContent("ollama"), f.settingsSnapshot("ollama"), f.seen())
	}

	// Independent engine can still change while ollama is locked.
	newLMSPort := fixturePort(t)
	if _, err := f.e.setPortOp(context.Background(), "lmstudio", newLMSPort); err != nil {
		t.Fatalf("lmstudio setPortOp blocked by ollama peer: %s", plain(err))
	}
	f.free("lmstudio")

	// Peer holding lmstudio lock blocks lmsModelActionOp.
	_ = os.Remove(f.ctl + "/held")
	_ = os.Remove(f.ctl + "/release")
	lmsHolder := f.peer("hold", "lmstudio")
	waitFor(t, "peer holds lmstudio lock", func() bool { return f.flag("held") })
	_, err = f.e.lmsModelActionOp(context.Background(), f.state("lmstudio"), "delete_model", f.state("lmstudio").manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
	f.set("release")
	_ = lmsHolder.Wait()
	if !errors.Is(err, enginecoord.ErrBusy) {
		t.Fatalf("lmsModelActionOp: want ErrBusy, got %s", plain(err))
	}
	f.free("lmstudio")
}

func TestSettingsOpHoldsLockAcrossRebindAndCompensation(t *testing.T) {
	f := newSettingsFix(t)
	f.installOllamaWrapper()
	f.mustStartOllama()

	inRebind := make(chan struct{})
	releaseRebind := make(chan struct{})
	inRollback := make(chan struct{})
	releaseRollback := make(chan struct{})

	done := make(chan error, 1)
	go func() {
		_, err := f.e.configureLaunchOp(context.Background(), settings.Configure{
			Engine:      "ollama",
			OperationID: "op-hold",
			Settings:    settings.Config{ServerPort: fixturePort(t), ProxyPort: fixturePort(t), LaunchText: "--hold"},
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

	select {
	case <-inRebind:
	case err := <-done:
		t.Fatalf("configureLaunchOp returned before rebind: %s", plain(err))
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for rebind")
	}
	if _, err := enginecoord.TryLock(f.base, mustResource("ollama")); !errors.Is(err, enginecoord.ErrBusy) {
		t.Fatalf("lock free during rebind: %s", plain(err))
	}
	// Peer stop must fail with busy (exit 5 in TestInstallOpPeer).
	stopPeer := f.peer("stop", "ollama")
	if code := f.waitPeerExit(stopPeer); code != 5 {
		t.Fatalf("peer stop during rebind exited %d, want 5", code)
	}
	close(releaseRebind)

	select {
	case <-inRollback:
	case err := <-done:
		t.Fatalf("configureLaunchOp returned before rollback: %s", plain(err))
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for rollback")
	}
	if _, err := enginecoord.TryLock(f.base, mustResource("ollama")); !errors.Is(err, enginecoord.ErrBusy) {
		t.Fatalf("lock free during rollback: %s", plain(err))
	}
	close(releaseRollback)

	if err := <-done; err == nil {
		t.Fatal("expected rollback error")
	}
	f.free("ollama")
	f.set("quit")
	waitFor(t, "ollama down", func() bool { return !f.serving("ollama") })
}

func TestSettingsOpBlockedRecords(t *testing.T) {
	shared := newSettingsFix(t)
	shared.installOllamaWrapper()
	shared.installLMSActions(true)
	shared.addGenericRestartAction("ollama")
	ollamaRecPath := shared.base + "/engine-operation-ollama.json"
	lmsRecPath := shared.base + "/engine-operation-lmstudio.json"
	ollamaRec := content(ollamaRecPath)
	lmsRec := content(lmsRecPath)

	for _, how := range []string{"this-boot", "earlier-boot", "unreadable"} {
		t.Run(how, func(t *testing.T) {
			sub := *shared
			f := &sub
			f.t = t
			if err := os.WriteFile(ollamaRecPath, []byte(ollamaRec), 0o600); err != nil {
				t.Fatal("restore ollama record")
			}
			if err := os.WriteFile(lmsRecPath, []byte(lmsRec), 0o600); err != nil {
				t.Fatal("restore lmstudio record")
			}
			f.load()
			f.enableEditableOllama()
			f.e.overrideDir = shared.e.overrideDir
			f.state("lmstudio").manifest.Actions = shared.state("lmstudio").manifest.Actions
			f.state("ollama").manifest.Actions = shared.state("ollama").manifest.Actions
			f.forget()
			f.want("ollama", "on")
			f.want("lmstudio", "on")
			f.block("ollama", how)
			f.block("lmstudio", how)
			wantErr := enginecoord.ErrUnfinished
			if how == "unreadable" {
				wantErr = enginecoord.ErrUncertain
			}
			beforeIntent := f.saved()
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
			if _, err := f.e.lmsModelActionOp(context.Background(), f.state("lmstudio"), "delete_model", f.state("lmstudio").manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`)); !errors.Is(err, wantErr) {
				t.Fatalf("lmsModelActionOp %s: %s", how, plain(err))
			}
			if f.saved() != beforeIntent || f.ran() || strings.Contains(f.seen(), "lms-delete:") || strings.Contains(f.seen(), "action-") || f.overrideContent("ollama") != "" {
				t.Fatalf("blocked op had effects: intent=%q seen=%s override=%q", f.saved(), f.seen(), f.overrideContent("ollama"))
			}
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
					if err := os.WriteFile(f.base+"/engine-state.json", []byte(`{"engines":{}}`), 0o600); err != nil {
						t.Fatal("write empty intent")
					}
				case "damaged":
					if err := os.WriteFile(f.base+"/engine-state.json", []byte("damaged"), 0o600); err != nil {
						t.Fatal("damage intent")
					}
				}
				before := f.saved()
				newPort := fixturePort(t)
				rebindCalled := false
				_, err := f.e.configureLaunchOp(context.Background(), settings.Configure{
					Engine:      "ollama",
					OperationID: "op-resume",
					Resume:      true,
					Settings:    settings.Config{ServerPort: newPort, ProxyPort: fixturePort(t), LaunchText: "--resume"},
				}, func(context.Context, bool) error { rebindCalled = true; return nil })
				if state == "damaged" {
					if err == nil || rebindCalled || f.overrideContent("ollama") != "" || f.portOpen(newPort) {
						t.Fatalf("damaged should fail without effects: err=%s rebind=%t override=%q", plain(err), rebindCalled, f.overrideContent("ollama"))
					}
				} else {
					if err != nil {
						t.Fatalf("state=%s err=%s", state, plain(err))
					}
					wantServing := state == "on"
					if f.portOpen(newPort) != wantServing {
						t.Fatalf("state=%s serving=%t want=%t", state, f.portOpen(newPort), wantServing)
					}
					if f.overrideContent("ollama") == "" {
						t.Fatalf("state=%s override not saved", state)
					}
				}
				if f.saved() != before {
					t.Fatalf("state=%s intent changed", state)
				}
				f.free("ollama")
				f.set("quit")
				waitFor(t, "ollama down", func() bool { return !f.portOpen(newPort) })
			})
		}
	})

	t.Run("newer-off-or-damaged-before-candidate-launch", func(t *testing.T) {
		for _, flip := range []string{"off", "damaged"} {
			t.Run(flip, func(t *testing.T) {
				f := newSettingsFix(t)
				f.installOllamaWrapper()
				f.mustStartOllama()
				newPort := fixturePort(t)
				var flipped atomic.Bool
				_, err := f.e.configureLaunchOp(context.Background(), settings.Configure{
					Engine:      "ollama",
					OperationID: "op-flip",
					Settings:    settings.Config{ServerPort: newPort, ProxyPort: fixturePort(t), LaunchText: "--flip"},
				}, func(_ context.Context, rollback bool) error {
					if !rollback && flipped.CompareAndSwap(false, true) {
						if flip == "off" {
							f.want("ollama", "off")
						} else {
							_ = os.WriteFile(f.base+"/engine-state.json", []byte("damaged"), 0o600)
						}
					}
					return nil
				})
				if err == nil || !strings.Contains(err.Error(), "left stopped") {
					t.Fatalf("flip=%s want left stopped error, got %s", flip, plain(err))
				}
				if f.portOpen(newPort) || f.portOpen(f.ports["ollama"]) {
					t.Fatalf("flip=%s engine should remain stopped", flip)
				}
				f.free("ollama")
			})
		}
	})

	t.Run("newer-off-or-damaged-before-compensation-launch", func(t *testing.T) {
		for _, flip := range []string{"off", "damaged"} {
			t.Run(flip, func(t *testing.T) {
				f := newSettingsFix(t)
				f.installOllamaWrapper()
				f.mustStartOllama()
				newPort := fixturePort(t)
				f.set("crash-ollama")
				_, err := f.e.configureLaunchOp(context.Background(), settings.Configure{
					Engine:      "ollama",
					OperationID: "op-comp-flip",
					Settings:    settings.Config{ServerPort: newPort, ProxyPort: fixturePort(t), LaunchText: "--comp"},
				}, func(_ context.Context, rollback bool) error {
					if rollback {
						_ = os.Remove(f.ctl + "/crash-ollama")
						if flip == "off" {
							f.want("ollama", "off")
						} else {
							_ = os.WriteFile(f.base+"/engine-state.json", []byte("damaged"), 0o600)
						}
					}
					return nil
				})
				if err == nil || !strings.Contains(err.Error(), "left stopped") {
					t.Fatalf("comp flip=%s want left stopped error, got %s", flip, plain(err))
				}
				if f.portOpen(newPort) || f.portOpen(f.ports["ollama"]) {
					t.Fatalf("comp flip=%s engine should remain stopped", flip)
				}
				f.free("ollama")
			})
		}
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
			f.free("lmstudio")
		})
		t.Run("running", func(t *testing.T) {
			f := newSettingsFix(t)
			f.installLMSActions(true)
			f.mustStartLMS()
			before := f.saved()
			_, err := f.e.lmsModelActionOp(context.Background(), f.state("lmstudio"), "delete_model", f.state("lmstudio").manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
			if err != nil || !f.serving("lmstudio") || !strings.Contains(f.seen(), "lms-delete:demo/m") || f.saved() != before {
				t.Fatalf("running delete: err=%s serving=%t seen=%s", plain(err), f.serving("lmstudio"), f.seen())
			}
			f.free("lmstudio")
			f.set("quit")
			waitFor(t, "lms down", func() bool { return !f.serving("lmstudio") })
		})
		t.Run("newer-off", func(t *testing.T) {
			f := newSettingsFix(t)
			f.installLMSActions(true)
			f.mustStartLMS()
			st := f.state("lmstudio")
			lms := f.home + "/.lmstudio/bin/lms"
			// Action writes OFF directly to the store before the restart launches.
			st.manifest.Actions["delete_model"] = Action{
				Cmd:          []string{"/bin/sh", "-c", "printf '{\"engines\":{\"lmstudio\":false}}' > '" + f.base + "/engine-state.json' && printf 'lms-delete:%s\\n' \"$1\" >> '" + f.ctl + "/seen'", "sh", "{model}"},
				RestartAfter: true,
			}
			_ = lms
			_, err := f.e.lmsModelActionOp(context.Background(), st, "delete_model", st.manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
			if err == nil || f.serving("lmstudio") {
				t.Fatalf("newer-off delete: want refused restart and stopped engine, got err=%s serving=%t", plain(err), f.serving("lmstudio"))
			}
			f.free("lmstudio")
		})
	})

	t.Run("restart-after-action-does-not-write-on", func(t *testing.T) {
		f := newSettingsFix(t)
		f.installOllamaWrapper()
		f.mustStartOllama()
		f.want("ollama", "off")
		before := f.saved()
		act := f.addGenericRestartAction("ollama")
		_ = act
		err := f.e.restartAfterActionOp(context.Background(), f.state("ollama"), "ollama", "custom_restart")
		if err != nil || !f.serving("ollama") || f.saved() != before {
			t.Fatalf("restartAfterActionOp with saved OFF: err=%s serving=%t intent=%q", plain(err), f.serving("ollama"), f.saved())
		}
		f.free("ollama")
		f.set("quit")
		waitFor(t, "ollama down", func() bool { return !f.serving("ollama") })
	})
}

func TestSettingsOpCancelWhileWaitingForOpLock(t *testing.T) {
	f := newSettingsFix(t)
	f.installLMSActions(true)
	st := f.state("lmstudio")
	st.lockOperation()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := f.e.lmsModelActionOp(ctx, st, "delete_model", st.manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected cancel error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("lmsModelActionOp did not cancel while waiting for opMu")
	}
	st.unlockOperation()
	f.free("lmstudio")
	_ = slices.Contains(allEngines, "lmstudio")
}

func TestSettingsOpPrepareStartBeforeLocks(t *testing.T) {
	f := newSettingsFix(t)
	f.installOllamaWrapper()
	st := f.state("ollama")
	checked := false
	f.hook = func(method, engine string) {
		if method != "prepare-start" || engine != "ollama" {
			return
		}
		checked = true
		if !st.opMu.TryLock() {
			t.Error("opMu already held during prepare-start")
		} else {
			st.opMu.Unlock()
		}
		held, err := enginecoord.TryLock(f.base, mustResource("ollama"))
		if err != nil {
			t.Errorf("engine lock already held during prepare-start: %s", plain(err))
		} else {
			_ = held.Close()
		}
	}
	if _, err := f.e.setPortOp(context.Background(), "ollama", fixturePort(t)); err != nil {
		t.Fatalf("setPortOp: %s", plain(err))
	}
	if !checked {
		t.Fatal("prepare-start was not called")
	}
	f.free("ollama")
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
