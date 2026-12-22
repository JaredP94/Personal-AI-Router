// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const inspectionMarkerLimit = 16 * 1024

var (
	errInspectionUnsafe   = errors.New("unsafe installation metadata")
	errInspectionUnstable = errors.New("installation metadata changed")
)

func inspectInstallation(ctx context.Context, row inspectionEntry, plat *Platform, installDir string, adopted, installed bool, selected, goos string) (result inspectionEntry) {
	walk := inspectionWalk{ctx: ctx}
	defer walk.close()
	defer func() {
		if !walk.stable() {
			result = row.decision("blocked", "unstable")
		}
	}()
	if !filepath.IsAbs(installDir) || filepath.Clean(installDir) != installDir {
		return row.decision("blocked", "unsafe")
	}

	// Expand only bundled detection paths. External candidates are checked for
	// presence in order, never opened as an installation or used to read a marker.
	// A committed adopted selection may have no corresponding executable.
	vars := map[string]string{"install_dir": installDir}
	external := adopted || (installed && selected != "" && !pathWithinRoot(installDir, selected))
	for _, candidate := range plat.Detect {
		if strings.HasPrefix(candidate, "{install_dir}") {
			break
		}
		expanded := expandPathForOS(candidate, goos)
		if !filepath.IsAbs(expanded) {
			return row.decision("blocked", "unsafe")
		}
		_, err := walk.absoluteFile(expanded)
		if err == nil {
			external = true
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return inspectionFileFailure(row, err)
		}
	}

	parent, name, err := walk.parent(installDir)
	archive := plat.Install != nil && plat.Install.Archive != nil
	var dir *os.Root
	var dirInfo os.FileInfo
	if err == nil {
		if archive {
			// Existing archive staging is not an update journal. An abandoned or
			// concurrent stage is nevertheless ambiguous; inspect no stage contents.
			if _, err := walk.lstat(parent, "."); err != nil {
				return inspectionFileFailure(row, err)
			}
			pending, e := inspectionArchiveStage(parent)
			if e != nil {
				return inspectionFileFailure(row, e)
			}
			if pending {
				return row.decision("blocked", "recovery-pending")
			}
		}
		dir, dirInfo, err = walk.directory(parent, name)
	}
	if errors.Is(err, os.ErrNotExist) {
		if external {
			return row.decision("external", "not-owned")
		}
		if installed {
			return row.decision("blocked", "unstable")
		}
		return row.decision("not-installed", "absent")
	}
	if err != nil {
		return inspectionFileFailure(row, err)
	}
	if external {
		return row.decision("external", "not-owned")
	}

	bin, err := resolvePlaceholders(plat.Runtime.Bin, vars)
	if err != nil || !pathWithinRoot(installDir, bin) {
		return row.decision("blocked", "unsafe")
	}
	if installed && selected != "" && filepath.Clean(selected) != filepath.Clean(bin) {
		return row.decision("blocked", "ownership-changed")
	}
	rel, err := filepath.Rel(installDir, bin)
	if err != nil {
		return row.decision("blocked", "unsafe")
	}
	binParent, binName, err := walk.relativeParent(dir, rel)
	var binInfo os.FileInfo
	if err == nil {
		binInfo, err = walk.regular(binParent, binName, true)
	}
	if errors.Is(err, os.ErrNotExist) {
		return row.decision("blocked", "unsafe")
	} // partial tree
	if err != nil {
		return inspectionFileFailure(row, err)
	}

	if archive {
		if _, err := walk.lstat(dir, "."); err != nil {
			return inspectionFileFailure(row, err)
		}
		for _, required := range plat.Install.Archive.Required {
			if err := walk.archiveFile(dir, required); errors.Is(err, os.ErrNotExist) {
				return row.decision("blocked", "unsafe")
			} else if err != nil {
				return inspectionFileFailure(row, err)
			}
		}
	}
	marker, valid, err := walk.marker(dir)
	if err != nil {
		return inspectionFileFailure(row, err)
	}
	if !valid {
		return row.decision("unknown", "no-proof")
	}
	if marker.Engine != row.Engine {
		return row.decision("blocked", "ownership-changed")
	}
	if !archive {
		if marker.Creates != "" && marker.Identity != "" {
			var expected os.FileInfo
			switch marker.Creates {
			case bin:
				expected = binInfo
			case installDir:
				expected = dirInfo
			default:
				return row.decision("blocked", "ownership-changed")
			}
			if id := inspectionFileIdentity(expected); id != "" && marker.Identity != id {
				return row.decision("blocked", "ownership-changed")
			}
		}
		// The current Ollama writer never records an artifact receipt bound to
		// both the root and selected executable. Even a convincing digest added
		// to this ownership-only schema is not proof. No U1 migration or writer.
		return row.decision("unknown", "no-proof")
	}
	return inspectArchiveEvidence(row, dirInfo, installDir, plat.Install, marker)
}

