// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"nvpair-tui/rpc"

	tea "github.com/charmbracelet/bubbletea"
)

// Synthetic six-digit values only; failure messages never print the view.
const (
	outcomePinA = "246810"
	outcomePinB = "135791"
)

func inviteNotice(method, inviteID, state, reason string) NotificationMsg {
	params := map[string]string{"inviteId": inviteID, "state": state, "fromNodeName": "Sender"}
	if reason != "" {
		params["reason"] = reason
	}
	raw, _ := json.Marshal(params)
	return NotificationMsg{Msg: &rpc.Message{Method: method, Params: raw}}
}

var terminalInviteCases = []struct {
	method, state, reason, want string
}{
	{"cluster:invite-canceled", "canceled", "", "canceled"},
	{"cluster:invite-expired", "expired", "", "expired"},
	{"cluster:invite-declined", "declined", "", "declined"},
	{"cluster:invite-failed", "failed", "incorrect-pin", "incorrect PIN"},
	{"cluster:invite-failed", "failed", "", "failed"},
}

// inviteWire is local to these tests: unlike engineWire it starts no engine
// view, sets deadlines, and closes the in-memory transport before joining.
const inviteFixtureTimeout = 3 * time.Second

type inviteWire struct {
	client *rpc.Client
	server net.Conn
	codec  *rpc.Codec
	calls  []*inviteCall
}

type inviteCall struct {
	id   *json.RawMessage
	done chan struct{}
	msg  tea.Msg // written before closing done
}

// Closing the local end during cancellation is the same EOF as closing the
// peer end. This keeps an expected teardown out of Client.Run's error log.
type inviteFixtureReader struct{ net.Conn }

func (r inviteFixtureReader) Read(p []byte) (int, error) {
	n, err := r.Conn.Read(p)
	if err == io.ErrClosedPipe {
		err = io.EOF
	}
	return n, err
}

func newInviteWire(t *testing.T) *inviteWire {
	t.Helper()
	cli, srv := net.Pipe()
	w := &inviteWire{client: rpc.NewClient(inviteFixtureReader{cli}, cli), server: srv, codec: rpc.NewCodec(srv)}
	ctx, cancel := context.WithCancel(context.Background())
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		_ = w.client.Run(ctx)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		cancel()
		_ = cli.Close()
		ctx, stop := context.WithTimeout(context.Background(), inviteFixtureTimeout)
		defer stop()
		for _, call := range w.calls {
			select {
			case <-call.done:
			case <-ctx.Done():
				t.Error("fixture command cleanup")
			}
		}
		select {
		case <-joined:
		case <-ctx.Done():
			t.Error("fixture client cleanup")
		}
	})
	return w
}

func (w *inviteWire) start(t *testing.T, cmd tea.Cmd, method, params string) *inviteCall {
	t.Helper()
	if cmd == nil {
		t.Fatal("fixture command missing")
	}
	if w.server.SetReadDeadline(time.Now().Add(inviteFixtureTimeout)) != nil {
		t.Fatal("fixture request deadline")
	}
	call := &inviteCall{done: make(chan struct{})}
	w.calls = append(w.calls, call)
	go func() {
		defer close(call.done)
		call.msg = cmd()
	}()
	frame, err := w.codec.Read()
	if err != nil {
		t.Fatal("fixture request read")
	}
	assertFixtureRequest(t, frame, method, params)
	call.id = frame.ID
	return call
}

func (call *inviteCall) finish(t *testing.T) tea.Msg {
	t.Helper()
	timer := time.NewTimer(inviteFixtureTimeout)
	defer timer.Stop()
	select {
	case <-call.done:
		return call.msg
	case <-timer.C:
		t.Fatal("fixture command join")
		return nil
	}
}

func (w *inviteWire) respond(t *testing.T, call *inviteCall, result string) tea.Msg {
	t.Helper()
	return w.reply(t, call, rpc.Message{Result: json.RawMessage(result)})
}

