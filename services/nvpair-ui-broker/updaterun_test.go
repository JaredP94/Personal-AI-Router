// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"nvpair-shared/noderec"
)

type runAsk struct {
	node, requestID, version string
	at                       time.Duration
	budget                   time.Duration
}

type runHarness struct {
	t     *testing.T
	b     *Broker
	out   *syncBuffer
	start time.Time

	mu       sync.Mutex
	nodes    map[string]updateNode
	unpaired map[string]bool
	asks     []runAsk
	// answer is the reply to the n-th question (from 1) to node.
	answer func(ctx context.Context, node string, n int) (noderec.AppUpdateAnswer, error)
}

func runInBubble(t *testing.T, test func(*testing.T, *runHarness)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		h := &runHarness{t: t, out: &syncBuffer{}, start: time.Now(), nodes: map[string]updateNode{
			"peer-a":     {name: "Alpha", reachable: true, app: record("1.4.0", "", "", "")},
			"peer-b":     {name: "Bravo", reachable: true, app: record("1.4.0", "", "", "")},
			"local-node": {name: "Aardvark", reachable: true, app: record("1.4.0", "", "", "")},
		}}
		h.answer = func(context.Context, string, int) (noderec.AppUpdateAnswer, error) {
			return noderec.NewAppUpdateAnswer(true, ""), nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		h.b = &Broker{nodeID: "local-node", codec: NewCodec(writeOnlyReadWriter{h.out})}
		h.b.updateRuns.ctx = ctx
		h.b.updateRuns.lookup = h.lookup
		h.b.updateRuns.ask = h.ask
		h.b.updateRuns.paired = h.paired
		t.Cleanup(func() {
			cancel()
			h.b.updateRuns.wg.Wait()
			_ = h.b.codec.Close()
		})
		test(t, h)
	})
}

func record(version, step, requestID, reason string) *noderec.AppInfo {
	return &noderec.AppInfo{Version: version, UpdateStep: step, RequestID: requestID, StepReason: reason}
}

func (h *runHarness) lookup(nodeID string) updateNode {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.nodes[nodeID]
}

func (h *runHarness) paired(nodeID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.unpaired[nodeID]
}

func (h *runHarness) unpair(nodeID string) {
	h.mu.Lock()
	if h.unpaired == nil {
		h.unpaired = map[string]bool{}
	}
	h.unpaired[nodeID] = true
	h.mu.Unlock()
	h.b.updateRuns.signal()
	synctest.Wait()
}

func (h *runHarness) ask(ctx context.Context, nodeID, requestID, version string) (noderec.AppUpdateAnswer, error) {
	h.mu.Lock()
	asked := runAsk{node: nodeID, requestID: requestID, version: version, at: time.Since(h.start)}
	if deadline, ok := ctx.Deadline(); ok {
		asked.budget = time.Until(deadline)
	}
	h.asks = append(h.asks, asked)
	n := 0
	for _, a := range h.asks {
		if a.node == nodeID && a.requestID == requestID {
			n++
		}
	}
	answer := h.answer
	h.mu.Unlock()
	return answer(ctx, nodeID, n)
}

func (h *runHarness) asked() []runAsk {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.asks)
}

func (h *runHarness) askedNodes() string {
	var out []string
	for _, a := range h.asked() {
		out = append(out, a.node)
	}
	return strings.Join(out, " ")
}

// id is the request ID of the latest question to node.
func (h *runHarness) id(node string) string {
	h.t.Helper()
	asks := h.asked()
	for i := len(asks) - 1; i >= 0; i-- {
		if asks[i].node == node {
			return asks[i].requestID
		}
	}
	h.t.Fatalf("%s was not asked", node)
	return ""
}

func (h *runHarness) edit(nodeID string, edit func(*updateNode)) {
	h.mu.Lock()
	node := h.nodes[nodeID]
	edit(&node)
	h.nodes[nodeID] = node
	h.mu.Unlock()
	h.b.updateRuns.signal()
	synctest.Wait()
}

