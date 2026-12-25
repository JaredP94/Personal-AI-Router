// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"nvpair-shared/appdir"
	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

func privateDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal("resolve synthetic folder")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal("make synthetic folder private")
	}
	return dir
}

// saveSettings writes the cached records as the journal, as test setup.
func saveSettings(t *testing.T, b *Broker) {
	t.Helper()
	records := make(map[string]engineSettingsRecord, len(b.engineSettings))
	for engine, record := range b.engineSettings {
		saved := *record
		saved.Snapshot.Epoch, saved.Snapshot.Sequence = "", 0
		records[engine] = saved
	}
	data, err := json.Marshal(records)
	if err == nil {
		err = enginecoord.Update(b.clusterManagerConfigDir(), enginecoord.SettingsJournal, func([]byte) ([]byte, error) { return data, nil })
	}
	if err != nil {
		t.Fatalf("save synthetic journal: %v", err)
	}
}

func cutoverJournal(t *testing.T, h *settingsHarness) string {
	t.Helper()
	return filepath.Join(h.b.clusterManagerConfigDir(), journalFileName)
}

func cutoverGet(t *testing.T, h *settingsHarness) settings.Snapshot {
	t.Helper()
	s, err := h.b.getEngineSettings(context.Background(), settings.Request{Engine: "ollama"}, "")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	return s
}

func cutoverRecord(t *testing.T, h *settingsHarness) *engineSettingsRecord {
	t.Helper()
	view, err := readSettingsJournal(h.b.clusterManagerConfigDir())
	if err != nil || view["ollama"] == nil {
		t.Fatalf("journal record: %v", err)
	}
	return view["ollama"]
}

