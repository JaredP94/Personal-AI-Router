// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"nvpair-shared/noderec"
)

var otherRequest = strings.Repeat("0f", 16)

// cached seeds a record the broker already holds before anyone is asked.
func (h *runHarness) cached(nodeID string, app *noderec.AppInfo) {
	h.edit(nodeID, func(n *updateNode) { n.app = app })
}

// held answers the first question only once released.
func (h *runHarness) held(accepted bool, reason string) chan struct{} {
	release := make(chan struct{})
	h.answer = func(context.Context, string, int) (noderec.AppUpdateAnswer, error) {
		<-release
		return noderec.NewAppUpdateAnswer(accepted, reason), nil
	}
	return release
}

func TestUpdateRunIgnoresRecordsFromBeforeTheQuestion(t *testing.T) {
	for name, stale := range map[string]*noderec.AppInfo{
		"at the target":            record("1.5.0", "", "", ""),
		"failed for someone else":  record("1.5.0", "failed", otherRequest, "busy"),
		"installing someone's own": record("1.5.0", "installing", otherRequest, ""),
	} {
		t.Run(name, func(t *testing.T) {
			runInBubble(t, func(t *testing.T, h *runHarness) {
				h.cached("peer-a", stale)
				h.run("peer-a", "peer-b")
				h.after(time.Minute)
				h.expect("peer-a=updating peer-b=pending")
				h.report("peer-a", "1.4.0", "downloading", h.id("peer-a"), "")
				h.expect("peer-a=updating peer-b=pending")
				h.report("peer-a", "1.5.0", "", "", "")
				h.expect("peer-a=updated peer-b=updating")
			})
		})
	}
	t.Run("a retry keeps the first memory", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.answer = func(_ context.Context, _ string, n int) (noderec.AppUpdateAnswer, error) {
				if n < 3 {
					return noderec.AppUpdateAnswer{}, errors.New("no answer")
				}
				return noderec.NewAppUpdateAnswer(true, ""), nil
			}
			h.cached("peer-a", record("1.5.0", "", "", ""))
			h.run("peer-a")
			h.after(time.Minute)
			h.expect("peer-a=updating")
		})
	})
	t.Run("another source's cached record", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			stale := record("1.5.0", "", "", "")
			h.edit("peer-a", func(n *updateNode) { n.held = [2]*noderec.AppInfo{n.app, stale} })
			h.run("peer-a")
			h.edit("peer-a", func(n *updateNode) { n.source, n.app = sourceManual, stale })
			h.expect("peer-a=updating")
		})
	})
	t.Run("a clean return after an install nobody saw", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a")
			h.offline("peer-a")
			h.after(time.Minute)
			h.report("peer-a", "1.5.0", "", "", "")
			h.expect("peer-a=updated finished")
		})
	})
}

func TestUpdateRunTargetRecords(t *testing.T) {
	for _, step := range []string{"waiting", "downloading"} {
		t.Run("another request's "+step, func(t *testing.T) {
			runInBubble(t, func(t *testing.T, h *runHarness) {
				h.run("peer-a")
				h.report("peer-a", "1.5.0", step, otherRequest, "")
				h.expect("peer-a=updated finished")
			})
		})
	}
	t.Run("another request's failure", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a", "peer-b")
			h.report("peer-a", "1.5.0", "failed", otherRequest, "")
			h.expect("peer-a=failed peer-b=not-started finished")
		})
	})
	t.Run("installing then a failure with no ID", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a")
			h.report("peer-a", "1.5.0", "installing", "", "")
			h.expect("peer-a=updating")
			h.report("peer-a", "1.5.0", "failed", "", "")
			h.expect("peer-a=failed finished")
		})
	})
	t.Run("failed below the target without a reason", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a")
			h.report("peer-a", "1.4.0", "failed", h.id("peer-a"), "")
			h.expect("peer-a=failed finished")
		})
	})
}

func TestUpdateRunSortsByName(t *testing.T) {
	runInBubble(t, func(t *testing.T, h *runHarness) {
		h.edit("peer-a", func(n *updateNode) { n.name = "Zulu" })
		if got := summary(h.run("peer-a", "peer-b")); got != "peer-b=pending peer-a=pending" {
			t.Errorf("answered run = %q", got)
		}
	})
}