func (h *runHarness) report(nodeID, version, step, requestID, reason string) {
	h.edit(nodeID, func(n *updateNode) { n.reachable, n.app = true, record(version, step, requestID, reason) })
}

func (h *runHarness) offline(nodeID string) {
	h.edit(nodeID, func(n *updateNode) { n.reachable = false })
}

func (h *runHarness) online(nodeID string) {
	h.edit(nodeID, func(n *updateNode) { n.reachable = true })
}

// after moves the fake clock and lets the run act on it.
func (h *runHarness) after(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func (h *runHarness) call(rpc, params string) Message {
	h.t.Helper()
	id := json.RawMessage(`9`)
	before := len(h.out.Frames())
	h.b.handleMessage(&Message{JSONRPC: "2.0", ID: &id, Method: rpc, Params: json.RawMessage(params)})
	synctest.Wait()
	for _, frame := range h.out.Frames()[before:] {
		var msg Message
		if json.Unmarshal([]byte(frame), &msg) == nil && msg.ID != nil && msg.Method == "" {
			return msg
		}
	}
	h.t.Fatalf("no reply to %s", rpc)
	return Message{}
}

// run starts a run and returns it as it was answered.
func (h *runHarness) run(nodes ...string) UpdateRun {
	h.t.Helper()
	params, err := json.Marshal(map[string]any{"nodes": nodes, "version": "1.5.0"})
	if err != nil {
		h.t.Fatal(err)
	}
	reply := h.call("app:update-nodes", string(params))
	if reply.Error != nil {
		h.t.Fatalf("app:update-nodes: %s", reply.Error.Message)
	}
	var run UpdateRun
	if err := json.Unmarshal(reply.Result, &run); err != nil {
		h.t.Fatal(err)
	}
	return run
}

func (h *runHarness) current() *UpdateRun {
	h.t.Helper()
	var result struct {
		Run *UpdateRun `json:"run"`
	}
	if err := json.Unmarshal(h.call("app:get-update-run", `{}`).Result, &result); err != nil {
		h.t.Fatal(err)
	}
	return result.Run
}

func summary(run UpdateRun) string {
	var out []string
	for _, n := range run.Nodes {
		entry := n.NodeID + "=" + n.State
		if n.Reason != "" {
			entry += "/" + n.Reason
		}
		out = append(out, entry)
	}
	if run.Finished {
		out = append(out, "finished")
	}
	return strings.Join(out, " ")
}

func (h *runHarness) expect(want string) {
	h.t.Helper()
	run := h.current()
	if run == nil {
		h.t.Fatalf("no run, want %q", want)
	}
	if got := summary(*run); got != want {
		h.t.Errorf("at %s: run = %q, want %q", time.Since(h.start), got, want)
	}
}

func (h *runHarness) notified() []string {
	h.t.Helper()
	synctest.Wait()
	var out []string
	for _, frame := range h.out.Frames() {
		var msg Message
		if err := json.Unmarshal([]byte(frame), &msg); err != nil {
			h.t.Fatal(err)
		}
		if msg.Method != "app:update-run" {
			continue
		}
		var run UpdateRun
		if err := json.Unmarshal(msg.Params, &run); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, summary(run))
	}
	return out
}

