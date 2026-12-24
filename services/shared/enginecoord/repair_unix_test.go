// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package enginecoord

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	pointRepair = "repair:" // followed by the store stage of the repair write
	pointHold   = "hold"    // holds the engine lock and writes nothing
)

var (
	notNeeded     = RepairResult{Outcome: RepairNotNeeded}
	done          = RepairResult{Outcome: RepairDone}
	restartNeeded = RepairResult{Outcome: RepairRestartNeeded}
	reinstall     = RepairResult{Outcome: RepairReinstall}
	reinstallLate = RepairResult{Outcome: RepairReinstall, RestartFirst: true}
)

func noHook() error { return nil }

func retries(engine Resource) bool { return engine == Ollama || engine == LlamaCPP }

func wantRepair(t *testing.T, root string, engine Resource, want RepairResult) {
	t.Helper()
	got, err := Repair(root, engine, noHook)
	if err != nil || got != want {
		t.Errorf("repair of engine %d is %v %v with error %v, want %v %v",
			engine, got.Outcome, got.RestartFirst, err, want.Outcome, want.RestartFirst)
	}
}

func storeFile(t *testing.T, root string, engine Resource) string {
	t.Helper()
	data, err := os.ReadFile(recordPath(root, engine))
	if errors.Is(err, os.ErrNotExist) {
		return "(absent)"
	}
	must(t, err)
	return string(data)
}

func savedRecord(t *testing.T, root string, engine Resource) operationRecord {
	t.Helper()
	record, err := decodeRecord([]byte(storeFile(t, root, engine)), engineNames[engine])
	if err != nil || record == nil {
		t.Fatalf("no readable record of engine %d", engine)
	}
	return *record
}

func wantRecord(t *testing.T, root string, engine Resource, kind Kind, boot, phase string) {
	t.Helper()
	r := savedRecord(t, root, engine)
	if r.Kind != kind || r.Boot != boot || r.Phase != phase {
		t.Errorf("engine %d record is %s %s with current boot %t, want %s %s",
			engine, r.Kind, r.Phase, r.Boot == boot, kind, phase)
	}
}

// removeData leaves a store that was initialized and has no data.
func removeData(t *testing.T, root string, engine Resource) {
	t.Helper()
	namespace, err := namespaceOf(engine)
	must(t, err)
	putRecord(t, root, engine, "")
	_, err = Read(root, namespace.record)
	must(t, err)
	must(t, os.Remove(recordPath(root, engine)))
}

func TestRepairOutcomes(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		root := testParent(t)
		for _, engine := range engines {
			if _, err := Repair(root, engine, noHook); !errors.Is(err, ErrUnsupported) {
				t.Errorf("engine %d was not refused on an unsupported volume: %v", engine, err)
			}
		}
		return
	}
	now := currentBoot(t)
	type wanted struct {
		result RepairResult
		phase  string // "" means the bytes stay as they are
	}
	for _, engine := range engines {
		late, early := wanted{reinstallLate, ""}, wanted{reinstall, ""}
		if !retries(engine) {
			late, early = wanted{restartNeeded, repairPhase}, wanted{done, finishedPhase}
		}
		for name, c := range map[string]struct {
			kind, boot, phase string
			want              wanted
		}{
			"no record":               {want: wanted{notNeeded, ""}},
			"finished this boot":      {kindInstall, now, phaseFinished, wanted{notNeeded, ""}},
			"finished earlier boot":   {kindUninstall, earlierBootID, phaseFinished, wanted{notNeeded, ""}},
			"effects this boot":       {kindInstall, now, phaseEffects, late},
			"effects earlier boot":    {kindUninstall, earlierBootID, phaseEffects, early},
			"repair this boot":        {kindUninstall, now, repairPhase, wanted{restartNeeded, ""}},
			"repair earlier boot":     {kindInstall, earlierBootID, repairPhase, wanted{done, finishedPhase}},
			"own kind this boot":      {string(repairKind), now, repairPhase, wanted{restartNeeded, ""}},
			"own kind earlier boot":   {string(repairKind), earlierBootID, repairPhase, wanted{done, finishedPhase}},
			"own kind after a repair": {string(repairKind), earlierBootID, phaseFinished, wanted{notNeeded, ""}},
		} {
			t.Run(engineNames[engine]+" "+name, func(t *testing.T) {
				root := testParent(t)
				before := "(absent)"
				if c.phase != "" {
					before = recordBytes(engine, c.kind, c.boot, c.phase)
					putRecord(t, root, engine, before)
				}
				calls := 0
				got, err := Repair(root, engine, func() error {
					calls++
					if storeFile(t, root, engine) != before {
						t.Error("record was saved before the hook")
					}
					return nil
				})
				if err != nil || got != c.want.result {
					t.Errorf("repair answered %v %v %v", got.Outcome, got.RestartFirst, err)
				}
				want := 0
				if c.want.phase == finishedPhase {
					want = 1
				}
				if calls != want {
					t.Errorf("hook was called %d times, want %d", calls, want)
				}
				switch c.want.phase {
				case "":
					if got := storeFile(t, root, engine); got != before {
						t.Error("record was changed")
					}
					return
				case repairPhase:
					wantRecord(t, root, engine, Kind(c.kind), now, repairPhase)
				case finishedPhase:
					wantRecord(t, root, engine, Kind(c.kind), c.boot, phaseFinished)
				}
				if savedRecord(t, root, engine).Operation != sampleOperationID {
					t.Error("operation id was not kept")
				}
			})
		}
	}
}