// delayLookup makes the run read its node late, as when it is descheduled.
func (h *runHarness) delayLookup(d time.Duration) {
	var once sync.Once
	h.b.updateRuns.lookup = func(nodeID string) updateNode {
		once.Do(func() { time.Sleep(d) })
		return h.lookup(nodeID)
	}
}

func TestUpdateRunDeadlineBeatsALateObservation(t *testing.T) {
	t.Run("back after the absence limit", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a")
			h.offline("peer-a")
			h.after(10*time.Minute - time.Second)
			h.delayLookup(2 * time.Second)
			h.report("peer-a", "1.5.0", "", "", "")
			h.after(time.Minute)
			h.expect("peer-a=failed/timed-out finished")
		})
	})
	for name, step := range map[string]string{"installing": "installing", "in all": "waiting"} {
		limit := updateInstallLimit
		if step == "waiting" {
			limit = updateNodeLimit
		}
		t.Run("clean after the limit "+name, func(t *testing.T) {
			runInBubble(t, func(t *testing.T, h *runHarness) {
				h.run("peer-a")
				h.report("peer-a", "1.4.0", step, h.id("peer-a"), "")
				h.after(limit - time.Second)
				h.delayLookup(2 * time.Second)
				h.report("peer-a", "1.5.0", "", "", "")
				h.after(time.Minute)
				h.expect("peer-a=failed/timed-out finished")
			})
		})
	}
	t.Run("an answer after the limit", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			release := make(chan struct{})
			h.answer = func(context.Context, string, int) (noderec.AppUpdateAnswer, error) {
				<-release
				return noderec.NewAppUpdateAnswer(false, noderec.AppUpdateAlreadyCurrent), nil
			}
			h.run("peer-a")
			h.offline("peer-a")
			h.after(10*time.Minute - time.Second)
			h.delayLookup(2 * time.Second)
			close(release)
			h.after(time.Minute)
			h.expect("peer-a=failed/timed-out finished")
		})
	})
}

func TestUpdateRunStopsForAnUnpairedNode(t *testing.T) {
	t.Run("when its turn comes", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a", "peer-b")
			h.unpair("peer-b")
			h.report("peer-a", "1.5.0", "", "", "")
			h.expect("peer-a=updated peer-b=failed/unpaired finished")
			if got := h.askedNodes(); got != "peer-a" {
				t.Errorf("asked %q", got)
			}
		})
	})
	t.Run("while it is away", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.run("peer-a", "peer-b")
			h.offline("peer-a")
			h.unpair("peer-a")
			h.expect("peer-a=failed/unpaired peer-b=not-started finished")
		})
	})
	t.Run("between questions", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.answer = func(context.Context, string, int) (noderec.AppUpdateAnswer, error) {
				return noderec.AppUpdateAnswer{}, errors.New("no answer")
			}
			h.run("peer-a")
			h.unpair("peer-a")
			h.after(time.Minute)
			h.expect("peer-a=failed/unpaired finished")
			if got := h.askedNodes(); got != "peer-a" {
				t.Errorf("asked %q", got)
			}
		})
	})
	t.Run("before its answer arrives", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			release := h.held(false, noderec.AppUpdateAlreadyCurrent)
			h.run("peer-a", "peer-b")
			// No wake: the answer itself must be checked.
			h.mu.Lock()
			h.unpaired = map[string]bool{"peer-a": true}
			h.mu.Unlock()
			close(release)
			synctest.Wait()
			h.expect("peer-a=failed/unpaired peer-b=not-started finished")
		})
	})
	t.Run("this computer is not paired with itself", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.unpair("local-node")
			h.run("local-node")
			h.report("local-node", "1.5.0", "", "", "")
			h.expect("local-node=updated finished")
		})
	})
}

type goneWriter struct {
	out  *syncBuffer
	fail func(frame string) bool
}

func (w goneWriter) Read([]byte) (int, error) { return 0, io.EOF }

