// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package enginecoord

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

var engines = []Resource{Ollama, LlamaCPP, LMStudio, OMLX}

// engineRoot returns a private parent. On an unsupported volume it checks that
// OpenEngine refuses every engine without a change.
func engineRoot(t *testing.T) (string, bool) {
	t.Helper()
	root := testParent(t)
	if supportedVolume(t, root) {
		return root, true
	}
	for _, engine := range engines {
		if held, err := OpenEngine(root, engine); held != nil || !errors.Is(err, ErrUnsupported) {
			t.Errorf("engine %d was not refused on an unsupported volume: %v", engine, err)
		}
	}
	entries, err := os.ReadDir(root)
	must(t, err)
	if len(entries) != 0 {
		t.Error("unsupported volume was changed")
	}
	if !t.Failed() {
		t.Log(unsupportedVolumeLog)
	}
	return "", false
}

func openEngine(t *testing.T, root string, engine Resource) *EngineLock {
	t.Helper()
	held, err := OpenEngine(root, engine)
	if err != nil {
		t.Fatalf("open engine %d: %v", engine, err)
	}
	t.Cleanup(func() { must(t, held.Close()) })
	return held
}

func TestOpenEngineHoldsTheEngineLock(t *testing.T) {
	root, ok := engineRoot(t)
	if !ok {
		return
	}
	for _, engine := range engines {
		held := openEngine(t, root, engine)
		if got := held.Resource(); got != engine {
			t.Errorf("engine %d reports resource %d", engine, got)
		}
		wantLockError(t, root, engine, ErrBusy)
		if again, err := OpenEngine(root, engine); again != nil || !errors.Is(err, ErrBusy) {
			t.Errorf("engine %d was opened twice: %v", engine, err)
		}
		must(t, held.Close())
		closeLock(t, acquire(t, root, engine))
	}
}

func TestOpenEngineAcceptsOnlyEngines(t *testing.T) {
	root, ok := engineRoot(t)
	if !ok {
		return
	}
	for _, r := range []Resource{0, DesiredState, SettingsJournal, OMLX + 1, 64, 255} {
		if held, err := OpenEngine(root, r); held != nil || !errors.Is(err, ErrUnsafe) {
			t.Errorf("resource %d was opened: %v", r, err)
		}
	}
	mustBeAbsent(t, filepath.Join(root, controlName))
}

const earlierBootID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"

const sampleOperationID = "000102030405060708090a0b0c0d0e0f"

func recordPath(root string, engine Resource) string {
	return filepath.Join(root, "engine-operation-"+engineNames[engine]+".json")
}

func recordBytes(engine Resource, kind, boot, phase string) string {
	return `{"version":1,"engine":"` + engineNames[engine] + `","operation":"` + sampleOperationID +
		`","kind":"` + kind + `","boot":"` + boot + `","phase":"` + phase + `"}`
}

// putRecord leaves data as the record a store adopts.
func putRecord(t *testing.T, root string, engine Resource, data string) {
	t.Helper()
	must(t, os.WriteFile(recordPath(root, engine), []byte(data), 0o600))
}

func currentBoot(t *testing.T) string {
	t.Helper()
	boot, err := BootID()
	must(t, err)
	return boot
}

func TestUnfinishedFollowsTheRecord(t *testing.T) {
	root, ok := engineRoot(t)
	if !ok {
		return
	}
	boot := currentBoot(t)
	for _, engine := range engines {
		for _, tc := range []struct {
			record string
			want   error
		}{
			{"", nil},
			{recordBytes(engine, kindInstall, boot, phaseFinished), nil},
			{recordBytes(engine, kindInstall, boot, phaseEffects), ErrUnfinished},
			{recordBytes(engine, kindUninstall, earlierBootID, phaseEffects), ErrUnfinished},
		} {
			// A fresh parent, so that absence is a first absence.
			root := root
			if tc.record == "" {
				root = testParent(t)
			} else {
				putRecord(t, root, engine, tc.record)
			}
			held := openEngine(t, root, engine)
			if err := held.Unfinished(); !errors.Is(err, tc.want) {
				t.Errorf("engine %d with record %s: %v", engine, tc.record, err)
			}
			must(t, held.Close())
		}
	}
}

