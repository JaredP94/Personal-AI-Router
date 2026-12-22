// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tests

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"nvpair-shared/appdir"
	"nvpair-shared/engineinspection"
	"nvpair-shared/jsonrpc"
)

const (
	inspectPublic   = "broker:inspect-engine-updates"
	inspectWorker   = "engine:inspect-updates"
	inspectEvent    = "broker:engine-updates-changed"
	inspectRawEvent = "engine:updates-changed"
	inspectSource   = "broker:engine-updates-source"
)

type inspectionFixture struct {
	home, cluster, scanner, manager, managerShim, install string
}

func requireInspectionGuest(t *testing.T) {
	t.Helper()
	if os.Getenv("PAIR_INSPECTION_GUEST") != "1" || runtime.GOOS != "linux" || runtime.GOARCH != "arm64" {
		t.Skip("requires the isolated Linux arm64 inspection runner")
	}
}

// Paths come only from TestMain, aliases of those binaries, or explicitly
// trusted old-version fixtures supplied by the isolated test runner.
func requireInspectionBinary(t *testing.T, binary string) {
	t.Helper()
	if !filepath.IsAbs(binary) {
		t.Fatal("inspection fixture binary requires an absolute path")
	}
	info, err := os.Stat(binary)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		t.Fatal("inspection fixture binary is not an executable file")
	}
}

func newInspectionFixture(t *testing.T, manager string) inspectionFixture {
	t.Helper()
	requireInspectionBinary(t, manager)
	root := t.TempDir()
	f := inspectionFixture{
		home: t.TempDir(), cluster: filepath.Join(root, "test's $cluster"), manager: manager,
		scanner: filepath.Join(root, "scanner"), managerShim: filepath.Join(root, "manager"),
	}
	if err := os.Mkdir(f.cluster, 0700); err != nil {
		t.Fatal("create isolated cluster directory")
	}
	// Resolve the same app data layout as the children, without inheriting any
	// vendor state or changing the launch helpers' isolated-home overrides.
	t.Setenv("XDG_CONFIG_HOME", f.home)
	var err error
	f.install, err = appdir.Path("engine-bin", "ollama")
	if err != nil {
		t.Fatal("resolve isolated install fixture")
	}
	const managerShim = `#!/bin/sh
exec "$PAIR_INSPECTION_FIXTURE_MANAGER" --http-port=0 --control-port=0 --loaded-poll-interval=0 --cluster-dir "$PAIR_INSPECTION_FIXTURE_CLUSTER"
`
	if os.WriteFile(f.scanner, []byte("#!/bin/sh\nwhile IFS= read -r line; do :; done\n"), 0700) != nil ||
		os.WriteFile(f.managerShim, []byte(managerShim), 0700) != nil {
		t.Fatal("create isolated worker shims")
	}
	return f
}

func (f inspectionFixture) start(t *testing.T, broker string, check func(jsonrpc.Message)) *protocolV2Broker {
	t.Helper()
	requireInspectionBinary(t, broker)
	cmd := testCommandInDir(t, f.home, broker, "--scanner-path", f.scanner, "--engine-manager-path", f.managerShim, "--cluster-dir", f.cluster)
	addTestEnv(t, cmd, "TMPDIR="+t.TempDir(),
		"PAIR_INSPECTION_FIXTURE_MANAGER="+f.manager, "PAIR_INSPECTION_FIXTURE_CLUSTER="+f.cluster)
	return startProtocolV2BrokerWithCommand(t, cmd, check)
}

