// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"nvpair-shared/enginecoord"
)

func TestActionableLifecycleMessages(t *testing.T) {
	const hidden = "/private-test-detail"
	privateErr := &os.PathError{Op: "open", Path: hidden, Err: os.ErrPermission}
	ctx := context.Background()
	for _, tc := range []struct {
		name, want string
		operation  func(*testing.T) (*Executor, error)
	}{
		{"port-in-use", "port is occupied", func(t *testing.T) (*Executor, error) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable) // never identifies as the engine
			}))
			t.Cleanup(s.Close)
			u, _ := url.Parse(s.URL)
			port, _ := strconv.Atoi(u.Port())
			m := testEngineManifest(filepath.Join(t.TempDir(), "missing"))
			key := runtime.GOOS + "/" + runtime.GOARCH
			p := m.Platforms[key]
			p.Runtime.Port = port
			p.Install = &Install{}
			m.Platforms[key] = p
			e := newTestExecutor(t, m)
			return e, e.Install(ctx, "ollama", false, startOpts{})
		}},
		{"checksum", "checksum mismatch", func(t *testing.T) (*Executor, error) {
			return lifecycleDownloadFailure(t, hidden, http.StatusOK, strings.Repeat("0", 64))
		}},
		{"http-status", "HTTP 503", func(t *testing.T) (*Executor, error) {
			return lifecycleDownloadFailure(t, hidden, http.StatusServiceUnavailable, "")
		}},
		{"external-management", "running under external management", func(t *testing.T) (*Executor, error) {
			e := newTestExecutor(t, testEngineManifest(""))
			st, _ := e.state("ollama")
			st.running, st.adopted = true, true
			_, err := e.SetPort(ctx, "ollama", 12345)
			return e, err
		}},
		{"saved-port", "port 12345 was saved, but the engine was left stopped", func(t *testing.T) (*Executor, error) {
			f := newLifeFix(t)
			f.e.overrideDir = privateDir(t)
			f.ready("ollama")
			if err := f.e.Start(ctx, "ollama"); err != nil {
				t.Fatal("start fixture failed")
			}
			st := f.state("ollama")
			startCtx, err := f.e.prepareStart(ctx, "ollama")
			if err != nil {
				t.Fatal("prepare fixture failed")
			}
			st.lockOperation()
			defer st.unlockOperation()
			_, err = f.e.setPortLocked(startCtx, st, "ollama", 12345, func() error { return privateErr }, func() {})
			if !errors.Is(err, privateErr) {
				t.Error("saved-port failure lost its underlying cause")
			}
			return f.e, err
		}},
		{"saved-port-turned-off", "port 12345 was saved, but the engine was left stopped. ollama was turned off", func(t *testing.T) (*Executor, error) {
			f := newLifeFix(t)
			f.e.overrideDir = privateDir(t)
			f.ready("ollama")
			if err := f.e.Start(ctx, "ollama"); err != nil {
				t.Fatal("start fixture failed")
			}
			st := f.state("ollama")
			startCtx, err := f.e.prepareStart(ctx, "ollama")
			if err != nil {
				t.Fatal("prepare fixture failed")
			}
			st.lockOperation()
			defer st.unlockOperation()
			_, allow, err := f.e.readIntentGate("ollama")
			if err != nil {
				t.Fatal("read intent")
			}
			f.want("ollama", "off")
			_, err = f.e.setPortLocked(startCtx, st, "ollama", 12345, allow, func() {})
			return f.e, err
		}},
		{"installed-but-not-started", "was installed, but its start did not complete", func(t *testing.T) (*Executor, error) {
			f := newLifeFix(t)
			f.set("crash-ollama")
			return f.e, f.e.Install(ctx, "ollama", true, startOpts{})
		}},
		{"omlx-set-port", "only the PAIR proxy port can be changed", func(t *testing.T) (*Executor, error) {
			e := &Executor{}
			_, err := e.SetPort(ctx, "omlx", 12345)
			return e, err
		}},
		{"unmarked-install-folder", "no record of installing", func(t *testing.T) (*Executor, error) {
			f := newLifeFix(t)
			dir := f.state("llamacpp").installDir
			if os.MkdirAll(dir, 0o700) != nil || os.WriteFile(filepath.Join(dir, "other"), nil, 0o600) != nil {
				t.Fatal("prepare unmarked folder")
			}
			err := f.e.Install(ctx, "llamacpp", false, startOpts{})
			if err != nil && strings.Contains(f.e.lifecycleMessage("llamacpp", err), dir) {
				t.Error("lifecycle message exposed the install folder")
			}
			return f.e, err
		}},
		{"corrupt-archive", "verify or unpack", func(t *testing.T) (*Executor, error) {
			f := newLifeFix(t)
			f.archive = []byte("not an archive")
			f.writeManifests()
			f.load()
			return f.e, f.e.Install(ctx, "llamacpp", false, startOpts{})
		}},
		{"generic", "PAIR could not complete the engine operation", func(t *testing.T) (*Executor, error) {
			return &Executor{}, privateErr
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, err := tc.operation(t)
			if err == nil {
				t.Fatal("operation did not fail")
			}
			got := e.lifecycleMessage("ollama", err)
			if !strings.Contains(got, tc.want) {
				t.Error("lifecycle message omitted its actionable detail")
			}
			if strings.Contains(got, hidden) || strings.Contains(got, "http://") || strings.Contains(got, "https://") || (e.baseDir != "" && strings.Contains(got, e.baseDir)) {
				t.Error("lifecycle message exposed private diagnostic detail")
			}
		})
	}
}

