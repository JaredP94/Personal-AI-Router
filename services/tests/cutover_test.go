// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nvpair-shared/appdir"
	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
	"nvpair-shared/jsonrpc"
)

const cutoverPriorBoot = "7c9e6679-7425-40de-944b-e07fc1f90ae7"

func (h *cutoverHome) engineParent() string {
	return filepath.Dir(h.install["ollama"])
}

func (h *cutoverHome) recoveryRecord(engine, boot, phase string) {
	h.t.Helper()
	data := fmt.Sprintf(`{"version":1,"engine":%q,"operation":"000102030405060708090a0b0c0d0e0f","kind":"install","boot":%q,"phase":%q}`, engine, boot, phase)
	if err := os.WriteFile(filepath.Join(h.engineParent(), "engine-operation-"+engine+".json"), []byte(data), 0o600); err != nil {
		h.t.Fatal("write engine recovery fixture")
	}
}

func TestCutoverRecoveryStatusAndRepair(t *testing.T) {
	h := newCutoverHome(t)
	b := h.start("recovery")
	b.configured()
	boot, err := enginecoord.BootID()
	if err != nil || boot == cutoverPriorBoot {
		t.Fatal("missing independent boot identity")
	}
	type recoveryStatus struct {
		Blocked bool   `json:"blocked"`
		Action  string `json:"recovery_action"`
		Reason  string `json:"block_reason"`
		Running bool   `json:"running"`
	}
	repair := func(engine, outcome string, restartFirst bool) recoveryStatus {
		t.Helper()
		var reply struct {
			Engine       string         `json:"engine"`
			Outcome      string         `json:"outcome"`
			RestartFirst bool           `json:"restart_first"`
			Message      string         `json:"message"`
			Status       recoveryStatus `json:"status"`
		}
		b.ok("engine:repair", map[string]string{"engine": engine}, &reply)
		if reply.Engine != engine || reply.Outcome != outcome || reply.RestartFirst != restartFirst || reply.Message == "" {
			t.Fatal("wrong repair result")
		}
		return reply.Status
	}
	params := map[string]string{"engine": "lmstudio"}
	h.recoveryRecord("lmstudio", boot, "effects")
	var status recoveryStatus
	b.ok("engine:status", params, &status)
	if !status.Blocked || status.Action != "repair" || status.Reason == "" || status.Running {
		t.Error("unfinished engine did not report blocked repair guidance")
	}
	if status := repair("lmstudio", "restart_needed", false); !status.Blocked || status.Action != "restart_computer" {
		t.Error("repair did not report the required computer restart")
	}
	h.recoveryRecord("lmstudio", cutoverPriorBoot, "repair")
	if status := repair("lmstudio", "done", false); status.Blocked || status.Running || h.desired("lmstudio") {
		t.Error("repaired engine was not cleared and kept off")
	}
	engines := []string{"ollama"}
	if hasLlama() {
		engines = append(engines, "llamacpp")
	}
	for _, engine := range engines {
		h.recoveryRecord(engine, boot, "effects")
		if status := repair(engine, "reinstall", true); status.Action != "restart_computer" {
			t.Error("same boot reinstall did not require a restart")
		}
		h.recoveryRecord(engine, cutoverPriorBoot, "effects")
		if status := repair(engine, "reinstall", false); !status.Blocked || status.Action != "reinstall" {
			t.Error("prior boot effects record did not offer reinstall")
		}
	}
}

func TestCutoverResetDamagedIntentAfterStop(t *testing.T) {
	h := newCutoverHome(t)
	b := h.start("intent")
	b.configured()
	empty := map[string]string{}
	verify := func(state string, canReset bool) {
		t.Helper()
		var reply struct {
			State    string `json:"state"`
			CanReset bool   `json:"can_reset"`
			Message  string `json:"message"`
		}
		b.ok("engine:intent-status", empty, &reply)
		if reply.State != state || reply.CanReset != canReset || (state == "unsafe" && !strings.Contains(reply.Message, "by hand")) {
			t.Fatal("wrong intent status or reset guidance")
		}
	}
	verify("ok", false)
	b.startsEventually("ollama")
	store := filepath.Join(h.engineParent(), "engine-state.json")
	if err := os.WriteFile(store, []byte("bad"), 0o600); err != nil {
		t.Fatal("write damaged intent fixture")
	}
	verify("damaged", true)
	params := map[string]string{"engine": "ollama"}
	if msg := b.call("engine:stop", params); msg.Error == nil || !strings.Contains(msg.Error.Message, "OFF") || !strings.Contains(msg.Error.Message, "stopped") {
		t.Error("stop did not report its result and unsaved OFF choice")
	}
	status := struct {
		Running bool `json:"running"`
	}{Running: true}
	b.ok("engine:status", params, &status)
	if status.Running {
		t.Error("status did not report that the engine stopped")
	}
	var reset struct {
		Reset   bool   `json:"reset"`
		Message string `json:"message"`
	}
	b.ok("engine:reset-intent", empty, &reset)
	data, err := os.ReadFile(store)
	var saved struct{ Engines map[string]bool }
	if !reset.Reset || reset.Message == "" || err != nil || json.Unmarshal(data, &saved) != nil || saved.Engines == nil || len(saved.Engines) != 0 || h.engineRuns() {
		t.Error("damaged intent was not replaced by empty choices without starting the engine")
	}
	verify("ok", false)
	if os.Remove(store) != nil || os.Symlink("missing", store) != nil {
		t.Fatal("write unsafe intent fixture")
	}
	verify("unsafe", false)
	if msg := b.call("engine:reset-intent", empty); msg.Error == nil || !strings.Contains(msg.Error.Message, "by hand") {
		t.Error("unsafe intent reset did not explain the manual fix")
	}
	if info, err := os.Lstat(store); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Error("unsafe intent entry was replaced")
	}
}

