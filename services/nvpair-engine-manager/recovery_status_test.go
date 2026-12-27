// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

func TestRepairWaitingLeavesNoControlDirectory(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil || os.Chmod(parent, 0o700) != nil {
		t.Fatal("private fixture unavailable")
	}
	waiting, err := enginecoord.RepairWaiting(parent, enginecoord.Ollama)
	if err != nil || waiting {
		t.Fatal("empty parent should have no waiting repair")
	}
	if _, err := os.Lstat(filepath.Join(parent, ".pair-control")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("read-only repair check created the control directory")
	}
}

func TestRecoveryStatusDoesNotAdoptUnfinishedEngine(t *testing.T) {
	f := newSwitchFix(t)
	owner := f.manager()
	defer owner.shutdown()
	if status, message := owner.call("engine:start", "ollama"); message != "" || !status.Running {
		t.Fatal("test engine did not start")
	}
	markUnfinished(t, f.base, enginecoord.Ollama)
	other := f.manager()
	defer other.shutdown()
	if status, message := other.call("engine:status", "ollama"); message != "" || status.Running || status.Installed {
		t.Error("passive status promoted an unfinished installation")
	}
	fr := other.reply(other.post("engine:status", map[string]string{"engine": "ollama"}))
	var wire struct {
		Blocked bool   `json:"blocked"`
		Reason  string `json:"block_reason"`
		Action  string `json:"recovery_action"`
	}
	if json.Unmarshal(fr.Result, &wire) != nil || !wire.Blocked || wire.Reason == "" || wire.Action != "restart_computer" {
		t.Error("unfinished status omitted restart guidance")
	}
	if status, message := owner.call("engine:status", "ollama"); message != "" || !status.Running {
		t.Error("blocked status hid the running engine")
	}
}

func markUnfinished(t *testing.T, parent string, engine enginecoord.Resource) {
	t.Helper()
	lock, err := enginecoord.OpenEngine(parent, engine)
	if err != nil {
		t.Fatal("open engine record fixture")
	}
	defer lock.Close()
	op, err := lock.Begin(enginecoord.Install)
	if err != nil || op.Effects() != nil {
		t.Fatal("mark engine record fixture")
	}
}

func TestRecoverySuppressesProfileListing(t *testing.T) {
	e, capture, _ := profileActionExecutor(t)
	var initial settings.LoadProfileSnapshot
	e.observeLoadProfile(context.Background(), &initial)
	if _, err := os.Stat(capture); err != nil || os.Remove(capture) != nil {
		t.Fatal("unblocked engine did not run the listing fixture")
	}
	markUnfinished(t, e.baseDir, enginecoord.LMStudio)
	var blocked settings.LoadProfileSnapshot
	e.observeLoadProfile(context.Background(), &blocked)
	if _, err := os.Stat(capture); !errors.Is(err, os.ErrNotExist) {
		t.Error("residency listing ran with an unfinished record")
	}
	if blocked.LoadState != "unknown" || !strings.Contains(blocked.Reason, "Repair") {
		t.Error("residency snapshot omitted repair guidance")
	}
}

func TestRecoveryDoesNotResolvePartialInstall(t *testing.T) {
	base := resolutionRoot(t)
	reg := resolutionRegistry(t, resolutionManifest)
	resolutionFile(t, filepath.Join(base, "ollama", "first"))
	markUnfinished(t, base, enginecoord.Ollama)
	if _, err := resolveEngine(reg, "ollama", "linux", "amd64"); err == nil || !strings.Contains(err.Error(), "restart the computer") {
		t.Error("resolution did not refuse the partial installation")
	}
	if got := listEngines(reg, "linux", "amd64"); len(got) != 1 || got[0].Installed || !got[0].Supported {
		t.Error("engine listing promoted a partial installation")
	}
	e := NewExecutor(buildRegistry(""), NewReporter(nil), nil, base)
	row := e.inspectEngine(context.Background(), "ollama", false)
	if row.State != "blocked" || row.Reason != "recovery-pending" {
		t.Error("inspection did not report pending recovery")
	}
}

func TestRecoveryResetOnlyDamagedIntent(t *testing.T) {
	f := newSwitchFix(t)
	m := f.manager()
	defer m.shutdown()
	store := filepath.Join(f.base, "engine-state.json")
	callReset := func() (bool, bool) {
		fr := m.reply(m.post("engine:reset-intent", map[string]string{}))
		var answer struct {
			Reset bool `json:"reset"`
		}
		if len(fr.Error) != 0 {
			return false, true
		}
		if json.Unmarshal(fr.Result, &answer) != nil {
			t.Fatal("invalid reset response")
		}
		return answer.Reset, false
	}
	if err := writeDesiredIntent(f.base, "ollama", true); err != nil {
		t.Fatal("write healthy intent fixture")
	}
	if reset, failed := callReset(); reset || failed {
		t.Error("reset did not leave healthy intent alone")
	}
	if enabled, known := f.intent("ollama"); !enabled || !known {
		t.Error("reset forgot a healthy ON choice")
	}
	if err := os.WriteFile(store, []byte("bad"), 0o600); err != nil {
		t.Fatal("write damaged intent fixture")
	}
	if reset, failed := callReset(); !reset || failed {
		t.Error("damaged intent was not reset")
	}
	if os.Remove(store) != nil || os.Symlink("missing", store) != nil {
		t.Fatal("write unsafe intent fixture")
	}
	if reset, failed := callReset(); reset || !failed {
		t.Error("unsafe intent reset was not refused")
	}
	if info, err := os.Lstat(store); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Error("unsafe intent was replaced")
	}
}