func TestUpdateRunOrder(t *testing.T) {
	runInBubble(t, func(t *testing.T, h *runHarness) {
		run := h.run("local-node", "peer-b", "peer-a")
		if got := summary(run); got != "peer-a=pending peer-b=pending local-node=pending" {
			t.Errorf("answered run = %q", got)
		}
		if len(run.ID) != 32 || run.Version != "1.5.0" || run.Nodes[0].Name != "Alpha" || run.Nodes[2].Name != "Aardvark" {
			t.Errorf("answered run = %+v", run)
		}
		for i, node := range []string{"peer-a", "peer-b", "local-node"} {
			if got := len(h.asked()); got != i+1 {
				t.Fatalf("%d questions before %s is done, want %d", got, node, i+1)
			}
			h.report(node, "1.5.0", "", h.id(node), "")
		}
		if got := h.askedNodes(); got != "peer-a peer-b local-node" {
			t.Errorf("asked %q", got)
		}
		asks := h.asked()
		ids := map[string]bool{}
		for _, a := range asks {
			ids[a.requestID] = true
			if !noderec.ValidRequestID(a.requestID) || a.version != "1.5.0" || a.budget <= 35*time.Second {
				t.Errorf("question = %+v", a)
			}
		}
		if len(ids) != 3 {
			t.Errorf("request IDs are not one per node: %v", ids)
		}
		want := []string{
			"peer-a=asking peer-b=pending local-node=pending",
			"peer-a=updating peer-b=pending local-node=pending",
			"peer-a=updated peer-b=pending local-node=pending",
			"peer-a=updated peer-b=asking local-node=pending",
			"peer-a=updated peer-b=updating local-node=pending",
			"peer-a=updated peer-b=updated local-node=pending",
			"peer-a=updated peer-b=updated local-node=asking",
			"peer-a=updated peer-b=updated local-node=updating",
			"peer-a=updated peer-b=updated local-node=updated finished",
		}
		if got := h.notified(); !slices.Equal(got, want) {
			t.Errorf("notifications:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		h.expect(want[len(want)-1])
	})
}

func TestUpdateRunRefusesBeforeAsking(t *testing.T) {
	for name, params := range map[string]string{
		"empty":       `{"nodes":[],"version":"1.5.0"}`,
		"no nodes":    `{"version":"1.5.0"}`,
		"duplicate":   `{"nodes":["peer-a","peer-a"],"version":"1.5.0"}`,
		"unknown":     `{"nodes":["peer-a","stranger"],"version":"1.5.0"}`,
		"unverified":  `{"nodes":["peer-a","peer-b"],"version":"1.5.0"}`,
		"empty ID":    `{"nodes":[""],"version":"1.5.0"}`,
		"bad version": `{"nodes":["peer-a"],"version":"latest"}`,
		"not JSON":    `[`,
	} {
		t.Run(name, func(t *testing.T) {
			runInBubble(t, func(t *testing.T, h *runHarness) {
				h.offline("peer-b")
				reply := h.call("app:update-nodes", params)
				if reply.Error == nil || reply.Error.Code != -32602 {
					t.Errorf("reply = %+v, want error -32602", reply)
				}
				if h.current() != nil || len(h.asked()) != 0 || len(h.notified()) != 0 {
					t.Errorf("a refused run left a trace")
				}
			})
		})
	}
}

func TestUpdateRunSuccess(t *testing.T) {
	t.Run("installing is not success", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a")
			h.report("peer-a", "1.5.0", "installing", h.id("peer-a"), "")
			h.expect("peer-a=updating")
			h.done("peer-a")
			h.expect("peer-a=updated finished")
		})
	})
	t.Run("a newer version", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a")
			h.report("peer-a", "1.6.0", "", h.id("peer-a"), "")
			h.expect("peer-a=updated finished")
		})
	})
	t.Run("already current", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.answer = func(context.Context, string, int) (noderec.AppUpdateAnswer, error) {
				return noderec.NewAppUpdateAnswer(false, noderec.AppUpdateAlreadyCurrent), nil
			}
			h.run("peer-a", "peer-b")
			synctest.Wait()
			h.expect("peer-a=updated peer-b=updated finished")
		})
	})
	t.Run("only a reachable record counts", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a")
			done := record("1.5.0", "", h.id("peer-a"), "")
			h.edit("peer-a", func(n *updateNode) { n.reachable, n.app = false, done })
			h.expect("peer-a=updating")
		})
	})
}

