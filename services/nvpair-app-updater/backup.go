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
	"slices"
	"strings"
)

// The complete list, relative to PAIR's data folder.
var settingsPaths = []string{
	"settings.json", "node-id.json", "engine-settings-operations.json",
	"proxy-port.json", "lmstudio-proxy-port.json", "omlx-proxy-port.json", "llamacpp-proxy-port.json",
	"cluster", "configs", "engines", "engine-bin/engine-state.json", "engine-bin/lmstudio-load-profiles.json",
	// A store marker without its data reads as lost data, so both travel together.
	".pair-control/engine-settings-operations.json.initialized",
	"engine-bin/.pair-control/engine-state.json.initialized",
}

// Directories other than the data folder that can hold restore scratch.
var nestedSettingParents = []string{"engine-bin", ".pair-control", "engine-bin/.pair-control"}

const (
	manifestName   = "manifest.json"
	completeName   = "complete"
	restoreScratch = ".pair-settings-restore"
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
	dataDir, backupDir = filepath.Clean(dataDir), filepath.Clean(backupDir)
	if err := checkBackupDir(dataDir, backupDir, true); err != nil {
		return err
	}
	if err := checkComplete(backupDir); err == nil {
		_, err := readManifest(backupDir)
		if err != nil {
			return err
		}
		return syncBackupPublication(dataDir, backupDir)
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
		for parent := filepath.Dir(dst); parent != backupDir; parent = filepath.Dir(parent) {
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
			for parent := filepath.Dir(dst); parent != backupDir; parent = filepath.Dir(parent) {
				if err := syncDirectory(parent); err != nil {
					return err
				}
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
	return syncBackupPublication(dataDir, backupDir)
}

// Check each component below the trusted root before accessing the next.
// Only one helper operates here, while PAIR and its settings writers are stopped.
func checkBackupDir(dataDir, backupDir string, create bool) error {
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
	sep := string(filepath.Separator)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+sep) {
		return errors.New("backup directory must be below the data directory")
	}
	top, _, _ := strings.Cut(rel, sep)
	if strings.EqualFold(top, restoreScratch) {
		return errors.New("backup directory overlaps restore scratch")
	}
	for _, name := range settingsPaths {
		setting, _, _ := strings.Cut(name, "/")
		if top == setting {
			return errors.New("backup directory overlaps settings")
		}
	}
	dir := dataPath
	for _, part := range strings.Split(rel, sep) {
		dir = filepath.Join(dir, part)
		err := requireRealDir(dir)
		if create && errors.Is(err, os.ErrNotExist) {
			err = os.Mkdir(dir, 0o700)
		}
		if err != nil {
			return fmt.Errorf("check settings backup directory: %w", err)
		}
	}
	return requirePrivateDir(backupPath)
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

func syncBackupPublication(dataDir, backupDir string) error {
	// Include all directories created with the snapshot, up to the trusted root.
	root, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	dir, err := filepath.Abs(backupDir)
	if err != nil {
		return err
	}
	for dir != root {
		if err := syncDirectory(dir); err != nil {
			return err
		}
		dir = filepath.Dir(dir)
	}
	return syncDirectory(root)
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
		f, err := openPlainDir(filepath.Join(dst, rel))
		if err != nil {
			return err
		}
		// Leave a staged root writable for the cross-parent rename.
		// Restore its final mode at the live name after publication.
		if originalModes && rel != "." {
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
	dataDir, backupDir = filepath.Clean(dataDir), filepath.Clean(backupDir)
	if err := checkBackupDir(dataDir, backupDir, false); err != nil {
		return err
	}
	if err := checkComplete(backupDir); err != nil {
		return err
	}
	manifest, err := readManifest(backupDir)
	if err != nil {
		return err
	}
	if err := clearRestoreScratch(dataDir, true); err != nil {
		return err
	}
	for _, name := range nestedSettingParents {
		state, err := settingState(dataDir, name)
		if err != nil {
			return err
		}
		if state != present {
			continue
		}
		dir := filepath.Join(dataDir, name)
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if info.IsDir() {
			if err := clearRestoreScratch(dir, false); err != nil {
				return err
			}
		}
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
	for dir := parent; dir != dataDir; {
		dir = filepath.Dir(dir)
		if err := syncDirectory(dir); err != nil {
			return err
		}
	}
	scratch := filepath.Join(parent, restoreScratch)
	if err := os.Mkdir(scratch, 0o700); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, clearRestoreScratch(parent, true)) }()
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
			if info.IsDir() && info.Mode()&0o200 == 0 {
				if err := setDirectoryMode(target, info.Mode()&restorableMode|0o200); err != nil {
					return err
				}
			}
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
		if mode := snap.Modes["."]; mode.IsDir() {
			if err := setDirectoryMode(target, mode&restorableMode); err != nil {
				return err
			}
		}
		if err := syncDirectory(scratch); err != nil {
			return err
		}
	}
	return syncDirectory(parent)
}

func clearRestoreScratch(parent string, syncIfAbsent bool) error {
	scratch := filepath.Join(parent, restoreScratch)
	if err := requireRealDir(scratch); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Flush a possible interrupted removal, except in engine-bin:
			// an untouched engine-bin may be searchable but unreadable.
			if syncIfAbsent {
				return syncDirectory(parent)
			}
			return nil
		}
		return fmt.Errorf("check settings restore scratch: %w", err)
	}
	// On a case-insensitive volume, Lstat can also succeed for a lookalike.
	// Only delete a directory entry with the exact reserved spelling.
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(entries, func(entry fs.DirEntry) bool { return entry.Name() == restoreScratch }) {
		return errors.New("settings restore scratch name is not exact")
	}
	// Retirement lengthens every descendant's path. Walk from open
	// directories so a valid live path stays removable after the rename.
	dir, err := openPlainDir(scratch)
	if err != nil {
		return err
	}
	if err := errors.Join(makeRestoreScratchWritable(dir), dir.Close()); err != nil {
		return err
	}
	// RemoveAll on macOS and Linux also uses descriptor-relative traversal;
	// links are only unlinked, never traversed or chmodded.
	if err := os.RemoveAll(scratch); err != nil {
		return err
	}
	return syncDirectory(parent)
}

func makeRestoreScratchWritable(dir *os.File) error {
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	if info.Mode()&0o700 != 0o700 {
		if err := dir.Chmod(info.Mode()&restorableMode | 0o700); err != nil {
			return err
		}
		if err := syncFile(dir); err != nil {
			return err
		}
	}
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return err
	}
	for _, name := range names {
		child, err := openChildDir(dir, name)
		if err != nil {
			return err
		}
		if child != nil {
			if err := errors.Join(makeRestoreScratchWritable(child), child.Close()); err != nil {
				return err
			}
		}
	}
	return nil
}

func setDirectoryMode(path string, mode fs.FileMode) error {
	f, err := openPlainDir(path)
	if err != nil {
		return err
	}
	err = f.Chmod(mode)
	if err == nil {
		err = syncFile(f)
	}
	return errors.Join(err, f.Close())
}