func (w *inviteWire) reply(t *testing.T, call *inviteCall, frame rpc.Message) tea.Msg {
	t.Helper()
	frame.JSONRPC, frame.ID = "2.0", call.id
	if w.server.SetWriteDeadline(time.Now().Add(inviteFixtureTimeout)) != nil {
		t.Fatal("fixture response deadline")
	}
	if json.NewEncoder(w.server).Encode(frame) != nil {
		t.Fatal("fixture response write")
	}
	return call.finish(t)
}

func (w *inviteWire) request(t *testing.T, cmd tea.Cmd, method, params, result string) tea.Msg {
	t.Helper()
	return w.respond(t, w.start(t, cmd, method, params), result)
}

// outboundScreen drives one screen's real invite action and exact request.
type outboundScreen struct {
	name   string
	view   func(*rpc.Client) View
	start  func(View) tea.Cmd
	params string
}

var enterInviteKey = tea.KeyMsg{Type: tea.KeyEnter}

func (s outboundScreen) invite(t *testing.T, v View, w *inviteWire, result string) tea.Msg {
	t.Helper()
	return w.request(t, s.start(v), "cluster:invite-node", s.params, result)
}

func outboundScreens() []outboundScreen {
	return []outboundScreen{
		{
			name:   "cluster",
			view:   func(c *rpc.Client) View { return newClusterView(c) },
			params: `{"address":"peer.example"}`,
			start: func(v View) tea.Cmd {
				v.Update(engineKey("i"))
				v.Update(engineKey("peer.example"))
				return v.Update(enterInviteKey)
			},
		},
		{
			name: "nodes",
			view: func(c *rpc.Client) View {
				v := newNodesView(c)
				v.SetSize(120, 24)
				v.setNodes([]availableNode{{HostUUID: "peer-uuid", Name: "Peer", IPAddress: "192.0.2.10"}})
				return v
			},
			params: `{"address":"192.0.2.10","nodeId":"peer-uuid"}`,
			start:  func(v View) tea.Cmd { return v.Update(engineKey("i")) },
		},
		{
			name: "manual",
			view: func(c *rpc.Client) View {
				v := newManualView(c)
				v.SetSize(120, 24)
				v.setNodes([]manualNode{{ID: "manual:peer.example", Kind: "pair", Address: "peer.example"}})
				return v
			},
			params: `{"address":"peer.example"}`,
			start:  func(v View) tea.Cmd { return v.Update(engineKey("p")) },
		},
	}
}

func screenWire(t *testing.T, s outboundScreen) (View, *inviteWire) {
	t.Helper()
	w := newInviteWire(t)
	v := s.view(w.client)
	v.SetSize(120, 24)
	return v, w
}

func pendingResult(inviteID, pin string) string {
	return fmt.Sprintf(`{"inviteId":%q,"state":"pending","pin":%q}`, inviteID, pin)
}

// deliver applies a view message; the manual view follows an outcome with a
// list refresh command, which these tests do not need to run.
func deliver(v View, msg tea.Msg) { _ = v.Update(msg) }

func TestInviteResultFailureIsNotShownAsSuccess(t *testing.T) {
	for _, s := range outboundScreens() {
		for _, state := range []string{"failed", "canceled", "expired"} {
			t.Run(s.name+"/"+state, func(t *testing.T) {
				v, c := screenWire(t, s)
				deliver(v, s.invite(t, v, c, fmt.Sprintf(`{"inviteId":"inv-x","state":%q}`, state)))
				view := strings.ToLower(v.View())
				if strings.Contains(view, " ok") || strings.Contains(view, "sent") || strings.Contains(view, "pin") {
					t.Fatal("nonpending outcome shown as success or PIN")
				}
				if !strings.Contains(view, state) {
					t.Fatal("nonpending outcome not shown")
				}
			})
		}
	}
}