func TestUpdateRunUndone(t *testing.T) {
	for name, last := range map[string]struct{ version, step string }{
		"failed with this request": {"1.4.0", "failed"},
		"failed at the target":     {"1.5.0", "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			runInBubble(t, func(t *testing.T, h *runHarness) {
				h.run("peer-a", "peer-b")
				id := h.id("peer-a")
				h.report("peer-a", "1.5.0", "installing", id, "")
				h.report("peer-a", last.version, last.step, id, "")
				h.expect("peer-a=failed/undone peer-b=not-started finished")
				h.after(time.Hour)
				if got := h.askedNodes(); got != "peer-a" {
					t.Errorf("asked %q", got)
				}
			})
		})
	}
}

func TestUpdateRunFailures(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.answer = func(context.Context, string, int) (noderec.AppUpdateAnswer, error) {
				return noderec.NewAppUpdateAnswer(false, noderec.AppUpdateDisabled), nil
			}
			h.run("peer-a", "peer-b")
			h.after(time.Minute)
			h.expect("peer-a=failed/disabled peer-b=not-started finished")
			if got := h.askedNodes(); got != "peer-a" {
				t.Errorf("asked %q", got)
			}
		})
	})
	t.Run("failed with this request", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a", "peer-b")
			h.report("peer-a", "1.4.0", "failed", h.id("peer-a"), "busy")
			h.expect("peer-a=failed/busy peer-b=not-started finished")
		})
	})
	t.Run("another request is ignored", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			other := strings.Repeat("0f", 16)
			h.report("peer-a", "1.4.0", "failed", other, "stopped")
			h.run("peer-a")
			h.expect("peer-a=updating")
			h.report("peer-a", "1.4.0", "installing", other, "")
			h.after(11 * time.Minute)
			h.report("peer-a", "1.4.0", "failed", other, "busy")
			h.expect("peer-a=updating")
		})
	})
	t.Run("never returns from the install", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a", "peer-b")
			h.after(20 * time.Minute)
			h.report("peer-a", "1.4.0", "installing", h.id("peer-a"), "")
			h.offline("peer-a")
			h.after(10*time.Minute - time.Second)
			h.expect("peer-a=updating peer-b=pending")
			h.after(time.Second)
			h.expect("peer-a=failed/timed-out peer-b=not-started finished")
		})
	})
	t.Run("stays installing", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a")
			id := h.id("peer-a")
			h.report("peer-a", "1.4.0", "installing", id, "")
			h.after(6 * time.Minute)
			h.report("peer-a", "1.5.0", "installing", id, "")
			h.after(4*time.Minute - time.Second)
			h.expect("peer-a=updating")
			h.after(time.Second)
			h.expect("peer-a=failed/timed-out finished")
		})
	})
	t.Run("waiting through staging does not start the install clock", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a", "peer-b")
			id := h.id("peer-a")
			h.report("peer-a", "1.4.0", "waiting", id, "")
			h.after(12 * time.Minute)
			h.expect("peer-a=updating peer-b=pending")
			h.report("peer-a", "1.4.0", "installing", id, "")
			h.after(9 * time.Minute)
			h.expect("peer-a=updating peer-b=pending")
			h.done("peer-a")
			h.expect("peer-a=updated peer-b=updating")
		})
	})
	t.Run("75 minutes in all", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a", "peer-b")
			h.report("peer-a", "1.4.0", "waiting", h.id("peer-a"), "")
			h.after(75*time.Minute - time.Second)
			h.expect("peer-a=updating peer-b=pending")
			h.after(time.Second)
			h.expect("peer-a=failed/timed-out peer-b=not-started finished")
		})
	})
	t.Run("75 minutes for each node", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a", "peer-b")
			h.after(70 * time.Minute)
			h.done("peer-a")
			h.after(70 * time.Minute)
			h.expect("peer-a=updated peer-b=updating")
		})
	})
}

