// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"nvpair-tui/rpc"
)

const inspectionRPC = "broker:inspect-engine-updates"
const inspectionChangedRPC = "broker:engine-updates-changed"
const inspectionSourceRPC = "broker:engine-updates-source"

func inspectionFixture(generation, revision int, instance, version string) string {
	return fmt.Sprintf(`{"generation":%d,"instanceId":%q,"revision":%d,"entries":[
		{"engine":"ollama","state":"unknown","reason":"no-proof","bundleVersion":%q},
		{"engine":"llamacpp","state":"blocked","reason":"archive-verification-required"},
		{"engine":"lmstudio","state":"blocked","reason":"guidance-only"},
		{"engine":"omlx","state":"blocked","reason":"vendor-managed"}]}`, generation, instance, revision, version)
}

const inspectionInstanceA = "e6f09cec-7aff-405a-8089-cc24b5e31a33"
const inspectionInstanceB = "5afa0b30-282b-40a8-abd0-50c33e730c99"

func newInspectionFixture(t *testing.T) (*Model, *enginesView, *rpc.Codec) {
	t.Helper()
	cli, srv := net.Pipe()
	if err := srv.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal("fixture deadline")
	}
	client := rpc.NewClient(cli, cli)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = client.Run(ctx) }()
	t.Cleanup(func() { cancel(); cli.Close(); srv.Close(); <-done })
	v := newEnginesView(client)
	m := New(client, nil, []View{newNodesView(client), v})
	m.connectionSetup, m.epoch, m.hydratedEpoch = true, "a", "a"
	return &m, v, rpc.NewCodec(srv)
}

func inspectionTurn(m *Model, msg tea.Msg) tea.Cmd {
	next, cmd := m.Update(msg)
	*m = next.(Model)
	return cmd
}

func inspectionTab(m *Model) tea.Cmd {
	return inspectionTurn(m, tea.KeyMsg{Type: tea.KeyTab})
}

func inspectionMounted(t *testing.T, m *Model, c *rpc.Codec, cmd tea.Cmd) tea.Cmd {
	t.Helper()
	if cmd == nil {
		t.Fatal("local Engines entry did not subscribe for inspection")
	}
	return inspectionTurn(m, engineRequest(t, cmd, c, "engine:subscribe", "{}", `{"subscribed":true}`))
}

func inspectionPush(v *enginesView, method, input string) tea.Cmd {
	return v.Update(NotificationMsg{&rpc.Message{Method: method, Params: json.RawMessage(input)}})
}

func requireInspection(t *testing.T, v *enginesView, want string) {
	t.Helper()
	if !strings.Contains(v.View(), want) {
		t.Errorf("missing inspection label %q", want)
	}
}

func rejectInspection(t *testing.T, v *enginesView, unwanted string) {
	t.Helper()
	if strings.Contains(v.View(), unwanted) {
		t.Errorf("unexpected inspection label %q", unwanted)
	}
}

func TestInspectionLocalU(t *testing.T) {
	for _, engine := range []string{"", "external", "ollama", "llamacpp"} {
		t.Run(engine, func(t *testing.T) {
			m, v, c := newInspectionFixture(t)
			if engine != "" {
				managed := engine != "external"
				v.merge(engineStatus{Engine: engine, Capabilities: engineCapabilities{Install: managed, Uninstall: managed}})
			}
			if mount := inspectionTab(m); mount != nil {
				first := inspectionMounted(t, m, c, mount)
				inspectionTurn(m, engineRequest(t, first, c, inspectionRPC, "{}", `null`))
				requireInspection(t, v, "Inspection unavailable")
			}
			cmd := inspectionTurn(m, engineKey("U"))
			if cmd == nil || v.CapturingInput() {
				t.Fatal("U did not issue an immediate read-only inspection")
			}
			if inspectionTurn(m, engineKey("U")) != nil {
				t.Fatal("overlapping refresh was not coalesced")
			}
			result := engineRequest(t, cmd, c, inspectionRPC, "{}", inspectionFixture(1, 1, inspectionInstanceA, "v0.40.15"))
			if next := inspectionTurn(m, result); next != nil || inspectionTurn(m, engineKey("y")) != nil {
				t.Fatal("unexpected action after inspection")
			}
			requireInspection(t, v, "Last checked")
			for _, label := range []string{"v0.40.15", "archive-verification-required", "guidance-only", "vendor-managed"} {
				requireInspection(t, v, label)
			}
			v.target = "peer-uuid"
			if inspectionTurn(m, engineKey("U")) != nil || v.CapturingInput() {
				t.Fatal("peer U prompted or issued a request")
			}
			rejectInspection(t, v, "Last checked")
		})
	}
}

