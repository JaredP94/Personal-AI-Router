// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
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
	_, _ = enginecoord.Read(f.base, enginecoord.DesiredState) // makes the control folder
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

// turnedOff checks that only the repaired engine is off and nothing starts it.
func (f *opFix) turnedOff(engine, other string) {
	f.t.Helper()
	if f.intent(engine) != "off" || f.intent(other) != "on" {
		f.t.Fatalf("O1 %s %s", f.intent(engine), f.intent(other))
	}
	if err := f.e.restoreOp(context.Background(), engine); err != nil || f.ran() || f.serving(engine) {
		f.t.Fatalf("O2 %s %s", f.seen(), plain(err))
	}
}

func another(engine string) string {
	if engine == "ollama" {
		return "lmstudio"
	}
	return "ollama"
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
			f.want(another(engine), "on")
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
			// A reinstall answer is no repair, so the intent stays.
			if f.ran() || retriable(engine) && f.saved() != saved {
				t.Fatalf("R3 %s", f.seen())
			}
			if !retriable(engine) {
				f.turnedOff(engine, another(engine))
				f.want(engine, "on")
			}

			f.damageSave("engine-operation-"+engine+".json", "unreadable")
			f.repaired(engine, repairRestart)
			if f.intent(engine) != "on" {
				t.Fatal("R8 a repair that needs a restart saved the intent")
			}
			f.earlierBoot(engine)
			f.repaired(engine, repairDone)
			f.turnedOff(engine, another(engine))
		})
	}
	t.Run("busy", func(t *testing.T) {
		f := newLifeFix(t)
		f.ready("lmstudio")
		f.unfinished("lmstudio")
		before := content(f.recordPath("lmstudio"))
		holder := f.peer("hold", "lmstudio")
		awaitOp(t, "the holder", func() bool { return f.flag("held") })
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
			f.damageSave("engine-operation-"+engine+".json", "unreadable")
			f.repaired(engine, repairRestart)
			f.earlierBoot(engine)
			f.repaired(engine, repairDone)
			f.damageSave("engine-operation-"+engine+".json", "unreadable")
			f.repaired(engine, repairRestart)
			f.earlierBoot(engine)
			f.want(engine, "on")
			if _, err := f.e.completeRepairsOp(); err != nil {
				t.Fatalf("R6 %s", plain(err))
			}
			if !f.serving(engine) || f.ran() || strings.Contains(f.seen(), "signal-") || f.intent(engine) != "off" {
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
				f.want(another(engine), "on")
				saved := f.saved()
				f.damageSave("engine-operation-"+engine+".json", how)
				if err := f.e.startOp(context.Background(), engine, startOpts{}); err == nil || f.serving(engine) {
					t.Fatal("C1 a damaged record did not block")
				}
				f.repaired(engine, repairRestart)
				emitted := f.states()
				f.failedReport(engine)
				if cleared, err := f.e.completeRepairsOp(); err != nil || len(cleared) != 0 || f.saved() != saved || !f.reported(engine) || emitted(engine) {
					t.Fatalf("C2 %s", plain(err))
				}
				if err := f.e.startOp(context.Background(), engine, startOpts{}); !errors.Is(err, enginecoord.ErrUnfinished) {
					t.Fatalf("C3 %s", plain(err))
				}
				f.earlierBoot(engine)
				if cleared, err := f.e.completeRepairsOp(); err != nil || !slices.Equal(cleared, []string{engine}) || f.reported(engine) || !emitted(engine) {
					t.Fatalf("C4 %s", plain(err))
				}
				f.free(engine)
				f.load() // the next launch
				f.e.restoreAllOp(context.Background())
				f.turnedOff(engine, another(engine))
				if err := f.e.startOp(context.Background(), engine, startOpts{}); err != nil || !f.serving(engine) || f.intent(engine) != "on" {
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
		awaitOp(t, "the holder", func() bool { return f.flag("held") })
		emitted := f.states()
		cleared, err := f.e.completeRepairsOp()
		if !slices.Equal(cleared, names[1:len(names)-1]) {
			t.Fatalf("C8 %d cleared", len(cleared))
		}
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

const (
	intentFile  = "engine-state.json"
	emptyIntent = `{"engines":{}}`
)

// awaiting leaves engine with a repair that the current boot can complete.
func (f *opFix) awaiting(engine string) {
	f.t.Helper()
	f.unfinished(engine)
	f.repaired(engine, repairRestart)
	f.earlierBoot(engine)
}

func TestInstallOpRepairSavesOff(t *testing.T) {
	// An intent that is not saved, in a store that is fine, leaves the block.
	t.Run("not-saved", func(t *testing.T) {
		f := newOpFix(t)
		f.want("lmstudio", "on")
		f.unfinished("lmstudio")
		f.earlierBoot("lmstudio")
		f.awaiting("omlx")
		if os.Chmod(f.base, 0o500) != nil {
			t.Fatal("fixture")
		}
		t.Cleanup(func() { _ = os.Chmod(f.base, 0o700) })
		got, err := f.e.repairOp("lmstudio")
		cleared, completeErr := f.e.completeRepairsOp()
		saveErr := f.e.savesOff("lmstudio")()
		if os.Chmod(f.base, 0o700) != nil {
			t.Fatal("fixture")
		}
		// The chmod also stops the record save, so only this shows that the
		// failed intent save is reported.
		if saveErr == nil || errors.Is(saveErr, enginecoord.ErrBusy) {
			t.Fatalf("N0 %s", plain(saveErr))
		}
		if err == nil || got != (enginecoord.RepairResult{}) || f.phase("lmstudio") != "effects" {
			t.Fatalf("N1 %d %s %s", got.Outcome, f.phase("lmstudio"), plain(err))
		}
		if completeErr == nil || len(cleared) != 0 || f.phase("omlx") != "repair" || f.intent("lmstudio") != "on" {
			t.Fatalf("N2 %s %s", f.phase("omlx"), plain(completeErr))
		}
		f.repaired("lmstudio", repairDone)
		if f.intent("lmstudio") != "off" {
			t.Fatal("N3 the intent is not off")
		}
	})
	// A damaged intent store can turn nothing on, so it does not hold the repair.
	for _, how := range []string{"unreadable", "marker"} {
		t.Run("damaged-"+how, func(t *testing.T) {
			f := newOpFix(t)
			f.awaiting("lmstudio")
			f.damageSave(intentFile, how)
			before := f.saved()
			cleared, err := f.e.completeRepairsOp()
			if err != nil || !slices.Equal(cleared, []string{"lmstudio"}) || f.saved() != before || f.ran() {
				t.Fatalf("N4 %d %s", len(cleared), plain(err))
			}
			f.unfinished("omlx")
			f.earlierBoot("omlx")
			f.repaired("omlx", repairDone)
			if f.saved() != before {
				t.Fatal("N5 the damaged store changed")
			}
		})
	}
}

func TestInstallOpIntentProof(t *testing.T) {
	f := newOpFix(t)
	f.damageSave(intentFile, "marker")
	_, missing := enginecoord.Read(f.base, enginecoord.DesiredState)
	for i, c := range []struct {
		data    []byte
		err     error
		damaged bool
	}{
		{nil, missing, true},
		{[]byte("damaged"), nil, true},
		{[]byte(emptyIntent), nil, false},
		{nil, nil, false},
		{nil, syscall.EIO, false},
		{nil, enginecoord.ErrBusy, false},
		{nil, enginecoord.ErrUncertain, false},
		{nil, errors.Join(missing, syscall.EIO), false},
	} {
		damaged, err := intentProof(c.data, c.err)
		wantErr := c.err
		if c.damaged {
			wantErr = nil
		}
		if damaged != c.damaged || !errors.Is(err, wantErr) {
			t.Errorf("case %d answered %t %s", i, damaged, plain(err))
		}
	}
}

func TestInstallOpResetIntent(t *testing.T) {
	const valid = `{"engines":{"ollama":true}}`
	write := func(f *opFix, data string) {
		f.damageSave(intentFile, "unreadable")
		if os.WriteFile(f.base+"/"+intentFile, []byte(data), 0o600) != nil {
			f.t.Fatal("fixture")
		}
	}
	shared := newOpFix(t)
	for name, data := range map[string]string{
		"empty":     "",
		"cut":       `{"engines":{`,
		"duplicate": `{"engines":{"a":true,"a":false}}`,
		"type":      `{"engines":{"a":1}}`,
		"trailing":  emptyIntent + "x",
		"not-utf8":  "{\"engines\":{\"\xff\":true}}",
		"missing":   "(missing)",
	} {
		t.Run(name, func(t *testing.T) {
			sub := *shared
			f := &sub
			f.t = t
			if data == "(missing)" {
				f.damageSave(intentFile, "marker")
			} else {
				write(f, data)
			}
			replaced, err := f.e.resetIntentOp()
			if err != nil || !replaced || f.saved() != emptyIntent {
				t.Fatalf("X1 %t %s", replaced, plain(err))
			}
			if replaced, err := f.e.resetIntentOp(); err != nil || replaced {
				t.Fatalf("X2 %t %s", replaced, plain(err))
			}
		})
	}
	t.Run("kept", func(t *testing.T) {
		f := newOpFix(t)
		path := f.base + "/" + intentFile
		if replaced, err := f.e.resetIntentOp(); err != nil || replaced || exists(path) {
			t.Fatalf("X3 first absence %t %s", replaced, plain(err))
		}
		write(f, valid)
		if replaced, err := f.e.resetIntentOp(); err != nil || replaced || f.saved() != valid {
			t.Fatalf("X4 valid %t %s", replaced, plain(err))
		}
		write(f, "damaged")
		if os.Chmod(path, 0o644) != nil {
			t.Fatal("fixture")
		}
		if replaced, err := f.e.resetIntentOp(); !errors.Is(err, enginecoord.ErrUnsafe) || replaced || f.saved() != "damaged" {
			t.Fatalf("X5 unsafe %t %s", replaced, plain(err))
		}
	})
	// Another process made the store readable between the look and the write.
	t.Run("changed", func(t *testing.T) {
		f := newOpFix(t)
		write(f, "damaged")
		reached := false
		installOpPoint = func(p string) {
			if p == "resetting" {
				reached = true
				write(f, valid)
			}
		}
		if replaced, err := f.e.resetIntentOp(); err != nil || replaced || !reached || f.saved() != valid {
			t.Fatalf("X6 %t %t %s", replaced, reached, plain(err))
		}
	})
	// One busy window shared by the three readers of the intent store.
	t.Run("busy", func(t *testing.T) {
		f := newLifeFix(t)
		f.started("ollama")
		f.awaiting("lmstudio")
		write(f, "damaged")
		holder, err := enginecoord.TryLock(f.base, enginecoord.DesiredState)
		if err != nil {
			t.Fatal("hold the store")
		}
		var stopErr, resetErr, completeErr error
		var replaced bool
		var cleared []string
		var wg sync.WaitGroup
		wg.Add(3)
		go func() { defer wg.Done(); stopErr = f.e.stopOp("ollama") }()
		go func() { defer wg.Done(); replaced, resetErr = f.e.resetIntentOp() }()
		go func() { defer wg.Done(); cleared, completeErr = f.e.completeRepairsOp() }()
		wg.Wait()
		if holder.Close() != nil {
			t.Fatal("release the store")
		}
		if !errors.Is(stopErr, enginecoord.ErrBusy) || !f.serving("ollama") || strings.Contains(f.seen(), "signal-") {
			t.Fatalf("B1 %s %s", f.seen(), plain(stopErr))
		}
		if !errors.Is(resetErr, enginecoord.ErrBusy) || replaced || f.saved() != "damaged" {
			t.Fatalf("B2 %t %s", replaced, plain(resetErr))
		}
		if !errors.Is(completeErr, enginecoord.ErrBusy) || len(cleared) != 0 || f.phase("lmstudio") != "repair" {
			t.Fatalf("B3 %s %s", f.phase("lmstudio"), plain(completeErr))
		}
		if replaced, err := f.e.resetIntentOp(); err != nil || !replaced || !f.serving("ollama") {
			t.Fatalf("B4 %t %s", replaced, plain(err))
		}
		if err := f.e.startOp(context.Background(), "ollama", startOpts{}); err != nil || f.intent("ollama") != "on" {
			t.Fatalf("B5 %s", plain(err))
		}
		if err := f.e.stopOp("ollama"); err != nil || f.intent("ollama") != "off" {
			t.Fatalf("B6 %s", plain(err))
		}
	})
}