func TestUpdateRunOffline(t *testing.T) {
	t.Run("briefly while downloading", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a")
			h.report("peer-a", "1.4.0", "downloading", h.id("peer-a"), "")
			for range 3 {
				h.offline("peer-a")
				h.after(6 * time.Minute)
				h.online("peer-a")
				h.expect("peer-a=updating")
			}
			h.offline("peer-a")
			h.after(10*time.Minute - time.Second)
			h.expect("peer-a=updating")
			h.after(time.Second)
			h.expect("peer-a=failed/timed-out finished")
		})
	})
	for name, back := range map[string]struct{ version, step, reason, want string }{
		"updated":        {"1.5.0", "", "", "peer-a=updated finished"},
		"old and failed": {"1.4.0", "failed", "stopped", "peer-a=failed/stopped finished"},
	} {
		t.Run("away for the install, back "+name, func(t *testing.T) {
			runInBubble(t, func(t *testing.T, h *runHarness) {
				h.run("peer-a")
				h.report("peer-a", "1.4.0", "downloading", h.id("peer-a"), "")
				h.offline("peer-a")
				h.after(9 * time.Minute)
				// A clean record without this request's ID says nothing about it.
				h.report("peer-a", "1.5.0", "", "", "")
				h.expect("peer-a=updating")
				h.report("peer-a", back.version, back.step, h.id("peer-a"), back.reason)
				h.expect(back.want)
			})
		})
	}
	t.Run("when its turn comes", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a", "peer-b", "local-node")
			h.offline("peer-b")
			h.done("peer-a")
			h.expect("peer-a=updated peer-b=failed/offline local-node=not-started finished")
			if got := h.askedNodes(); got != "peer-a" {
				t.Errorf("asked %q", got)
			}
		})
	})
	t.Run("row missing during its turn", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a")
			h.edit("peer-a", func(n *updateNode) { *n = updateNode{} })
			h.after(10 * time.Minute)
			h.expect("peer-a=failed/timed-out finished")
		})
	})
}

func TestUpdateRunLostReply(t *testing.T) {
	lost := errors.New("no answer")
	answers := func(failures int) func(context.Context, string, int) (noderec.AppUpdateAnswer, error) {
		return func(_ context.Context, _ string, n int) (noderec.AppUpdateAnswer, error) {
			if n <= failures {
				return noderec.AppUpdateAnswer{}, lost
			}
			return noderec.NewAppUpdateAnswer(true, ""), nil
		}
	}
	times := func(asks []runAsk) (at []time.Duration) {
		for _, a := range asks {
			at = append(at, a.at)
			if a.requestID != asks[0].requestID {
				at = append(at, -1)
			}
		}
		return at
	}
	t.Run("asked again with the same ID", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.answer = answers(2)
			h.run("peer-a")
			h.expect("peer-a=asking")
			h.after(time.Minute)
			h.expect("peer-a=updating")
			if got := times(h.asked()); !slices.Equal(got, []time.Duration{0, 5 * time.Second, 10 * time.Second}) {
				t.Errorf("questions at %v", got)
			}
		})
	})
	for reason, reachable := range map[string]bool{"unavailable": true, "offline": false} {
		t.Run("three times, then "+reason, func(t *testing.T) {
			runInBubble(t, func(t *testing.T, h *runHarness) {
				h.answer = answers(3)
				h.run("peer-a", "peer-b")
				if !reachable {
					h.offline("peer-a")
				}
				h.after(time.Minute)
				h.expect("peer-a=failed/" + reason + " peer-b=not-started finished")
				if got := h.askedNodes(); got != "peer-a peer-a peer-a" {
					t.Errorf("asked %q", got)
				}
			})
		})
	}
	t.Run("the record shows it was accepted", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.answer = answers(3)
			h.run("peer-a")
			h.report("peer-a", "1.4.0", "downloading", h.id("peer-a"), "")
			h.expect("peer-a=updating")
			h.after(time.Minute)
			if got := h.askedNodes(); got != "peer-a" {
				t.Errorf("asked %q", got)
			}
		})
	})
	t.Run("the record is ahead of the reply", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			cancelled := make(chan struct{})
			h.answer = func(ctx context.Context, _ string, _ int) (noderec.AppUpdateAnswer, error) {
				<-ctx.Done()
				close(cancelled)
				return noderec.AppUpdateAnswer{}, ctx.Err()
			}
			h.run("peer-a")
			h.expect("peer-a=asking")
			h.report("peer-a", "1.5.0", "installing", h.id("peer-a"), "")
			h.expect("peer-a=updating")
			select {
			case <-cancelled:
			default:
				t.Error("the question is still waiting")
			}
			h.done("peer-a")
			h.expect("peer-a=updated finished")
		})
	})
	t.Run("a question that hangs is given up", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.answer = func(ctx context.Context, _ string, _ int) (noderec.AppUpdateAnswer, error) {
				<-ctx.Done()
				return noderec.AppUpdateAnswer{}, ctx.Err()
			}
			h.run("peer-a")
			h.after(10 * time.Minute)
			h.expect("peer-a=failed/unavailable finished")
			if asks := h.asked(); len(asks) != 3 || asks[1].at != asks[0].budget+5*time.Second {
				t.Errorf("questions = %+v", asks)
			}
		})
	})
}