func TestInspectionSubscriptionFailureRequiresReopeningEngines(t *testing.T) {
	m, v, c := newInspectionFixture(t)
	mount := inspectionTab(m)
	if mount == nil {
		t.Fatal("local Engines entry did not attempt a subscription")
	}
	if inspectionTurn(m, engineRequest(t, mount, c, "engine:subscribe", "{}", `{"subscribed":false}`)) != nil {
		t.Fatal("failed subscription triggered an inspection read")
	}
	requireInspection(t, v, "reopen Engines to retry the subscription")
	rejectInspection(t, v, "press U to retry")
	if inspectionTurn(m, engineKey("U")) != nil {
		t.Fatal("U bypassed the failed subscription")
	}
	if inspectionTab(m) != nil {
		t.Fatal("leaving Engines triggered inspection work")
	}
	read := inspectionMounted(t, m, c, inspectionTab(m))
	inspectionTurn(m, engineRequest(t, read, c, inspectionRPC, "{}", `null`))
	requireInspection(t, v, "press U to retry")
	if retry := inspectionTurn(m, engineKey("U")); retry == nil {
		t.Fatal("U did not retry inspection after a successful subscription")
	} else {
		inspectionTurn(m, engineRequest(t, retry, c, inspectionRPC, "{}", inspectionFixture(1, 1, inspectionInstanceA, "v0.40.15")))
	}
	requireInspection(t, v, "v0.40.15")
}

func TestInspectionBufferedSnapshots(t *testing.T) {
	m, v, c := newInspectionFixture(t)
	read := inspectionMounted(t, m, c, inspectionTab(m))
	for _, revision := range []int{3, 2} {
		if inspectionPush(v, inspectionChangedRPC, inspectionFixture(1, revision, inspectionInstanceA, fmt.Sprintf("v0.0.%d", revision))) != nil {
			t.Fatal("push triggered a redundant read")
		}
	}
	rejectInspection(t, v, "v0.0.3")
	inspectionTurn(m, engineRequest(t, read, c, inspectionRPC, "{}", inspectionFixture(1, 1, inspectionInstanceA, "v0.0.1")))
	requireInspection(t, v, "v0.0.3")
	for _, p := range []struct{ method, wire string }{
		{inspectionChangedRPC, inspectionFixture(1, 3, inspectionInstanceA, "v9.9.9")},
		{inspectionChangedRPC, inspectionFixture(1, 4, inspectionInstanceB, "v9.9.9")},
		{"engine:updates-changed", inspectionFixture(1, 4, inspectionInstanceA, "v9.9.9")},
	} {
		if inspectionPush(v, p.method, p.wire) != nil {
			t.Fatal("unrelated push triggered a read")
		}
	}
	rejectInspection(t, v, "v9.9.9")
	if inspectionPush(v, inspectionChangedRPC, inspectionFixture(1, 4, inspectionInstanceA, "v0.0.4")) != nil {
		t.Fatal("matching push triggered a read")
	}
	requireInspection(t, v, "v0.0.4")
}

