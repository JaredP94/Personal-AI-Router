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
)

var modelKinds = []string{kindInstall, kindUninstall}

// killPoint is what must hold after the manager was killed there.
type killPoint struct {
	name, phase, decision string
}

var killPoints = []killPoint{
	{"K0", "", decisionClear},
	{"K1", phaseReserved, decisionClear},
	{"K2", phaseEffects, decisionBlocked},
	{"K3", phaseEffects, decisionBlocked},
	{"K4", phaseEffects, decisionBlocked},
	{"K5", phaseEffects, decisionBlocked},
	{"K6", phaseEffects, decisionBlocked},
	{"K7", phaseFinished, decisionRetire},
	{"K8", "", decisionClear},
}

// prepareKill leaves root as a manager killed at point leaves it.
func prepareKill(t *testing.T, root string, engine Resource, kind, point string, opts modelOptions) {
	t.Helper()
	if kind == kindUninstall {
		must(t, runOperation(root, engine, kindInstall, opts))
	}
	killManagerAt(t, root, engine, kind, point, opts.lifetime)
}

func assertKilledState(t *testing.T, root string, engine Resource, kind string, point killPoint) {
	t.Helper()
	records, err := loadRecords(root)
	must(t, err)
	if got := records[engineNames[engine]].Phase; got != point.phase {
		t.Errorf("record phase %q, want %q", got, point.phase)
	}
	started := writerStarted(root, engine)
	switch point.name {
	case "K0", "K1", "K2":
		// An uninstall has the lock file of the writer that installed.
		if kind == kindInstall && started {
			t.Error("a writer was started")
		}
		if kind == kindInstall {
			mustBeAbsent(t, stagingDir(root, engine))
			mustBeAbsent(t, installDir(root, engine))
		} else if !installed(root, engine) {
			t.Error("uninstall changed the folder before its effects")
		} else if started && writerAlive(t, root, engine) {
			t.Error("a writer is running")
		}
	case "K3":
		assertStillWriting(t, root, engine, kind)
	default:
		if writerAlive(t, root, engine) {
			t.Error("joined writer is running")
		}
	}
	want := false
	switch {
	case kind == kindInstall:
		want = point.name == "K6" || point.name == "K7" || point.name == "K8"
	default:
		want = point.name < "K5"
	}
	if installed(root, engine) != want {
		t.Errorf("reported installed %v, want %v", !want, want)
	}
}

func TestKilledManager(t *testing.T) {
	for _, kind := range modelKinds {
		for _, point := range killPoints {
			t.Run(kind+"/"+point.name, func(t *testing.T) {
				// Waits on child processes dominate, and each root is separate.
				t.Parallel()
				root := testParent(t)
				if !supportedStoreFixture(t, root) {
					return
				}
				t.Cleanup(func() { stopWriter(t, root, Ollama) })
				prepareKill(t, root, Ollama, kind, point.name, modelOptions{lifetime: sameBootLifetime})
				assertKilledState(t, root, Ollama, kind, point)
				automatic, explicit := successor(t, root, Ollama)
				if automatic != point.decision || explicit != point.decision {
					t.Errorf("successor decided %s and %s, want %s", automatic, explicit, point.decision)
				}
				if point.name == "K7" {
					completeRetirement(t, root, Ollama, kind)
					return
				}
				err := runOperation(root, Ollama, kind, modelOptions{lifetime: sameBootLifetime})
				if point.decision == decisionBlocked {
					if !errors.Is(err, ErrUnfinished) {
						t.Errorf("blocked engine accepted a request: %v", err)
					}
					if point.name == "K3" {
						assertStillWriting(t, root, Ollama, kind)
					}
					return
				}
				// A clear engine accepts a new request. Uninstall needs no rerun
				// after K8, but must still succeed.
				must(t, err)
			})
		}
	}
}

