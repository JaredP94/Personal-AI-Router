// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// The complete list, relative to PAIR's data folder.
var settingsPaths = []string{
	"settings.json", "node-id.json", "engine-settings-operations.json",
	"proxy-port.json", "lmstudio-proxy-port.json", "omlx-proxy-port.json", "llamacpp-proxy-port.json",
	"cluster", "configs", "engines", "engine-bin/engine-state.json",
}

const (
	manifestName   = "manifest.json"
	completeName   = "complete"
	present        = "present"
	absent         = "absent"
	skipped        = "skipped"
	restorableMode = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
)

type settingSnapshot struct {
	State string `json:"state"`
	// Keys are paths relative to the listed path, including "." for its root.
	Modes map[string]fs.FileMode `json:"modes,omitempty"`
}

type backupManifest map[string]settingSnapshot

func backupSettings(dataDir, backupDir string) error {
	// PAIR is stopped and the updater lock is held by the caller. Never
	// replace a completed snapshot: recovery may already depend on it.
	if err := prepareBackupDir(dataDir, backupDir); err != nil {
		return err
	}
	if err := checkComplete(backupDir); err == nil {
		_, err := readManifest(backupDir)
		if err != nil {
			return err
		}
		return syncBackupPublication(backupDir)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	manifest := make(backupManifest, len(settingsPaths))
	for _, name := range settingsPaths {
		state, err := settingState(dataDir, name)
		if err != nil {
			return err
		}
		// A previous attempt can leave unpublished files. Never let
		// cleanup cross a symlink in a parent component of the backup.
		dst := filepath.Join(backupDir, name)
		if parent := filepath.Dir(dst); parent != filepath.Clean(backupDir) {
			if err := requirePrivateDir(parent); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if err := os.RemoveAll(dst); err != nil {
			return err
		}
		snap := settingSnapshot{State: state}
		if state == present {
			src := filepath.Join(dataDir, name)
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return err
			}
			snap.Modes, err = scanTree(src)
			if err != nil {
				return err
			}
			if err := copyTree(src, dst, snap.Modes, false); err != nil {
				return err
			}
			if err := syncDirectory(filepath.Dir(dst)); err != nil {
				return err
			}
		}
		manifest[name] = snap
	}
	b, err := json.Marshal(manifest)
	if err != nil {
		return errors.New("encode settings manifest")
	}
	if err := writeDurableFile(backupDir, manifestName, b); err != nil {
		return err
	}
	if err := writeDurableFile(backupDir, completeName, nil); err != nil {
		return err
	}
	return syncBackupPublication(backupDir)
}

func prepareBackupDir(dataDir, backupDir string) error {
	dataPath, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	backupPath, err := filepath.Abs(backupDir)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(dataPath, backupPath)
	if err != nil {
		return err
	}
	if rel == "." {
		return errors.New("backup directory overlaps settings")
	}
	for _, name := range settingsPaths {
		top, _, _ := strings.Cut(name, "/")
		if rel == top || strings.HasPrefix(rel, top+string(filepath.Separator)) {
			return errors.New("backup directory overlaps settings")
		}
	}
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return err
	}
	return requirePrivateDir(backupDir)
}

func requirePrivateDir(dir string) error {
	i, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !i.IsDir() || i.Mode()&(restorableMode) != 0o700 {
		return errors.New("settings backup directory is not private")
	}
	return nil
}

func syncBackupPublication(backupDir string) error {
	// Include the ID and app-update directories that may have been created
	// with the snapshot. The data directory itself already exists.
	dir := filepath.Clean(backupDir)
	for range 4 {
		if err := syncDirectory(dir); err != nil {
			return err
		}
		dir = filepath.Dir(dir)
	}
	return nil
}

func checkComplete(backupDir string) error {
	f, err := openPlainFile(filepath.Join(backupDir, completeName))
	if err != nil {
		return fmt.Errorf("open settings backup marker: %w", err)
	}
	defer f.Close()
	i, err := f.Stat()
	if err != nil {
		return err
	}
	if i.Size() != 0 || i.Mode().Perm() != 0o600 {
		return errors.New("invalid settings backup marker")
	}
	return nil
}

func readManifest(backupDir string) (backupManifest, error) {
	f, err := openPlainFile(filepath.Join(backupDir, manifestName))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var manifest backupManifest
	dec := json.NewDecoder(f)
	if err := dec.Decode(&manifest); err != nil {
		return nil, errors.New("invalid settings manifest JSON")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("invalid settings manifest JSON")
	}
	if len(manifest) != len(settingsPaths) {
		return nil, errors.New("invalid settings manifest paths")
	}
	for _, name := range settingsPaths {
		snap := manifest[name]
		switch snap.State {
		case absent, skipped:
			if len(snap.Modes) != 0 {
				return nil, errors.New("unexpected settings manifest modes")
			}
		case present:
			state, err := settingState(backupDir, name)
			if err != nil {
				return nil, err
			}
			if state != present {
				return nil, errors.New("settings backup path is missing or unsafe")
			}
			modes, err := scanTree(filepath.Join(backupDir, name))
			if err != nil {
				return nil, err
			}
			if len(modes) != len(snap.Modes) {
				return nil, errors.New("settings manifest does not match backup tree")
			}
			for path, mode := range modes {
				backingMode := fs.FileMode(0o600)
				if mode.IsDir() {
					backingMode = fs.ModeDir | 0o700
				}
				original, exists := snap.Modes[path]
				if !exists || mode != backingMode || original.Type() != mode.Type() || original & ^(fs.ModeDir|restorableMode) != 0 {
					return nil, errors.New("invalid mode in settings snapshot")
				}
			}
		default:
			return nil, errors.New("invalid settings manifest state")
		}
	}
	return manifest, nil
}