// Anything this version would not write blocks its engine and stays as it is.
func TestUnreadableRecordBlocksItsEngine(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	boot := currentBoot(t)
	good := recordBytes(Ollama, kindInstall, boot, phaseFinished)
	replace := func(old, new string) string {
		if !strings.Contains(good, old) {
			t.Fatalf("fixture has no %s", old)
		}
		return strings.Replace(good, old, new, 1)
	}
	for name, data := range map[string]string{
		"empty":                 "",
		"not json":              "synthetic-contents",
		"null":                  "null",
		"cut short":             good[:len(good)-1],
		"final newline":         good + "\n",
		"spaced":                replace(`,`, `, `),
		"newer version":         replace(`"version":1`, `"version":2`),
		"no version":            replace(`"version":1,`, ""),
		"other engine":          recordBytes(LlamaCPP, kindInstall, boot, phaseFinished),
		"unknown kind":          replace(`"kind":"install"`, `"kind":"update"`),
		"unknown phase":         replace(`"phase":"finished"`, `"phase":"reserved"`),
		"no phase":              replace(`,"phase":"finished"`, ""),
		"empty operation":       replace(sampleOperationID, ""),
		"short operation":       replace(sampleOperationID, sampleOperationID[1:]),
		"upper operation":       replace("0a0b", "0A0B"),
		"not hex operation":     replace("0a0b", "0g0b"),
		"empty boot":            replace(boot, ""),
		"invalid boot":          replace(boot, "1766448000"),
		"upper boot":            replace(boot, "0F8FAD5B-D9CB-469F-A165-70867728950E"),
		"unknown field":         replace(`}`, `,"synthetic":1}`),
		"duplicate field":       replace(`}`, `,"phase":"finished"}`),
		"case changed field":    replace(`"phase"`, `"Phase"`),
		"reordered fields":      replace(`"version":1,"engine":"ollama"`, `"engine":"ollama","version":1`),
		"escaped value":         replace(`"install"`, `"\u0069nstall"`),
		"field of another type": replace(`"version":1`, `"version":"synthetic-contents"`),
	} {
		t.Run(name, func(t *testing.T) {
			root := testParent(t)
			putRecord(t, root, Ollama, data)
			held, err := OpenEngine(root, Ollama)
			if held != nil || !errors.Is(err, ErrUncertain) {
				t.Errorf("record was accepted: %v", err)
				if held != nil {
					must(t, held.Close())
				}
				return
			}
			if strings.Contains(err.Error(), "synthetic") {
				t.Error("record contents are in the error")
			}
			assertFile(t, recordPath(root, Ollama), data)
			// No lock is left held, and the other engines work.
			closeLock(t, acquire(t, root, Ollama))
			if err := openEngine(t, root, LlamaCPP).Unfinished(); err != nil {
				t.Errorf("another engine is blocked: %v", err)
			}
		})
	}
}

var kinds = []Kind{Install, Uninstall}

// assertRecord expects the data file to hold data, or to be absent when empty.
func assertRecord(t *testing.T, root string, engine Resource, data string) {
	t.Helper()
	if data == "" {
		mustBeAbsent(t, recordPath(root, engine))
		return
	}
	assertFile(t, recordPath(root, engine), data)
}

// openWith opens engine in a new parent holding data, when not empty.
func openWith(t *testing.T, engine Resource, data string) (string, *EngineLock) {
	t.Helper()
	root := testParent(t)
	if data != "" {
		putRecord(t, root, engine, data)
	}
	return root, openEngine(t, root, engine)
}

func wantRefusedBegin(t *testing.T, held *EngineLock, kind Kind, want error) {
	t.Helper()
	op, err := held.Begin(kind)
	if op != nil || err == nil || (want != nil && !errors.Is(err, want)) {
		t.Errorf("%s was not refused with %v: %v", kind, want, err)
	}
	if want != ErrNoBootID && errors.Is(err, ErrNoBootID) {
		t.Errorf("a rule refusal reads as a missing boot identity: %v", err)
	}
}