// completeRetirement drops a finished record under the engine lock and repeats
// nothing.
func completeRetirement(t *testing.T, root string, engine Resource, kind string) {
	t.Helper()
	before := writerStarted(root, engine) && writerAlive(t, root, engine)
	lock, err := TryLock(root, engine)
	must(t, err)
	must(t, errors.Join(saveRecord(root, engine, nil, nil), lock.Close()))
	if _, explicit := successor(t, root, engine); explicit != decisionClear {
		t.Errorf("retired engine decided %s", explicit)
	}
	if before || writerAlive(t, root, engine) {
		t.Error("a writer is running")
	}
	records, err := loadRecords(root)
	must(t, err)
	if len(records) != 0 {
		t.Error("finished record was not retired")
	}
	if installed(root, engine) != (kind == kindInstall) {
		t.Error("retirement changed the result")
	}
}

func TestNewRequestRetiresFinishedRecord(t *testing.T) {
	root := testParent(t)
	if !supportedStoreFixture(t, root) {
		return
	}
	t.Cleanup(func() { stopWriter(t, root, Ollama) })
	prepareKill(t, root, Ollama, kindInstall, "K7", modelOptions{lifetime: sameBootLifetime})
	retired := false
	must(t, runOperation(root, Ollama, kindUninstall, modelOptions{lifetime: sameBootLifetime, pause: func(at string) {
		if at == "K0" {
			records, err := loadRecords(root)
			must(t, err)
			retired = len(records) == 0
		}
	}}))
	if !retired {
		t.Error("finished record was not retired before the new request")
	}
	records, err := loadRecords(root)
	must(t, err)
	if len(records) != 0 || installed(root, Ollama) {
		t.Error("new request did not complete")
	}
}

func setRecordedBoot(t *testing.T, root string, engine Resource, boot string) {
	t.Helper()
	records, err := loadRecords(root)
	must(t, err)
	record, ok := records[engineNames[engine]]
	if !ok {
		t.Fatal("no record to change")
	}
	record.Boot = boot
	must(t, saveRecord(root, engine, &record, nil))
}

func assertRecordedBoot(t *testing.T, root string, engine Resource, current string) {
	t.Helper()
	records, err := loadRecords(root)
	must(t, err)
	if record := records[engineNames[engine]]; record.Boot != current || record.Phase != phaseEffects {
		t.Errorf("retry recorded phase %q before its effects, with the new boot: %v", record.Phase, record.Boot == current)
	}
}

// finishAllowedRetry runs an allowed retry to its end over planted leftovers.
func finishAllowedRetry(t *testing.T, root string, engine Resource, kind, current string) {
	t.Helper()
	old, err := loadRecords(root)
	must(t, err)
	// Plant leftovers that a retry must not take over.
	leftovers := []string{filepath.Join(stagingDir(root, engine), "leftover")}
	if kind == kindInstall {
		leftovers = append(leftovers, filepath.Join(installDir(root, engine), "leftover"))
	}
	for _, leftover := range leftovers {
		must(t, os.MkdirAll(filepath.Dir(leftover), 0o700))
		must(t, os.WriteFile(leftover, nil, 0o600))
	}
	recorded := false
	must(t, runOperation(root, engine, kind, modelOptions{lifetime: sameBootLifetime, pause: func(at string) {
		switch at {
		case "K1":
			t.Error("retry saved the reserved phase over an unfinished record")
		case "K2":
			// The new boot value is on record before any effect.
			recorded = true
			assertRecordedBoot(t, root, engine, current)
			records, err := loadRecords(root)
			must(t, err)
			if id := records[engineNames[engine]].Operation; id == "" || id == old[engineNames[engine]].Operation {
				t.Error("retry did not record its own operation")
			}
		}
	}}))
	for _, leftover := range leftovers {
		mustBeAbsent(t, leftover)
	}
	records, err := loadRecords(root)
	must(t, err)
	if !recorded || len(records) != 0 || installed(root, engine) != (kind == kindInstall) {
		t.Errorf("%s %s retry did not finish", engineNames[engine], kind)
	}
}

