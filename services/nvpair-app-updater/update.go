// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	pollInterval    = 200 * time.Millisecond
	exitTimeout     = 90 * time.Second
	confirmTimeout  = 2 * time.Minute
	terminateGrace  = 60 * time.Second
	killGrace       = 10 * time.Second
	didNotQuitGrace = 10 * time.Minute
	stagingPrefix   = ".PAIR-update-"
	stagingSuffix   = ".app"
)

var (
	errInvalidRecord = errors.New("missing or invalid update record")
	errSwapSync      = errors.New("app exchange could not be flushed")
)

type system interface {
	RunningFrom(bundle string) ([]int, error)
	Swap(a, b string) error
	BundleVersion(bundle string) (string, error)
	Open(bundle string) error
	Terminate(pid int) error
	Kill(pid int) error
	Now() time.Time
	Sleep(time.Duration)
}

type updater struct {
	sys             system
	dataDir         string
	applicationsDir string
	logStep         func(Record)
	checkpoint      func(string) // In tests, stop just before or after an action.
}

func (u *updater) run() error    { return u.start(false) }
func (u *updater) resume() error { return u.start(true) }

func (u *updater) start(resume bool) error {
	dir := filepath.Join(u.dataDir, "app-update")
	// Inspect the record before acquiring the lock: a missing or invalid
	// record must not create any files. Re-read it once we own the lock.
	initial, err := readUpdateRecord(dir)
	if err != nil || initial.Ended() {
		return err
	}
	release, held, err := acquireLock(dir)
	if err != nil {
		return errors.New("could not lock app update")
	}
	if held {
		return nil
	}
	defer release()
	rec, err := readUpdateRecord(dir)
	if err != nil || rec.Ended() || initial.ID != rec.ID {
		return err
	}
	if !resume && rec.Step != "prepared" {
		return errors.New("unfinished app update requires resume")
	}
	r := &updateRun{
		updater: u, rec: rec, release: release, dir: dir,
		backupDir: filepath.Join(dir, rec.ID, "backup"),
		installed: filepath.Join(u.applicationsDir, filepath.Base(rec.InstalledApp)),
		staged:    filepath.Join(u.applicationsDir, filepath.Base(rec.StagedApp)),
	}
	if resume {
		return r.resumeStep()
	}
	return r.prepare()
}

func readUpdateRecord(dir string) (Record, error) {
	rec, err := loadRecord(dir)
	if err != nil || rec.FromVersion == rec.ToVersion {
		return Record{}, errInvalidRecord
	}
	return rec, nil
}

type updateRun struct {
	*updater
	rec               Record
	release           func()
	dir, backupDir    string
	installed, staged string
}

func (r *updateRun) mark(point string) {
	if r.checkpoint != nil {
		r.checkpoint(point)
	}
}

func (r *updateRun) action(name string, fn func() error) error {
	r.mark("before " + name)
	err := fn()
	r.mark("after " + name)
	return err
}

func (r *updateRun) step(step, reason string) error {
	next := r.rec
	next.Step, next.Reason = step, reason
	if err := r.action("save "+step, func() error {
		if err := r.requireCurrent(); err != nil {
			return err
		}
		if err := saveRecord(r.dir, next); err != nil {
			return errors.New("could not write app update record")
		}
		return nil
	}); err != nil {
		return err
	}
	r.rec = next
	if r.logStep != nil {
		r.logStep(next)
	}
	return nil
}

func (r *updateRun) requireCurrent() error {
	current, err := readUpdateRecord(r.dir)
	if err != nil || current.ID != r.rec.ID || current.Step != r.rec.Step ||
		current.Reason != r.rec.Reason || current.FromVersion != r.rec.FromVersion || current.ToVersion != r.rec.ToVersion {
		return errInvalidRecord
	}
	return nil
}