func TestOutboundPinClearsOnItsTerminalNotification(t *testing.T) {
	for _, s := range outboundScreens() {
		for _, tc := range terminalInviteCases {
			t.Run(s.name+"/"+tc.method+"/"+tc.want, func(t *testing.T) {
				v, c := screenWire(t, s)
				deliver(v, s.invite(t, v, c, pendingResult("inv-a", outcomePinA)))
				if !strings.Contains(v.View(), outcomePinA) {
					t.Fatal("FF-ASSERT: pending PIN not shown")
				}
				deliver(v, inviteNotice(tc.method, "inv-unrelated", tc.state, tc.reason))
				if !strings.Contains(v.View(), outcomePinA) {
					t.Fatal("FF-ASSERT: unrelated invitation cleared the PIN")
				}
				deliver(v, inviteNotice(tc.method, "inv-a", tc.state, tc.reason))
				if strings.Contains(v.View(), outcomePinA) {
					t.Fatal("FF-ASSERT: PIN persisted after its invitation ended")
				}
				if !strings.Contains(v.View(), tc.want) {
					t.Fatal("outbound terminal outcome not shown")
				}
				// A fresh invitation is permitted and shows its own PIN.
				deliver(v, s.invite(t, v, c, pendingResult("inv-b", outcomePinB)))
				if !strings.Contains(v.View(), outcomePinB) {
					t.Fatal("FF-ASSERT: fresh invitation PIN not shown")
				}
			})
		}
	}
}

func TestOldTerminalEventDoesNotClearNewerInvite(t *testing.T) {
	for _, s := range outboundScreens() {
		t.Run(s.name, func(t *testing.T) {
			v, c := screenWire(t, s)
			deliver(v, s.invite(t, v, c, pendingResult("inv-a", outcomePinA)))
			deliver(v, s.invite(t, v, c, pendingResult("inv-b", outcomePinB)))
			deliver(v, inviteNotice("cluster:invite-expired", "inv-a", "expired", ""))
			if !strings.Contains(v.View(), outcomePinB) {
				t.Fatal("FF-ASSERT: an older invitation's terminal event cleared the newer PIN")
			}
			deliver(v, inviteNotice("cluster:invite-declined", "inv-b", "declined", ""))
			if strings.Contains(v.View(), outcomePinB) || !strings.Contains(v.View(), "declined") {
				t.Fatal("FF-ASSERT: newer invitation's own terminal event not applied")
			}
		})
	}
}

// The invite-node response and a terminal notification travel on one ordered
// stream, so the notification can be delivered first. The late response must
// not resurrect a PIN for an invitation that already ended.
func TestTerminalNotificationBeforeInviteResult(t *testing.T) {
	for _, s := range outboundScreens() {
		t.Run(s.name, func(t *testing.T) {
			v, c := screenWire(t, s)
			result := s.invite(t, v, c, pendingResult("inv-a", outcomePinA))
			deliver(v, inviteNotice("cluster:invite-canceled", "inv-a", "canceled", ""))
			deliver(v, result)
			if strings.Contains(v.View(), outcomePinA) || !strings.Contains(v.View(), "canceled") {
				t.Fatal("FF-ASSERT: late result resurrected an ended invitation's PIN")
			}
		})
	}
}

// Every screen receives every RPC result. One screen's invite outcome must not
// be shown on another screen.
func TestInviteResultsStayOnTheirOwnScreen(t *testing.T) {
	screens := outboundScreens()
	for _, origin := range screens {
		t.Run(origin.name, func(t *testing.T) {
			v, c := screenWire(t, origin)
			result := origin.invite(t, v, c, pendingResult("inv-a", outcomePinA))
			for _, other := range screens {
				if other.name == origin.name {
					continue
				}
				ov, _ := screenWire(t, other)
				before := ov.View()
				deliver(ov, result)
				if strings.Contains(ov.View(), outcomePinA) || ov.View() != before {
					t.Fatal("invite result changed another screen")
				}
			}
		})
	}
}