func TestCutoverReportsCompletedRepairsAtStartup(t *testing.T) {
	h := newCutoverHome(t)
	if err := enginecoord.Update(h.engineParent(), enginecoord.DesiredState, func([]byte) ([]byte, error) {
		return []byte(`{"engines":{"ollama":true}}`), nil
	}); err != nil {
		t.Fatal("prepare startup intent fixture")
	}
	h.recoveryRecord("ollama", cutoverPriorBoot, "repair")
	if err := os.Symlink("missing", filepath.Join(h.engineParent(), "engine-operation-lmstudio.json")); err != nil {
		t.Fatal("prepare unsafe recovery fixture")
	}
	b := h.start("startup-repair")
	b.eventually("startup repair notices", func() bool {
		msg := b.call("errors:get-initial", map[string]string{})
		var rows []struct{ ID, Message, Severity string }
		if msg.Error != nil || json.Unmarshal(msg.Result, &rows) != nil {
			return false
		}
		var cleared, failed bool
		for _, row := range rows {
			switch row.ID {
			case "engine-manager:repair-completed:ollama":
				cleared = row.Severity == "warning" && strings.Contains(row.Message, "stays off") && strings.Contains(row.Message, "uninstall and reinstall")
			case "engine-manager:complete-repairs-failed":
				failed = row.Severity == "error" && strings.Contains(row.Message, "may be off") && strings.Contains(row.Message, "by hand")
			}
		}
		return cleared && failed
	})
	if h.desired("ollama") || h.engineRuns() {
		t.Error("startup repair left the engine on")
	}
}

func TestCutoverOtherBrokerBuildsOnAnApply(t *testing.T) {
	h := newCutoverHome(t)
	one := h.start("one")
	current := one.configured()
	two := h.start("two")
	two.editable("ollama")

	server := cutoverFreePort(t)
	one.apply(current, func(c *settings.Config) { c.ServerPort, c.ProxyPort = server, cutoverFreePort(t) })
	first := one.editable("ollama")
	if first.Settings.ServerPort != server {
		t.Fatalf("applied server port = %d, want %d", first.Settings.ServerPort, server)
	}
	h.agree("ollama", first.Settings, one, two)

	seen := two.configured()
	if seen.Revision != first.Revision {
		t.Fatalf("revision seen by the other broker = %d, want %d", seen.Revision, first.Revision)
	}
	proxy := cutoverFreePort(t)
	two.apply(seen, func(c *settings.Config) { c.ProxyPort = proxy })
	second := two.editable("ollama")
	if second.Settings.ServerPort != server || second.Settings.ProxyPort != proxy || second.Revision <= first.Revision {
		t.Fatalf("second apply ports = %d %d revision %d", second.Settings.ServerPort, second.Settings.ProxyPort, second.Revision)
	}
	h.agree("ollama", second.Settings, two, one)
}

func TestCutoverAppliesToOneEngineDoNotMix(t *testing.T) {
	h := newCutoverHome(t)
	one := h.start("one")
	current := one.configured()
	two := h.start("two")
	two.editable("ollama")

	wanted := one.applyRequest(current, func(c *settings.Config) { c.ServerPort, c.ProxyPort = cutoverFreePort(t), cutoverFreePort(t) })
	one.holdAt("admit-attempt")
	first := one.send("engine:apply-settings", wanted)
	one.reached("admit-attempt")

	refused := two.applied(two.call("engine:apply-settings",
		two.applyRequest(current, func(c *settings.Config) { c.ServerPort, c.ProxyPort = cutoverFreePort(t), cutoverFreePort(t) })))
	if refused == "" {
		t.Fatal("a second apply to the same engine succeeded while the first was under way")
	}
	cutoverClear(t, refused)
	one.signal("release-admit-attempt")
	if failure := one.applied(one.await("engine:apply-settings", first)); failure != "" {
		t.Fatalf("the first apply failed: %s", failure)
	}
	h.agree("ollama", wanted.Settings, one)
	two.eventually("the winning settings", func() bool {
		seen, failure := two.snapshot("ollama")
		return failure == "" && seen.Settings == wanted.Settings
	})
}

func TestCutoverAppliesToDifferentEnginesAreBothSaved(t *testing.T) {
	if !hasLlama() {
		t.Skip("the second engine is supported on macOS arm64 only")
	}
	h := newCutoverHome(t)
	one := h.start("one")
	ollama := one.configured()
	two := h.start("two")
	llama := two.editable("llamacpp")

	first := one.applyRequest(ollama, func(c *settings.Config) { c.ServerPort, c.ProxyPort = cutoverFreePort(t), cutoverFreePort(t) })
	one.holdAt("admit-attempt")
	reply := one.send("engine:apply-settings", first)
	one.reached("admit-attempt")
	second := two.applyRequest(llama, func(c *settings.Config) { c.ServerPort, c.ProxyPort = cutoverFreePort(t), cutoverFreePort(t) })
	if failure := two.applied(two.call("engine:apply-settings", second)); failure != "" {
		t.Fatalf("apply to another engine failed: %s", failure)
	}
	one.signal("release-admit-attempt")
	if failure := one.applied(one.await("engine:apply-settings", reply)); failure != "" {
		t.Fatalf("the held apply failed: %s", failure)
	}
	for engine, want := range map[string]settings.Config{"ollama": first.Settings, "llamacpp": second.Settings} {
		if got := h.journal(engine).Settings; got != want || h.savedPort(engine) != want.ServerPort {
			t.Fatalf("%s saved ports = %d %d file %d, want %d %d", engine,
				got.ServerPort, got.ProxyPort, h.savedPort(engine), want.ServerPort, want.ProxyPort)
		}
	}
}