func inspectArchiveEvidence(row inspectionEntry, info os.FileInfo, installDir string, install *Install, marker installMarker) inspectionEntry {
	id := inspectionFileIdentity(info)
	if marker.Creates == "" || marker.Identity == "" || id == "" {
		return row.decision("unknown", "no-proof")
	}
	if marker.Creates != installDir || marker.Identity != id {
		return row.decision("blocked", "ownership-changed")
	}
	if install.Fetch == nil || !validInspectionDigest(marker.ArtifactSHA256) || !strings.EqualFold(marker.ArtifactSHA256, install.Fetch.SHA256) {
		return row.decision("unknown", "unmapped")
	}
	if row.BundleVersion == "" {
		return row.decision("blocked", "unreviewed")
	}
	// This one record is useful as history, not as an eligible target. The
	// caller obtained the label only for the exact embedded archive recipe.
	family := inspectionFamily{"llamacpp", "darwin/arm64", "macos-arm64-archive"}
	data := []inspectionBuild{{family, install.Fetch.SHA256, row.BundleVersion, inspectionHistory}}
	return classifyInspectionBuild(row, family, marker.ArtifactSHA256, install.Fetch.SHA256, true, data)
}

func inspectionFileFailure(row inspectionEntry, err error) inspectionEntry {
	switch {
	case errors.Is(err, errInspectionUnstable), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return row.decision("blocked", "unstable")
	case errors.Is(err, errInspectionUnsafe):
		return row.decision("blocked", "unsafe")
	default:
		return row.decision("blocked", "unreadable")
	}
}

// inspectionWalk pins each directory component, refuses links in the managed
// path and records each observation (including absence) for a second metadata
// sample. os.Root provides containment even if names are swapped during I/O.
// This isn't cross-process exclusion or evidence of unchanged executable bytes.
type inspectionWalk struct {
	ctx      context.Context
	roots    []*os.Root
	observed []inspectionObservation
}

type inspectionObservation struct {
	parent *os.Root
	name   string
	info   os.FileInfo
	unique bool
	follow bool
}

func (w *inspectionWalk) lstat(parent *os.Root, name string) (os.FileInfo, error) {
	if err := w.ctx.Err(); err != nil {
		return nil, err
	}
	info, err := parent.Lstat(name)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		w.observed = append(w.observed, inspectionObservation{parent: parent, name: name, info: info})
	}
	return info, err
}

func inspectionSameNode(before, after os.FileInfo) bool {
	return os.SameFile(before, after) && before.Mode() == after.Mode()
}

func inspectionSame(before, after os.FileInfo) bool {
	return inspectionSameNode(before, after) &&
		before.ModTime().Equal(after.ModTime()) && before.Size() == after.Size() &&
		inspectionFileIdentity(before) == inspectionFileIdentity(after)
}

func (w *inspectionWalk) stable() bool {
	for _, o := range w.observed {
		if w.ctx.Err() != nil {
			return false
		}
		var info os.FileInfo
		var err error
		if o.follow {
			info, err = o.parent.Stat(o.name)
		} else {
			info, err = o.parent.Lstat(o.name)
		}
		if o.info == nil && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if o.info == nil || err != nil || !inspectionSameNode(o.info, info) {
			return false
		}
		// Ancestors are pinned open; unrelated changes in e.g. /tmp or
		// /Users are not changes to the installation. A sampled archive
		// directory (".") and files do require unchanged metadata.
		if (!o.info.IsDir() || o.name == ".") && !inspectionSame(o.info, info) {
			return false
		}
		if o.unique && inspectionCheckUnique(o.parent, o.name, info) != nil {
			return false
		}
	}
	return true
}

func (w *inspectionWalk) close() {
	for i := len(w.roots) - 1; i >= 0; i-- {
		_ = w.roots[i].Close()
	}
}

func (w *inspectionWalk) directory(parent *os.Root, name string) (*os.Root, os.FileInfo, error) {
	info, err := w.lstat(parent, name)
	if err != nil {
		return nil, nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, nil, errInspectionUnsafe
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, nil, err
	}
	w.roots = append(w.roots, root)
	actual, err := root.Lstat(".")
	if err != nil {
		return nil, nil, err
	}
	if !inspectionSameNode(info, actual) {
		return nil, nil, errInspectionUnstable
	}
	return root, info, nil
}