func lifecycleDownloadFailure(t *testing.T, path string, status int, checksum string) (*Executor, error) {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "fixture")
	}))
	defer s.Close()
	e := NewExecutor(NewRegistry(), NewReporter(nil), nil, privateDir(t))
	e.client = s.Client()
	_, err := e.download(context.Background(), "ollama", &Fetch{URL: s.URL + path, SHA256: checksum})
	return e, err
}

func TestDeleteModelRPCPreservesCoordinationRestartFailure(t *testing.T) {
	e := newTestExecutor(t, testEngineManifest(""))
	const engine = "ollama"
	model := filepath.Join(t.TempDir(), "model")
	if err := os.WriteFile(model, nil, 0o600); err != nil {
		t.Fatal("write model fixture")
	}
	intent := filepath.Join(e.baseDir, "engine-state.json")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if os.Remove(model) != nil || os.Symlink("missing", intent) != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	st, _ := e.state(engine)
	st.port, _ = strconv.Atoi(u.Port())
	st.running = true
	st.manifest.Actions["delete_model"] = Action{HTTP: &ActionHTTP{Method: "DELETE", Path: "/model"}, RestartAfter: true}
	var response bytes.Buffer
	m := NewManager(NewCodec(&response), e, nil)
	reconciledTestExecutor(e) // NewManager installs the broker relay
	id := json.RawMessage("1")
	m.runAction(context.Background(), &Message{ID: &id, Params: json.RawMessage(`{"engine":"ollama","action":"delete_model","params":{}}`)})
	if _, err := os.Stat(model); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("delete action did not remove the model")
	}
	if text := response.String(); !strings.Contains(text, "failed to restart:") || !strings.Contains(text, "symbolic link") || strings.Contains(text, intent) {
		t.Error("completed delete RPC did not preserve the restart prefix and safe coordination cause")
	}
}

func TestBlockedRestartAfterActionNamesEngine(t *testing.T) {
	f := newLifeFix(t)
	f.ready("ollama")
	markUnfinished(t, f.base, enginecoord.Ollama)
	err := f.e.restartAfterAction(context.Background(), f.state("ollama"), "ollama", "custom_restart")
	if !errors.Is(err, enginecoord.ErrUnfinished) || !strings.Contains(err.Error(), `action "custom_restart": engine "ollama" failed to restart:`) {
		t.Error("blocked restart lost the engine-named prefix:", plain(err))
	}
}

func TestLMSDeleteRestartFailureNamesEngine(t *testing.T) {
	f := newSettingsFix(t)
	f.installLMSActions(true)
	f.mustStartLMS()
	t.Cleanup(func() { f.stopEnginesOnPorts("lmstudio", f.ports["lmstudio"]) })
	st := f.state("lmstudio")
	// The delete writes OFF, so the restart after it is refused.
	st.manifest.Actions["delete_model"] = Action{
		Cmd:          []string{"/bin/sh", "-c", "printf '{\"engines\":{\"lmstudio\":false}}' > '" + f.base + "/engine-state.json'", "sh", "{model}"},
		RestartAfter: true,
	}
	_, err := f.e.lmsModelAction(context.Background(), st, "delete_model", st.manifest.Actions["delete_model"], json.RawMessage(`{"model":"demo/m"}`))
	if err == nil || !strings.Contains(err.Error(), `action "delete_model": engine "lmstudio" failed to restart:`) {
		t.Error("refused restart lost the engine-named prefix:", plain(err))
	}
}