func TestCutoverStartWaitsForOrRefusesAnApply(t *testing.T) {
	h := newCutoverHome(t)
	one := h.start("one")
	current := one.configured()
	two := h.start("two")
	// The first broker holds the saved proxy port, so this view is not editable.
	two.eventually("the other broker's settings", func() bool {
		seen, failure := two.snapshot("ollama")
		return failure == "" && seen.Revision == current.Revision
	})

	wanted := one.applyRequest(current, func(c *settings.Config) { c.ServerPort, c.ProxyPort = cutoverFreePort(t), cutoverFreePort(t) })
	one.holdAt("settle-attempt")
	reply := one.send("engine:apply-settings", wanted)
	one.reached("settle-attempt")

	start := two.send("engine:start", map[string]string{"engine": "ollama"})
	var early bool
	var started jsonrpc.Message
	select {
	case started = <-start:
		early = true
		if started.Error == nil {
			t.Fatal("engine start succeeded in the middle of another broker's apply")
		}
		cutoverClear(t, started.Error.Message)
	case <-time.After(5 * time.Second): // still waiting, which is also allowed
	}
	one.signal("release-settle-attempt")
	if failure := one.applied(one.await("engine:apply-settings", reply)); failure != "" {
		t.Fatalf("the apply failed: %s", failure)
	}
	if !early {
		started = two.await("engine:start", start)
	}
	h.agree("ollama", wanted.Settings, two)
	// The other broker cannot bind the proxy port its peer holds, so a refused
	// start is retried on the owner.
	if started.Error != nil {
		one.startsEventually("ollama")
	}
	one.eventually("the engine on the applied port", func() bool { return cutoverServes(wanted.Settings.ServerPort) })
}

func TestCutoverKilledDuringAnApply(t *testing.T) {
	for _, victim := range []string{"broker", "manager"} {
		for _, at := range []string{"admit-attempt", "settle-attempt"} {
			t.Run(victim+"/"+at, func(t *testing.T) {
				h := newCutoverHome(t)
				one := h.start("one")
				current := one.configured()
				if hasLlama() {
					one.editable("llamacpp")
				}
				wanted := one.applyRequest(current, func(c *settings.Config) { c.ServerPort, c.ProxyPort = cutoverFreePort(t), cutoverFreePort(t) })
				one.holdAt(at)
				reply := one.send("engine:apply-settings", wanted)
				one.reached(at)
				if victim == "broker" {
					one.kill()
				} else {
					one.signal("kill")
					if failure := one.applied(one.await("engine:apply-settings", reply)); failure == "" {
						t.Fatal("apply succeeded although its manager was killed")
					} else {
						cutoverClear(t, failure)
					}
					one.stop()
				}

				next := h.start("next")
				if hasLlama() {
					llama := next.editable("llamacpp")
					next.ok("engine:start", map[string]string{"engine": "llamacpp"}, nil)
					next.eventually("the other engine serving", func() bool { return cutoverServes(llama.Settings.ServerPort) })
				}
				var seen settings.Snapshot
				next.eventually("the interrupted apply settled or blocked", func() bool {
					var failure string
					seen, failure = next.snapshot("ollama")
					return failure == "" && seen.Phase != "applying"
				})
				// A manager that dies before admission leaves nothing to recover;
				// every other interruption is finished by the next start.
				if victim == "manager" && at == "admit-attempt" {
					if seen.Phase != "failed" || seen.Settings.ServerPort == wanted.Settings.ServerPort {
						t.Fatalf("after the kill: phase %s server port %d", seen.Phase, seen.Settings.ServerPort)
					}
				} else {
					if seen.Phase != "succeeded" {
						t.Fatalf("after the kill: phase %s %s", seen.Phase, cutoverScrub(seen.Error))
					}
					h.agree("ollama", wanted.Settings, next)
				}
				next.startsEventually("ollama")
				var last string
				for deadline := time.Now().Add(cutoverWait); ; time.Sleep(50 * time.Millisecond) {
					saved, file := h.journal("ollama").Settings, h.savedPort("ollama")
					shown, failure := next.snapshot("ollama")
					if failure == "" && shown.Settings == saved && file == saved.ServerPort && cutoverServes(file) {
						break
					}
					last = fmt.Sprintf("journal %d %d file %d shown %d %d", saved.ServerPort, saved.ProxyPort, file,
						shown.Settings.ServerPort, shown.Settings.ProxyPort)
					if time.Now().After(deadline) {
						t.Fatalf("the saved values never agreed with the running engine: %s", last)
					}
				}
			})
		}
	}
}

func TestCutoverSetPortSurvivesRestart(t *testing.T) {
	h := newCutoverHome(t)
	one := h.start("one")
	one.configured()
	two := h.start("two")
	two.editable("ollama")
	port := cutoverFreePort(t)
	one.ok("engine:set-port", map[string]any{"engine": "ollama", "port": port}, nil)
	one.eventually("the new port saved", func() bool { return h.savedPort("ollama") == port })
	one.stop()
	two.stop()

	one = h.start("one-again")
	one.editable("ollama")
	two = h.start("two-again")
	for _, b := range []*cutoverBroker{one, two} {
		// Only one broker can hold the proxy, so the other view is not editable.
		b.eventually("the saved port shown after restart", func() bool {
			seen, failure := b.snapshot("ollama")
			return failure == "" && seen.Settings.ServerPort == port
		})
	}
	if got := h.savedPort("ollama"); got != port {
		t.Fatalf("saved engine port after restart = %d, want %d", got, port)
	}
}