func (w *inspectionWalk) parent(path string) (*os.Root, string, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || len(path) > 4096 {
		return nil, "", errInspectionUnsafe
	}
	if err := w.ctx.Err(); err != nil {
		return nil, "", err
	}
	// Reject network/share paths. We only inspect local installation slots.
	volume := filepath.VolumeName(path)
	if strings.HasPrefix(volume, `\\`) {
		return nil, "", errInspectionUnsafe
	}
	anchor := volume + string(filepath.Separator)
	root, err := os.OpenRoot(anchor)
	if err != nil {
		return nil, "", err
	}
	w.roots = append(w.roots, root)
	return w.relativeParent(root, strings.TrimPrefix(path, anchor))
}

func (w *inspectionWalk) relativeParent(root *os.Root, rel string) (*os.Root, string, error) {
	parts := strings.Split(rel, string(filepath.Separator))
	if !filepath.IsLocal(rel) || filepath.Clean(rel) != rel || len(parts) > 64 {
		return nil, "", errInspectionUnsafe
	}
	for _, name := range parts[:len(parts)-1] {
		var err error
		root, _, err = w.directory(root, name)
		if err != nil {
			return nil, "", err
		}
	}
	return root, parts[len(parts)-1], nil
}

func (w *inspectionWalk) regular(parent *os.Root, name string, unique bool) (os.FileInfo, error) {
	info, err := w.lstat(parent, name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errInspectionUnsafe
	}
	if unique {
		if err := inspectionCheckUnique(parent, name, info); err != nil {
			return nil, err
		}
		w.observed[len(w.observed)-1].unique = true
	}
	return info, nil
}

func (w *inspectionWalk) absoluteFile(path string) (os.FileInfo, error) {
	parent, name, err := w.parent(path)
	if err != nil {
		return nil, err
	}
	return w.regular(parent, name, false)
}

// The exact shipped archive lists flat basenames. Its dylibs may be aliases;
// resolve them with os.Root, which confines every hop to this archive. Sample
// both the link and the final required file. The executable itself was checked
// separately and may not be an alias.
func (w *inspectionWalk) archiveFile(dir *os.Root, required string) error {
	if !safeArchivePath(required) || filepath.Base(required) != required {
		return errInspectionUnsafe
	}
	info, err := w.lstat(dir, required)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		info, err = dir.Stat(required)
		if err != nil {
			if errors.Is(err, os.ErrPermission) {
				return err
			}
			return errInspectionUnsafe
		}
		w.observed = append(w.observed, inspectionObservation{parent: dir, name: required, info: info, follow: true})
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return errInspectionUnsafe
	}
	return nil
}

func inspectionArchiveStage(dir *os.Root) (bool, error) {
	f, err := dir.Open(".")
	if err != nil {
		return false, err
	}
	defer f.Close()
	names, err := f.Readdirnames(257)
	for _, name := range names {
		if strings.HasPrefix(name, ".engine-stage-") {
			return true, nil
		}
	}
	if len(names) > 256 {
		return false, errInspectionUnsafe
	}
	if err != nil && err != io.EOF {
		return false, err
	}
	return false, nil
}

func (w *inspectionWalk) marker(dir *os.Root) (installMarker, bool, error) {
	var zero installMarker
	info, err := w.regular(dir, installMarkerName, true)
	if errors.Is(err, os.ErrNotExist) {
		return zero, false, nil
	}
	if err != nil {
		return zero, false, err
	}
	if info.Size() > inspectionMarkerLimit {
		return zero, false, nil
	}
	f, err := inspectionOpenMarker(dir)
	if err != nil {
		return zero, false, err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil {
		return zero, false, err
	}
	if !inspectionSame(info, actual) {
		return zero, false, errInspectionUnstable
	}
	contents, err := io.ReadAll(io.LimitReader(f, inspectionMarkerLimit+1))
	if err != nil {
		return zero, false, err
	}
	if len(contents) > inspectionMarkerLimit {
		return zero, false, nil
	}
	marker, ok := parseInspectionMarker(contents)
	return marker, ok, nil
}

// The known receipt fields are all strings. Reject unknown fields, duplicates
// (including case aliases), nulls, trailing input and non-object top levels.
func parseInspectionMarker(data []byte) (installMarker, bool) {
	var marker installMarker
	dec := json.NewDecoder(bytes.NewReader(data))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return marker, false
	}
	fields := map[string]*string{
		"engine": &marker.Engine, "installed_at": &marker.InstalledAt, "creates": &marker.Creates,
		"identity": &marker.Identity, "artifact_sha256": &marker.ArtifactSHA256,
	}
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		dest := fields[key]
		if err != nil || !ok || dest == nil {
			return marker, false
		}
		token, err = dec.Token()
		value, ok := token.(string)
		if err != nil || !ok {
			return marker, false
		}
		*dest = value
		delete(fields, key)
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') {
		return marker, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return marker, false
	}
	if _, err := time.Parse(time.RFC3339, marker.InstalledAt); err != nil {
		return marker, false
	}
	return marker, marker.Engine != ""
}

func validInspectionDigest(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	for _, c := range digest {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}