func TestBeginWithNothingUnfinished(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	boot := currentBoot(t)
	for _, engine := range engines {
		for _, data := range []string{"", recordBytes(engine, kindInstall, boot, phaseFinished)} {
			for _, kind := range kinds {
				root, held := openWith(t, engine, data)
				op, err := held.Begin(kind)
				if op == nil || err != nil {
					t.Fatalf("engine %d %s was refused: %v", engine, kind, err)
				}
				if op.Retry() {
					t.Errorf("engine %d %s reads as a retry", engine, kind)
				}
				assertRecord(t, root, engine, data)
			}
		}
	}
}

func TestBeginRefusesUnfinishedOfThisBoot(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	boot := currentBoot(t)
	for _, engine := range engines {
		for _, kind := range kinds {
			data := recordBytes(engine, kindInstall, boot, phaseEffects)
			root, held := openWith(t, engine, data)
			wantRefusedBegin(t, held, kind, ErrUnfinished)
			assertRecord(t, root, engine, data)
		}
	}
}

func TestBeginRefusesUnknownKind(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	for _, kind := range []Kind{"", "update", "Install"} {
		_, held := openWith(t, Ollama, "")
		wantRefusedBegin(t, held, kind, nil)
	}
}

func TestBeginNeedsTheBootIdentity(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	failure := errors.New("synthetic read failure")
	for name, read := range map[string]func() (string, error){
		"unreadable": func() (string, error) { return "", failure },
		"invalid":    func() (string, error) { return "1766448000", nil },
	} {
		for _, engine := range engines {
			for _, data := range []string{"",
				recordBytes(engine, kindInstall, earlierBootID, phaseFinished),
				recordBytes(engine, kindInstall, earlierBootID, phaseEffects),
			} {
				root, held := openWith(t, engine, data)
				held.readBoot = read
				op, err := held.Begin(Install)
				if op != nil || !errors.Is(err, ErrNoBootID) {
					t.Errorf("%s boot identity, engine %d: %v", name, engine, err)
				}
				if name == "unreadable" && !errors.Is(err, failure) {
					t.Errorf("the reason was lost: %v", err)
				}
				assertRecord(t, root, engine, data)
			}
		}
	}
}

// The boot value can become unreadable between Begin and Effects.
func TestEffectsNeedsTheBootIdentity(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	failure := errors.New("synthetic read failure")
	boot := currentBoot(t)
	for _, data := range []string{"",
		recordBytes(Ollama, kindInstall, boot, phaseFinished),
		recordBytes(Ollama, kindInstall, earlierBootID, phaseEffects),
	} {
		root, held := openWith(t, Ollama, data)
		op := begin(t, held)
		read := held.readBoot
		held.readBoot = func() (string, error) { return "", failure }
		held.update = func(string, Resource, func([]byte) ([]byte, error)) error {
			t.Error("a save ran without a boot identity")
			return nil
		}
		err := op.Effects()
		if !errors.Is(err, ErrNoBootID) || !errors.Is(err, failure) || errors.Is(err, ErrUnfinished) {
			t.Errorf("effects without a boot identity: %v", err)
		}
		assertRecord(t, root, Ollama, data)
		// Nothing was saved, so a second call with a readable value is allowed.
		held.readBoot, held.update = read, Update
		if err := op.Effects(); err != nil {
			t.Errorf("effects with a readable value again: %v", err)
		}
	}
}

// Only Ollama and LlamaCPP may be retried after a restart, and only by Begin.
func TestEarlierBoot(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	for _, engine := range engines {
		for _, kind := range kinds {
			data := recordBytes(engine, kindInstall, earlierBootID, phaseEffects)
			root, held := openWith(t, engine, data)
			if err := held.Unfinished(); !errors.Is(err, ErrUnfinished) {
				t.Errorf("engine %d was unblocked by a restart: %v", engine, err)
			}
			if engine == LMStudio || engine == OMLX {
				wantRefusedBegin(t, held, kind, ErrUnfinished)
			} else {
				op, err := held.Begin(kind)
				if op == nil || err != nil {
					t.Fatalf("engine %d %s was refused after a restart: %v", engine, kind, err)
				}
				if !op.Retry() {
					t.Errorf("engine %d %s does not read as a retry", engine, kind)
				}
				if err := held.Unfinished(); !errors.Is(err, ErrUnfinished) {
					t.Errorf("engine %d was unblocked by Begin: %v", engine, err)
				}
			}
			assertRecord(t, root, engine, data)
		}
	}
}