func TestCutoverStoppedEngineStaysOff(t *testing.T) {
	h := newCutoverHome(t)
	one := h.start("one")
	current := one.configured()
	two := h.start("two")
	two.editable("ollama")
	start := map[string]string{"engine": "ollama"}
	one.ok("engine:start", start, nil)
	one.eventually("the engine serving", func() bool { return cutoverServes(current.Settings.ServerPort) })
	one.ok("engine:stop", start, nil)
	if h.desired("ollama") {
		t.Fatal("stop did not save the engine as off")
	}

	current = two.configured()
	two.apply(current, func(c *settings.Config) { c.ServerPort, c.ProxyPort = cutoverFreePort(t), cutoverFreePort(t) })
	applied := two.editable("ollama")
	if applied.Running || h.desired("ollama") || cutoverServes(applied.Settings.ServerPort) {
		t.Fatal("an apply started an engine that was saved off")
	}
	one.stop()
	two.stop()

	one = h.start("one-again")
	one.editable("ollama")
	two = h.start("two-again")
	for _, b := range []*cutoverBroker{one, two} {
		b.eventually("the settings after restart", func() bool {
			seen, failure := b.snapshot("ollama")
			return failure == "" && seen.Settings == applied.Settings && !seen.Running
		})
		var status struct {
			Running bool `json:"running"`
		}
		b.ok("engine:status", start, &status)
		if status.Running {
			t.Fatalf("broker %s started an engine that was saved off", b.name)
		}
	}
	if h.desired("ollama") || cutoverServes(applied.Settings.ServerPort) {
		t.Fatal("the engine did not stay off")
	}
}

// cutoverAllRunning reports whether every worker the broker was given runs.
func cutoverAllRunning(data json.RawMessage) bool {
	var result struct {
		Workers []struct {
			State string `json:"state"`
		} `json:"workers"`
	}
	if json.Unmarshal(data, &result) != nil {
		return false
	}
	running := 0
	for _, worker := range result.Workers {
		switch worker.State {
		case "running":
			running++
		case "missing":
		default:
			return false
		}
	}
	return running >= 7
}

// A settings folder reached through a link cannot be read safely: the broker
// still runs, engines cannot be started, and stopping still works.
func TestCutoverLinkedSettingsFolder(t *testing.T) {
	h := newCutoverHome(t)
	link := filepath.Join(filepath.Dir(h.base), "linked")
	if os.Symlink(h.base, link) != nil {
		t.Fatal("link the settings folder")
	}
	h.base, h.cluster = link, filepath.Join(link, "cluster")
	one := h.start("one")
	engine := map[string]string{"engine": "ollama"}
	msg := one.call("engine:start", engine)
	if msg.Error == nil {
		t.Fatal("engine start succeeded without a readable journal")
	}
	cutoverClear(t, msg.Error.Message)
	if one.call("engine:set-port", map[string]any{"engine": "ollama", "port": cutoverFreePort(t)}).Error == nil {
		t.Fatal("a port change was accepted without a readable journal")
	}
	if _, err := os.Lstat(filepath.Join(h.base, "engine-settings-operations.json")); !os.IsNotExist(err) {
		t.Fatal("something was saved in the linked folder")
	}
	one.ok("engine:stop", engine, nil)
	var status struct {
		Running bool `json:"running"`
	}
	one.ok("engine:status", engine, &status)
	if status.Running {
		t.Fatal("the engine is running")
	}
	one.eventually("the other workers running", func() bool {
		var workers json.RawMessage
		one.ok("workers:get-status", nil, &workers)
		return cutoverAllRunning(workers)
	})
}

// The engine holds the facade port at the first start, so the first saved record
// has both ports there. The next start moves the engine.
func TestCutoverResolvesManagedMoveFromDisk(t *testing.T) {
	for _, savedTarget := range []bool{false, true} {
		name := "source"
		if savedTarget {
			name = "target"
		}
		t.Run(name, func(t *testing.T) {
			h := newCutoverHome(t)
			source, target := cutoverFreePort(t), cutoverFreePort(t)
			if source == target {
				target = cutoverFreePort(t)
			}
			if source == target {
				t.Fatal("fixture needs distinct saved ports")
			}
			saved := source
			if savedTarget {
				saved = target
			}
			dir, err := appdir.Path("engines")
			if err != nil || os.MkdirAll(dir, 0o700) != nil {
				t.Fatal("prepare engine override directory")
			}
			override := []byte(fmt.Sprintf(`{"engine":"ollama","runtime":{"port":%d}}`, saved))
			path := filepath.Join(dir, "ollama.json")
			if os.WriteFile(path, override, 0o600) != nil {
				t.Fatal("save synthetic override")
			}
			journal := []byte(fmt.Sprintf(`{"ollama":{"snapshot":{"nodeId":"fixture","engine":"ollama","revision":2,"appliedRevision":1,"settings":{"serverPort":%d,"proxyPort":11434,"launchText":""},"phase":"applying"},"previous":{"serverPort":%d,"proxyPort":11434,"launchText":""},"resume":false,"explicit":false,"attempt":"previous-manager","managed":{"from":%d,"to":%d}}}`, target, source, source, target))
			if err := enginecoord.Update(h.base, enginecoord.SettingsJournal, func([]byte) ([]byte, error) { return journal, nil }); err != nil {
				t.Fatal("seed managed journal")
			}
			broker := h.start("managed-recovery")
			broker.eventually("managed record settled to the saved port", func() bool {
				r := h.journal("ollama")
				return r.Phase == "idle" && r.Revision == 2 && r.AppliedRevision == 2 && r.Settings.ServerPort == saved
			})
			view := broker.editable("ollama")
			if view.Settings.ServerPort != saved || view.Revision != 2 {
				t.Fatal("broker did not expose the settled revision")
			}
			if after, err := os.ReadFile(path); err != nil || string(after) != string(override) || h.engineRuns() {
				t.Fatal("resolution rewrote the override or started the stopped engine")
			}
		})
	}
}