func TestInspectionSourceRetryAndRemount(t *testing.T) {
	m, v, c := newInspectionFixture(t)
	read := inspectionMounted(t, m, c, inspectionTab(m))
	old := engineRequest(t, read, c, inspectionRPC, "{}", inspectionFixture(1, 99, inspectionInstanceA, "v1.0.0"))
	if inspectionPush(v, inspectionSourceRPC, `{"generation":2,"ready":false}`) != nil {
		t.Fatal("retired source triggered a read")
	}
	requireInspection(t, v, "Inspection unavailable")
	inspectionTurn(m, old)
	rejectInspection(t, v, "v1.0.0")
	retry := engineRequest(t, inspectionTurn(m, engineKey("U")), c, inspectionRPC, "{}", inspectionFixture(3, 1, inspectionInstanceA, "v2.0.0"))
	ready := `{"generation":3,"ready":true}`
	fresh := inspectionPush(v, inspectionSourceRPC, ready)
	if inspectionPush(v, inspectionSourceRPC, ready) != nil {
		t.Fatal("duplicate activation triggered a read")
	}
	if inspectionPush(v, inspectionChangedRPC, inspectionFixture(3, 4, inspectionInstanceA, "v2.0.4")) != nil {
		t.Fatal("push between activation and retry reply triggered a read")
	}
	rejectInspection(t, v, "v2.0.4")
	if next := inspectionTurn(m, retry); fresh == nil {
		fresh = next
	} else if next != nil {
		t.Fatal("activation and fenced retry both hydrated")
	}
	rejectInspection(t, v, "v2.0.0")
	inspectionTurn(m, engineRequest(t, fresh, c, inspectionRPC, "{}", inspectionFixture(3, 2, inspectionInstanceA, "v2.0.1")))
	requireInspection(t, v, "v2.0.4")
	pending := engineRequest(t, inspectionTurn(m, engineKey("U")), c, inspectionRPC, "{}", inspectionFixture(3, 3, inspectionInstanceA, "v2.0.2"))
	if inspectionTab(m) != nil || inspectionPush(v, inspectionSourceRPC, `{"generation":4,"ready":true}`) != nil {
		t.Fatal("hidden tab shared an inspection read")
	}
	newRead := inspectionMounted(t, m, c, inspectionTab(m))
	inspectionTurn(m, pending)
	rejectInspection(t, v, "v2.0.2")
	inspectionTurn(m, engineRequest(t, newRead, c, inspectionRPC, "{}", inspectionFixture(4, 1, inspectionInstanceB, "v3.0.0")))
	requireInspection(t, v, "v3.0.0")
}

func TestInspectionRetryResponseBeforeReadyFence(t *testing.T) {
	m, v, c := newInspectionFixture(t)
	read := inspectionMounted(t, m, c, inspectionTab(m))
	inspectionTurn(m, engineRequest(t, read, c, inspectionRPC, "{}", inspectionFixture(1, 1, inspectionInstanceA, "v1.0.0")))
	if inspectionPush(v, inspectionSourceRPC, `{"generation":2,"ready":false}`) != nil {
		t.Fatal("retired source triggered a read")
	}
	retry := engineRequest(t, inspectionTurn(m, engineKey("U")), c, inspectionRPC, "{}", inspectionFixture(3, 1, inspectionInstanceB, "v2.0.0"))
	if inspectionTurn(m, retry) != nil {
		t.Fatal("retry response triggered a read before the ready fence")
	}
	rejectInspection(t, v, "v2.0.0")
	ready := `{"generation":3,"ready":true}`
	fresh := inspectionPush(v, inspectionSourceRPC, ready)
	if fresh == nil || inspectionPush(v, inspectionSourceRPC, ready) != nil {
		t.Fatal("activation did not hydrate exactly once")
	}
	if inspectionTurn(m, engineRequest(t, fresh, c, inspectionRPC, "{}", inspectionFixture(3, 2, inspectionInstanceB, "v2.0.1"))) != nil {
		t.Fatal("hydration triggered another read")
	}
	requireInspection(t, v, "v2.0.1")
}

func TestInspectionLabelsRecordedBuild(t *testing.T) {
	m, v, c := newInspectionFixture(t)
	read := inspectionMounted(t, m, c, inspectionTab(m))
	fixture := strings.Replace(inspectionFixture(1, 1, inspectionInstanceA, "v2.0.0"),
		`"state":"unknown","reason":"no-proof"`, `"state":"available","reason":"reviewed-newer","installedVersion":"v1.0.0"`, 1)
	inspectionTurn(m, engineRequest(t, read, c, inspectionRPC, "{}", fixture))
	requireInspection(t, v, "recorded v1.0.0")
}