// publications records the data file after every publication of held, through
// the store's own checkpoint, which follows the rename.
func publications(t *testing.T, root string, engine Resource, held *EngineLock) *[]operationRecord {
	t.Helper()
	saved := &[]operationRecord{}
	held.update = func(parent string, r Resource, change func([]byte) ([]byte, error)) error {
		_, err := transactStoreWithProbe(parent, r, change, func(stage storeStage) error {
			if stage == syncPublication {
				data, err := os.ReadFile(recordPath(root, engine))
				must(t, err)
				record, err := decodeRecord(data, engineNames[engine])
				must(t, err)
				*saved = append(*saved, *record)
			}
			return nil
		})
		return err
	}
	return saved
}

// run performs one whole operation and returns what it saved.
func run(t *testing.T, root string, engine Resource, kind Kind, retry bool) []operationRecord {
	t.Helper()
	held := openEngine(t, root, engine)
	defer func() { must(t, held.Close()) }()
	saved := publications(t, root, engine, held)
	op, err := held.Begin(kind)
	must(t, err)
	if op.Retry() != retry {
		t.Errorf("retry is %v, want %v", op.Retry(), retry)
	}
	if len(*saved) != 0 {
		t.Error("Begin saved a record")
	}
	must(t, op.Effects())
	if err := held.Unfinished(); !errors.Is(err, ErrUnfinished) {
		t.Errorf("effects do not block: %v", err)
	}
	must(t, op.Finish())
	if err := held.Unfinished(); err != nil {
		t.Errorf("finished still blocks: %v", err)
	}
	return *saved
}

// assertSaved expects exactly an effects and a finished record of one operation.
func assertSaved(t *testing.T, saved []operationRecord, engine Resource, kind Kind, boot string) string {
	t.Helper()
	if len(saved) != 2 {
		t.Fatalf("saved %d records, want 2", len(saved))
	}
	id := saved[0].Operation
	for i, phase := range []string{phaseEffects, phaseFinished} {
		want := operationRecord{Version: 1, Engine: engineNames[engine], Operation: id, Kind: kind, Boot: boot, Phase: phase}
		if saved[i] != want {
			t.Errorf("record %d is %+v, want %+v", i, saved[i], want)
		}
	}
	return id
}

func TestEverySavedRecord(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	boot := currentBoot(t)
	for _, engine := range engines {
		root := testParent(t)
		ids := map[string]bool{}
		// A normal run, then a run after a finished one.
		for _, kind := range kinds {
			ids[assertSaved(t, run(t, root, engine, kind, false), engine, kind, boot)] = true
		}
		if len(ids) != 2 || ids[""] {
			t.Errorf("operation ids are not new: %v", ids)
		}
		if engine != Ollama && engine != LlamaCPP {
			continue
		}
		putRecord(t, root, engine, recordBytes(engine, kindInstall, earlierBootID, phaseEffects))
		if id := assertSaved(t, run(t, root, engine, Uninstall, true), engine, Uninstall, boot); id == sampleOperationID {
			t.Error("retry kept the old operation id")
		}
	}
}

func begin(t *testing.T, held *EngineLock) *Operation {
	t.Helper()
	op, err := held.Begin(Install)
	if op == nil || err != nil {
		t.Fatalf("begin: %v", err)
	}
	return op
}

func readRecord(t *testing.T, root string, engine Resource) string {
	t.Helper()
	data, err := os.ReadFile(recordPath(root, engine))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	must(t, err)
	return string(data)
}