func (r *updateRun) protectedAction(name string, fn func() error) error {
	return r.action(name, func() error {
		if err := r.requireCurrent(); err != nil {
			return err
		}
		return fn()
	})
}

func (r *updateRun) resumeStep() error {
	switch r.rec.Step {
	case "prepared", "waiting-for-exit", "backing-up":
		return r.abort("interrupted")
	case "swapping":
		return r.exchange(r.sys.Now().Add(exitTimeout))
	case "opening":
		return r.openNew()
	case "confirming":
		return r.confirm()
	case "undo-stopping":
		return r.stopNew()
	case "undo-swapping":
		return r.exchangeBack()
	case "undo-restoring":
		return r.restore()
	default:
		return errInvalidRecord
	}
}

func (r *updateRun) prepare() error {
	if err := r.step("waiting-for-exit", ""); err != nil {
		return err
	}
	deadline := r.sys.Now().Add(exitTimeout)
	if !r.waitForExit(deadline) {
		return r.abort("did-not-quit")
	}
	if !r.isVersion(r.installed, r.rec.FromVersion) {
		return r.unexpectedApp()
	}
	if err := r.step("backing-up", ""); err != nil {
		return err
	}
	if err := r.protectedAction("backup", func() error { return backupSettings(r.dataDir, r.backupDir) }); err != nil {
		if errors.Is(err, errInvalidRecord) {
			return err
		}
		return r.abort("backup-failed")
	}
	if err := r.step("swapping", ""); err != nil {
		return err
	}
	return r.exchange(deadline)
}

func (r *updateRun) exchange(deadline time.Time) error {
	version, err := r.sys.BundleVersion(r.installed)
	if err != nil {
		return r.unexpectedApp()
	}
	switch version {
	case r.rec.FromVersion:
		if !r.isVersion(r.staged, r.rec.ToVersion) {
			return r.abort("swap-failed")
		}
		// The old app may have been launched during backup or recovery.
		if !r.waitForExit(deadline) {
			return r.abort("did-not-quit")
		}
		if err := r.requireCurrent(); err != nil {
			return err
		}
		if err := r.sys.Swap(r.installed, r.staged); err != nil {
			if errors.Is(err, errSwapSync) {
				return errSwapSync // Leave swapping for replay, not an aborted ending.
			}
			return r.abort("swap-failed")
		}
	case r.rec.ToVersion:
		if err := r.flushExchange(); err != nil {
			return err
		}
	default:
		return r.unexpectedApp()
	}
	if err := r.step("opening", ""); err != nil {
		return err
	}
	return r.openNew()
}

func (r *updateRun) openNew() error {
	if !r.isVersion(r.installed, r.rec.ToVersion) {
		return r.unexpectedApp()
	}
	if err := r.requireCurrent(); err != nil {
		return err
	}
	pids, err := r.sys.RunningFrom(r.installed)
	if err != nil || len(pids) == 0 && r.sys.Open(r.installed) != nil {
		return r.beginUndo()
	}
	if err := r.step("confirming", ""); err != nil {
		return err
	}
	return r.confirm()
}

func (r *updateRun) confirm() error {
	deadline := r.sys.Now().Add(confirmTimeout)
	for {
		if r.hasConfirmation() {
			if !r.isVersion(r.installed, r.rec.ToVersion) {
				return r.unexpectedApp()
			}
			// Take the inventory before publishing the ending: once PAIR
			// sees it, a later attempt can begin staging its own app.
			earlier := r.earlierUpdates()
			if err := r.step("confirmed", ""); err != nil {
				return err
			}
			for _, old := range earlier {
				err := r.protectedAction("remove earlier update", func() error { return removeUpdateDir(old.parent, old.name) })
				if errors.Is(err, errInvalidRecord) {
					return err
				}
			}
			return nil
		}
		if !r.pollUntil(deadline) {
			return r.beginUndo()
		}
	}
}