func damagedRecords(engine Resource) map[string]string {
	good := recordBytes(engine, kindInstall, earlierBootID, phaseEffects)
	other := Ollama
	if engine == Ollama {
		other = LlamaCPP
	}
	return map[string]string{
		"empty":            "",
		"cut":              good[:len(good)-1],
		"wrong engine":     recordBytes(other, kindInstall, earlierBootID, phaseEffects),
		"invalid boot":     strings.Replace(good, earlierBootID, "1766448000", 1),
		"unknown phase":    recordBytes(engine, kindInstall, earlierBootID, "reserved"),
		"own kind effects": recordBytes(engine, string(repairKind), earlierBootID, phaseEffects),
		"data missing":     "(absent)",
	}
}

func putDamaged(t *testing.T, root string, engine Resource, data string) {
	t.Helper()
	if data == "(absent)" {
		removeData(t, root, engine)
		return
	}
	putRecord(t, root, engine, data)
}

func TestRepairDamagedRecord(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	now := currentBoot(t)
	for _, engine := range engines {
		for name, data := range damagedRecords(engine) {
			t.Run(engineNames[engine]+" "+name, func(t *testing.T) {
				root := testParent(t)
				putDamaged(t, root, engine, data)
				namespace, err := namespaceOf(engine)
				must(t, err)
				// Read and Update keep their old answers.
				got, readErr := Read(root, namespace.record)
				missing := data == "(absent)"
				if missing != errors.Is(readErr, ErrUncertain) || !missing && string(got) != data {
					t.Errorf("read answered %d bytes and %v", len(got), readErr)
				}
				called := false
				updateErr := Update(root, namespace.record, func([]byte) ([]byte, error) { called = true; return nil, nil })
				if missing && (called || !errors.Is(updateErr, ErrUncertain)) {
					t.Errorf("update of a store without data called %t, error %v", called, updateErr)
				}
				if held, err := OpenEngine(root, engine); held != nil || !errors.Is(err, ErrUncertain) {
					t.Errorf("damaged record did not block: %v", err)
				}
				got2, err := Repair(root, engine, func() error { t.Error("hook for a damaged record"); return nil })
				if err != nil || got2 != restartNeeded {
					t.Errorf("repair of a damaged record answered %v %v", got2.Outcome, err)
				}
				wantRecord(t, root, engine, repairKind, now, repairPhase)
				after := storeFile(t, root, engine)
				if after != "(absent)" && strings.Contains(after, sampleOperationID) {
					t.Error("repair kept the unreadable operation id")
				}
				wantRepair(t, root, engine, restartNeeded)
				if storeFile(t, root, engine) != after {
					t.Error("second repair changed the record")
				}
			})
		}
	}
}