func TestCallsOutOfOrder(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	for name, call := range map[string]func(*testing.T, *EngineLock) func() error{
		"finish before effects": func(t *testing.T, held *EngineLock) func() error {
			return begin(t, held).Finish
		},
		"effects twice": func(t *testing.T, held *EngineLock) func() error {
			op := begin(t, held)
			must(t, op.Effects())
			return op.Effects
		},
		"begin while begun": func(t *testing.T, held *EngineLock) func() error {
			begin(t, held)
			return func() error { _, err := held.Begin(Install); return err }
		},
		"begin after effects": func(t *testing.T, held *EngineLock) func() error {
			must(t, begin(t, held).Effects())
			return func() error { _, err := held.Begin(Install); return err }
		},
		"effects after finish": func(t *testing.T, held *EngineLock) func() error {
			op := begin(t, held)
			must(t, op.Effects())
			must(t, op.Finish())
			return op.Effects
		},
		"finish twice": func(t *testing.T, held *EngineLock) func() error {
			op := begin(t, held)
			must(t, op.Effects())
			must(t, op.Finish())
			return op.Finish
		},
		"effects of a replaced operation": func(t *testing.T, held *EngineLock) func() error {
			old := begin(t, held)
			must(t, old.Effects())
			must(t, old.Finish())
			begin(t, held)
			return old.Effects
		},
		"begin after close": func(t *testing.T, held *EngineLock) func() error {
			must(t, held.Close())
			return func() error { _, err := held.Begin(Install); return err }
		},
		"unfinished after close": func(t *testing.T, held *EngineLock) func() error {
			must(t, held.Close())
			return held.Unfinished
		},
		"effects after close": func(t *testing.T, held *EngineLock) func() error {
			op := begin(t, held)
			must(t, held.Close())
			return op.Effects
		},
		"finish after close": func(t *testing.T, held *EngineLock) func() error {
			op := begin(t, held)
			must(t, op.Effects())
			must(t, held.Close())
			return op.Finish
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, held := openWith(t, Ollama, "")
			next := call(t, held)
			before := readRecord(t, root, Ollama)
			if err := next(); !errors.Is(err, errCallOrder) {
				t.Errorf("call was accepted: %v", err)
			}
			assertRecord(t, root, Ollama, before)
		})
	}
}

func TestCloseTwice(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	root, held := openWith(t, Ollama, "")
	must(t, held.Close())
	next := openEngine(t, root, Ollama)
	must(t, held.Close())
	wantLockError(t, root, Ollama, ErrBusy)
	must(t, next.Close())
}

// A save must not replace a record that is not the one this holder last saw.
func TestChangedRecordIsNotOverwritten(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	boot := currentBoot(t)
	finished := recordBytes(Ollama, kindInstall, boot, phaseFinished)
	foreign := recordBytes(Ollama, kindUninstall, earlierBootID, phaseEffects)
	for name, tc := range map[string]struct {
		before, after string
		effects       bool // the change happens after Effects
	}{
		"appeared":                   {"", foreign, false},
		"appeared empty":             {"", "", false},
		"replaced":                   {finished, foreign, false},
		"replaced by unreadable":     {finished, "synthetic-contents", false},
		"replaced after effects":     {"", foreign, true},
		"finished behind the holder": {"", finished, true},
	} {
		t.Run(name, func(t *testing.T) {
			root, held := openWith(t, Ollama, tc.before)
			op := begin(t, held)
			next := op.Effects
			if tc.effects {
				must(t, op.Effects())
				next = op.Finish
			}
			putRecord(t, root, Ollama, tc.after)
			if err := next(); !errors.Is(err, ErrUncertain) {
				t.Errorf("changed record was accepted: %v", err)
			}
			assertFile(t, recordPath(root, Ollama), tc.after)
		})
	}
}

// saveStages are all checkpoints of a store transaction, in no order.
var saveStages = []storeStage{writeTemp, syncTemp, closeTemp, renameTemp, syncPublication,
	syncCurrent, createMarker, syncMarker, syncControl, syncDataDirectory, releaseLock}

// failSaves injects failure at stage into the next saves of held and reports
// whether it was reached.
func failSaves(held *EngineLock, stage storeStage, failure error) *bool {
	reached := false
	held.update = func(parent string, r Resource, change func([]byte) ([]byte, error)) error {
		_, err := transactStoreWithProbe(parent, r, change, func(at storeStage) error {
			if at != stage {
				return nil
			}
			reached = true
			return failure
		})
		return err
	}
	return &reached
}