func (r *updateRun) hasConfirmation() bool {
	f, err := openPlainFile(filepath.Join(r.dir, "confirmed.json"))
	if err != nil {
		return false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxRecordSize+1))
	if err != nil || len(b) > maxRecordSize {
		return false
	}
	var c struct {
		ID      string `json:"id"`
		Version string `json:"version"`
	}
	return json.Unmarshal(b, &c) == nil && c.ID == r.rec.ID && c.Version == r.rec.ToVersion
}

func (r *updateRun) beginUndo() error {
	if err := r.step("undo-stopping", "not-confirmed"); err != nil {
		return err
	}
	return r.stopNew()
}

func (r *updateRun) stopNew() error {
	if err := r.signalNew(r.sys.Terminate); err != nil || r.rec.Ended() {
		return err
	}
	if !r.waitForExit(r.sys.Now().Add(terminateGrace)) {
		if err := r.signalNew(r.sys.Kill); err != nil || r.rec.Ended() {
			return err
		}
		if !r.waitForExit(r.sys.Now().Add(killGrace)) {
			return r.step("needs-attention", "did-not-quit")
		}
	}
	if err := r.step("undo-swapping", r.rec.Reason); err != nil {
		return err
	}
	return r.exchangeBack()
}

func (r *updateRun) signalNew(signal func(int) error) error {
	if !r.isVersion(r.installed, r.rec.ToVersion) {
		return r.unexpectedApp()
	}
	pids, err := r.sys.RunningFrom(r.installed)
	if err != nil {
		// An unsuccessful scan never authorizes a signal. The wait will retry.
		return nil
	}
	for _, pid := range pids {
		if err := r.requireCurrent(); err != nil {
			return err
		}
		if !r.isVersion(r.installed, r.rec.ToVersion) {
			return r.unexpectedApp()
		}
		current, err := r.sys.RunningFrom(r.installed)
		if err == nil && pid > 0 && slices.Contains(current, pid) {
			// A process can exit before the signal. Decide by a fresh scan,
			// not by the signal's result.
			_ = signal(pid)
		}
	}
	return nil
}

func (r *updateRun) exchangeBack() error {
	version, err := r.sys.BundleVersion(r.installed)
	if err != nil {
		return r.unexpectedApp()
	}
	switch version {
	case r.rec.ToVersion:
		if !r.isVersion(r.staged, r.rec.FromVersion) {
			return r.unexpectedApp()
		}
		if !r.waitForExit(r.sys.Now().Add(exitTimeout)) {
			return r.step("needs-attention", "did-not-quit")
		}
		if err := r.requireCurrent(); err != nil {
			return err
		}
		if err := r.sys.Swap(r.installed, r.staged); err != nil {
			if errors.Is(err, errSwapSync) {
				return errSwapSync
			}
			return r.step("needs-attention", "swap-failed")
		}
	case r.rec.FromVersion:
		if err := r.flushExchange(); err != nil {
			return err
		}
	default:
		return r.unexpectedApp()
	}
	if err := r.step("undo-restoring", r.rec.Reason); err != nil {
		return err
	}
	return r.restore()
}

func (r *updateRun) flushExchange() error {
	// The prior helper may have stopped just after RENAME_SWAP, before
	// syncing its directory. Never record the next step until it is flushed.
	if err := r.action("sync exchange", func() error { return syncDirectory(r.applicationsDir) }); err != nil {
		return errSwapSync
	}
	return nil
}

func (r *updateRun) restore() error {
	if !r.isVersion(r.installed, r.rec.FromVersion) {
		return r.unexpectedApp()
	}
	if !r.waitForExit(r.sys.Now().Add(exitTimeout)) {
		return r.step("needs-attention", "restore-failed")
	}
	if err := r.protectedAction("restore", func() error { return restoreSettings(r.dataDir, r.backupDir) }); err != nil {
		if errors.Is(err, errInvalidRecord) {
			return err
		}
		return r.finishAndReopen("needs-attention", "restore-failed")
	}
	if err := r.discardStaged(); err != nil {
		return err
	}
	return r.finishAndReopen("undone", "not-confirmed")
}