func (w goneWriter) Write(p []byte) (int, error) {
	if w.fail(string(p)) {
		return 0, errors.New("client is gone")
	}
	return w.out.Write(p)
}

func TestUpdateRunStopsWhenTheClientIsGone(t *testing.T) {
	start := func(h *runHarness, fail func(string) bool) {
		_ = h.b.codec.Close()
		h.b.codec = NewCodec(goneWriter{h.out, fail})
		id := json.RawMessage(`9`)
		h.b.handleMessage(&Message{JSONRPC: "2.0", ID: &id, Method: "app:update-nodes",
			Params: json.RawMessage(`{"nodes":["peer-a","peer-b"],"version":"1.5.0"}`)})
		synctest.Wait()
	}
	for name, test := range map[string]struct {
		fail  string
		asked string
	}{
		"the response":        {`"result"`, ""},
		"the asking snapshot": {`"state":"asking"`, ""},
		"a finished node":     {`"state":"updated"`, "peer-a"},
	} {
		t.Run(name, func(t *testing.T) {
			runInBubble(t, func(t *testing.T, h *runHarness) {
				start(h, func(frame string) bool { return strings.Contains(frame, test.fail) })
				if test.asked != "" {
					h.report("peer-a", "1.5.0", "", "", "")
				}
				h.after(time.Hour)
				if got := h.askedNodes(); got != test.asked {
					t.Errorf("asked %q, want %q", got, test.asked)
				}
			})
		})
	}
	t.Run("between questions", func(t *testing.T) {
		runInBubble(t, func(t *testing.T, h *runHarness) {
			h.answer = func(context.Context, string, int) (noderec.AppUpdateAnswer, error) {
				return noderec.AppUpdateAnswer{}, errors.New("no answer")
			}
			h.run("peer-a")
			_ = h.b.codec.Close()
			h.after(time.Minute)
			if got := h.askedNodes(); got != "peer-a" {
				t.Errorf("asked %q", got)
			}
		})
	})
}

func TestUpdateRunJoinsItsQuestion(t *testing.T) {
	runInBubble(t, func(t *testing.T, h *runHarness) {
		release := make(chan struct{})
		h.answer = func(ctx context.Context, node string, _ int) (noderec.AppUpdateAnswer, error) {
			if node == "peer-a" {
				<-ctx.Done()
				<-release
			}
			return noderec.NewAppUpdateAnswer(true, ""), ctx.Err()
		}
		h.run("peer-a", "peer-b")
		h.report("peer-a", "1.5.0", "", h.id("peer-a"), "")
		h.report("peer-a", "1.5.0", "installing", h.id("peer-a"), "")
		h.report("peer-a", "1.5.0", "", "", "")
		if got := h.askedNodes(); got != "peer-a" {
			t.Errorf("asked %q while the first question is open", got)
		}
		close(release)
		synctest.Wait()
		h.expect("peer-a=updated peer-b=updating")
	})
}

// holdFinished stalls the log written between a run finishing and its notification.
type holdFinished struct {
	slog.Handler
	release <-chan struct{}
}

func (h holdFinished) Handle(_ context.Context, r slog.Record) error {
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "state" && a.Value.String() == runUpdated {
			<-h.release
		}
		return true
	})
	return nil
}

func TestUpdateRunNotifiesBeforeTheNextStartAnswers(t *testing.T) {
	previous := slog.Default()
	defer slog.SetDefault(previous)
	runInBubble(t, func(t *testing.T, h *runHarness) {
		release := make(chan struct{})
		slog.SetDefault(slog.New(holdFinished{slog.NewTextHandler(io.Discard, nil), release}))
		h.run("peer-a")
		h.report("peer-a", "1.5.0", "", "", "")
		before := len(h.out.Frames())
		go func() {
			id := json.RawMessage(`10`)
			h.b.handleMessage(&Message{JSONRPC: "2.0", ID: &id, Method: "app:update-nodes",
				Params: json.RawMessage(`{"nodes":["peer-b"],"version":"1.5.0"}`)})
		}()
		synctest.Wait()
		if got := h.out.Frames()[before:]; len(got) != 0 {
			t.Errorf("sent before the old run's last notification: %v", got)
		}
		close(release)
		synctest.Wait()
		frames := h.out.Frames()[before:]
		if len(frames) < 2 || !strings.Contains(frames[0], `"finished":true`) || !strings.Contains(frames[1], `"id":10`) {
			t.Errorf("frames = %v", frames)
		}
	})
}