func inspectionRequest(t *testing.T, p *protocolV2Broker, method string, params string) jsonrpc.Message {
	t.Helper()
	p.send(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":"request","method":%q,"params":%s}`, method, params))
	return p.until(t, inspectionReply)
}

func inspectionReply(msg jsonrpc.Message) bool {
	return msg.Method == "" && msg.ID != nil && string(*msg.ID) == `"request"`
}

func subscribeInspection(t *testing.T, p *protocolV2Broker) {
	t.Helper()
	msg := inspectionRequest(t, p, "engine:subscribe", `{}`)
	var ack struct{ Subscribed bool }
	if msg.Error != nil || json.Unmarshal(msg.Result, &ack) != nil || !ack.Subscribed {
		t.Fatal("engine subscription failed")
	}
}

func expectInspectionError(t *testing.T, msg jsonrpc.Message, code int) {
	t.Helper()
	if msg.Error == nil || msg.Error.Code != code || len(msg.Result) != 0 {
		t.Fatalf("expected RPC error %d without result", code)
	}
}

type inspectionSourceFrame struct {
	Generation uint64 `json:"generation"`
	Ready      bool   `json:"ready"`
}

func decodeInspection(t *testing.T, raw json.RawMessage, brokerOwned bool) (uint64, engineinspection.Snapshot) {
	t.Helper()
	fields := engineinspection.DecodeObject(raw)
	var g uint64
	if brokerOwned {
		if len(fields) != 4 || json.Unmarshal(fields["generation"], &g) != nil || g == 0 || g > engineinspection.MaxInteger {
			t.Fatal("invalid broker inspection generation or envelope")
		}
		delete(fields, "generation")
	}
	s := engineinspection.DecodeSnapshotFields(fields)
	if len(fields) != 3 || s == nil {
		t.Fatal("invalid typed inspection snapshot")
	}
	return g, *s
}

func readInspection(t *testing.T, p *protocolV2Broker) (uint64, engineinspection.Snapshot) {
	t.Helper()
	// The worker can activate just after app:ready. A bounded test-only retry
	// tolerates this startup ordering; it must not mask method-not-found (red).
	deadline := time.Now().Add(5 * time.Second)
	for {
		msg := inspectionRequest(t, p, inspectPublic, `{}`)
		if msg.Error == nil {
			return decodeInspection(t, msg.Result, true)
		}
		if msg.Error.Code != -32000 || time.Now().After(deadline) {
			t.Fatalf("inspection request failed with code %d", msg.Error.Code)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func assertOllamaInspection(t *testing.T, s engineinspection.Snapshot, state, reason string) {
	t.Helper()
	want := engineinspection.Entry{Engine: "ollama", State: state, Reason: reason, BundleVersion: "v0.40.15"}
	if s.Entries[0] != want {
		t.Fatal("Ollama inspection differs from the isolated fixture")
	}
	for _, entry := range s.Entries {
		if entry.State == "available" || entry.InstalledVersion != "" {
			t.Fatal("empty fixture unexpectedly offers an update or claims an installed build")
		}
	}
}

func (f inspectionFixture) assertNoEngineState(t *testing.T) {
	t.Helper()
	engineBin := filepath.Dir(f.install)
	for _, path := range []string{filepath.Join(engineBin, "engine-state.json"), filepath.Join(filepath.Dir(engineBin), "engines")} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("inspection persisted engine state or manifest overrides")
		}
	}
}

func (f inspectionFixture) assertAbsent(t *testing.T) {
	t.Helper()
	f.assertNoEngineState(t)
	if _, err := os.Lstat(filepath.Dir(f.install)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("inspection created a managed engine tree")
	}
}

func (f inspectionFixture) makePartialTree(t *testing.T) os.FileInfo {
	t.Helper()
	if os.MkdirAll(f.install, 0700) != nil {
		t.Fatal("create empty synthetic engine directory")
	}
	created, err := os.Lstat(f.install)
	if err != nil {
		t.Fatal("stat synthetic engine directory")
	}
	return created
}

func (f inspectionFixture) assertPartialTree(t *testing.T, created os.FileInfo) {
	t.Helper()
	f.assertNoEngineState(t)
	parent, err := os.ReadDir(filepath.Dir(f.install))
	if err != nil || len(parent) != 1 || parent[0].Name() != "ollama" || !parent[0].IsDir() {
		t.Fatal("inspection changed the managed engine tree")
	}
	current, err := parent[0].Info()
	if err != nil || !os.SameFile(created, current) || created.Mode() != current.Mode() || !created.ModTime().Equal(current.ModTime()) {
		t.Fatal("inspection replaced or changed the synthetic engine directory")
	}
	children, err := os.ReadDir(f.install)
	if err != nil || len(children) != 0 {
		t.Fatal("inspection removed or populated the synthetic directory")
	}
}

func expectNoWorkerInspectionFrame(t *testing.T) func(jsonrpc.Message) {
	t.Helper()
	return func(msg jsonrpc.Message) {
		if msg.Method == inspectRawEvent || msg.Method == inspectWorker {
			t.Fatal("new broker leaked a worker inspection frame")
		}
	}
}

func restartInspectionSource(t *testing.T, p *protocolV2Broker, generation uint64) uint64 {
	t.Helper()
	p.send(t, `{"jsonrpc":"2.0","id":"request","method":"workers:restart","params":{"name":"engine-manager"}}`)
	var retired, activated uint64
	var acknowledged bool
	p.until(t, func(msg jsonrpc.Message) bool {
		if inspectionReply(msg) {
			if msg.Error != nil {
				t.Fatal("synthetic worker restart failed")
			}
			acknowledged = true
		}
		if msg.IsNotification() && msg.Method == inspectSource {
			var source inspectionSourceFrame
			if json.Unmarshal(msg.Params, &source) != nil || source.Generation <= generation || source.Generation > engineinspection.MaxInteger {
				t.Fatal("invalid inspection source transition")
			}
			switch {
			case source.Ready && generation == 0 && retired == 0:
				// In the mixed-worker case a late initial activation can
				// arrive before retirement; it isn't the replacement.
				generation = source.Generation
			case !source.Ready && retired == 0:
				retired = source.Generation
			case source.Ready && retired != 0 && source.Generation > retired && activated == 0:
				activated = source.Generation
			default:
				t.Fatal("inspection source did not retire before replacement became ready")
			}
		}
		return acknowledged && activated != 0
	})
	return activated
}

// Exercise noncanonical test-built binary paths, including characters that
// would be misinterpreted if the manager shim interpolated them as shell code.
func inspectionBinaryAlias(t *testing.T, binary, name string) string {
	t.Helper()
	alias := filepath.Join(t.TempDir(), "test's $fixtures "+name)
	if err := os.Symlink(binary, alias); err != nil {
		t.Fatal("create isolated binary alias")
	}
	return alias
}

// Removing the broker-owned method, dropping subscribed events, or accepting
// worker identity across a source/connection replacement breaks this proof.
func testEngineInspectionLifecycle(t *testing.T) {
	broker := inspectionBinaryAlias(t, brokerBin, "broker")
	manager := inspectionBinaryAlias(t, engineMgrBin, "manager")
	f := newInspectionFixture(t, manager)
	var subscribed bool
	check := expectNoWorkerInspectionFrame(t)
	p := f.start(t, broker, func(msg jsonrpc.Message) {
		check(msg)
		if !subscribed && (msg.Method == inspectEvent || msg.Method == inspectSource) {
			t.Fatal("broker sent an inspection event before subscription")
		}
	})
	subscribed = true
	subscribeInspection(t, p)
	gen, first := readInspection(t, p)
	assertOllamaInspection(t, first, "not-installed", "absent")
	f.assertAbsent(t)
	expectInspectionError(t, inspectionRequest(t, p, inspectWorker, `{}`), -32601)
	expectInspectionError(t, inspectionRequest(t, p, inspectRawEvent, `{}`), -32601)
	expectInspectionError(t, inspectionRequest(t, p, inspectPublic, `{"engine":"ollama"}`), -32602)

	created := f.makePartialTree(t)
	p.send(t, `{"jsonrpc":"2.0","id":"request","method":"broker:inspect-engine-updates","params":{}}`)
	var result, event *engineinspection.Snapshot
	p.until(t, func(msg jsonrpc.Message) bool {
		if inspectionReply(msg) || (msg.IsNotification() && msg.Method == inspectEvent) {
			var raw json.RawMessage
			if inspectionReply(msg) {
				if msg.Error != nil {
					t.Fatal("changed inspection read failed")
				}
				raw = msg.Result
			} else {
				raw = msg.Params
			}
			g, s := decodeInspection(t, raw, true)
			if g != gen || s.InstanceID != first.InstanceID || s.Revision <= first.Revision {
				t.Fatal("inspection change lost worker identity or revision order")
			}
			if inspectionReply(msg) {
				result = &s
			} else {
				event = &s
			}
		}
		return result != nil && event != nil
	})
	if *result != *event {
		t.Fatal("inspection response and event disagree on the full snapshot")
	}
	assertOllamaInspection(t, *result, "blocked", "unsafe")
	f.assertPartialTree(t, created)

	newGen := restartInspectionSource(t, p, gen)
	gotGen, replacement := readInspection(t, p)
	if gotGen != newGen || replacement.InstanceID == first.InstanceID {
		t.Fatal("inspection failed to establish the replacement worker")
	}
	assertOllamaInspection(t, replacement, "blocked", "unsafe")

	p.stdin.Close()
	p.waitExit(t)
	q := f.start(t, broker, check)
	if q.epoch == p.epoch {
		t.Fatal("new connection did not have a new relay epoch")
	}
	subscribeInspection(t, q)
	_, reconnected := readInspection(t, q)
	if reconnected.InstanceID == replacement.InstanceID {
		t.Fatal("new connection reused the previous worker's identity")
	}
	assertOllamaInspection(t, reconnected, "blocked", "unsafe")
	f.assertPartialTree(t, created)
	q.stdin.Close()
	q.waitExit(t)
}

func TestEngineInspection(t *testing.T) {
	requireInspectionGuest(t)
	if !t.Run("lifecycle", testEngineInspectionLifecycle) {
		return // The baseline negative control fails here, before mixed-version cases.
	}
	if old := os.Getenv("PAIR_INSPECTION_OLD_BROKER"); old != "" {
		t.Run("old_broker_new_worker", func(t *testing.T) {
			f := newInspectionFixture(t, engineMgrBin)
			p := f.start(t, old, func(msg jsonrpc.Message) {
				if msg.Method == inspectEvent || msg.Method == inspectSource {
					t.Fatal("old broker unexpectedly produced broker-owned inspection")
				}
			})
			subscribeInspection(t, p)
			expectInspectionError(t, inspectionRequest(t, p, inspectPublic, `{}`), -32601)
			// Only this baseline test uses the old wildcard route. Its result
			// and event lack the generation required of broker-owned data.
			msg := inspectionRequest(t, p, inspectWorker, `{}`)
			if msg.Error != nil {
				t.Fatal("old wildcard route did not reach the new worker")
			}
			_, first := decodeInspection(t, msg.Result, false)
			assertOllamaInspection(t, first, "not-installed", "absent")
			f.assertAbsent(t)
			created := f.makePartialTree(t)
			p.send(t, `{"jsonrpc":"2.0","id":"request","method":"engine:inspect-updates","params":{}}`)
			var changed bool
			var checked bool
			p.until(t, func(msg jsonrpc.Message) bool {
				if msg.IsNotification() && msg.Method == inspectRawEvent {
					_, s := decodeInspection(t, msg.Params, false)
					assertOllamaInspection(t, s, "blocked", "unsafe")
					changed = s.InstanceID == first.InstanceID && s.Revision > first.Revision
				}
				if inspectionReply(msg) {
					if msg.Error != nil {
						t.Fatal("old wildcard re-inspection failed")
					}
					checked = true
				}
				return changed && checked
			})
			f.assertPartialTree(t, created)
		})
	}
	if old := os.Getenv("PAIR_INSPECTION_OLD_MANAGER"); old != "" {
		t.Run("new_broker_old_worker", func(t *testing.T) {
			f := newInspectionFixture(t, old)
			p := f.start(t, brokerBin, expectNoWorkerInspectionFrame(t))
			subscribeInspection(t, p)
			// The new broker's raw worker namespace is not a fallback. Wait
			// for a newly activated source to rule out a startup-only failure.
			restartInspectionSource(t, p, 0)
			expectInspectionError(t, inspectionRequest(t, p, inspectPublic, `{}`), -32000)
			expectInspectionError(t, inspectionRequest(t, p, inspectWorker, `{}`), -32601)
			f.assertAbsent(t)
		})
	}
}
