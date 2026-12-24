// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"nvpair-shared/enginecoord"
)

func (f *opFix) recordPath(engine string) string {
	return f.base + "/engine-operation-" + engine + ".json"
}

func (f *opFix) marker(file string) string { return f.base + "/.pair-control/" + file + ".initialized" }

// damageSave leaves what a save that died or a damaged disk leaves behind.
func (f *opFix) damageSave(file, how string) {
	f.t.Helper()
	path := f.base + "/" + file
	var err error
	switch how {
	case "unreadable":
		err = os.WriteFile(path, []byte("damaged"), 0o600)
		if err == nil {
			err = os.WriteFile(f.marker(file), nil, 0o600)
		}
	case "marker":
		if err = os.Remove(path); errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		if err == nil {
			err = os.WriteFile(f.marker(file), nil, 0o600)
		}
	}
	if err != nil {
		f.t.Fatal("damage fixture")
	}
}

func (f *opFix) repaired(engine string, want enginecoord.RepairResult) {
	f.t.Helper()
	got, err := f.e.repairOp(engine)
	if err != nil || got != want {
		f.t.Fatalf("repair %s: %d %t %s", engine, got.Outcome, got.RestartFirst, plain(err))
	}
	f.free(engine)
}

// states records the engines whose state was emitted.
func (f *opFix) states() func(string) bool {
	var mu sync.Mutex
	var all []string
	emit := f.e.emit
	f.e.emit = func(method string, params any) {
		if s, ok := params.(EngineStatus); ok && method == "engine:state-changed" {
			mu.Lock()
			all = append(all, s.Engine)
			mu.Unlock()
		}
		emit(method, params)
	}
	return func(engine string) bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Contains(" "+strings.Join(all, " ")+" ", " "+engine+" ")
	}
}

func (f *opFix) failedReport(engine string) {
	f.e.reporter.report(serviceError{ID: installFailedID(engine), Message: "x"})
}

func (f *opFix) reported(engine string) bool {
	for _, e := range f.e.reporter.snapshot() {
		if e.ID == installFailedID(engine) {
			return true
		}
	}
	return false
}

var (
	repairDone    = enginecoord.RepairResult{Outcome: enginecoord.RepairDone}
	repairRestart = enginecoord.RepairResult{Outcome: enginecoord.RepairRestartNeeded}
)

func retriable(engine string) bool { return engine == "ollama" || engine == "llamacpp" }

func TestInstallOpRepair(t *testing.T) {
	for _, engine := range allEngines {
		t.Run(engine, func(t *testing.T) {
			f := newLifeFix(t)
			f.ready(engine)
			f.want(engine, "on")
			saved := f.saved()
			f.repaired(engine, enginecoord.RepairResult{Outcome: enginecoord.RepairNotNeeded})

			f.unfinished(engine)
			now, old := repairRestart, repairDone
			if retriable(engine) {
				now = enginecoord.RepairResult{Outcome: enginecoord.RepairReinstall, RestartFirst: true}
				old = enginecoord.RepairResult{Outcome: enginecoord.RepairReinstall}
			}
			emitted := f.states()
			f.failedReport(engine)
			f.repaired(engine, now)
			if !f.reported(engine) || emitted(engine) {
				t.Fatal("R1 refreshed without a repair")
			}
			f.earlierBoot(engine)
			f.repaired(engine, old)
			if done := !retriable(engine); f.reported(engine) == done || emitted(engine) != done {
				t.Fatal("R2 refresh after repair")
			}
			if f.saved() != saved || f.ran() {
				t.Fatalf("R3 %s", f.seen())
			}

			f.damageSave("engine-operation-"+engine+".json", "unreadable")
			f.repaired(engine, repairRestart)
			f.earlierBoot(engine)
			f.repaired(engine, repairDone)
		})
	}
	t.Run("busy", func(t *testing.T) {
		f := newLifeFix(t)
		f.ready("lmstudio")
		f.unfinished("lmstudio")
		before := content(f.recordPath("lmstudio"))
		holder := f.peer("hold", "lmstudio")
		waitFor(t, "the holder", func() bool { return f.flag("held") })
		got, err := f.e.repairOp("lmstudio")
		if !errors.Is(err, enginecoord.ErrBusy) || got != (enginecoord.RepairResult{}) || content(f.recordPath("lmstudio")) != before {
			t.Fatalf("R4 %d %s", got.Outcome, plain(err))
		}
		f.set("release")
		_ = holder.Wait()
		f.free("lmstudio")
	})
	t.Run("unknown", func(t *testing.T) {
		f := newLifeFix(t)
		_, err := f.e.repairOp("vllm")
		if err == nil || !strings.Contains(err.Error(), "only Ollama, LM Studio, oMLX and llama.cpp") {
			t.Fatalf("R5 %s", plain(err))
		}
	})
	for _, engine := range []string{"ollama", "lmstudio"} {
		t.Run("running-"+engine, func(t *testing.T) {
			f := newLifeFix(t)
			f.started(engine)
			f.want(engine, "on")
			saved := f.saved()
			f.damageSave("engine-operation-"+engine+".json", "unreadable")
			f.repaired(engine, repairRestart)
			f.earlierBoot(engine)
			f.repaired(engine, repairDone)
			f.damageSave("engine-operation-"+engine+".json", "unreadable")
			f.repaired(engine, repairRestart)
			f.earlierBoot(engine)
			if err := f.e.completeRepairsOp(); err != nil {
				t.Fatalf("R6 %s", plain(err))
			}
			if !f.serving(engine) || f.ran() || strings.Contains(f.seen(), "signal-") || f.saved() != saved {
				t.Fatalf("R7 %s", f.seen())
			}
		})
	}
}