func TestUpdateRunOneAtATime(t *testing.T) {
	runInBubble(t, func(t *testing.T, h *runHarness) {
		if h.current() != nil {
			t.Error("a new broker has a run")
		}
		first := h.run("peer-a")
		reply := h.call("app:update-nodes", `{"nodes":["peer-b"],"version":"1.5.0"}`)
		if reply.Error == nil || reply.Error.Code != -32000 {
			t.Errorf("second run while one is active: %+v", reply)
		}
		firstID := h.id("peer-a")
		h.report("peer-a", "1.5.0", "", firstID, "")
		h.after(time.Hour)
		h.expect("peer-a=updated finished")
		if h.current().ID != first.ID {
			t.Error("the finished run was replaced")
		}
		h.report("peer-a", "1.4.0", "", "", "")
		second := h.run("peer-a")
		synctest.Wait()
		if second.ID == first.ID || h.id("peer-a") == firstID {
			t.Error("a new run reuses IDs")
		}
		h.expect("peer-a=updating")
	})
}

func TestUpdateRunEndsWithTheBroker(t *testing.T) {
	hang := func(ctx context.Context, _ string, _ int) (noderec.AppUpdateAnswer, error) {
		<-ctx.Done()
		return noderec.AppUpdateAnswer{}, ctx.Err()
	}
	lost := func(context.Context, string, int) (noderec.AppUpdateAnswer, error) {
		return noderec.AppUpdateAnswer{}, errors.New("no answer")
	}
	for name, answer := range map[string]func(context.Context, string, int) (noderec.AppUpdateAnswer, error){
		"asking": hang, "between questions": lost, "updating": nil,
	} {
		t.Run(name, func(t *testing.T) {
			runInBubble(t, func(t *testing.T, h *runHarness) {
				if answer != nil {
					h.answer = answer
				}
				ctx, cancel := context.WithCancel(context.Background())
				h.b.updateRuns.ctx = ctx
				h.run("peer-a", "peer-b")
				before := h.notified()
				cancel()
				h.b.updateRuns.wg.Wait()
				h.after(2 * time.Hour)
				if after := h.notified(); !slices.Equal(before, after) || len(h.asked()) != 1 {
					t.Errorf("work after the broker stopped: %v, %d questions", after, len(h.asked()))
				}
			})
		})
	}
}