func TestInspectionUnsupportedAndMalformed(t *testing.T) {
	m, v, c := newInspectionFixture(t)
	read := inspectionMounted(t, m, c, inspectionTab(m))
	inspectionTurn(m, engineRequest(t, read, c, inspectionRPC, "{}", inspectionFixture(1, 1, inspectionInstanceA, "v0.40.15")))
	valid := inspectionFixture(1, 2, inspectionInstanceA, "v0.40.15")
	for _, invalid := range []string{
		`{}`,
		strings.Replace(valid, `"generation":1,`, "", 1), // valid worker fields are not a broker envelope
		strings.Replace(valid, `"generation":1`, `"generation":9007199254740992`, 1),
		strings.Replace(valid, "no-proof", "not-a-contract-reason", 1),
		strings.Replace(valid, `"v0.40.15"`, `"unapproved-label"`, 1),
		strings.Replace(valid, `"revision":2`, `"revision":3,"revision":2`, 1),
		strings.Replace(valid, `"bundleVersion":"v0.40.15"`, `"bundleVersion":null`, 1),
	} {
		retry := inspectionTurn(m, engineKey("U"))
		if inspectionTurn(m, engineRequest(t, retry, c, inspectionRPC, "{}", invalid)) != nil {
			t.Fatal("malformed response triggered a fallback")
		}
		requireInspection(t, v, "Inspection unavailable")
		rejectInspection(t, v, "v0.40.15")
	}
	retry := inspectionTurn(m, engineKey("U"))
	if retry == nil {
		t.Fatal("manual inspection not available")
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- retry() }()
	q, err := c.Read()
	if err != nil {
		t.Fatal("inspection fixture read")
	}
	assertFixtureRequest(t, q, inspectionRPC, "{}")
	if c.RespondError(q.ID, -32601, "fixture method missing") != nil {
		t.Fatal("inspection fixture response")
	}
	if inspectionTurn(m, <-done) != nil {
		t.Fatal("unsupported method triggered a fallback")
	}
	requireInspection(t, v, "Inspection unavailable")
}

func TestInspectionTargetAndEpochFenceLateReplies(t *testing.T) {
	m, v, c := newInspectionFixture(t)
	v.Update(discoverySnapshotMsg{nodes: []availableNode{{HostUUID: "peer-uuid", Trusted: true}}})
	read := inspectionMounted(t, m, c, inspectionTab(m))
	local := engineRequest(t, read, c, inspectionRPC, "{}", inspectionFixture(9, 9, inspectionInstanceA, "v9.0.0"))
	peerLoad := inspectionTurn(m, engineKey("n"))
	engineRequest(t, peerLoad, c, "engine:remote-get-installed", `{"node":"peer-uuid"}`, `{"engines":[]}`)
	if inspectionTurn(m, local) != nil || inspectionTurn(m, engineKey("U")) != nil {
		t.Fatal("peer selection allowed a local inspection action")
	}
	rejectInspection(t, v, "v9.0.0")
	back := inspectionBatch(t, inspectionTurn(m, engineKey("n")))
	engineRequest(t, back[0], c, "engine:get-installed", `null`, `{"engines":[]}`)
	read = inspectionMounted(t, m, c, back[1])
	local = engineRequest(t, read, c, inspectionRPC, "{}", inspectionFixture(9, 1, inspectionInstanceA, "v9.0.1"))
	// A still-pending general recovery burst must not prevent or replay the
	// independent, active inspection mount in the new epoch.
	m.recoveryActive = true
	epoch := "b"
	next := inspectionBatch(t, inspectionTurn(m, NotificationMsg{&rpc.Message{Epoch: &epoch, Method: "heartbeat"}}))
	read = inspectionMounted(t, m, c, next[1]) // next[0] is the parked notification read
	inspectionTurn(m, local)
	rejectInspection(t, v, "v9.0.1")
	inspectionTurn(m, engineRequest(t, read, c, inspectionRPC, "{}", inspectionFixture(1, 1, inspectionInstanceB, "v1.0.0")))
	requireInspection(t, v, "v1.0.0")
	inspectionTurn(m, DisconnectedMsg{})
	rejectInspection(t, v, "v1.0.0")
	requireInspection(t, v, "Inspection unavailable")
}

func inspectionBatch(t *testing.T, cmd tea.Cmd) tea.BatchMsg {
	t.Helper()
	if cmd == nil {
		t.Fatal("inspection lifecycle command missing")
	}
	batch, ok := cmd().(tea.BatchMsg)
	if !ok || len(batch) != 2 {
		t.Fatal("expected inspection command alongside ordinary model work")
	}
	return batch
}
