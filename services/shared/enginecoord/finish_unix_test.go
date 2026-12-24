// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package enginecoord

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Each is followed by a store stage.
const (
	pointReset          = "reset:"
	pointFinishRepair   = "finish:repair:"
	pointFinishComplete = "finish:complete:"
)

const (
	intentOn      = `{"engines":{"lmstudio":true}}`
	intentOff     = `{"engines":{"lmstudio":false}}`
	damagedStore  = "damaged"
	replacedStore = "replaced"
	absentStore   = "(absent)"
)

func isDamaged(data []byte) bool { return string(data) == damagedStore }

func desiredPath(root string) string { return filepath.Join(root, "engine-state.json") }

func putDesired(t *testing.T, root, data string) {
	t.Helper()
	bytes := []byte(data)
	if data == absentStore {
		bytes = []byte{}
	}
	must(t, Update(root, DesiredState, func([]byte) ([]byte, error) { return bytes, nil }))
	if data == absentStore {
		must(t, os.Remove(desiredPath(root)))
	}
}

func desired(t *testing.T, root string) string {
	t.Helper()
	data, err := os.ReadFile(desiredPath(root))
	if errors.Is(err, os.ErrNotExist) {
		return absentStore
	}
	must(t, err)
	return string(data)
}

// saveOff is the hook of a manager that turns the engine off.
func saveOff(root string) func() error {
	return func() error {
		return Update(root, DesiredState, func([]byte) ([]byte, error) { return []byte(intentOff), nil })
	}
}

func pauseAt(stage storeStage, pause func()) func(storeStage) error {
	return func(at storeStage) error {
		if at == stage {
			pause()
		}
		return nil
	}
}

func resetUntil(t *testing.T, root string, stage storeStage, pause func()) {
	t.Helper()
	_, err := resetStore(root, DesiredState, []byte(replacedStore), isDamaged, pauseAt(stage, pause))
	must(t, err)
}

func finishByRepairUntil(t *testing.T, root string, engine Resource, stage storeStage, pause func()) {
	t.Helper()
	_, err := repairWith(root, engine, saveOff(root), func(held *EngineLock) {
		held.update = func(parent string, r Resource, change func([]byte) ([]byte, error)) error {
			return transactRepair(parent, r, change, pauseAt(stage, pause))
		}
	})
	must(t, err)
}

func finishByCompleteUntil(t *testing.T, root string, engine Resource, stage storeStage, pause func()) {
	t.Helper()
	held := openEngine(t, root, engine)
	held.update = func(parent string, r Resource, change func([]byte) ([]byte, error)) error {
		_, err := transactStoreWithProbe(parent, r, change, pauseAt(stage, pause))
		return err
	}
	_, err := held.CompleteRepair(saveOff(root))
	must(t, err)
}

var (
	missingStages = []storeStage{syncMarker, syncControl, syncDataDirectory, writeTemp, syncTemp, closeTemp,
		renameTemp, syncPublication, releaseLock}
	writeStages = append([]storeStage{syncCurrent}, missingStages...)
)

func TestFailedHookLeavesTheEngineBlocked(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	refused := errors.New("intent was not saved")
	refuse := func() error { return refused }
	for _, phase := range []string{repairPhase, phaseEffects} {
		data := recordBytes(LMStudio, kindInstall, earlierBootID, phase)
		root := testParent(t)
		putRecord(t, root, LMStudio, data)
		got, err := Repair(root, LMStudio, refuse)
		if !errors.Is(err, refused) || got != (RepairResult{}) || storeFile(t, root, LMStudio) != data {
			t.Errorf("repair from %s with a failed hook: %v %v", phase, got.Outcome, err)
		}
		wantRepair(t, root, LMStudio, done)
	}
	data := recordBytes(LMStudio, kindInstall, earlierBootID, repairPhase)
	root, held := openWith(t, LMStudio, data)
	cleared, err := held.CompleteRepair(refuse)
	if cleared || !errors.Is(err, refused) || storeFile(t, root, LMStudio) != data {
		t.Errorf("completion with a failed hook: %t %v", cleared, err)
	}
	if !errors.Is(held.Unfinished(), ErrUnfinished) {
		t.Error("engine is not blocked")
	}
	if cleared, err := held.CompleteRepair(noHook); !cleared || err != nil {
		t.Errorf("completion after a failed hook: %t %v", cleared, err)
	}
}

// A repair killed anywhere in its finishing write has saved the hook already.
func TestKilledFinishKeepsTheHookSave(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	now := currentBoot(t)
	for _, point := range []string{pointFinishRepair, pointFinishComplete} {
		for _, stage := range writeStages {
			t.Run(point+string(stage), func(t *testing.T) {
				root := testParent(t)
				putRecord(t, root, LMStudio, recordBytes(LMStudio, kindInstall, earlierBootID, repairPhase))
				putDesired(t, root, intentOn)
				killOperationAt(t, root, LMStudio, Install, point+string(stage))
				if desired(t, root) != intentOff {
					t.Error("the hook save is missing")
				}
				switch record := savedRecord(t, root, LMStudio); record.Phase {
				case repairPhase:
					wantRecord(t, root, LMStudio, Install, earlierBootID, repairPhase)
					wantRepair(t, root, LMStudio, done)
				case phaseFinished:
					if record.Boot == now {
						t.Error("finishing changed the boot")
					}
					wantRepair(t, root, LMStudio, notNeeded)
				default:
					t.Errorf("record is %s", record.Phase)
				}
				assertClear(t, root, LMStudio)
			})
		}
	}
}

