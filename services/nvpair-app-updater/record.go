// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

const (
	installedAppPath = "/Applications/PAIR.app"
	maxRecordSize    = 1 << 16
	maxWorkers       = 32
	maxWorkerLength  = 64
	// Versions and worker names use unescaped ASCII. Reserve room for the
	// maximum worker list, fixed fields, and every possible step and reason.
	maxVersionBytes = maxRecordSize - 4096
)

var (
	updateID      = regexp.MustCompile(`^[0-9a-f]{16}$`)
	updateWorker  = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	updateInode   = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	updateCreated = regexp.MustCompile(`^(0|[1-9][0-9]{0,19})$`)
	updateVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-([0-9A-Za-z-]+\.)*[0-9A-Za-z-]+)?(\+([0-9A-Za-z-]+\.)*[0-9A-Za-z-]+)?$`)
)

// AppIdentity tells one app folder from another of the same version. The values
// are strings so that the desktop reader keeps every digit, and the device
// number is left out because it can change at a restart.
type AppIdentity struct {
	Inode   string `json:"inode"`
	Created string `json:"created"` // nanoseconds since 1970
}

// Record is the durable handoff from the desktop app to the updater.
type Record struct {
	Schema          int      `json:"schema"`
	ID              string   `json:"id"`
	Step            string   `json:"step"`
	Reason          string   `json:"reason"`
	FromVersion     string   `json:"fromVersion"`
	ToVersion       string   `json:"toVersion"`
	InstalledApp    string   `json:"installedApp"`
	StagedApp       string   `json:"stagedApp"`
	RequiredWorkers []string `json:"requiredWorkers"`
	// Both are recorded with the step "swapping", before the first exchange.
	OldApp AppIdentity `json:"oldApp,omitzero"`
	NewApp AppIdentity `json:"newApp,omitzero"`
}

func (r Record) Ended() bool {
	switch r.Step {
	case "confirmed", "undone", "aborted", "needs-attention":
		return true
	default:
		return false
	}
}

func (r Record) validate() error {
	if r.Schema != 1 {
		return errors.New("invalid record schema")
	}
	switch r.Step {
	case "prepared", "waiting-for-exit", "backing-up", "swapping", "opening", "confirming", "undo-stopping", "undo-swapping", "undo-restoring":
	default:
		if !r.Ended() {
			return errors.New("invalid record step")
		}
	}
	switch r.Reason {
	case "", "did-not-quit", "backup-failed", "swap-failed", "interrupted", "not-confirmed", "restore-failed", "unexpected-app":
	default:
		return errors.New("invalid record reason")
	}
	if !updateID.MatchString(r.ID) {
		return errors.New("invalid update id")
	}
	if len(r.FromVersion)+len(r.ToVersion) > maxVersionBytes || !updateVersion.MatchString(r.FromVersion) || !updateVersion.MatchString(r.ToVersion) {
		return errors.New("invalid update version")
	}
	if len(r.RequiredWorkers) > maxWorkers {
		return errors.New("too many required workers")
	}
	for _, name := range r.RequiredWorkers {
		if len(name) > maxWorkerLength || !updateWorker.MatchString(name) {
			return errors.New("invalid required worker name")
		}
	}
	if r.InstalledApp != installedAppPath || r.StagedApp != "/Applications/.PAIR-update-"+r.ID+".app" {
		return errors.New("invalid app paths")
	}
	recorded := r.OldApp.valid() && r.NewApp.valid()
	absent := r.OldApp == (AppIdentity{}) && r.NewApp == (AppIdentity{})
	switch r.Step {
	case "prepared", "waiting-for-exit", "backing-up":
		recorded = false
	case "swapping", "opening", "confirming", "undo-stopping", "undo-swapping", "undo-restoring":
		absent = false
	}
	if !recorded && !absent {
		return errors.New("invalid app identity")
	}
	return nil
}

func (a AppIdentity) valid() bool {
	return updateInode.MatchString(a.Inode) && updateCreated.MatchString(a.Created)
}

func loadRecord(dir string) (Record, error) {
	dir = filepath.Clean(dir)
	if err := requireRealDir(dir); err != nil {
		return Record{}, fmt.Errorf("open update record directory: %w", err)
	}
	f, err := openPlainFile(filepath.Join(dir, "record.json"))
	if err != nil {
		return Record{}, fmt.Errorf("open update record: %w", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxRecordSize+1))
	if err != nil {
		return Record{}, fmt.Errorf("read update record: %w", err)
	}
	var r Record
	if len(b) > maxRecordSize || json.Unmarshal(b, &r) != nil {
		return Record{}, errors.New("invalid update record JSON")
	}
	if err := r.validate(); err != nil {
		return Record{}, err
	}
	return r, nil
}

func saveRecord(dir string, r Record) error {
	if err := r.validate(); err != nil {
		return err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return errors.New("encode update record")
	}
	if len(b) > maxRecordSize {
		return errors.New("update record exceeds size limit")
	}
	dir = filepath.Clean(dir)
	if err := requireRealDir(dir); err != nil {
		return fmt.Errorf("open update record directory: %w", err)
	}
	return writeDurableFile(dir, "record.json", b)
}

func requireRealDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("not a real directory")
	}
	return nil
}

func writeDurableFile(dir, name string, b []byte) error {
	f, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(b)
	if writeErr == nil {
		writeErr = syncFile(f)
	}
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(syncFile(dir), dir.Close())
}
