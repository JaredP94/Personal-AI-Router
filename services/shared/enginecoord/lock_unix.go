// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package enginecoord

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	dirFlags  = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fileFlags = unix.O_RDWR | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK | unix.O_NOCTTY
)

func tryLock(parent string, resource Resource) (*Lock, error) {
	name, err := resource.lockName()
	if err != nil {
		return nil, err
	}
	p, err := openParent(parent)
	if err != nil {
		return nil, err
	}
	s := &lockState{parentFD: p, controlFD: -1, lockFD: -1}
	keep := false
	defer func() {
		if !keep {
			_ = s.release()
		}
	}()
	if err := checkFilesystem(p); err != nil {
		return nil, err
	}
	if err := verifyParent(parent, p); err != nil {
		return nil, err
	}
	if err := unix.Mkdirat(p, controlName, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return nil, fmt.Errorf("create control directory: %w", err)
	}
	s.controlFD, err = unix.Openat(p, controlName, dirFlags, 0)
	if err != nil {
		return nil, namespaceOpenError(p, controlName, "open control directory", err)
	}
	if err := checkEntryIdentity(p, controlName, s.controlFD, controlDirectory); err != nil {
		return nil, err
	}
	if err := checkFilesystem(s.controlFD); err != nil {
		return nil, err
	}
	s.lockFD, err = openLockFile(s.controlFD, name)
	if err != nil {
		return nil, err
	}
	if err := checkFilesystem(s.lockFD); err != nil {
		return nil, err
	}
	if err := s.verifyNamespace(parent, name); err != nil {
		return nil, err
	}
	if err := unix.Flock(s.lockFD, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			if err := s.verifyNamespace(parent, name); err != nil {
				return nil, err
			}
			return nil, ErrBusy
		}
		return nil, fmt.Errorf("flock: %w", err)
	}
	s.locked = true
	// Sync even on an existing open: another initializer may have just made
	// either entry visible without flushing it. Only one holder returns with
	// exclusion, and none reports success without doing all three barriers.
	for _, fd := range []int{s.lockFD, s.controlFD, s.parentFD} {
		if err := syncDescriptor(fd); err != nil {
			return nil, fmt.Errorf("sync lock namespace: %w", err)
		}
	}
	if err := s.verifyNamespace(parent, name); err != nil {
		return nil, err
	}
	keep = true
	return &Lock{state: s}, nil
}

// openParent is openDirectory restricted to current-user private directories.
func openParent(path string) (int, error) {
	fd, err := openDirectory(path)
	if err != nil {
		return -1, err
	}
	if err := validateParent(fd); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func validateParent(fd int) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("stat parent: %w", err)
	}
	if st.Uid != uint32(os.Geteuid()) {
		return unsafe(UnsafeOwner, "parent directory belongs to another user")
	}
	if st.Mode&0o7077 != 0 {
		return unsafe(UnsafePermissions, "parent directory is not private")
	}
	return nil
}

// openDirectory walks from the root without following symlinks or requiring read
// access to ancestors. The final descriptor supports directory fsync.
func openDirectory(path string) (int, error) {
	return walkDirectory(path, false)
}

// An absent component is clear for inspection only after checking the opened
// ancestor's filesystem. Never follow a symlink to decide absence.
func walkDirectory(path string, absentOK bool) (int, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsRune(path, 0) {
		return -1, fmt.Errorf("%w: path must be a clean absolute path", ErrUnsafe)
	}
	flags := traverseFlags
	if path == "/" {
		flags = dirFlags
	}
	fd, err := unix.Open("/", flags, 0)
	if err != nil {
		return -1, fmt.Errorf("open root directory: %w", err)
	}
	if path != "/" {
		parts := strings.Split(path[1:], "/")
		for i, part := range parts {
			flags := traverseFlags
			if i == len(parts)-1 {
				flags = dirFlags
			}
			next, err := unix.Openat(fd, part, flags, 0)
			if err != nil {
				if absentOK && errors.Is(err, unix.ENOENT) {
					err = checkFilesystem(fd)
				} else {
					err = namespaceOpenError(fd, part, "open path component", err)
				}
				_ = unix.Close(fd)
				return -1, err
			}
			_ = unix.Close(fd)
			fd = next
		}
	}
	return fd, nil
}

func verifyParent(path string, fd int) error {
	return verifyNamed(openParent, path, fd)
}

// verifyNamed reports whether path, reopened with open, still refers to fd.
func verifyNamed(open func(string) (int, error), path string, fd int) error {
	current, err := open(path)
	if err != nil {
		return err
	}
	defer unix.Close(current)
	var prior, now unix.Stat_t
	if err := unix.Fstat(fd, &prior); err != nil {
		return fmt.Errorf("stat held parent: %w", err)
	}
	if err := unix.Fstat(current, &now); err != nil {
		return fmt.Errorf("stat named parent: %w", err)
	}
	return sameIdentity(&prior, &now)
}