func TestInstallOpCompleteRepairs(t *testing.T) {
	for _, engine := range allEngines {
		// Both damaged kinds, on a process engine and on a command engine each.
		for _, how := range []string{map[string]string{"ollama": "marker", "llamacpp": "unreadable", "lmstudio": "marker", "omlx": "unreadable"}[engine]} {
			t.Run(engine+"-"+how, func(t *testing.T) {
				f := newLifeFix(t)
				f.ready(engine)
				f.want(engine, "on")
				saved := f.saved()
				f.damageSave("engine-operation-"+engine+".json", how)
				if err := f.e.startOp(context.Background(), engine, startOpts{}); err == nil || f.serving(engine) {
					t.Fatal("C1 a damaged record did not block")
				}
				f.repaired(engine, repairRestart)
				emitted := f.states()
				f.failedReport(engine)
				if err := f.e.completeRepairsOp(); err != nil || !f.reported(engine) || emitted(engine) {
					t.Fatalf("C2 %s", plain(err))
				}
				if err := f.e.startOp(context.Background(), engine, startOpts{}); !errors.Is(err, enginecoord.ErrUnfinished) {
					t.Fatalf("C3 %s", plain(err))
				}
				f.earlierBoot(engine)
				if err := f.e.completeRepairsOp(); err != nil || f.reported(engine) || !emitted(engine) || f.saved() != saved {
					t.Fatalf("C4 %s", plain(err))
				}
				f.free(engine)
				if err := f.e.startOp(context.Background(), engine, startOpts{}); err != nil || !f.serving(engine) {
					t.Fatalf("C5 %s", plain(err))
				}
			})
		}
	}
	t.Run("one-busy", func(t *testing.T) {
		f := newLifeFix(t)
		names := f.e.reg.Names()
		for _, engine := range names {
			f.ready(engine)
			f.damageSave("engine-operation-"+engine+".json", "unreadable")
			f.repaired(engine, repairRestart)
			f.earlierBoot(engine)
		}
		busy, last := names[0], names[len(names)-1]
		// A second failure shows that the errors are joined.
		if os.Chmod(f.recordPath(last), 0o400) != nil {
			t.Fatal("fixture")
		}
		holder := f.peer("hold", busy)
		waitFor(t, "the holder", func() bool { return f.flag("held") })
		emitted := f.states()
		err := f.e.completeRepairsOp()
		if !errors.Is(err, enginecoord.ErrBusy) || !errors.Is(err, enginecoord.ErrUnsafe) || emitted(busy) || emitted(last) {
			t.Fatalf("C6 %s", plain(err))
		}
		for _, engine := range names[1 : len(names)-1] {
			if !emitted(engine) || f.phase(engine) != "finished" {
				t.Fatalf("C7 %s", engine)
			}
		}
		f.set("release")
		_ = holder.Wait()
	})
}
