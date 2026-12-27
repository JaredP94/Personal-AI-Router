// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package enginecoord

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// probe is a test checkpoint just before each name confirmation; production
// passes nil.
func makePrivate(dir string, probe func(changed bool)) error {
	fd, err := openDirectory(dir)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := checkFilesystem(fd); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("stat directory: %w", err)
	}
	if st.Uid != uint32(os.Geteuid()) {
		return unsafe(UnsafeOwner, "directory belongs to another user")
	}
	if err := refuseUserDirectories(&st); err != nil {
		return err
	}
	if st.Mode&0o7077 == 0 {
		return nil
	}
	if probe != nil {
		probe(false)
	}
	if err := verifyNamed(openDirectory, dir, fd); err != nil {
		return err
	}
	if err := unix.Fchmod(fd, 0o700); err != nil {
		return namespaceError("make directory private", err)
	}
	if err := syncDescriptor(fd); err != nil {
		return fmt.Errorf("sync private directory: %w", err)
	}
	if probe != nil {
		probe(true)
	}
	return verifyParent(dir, fd)
}

// refuseUserDirectories rejects the home and configuration directories and
// every ancestor of them, by identity.
func refuseUserDirectories(target *unix.Stat_t) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return unsafe(UnsafeUserDir, "cannot find home directory")
	}
	config, err := os.UserConfigDir()
	if err != nil {
		return unsafe(UnsafeUserDir, "cannot find configuration directory")
	}
	for _, protected := range []string{home, config} {
		if !filepath.IsAbs(protected) {
			return unsafe(UnsafeUserDir, "user directory is not absolute")
		}
		// Cleaning would drop ".." even where the system resolves it elsewhere.
		if slices.Contains(strings.Split(protected, "/"), "..") {
			return unsafe(UnsafeUserDir, "user directory has a parent component")
		}
		// The named ancestors and, behind any symlink, the physical ones.
		chains := []string{filepath.Clean(protected)}
		for path := protected; ; path = filepath.Dir(path) {
			physical, err := filepath.EvalSymlinks(path)
			if err == nil {
				chains = append(chains, physical)
				break
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return userDirectoryError("cannot resolve user directory", err)
			}
			// What a dangling link points into cannot be compared.
			switch info, err := os.Lstat(path); {
			case err == nil && info.Mode()&fs.ModeSymlink != 0:
				return unsafe(UnsafeDanglingLink, "user directory has a dangling link")
			case err != nil && !errors.Is(err, fs.ErrNotExist):
				return userDirectoryError("cannot stat user directory", err)
			}
			if path == filepath.Dir(path) {
				break
			}
		}
		for _, path := range chains {
			if err := refuseSameOrAncestor(target, path); err != nil {
				return err
			}
		}
	}
	return nil
}

func userDirectoryError(reason string, err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	cause := UnsafeUserDir
	if errors.Is(err, fs.ErrPermission) {
		cause = UnsafePermissions
	} else if errors.Is(err, unix.ELOOP) {
		cause = UnsafeSymlink
	}
	return &unsafeError{cause: cause, reason: reason, err: err}
}

func refuseSameOrAncestor(target *unix.Stat_t, path string) error {
	for {
		var st unix.Stat_t
		switch err := unix.Stat(path, &st); {
		case err == nil:
			if sameIdentity(target, &st) == nil {
				return unsafe(UnsafeUserDir, "directory holds user data beyond PAIR")
			}
		case !errors.Is(err, unix.ENOENT):
			return userDirectoryError("cannot stat user directory", err)
		}
		if path == filepath.Dir(path) {
			return nil
		}
		path = filepath.Dir(path)
	}
}