func openLockFile(dir int, name string) (int, error) {
	var entry unix.Stat_t
	err := unix.Fstatat(dir, name, &entry, unix.AT_SYMLINK_NOFOLLOW)
	return openLockFileAfterStat(dir, name, entry, err)
}

func openLockFileAfterStat(dir int, name string, entry unix.Stat_t, err error) (int, error) {
	if errors.Is(err, unix.ENOENT) {
		fd, createErr := unix.Openat(dir, name, fileFlags|unix.O_CREAT|unix.O_EXCL, 0o600)
		if createErr == nil {
			return fd, nil
		}
		if !errors.Is(createErr, unix.EEXIST) {
			return -1, namespaceOpenError(dir, name, "create lock file", createErr)
		}
		// A cooperating initializer won the create; validate its entry before
		// opening it. Do not retry if the entry then disappears.
		err = unix.Fstatat(dir, name, &entry, unix.AT_SYMLINK_NOFOLLOW)
	}
	if err != nil {
		return -1, namespaceError("stat lock file", err)
	}
	if err := lockFile.validate(&entry); err != nil {
		return -1, err
	}
	fd, err := unix.Openat(dir, name, fileFlags, 0)
	if err != nil {
		return -1, namespaceOpenError(dir, name, "open lock file", err)
	}
	var opened unix.Stat_t
	if err := unix.Fstat(fd, &opened); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("stat opened lock file: %w", err)
	}
	if err := sameIdentity(&entry, &opened); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

type entryKind uint8

const (
	controlDirectory entryKind = iota
	lockFile
)

func (k entryKind) validate(st *unix.Stat_t) error {
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return unsafe(UnsafeSymlink, "symbolic link in namespace")
	}
	if st.Uid != uint32(os.Geteuid()) {
		return unsafe(UnsafeOwner, "unexpected namespace owner")
	}
	want := uint32(unix.S_IFREG | 0o600)
	if k == controlDirectory {
		want = unix.S_IFDIR | 0o700
	}
	mode := uint32(st.Mode)
	if mode&unix.S_IFMT != want&unix.S_IFMT || (k == lockFile && st.Nlink != 1) {
		return unsafe(UnsafeOther, "unexpected namespace type or link count")
	}
	if mode != want {
		return unsafe(UnsafePermissions, "unexpected namespace permissions")
	}
	return nil
}

func checkEntryIdentity(dir int, name string, fd int, kind entryKind) error {
	var held, named unix.Stat_t
	if err := unix.Fstat(fd, &held); err != nil {
		return fmt.Errorf("stat held entry: %w", err)
	}
	if err := unix.Fstatat(dir, name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return namespaceError("stat named entry", err)
	}
	if err := sameIdentity(&held, &named); err != nil {
		return err
	}
	if err := kind.validate(&held); err != nil {
		return err
	}
	return kind.validate(&named)
}

func sameIdentity(a, b *unix.Stat_t) error {
	if a.Dev != b.Dev || a.Ino != b.Ino {
		return fmt.Errorf("%w: namespace entry was replaced", ErrUnsafe)
	}
	return nil
}

func (s *lockState) verifyNamespace(parent, name string) error {
	if err := verifyParent(parent, s.parentFD); err != nil {
		return err
	}
	if err := checkEntryIdentity(s.parentFD, controlName, s.controlFD, controlDirectory); err != nil {
		return err
	}
	return checkEntryIdentity(s.controlFD, name, s.lockFD, lockFile)
}

func namespaceOpenError(dir int, name, operation string, err error) error {
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		var st unix.Stat_t
		if unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK {
			return &unsafeError{cause: UnsafeSymlink, reason: operation + ": symbolic link in namespace", err: err}
		}
	}
	return namespaceError(operation, err)
}

func namespaceError(operation string, err error) error {
	if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
		return &unsafeError{cause: UnsafePermissions, reason: operation + ": permission denied", err: err}
	}
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) ||
		errors.Is(err, unix.EISDIR) || errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("%s: %w: %w", operation, ErrUnsafe, err)
	}
	return fmt.Errorf("%s: %w", operation, err)
}

func (s *lockState) release() error {
	var result error
	// Closing alone would leave the lock held by any duplicate descriptor,
	// such as one in a just-forked child that has not reached exec.
	if s.locked {
		result = unix.Flock(s.lockFD, unix.LOCK_UN)
	}
	for _, fd := range []int{s.lockFD, s.controlFD, s.parentFD} {
		if fd >= 0 {
			result = errors.Join(result, unix.Close(fd))
		}
	}
	return result
}