func TestRepairAfterKilledFirstSave(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	for _, engine := range engines {
		root := testParent(t)
		killOperationAt(t, root, engine, Install, pointFirstSave)
		if held, err := OpenEngine(root, engine); held != nil || !errors.Is(err, ErrUncertain) {
			t.Errorf("killed first save did not block: %v", err)
		}
		wantRepair(t, root, engine, restartNeeded)
		wantRecord(t, root, engine, repairKind, currentBoot(t), repairPhase)
	}
}

// snapshot is every entry below root, with mode and contents.
func snapshot(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	must(t, filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "%s %v", path, info.Mode())
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			fmt.Fprintf(&b, " %x", data)
		}
		b.WriteByte('\n')
		return nil
	}))
	return b.String()
}

func TestRepairLeavesOtherFaultsAlone(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	marker := func(root string, engine Resource) string {
		return filepath.Join(root, controlName, filepath.Base(recordPath(root, engine))+".initialized")
	}
	// Each fault leaves a record that would otherwise be repaired.
	faults := map[string]func(t *testing.T, root string, engine Resource){
		"data mode": func(t *testing.T, root string, engine Resource) {
			must(t, os.Chmod(recordPath(root, engine), 0o644))
		},
		"data link count": func(t *testing.T, root string, engine Resource) {
			must(t, os.Link(recordPath(root, engine), filepath.Join(root, "second")))
		},
		"data symlink": func(t *testing.T, root string, engine Resource) {
			must(t, os.Rename(recordPath(root, engine), filepath.Join(root, "moved")))
			must(t, os.Symlink("moved", recordPath(root, engine)))
		},
		"data type": func(t *testing.T, root string, engine Resource) {
			must(t, os.Remove(recordPath(root, engine)))
			must(t, os.Mkdir(recordPath(root, engine), 0o700))
		},
		"marker contents": func(t *testing.T, root string, engine Resource) {
			must(t, os.WriteFile(marker(root, engine), []byte("x"), 0o600))
		},
		"engine folder is a file": func(t *testing.T, root string, engine Resource) {
			must(t, os.WriteFile(filepath.Join(root, engineNames[engine]), nil, 0o600))
		},
		"engine folder is a link": func(t *testing.T, root string, engine Resource) {
			must(t, os.Symlink(".", filepath.Join(root, engineNames[engine])))
		},
	}
	for name, fault := range faults {
		t.Run(name, func(t *testing.T) {
			for _, data := range []string{"cut", recordBytes(LMStudio, kindInstall, earlierBootID, phaseEffects)} {
				root := testParent(t)
				putRecord(t, root, LMStudio, data)
				namespace, err := namespaceOf(LMStudio)
				must(t, err)
				_, err = Read(root, namespace.record)
				must(t, err)
				// The engine lock file is coordination, not a change to look for.
				lock, err := TryLock(root, LMStudio)
				must(t, err)
				must(t, lock.Close())
				fault(t, root, LMStudio)
				before := snapshot(t, root)
				got, err := Repair(root, LMStudio, noHook)
				if err == nil || got != (RepairResult{}) {
					t.Errorf("fault was repaired: %v %v", got.Outcome, err)
				}
				if snapshot(t, root) != before {
					t.Error("fault was changed")
				}
			}
		})
	}
	t.Run("not an engine", func(t *testing.T) {
		if _, err := Repair(testParent(t), DesiredState, noHook); !errors.Is(err, ErrUnsafe) {
			t.Errorf("a resource that is no engine: %v", err)
		}
	})
	states := []string{"cut", "(absent)", recordBytes(LMStudio, kindInstall, earlierBootID, phaseEffects)}
	t.Run("no boot identity", func(t *testing.T) {
		for _, data := range states {
			root := testParent(t)
			putDamaged(t, root, LMStudio, data)
			before := storeFile(t, root, LMStudio)
			got, err := repairWith(root, LMStudio, noHook, func(held *EngineLock) {
				held.readBoot = func() (string, error) { return "", errors.New("unreadable") }
			})
			if !errors.Is(err, ErrNoBootID) || got != (RepairResult{}) || storeFile(t, root, LMStudio) != before {
				t.Errorf("repair without a boot identity: %v %v", got.Outcome, err)
			}
		}
	})
	t.Run("read fault", func(t *testing.T) {
		for _, data := range states {
			for _, stage := range []storeStage{syncCurrent, syncMarker, syncControl, syncDataDirectory, releaseLock} {
				if data == "(absent)" && stage != releaseLock {
					continue
				}
				root := testParent(t)
				putDamaged(t, root, LMStudio, data)
				before := storeFile(t, root, LMStudio)
				reached := false
				got, err := repairWith(root, LMStudio, noHook, func(held *EngineLock) {
					held.read = func(parent string, r Resource) ([]byte, error) {
						return transactStoreWithProbe(parent, r, nil, func(at storeStage) error {
							if at != stage {
								return nil
							}
							reached = true
							return syscall.EIO
						})
					}
				})
				if !reached || storeFile(t, root, LMStudio) != before {
					t.Errorf("fault at %s was reached %t and changed the record", stage, reached)
				}
				if !errors.Is(err, syscall.EIO) || got != (RepairResult{}) {
					t.Errorf("fault at %s was repaired: %v %v", stage, got.Outcome, err)
				}
			}
		}
	})
}

