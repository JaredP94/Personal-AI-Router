// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package enginecoord

import (
	"errors"
	"os"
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

// completeRetirement drops a finished record and repeats nothing.
func completeRetirement(t *testing.T, root string, engine Resource, kind string) {
	t.Helper()
	before := writerStarted(root, engine) && writerAlive(t, root, engine)
	must(t, saveRecord(root, engine, nil, nil))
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
		if _, explicit := successor(t, root, engine); explicit != decisionBlocked {
			t.Errorf("%s decided %s", engineNames[engine], explicit)
		}
		if err := runOperation(root, engine, kindInstall, modelOptions{lifetime: sameBootLifetime}); !errors.Is(err, ErrUncertain) {
			t.Errorf("%s request was not refused: %v", engineNames[engine], err)
		}
		if _, err := os.Lstat(installDir(root, engine)); err == nil {
			t.Error("an effect happened")
		}
	}
}