func TestInboundPromptClearsOnlyForItsInvitation(t *testing.T) {
	for _, tc := range terminalInviteCases {
		t.Run(tc.method+"/"+tc.want, func(t *testing.T) {
			v := newClusterView(nil)
			v.SetSize(120, 24)
			deliver(v, inviteNotice("cluster:invite-received", "inv-in", "pending", ""))
			if v.pending == nil {
				t.Fatal("FF-ASSERT: inbound invitation not shown")
			}
			v.Update(engineKey("a"))
			if v.mode != clusterInputPin {
				t.Fatal("FF-ASSERT: accept did not open PIN entry")
			}
			deliver(v, inviteNotice(tc.method, "inv-other", tc.state, tc.reason))
			if v.pending == nil || v.pending.InviteID != "inv-in" || v.mode != clusterInputPin {
				t.Fatal("FF-ASSERT: unrelated invitation cleared the inbound prompt")
			}
			deliver(v, inviteNotice(tc.method, "inv-in", tc.state, tc.reason))
			if v.pending != nil || v.mode != clusterInputNone || strings.Contains(v.View(), "press a to accept") {
				t.Fatal("FF-ASSERT: ended inbound invitation still prompts")
			}
			if !strings.Contains(v.View(), tc.want) {
				t.Fatal("inbound terminal outcome not shown")
			}
			deliver(v, inviteNotice("cluster:invite-received", "inv-next", "pending", ""))
			if v.pending == nil || v.pending.InviteID != "inv-next" {
				t.Fatal("FF-ASSERT: a fresh inbound invitation was not shown")
			}
		})
	}
}

// An older invitation's terminal event must not dismiss a newer inbound one.
func TestOldInboundEventKeepsNewerPrompt(t *testing.T) {
	v := newClusterView(nil)
	deliver(v, inviteNotice("cluster:invite-received", "inv-old", "pending", ""))
	deliver(v, inviteNotice("cluster:invite-received", "inv-new", "pending", ""))
	deliver(v, inviteNotice("cluster:invite-canceled", "inv-old", "canceled", ""))
	if v.pending == nil || v.pending.InviteID != "inv-new" || !strings.Contains(v.View(), "press a to accept") {
		t.Fatal("FF-ASSERT: older event dismissed the newer inbound invitation")
	}
}

func TestRespondToInviteConsumesResultState(t *testing.T) {
	cases := []struct {
		name, key, pin, params, result string
		success                        bool
		want                           string
	}{
		{"accept paired", "a", "123456", `{"inviteId":"inv-in","accept":true,"pin":"123456"}`, `{"inviteId":"inv-in","state":"paired"}`, true, "accept invite ok"},
		{"accept incorrect pin", "a", "123456", `{"inviteId":"inv-in","accept":true,"pin":"123456"}`, `{"inviteId":"inv-in","state":"failed","reason":"incorrect-pin"}`, false, "incorrect PIN"},
		{"accept failed", "a", "123456", `{"inviteId":"inv-in","accept":true,"pin":"123456"}`, `{"inviteId":"inv-in","state":"failed"}`, false, "failed"},
		{"accept rejected", "a", "123456", `{"inviteId":"inv-in","accept":true,"pin":"123456"}`, `{"inviteId":"inv-in","state":"rejected"}`, false, "rejected"},
		{"decline declined", "d", "", `{"inviteId":"inv-in","accept":false}`, `{"inviteId":"inv-in","state":"declined"}`, true, "decline invite ok"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newInviteWire(t)
			v := newClusterView(w.client)
			v.SetSize(120, 24)
			deliver(v, inviteNotice("cluster:invite-received", "inv-in", "pending", ""))
			var cmd tea.Cmd
			if tc.key == "a" {
				v.Update(engineKey("a"))
				v.Update(engineKey(tc.pin))
				cmd = v.Update(enterInviteKey)
			} else {
				cmd = v.Update(engineKey("d"))
			}
			deliver(v, w.request(t, cmd, "cluster:respond-to-invite", tc.params, tc.result))
			view := v.View()
			if tc.success != strings.Contains(view, " ok") {
				t.Fatal("respond success classification")
			}
			if !strings.Contains(view, tc.want) {
				t.Fatal("respond outcome not shown")
			}
		})
	}
}