func TestUpdateRunThroughTheBrokerNames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newUpdateFixture(t)
		peer := manualStatus(t, f.b, "Studio", "127.0.0.2", "peer")
		peer.PeerMetadata.App = &noderec.AppInfo{Version: "1.4.0"}
		f.b.upsertManualNode(peer)
		for _, claim := range [][2]string{{"Studio", "claimed"}, {"Studio", "peer"}, {"Impostor", "local-node"}} {
			f.b.store.Upsert(EnrichedNode{ID: claim[0], HostUUID: claim[1],
				PeerRecordID: noderec.PreviewRecordID(claim[0], claim[1]), IdentityVerification: "unverified"}, sourceScanner)
		}
		asked := make(chan struct{}, 8)
		f.b.engineMgr = &rpcWorker{peer: newTelemetryProxyPeer(t, func(c *Codec, msg *Message) {
			asked <- struct{}{}
			_ = c.Respond(msg.ID, noderec.NewAppUpdateAnswer(true, ""))
		}).peer}
		ctx, cancel := context.WithCancel(context.Background())
		f.b.updateRuns.ctx = ctx
		t.Cleanup(func() {
			cancel()
			f.b.updateRuns.wg.Wait()
		})

		if reply := f.call("app:update-nodes", `{"nodes":["peer","claimed"],"version":"1.5.0"}`); reply.Error == nil {
			t.Error("a run over an unverified claim was accepted")
		}
		synctest.Wait()
		if len(asked) != 0 {
			t.Error("a question was sent for a refused run")
		}
		reply := f.call("app:update-nodes", `{"nodes":["peer","local-node"],"version":"1.5.0"}`)
		if reply.Error != nil {
			t.Fatal(reply.Error.Message)
		}
		var run UpdateRun
		if err := json.Unmarshal(reply.Result, &run); err != nil {
			t.Fatal(err)
		}
		if run.Nodes[0].Name != "Studio" || run.Nodes[1].Name != "This computer" {
			t.Errorf("run = %+v", run)
		}
	})
}

// The real pairing check: the pin goes while the answer is on its way.
func TestUpdateRunThroughTheBrokerUnpaired(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newUpdateFixture(t)
		peer := manualStatus(t, f.b, "Studio", "127.0.0.2", "peer")
		// A reason no record may carry: the whole record is dropped on the way in.
		peer.PeerMetadata.App = &noderec.AppInfo{Version: "1.4.0", UpdateStep: "failed", StepReason: "private text"}
		f.b.upsertManualNode(peer)
		release := make(chan struct{})
		f.b.engineMgr = &rpcWorker{peer: newTelemetryProxyPeer(t, func(c *Codec, msg *Message) {
			go func() {
				<-release
				_ = c.Respond(msg.ID, noderec.NewAppUpdateAnswer(false, noderec.AppUpdateAlreadyCurrent))
			}()
		}).peer}
		ctx, cancel := context.WithCancel(context.Background())
		f.b.updateRuns.ctx = ctx
		t.Cleanup(func() {
			cancel()
			f.b.updateRuns.wg.Wait()
		})
		if reply := f.call("app:update-nodes", `{"nodes":["peer","local-node"],"version":"1.5.0"}`); reply.Error != nil {
			t.Fatal(reply.Error.Message)
		}
		synctest.Wait()
		f.unpair()
		close(release)
		synctest.Wait()
		var result struct {
			Run UpdateRun `json:"run"`
		}
		if err := json.Unmarshal(f.call("app:get-update-run", `{}`).Result, &result); err != nil {
			t.Fatal(err)
		}
		if got := summary(result.Run); got != "peer=failed/unpaired local-node=not-started finished" {
			t.Errorf("run = %q", got)
		}
	})
}