func TestRepairNeedsTheEngineLock(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	for _, engine := range engines {
		root := testParent(t)
		putRecord(t, root, engine, "cut")
		cmd, err := modelCommand(operationRole, root, engine, kindInstall, pointHold, 0)
		must(t, err)
		cmd.Args[1] = "-test.run=^TestOperationProcess$"
		release := holdAt(t, cmd, pointHold)
		before := snapshot(t, root)
		got, err := Repair(root, engine, noHook)
		if !errors.Is(err, ErrBusy) || got != (RepairResult{}) {
			t.Errorf("repair under a held engine lock: %v %v", got.Outcome, err)
		}
		if snapshot(t, root) != before {
			t.Error("busy repair changed something")
		}
		release()
		wantRepair(t, root, engine, restartNeeded)
	}
}

// holdAt returns once a peer reports point, and ends it when called.
func holdAt(t *testing.T, cmd *exec.Cmd, point string) func() {
	t.Helper()
	in, err := cmd.StdinPipe()
	must(t, err)
	out, outWrite, err := os.Pipe()
	must(t, err)
	t.Cleanup(func() { _ = out.Close() })
	cmd.Stdout = outWrite
	err = cmd.Start()
	_ = outWrite.Close()
	must(t, err)
	ended := false
	end := func() {
		if !ended {
			ended = true
			_ = in.Close()
			_ = cmd.Process.Kill()
			_ = cmd.Wait() // the kill is the expected end
		}
	}
	t.Cleanup(end)
	want := "model at " + point + "\n"
	got := make([]byte, len(want))
	must(t, out.SetReadDeadline(time.Now().Add(10*time.Second)))
	if _, err := io.ReadFull(out, got); err != nil || string(got) != want {
		t.Fatal("peer did not reach its point")
	}
	return end
}

// Every intermediate state of a repair write blocks and can be repaired again.
func TestKilledRepairStaysBlocked(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	for name, data := range map[string]string{
		"first":            "(absent)",
		"replacing damage": "cut",
		"replacing record": recordBytes(LMStudio, kindInstall, currentBoot(t), phaseEffects),
	} {
		stages := []storeStage{syncMarker, syncControl, syncDataDirectory, writeTemp, syncTemp, closeTemp,
			renameTemp, syncPublication, releaseLock}
		if data != "(absent)" {
			stages = append([]storeStage{syncCurrent}, stages...)
		}
		for _, stage := range stages {
			t.Run(name+" at "+string(stage), func(t *testing.T) {
				root := testParent(t)
				putDamaged(t, root, LMStudio, data)
				killOperationAt(t, root, LMStudio, Install, pointRepair+string(stage))
				held, err := OpenEngine(root, LMStudio)
				if err == nil {
					if held.Unfinished() == nil {
						t.Error("killed repair left the engine clear")
					}
					must(t, held.Close())
				} else if !errors.Is(err, ErrUncertain) {
					t.Errorf("open after a killed repair: %v", err)
				}
				wantRepair(t, root, LMStudio, restartNeeded)
				wantRecord(t, root, LMStudio, savedRecord(t, root, LMStudio).Kind, currentBoot(t), repairPhase)
			})
		}
	}
}

