// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin || linux

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func preparedRecord() Record {
	return Record{Schema: 1, ID: "0123456789abcdef", Step: "prepared", FromVersion: "1.4.0", ToVersion: "1.4.1", InstalledApp: "/Applications/PAIR.app", StagedApp: "/Applications/.PAIR-update-0123456789abcdef.app", RequiredWorkers: []string{"scanner", "proxy", "node-info", "settings"}}
}

func TestSaveRecordReplacesAtomically(t *testing.T) {
	dir := t.TempDir()
	r := preparedRecord()
	if err := saveRecord(dir, r); err != nil {
		t.Fatal(err)
	}
	old, err := os.Open(filepath.Join(dir, "record.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	r.Step = "waiting-for-exit"
	if err := saveRecord(dir, r); err != nil {
		t.Fatal(err)
	}
	var previous Record
	if err := json.NewDecoder(old).Decode(&previous); err != nil || previous.Step != "prepared" {
		t.Fatalf("open descriptor no longer has first record: %v, %v", previous.Step, err)
	}
	got, err := loadRecord(dir)
	if err != nil || !reflect.DeepEqual(got, r) {
		t.Fatalf("load = %#v, %v; want %#v", got, err, r)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "record.json" {
		t.Fatalf("directory entries = %v, %v", entries, err)
	}
	assertMode(t, filepath.Join(dir, "record.json"), 0o600)
}

func TestLoadRecordRefusesUnsafeValues(t *testing.T) {
	for name, change := range map[string]func(*Record){
		"schema":                 func(r *Record) { r.Schema = 2 },
		"step":                   func(r *Record) { r.Step = "unknown" },
		"reason":                 func(r *Record) { r.Reason = "unknown" },
		"id":                     func(r *Record) { r.ID = "../x" },
		"version":                func(r *Record) { r.ToVersion = "1.4" },
		"outside folder":         func(r *Record) { r.StagedApp = "/Other/.PAIR-update-0123456789abcdef.app" },
		"wrong id":               func(r *Record) { r.StagedApp = "/Applications/.PAIR-update-0123456789abcdee.app" },
		"relative":               func(r *Record) { r.InstalledApp = "Applications/PAIR.app" },
		"not installed location": func(r *Record) { r.InstalledApp = "/Applications/Other.app" },
		"identity missing":       func(r *Record) { r.Step = "swapping" },
		"one identity":           func(r *Record) { r.Step, r.OldApp = "confirmed", AppIdentity{Inode: "2", Created: "3"} },
		"identity too early": func(r *Record) {
			r.Step = "backing-up"
			r.OldApp, r.NewApp = AppIdentity{Inode: "2", Created: "3"}, AppIdentity{Inode: "4", Created: "5"}
		},
		"identity not a number": func(r *Record) {
			r.Step = "opening"
			r.OldApp, r.NewApp = AppIdentity{Inode: "2", Created: "3"}, AppIdentity{Inode: "4e1", Created: "5"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			r := preparedRecord()
			change(&r)
			b, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			writeFixture(t, dir, "record.json", string(b), 0o600)
			if _, err := loadRecord(dir); err == nil {
				t.Fatal("accepted unsafe record")
			}
		})
	}
}

func TestLoadRecordMissingAndSymlink(t *testing.T) {
	dir, target := t.TempDir(), t.TempDir()
	if _, err := loadRecord(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing record: %v", err)
	}
	if err := saveRecord(target, preparedRecord()); err != nil {
		t.Fatal(err)
	}
	linkFixture(t, filepath.Join(target, "record.json"), filepath.Join(dir, "record.json"))
	if _, err := loadRecord(dir); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlink record: %v", err)
	}
}

func TestLockIsExclusive(t *testing.T) {
	dir := t.TempDir()
	release, held, err := acquireLock(dir)
	if err != nil || held || release == nil {
		t.Fatalf("first acquire: held=%v, err=%v", held, err)
	}
	defer release()
	if _, held, err := acquireLock(dir); err != nil || !held {
		t.Fatalf("second acquire: held=%v, err=%v", held, err)
	}
	release()
	release2, held, err := acquireLock(dir)
	if err != nil || held || release2 == nil {
		t.Fatalf("acquire after release: held=%v, err=%v", held, err)
	}
	defer release2()
	assertMode(t, filepath.Join(dir, "lock"), 0o600)
}

func TestRecordAndLockRefuseLinkedUpdateDir(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	link := filepath.Join(dir, "app-update")
	linkFixture(t, outside, link)
	r := preparedRecord()
	if err := saveRecord(outside, r); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRecord(link + string(filepath.Separator)); err == nil {
		t.Error("read record through linked update directory")
	}
	r.Step = "waiting-for-exit"
	if err := saveRecord(link, r); err == nil {
		t.Error("wrote record through linked update directory")
	}
	if release, _, err := acquireLock(link); err == nil {
		if release != nil {
			release()
		}
		t.Error("opened lock through linked update directory")
	}
	got, err := loadRecord(outside)
	if err != nil || !reflect.DeepEqual(got, preparedRecord()) {
		t.Errorf("outside record changed: %#v, %v", got, err)
	}
	assertAbsent(t, outside, "lock")
}

func TestRecordEncodedSizeLimit(t *testing.T) {
	const limit = 1 << 16
	dir := t.TempDir()
	r := preparedRecord()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	padded := b
	padded = append(padded, strings.Repeat(" ", limit-len(b))...)
	path := filepath.Join(dir, "record.json")
	if err := os.WriteFile(path, padded, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := loadRecord(dir); err != nil || !reflect.DeepEqual(got, r) {
		t.Fatalf("record at limit did not round-trip: %v", err)
	}
	if err := os.WriteFile(path, append(padded, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRecord(dir); err == nil {
		t.Error("read record one byte over limit")
	}
}

func TestRecordEnded(t *testing.T) {
	for _, step := range []string{"confirmed", "undone", "aborted", "needs-attention"} {
		if !(Record{Step: step}).Ended() {
			t.Errorf("%s is not terminal", step)
		}
	}
	for _, step := range []string{"prepared", "waiting-for-exit", "backing-up", "swapping", "opening", "confirming", "undo-stopping", "undo-swapping", "undo-restoring", "unknown"} {
		if (Record{Step: step}).Ended() {
			t.Errorf("%s is terminal", step)
		}
	}
}
