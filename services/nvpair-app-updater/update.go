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
	versionTimeout  = 10 * time.Second
	verifyTimeout   = 30 * time.Second
	openTimeout     = 30 * time.Second
	openRetryDelay  = 5 * time.Second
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
	errCheckFailed   = errors.New("could not verify app state")
)

type checkResult uint8

const (
	checkMatch checkResult = iota
	checkMismatch
	checkUnknown
)

type system interface {
	RunningFrom(bundle string) ([]int, error)
	Swap(a, b string) error
	BundleVersion(bundle string, deadline time.Time) (string, error)
	Open(bundle string, deadline time.Time) error
	OwnsDir(path string) (bool, error)
	Identity(dir string) (AppIdentity, error)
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
	deadline := r.sys.Now().Add(verifyTimeout)
	var owner checkResult
	switch rec.Step {
	case "prepared", "waiting-for-exit", "backing-up", "swapping":
		owner = r.checkOwner(r.installed, deadline)
	default:
		owner = r.checkOwners(deadline)
	}
	switch owner {
	case checkMismatch:
		return r.unexpectedApp()
	case checkUnknown:
		return errCheckFailed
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
	return r.save(next)
}

func (r *updateRun) save(next Record) error {
	if err := r.action("save "+next.Step, func() error {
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
		current.Reason != r.rec.Reason || current.FromVersion != r.rec.FromVersion || current.ToVersion != r.rec.ToVersion ||
		!slices.Equal(current.RequiredWorkers, r.rec.RequiredWorkers) ||
		current.OldApp != r.rec.OldApp || current.NewApp != r.rec.NewApp {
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
		return r.resumeExchange()
	case "opening":
		return r.openNew()
	case "confirming":
		return r.confirm(r.sys.Now())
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
	if !r.waitForExit(deadline, r.installed) {
		return r.abort("did-not-quit")
	}
	switch r.checkInstalledAndOwner(r.rec.FromVersion, deadline) {
	case checkMismatch:
		return r.unexpectedApp()
	case checkUnknown:
		return r.abort("swap-failed")
	}
	if r.checkStaged(deadline) != checkMatch {
		return r.abort("swap-failed")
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
	next := r.rec
	next.Step, next.Reason = "swapping", ""
	oldApp, oldRead := r.readIdentity(r.installed, deadline)
	newApp, newRead := r.readIdentity(r.staged, deadline)
	if !oldRead || !newRead {
		return r.abort("swap-failed")
	}
	// A folder that vanished since the checks reads as empty, which no record may hold.
	if oldApp == (AppIdentity{}) {
		return r.unexpectedApp()
	}
	if newApp == (AppIdentity{}) {
		return r.abort("swap-failed")
	}
	next.OldApp, next.NewApp = oldApp, newApp
	if err := r.save(next); err != nil {
		return err
	}
	return r.exchange(deadline)
}

func (r *updateRun) resumeExchange() error {
	version, ok := r.readVersion(r.installed, r.sys.Now().Add(verifyTimeout))
	if !ok {
		return errCheckFailed
	}
	return r.exchangeWithVersion(version, r.sys.Now().Add(exitTimeout))
}

func (r *updateRun) exchange(deadline time.Time) error {
	version, ok := r.readVersion(r.installed, deadline)
	if !ok {
		return r.abort("swap-failed")
	}
	return r.exchangeWithVersion(version, deadline)
}

func (r *updateRun) exchangeWithVersion(version string, deadline time.Time) error {
	switch version {
	case r.rec.FromVersion:
		if r.checkStaged(deadline) != checkMatch {
			return r.abort("swap-failed")
		}
		// The old app may have been launched during backup or recovery.
		if !r.waitForExit(deadline, r.installed) {
			return r.abort("did-not-quit")
		}
		switch r.checkApp(r.installed, r.rec.OldApp, deadline) {
		case checkMismatch:
			return r.unexpectedApp()
		case checkUnknown:
			return r.abort("swap-failed")
		}
		// The versions were proven above. Only the folders here, so that nothing
		// slow runs between the last process scan and the exchange.
		if r.checkApp(r.staged, r.rec.NewApp, deadline) != checkMatch {
			return r.abort("swap-failed")
		}
		if !r.sys.Now().Before(deadline) {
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
		switch r.checkPair(r.rec.ToVersion, deadline) {
		case checkMismatch:
			return r.unexpectedApp()
		case checkUnknown:
			return errCheckFailed
		}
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
	deadline := r.sys.Now().Add(openTimeout)
	switch r.checkInstalledAndOwners(r.rec.ToVersion, deadline) {
	case checkMismatch:
		return r.unexpectedApp()
	case checkUnknown:
		return errCheckFailed
	}
	if !r.sys.Now().Before(deadline) {
		return errCheckFailed
	}
	if err := r.requireCurrent(); err != nil {
		return err
	}
	// A bundled CLI or a desktop about to exit is not confirmation.
	_ = r.sys.Open(r.installed, deadline)
	// Count the retry delay from the return of the first launch request.
	lastOpen := r.sys.Now()
	if err := r.step("confirming", ""); err != nil {
		return err
	}
	return r.confirm(lastOpen)
}

func (r *updateRun) confirm(lastOpen time.Time) error {
	deadline := r.sys.Now().Add(confirmTimeout)
	retryAt := lastOpen.Add(openRetryDelay)
	for {
		if r.hasConfirmation() {
			verifyDeadline := r.sys.Now().Add(verifyTimeout)
			switch r.checkInstalledAndOwners(r.rec.ToVersion, verifyDeadline) {
			case checkMismatch:
				return r.unexpectedApp()
			case checkUnknown:
				return errCheckFailed
			}
			// Take the inventory before publishing the ending: once PAIR
			// sees it, a later attempt can begin staging its own app.
			earlier := r.earlierUpdates()
			if err := r.step("confirmed", ""); err != nil {
				return err
			}
			for _, old := range earlier {
				err := r.removeUpdateDir("remove earlier update", old.parent, old.name)
				if errors.Is(err, errInvalidRecord) {
					return err
				}
			}
			return nil
		}
		if !r.sys.Now().Before(deadline) {
			break
		}
		if !retryAt.IsZero() && !r.sys.Now().Before(retryAt) {
			if err := r.retryOpen(deadline, &retryAt); err != nil || r.rec.Ended() {
				return err
			}
			// Check again before sleeping in case confirmation arrived while Open blocked,
			// without spinning when a running process defers the retry.
			if r.hasConfirmation() {
				continue
			}
		}
		r.pollUntil(deadline)
	}
	return r.beginUndo()
}

func (r *updateRun) retryOpen(deadline time.Time, retryAt *time.Time) error {
	pids, err := r.sys.RunningFrom(r.installed)
	if err != nil || len(pids) != 0 || !r.sys.Now().Before(deadline) {
		return nil
	}
	switch r.checkInstalledAndOwnersOnce(r.rec.ToVersion, deadline) {
	case checkMismatch:
		return r.unexpectedApp()
	case checkUnknown:
		// Never end an update because an optional retry could not verify the app.
		*retryAt = time.Time{}
		return nil
	}
	// A launch may have completed while checking the bundle version.
	pids, err = r.sys.RunningFrom(r.installed)
	if err != nil || len(pids) != 0 || !r.sys.Now().Before(deadline) {
		return nil
	}
	commandDeadline := r.commandDeadline(deadline, openTimeout)
	if err := r.requireCurrent(); err != nil {
		return err
	}
	*retryAt = time.Time{} // An attempt counts even when open fails.
	_ = r.sys.Open(r.installed, commandDeadline)
	return nil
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
	// Start the grace period after the signal pass, not before its queries.
	if !r.waitForExit(r.sys.Now().Add(terminateGrace), r.installed) {
		if err := r.signalNew(r.sys.Kill); err != nil || r.rec.Ended() {
			return err
		}
		if !r.waitForExit(r.sys.Now().Add(killGrace), r.installed) {
			return r.step("needs-attention", "did-not-quit")
		}
	}
	if err := r.step("undo-swapping", r.rec.Reason); err != nil {
		return err
	}
	return r.exchangeBack()
}

func (r *updateRun) signalNew(signal func(int) error) error {
	switch r.checkInstalledAndOwners(r.rec.ToVersion, r.sys.Now().Add(verifyTimeout)) {
	case checkMismatch:
		return r.unexpectedApp()
	case checkUnknown:
		return errCheckFailed
	}
	pids, err := r.sys.RunningFrom(r.installed)
	if err != nil {
		return nil
	} // Never authorize a signal on a failed scan.
	for _, pid := range pids {
		current, err := r.sys.RunningFrom(r.installed)
		if err == nil && pid > 0 && slices.Contains(current, pid) {
			if err := r.requireCurrent(); err != nil {
				return err
			}
			// A process can exit before the signal. Decide by a fresh scan,
			// not by the signal's result.
			_ = signal(pid)
		}
	}
	return nil
}

func (r *updateRun) exchangeBack() error {
	deadline := r.sys.Now().Add(exitTimeout)
	version, ok := r.readVersion(r.installed, deadline)
	if !ok {
		return errCheckFailed
	}
	switch version {
	case r.rec.ToVersion:
		switch r.checkVersion(r.staged, r.rec.FromVersion, deadline) {
		case checkMismatch:
			return r.unexpectedApp()
		case checkUnknown:
			return errCheckFailed
		}
		// Before waiting: a running app that was installed by hand is not ours.
		switch r.checkPair(r.rec.ToVersion, deadline) {
		case checkMismatch:
			return r.unexpectedApp()
		case checkUnknown:
			return errCheckFailed
		}
		if !r.waitForExit(deadline, r.installed) {
			return r.step("needs-attention", "did-not-quit")
		}
		switch r.checkPair(r.rec.ToVersion, deadline) {
		case checkMismatch:
			return r.unexpectedApp()
		case checkUnknown:
			return errCheckFailed
		}
		if !r.sys.Now().Before(deadline) {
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
	if err := r.protectedAction("sync exchange", func() error { return syncDirectory(r.applicationsDir) }); err != nil {
		if errors.Is(err, errInvalidRecord) {
			return err
		}
		return errSwapSync
	}
	return nil
}

func (r *updateRun) restore() error {
	deadline := r.sys.Now().Add(exitTimeout)
	switch r.checkVersion(r.installed, r.rec.FromVersion, deadline) {
	case checkMismatch:
		return r.unexpectedApp()
	case checkUnknown:
		return errCheckFailed
	}
	switch r.checkPair(r.rec.FromVersion, deadline) {
	case checkMismatch:
		return r.unexpectedApp()
	case checkUnknown:
		return errCheckFailed
	}
	if !r.waitForExit(deadline, r.installed, r.staged) {
		return r.step("needs-attention", "restore-failed")
	}
	switch r.checkPair(r.rec.FromVersion, deadline) {
	case checkMismatch:
		return r.unexpectedApp()
	case checkUnknown:
		return errCheckFailed
	}
	if !r.sys.Now().Before(deadline) {
		return r.step("needs-attention", "restore-failed")
	}
	if err := r.protectedAction("restore", func() error { return restoreSettings(r.dataDir, r.backupDir) }); err != nil {
		if errors.Is(err, errInvalidRecord) {
			return err
		}
		return r.finishAndReopen("needs-attention", "restore-failed")
	}
	return r.finishAndReopen("undone", "not-confirmed")
}

func (r *updateRun) abort(reason string) error {
	deadline := r.sys.Now().Add(verifyTimeout)
	switch r.checkInstalledAndOwner(r.rec.FromVersion, deadline) {
	case checkMismatch:
		return r.unexpectedApp()
	case checkUnknown:
		return errCheckFailed
	}
	return r.finishAndReopen("aborted", reason)
}

func (r *updateRun) discardStaged() error {
	deadline := r.sys.Now().Add(verifyTimeout)
	if r.checkApp(r.staged, r.rec.NewApp, deadline) == checkMatch && r.checkVersion(r.staged, r.rec.ToVersion, deadline) == checkMatch {
		err := r.removeUpdateDir("remove staged", r.applicationsDir, filepath.Base(r.staged))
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
	// Once deletion starts, replay must never exchange a partial stage.
	if step == "aborted" || step == "undone" {
		if err := r.discardStaged(); err != nil {
			return err
		}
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
		if err == nil && len(pids) == 0 && r.sys.Now().Before(deadline) {
			switch r.checkVersion(r.installed, r.rec.FromVersion, deadline) {
			case checkMismatch:
				return errors.New("installed app changed before reopen")
			case checkUnknown:
				return errors.New("could not verify installed app before reopen")
			}
			switch r.checkApp(r.installed, r.rec.OldApp, deadline) {
			case checkMismatch:
				return errors.New("installed app changed before reopen")
			case checkUnknown:
				return errors.New("could not verify installed app before reopen")
			}
			if !r.sys.Now().Before(deadline) {
				return nil
			}
			commandDeadline := r.commandDeadline(deadline, openTimeout)
			same, err := r.sameUpdate()
			if err != nil || !same {
				return err
			}
			if err := r.requireCurrent(); err != nil {
				return err
			}
			if r.sys.Open(r.installed, commandDeadline) != nil {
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

func (r *updateRun) checkOwner(path string, deadline time.Time) checkResult {
	for {
		owned, err := r.sys.OwnsDir(path)
		if err == nil {
			if owned {
				return checkMatch
			}
			return checkMismatch
		}
		if !r.pollUntil(deadline) {
			return checkUnknown
		}
	}
}

func (r *updateRun) checkOwners(deadline time.Time) checkResult {
	res := r.checkOwner(r.installed, deadline)
	if res != checkMatch {
		return res
	}
	return r.checkOwner(r.staged, deadline)
}

// checkApp proves that path is a folder this user owns and, once the update has
// recorded it, that it is still the same folder.
func (r *updateRun) checkApp(path string, want AppIdentity, deadline time.Time) checkResult {
	res := r.checkOwner(path, deadline)
	if res != checkMatch || want == (AppIdentity{}) {
		return res
	}
	got, ok := r.readIdentity(path, deadline)
	switch {
	case !ok:
		return checkUnknown
	case got != want:
		return checkMismatch
	}
	return checkMatch
}

// readIdentity reports false only when the folder could not be read. A missing
// folder reads as the empty identity.
func (r *updateRun) readIdentity(path string, deadline time.Time) (AppIdentity, bool) {
	for {
		got, err := r.sys.Identity(path)
		if err == nil {
			return got, true
		}
		if !r.pollUntil(deadline) {
			return AppIdentity{}, false
		}
	}
}

// identities returns the folders expected at the installed and staged paths
// while the installed app has the version want.
func (r *updateRun) identities(want string) (installed, staged AppIdentity) {
	if want == r.rec.FromVersion {
		return r.rec.OldApp, r.rec.NewApp
	}
	return r.rec.NewApp, r.rec.OldApp
}

func (r *updateRun) checkPair(want string, deadline time.Time) checkResult {
	installed, staged := r.identities(want)
	res := r.checkApp(r.installed, installed, deadline)
	if res != checkMatch {
		return res
	}
	return r.checkApp(r.staged, staged, deadline)
}

func (r *updateRun) checkInstalledAndOwner(want string, deadline time.Time) checkResult {
	res := r.checkVersion(r.installed, want, deadline)
	if res != checkMatch {
		return res
	}
	installed, _ := r.identities(want)
	return r.checkApp(r.installed, installed, deadline)
}

func (r *updateRun) checkStaged(deadline time.Time) checkResult {
	res := r.checkApp(r.staged, r.rec.NewApp, deadline)
	if res != checkMatch {
		return res
	}
	return r.checkVersion(r.staged, r.rec.ToVersion, deadline)
}

func (r *updateRun) checkInstalledAndOwners(want string, deadline time.Time) checkResult {
	res := r.checkVersion(r.installed, want, deadline)
	if res != checkMatch {
		return res
	}
	return r.checkPair(want, deadline)
}

func (r *updateRun) checkInstalledAndOwnersOnce(want string, deadline time.Time) checkResult {
	if !r.sys.Now().Before(deadline) {
		return checkUnknown
	}
	got, err := r.bundleVersion(r.installed, deadline)
	if err != nil {
		return checkUnknown
	}
	if got != want {
		return checkMismatch
	}
	installed, staged := r.identities(want)
	for _, app := range []struct {
		path string
		want AppIdentity
	}{{r.installed, installed}, {r.staged, staged}} {
		owned, err := r.sys.OwnsDir(app.path)
		if err != nil {
			return checkUnknown
		}
		if !owned {
			return checkMismatch
		}
		identity, err := r.sys.Identity(app.path)
		if err != nil {
			return checkUnknown
		}
		if identity != app.want {
			return checkMismatch
		}
	}
	return checkMatch
}

func (r *updateRun) commandDeadline(phase time.Time, limit time.Duration) time.Time {
	deadline := r.sys.Now().Add(limit)
	if phase.Before(deadline) {
		return phase
	}
	return deadline
}

func (r *updateRun) bundleVersion(bundle string, deadline time.Time) (string, error) {
	return r.sys.BundleVersion(bundle, r.commandDeadline(deadline, versionTimeout))
}

func (r *updateRun) readVersion(bundle string, deadline time.Time) (string, bool) {
	for r.sys.Now().Before(deadline) {
		got, err := r.bundleVersion(bundle, deadline)
		if err == nil {
			return got, true
		}
		if !r.pollUntil(deadline) {
			return "", false
		}
	}
	return "", false
}

func (r *updateRun) checkVersion(bundle, want string, deadline time.Time) checkResult {
	got, ok := r.readVersion(bundle, deadline)
	if !ok {
		return checkUnknown
	}
	if got == want {
		return checkMatch
	}
	return checkMismatch
}

func (r *updateRun) waitForExit(deadline time.Time, bundles ...string) bool {
	for r.sys.Now().Before(deadline) {
		clear := true
		for _, bundle := range bundles {
			pids, err := r.sys.RunningFrom(bundle)
			clear = clear && err == nil && len(pids) == 0
		}
		if clear && r.sys.Now().Before(deadline) {
			return true
		}
		r.pollUntil(deadline)
	}
	return false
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

func (r *updateRun) removeUpdateDir(action, parent, name string) error {
	return r.action(action, func() error { return r.removeOwnedDir(parent, name) })
}

func (r *updateRun) removeOwnedDir(parent, name string) error {
	// Only exact directory entries are removed, including on case-folded
	// volumes. RemoveAll does not descend into symlinks within the tree.
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == name && e.IsDir() }) {
		return nil
	}
	path := filepath.Join(parent, name)
	owned, err := r.sys.OwnsDir(path)
	if err != nil || !owned {
		return nil
	}
	if err := r.requireCurrent(); err != nil {
		return err
	}
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	return syncDirectory(parent)
}