type managedCutoverRecord struct {
	cutoverRecord
	Managed json.RawMessage `json:"managed"`
}

func TestCutoverOllamaResolvesThenCommitsOneStartupMove(t *testing.T) {
	const engine, source, target = "ollama", 11434, 11435
	h := newCutoverHome(t)
	for _, port := range []int{source, target} {
		listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			t.Fatalf("Ollama test port %d unavailable: %v", port, err)
		}
		_ = listener.Close()
	}
	journal := []byte(`{"ollama":{"snapshot":{"nodeId":"fixture","engine":"ollama","revision":2,"appliedRevision":1,"settings":{"serverPort":11435,"proxyPort":11434,"launchText":""},"phase":"applying"},"previous":{"serverPort":11434,"proxyPort":11434,"launchText":""},"resume":false,"explicit":false,"attempt":"crash-before-save","managed":{"from":11434,"to":11435}}}`)
	if err := enginecoord.Update(h.base, enginecoord.SettingsJournal, func([]byte) ([]byte, error) { return journal, nil }); err != nil {
		t.Fatal("seed the crash-before-save record")
	}
	broker := h.start("resolve-and-move", settings.BeginManagedMove)
	for deadline := time.Now().Add(8 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(broker.hold, "reached-"+settings.BeginManagedMove)); err == nil {
			break
		}
		if time.Now().After(deadline) {
			var status struct {
				Ready bool
				Port  int
			}
			broker.ok("proxy:get-status", nil, &status)
			j := h.journal(engine)
			t.Fatalf("no begin callback: journal %s revision %d server %d, proxy ready %t port %d", j.Phase, j.Revision, j.Settings.ServerPort, status.Ready, status.Port)
		}
		<-time.After(20 * time.Millisecond)
	}
	journals := func() managedCutoverRecord {
		t.Helper()
		data, err := enginecoord.Read(h.base, enginecoord.SettingsJournal)
		var records map[string]managedCutoverRecord
		if err != nil || json.Unmarshal(data, &records) != nil {
			t.Fatal("read the managed journal")
		}
		return records[engine]
	}
	before := journals()
	if before.Managed != nil || before.Attempt != "" || before.Snapshot.Phase != "idle" || before.Snapshot.Revision != 2 || before.Snapshot.Settings.ServerPort != source {
		t.Error("startup initiated a move before resolving the old attempt to the bundled source")
	}
	if h.hasOverride(engine) || h.engineRuns() {
		t.Error("resolving the leftover rewrote the override or started the engine")
	}
	broker.signal("release-" + settings.BeginManagedMove)
	view := broker.editable(engine)
	final := journals()
	if final.Managed != nil || final.Attempt != "" || final.Snapshot.Phase != "idle" || final.Snapshot.Revision != 3 || final.Snapshot.AppliedRevision != 3 ||
		view.Revision != 3 || view.Settings.ServerPort != target || final.Snapshot.Settings.ServerPort != target || h.savedPort(engine) != target || h.engineRuns() {
		t.Error("startup did not settle the journal and override at the moved stopped engine port")
	}
	var proxy struct {
		Ready bool `json:"ready"`
		Port  int  `json:"port"`
	}
	broker.ok("proxy:get-status", nil, &proxy)
	if !proxy.Ready || proxy.Port != source || !cutoverServes(source) {
		t.Error("real proxy did not keep the compatibility listener")
	}
	moves, err := filepath.Glob(filepath.Join(broker.hold, "move-dispatched-*"))
	if err != nil || len(moves) != 1 {
		t.Errorf("manager observed %d move requests, want one forward move and no inverse", len(moves))
	}
}

func TestCutoverManagedMoveKeepsTheSavedRecordCurrent(t *testing.T) {
	const facade = 11434
	h := newCutoverHome(t)
	if cutoverServes(facade) {
		t.Skip("another program holds the Ollama port")
	}
	own := testCommandInDir(t, h.home, filepath.Join(h.install["ollama"], h.ollamaBinary()), "serve")
	addTestEnv(t, own, "OLLAMA_HOST=127.0.0.1:11434", "PAIR_TEST_PROCESS_ROOT="+h.engines)
	// The manager signals a whole process group when it stops this engine.
	ownProcessGroup(own)
	if own.Start() != nil {
		t.Fatal("start the user's engine")
	}
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			_ = own.Process.Kill()
			_ = own.Wait()
		}
	}
	t.Cleanup(stop)
	for deadline := time.Now().Add(cutoverWait); !cutoverServes(facade); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the user's engine never listened")
		}
	}
	one := h.start("one")
	one.eventually("the first record", func() bool { return h.journal("ollama").Settings.ServerPort == facade })
	one.stop()
	stop()

	two := h.start("two")
	// A read before the managed move finished must not put the old port back.
	two.send("engine:get-settings", map[string]string{"engine": "ollama"})
	two.eventually("the moved port in the record", func() bool {
		saved := h.journal("ollama").Settings.ServerPort
		return saved != facade && h.savedPort("ollama") == saved
	})
	moved := h.savedPort("ollama")
	two.apply(two.configured(), func(c *settings.Config) { c.LaunchText = "OLLAMA_NUM_PARALLEL=2 " + c.LaunchText })
	two.ok("proxy:set-port", map[string]any{"port": cutoverFreePort(t)}, nil)
	if got := two.editable("ollama").Settings.ServerPort; got != moved || h.savedPort("ollama") != moved {
		t.Fatalf("server port after the changes = %d saved %d, want %d", got, h.savedPort("ollama"), moved)
	}
}