func TestMakeFoldersPrivateTriesEngineFolderAfterParentRefusal(t *testing.T) {
	parent := privateDir(t)
	t.Setenv("HOME", parent)
	t.Setenv("XDG_CONFIG_HOME", parent)
	child := filepath.Join(parent, "engine-bin")
	if os.Mkdir(child, 0o700) != nil || os.Chmod(child, 0o755) != nil {
		t.Fatal("prepare open engine folder")
	}
	if err := makeFoldersPrivate(child); enginecoord.ClassifyUnsafe(err) != enginecoord.UnsafeUserDir {
		t.Error("protected parent refusal was not retained")
	}
	info, err := os.Stat(child)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Error("engine folder stayed open after the parent refusal")
	}
}

func TestStatusDuringOwnOperationIsNotBlocked(t *testing.T) {
	f := newLifeFix(t)
	previous := installOpPoint
	t.Cleanup(func() { installOpPoint = previous })
	seen := false
	installOpPoint = func(p string) {
		if p != "effects" {
			return
		}
		seen = true
		if s, err := f.e.Status("ollama"); err != nil || s.Blocked {
			t.Error("status during this process's own install reported a block")
		}
	}
	if err := f.e.Install(context.Background(), "ollama", false, startOpts{}); err != nil {
		t.Fatalf("install: %s", plain(err))
	}
	if !seen {
		t.Fatal("the install never reached its effects")
	}
}

func TestUnfinishedSameBootRecordAndOwnOperation(t *testing.T) {
	ctx := context.Background()
	e := NewExecutor(buildRegistry(""), NewReporter(nil), nil, resolutionRoot(t))
	st, err := e.state("ollama")
	if err != nil {
		t.Fatal("state")
	}
	st.lockOperation()
	markUnfinished(t, e.baseDir, enginecoord.Ollama)
	if s, err := e.Status("ollama"); err != nil || s.Blocked {
		t.Error("status reported a block while this process held the operation")
	}
	if row := e.inspectEngine(ctx, "ollama", false); row.Reason != "busy" {
		t.Error("inspection did not report busy:", row.Reason)
	}
	st.unlockOperation()
	s, err := e.Status("ollama")
	if err != nil || !s.Blocked || s.RecoveryAction != "restart_computer" || !strings.Contains(s.BlockReason, "another PAIR process") {
		t.Error("an unfinished record left behind was not reported")
	}
	if row := e.inspectEngine(ctx, "ollama", false); row.State != "blocked" || row.Reason != "recovery-pending" {
		t.Error("inspection did not report pending recovery:", row.State, row.Reason)
	}
}

func TestCompletedRepairsClearTheirReports(t *testing.T) {
	ctx := context.Background()
	const done = "engine-manager:repair-completed:ollama"
	has := func(e *Executor, id string) bool {
		for _, r := range e.Errors() {
			if r.ID == id {
				return true
			}
		}
		return false
	}
	for name, operation := range map[string]func(*opFix) error{
		"start":     func(f *opFix) error { return f.e.Start(ctx, "ollama") },
		"restart":   func(f *opFix) error { return f.e.Restart(ctx, "ollama") },
		"uninstall": func(f *opFix) error { return f.e.Uninstall(ctx, "ollama") },
		"install":   func(f *opFix) error { return f.e.Install(ctx, "ollama", false, startOpts{}) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newLifeFix(t)
			if name != "install" {
				f.ready("ollama")
			}
			f.e.reporter.report(serviceError{ID: done, Severity: "warning", Action: "none"})
			if err := operation(f); err != nil {
				t.Fatalf("operation: %s", plain(err))
			}
			if has(f.e, done) {
				t.Error("the repair warning outlived a successful operation")
			}
		})
	}
	t.Run("failure report", func(t *testing.T) {
		f := newLifeFix(t)
		report := serviceError{ID: completeRepairsFailedID, Severity: "error", Action: "none"}
		f.e.reporter.report(report)
		markUnfinished(t, f.base, enginecoord.LMStudio)
		f.e.reportCompletedRepairs()
		if !has(f.e, completeRepairsFailedID) {
			t.Error("the failure report was cleared with an engine still blocked")
		}
	})
	t.Run("failure report cleared", func(t *testing.T) {
		f := newLifeFix(t)
		f.e.reporter.report(serviceError{ID: completeRepairsFailedID, Severity: "error", Action: "none"})
		f.e.reportCompletedRepairs()
		if has(f.e, completeRepairsFailedID) {
			t.Error("the failure report outlived a clean completion")
		}
	})
}

func TestUnsupportedRecordAction(t *testing.T) {
	_, action := recoveryBlock("ollama", enginecoord.RecordStatus{State: enginecoord.RecordUnsupported})
	if action != "unsupported" {
		t.Error("unsupported storage offered", action)
	}
}