func TestUpdateRunNamesAndLogs(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	runInBubble(t, func(t *testing.T, h *runHarness) {
		h.edit("peer-a", func(n *updateNode) { n.name = " Sec\x00ret\u202e\n" + strings.Repeat("é", 80) })
		h.edit("peer-b", func(n *updateNode) { n.name = "\x01 " })
		h.edit("local-node", func(n *updateNode) { n.name = "" })
		run := h.run("peer-a", "peer-b", "local-node")
		names := map[string]string{}
		for _, n := range run.Nodes {
			names[n.NodeID] = n.Name
		}
		for node, want := range map[string]string{
			"peer-a":     "Secret" + strings.Repeat("é", 58),
			"peer-b":     "Another computer",
			"local-node": "This computer",
		} {
			if names[node] != want {
				t.Errorf("%s is named %q, want %q", node, names[node], want)
			}
		}
		synctest.Wait()
		asked := h.asked()[0]
		h.report(asked.node, "1.4.0", "failed", asked.requestID, "busy")
		out := logs.String()
		for _, want := range []string{run.ID, asked.requestID, "state=failed", "reason=busy"} {
			if !strings.Contains(out, want) {
				t.Errorf("logs lack %q:\n%s", want, out)
			}
		}
		for _, private := range []string{"Secret", "Another computer", asked.node, "1.5.0"} {
			if strings.Contains(out, private) {
				t.Errorf("logs contain %q:\n%s", private, out)
			}
		}
	})
}

// A run started over the real lookup and request functions.
func TestUpdateRunThroughTheBroker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newUpdateFixture(t)
		peer := manualStatus(t, f.b, "Studio", "127.0.0.2", "peer")
		peer.PeerMetadata.App = &noderec.AppInfo{Version: "1.4.0"}
		f.b.upsertManualNode(peer)
		f.b.upsertManualNode(manualNodeStatus{ID: "loose", Address: "127.0.0.3", Kind: "pair", HostUUID: "loose", IdentityVerification: "unverified"})
		asked := make(chan json.RawMessage, 8)
		var lostFirst sync.Once
		f.b.engineMgr = &rpcWorker{peer: newTelemetryProxyPeer(t, func(c *Codec, msg *Message) {
			if msg.Method != "engine:remote-update-app" {
				t.Errorf("unexpected engine request %q", msg.Method)
			}
			asked <- msg.Params
			fail := false
			lostFirst.Do(func() { fail = true })
			if fail {
				_ = c.RespondError(msg.ID, -32000, "no answer")
				return
			}
			_ = c.Respond(msg.ID, noderec.NewAppUpdateAnswer(true, ""))
		}).peer}
		ctx, cancel := context.WithCancel(context.Background())
		f.b.updateRuns.ctx = ctx
		t.Cleanup(func() {
			cancel()
			f.b.updateRuns.wg.Wait()
		})

		for _, node := range []string{"loose", "stranger"} {
			if reply := f.call("app:update-nodes", `{"nodes":["`+node+`"],"version":"1.5.0"}`); reply.Error == nil {
				t.Errorf("a run over %q was accepted", node)
			}
		}
		reply := f.call("app:update-nodes", `{"nodes":["local-node","peer"],"version":"1.5.0"}`)
		if reply.Error != nil {
			t.Fatal(reply.Error.Message)
		}
		var run UpdateRun
		if err := json.Unmarshal(reply.Result, &run); err != nil {
			t.Fatal(err)
		}
		if run.Nodes[0].NodeID != "peer" || run.Nodes[0].Name != "Studio" {
			t.Fatalf("run = %+v", run)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		var questions []map[string]string
		for len(asked) > 0 {
			var params map[string]string
			if err := json.Unmarshal(<-asked, &params); err != nil {
				t.Fatal(err)
			}
			questions = append(questions, params)
		}
		if len(questions) != 2 || questions[0]["node"] != "peer" || questions[0]["version"] != "1.5.0" ||
			questions[0]["requestId"] != questions[1]["requestId"] || len(questions[0]) != 3 {
			t.Fatalf("questions = %v", questions)
		}

		peer.PeerMetadata.App = &noderec.AppInfo{Version: "1.5.0", RequestID: questions[0]["requestId"]}
		f.b.upsertManualNode(peer)
		f.b.emitNodesChanged()
		synctest.Wait()
		// This Mac is asked through its own desktop app, with no permission needed.
		f.set(&f.setting, "")
		requests := f.notifications()
		if len(requests) != 1 || !strings.Contains(requests[0], `"local":true`) {
			t.Fatalf("questions to this Mac's app = %v", requests)
		}
		var local struct {
			RequestID string `json:"requestId"`
		}
		if err := json.Unmarshal([]byte(requests[0]), &local); err != nil {
			t.Fatal(err)
		}
		if reply := f.call("app:update-reply", `{"requestId":"`+local.RequestID+`","accepted":true}`); reply.Error != nil {
			t.Fatal(reply.Error.Message)
		}
		if reply := f.call("app:set-info", `{"version":"1.5.0","requestId":"`+local.RequestID+`"}`); reply.Error != nil {
			t.Fatal(reply.Error.Message)
		}
		synctest.Wait()
		var result struct {
			Run UpdateRun `json:"run"`
		}
		if err := json.Unmarshal(f.call("app:get-update-run", `{}`).Result, &result); err != nil {
			t.Fatal(err)
		}
		if got := summary(result.Run); got != "peer=updated local-node=updated finished" {
			t.Errorf("run = %q", got)
		}
	})
}

