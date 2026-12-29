// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package enginecoord

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Read and Update wait this long for another holder. Tests shorten it.
var storeLockWait = 2 * time.Second

const storeLockPause = 20 * time.Millisecond

// A peek that finds a link count of zero retries with doubling pauses, about
// 51ms in all, then reports the entry unsafe.
const (
	storePeekRetries   = 10
	storePeekFirstWait = 50 * time.Microsecond
)

// Tests replace these to hold a replaced file's link count at zero.
var (
	storeEntryStat = unix.Fstatat
	storePeekPause = time.Sleep
)

// lockStore retries TryLock while the store is busy, up to storeLockWait.
func lockStore(parent string, resource Resource) (*Lock, error) {
	deadline := time.Now().Add(storeLockWait)
	for {
		lock, err := TryLock(parent, resource)
		if !errors.Is(err, ErrBusy) {
			return lock, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, err
		}
		time.Sleep(min(storeLockPause, remaining))
	}
}

type storeTxn struct {
	*lockState
	parent, lock, data string
	marker             *os.File
	probe              func(storeStage) error
}

// Operation-local fault/checkpoint seam. Production always uses nil.
type storeStage string

const (
	writeTemp         storeStage = "write temp"
	syncTemp          storeStage = "sync temp"
	closeTemp         storeStage = "close temp"
	renameTemp        storeStage = "rename"
	syncPublication   storeStage = "sync publication"
	syncCurrent       storeStage = "sync current"
	createMarker      storeStage = "create marker"
	syncMarker        storeStage = "sync marker"
	syncControl       storeStage = "sync control"
	syncDataDirectory storeStage = "sync data directory"
	releaseLock       storeStage = "release lock"
)

func (tx *storeTxn) before(stage storeStage) error {
	if tx.probe == nil {
		return nil
	}
	return tx.probe(stage)
}

func (tx *storeTxn) sync(stage storeStage, fd int) error {
	if err := tx.before(stage); err != nil {
		return err
	}
	return syncDescriptor(fd)
}

func (tx *storeTxn) markerName() string { return tx.data + ".initialized" }

func transactStore(parent string, resource Resource, change func([]byte) ([]byte, error)) ([]byte, error) {
	return transactStoreWithProbe(parent, resource, change, nil)
}

func transactStoreWithProbe(parent string, resource Resource, change func([]byte) ([]byte, error), probe func(storeStage) error) ([]byte, error) {
	return runStore(parent, resource, change, probe, nil)
}

func runStore(parent string, resource Resource, change func([]byte) ([]byte, error), probe func(storeStage) error, onMissing func()) (result []byte, err error) {
	data, err := resource.storeName()
	if err != nil {
		return nil, err
	}
	lock, err := lockStore(parent, resource)
	if err != nil {
		return nil, err
	}
	published := false
	defer func() {
		var releaseFault error
		if probe != nil {
			releaseFault = probe(releaseLock)
		}
		if closeErr := errors.Join(releaseFault, lock.Close()); closeErr != nil {
			result = nil
			if published {
				closeErr = fmt.Errorf("%w: release store lock: %w", ErrUncertain, closeErr)
			}
			err = errors.Join(err, closeErr)
		}
	}()
	name, _ := resource.lockName() // storeName already restricted the resource.
	tx := storeTxn{lockState: lock.state, parent: parent, lock: name, data: data, probe: probe}
	tx.marker, err = openStoreEntry(tx.controlFD, tx.markerName())
	if err != nil {
		return nil, err
	}
	defer func() {
		if tx.marker != nil {
			_ = tx.marker.Close()
		}
	}()
	file, err := openStoreEntry(tx.parentFD, data)
	if err != nil {
		return nil, err
	}
	var current []byte
	if file == nil && tx.marker != nil {
		if err := tx.verifyData(nil); err != nil {
			return nil, err
		}
		if onMissing == nil {
			return nil, errStoreMissing
		}
		onMissing()
		// The marker is what blocks until the publication, so flush it first.
		if err := tx.recordInitialization(); err != nil {
			return nil, err
		}
	}
	if file != nil {
		defer file.Close()
		if err := tx.verifyData(file); err != nil {
			return nil, err
		}
		// A predecessor may have exited or failed just after rename. There
		// is no in-memory success flag to consult: establish durability
		// again for the visible data and marker before handing out bytes.
		if err := tx.sync(syncCurrent, int(file.Fd())); err != nil {
			return nil, fmt.Errorf("%w: sync current store: %w", ErrUncertain, err)
		}
		if err := tx.recordInitialization(); err != nil {
			return nil, err
		}
		current, err = io.ReadAll(file)
		if err != nil {
			return nil, fmt.Errorf("read store: %w", err)
		}
	}
	if err := tx.verifyData(file); err != nil {
		return nil, err
	}
	if change == nil {
		return current, nil
	}
	next, err := change(current)
	if err != nil {
		return nil, err
	}
	if next == nil {
		return nil, tx.verifyData(file)
	}
	err = tx.publish(file, next)
	published = err == nil
	return nil, err
}