// A changed boot value stands in for a restart, which only the restart proof
// makes, so that the ordinary suite reaches the retry decision.
func TestChangedBootRetry(t *testing.T) {
	current, err := BootID()
	must(t, err)
	for _, kind := range modelKinds {
		for _, tc := range []struct {
			engine   Resource
			explicit string
		}{
			{Ollama, decisionRetry},
			{LMStudio, decisionBlocked},
		} {
			t.Run(engineNames[tc.engine]+"/"+kind, func(t *testing.T) {
				// Waits on child processes dominate, and each root is separate.
				t.Parallel()
				root := testParent(t)
				if !supportedStoreFixture(t, root) {
					return
				}
				t.Cleanup(func() { stopWriter(t, root, tc.engine) })
				// At K4 the writer is joined, so none is alive.
				prepareKill(t, root, tc.engine, kind, "K4", modelOptions{lifetime: sameBootLifetime})
				setRecordedBoot(t, root, tc.engine, otherBootID)
				automatic, explicit := successor(t, root, tc.engine)
				if automatic != decisionBlocked || explicit != tc.explicit {
					t.Errorf("successor decided %s and %s, want %s and %s", automatic, explicit, decisionBlocked, tc.explicit)
				}
				if tc.explicit == decisionRetry {
					finishAllowedRetry(t, root, tc.engine, kind, current)
				}
			})
		}
	}
}

func TestBlockedEngineDoesNotBlockAnother(t *testing.T) {
	root := testParent(t)
	if !supportedStoreFixture(t, root) {
		return
	}
	t.Cleanup(func() { stopWriter(t, root, Ollama) })
	prepareKill(t, root, Ollama, kindInstall, "K3", modelOptions{lifetime: sameBootLifetime})
	for _, kind := range modelKinds {
		must(t, runOperation(root, LlamaCPP, kind, modelOptions{lifetime: sameBootLifetime}))
	}
	assertStillWriting(t, root, Ollama, kindInstall)
	if _, explicit := successor(t, root, Ollama); explicit != decisionBlocked {
		t.Errorf("ollama decided %s", explicit)
	}
}

func TestUnsavedEffectsStartNoWriter(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stage    storeStage
		fault    error
		phase    string
		decision string
	}{
		{"save failed", writeTemp, syscall.EIO, phaseReserved, decisionClear},
		{"save uncertain", syncPublication, syscall.EIO, phaseEffects, decisionBlocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := testParent(t)
			if !supportedStoreFixture(t, root) {
				return
			}
			t.Cleanup(func() { stopWriter(t, root, Ollama) })
			err := runOperation(root, Ollama, kindInstall, modelOptions{lifetime: sameBootLifetime, effectFault: failStoreStage(tc.stage, tc.fault)})
			if !errors.Is(err, tc.fault) || (tc.stage == syncPublication) != errors.Is(err, ErrUncertain) {
				t.Errorf("unexpected save result: %v", err)
			}
			if writerStarted(root, Ollama) {
				t.Error("writer started without a saved effects phase")
			}
			mustBeAbsent(t, stagingDir(root, Ollama))
			records, err := loadRecords(root)
			must(t, err)
			if got := records["ollama"].Phase; got != tc.phase {
				t.Errorf("record phase %q, want %q", got, tc.phase)
			}
			if _, explicit := successor(t, root, Ollama); explicit != tc.decision {
				t.Errorf("successor decided %s, want %s", explicit, tc.decision)
			}
		})
	}
}

// Known gap: the store cannot tell this from a lost store, so it stays blocked
// with no effect to protect, in this boot and in later ones.
func TestCrashInFirstSaveStaysUncertain(t *testing.T) {
	root := testParent(t)
	if !supportedStoreFixture(t, root) {
		return
	}
	killManagerAt(t, root, Ollama, kindInstall, pointFirstSave, sameBootLifetime)
	mustBeAbsent(t, root+"/"+journalFile)
	if _, err := Read(root, SettingsJournal); !errors.Is(err, ErrUncertain) {
		t.Errorf("store after a first publication crash: %v", err)
	}
	for _, engine := range []Resource{Ollama, LlamaCPP} {
		automatic, explicit := successor(t, root, engine)
		if want := decisionBlocked + failedSuffix; automatic != want || explicit != want {
			t.Errorf("%s decided %s and %s", engineNames[engine], automatic, explicit)
		}
		if err := runOperation(root, engine, kindInstall, modelOptions{lifetime: sameBootLifetime}); !errors.Is(err, ErrUncertain) {
			t.Errorf("%s request was not refused: %v", engineNames[engine], err)
		}
		if _, err := os.Lstat(installDir(root, engine)); err == nil {
			t.Error("an effect happened")
		}
	}
}