func TestUpdateRunWakesOnChanges(t *testing.T) {
	f := newUpdateFixture(t)
	wake := f.b.updateRuns.wakeups()
	for name, change := range map[string]func(){
		"nodes":         f.b.emitNodesChanged,
		"cluster trust": f.b.applyClusterTrustChange,
		"own record":    func() { f.call("app:set-info", `{"version":"1.4.1"}`) },
	} {
		change()
		select {
		case <-wake:
		default:
			t.Errorf("a change of %s does not wake the run", name)
		}
	}
}

func TestUpdateRunIsNotForPeers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newUpdateFixture(t)
		peer := manualStatus(t, f.b, "Studio", "127.0.0.2", "peer")
		peer.PeerMetadata.App = &noderec.AppInfo{Version: "1.4.0"}
		f.b.upsertManualNode(peer)
		replies := make(chan string, 8)
		var mu sync.Mutex
		questions := 0
		worker := &rpcWorker{peer: newTelemetryProxyPeer(t, func(c *Codec, msg *Message) {
			if msg.Method == "engine:settings-reply" {
				replies <- string(msg.Params)
				return
			}
			mu.Lock()
			questions++
			mu.Unlock()
			_ = c.Respond(msg.ID, noderec.NewAppUpdateAnswer(false, noderec.AppUpdateDisabled))
		}).peer}
		f.b.engineMgr = worker
		ctx, cancel := context.WithCancel(context.Background())
		f.b.updateRuns.ctx = ctx
		t.Cleanup(func() {
			cancel()
			f.b.updateRuns.wg.Wait()
		})
		if reply := f.call("app:update-nodes", `{"nodes":["peer"],"version":"1.5.0"}`); reply.Error != nil {
			t.Fatal(reply.Error.Message)
		}
		synctest.Wait()
		kept := string(f.call("app:get-update-run", `{}`).Result)
		for id, rpc := range map[string]string{"r1": "app:update-nodes", "r2": "app:get-update-run"} {
			f.b.handleEngineSettingsReadFrom(worker, json.RawMessage(
				`{"id":"`+id+`","method":"`+rpc+`","caller":"peer","request":{"nodes":["peer"],"version":"1.5.0"}}`))
		}
		for range 2 {
			reply := <-replies
			if !strings.Contains(reply, `"error":"unsupported`) || !strings.Contains(reply, `"result":null`) {
				t.Errorf("relay reply = %s", reply)
			}
		}
		synctest.Wait()
		if after := string(f.call("app:get-update-run", `{}`).Result); after != kept || questions != 1 {
			t.Errorf("a peer changed the run: %s, %d questions", after, questions)
		}
	})
}