func cutoverLMStudioCLI() error {
	if len(os.Args) < 3 || os.Args[1] != "server" {
		return nil
	}
	action := os.Args[2]
	for i := 3; i+1 < len(os.Args); i++ {
		if os.Args[i] == "--port" {
			action += "/" + os.Args[i+1]
			break
		}
	}
	client := http.Client{Timeout: 3 * time.Second}
	resp, err := client.Post(os.Getenv("PAIR_CUTOVER_LMS_CONTROL")+"/"+action, "", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("synthetic LM Studio command returned %d", resp.StatusCode)
	}
	return nil
}

func TestCutoverJournaledStartupMovesAdoptedLMStudio(t *testing.T) {
	const engine, source, target = "lmstudio", 1234, 1235
	h := newCutoverHome(t)
	cli := filepath.Join(h.home, ".lmstudio", "bin", "lms")
	self, err := os.Executable()
	if err != nil || os.MkdirAll(filepath.Dir(cli), 0o700) != nil || os.WriteFile(cli,
		[]byte("#!/bin/sh\nPAIR_CUTOVER_LMS_CLI=1 exec \"$PAIR_CUTOVER_LMS_TEST\" \"$@\"\n"), 0o700) != nil {
		t.Fatal("install synthetic LM Studio CLI")
	}
	var current atomic.Pointer[http.Server]
	var starts, stops atomic.Int32
	stop := func() {
		if old := current.Swap(nil); old != nil {
			_ = old.Close()
		}
	}
	start := func(port int) bool {
		ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return false
		}
		s := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/v1/models" {
				_, _ = io.WriteString(w, `{"models":[]}`)
			} else {
				_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"adopted-fixture","object":"model"}]}`)
			}
		})}
		current.Store(s)
		go func() { _ = s.Serve(ln) }()
		return true
	}
	if !start(source) {
		t.Fatal("bind adopted listener")
	}
	t.Cleanup(stop)
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stop" {
			stops.Add(1)
			stop()
		} else {
			port, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/start/"))
			if err != nil || !start(port) {
				w.WriteHeader(http.StatusConflict)
				return
			}
			starts.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(control.Close)
	t.Setenv("PAIR_CUTOVER_LMS_TEST", self)
	t.Setenv("PAIR_CUTOVER_LMS_CONTROL", control.URL)
	broker := h.start("adopted-lmstudio")
	if starts.Load() != 1 || stops.Load() != 1 {
		t.Fatalf("startup did not move the adopted LM Studio listener: starts %d stops %d", starts.Load(), stops.Load())
	}
	var proxy struct {
		Ready bool `json:"ready"`
		Port  int  `json:"port"`
	}
	broker.eventually("LM Studio proxy owns the compatibility port", func() bool {
		broker.ok("lmstudio-proxy:get-status", nil, &proxy)
		return proxy.Ready && proxy.Port == source
	})
	data, err := enginecoord.Read(h.base, enginecoord.SettingsJournal)
	var records map[string]managedCutoverRecord
	if err != nil || json.Unmarshal(data, &records) != nil {
		t.Fatal("read the settled LM Studio journal")
	}
	r := records[engine]
	if r.Attempt != "" || r.Managed != nil || r.Snapshot.Phase != "idle" || r.Snapshot.Revision != 2 || r.Snapshot.AppliedRevision != 2 || r.Snapshot.Settings.ServerPort != target {
		t.Fatal("startup did not settle a new mirror matching the bundled port")
	}
	overridePath, err := appdir.Path("engines", "lmstudio.json")
	if err != nil {
		t.Fatal("resolve LM Studio override path")
	}
	if _, err := os.Stat(overridePath); !os.IsNotExist(err) {
		t.Fatal("saving the bundled port did not leave the override unpinned")
	}
	client := http.Client{Timeout: time.Second}
	models := func(port int) bool {
		res, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/v1/models", port))
		if err != nil {
			return false
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		return err == nil && res.StatusCode == http.StatusOK && strings.Contains(string(data), "adopted-fixture")
	}
	if !models(target) {
		t.Fatal("LM Studio is not listening on its saved port")
	}
	broker.eventually("proxy reaches the moved LM Studio listener", func() bool { return models(source) })
}

func TestCutoverSecondBrokerStartsAroundForeignApply(t *testing.T) {
	for _, active := range []bool{true, false} {
		t.Run(fmt.Sprintf("setup-active-%t", active), func(t *testing.T) {
			const setup = "proxy-ready-lookup"
			h := newCutoverHome(t)
			t.Setenv("OLLAMA_HOST", "")
			one := h.start("one")
			current := one.configured()
			// Broker two need not move the engine. Hold its ready-port conflict
			// lookup, which owns the port operation without closing the start gate.
			one.ok("settings/set-force-ports", map[string]bool{"value": false}, nil)
			two := h.start("two", setup)
			two.reached(setup)
			two.editable("ollama")
			finishSetup := func() {
				two.signal("release-" + setup)
				// Refusal at a future revision fences the port operation and
				// writes nothing, even while the other apply owns the journal.
				probe := two.applyRequest(current, func(*settings.Config) {})
				probe.ExpectedRevision += 1000
				if failure := two.applied(two.call("engine:apply-settings", probe)); failure != "settings changed on this device; reload before applying" {
					t.Fatalf("could not fence proxy setup: %s", cutoverScrub(failure))
				}
			}
			if !active {
				finishSetup()
			}
			wanted := one.applyRequest(current, func(c *settings.Config) { c.ServerPort, c.ProxyPort = cutoverFreePort(t), cutoverFreePort(t) })
			one.holdAt("settle-attempt")
			reply := one.send("engine:apply-settings", wanted)
			one.reached("settle-attempt")
			wantRefusal := "Engine settings could not be reconciled. This engine is unavailable; restart it to retry."
			applying := h.journalRecord("ollama")
			if applying.Snapshot.Phase != "applying" || applying.Attempt == "" {
				t.Fatal("peer apply did not hold a live journal attempt")
			}
			start := map[string]string{"engine": "ollama"}
			during := two.call("engine:start", start)
			if during.Error == nil {
				t.Fatal("engine start succeeded in the middle of another broker's apply")
			}
			cutoverClear(t, during.Error.Message)
			if during.Error.Message != wantRefusal {
				t.Fatalf("start did not reach the settings guard: %s", cutoverScrub(during.Error.Message))
			}
			if active {
				stat, err := os.Stat(filepath.Join(two.hold, "reached-"+setup))
				if err != nil || time.Since(stat.ModTime()) >= 4900*time.Millisecond {
					t.Fatal("ready lookup deadline could have expired before the first refusal")
				}
				finishSetup()
			}
			if h.engineRuns() || h.journalRecord("ollama") != applying {
				t.Fatal("refused start ran an engine or changed the peer's active record")
			}
			one.signal("release-settle-attempt")
			if failure := one.applied(one.await("engine:apply-settings", reply)); failure != "" {
				t.Fatalf("the apply failed: %s", cutoverScrub(failure))
			}
			var proxy struct {
				Ready bool `json:"ready"`
				Port  int  `json:"port"`
			}
			one.ok("proxy:get-status", nil, &proxy)
			if !proxy.Ready || proxy.Port != wanted.Settings.ProxyPort || !cutoverServes(proxy.Port) {
				t.Fatal("the first broker no longer serves the applied proxy port")
			}
			journal := filepath.Join(h.base, "engine-settings-operations.json")
			override, err := appdir.Path("engines", "ollama.json")
			if err != nil {
				t.Fatal("resolve override file")
			}
			read := func(path string) []byte {
				t.Helper()
				data, err := os.ReadFile(path)
				if err != nil || len(data) == 0 {
					t.Fatalf("could not read %s", filepath.Base(path))
				}
				return data
			}
			readRecords := func() map[string]json.RawMessage {
				t.Helper()
				var records map[string]json.RawMessage
				if json.Unmarshal(read(journal), &records) != nil || records == nil {
					t.Fatal("could not decode the settings journal")
				}
				return records
			}
			settled, saved := readRecords(), string(read(override))
			if settled["ollama"] == nil {
				t.Fatal("settled Ollama journal entry is missing")
			}
			checkSaved := func(stage string) {
				t.Helper()
				after := readRecords()
				if string(after["ollama"]) != string(settled["ollama"]) {
					t.Errorf("%s: start changed the Ollama journal entry", stage)
				}
				if string(read(override)) != saved {
					t.Errorf("%s: start changed ollama.json", stage)
				}
				for engine, raw := range settled {
					if engine != "ollama" && string(after[engine]) != string(raw) {
						t.Errorf("%s: existing %s journal entry changed or disappeared", stage, engine)
					}
				}
				// Startup refresh can first-seed another engine in the same
				// file. It must not change any choice that was already saved.
				for engine, raw := range after {
					if _, existed := settled[engine]; existed {
						continue
					}
					switch engine {
					case "lmstudio", "omlx", "llamacpp":
					default:
						t.Errorf("%s: unexpected new journal entry for %s", stage, engine)
						continue
					}
					var seed struct {
						cutoverRecord
						Managed  *struct{}                  `json:"managed"`
						Explicit bool                       `json:"explicit"`
						Resume   bool                       `json:"resume"`
						Previous settings.Config            `json:"previous"`
						Receipts map[string]json.RawMessage `json:"receipts"`
					}
					if json.Unmarshal(raw, &seed) != nil || seed.Snapshot.Engine != engine ||
						seed.Snapshot.Phase != "idle" || seed.Snapshot.Revision != 1 || seed.Snapshot.AppliedRevision != 1 ||
						seed.Attempt != "" || seed.Managed != nil || seed.Explicit || seed.Resume || seed.Snapshot.RequestID != "" ||
						seed.Previous != (settings.Config{}) || len(seed.Receipts) != 0 {
						t.Errorf("%s: new %s journal entry is not a clean first mirror seed", stage, engine)
					}
				}
			}
			msg := two.call("engine:start", start)
			checkSaved("at start reply")
			if msg.Error == nil && !active {
				t.Fatal("the second broker started despite its earlier recovery block and the first broker's live proxy")
			}
			if msg.Error != nil {
				cutoverClear(t, msg.Error.Message)
				if !active {
					if msg.Error.Message != wantRefusal {
						t.Fatalf("expected the settings recovery refusal: %s", cutoverScrub(msg.Error.Message))
					}
					one.stop()
					two.ok("engine:start", start, nil)
					two.eventually("engine on the applied server port", func() bool { return cutoverServes(wanted.Settings.ServerPort) })
				}
				return
			}

			// No ordinary recovery block was required if the first call
			// met an active port operation. A grant still must use the
			// settled settings without changing them or starting twice.
			two.eventually("engine on the applied server port", func() bool { return cutoverServes(wanted.Settings.ServerPort) })
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			count := 0
			for _, name := range h.running(ctx) {
				if name == "fake engine" {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("running engines = %d, want exactly one", count)
			}
			h.agree("ollama", wanted.Settings, one, two)
			for _, broker := range []*cutoverBroker{one, two} {
				seen, failure := broker.snapshot("ollama")
				if failure != "" || seen.Phase != "succeeded" || seen.Revision != wanted.ExpectedRevision+1 || seen.AppliedRevision != seen.Revision {
					t.Fatalf("broker %s did not see the settled revision", broker.name)
				}
			}
			checkSaved("after start and snapshot agreement")
		})
	}
}

// An engine that a broker left out of the restore at start, because it could
// not read the journal, comes back with the journal, if it was saved as on.
func TestCutoverEngineLeftOutAtStart(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("saved on %v", on), func(t *testing.T) {
			h := newCutoverHome(t)
			engine := map[string]string{"engine": "ollama"}
			one := h.start("one")
			before := one.configured()
			one.ok("engine:start", engine, nil)
			one.eventually("the engine serving", h.engineRuns)
			if !on {
				one.ok("engine:stop", engine, nil)
			}
			one.stop()
			one.eventually("the end of the engine", func() bool { return !h.engineRuns() })
			if h.desired("ollama") != on {
				t.Fatal("the saved choice changed at exit")
			}
			if h.hasSavedProxyPort() {
				t.Fatal("the proxy saved a port nobody chose")
			}

			journal := filepath.Join(h.base, "engine-settings-operations.json")
			saved, err := os.ReadFile(journal)
			if err != nil || os.WriteFile(journal, []byte("{broken"), 0o600) != nil {
				t.Fatal("break the settings journal")
			}
			one = h.start("one-again")
			// This request is held back until the broker is done with the ports.
			one.ok("engine:status", engine, nil)
			one.eventually("the initial restore omitting Ollama", func() bool {
				_, err := os.Stat(filepath.Join(one.hold, "restore-left-out-ollama"))
				return err == nil
			})
			one.eventually("the session-only proxy port", func() bool {
				var proxy struct {
					Ready bool `json:"ready"`
					Port  int  `json:"port"`
				}
				reply := one.call("proxy:get-status", nil)
				return reply.Error == nil && json.Unmarshal(reply.Result, &proxy) == nil && proxy.Ready && proxy.Port == 11436
			})
			if h.engineRuns() {
				t.Fatal("an engine started without readable settings")
			}
			if os.WriteFile(journal, saved, 0o600) != nil {
				t.Fatal("put the settings journal back")
			}
			one.editable("ollama")
			one.eventually("the deferred restore for Ollama", func() bool {
				_, err := os.Stat(filepath.Join(one.hold, "restore-dispatched-ollama"))
				return err == nil
			})
			if on {
				one.eventually("the engine serving again", h.engineRuns)
				one.eventually("the engine on its saved port", func() bool {
					now, failure := one.snapshot("ollama")
					return failure == "" && now.Running && now.EffectiveServerPort == now.Settings.ServerPort &&
						now.EffectiveProxyPort != now.EffectiveServerPort
				})
			} else {
				// The marker above acknowledges dispatch, not handling. Observe
				// through the async restore window before stopping the broker.
				deadline := time.Now().Add(5 * time.Second)
				for {
					if h.engineRuns() {
						t.Fatal("an engine that was saved off started")
					}
					if !time.Now().Before(deadline) {
						break
					}
					time.Sleep(50 * time.Millisecond)
				}
			}
			if h.desired("ollama") != on {
				t.Fatal("the saved choice changed")
			}

			// The way around the broken journal ends with that broker.
			one.stop()
			one.eventually("the end of the engine", func() bool { return !h.engineRuns() })
			if h.hasSavedProxyPort() {
				t.Fatal("the proxy saved the port it was given for one session")
			}
			one = h.start("one-later")
			one.configured()
			one.eventually("the usual ports", func() bool {
				now, failure := one.snapshot("ollama")
				return failure == "" && now.Running == on && now.Settings.ServerPort == before.Settings.ServerPort &&
					now.EffectiveServerPort == before.Settings.ServerPort && now.EffectiveProxyPort == 11434
			})
		})
	}
}

func TestCutoverUnsafeRecordAsksForTheFolderToBeFixed(t *testing.T) {
	h := newCutoverHome(t)
	b := h.start("unsafe-record")
	b.configured()
	record := filepath.Join(h.engineParent(), "engine-operation-ollama.json")
	if err := os.WriteFile(record, []byte("{}"), 0o644); err != nil || os.Chmod(record, 0o644) != nil {
		t.Fatal("write unsafe record fixture")
	}
	var status struct {
		Blocked bool   `json:"blocked"`
		Action  string `json:"recovery_action"`
	}
	b.ok("engine:status", map[string]string{"engine": "ollama"}, &status)
	if !status.Blocked || status.Action != "fix_folder" {
		t.Error("unsafe record did not ask for the folder to be fixed")
	}
}