// wantSpent expects a holder whose save failed to allow nothing more.
func wantSpent(t *testing.T, held *EngineLock, op *Operation) {
	t.Helper()
	held.update = func(string, Resource, func([]byte) ([]byte, error)) error {
		t.Error("a save ran after a failed one")
		return nil
	}
	if err := held.Unfinished(); !errors.Is(err, ErrUnfinished) {
		t.Errorf("a failed save does not count as unfinished: %v", err)
	}
	for name, tc := range map[string]struct {
		call func() error
		want error
	}{
		"effects": {op.Effects, errCallOrder},
		"finish":  {op.Finish, errCallOrder},
		"begin":   {func() error { _, err := held.Begin(Install); return err }, ErrUnfinished},
	} {
		if err := tc.call(); !errors.Is(err, tc.want) {
			t.Errorf("%s after a failed save: %v, want %v", name, err, tc.want)
		}
	}
}

func TestFailedEffectsSave(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	failure := errors.New("synthetic filesystem failure")
	boot := currentBoot(t)
	for _, prior := range []string{"", "finished", "retry"} {
		for _, stage := range saveStages {
			// A first publication has no current data, and a later one has a marker.
			if prior == "" && stage == syncCurrent || prior != "" && stage == createMarker {
				continue
			}
			t.Run(prior+"/"+string(stage), func(t *testing.T) {
				data := ""
				switch prior {
				case "finished":
					data = recordBytes(Ollama, kindInstall, boot, phaseFinished)
				case "retry":
					data = recordBytes(Ollama, kindInstall, earlierBootID, phaseEffects)
				}
				root, held := openWith(t, Ollama, data)
				if data != "" {
					// Adopt the fixture, so that the marker exists.
					must(t, held.Close())
					held = openEngine(t, root, Ollama)
				}
				op := begin(t, held)
				reached := failSaves(held, stage, failure)
				if err := op.Effects(); !errors.Is(err, failure) {
					t.Errorf("effects did not fail: %v", err)
				}
				if !*reached {
					t.Fatal("the fault was not reached")
				}
				published := stage == syncPublication || stage == releaseLock
				if published {
					record, err := decodeRecord([]byte(readRecord(t, root, Ollama)), engineNames[Ollama])
					must(t, err)
					if record == nil || record.Phase != phaseEffects || record.Boot != boot {
						t.Errorf("published record is %+v", record)
					}
				} else {
					assertRecord(t, root, Ollama, data)
				}
				wantSpent(t, held, op)
				must(t, held.Close())

				// What the next holder reads, by the order of the store's steps.
				var want error
				switch {
				case published:
					want = ErrUnfinished // the new record is in place
				case prior == "retry":
					want = ErrUnfinished // the old record is in place
				case prior == "finished":
					want = nil
				case stage == writeTemp || stage == syncTemp || stage == closeTemp || stage == createMarker:
					want = nil // a first save that failed before the marker existed
				case stage == syncMarker || stage == syncControl || stage == syncDataDirectory || stage == renameTemp:
					want = ErrUncertain // the marker exists and the data does not
				default:
					t.Fatalf("no expectation for stage %s", stage)
				}
				next, err := OpenEngine(root, Ollama)
				if next != nil {
					defer func() { must(t, next.Close()) }()
				}
				switch {
				case want == ErrUncertain:
					if next != nil || !errors.Is(err, ErrUncertain) {
						t.Errorf("next holder opened with %v, want %v", err, want)
					}
				case err != nil:
					t.Errorf("next holder cannot open: %v", err)
				default:
					if got := next.Unfinished(); !errors.Is(got, want) {
						t.Errorf("next holder reads %v, want %v", got, want)
					}
				}
			})
		}
	}
}