func repairUntil(t *testing.T, root string, engine Resource, stage storeStage, pause func()) {
	t.Helper()
	_, err := repairWith(root, engine, noHook, func(held *EngineLock) {
		held.update = func(parent string, r Resource, change func([]byte) ([]byte, error)) error {
			return transactRepair(parent, r, change, func(at storeStage) error {
				if at == stage {
					pause()
				}
				return nil
			})
		}
	})
	must(t, err)
}

func TestRepairRecordBlocks(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	for _, engine := range engines {
		for _, boot := range []string{currentBoot(t), earlierBootID} {
			for _, kind := range []string{kindInstall, kindUninstall, string(repairKind)} {
				data := recordBytes(engine, kind, boot, repairPhase)
				root, held := openWith(t, engine, data)
				err := held.Unfinished()
				if !errors.Is(err, ErrUnfinished) || !strings.Contains(fmt.Sprint(err), "restart") {
					t.Errorf("unfinished of a repair record: %v", err)
				}
				for _, k := range kinds {
					wantRefusedBegin(t, held, k, ErrUnfinished)
				}
				wantRefusedBegin(t, held, repairKind, errCallOrder)
				if storeFile(t, root, engine) != data {
					t.Error("refusal changed the record")
				}
				must(t, held.Close())
			}
		}
		_, held := openWith(t, engine, recordBytes(engine, string(repairKind), earlierBootID, phaseFinished))
		wantRefusedBegin(t, held, repairKind, errCallOrder)
		if op, err := held.Begin(Install); err != nil || op.Retry() || held.Unfinished() != nil {
			t.Errorf("after a repair: %v", err)
		}
		must(t, held.Close())
	}
}

func TestCompleteRepair(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	now := currentBoot(t)
	for _, engine := range engines {
		for name, c := range map[string]struct {
			boot, phase string
			cleared     bool
		}{
			"no record":            {},
			"finished":             {earlierBootID, phaseFinished, false},
			"effects this boot":    {now, phaseEffects, false},
			"effects earlier boot": {earlierBootID, phaseEffects, false},
			"repair this boot":     {now, repairPhase, false},
			"repair earlier boot":  {earlierBootID, repairPhase, true},
		} {
			t.Run(engineNames[engine]+" "+name, func(t *testing.T) {
				data := ""
				before := "(absent)"
				if c.phase != "" {
					data = recordBytes(engine, kindInstall, c.boot, c.phase)
					before = data
				}
				root, held := openWith(t, engine, data)
				calls := 0
				cleared, err := held.CompleteRepair(func() error {
					calls++
					if storeFile(t, root, engine) != before {
						t.Error("record was saved before the hook")
					}
					return nil
				})
				if calls != 0 != c.cleared || calls > 1 {
					t.Errorf("hook was called %d times", calls)
				}
				if err != nil || cleared != c.cleared {
					t.Errorf("complete repair answered %t %v", cleared, err)
				}
				if !c.cleared {
					if storeFile(t, root, engine) != before {
						t.Error("record was changed")
					}
					return
				}
				wantRecord(t, root, engine, Install, earlierBootID, phaseFinished)
				if held.Unfinished() != nil {
					t.Error("engine is still blocked")
				}
				if _, err := held.Begin(Install); err != nil {
					t.Errorf("begin after a completed repair: %v", err)
				}
			})
		}
	}
	t.Run("engine folder fault", func(t *testing.T) {
		data := recordBytes(LMStudio, kindInstall, earlierBootID, repairPhase)
		root, held := openWith(t, LMStudio, data)
		must(t, os.WriteFile(filepath.Join(root, "lmstudio"), nil, 0o600))
		if cleared, err := held.CompleteRepair(noHook); cleared || !errors.Is(err, ErrUnsafe) || storeFile(t, root, LMStudio) != data {
			t.Errorf("complete repair over a bad folder: %t %v", cleared, err)
		}
	})
}