func (r *updateRun) abort(reason string) error {
	if !r.isVersion(r.installed, r.rec.FromVersion) {
		return r.unexpectedApp()
	}
	if err := r.discardStaged(); err != nil {
		return err
	}
	return r.finishAndReopen("aborted", reason)
}

func (r *updateRun) discardStaged() error {
	if requireRealDir(r.staged) == nil && r.isVersion(r.staged, r.rec.ToVersion) {
		err := r.protectedAction("remove staged", func() error { return removeUpdateDir(r.applicationsDir, filepath.Base(r.staged)) })
		if errors.Is(err, errInvalidRecord) {
			return err
		}
		// A failed removal does not prevent reporting the ending.
	}
	return nil
}

func (r *updateRun) unexpectedApp() error {
	return r.step("needs-attention", "unexpected-app")
}

func (r *updateRun) finishAndReopen(step, reason string) error {
	if err := r.step(step, reason); err != nil {
		return err
	}
	r.release()
	limit := exitTimeout
	if step == "aborted" && reason == "did-not-quit" {
		limit = didNotQuitGrace
	}
	deadline := r.sys.Now().Add(limit)
	for {
		same, err := r.sameUpdate()
		if err != nil || !same {
			return err
		}
		pids, err := r.sys.RunningFrom(r.installed)
		if err == nil && len(pids) == 0 {
			if !r.isVersion(r.installed, r.rec.FromVersion) {
				return errors.New("installed app changed before reopen")
			}
			same, err := r.sameUpdate()
			if err != nil || !same {
				return err
			}
			if r.sys.Open(r.installed) != nil {
				return errors.New("could not reopen installed app")
			}
			return nil
		}
		if !r.pollUntil(deadline) {
			return nil
		}
	}
}

func (r *updateRun) sameUpdate() (bool, error) {
	current, err := readUpdateRecord(r.dir)
	return current.ID == r.rec.ID, err
}

func (r *updateRun) isVersion(bundle, want string) bool {
	got, err := r.sys.BundleVersion(bundle)
	return err == nil && got == want
}

func (r *updateRun) waitForExit(deadline time.Time) bool {
	for {
		pids, err := r.sys.RunningFrom(r.installed)
		if err == nil && len(pids) == 0 {
			return true
		}
		if !r.pollUntil(deadline) {
			return false
		}
	}
}

func (r *updateRun) pollUntil(deadline time.Time) bool {
	left := deadline.Sub(r.sys.Now())
	if left <= 0 {
		return false
	}
	r.sys.Sleep(min(left, pollInterval))
	return true
}

type cleanupDir struct{ parent, name string }

func (r *updateRun) earlierUpdates() []cleanupDir {
	var earlier []cleanupDir
	for _, dir := range []string{r.applicationsDir, r.dir} {
		if requireRealDir(dir) != nil {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			id := e.Name()
			if dir == r.applicationsDir {
				var ok bool
				id, ok = strings.CutPrefix(id, stagingPrefix)
				if !ok {
					continue
				}
				id, ok = strings.CutSuffix(id, stagingSuffix)
				if !ok {
					continue
				}
			}
			if e.IsDir() && id != r.rec.ID && updateID.MatchString(id) {
				earlier = append(earlier, cleanupDir{parent: dir, name: e.Name()})
			}
		}
	}
	return earlier
}

func removeUpdateDir(parent, name string) error {
	// Only exact directory entries are removed, including on case-folded
	// volumes. RemoveAll does not descend into symlinks within the tree.
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == name && e.IsDir() }) {
		return nil
	}
	if err := os.RemoveAll(filepath.Join(parent, name)); err != nil {
		return err
	}
	return syncDirectory(parent)
}