// A new process reads what a failed Finish left as unfinished or finished.
func TestFailedFinishSave(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	failure := errors.New("synthetic filesystem failure")
	for _, stage := range saveStages {
		if stage == createMarker {
			continue
		}
		t.Run(string(stage), func(t *testing.T) {
			root, held := openWith(t, Ollama, "")
			op := begin(t, held)
			must(t, op.Effects())
			effects := readRecord(t, root, Ollama)
			reached := failSaves(held, stage, failure)
			if err := op.Finish(); !errors.Is(err, failure) {
				t.Errorf("finish did not fail: %v", err)
			}
			if !*reached {
				t.Fatal("the fault was not reached")
			}
			wantSpent(t, held, op)
			must(t, held.Close())
			if _, err := held.Begin(Install); !errors.Is(err, errCallOrder) {
				t.Errorf("begin after close: %v", err)
			}
			want := ErrUnfinished
			if stage == syncPublication || stage == releaseLock {
				want = nil
			} else {
				assertRecord(t, root, Ollama, effects)
			}
			if err := openEngine(t, root, Ollama).Unfinished(); !errors.Is(err, want) {
				t.Errorf("next holder reads %v, want %v", err, want)
			}
		})
	}
}

// The engine folder must be on the disk the lock is on, or a restart proves
// nothing about it.
func TestEngineFolder(t *testing.T) {
	if _, ok := engineRoot(t); !ok {
		return
	}
	for name, tc := range map[string]struct {
		make func(t *testing.T, folder string)
		want error
	}{
		"absent":  {func(*testing.T, string) {}, nil},
		"private": {func(t *testing.T, f string) { makeDir(t, f, 0o700) }, nil},
		"open":    {func(t *testing.T, f string) { makeDir(t, f, 0o755) }, nil},
		"symlink": {func(t *testing.T, f string) { must(t, os.Symlink(testParent(t), f)) }, ErrUnsafe},
		"dangling": {func(t *testing.T, f string) {
			must(t, os.Symlink(filepath.Join(f, "missing"), f))
		}, ErrUnsafe},
		"file": {func(t *testing.T, f string) { must(t, os.WriteFile(f, nil, 0o600)) }, ErrUnsafe},
	} {
		for _, engine := range engines {
			t.Run(name+"/"+engineNames[engine], func(t *testing.T) {
				// Refused by Begin.
				root, held := openWith(t, engine, "")
				folder := filepath.Join(root, engineNames[engine])
				tc.make(t, folder)
				before, beforeErr := os.Lstat(folder)
				op, err := held.Begin(Install)
				if !errors.Is(err, tc.want) || (op == nil) != (tc.want != nil) {
					t.Errorf("begin: %v", err)
				}
				after, afterErr := os.Lstat(folder)
				if (beforeErr == nil) != (afterErr == nil) || (beforeErr == nil && before.Mode() != after.Mode()) {
					t.Error("the folder was changed")
				}
				assertRecord(t, root, engine, "")

				// Refused by Effects, when it changes after Begin.
				root, held = openWith(t, engine, "")
				op = begin(t, held)
				tc.make(t, filepath.Join(root, engineNames[engine]))
				if err := op.Effects(); !errors.Is(err, tc.want) {
					t.Errorf("effects: %v", err)
				}
				if tc.want != nil {
					assertRecord(t, root, engine, "")
				}
			})
		}
	}
}

func TestEngineFolderOwnerAndDevice(t *testing.T) {
	uid := uint32(os.Geteuid())
	good := unix.Stat_t{Mode: unix.S_IFDIR | 0o755, Uid: uid, Dev: 7}
	other, device, file := good, good, good
	other.Uid = uid + 1
	device.Dev = 8
	file.Mode = unix.S_IFREG | 0o700
	for name, tc := range map[string]struct {
		st   unix.Stat_t
		want error
	}{"good": {good, nil}, "other owner": {other, ErrUnsafe}, "other device": {device, ErrUnsafe}, "file": {file, ErrUnsafe}} {
		parent := unix.Stat_t{Dev: 7}
		if err := checkEngineFolderStat(&tc.st, &parent); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// An unreadable current value is both a refusal to retry and a missing identity.
func TestRetryWithoutBootIdentityMatchesBoth(t *testing.T) {
	current, currentErr := bootID(func() (string, error) { return "", errors.New("synthetic read failure") })
	err := retryAfterRestart(Ollama, earlierBootID, current, currentErr)
	if !errors.Is(err, ErrUnfinished) || !errors.Is(err, ErrNoBootID) {
		t.Errorf("retry error is %v", err)
	}
}
