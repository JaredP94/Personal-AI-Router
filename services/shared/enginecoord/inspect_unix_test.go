// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package enginecoord

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestSupportedPlatform(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch string
		want         bool
	}{
		{"darwin", "arm64", true},
		{"darwin", "amd64", false},
		{"linux", "arm64", true},
		{"linux", "amd64", true},
		{"windows", "amd64", false},
		{"windows", "arm64", false},
	} {
		if got := supportedPlatform(tc.goos, tc.goarch); got != tc.want {
			t.Errorf("supportedPlatform(%s, %s) = %t, want %t", tc.goos, tc.goarch, got, tc.want)
		}
	}
}

func TestInspectEngineAndRepairWaiting(t *testing.T) {
	root := testParent(t)
	missing := filepath.Join(root, "missing", "parent")
	if !supportedVolume(t, root) {
		for _, parent := range []string{root, missing} {
			if InspectEngine(parent, Ollama).State != RecordUnsupported || InspectDesiredState(parent, nil).State != IntentUnsupported {
				t.Fatal("read-only inspection accepted an unsupported filesystem")
			}
			if waiting, err := RepairWaiting(parent, Ollama); waiting || !errors.Is(err, ErrUnsupported) {
				t.Fatal("repair check accepted an unsupported filesystem")
			}
		}
		mustBeAbsent(t, filepath.Join(root, controlName))
		t.Log(unsupportedVolumeLog)
		return
	}
	for _, parent := range []string{root, missing} {
		if InspectEngine(parent, Ollama).State != RecordClear || InspectDesiredState(parent, nil).State != IntentClear {
			t.Fatal("absent store was not clear")
		}
		if waiting, err := RepairWaiting(parent, Ollama); waiting || err != nil {
			t.Fatal("absent store was not clear for repair")
		}
		if _, err := os.Lstat(filepath.Join(root, controlName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("read-only inspection created the control directory")
		}
	}
	mustBeAbsent(t, filepath.Dir(missing))
	boot := currentBoot(t)
	for _, tc := range []struct {
		name, data string
		state      RecordState
		kind       Kind
		waiting    bool
		fault      error
	}{
		{"same-effects", recordBytes(LMStudio, "install", boot, effectsPhase), RecordUnfinishedSameBoot, Install, false, nil},
		{"prior-effects", recordBytes(LMStudio, "uninstall", earlierBootID, effectsPhase), RecordUnfinishedPriorBoot, Uninstall, false, nil},
		{"same-repair", recordBytes(LMStudio, "repair", boot, repairPhase), RecordRepairSameBoot, "", false, nil},
		{"prior-repair", recordBytes(LMStudio, "repair", earlierBootID, repairPhase), RecordRepairPriorBoot, "", true, nil},
		{"finished", recordBytes(LMStudio, "install", earlierBootID, finishedPhase), RecordClear, "", false, nil},
		{"corrupt", "invalid", RecordUncertain, "", false, ErrUncertain},
		{"empty-file", "", RecordUncertain, "", false, ErrUncertain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			putRecord(t, root, LMStudio, tc.data)
			got := InspectEngine(root, LMStudio)
			if got.State != tc.state || got.Kind != tc.kind || got.UnsafeCause != UnsafeNone {
				t.Fatalf("incorrect record state: %d", got.State)
			}
			if waiting, err := RepairWaiting(root, LMStudio); waiting != tc.waiting || !errors.Is(err, tc.fault) {
				t.Fatal("repair check disagreed with the record")
			}
			mustBeAbsent(t, filepath.Join(root, controlName))
		})
	}
	// A held flock must not affect inspection. A marker without data blocks it.
	acquire(t, root, lmStudioRecord)
	putRecord(t, root, LMStudio, recordBytes(LMStudio, "repair", earlierBootID, repairPhase))
	if waiting, err := RepairWaiting(root, LMStudio); !waiting || err != nil {
		t.Fatal("repair check waited for the store lock")
	}
	must(t, os.Remove(recordPath(root, LMStudio)))
	if got := InspectEngine(root, LMStudio); got.State != RecordClear {
		t.Fatal("lock file was mistaken for initialization")
	}
	must(t, os.WriteFile(filepath.Join(root, controlName, "engine-operation-lmstudio.json.initialized"), nil, 0o600))
	if got := InspectEngine(root, LMStudio); got.State != RecordUncertain {
		t.Fatal("missing initialized record was not uncertain")
	}
}

func TestInspectDuringAtomicStoreUpdates(t *testing.T) {
	root, ok := engineRoot(t)
	if !ok {
		return
	}
	record := recordBytes(LMStudio, "install", currentBoot(t), finishedPhase)
	intent := []byte(`{"engines":{"lmstudio":false}}`)
	publish := func(resource Resource, data []byte) error {
		return Update(root, resource, func([]byte) ([]byte, error) { return data, nil })
	}
	must(t, publish(DesiredState, intent))
	must(t, publish(lmStudioRecord, []byte(record)))
	var readers sync.WaitGroup
	stop := make(chan struct{})
	for range 3 {
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if got := InspectDesiredState(root, func(data []byte) bool { return string(data) != string(intent) }); got.State != IntentClear {
					t.Errorf("atomic intent replacement appeared invalid: state %d cause %d", got.State, got.UnsafeCause)
					return
				}
				if got := InspectEngine(root, LMStudio); got.State != RecordClear {
					t.Errorf("atomic record replacement appeared invalid: state %d cause %d", got.State, got.UnsafeCause)
					return
				}
			}
		})
	}
	defer func() { close(stop); readers.Wait() }()
	for range 800 {
		must(t, publish(DesiredState, intent))
		must(t, publish(lmStudioRecord, []byte(record)))
	}
}