func TestStoreMissingIsProofOnlyAlone(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	root := testParent(t)
	putDesired(t, root, absentStore)
	_, err := Read(root, DesiredState)
	if !IsStoreMissing(err) {
		t.Errorf("missing data is not reported: %v", err)
	}
	for _, other := range []error{nil, ErrUncertain, ErrBusy, syscall.EIO, errors.Join(err, syscall.EIO)} {
		if IsStoreMissing(other) {
			t.Errorf("taken for missing data: %v", other)
		}
	}
}

func TestResetDamaged(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	for name, c := range map[string]struct {
		before, after string
		replaced      bool
	}{
		"damaged":       {damagedStore, replacedStore, true},
		"data missing":  {absentStore, replacedStore, true},
		"accepted":      {intentOn, intentOn, false},
		"first absence": {"", absentStore, false},
	} {
		t.Run(name, func(t *testing.T) {
			root := testParent(t)
			if c.before != "" {
				putDesired(t, root, c.before)
			}
			replaced, err := ResetDamaged(root, DesiredState, []byte(replacedStore), isDamaged)
			if err != nil || replaced != c.replaced {
				t.Errorf("reset answered %t %v", replaced, err)
			}
			if desired(t, root) != c.after {
				t.Error("store is not as expected")
			}
		})
	}
	t.Run("fault", func(t *testing.T) {
		for _, before := range []string{damagedStore, absentStore} {
			stages := writeStages
			if before == absentStore {
				stages = missingStages
			}
			for _, stage := range stages {
				root := testParent(t)
				putDesired(t, root, before)
				reached := false
				replaced, err := resetStore(root, DesiredState, []byte(replacedStore), isDamaged, func(at storeStage) error {
					if at != stage {
						return nil
					}
					reached = true
					return syscall.EIO
				})
				if !reached || replaced || !errors.Is(err, syscall.EIO) {
					t.Errorf("fault at %s, reached %t, answered %t %v", stage, reached, replaced, err)
				}
				published := stage == syncPublication || stage == releaseLock
				if !published && desired(t, root) != before {
					t.Errorf("fault at %s changed the store", stage)
				}
				if published && !errors.Is(err, ErrUncertain) {
					t.Errorf("fault at %s is not uncertain: %v", stage, err)
				}
			}
		}
	})
	t.Run("unsafe", func(t *testing.T) {
		root := testParent(t)
		putDesired(t, root, damagedStore)
		must(t, os.Chmod(desiredPath(root), 0o644))
		replaced, err := ResetDamaged(root, DesiredState, []byte(replacedStore), isDamaged)
		if replaced || !errors.Is(err, ErrUnsafe) || desired(t, root) != damagedStore {
			t.Errorf("reset of an unsafe store: %t %v", replaced, err)
		}
	})
	t.Run("busy", func(t *testing.T) {
		root := testParent(t)
		putDesired(t, root, damagedStore)
		setStoreWait(t, 50*time.Millisecond)
		lock, err := TryLock(root, DesiredState)
		must(t, err)
		defer func() { must(t, lock.Close()) }()
		replaced, err := ResetDamaged(root, DesiredState, []byte(replacedStore), isDamaged)
		if replaced || !errors.Is(err, ErrBusy) || desired(t, root) != damagedStore {
			t.Errorf("reset of a busy store: %t %v", replaced, err)
		}
	})
	t.Run("other resources", func(t *testing.T) {
		for _, resource := range []Resource{SettingsJournal, lmStudioRecord, LMStudio} {
			root := testParent(t)
			replaced, err := ResetDamaged(root, resource, []byte(replacedStore), isDamaged)
			if replaced || !errors.Is(err, ErrUnsafe) {
				t.Errorf("resource %d was reset: %t %v", resource, replaced, err)
			}
		}
		root := testParent(t)
		must(t, Update(root, SettingsJournal, func([]byte) ([]byte, error) { return []byte(damagedStore), nil }))
		replaced, err := ResetDamaged(root, SettingsJournal, []byte(replacedStore), isDamaged)
		got, readErr := Read(root, SettingsJournal)
		if replaced || !errors.Is(err, ErrUnsafe) || readErr != nil || string(got) != damagedStore {
			t.Errorf("the settings journal was reset: %t %v %v", replaced, err, readErr)
		}
	})
}

func TestKilledResetCanBeRepeated(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	for _, before := range []string{damagedStore, absentStore} {
		stages := writeStages
		if before == absentStore {
			stages = missingStages
		}
		for _, stage := range stages {
			t.Run(before+" at "+string(stage), func(t *testing.T) {
				root := testParent(t)
				putDesired(t, root, before)
				killOperationAt(t, root, LMStudio, Install, pointReset+string(stage))
				if got := desired(t, root); got != before && got != replacedStore {
					t.Error("killed reset left other data")
				}
				was := desired(t, root)
				replaced, err := ResetDamaged(root, DesiredState, []byte(replacedStore), isDamaged)
				if err != nil || replaced != (was != replacedStore) || desired(t, root) != replacedStore {
					t.Errorf("reset after a kill: %t %v", replaced, err)
				}
			})
		}
	}
}