// settingState checks each component without walking through a link. This
// matters for engine-bin, which is *not* itself in the settings allowlist.
func settingState(dir, name string) (string, error) {
	parts := strings.Split(name, "/")
	for i, part := range parts {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return absent, nil
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return skipped, nil
		}
		if i < len(parts)-1 && !info.IsDir() {
			return "", errors.New("settings parent is not a directory")
		}
	}
	return present, nil
}

func scanTree(src string) (map[string]fs.FileMode, error) {
	modes := map[string]fs.FileMode{}
	err := filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		i, err := entry.Info()
		if err != nil {
			return err
		}
		if !i.Mode().IsRegular() && !i.IsDir() {
			// The allowlisted path itself can be skipped. Inside a subtree a
			// special entry would make whole-tree replacement destructive.
			return errors.New("settings tree contains a link or special file")
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		modes[rel] = i.Mode() & (fs.ModeDir | restorableMode)
		return nil
	})
	return modes, err
}

func copyTree(src, dst string, modes map[string]fs.FileMode, originalModes bool) error {
	var dirs []string
	err := filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		mode, ok := modes[rel]
		if !ok || entry.Type() != mode.Type() {
			return errors.New("settings tree changed during copy")
		}
		dest := filepath.Join(dst, rel)
		if mode.IsDir() {
			if err := os.Mkdir(dest, 0o700); err != nil {
				return err
			}
			dirs = append(dirs, rel)
			return nil
		}
		destMode := fs.FileMode(0o600)
		if originalModes {
			destMode = mode
		}
		return copyFile(path, dest, destMode)
	})
	if err != nil {
		return err
	}
	// The children must be written before restoring a read-only parent mode
	// or flushing that parent's directory entries.
	for i := len(dirs) - 1; i >= 0; i-- {
		rel := dirs[i]
		f, err := os.Open(filepath.Join(dst, rel))
		if err != nil {
			return err
		}
		if originalModes {
			err = f.Chmod(modes[rel] & restorableMode)
		}
		if err == nil {
			err = syncFile(f)
		}
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string, mode fs.FileMode) error {
	in, err := openPlainFile(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Chmod(mode)
	}
	if err == nil {
		err = syncFile(out)
	}
	return errors.Join(err, out.Close())
}

func restoreSettings(dataDir, backupDir string) error {
	return restoreSettingsWithHook(dataDir, backupDir, nil)
}

// The hook runs after each path (including skipped paths) and its durability
// barriers. It belongs to this call, not global state.
func restoreSettingsWithHook(dataDir, backupDir string, afterPath func(string) error) error {
	if err := requirePrivateDir(backupDir); err != nil {
		return err
	}
	if err := checkComplete(backupDir); err != nil {
		return err
	}
	manifest, err := readManifest(backupDir)
	if err != nil {
		return err
	}
	for _, name := range settingsPaths {
		if err := restorePath(dataDir, backupDir, name, manifest[name]); err != nil {
			return err
		}
		if afterPath != nil {
			if err := afterPath(name); err != nil {
				return err
			}
		}
	}
	return nil
}

func restorePath(dataDir, backupDir, name string, snap settingSnapshot) (err error) {
	if snap.State == skipped {
		return nil
	}
	state, err := settingState(dataDir, name)
	if err != nil || state == skipped {
		return err
	}
	target := filepath.Join(dataDir, name)
	parent := filepath.Dir(target)
	if snap.State == absent && state == absent {
		return nil
	}
	if state == present {
		// Refuse to remove special entries inside a subtree as well as links
		// at the listed path itself.
		if _, err := scanTree(target); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	if parent != dataDir {
		if err := syncDirectory(dataDir); err != nil {
			return err
		}
	}
	scratch, err := os.MkdirTemp(parent, ".pair-settings-restore-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch), syncDirectory(parent)) }()
	replacement := filepath.Join(scratch, "replacement")
	if snap.State == present {
		if err := copyTree(filepath.Join(backupDir, name), replacement, snap.Modes, true); err != nil {
			return err
		}
		if err := syncDirectory(scratch); err != nil {
			return err
		}
	}
	// Rename can overwrite a regular file directly, but not a populated
	// directory. Retire the current path in the latter case (or for an
	// absence), then publish the complete replacement. The backup is never
	// moved: a crash between the renames can replay from the same snapshot.
	if state == present {
		info, err := os.Lstat(target)
		if err != nil {
			return err
		}
		if snap.State == absent || info.IsDir() || snap.Modes["."].IsDir() {
			if err := os.Rename(target, filepath.Join(scratch, "previous")); err != nil {
				return err
			}
			if err := syncDirectory(scratch); err != nil {
				return err
			}
			if err := syncDirectory(parent); err != nil {
				return err
			}
		}
	}
	if snap.State == present {
		if err := os.Rename(replacement, target); err != nil {
			return err
		}
		if err := syncDirectory(scratch); err != nil {
			return err
		}
	}
	return syncDirectory(parent)
}