// Stat before opening to reject special objects, then check that the pinned
// read-only descriptor still designates the validated entry.
func openStoreEntry(dir int, name string) (*os.File, error) {
	return openReadStoreEntry(dir, name, true)
}

// A peek can read either side of an atomic rename. It validates the opened
// inode without demanding that the name still identify that version.
func openReadStoreEntry(dir int, name string, verifyName bool) (*os.File, error) {
	retries := 0
	if !verifyName {
		retries = storePeekRetries
	}
	return openReadStoreEntryOnce(dir, name, verifyName, retries)
}

func openReadStoreEntryOnce(dir int, name string, verifyName bool, retries int) (*os.File, error) {
	var named, opened unix.Stat_t
	if err := storeEntryStat(dir, name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, nil
		}
		return nil, namespaceError("stat store entry", err)
	}
	// Linux drops the replaced inode's link count before the rename makes the
	// new one visible, so give the rename time to finish.
	if retries > 0 && named.Nlink == 0 {
		return retryStorePeek(dir, name, retries)
	}
	if err := lockFile.validate(&named); err != nil {
		return nil, err
	}
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, namespaceOpenError(dir, name, "open store entry", err)
	}
	if err = unix.Fstat(fd, &opened); err == nil {
		if retries > 0 && opened.Nlink == 0 {
			// An atomic replacement can unlink the opened inode before Fstat.
			_ = unix.Close(fd)
			return retryStorePeek(dir, name, retries)
		}
		err = lockFile.validate(&opened)
	}
	if err == nil && verifyName {
		err = sameIdentity(&named, &opened)
		if err == nil {
			err = checkEntryIdentity(dir, name, fd, lockFile)
		}
	}
	if err == nil {
		err = checkFilesystem(fd)
	}
	if err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func retryStorePeek(dir int, name string, retries int) (*os.File, error) {
	storePeekPause(storePeekFirstWait << (storePeekRetries - retries))
	return openReadStoreEntryOnce(dir, name, false, retries-1)
}

func (tx *storeTxn) verifyData(file *os.File) error {
	if err := tx.verifyNamespace(tx.parent, tx.lock); err != nil {
		return err
	}
	if err := tx.verifyMarker(); err != nil {
		return err
	}
	return verifyStoreEntry(tx.parentFD, tx.data, file)
}

func (tx *storeTxn) verifyMarker() error {
	if err := verifyStoreEntry(tx.controlFD, tx.markerName(), tx.marker); err != nil {
		return err
	}
	if tx.marker != nil {
		var st unix.Stat_t
		if err := unix.Fstat(int(tx.marker.Fd()), &st); err != nil {
			return fmt.Errorf("stat initialization marker: %w", err)
		}
		if st.Size != 0 {
			return fmt.Errorf("%w: unexpected initialization marker contents", ErrUnsafe)
		}
	}
	return nil
}

func (tx *storeTxn) recordInitialization() error {
	if tx.marker == nil {
		if err := tx.before(createMarker); err != nil {
			return fmt.Errorf("create initialization marker: %w", err)
		}
		fd, err := unix.Openat(tx.controlFD, tx.markerName(), fileFlags|unix.O_CREAT|unix.O_EXCL, 0o600)
		if err != nil {
			return namespaceOpenError(tx.controlFD, tx.markerName(), "create initialization marker", err)
		}
		tx.marker = os.NewFile(uintptr(fd), tx.markerName())
	}
	if err := tx.verifyMarker(); err != nil {
		return err
	}
	// Flush the marker, its directory and the data parent, in that order.
	// Never remove the marker, including on an incomplete first publish.
	for _, op := range []struct {
		stage storeStage
		fd    int
	}{{syncMarker, int(tx.marker.Fd())}, {syncControl, tx.controlFD}, {syncDataDirectory, tx.parentFD}} {
		if err := tx.sync(op.stage, op.fd); err != nil {
			return fmt.Errorf("%w: %s: %w", ErrUncertain, op.stage, err)
		}
	}
	return nil
}

func verifyStoreEntry(dir int, name string, file *os.File) error {
	if file != nil {
		return checkEntryIdentity(dir, name, int(file.Fd()), lockFile)
	}
	var st unix.Stat_t
	switch err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); {
	case errors.Is(err, unix.ENOENT):
		return nil
	case err != nil:
		return namespaceError("verify absent store", err)
	default:
		return fmt.Errorf("%w: absent store entry appeared", ErrUnsafe)
	}
}