// releasedJournal is the journal file of the released PAIR: no attempt ids.
func releasedJournal(t *testing.T, h *settingsHarness, path string) []byte {
	t.Helper()
	config := settings.Config{ServerPort: h.launch.ServerPort, ProxyPort: configuredProxyPort("ollama"), LaunchText: "--kept-choice"}
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"ollama":{"snapshot":{"nodeId":"target","engine":"ollama","revision":7,"appliedRevision":7,"phase":"idle","settings":` +
		string(encoded) + `},"previous":` + string(encoded) + `,"resume":false,"explicit":true,"receipts":{}}}`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return data
}

func folderMode(t *testing.T, dir string) os.FileMode {
	t.Helper()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func TestCutoverBrokerPreviewWritesNothing(t *testing.T) {
	h := newSettingsHarness(t)
	p := settings.Request{Engine: "ollama", ExpectedRevision: 1, Settings: settings.Config{ServerPort: h.launch.ServerPort, ProxyPort: configuredProxyPort("ollama"), LaunchText: h.launch.LaunchText}}
	result, err := h.b.dispatchEngineSettings(context.Background(), "preview", p, "")
	if preview, ok := result.(settings.Preview); err != nil || !ok || preview.Revision != 1 {
		t.Fatalf("preview: %+v %v", result, err)
	}
	if _, err := os.Lstat(cutoverJournal(t, h)); !os.IsNotExist(err) {
		t.Fatal("preview wrote the journal")
	}
}

func TestCutoverBrokerObservationsAreNotSaved(t *testing.T) {
	h := newSettingsHarness(t)
	saved := cutoverGet(t, h).Settings
	h.launchMu.Lock()
	h.launch.ServerPort++
	h.launch.LaunchText = "--observed-only"
	h.launchMu.Unlock()
	cutoverGet(t, h)
	if got := cutoverRecord(t, h).Snapshot.Settings; got != saved {
		t.Fatal("a get saved observed values")
	}
	stops := make(chan struct{}, 1)
	worker, codec := newTestRPCWorkerPipe(t)
	go func() {
		for {
			msg, err := codec.Read()
			if err != nil {
				return
			}
			if !msg.IsRequest() {
				continue
			}
			if msg.Method == "engine:stop" {
				stops <- struct{}{}
				_ = codec.Respond(msg.ID, map[string]bool{"running": false})
				continue
			}
			h.launchMu.Lock()
			current := h.launch
			h.launchMu.Unlock()
			_ = codec.Respond(msg.ID, current)
		}
	}()
	h.b.setEngineMgr(worker)
	id := json.RawMessage(`1`)
	h.b.relayToEngineNow(&Message{ID: &id, Method: "engine:stop", Params: settingsJSON(map[string]string{"engine": "ollama"})})
	select {
	case <-stops:
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not reach the manager")
	}
	if got := cutoverRecord(t, h).Snapshot.Settings; got != saved {
		t.Fatal("the refresh after a stop saved observed values")
	}
}

func TestCutoverBrokerSeesAnotherProcess(t *testing.T) {
	h := newSettingsHarness(t)
	first := cutoverGet(t, h)
	want := first.Settings
	want.LaunchText = "--other-process"
	if _, err := updateSettingsRecord(h.b.clusterManagerConfigDir(), "ollama", false, func(current *engineSettingsRecord) (*engineSettingsRecord, error) {
		current.Snapshot.Revision++
		current.Snapshot.AppliedRevision = current.Snapshot.Revision
		current.Snapshot.Settings = want
		current.Explicit = true
		return current, nil
	}); err != nil {
		t.Fatal(err)
	}
	got := cutoverGet(t, h)
	if got.Revision != first.Revision+1 || got.Settings != want {
		t.Fatalf("the other process's choice was not used: revision %d", got.Revision)
	}
}

func TestCutoverBrokerPortConvergesFromJournal(t *testing.T) {
	h := newSettingsHarness(t)
	s, err := h.b.getEngineSettings(context.Background(), settings.Request{Engine: "lmstudio"}, "")
	if err != nil {
		t.Fatal(err)
	}
	moved := reserveLoopbackPort(t)
	if _, err := updateSettingsRecord(h.b.clusterManagerConfigDir(), "lmstudio", false, func(current *engineSettingsRecord) (*engineSettingsRecord, error) {
		current.Snapshot.Revision = s.Revision + 1
		current.Snapshot.AppliedRevision = s.Revision + 1
		current.Snapshot.Settings.ProxyPort = moved
		current.Explicit = true
		return current, nil
	}); err != nil {
		t.Fatal(err)
	}
	h.b.beginPortOperation("lmstudio")()
	if _, port := h.b.getLMStudioProxy().Status(); port != moved {
		t.Fatal("the proxy did not converge on the journal port")
	}
}

func TestCutoverBrokerOpenFolderOfAFlag(t *testing.T) {
	h := newSettingsHarness(t)
	dir := h.b.clusterManagerConfigDir()
	before := releasedJournal(t, h, cutoverJournal(t, h))
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := settings.Request{Engine: "ollama", ExpectedRevision: 7, RequestID: settingsID(), Settings: settings.Config{ServerPort: h.launch.ServerPort, ProxyPort: configuredProxyPort("ollama"), LaunchText: "--new"}}
	_, err := h.b.applyEngineSettings(context.Background(), p, "")
	if err == nil || !strings.Contains(err.Error(), "mode 0700") || strings.Contains(err.Error(), dir) {
		t.Fatalf("apply in an open folder: %v", err)
	}
	if _, err := h.b.prepareEngineStart(context.Background(), "ollama", ""); err == nil {
		t.Fatal("a start was allowed with an open journal folder")
	}
	stopped := make(chan struct{}, 1)
	worker, codec := newTestRPCWorkerPipe(t)
	go func() {
		for {
			msg, err := codec.Read()
			if err != nil {
				return
			}
			if msg.IsRequest() {
				if msg.Method == "engine:stop" {
					stopped <- struct{}{}
				}
				_ = codec.Respond(msg.ID, map[string]bool{"running": false})
			}
		}
	}()
	h.b.setEngineMgr(worker)
	id := json.RawMessage(`1`)
	h.b.relayToEngineNow(&Message{ID: &id, Method: "engine:stop", Params: settingsJSON(map[string]string{"engine": "ollama"})})
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("an open journal folder refused a stop")
	}
	if len(h.recordedApplies()) != 0 || folderMode(t, dir) != 0o755 {
		t.Fatal("the engine or the folder was changed")
	}
	if after, err := os.ReadFile(cutoverJournal(t, h)); err != nil || string(after) != string(before) {
		t.Fatal("the journal changed")
	}
}

func TestCutoverBrokerOwnFolder(t *testing.T) {
	for _, named := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "named by the flag"}[named], func(t *testing.T) {
			h := newSettingsHarness(t)
			home := privateDir(t)
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
			t.Setenv("LOCALAPPDATA", home)
			dir, err := appdir.Dir()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			h.b.clusterDir = ""
			if named {
				h.b.clusterDir = filepath.Join(dir, "cluster")
			}
			releasedJournal(t, h, filepath.Join(dir, journalFileName))
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			got := cutoverGet(t, h)
			if got.Revision != 7 || got.Settings.LaunchText != "--kept-choice" || folderMode(t, dir) != 0o700 {
				t.Fatalf("own folder: revision %d mode %o", got.Revision, folderMode(t, dir))
			}
		})
	}
}

func TestCutoverBrokerMissingFolder(t *testing.T) {
	h := newSettingsHarness(t)
	parent := filepath.Join(privateDir(t), "missing")
	h.b.clusterDir = filepath.Join(parent, "cluster")
	cutoverGet(t, h)
	if folderMode(t, parent) != 0o700 {
		t.Fatal("the new folder is not private")
	}
}

func TestCutoverBrokerUnreadableJournalBlocksAll(t *testing.T) {
	h := newSettingsHarness(t)
	if err := os.WriteFile(cutoverJournal(t, h), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if excluded := h.b.recoverEngineSettings(); len(excluded) != 4 {
		t.Fatalf("excluded after an unreadable journal: %v", excluded)
	}
	if data, err := os.ReadFile(cutoverJournal(t, h)); err != nil || string(data) != "{broken" {
		t.Fatal("the unreadable journal changed")
	}
}

func TestCutoverBrokerBlockedProxyCallHoldsNoLock(t *testing.T) {
	h := newSettingsHarness(t)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	worker, codec := newTestRPCWorkerPipe(t)
	go func() {
		for {
			msg, err := codec.Read()
			if err != nil {
				return
			}
			if !msg.IsRequest() {
				continue
			}
			entered <- struct{}{}
			<-release
			_ = codec.Respond(msg.ID, map[string]bool{"ok": true})
		}
	}()
	defer close(release)
	h.b.setProxy(&proxyProcess{peer: worker.peer, ready: true, port: 1})
	done := make(chan struct{})
	go func() {
		h.b.engineConfigMu.Lock()
		h.b.finishSettingsRecoveryLocked("ollama", false)
		h.b.engineConfigMu.Unlock()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("blocking an engine waited for its proxy under the lock")
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the backend was not withdrawn")
	}
}

// assertSettingsUnresolved checks the result of an attempt that was admitted and never settled.
func assertSettingsUnresolved(t *testing.T, h *settingsHarness, err error) {
	t.Helper()
	h.b.engineConfigMu.Lock()
	blocked := h.b.settingsRecoveryBlocked["ollama"]
	h.b.engineConfigMu.Unlock()
	if err == nil || err.Error() != settingsUnresolvedError || !blocked {
		t.Errorf("unresolved attempt: blocked=%t err=%v", blocked, err)
	}
}

func TestCutoverBrokerOwnFolderRefusalDoesNotNameAnOption(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("folder modes and links are a Unix rule")
	}
	isolateOllamaHostTestConfig(t)
	own, err := appdir.Dir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(own), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(resolvedTempDir(t), own); err != nil {
		t.Fatal(err)
	}
	err = prepareSettingsFolder(own)
	if err == nil || strings.Contains(err.Error(), "--cluster-dir") || strings.Contains(err.Error(), own) {
		t.Fatalf("own folder refusal = %v", err)
	}
}
