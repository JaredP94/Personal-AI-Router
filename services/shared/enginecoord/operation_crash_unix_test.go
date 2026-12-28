// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package enginecoord

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
)

const (
	operationRole = "operation"

	pointBegun       = "begun"
	pointEffects     = "effects"
	pointFinished    = "finished"
	pointFinishFault = "finish-fault:" // followed by the failing store stage
)

// TestOperationProcess is a manager on the production API that stops at a point.
func TestOperationProcess(t *testing.T) {
	if os.Getenv(modelRoleEnv) != operationRole {
		return
	}
	root, engine := os.Getenv(modelRootEnv), engineByName(os.Getenv(modelEngineEnv))
	point := os.Getenv(modelPointEnv)
	pause := func() {
		fmt.Println("model at " + point)
		// Wait to be killed; a lost parent must not let the manager continue.
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(3)
	}
	if stage, ok := strings.CutPrefix(point, pointRepair); ok {
		repairUntil(t, root, engine, storeStage(stage), pause)
		t.Fatal("point was not reached")
	}
	if stage, ok := strings.CutPrefix(point, pointReset); ok {
		resetUntil(t, root, storeStage(stage), pause)
		t.Fatal("point was not reached")
	}
	if stage, ok := strings.CutPrefix(point, pointFinishRepair); ok {
		finishByRepairUntil(t, root, engine, storeStage(stage), pause)
		t.Fatal("point was not reached")
	}
	if stage, ok := strings.CutPrefix(point, pointFinishComplete); ok {
		finishByCompleteUntil(t, root, engine, storeStage(stage), pause)
		t.Fatal("point was not reached")
	}
	if point == pointHold {
		lock, err := TryLock(root, engine)
		must(t, err)
		defer func() { _ = lock.Close() }()
		pause()
	}
	held := openEngine(t, root, engine)
	op, err := held.Begin(Kind(os.Getenv(modelKindEnv)))
	must(t, err)
	switch point {
	case pointBegun:
		pause()
	case pointFirstSave:
		held.update = func(parent string, r Resource, change func([]byte) ([]byte, error)) error {
			_, err := transactStoreWithProbe(parent, r, change, func(stage storeStage) error {
				if stage == renameTemp {
					pause()
				}
				return nil
			})
			return err
		}
	}
	must(t, op.Effects())
	if point == pointEffects {
		pause()
	}
	if stage, ok := strings.CutPrefix(point, pointFinishFault); ok {
		reached := failSaves(held, storeStage(stage), errors.New("synthetic filesystem failure"))
		if op.Finish() == nil || !*reached {
			t.Fatal("finish did not fail")
		}
		pause()
	}
	must(t, op.Finish())
	if point == pointFinished {
		pause()
	}
	t.Fatal("point was not reached")
}

func killOperationAt(t *testing.T, root string, engine Resource, kind Kind, point string) {
	t.Helper()
	cmd, err := modelCommand(operationRole, root, engine, string(kind), point, 0)
	must(t, err)
	cmd.Args[1] = "-test.run=^TestOperationProcess$"
	killAt(t, cmd, point)
}

// assertBlocked expects every use of engine to be refused and nothing saved.
func assertBlocked(t *testing.T, root string, engine Resource, boot string) {
	t.Helper()
	data := readRecord(t, root, engine)
	record, err := decodeRecord([]byte(data), engineNames[engine])
	must(t, err)
	if record.Phase != phaseEffects || record.Boot != boot {
		t.Errorf("record is %s of boot %s", record.Phase, record.Boot)
	}
	held := openEngine(t, root, engine)
	defer func() { must(t, held.Close()) }()
	if err := held.Unfinished(); !errors.Is(err, ErrUnfinished) {
		t.Errorf("engine is not blocked: %v", err)
	}
	for _, kind := range kinds {
		wantRefusedBegin(t, held, kind, ErrUnfinished)
	}
	assertRecord(t, root, engine, data)
}

func assertClear(t *testing.T, root string, engine Resource) {
	t.Helper()
	held := openEngine(t, root, engine)
	defer func() { must(t, held.Close()) }()
	if err := held.Unfinished(); err != nil {
		t.Errorf("engine is blocked: %v", err)
	}
	for _, kind := range kinds {
		// A new holder each time, since one operation may be open.
		must(t, held.Close())
		held = openEngine(t, root, engine)
		if op, err := held.Begin(kind); err != nil || op.Retry() {
			t.Errorf("%s is not a fresh operation: %v", kind, err)
		}
	}
}

func TestCrashedOperation(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	boot := currentBoot(t)
	for _, engine := range engines {
		for _, kind := range kinds {
			for _, point := range []string{pointBegun, pointEffects, pointFinished} {
				t.Run(engineNames[engine]+"/"+string(kind)+"/"+point, func(t *testing.T) {
					t.Parallel()
					root := testParent(t)
					killOperationAt(t, root, engine, kind, point)
					if point == pointEffects {
						assertBlocked(t, root, engine, boot)
						return
					}
					if point == pointBegun {
						assertRecord(t, root, engine, "")
					}
					assertClear(t, root, engine)
				})
			}
		}
	}
}

func TestCrashedFirstSave(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	for _, engine := range engines {
		t.Run(engineNames[engine], func(t *testing.T) {
			t.Parallel()
			root := testParent(t)
			killOperationAt(t, root, engine, Install, pointFirstSave)
			if held, err := OpenEngine(root, engine); held != nil || !errors.Is(err, ErrUncertain) {
				t.Errorf("interrupted first save was not uncertain: %v", err)
			}
			closeLock(t, acquire(t, root, engine))
			for _, other := range engines {
				if other != engine {
					run(t, root, other, Install, false)
				}
			}
		})
	}
}

// A blocked engine does not hold up another.
func TestCrashedEngineBlocksOnlyItself(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	boot := currentBoot(t)
	for _, engine := range engines {
		t.Run(engineNames[engine], func(t *testing.T) {
			t.Parallel()
			root := testParent(t)
			killOperationAt(t, root, engine, Install, pointEffects)
			for _, other := range engines {
				if other != engine {
					run(t, root, other, Uninstall, false)
				}
			}
			assertBlocked(t, root, engine, boot)
		})
	}
}

func TestCrashedRetry(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	boot := currentBoot(t)
	for _, engine := range []Resource{Ollama, LlamaCPP} {
		for _, kind := range kinds {
			t.Run(engineNames[engine]+"/"+string(kind), func(t *testing.T) {
				t.Parallel()
				root := testParent(t)
				putRecord(t, root, engine, recordBytes(engine, kindInstall, earlierBootID, phaseEffects))
				killOperationAt(t, root, engine, kind, pointEffects)
				assertBlocked(t, root, engine, boot)
			})
		}
	}
}

// Another process reads what a failed Finish left as unfinished or finished.
func TestCrashedAfterFailedFinish(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	boot := currentBoot(t)
	for _, stage := range saveStages {
		if stage == createMarker {
			continue
		}
		t.Run(string(stage), func(t *testing.T) {
			t.Parallel()
			root := testParent(t)
			killOperationAt(t, root, Ollama, Install, pointFinishFault+string(stage))
			if stage == syncPublication || stage == releaseLock {
				assertClear(t, root, Ollama)
				return
			}
			assertBlocked(t, root, Ollama, boot)
		})
	}
}