func (tx *storeTxn) publish(old *os.File, next []byte) (err error) {
	temp := "." + tx.data + ".tmp-" + rand.Text()
	fd, err := unix.Openat(tx.parentFD, temp, fileFlags|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create store temp: %w", err)
	}
	f := os.NewFile(uintptr(fd), temp)
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()
	var owned unix.Stat_t
	if err := unix.Fstat(fd, &owned); err != nil {
		return fmt.Errorf("stat store temp: %w", err)
	}
	renamed := false
	pin := -1
	defer func() {
		if !renamed {
			if cleanupErr := tx.removeOwnedTemp(temp, &owned); cleanupErr != nil {
				err = errors.Join(err, cleanupErr)
			}
		}
		if pin >= 0 {
			_ = unix.Close(pin)
		}
	}()
	if err := lockFile.validate(&owned); err != nil {
		return err
	}
	// Keep the identity pinned even after the writable handle is closed.
	// Otherwise the inode number could be recycled before rename or cleanup.
	pin, err = unix.Openat(tx.parentFD, temp, pinFlags, 0)
	if err != nil {
		return namespaceOpenError(tx.parentFD, temp, "pin store temp", err)
	}
	var pinned unix.Stat_t
	if err := unix.Fstat(pin, &pinned); err != nil {
		return fmt.Errorf("stat pinned store temp: %w", err)
	}
	if err := sameIdentity(&pinned, &owned); err != nil {
		return err
	}
	if err := tx.before(writeTemp); err != nil {
		return fmt.Errorf("write store temp: %w", err)
	}
	if _, err := f.Write(next); err != nil {
		return fmt.Errorf("write store temp: %w", err)
	}
	if err := tx.sync(syncTemp, fd); err != nil {
		return fmt.Errorf("sync store temp: %w", err)
	}
	closeFault := tx.before(closeTemp)
	err = f.Close()
	f = nil
	if err := errors.Join(closeFault, err); err != nil {
		return fmt.Errorf("close store temp: %w", err)
	}
	if err := tx.verifyData(old); err != nil {
		return err
	}
	if old == nil {
		// From here the marker may exist even if creating it failed, and it
		// blocks the store until the data is published.
		defer func() {
			if err != nil && !renamed {
				err = fmt.Errorf("%w: incomplete first publication: %w", ErrUncertain, err)
			}
		}()
	}
	if tx.marker == nil {
		if err := tx.recordInitialization(); err != nil {
			return err
		}
	}
	if err := tx.before(renameTemp); err != nil {
		return fmt.Errorf("rename store temp: %w", err)
	}
	if err := tx.verifyData(old); err != nil {
		return err
	}
	if err := verifyStoreSnapshot(tx.parentFD, temp, &owned); err != nil {
		return err
	}
	if err := unix.Renameat(tx.parentFD, temp, tx.parentFD, tx.data); err != nil {
		// A failed rename can still have taken effect, for example with EIO.
		return fmt.Errorf("%w: rename store temp: %w", ErrUncertain, err)
	}
	renamed = true
	if err := tx.sync(syncPublication, tx.parentFD); err != nil {
		return fmt.Errorf("%w: sync published store directory: %w", ErrUncertain, err)
	}
	if err := tx.verifyNamespace(tx.parent, tx.lock); err != nil {
		return fmt.Errorf("%w: %w", ErrUncertain, err)
	}
	if err := tx.verifyMarker(); err != nil {
		return fmt.Errorf("%w: %w", ErrUncertain, err)
	}
	if err := verifyStoreSnapshot(tx.parentFD, tx.data, &owned); err != nil {
		return fmt.Errorf("%w: %w", ErrUncertain, err)
	}
	return nil
}

func (tx *storeTxn) removeOwnedTemp(name string, owned *unix.Stat_t) error {
	var entry unix.Stat_t
	if err := unix.Fstatat(tx.parentFD, name, &entry, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("stat temp for cleanup: %w", err)
	}
	if sameIdentity(&entry, owned) != nil {
		return nil // Never remove a substituted entry.
	}
	if err := unix.Unlinkat(tx.parentFD, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("remove store temp: %w", err)
	}
	return nil
}

func verifyStoreSnapshot(dir int, name string, owned *unix.Stat_t) error {
	var entry unix.Stat_t
	if err := unix.Fstatat(dir, name, &entry, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return namespaceError("stat store snapshot", err)
	}
	if err := sameIdentity(&entry, owned); err != nil {
		return err
	}
	return lockFile.validate(&entry)
}

func repairUpdate(parent string, resource Resource, change func([]byte) ([]byte, error)) error {
	return transactRepair(parent, resource, change, nil)
}

// transactRepair is Update for Repair: an initialized store without data is
// handed to change as nil, like first absence, and then published.
func transactRepair(parent string, resource Resource, change func([]byte) ([]byte, error), probe func(storeStage) error) error {
	_, err := runStore(parent, resource, change, probe, func() {})
	return err
}

func resetStore(parent string, resource Resource, next []byte, rejects func([]byte) bool, probe func(storeStage) error) (bool, error) {
	missing, replaced := false, false
	_, err := runStore(parent, resource, func(current []byte) ([]byte, error) {
		// A nil current without missing data is first absence.
		if !missing && (current == nil || !rejects(current)) {
			return nil, nil
		}
		replaced = true
		return next, nil
	}, probe, func() { missing = true })
	if err != nil {
		return false, err
	}
	return replaced, nil
}