// Linux can report the replaced file's zero link count until a rename lands.
func TestInspectPeekWaitsForReplacement(t *testing.T) {
	root, ok := engineRoot(t)
	if !ok {
		return
	}
	name, err := DesiredState.storeName()
	must(t, err)
	must(t, os.WriteFile(filepath.Join(root, name), []byte("valid"), 0o600))
	stat, pause := storeEntryStat, storePeekPause
	t.Cleanup(func() { storeEntryStat, storePeekPause = stat, pause })
	pauses, landsAfter := 0, 0
	var paused time.Duration
	storeEntryStat = func(dir int, entry string, st *unix.Stat_t, flags int) error {
		err := stat(dir, entry, st, flags)
		if pauses < landsAfter {
			st.Nlink = 0
		}
		return err
	}
	storePeekPause = func(d time.Duration) { pauses++; paused += d }
	inspect := func(lands int) IntentStatus {
		pauses, landsAfter, paused = 0, lands, 0
		return InspectDesiredState(root, nil)
	}

	if got := inspect(5); got != (IntentStatus{State: IntentClear}) {
		t.Fatalf("a replacement in progress appeared invalid: state %d cause %d", got.State, got.UnsafeCause)
	}
	if got := inspect(1000); got != (IntentStatus{State: IntentUnsafe, UnsafeCause: UnsafeOther}) {
		t.Fatalf("a lasting zero link count was accepted: state %d cause %d", got.State, got.UnsafeCause)
	}
	if paused <= 0 || paused > 100*time.Millisecond {
		t.Fatalf("the peek's total pause is not small: %s", paused)
	}
	pauses, landsAfter = 0, 1000
	if file, err := openStoreEntry(unix.AT_FDCWD, filepath.Join(root, name)); file != nil || !errors.Is(err, ErrUnsafe) || pauses != 0 {
		t.Fatalf("a name-verifying read retried or succeeded after %d pauses", pauses)
	}
}

func TestInspectIntentAndUnsafeCauses(t *testing.T) {
	root, ok := engineRoot(t)
	if !ok {
		return
	}
	name, err := DesiredState.storeName()
	must(t, err)
	file := filepath.Join(root, name)
	reject := func(b []byte) bool { return string(b) != "valid" }
	assertIntent := func(state IntentState, cause UnsafeCause) {
		t.Helper()
		if got := InspectDesiredState(root, reject); got != (IntentStatus{State: state, UnsafeCause: cause}) {
			t.Fatalf("incorrect intent state or cause: %d %d", got.State, got.UnsafeCause)
		}
	}
	must(t, os.WriteFile(file, []byte("valid"), 0o600))
	assertIntent(IntentClear, UnsafeNone)
	must(t, os.WriteFile(file, []byte("bad"), 0o600))
	assertIntent(IntentDamaged, UnsafeNone)
	must(t, os.Chmod(file, 0o644))
	assertIntent(IntentUnsafe, UnsafePermissions)
	must(t, os.Remove(file))
	must(t, os.Mkdir(filepath.Join(root, controlName), 0o700))
	marker := filepath.Join(root, controlName, name+".initialized")
	must(t, os.WriteFile(marker, nil, 0o600))
	assertIntent(IntentDamaged, UnsafeNone)
	must(t, os.WriteFile(marker, []byte("x"), 0o600))
	assertIntent(IntentUnsafe, UnsafeOther)
	must(t, os.Remove(marker))
	must(t, os.Symlink("missing", file))
	assertIntent(IntentUnsafe, UnsafeSymlink)
	must(t, os.Remove(file))
	must(t, os.WriteFile(file, nil, 0o600))
	must(t, os.Link(file, file+"-link"))
	assertIntent(IntentUnsafe, UnsafeOther)
	if got := intentStatus(nil, io.ErrUnexpectedEOF, reject); got.State != IntentUnreadable {
		t.Fatal("a read failure was treated as damage")
	}

	link := filepath.Join(root, "link")
	must(t, os.Symlink("missing", link))
	if got := InspectEngine(filepath.Join(link, "child"), Ollama); got.State != RecordUnsafe || got.UnsafeCause != UnsafeSymlink {
		t.Fatal("symlink in a parent component not identified")
	}
	if err := MakePrivate(link); !errors.Is(err, ErrUnsafe) || ClassifyUnsafe(err) != UnsafeSymlink {
		t.Fatal("MakePrivate did not identify a symlink")
	}
	t.Setenv("HOME", link)
	if err := MakePrivate(root); !errors.Is(err, ErrUnsafe) || ClassifyUnsafe(err) != UnsafeDanglingLink {
		t.Fatal("MakePrivate did not identify a dangling user directory")
	}
	t.Setenv("HOME", root)
	if err := MakePrivate(root); !errors.Is(err, ErrUnsafe) || ClassifyUnsafe(err) != UnsafeUserDir {
		t.Fatal("MakePrivate did not identify user data")
	}
	wrongOwner := unix.Stat_t{Mode: unix.S_IFREG | 0o600, Uid: uint32(os.Geteuid()) + 1, Nlink: 1}
	if err := lockFile.validate(&wrongOwner); !errors.Is(err, ErrUnsafe) || ClassifyUnsafe(err) != UnsafeOwner {
		t.Fatal("wrong owner not identified")
	}
	if ClassifyUnsafe(ErrUnsupported) != UnsafeNone || ClassifyUnsafe(ErrUnsafe) != UnsafeOther {
		t.Fatal("unclassified error handling is incorrect")
	}
}
