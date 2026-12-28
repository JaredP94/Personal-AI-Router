// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A vendor binary in a folder that holds other people's files is flushed alone.
func TestInstallOpFlushesOnlyTheDetectedBinary(t *testing.T) {
	f := newOpFix(t)
	bin := f.apps + "/bin/omlx"
	st, err := f.e.state("omlx")
	if err != nil {
		t.Fatal("state")
	}
	st.plat.Detect, st.plat.Runtime.CLI = []string{bin}, bin
	at("effects", func() {
		if fixtureWrite(bin, "omlx") != nil || fixtureWrite(f.apps+"/bin/other", "other") != nil || os.Chmod(f.apps+"/bin/other", 0) != nil {
			t.Error("fixture")
		}
	})
	if err := f.install("omlx"); err != nil || f.phase("omlx") != "finished" {
		t.Fatalf("R1a %s %s", f.phase("omlx"), plain(err))
	}
}

// An entry that vanishes during the flush is accepted, and its folder is synced again.
func TestFlushAcceptsVanishedEntry(t *testing.T) {
	for name, c := range map[string]struct{ at, gone string }{
		"file":            {"a", "b"},
		"folder":          {"a", "c"},
		"listed-folder":   {"c", "c"},
		"nested-ancestor": {"c/d", "c"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir() + "/tree"
			for _, p := range []string{"a", "b", "c/d/e"} {
				if fixtureWrite(dir+"/"+p, "x") != nil {
					t.Fatal("fixture")
				}
			}
			after, removed := 0, false
			old := installOpOpen
			t.Cleanup(func() { installOpOpen = old })
			installOpOpen = func(p string) (*os.File, error) {
				file, err := old(p)
				if removed && p == dir {
					after++
				}
				if !removed && p == dir+"/"+c.at {
					removed = true
					if os.RemoveAll(dir+"/"+c.gone) != nil {
						t.Error("fixture")
					}
				}
				return file, err
			}
			if err := flushWritten(filepath.Dir(dir), "", []string{dir}); err != nil {
				t.Fatalf("R1b %s", plain(err))
			}
			if !removed || after == 0 {
				t.Fatal("R1c the folder was not synced after the walk")
			}
		})
	}
}

// onOpen builds a small tree and runs do after each open below it.
func onOpen(t *testing.T, do func(p string)) (dir string) {
	t.Helper()
	dir = t.TempDir() + "/tree"
	for _, p := range []string{"a", "b"} {
		if fixtureWrite(dir+"/"+p, "x") != nil {
			t.Fatal("fixture")
		}
	}
	old := installOpOpen
	t.Cleanup(func() { installOpOpen = old })
	installOpOpen = func(p string) (*os.File, error) {
		file, err := old(p)
		if err == nil {
			do(p)
		}
		return file, err
	}
	return dir
}

// An entry renamed during the walk is synced under its new name.
func TestFlushSyncsRenamedEntry(t *testing.T) {
	var dir string
	didRename, syncedDir, syncedZ := false, false, false
	dir = onOpen(t, func(p string) {
		if p == dir && didRename {
			syncedDir = true
		} else if p == dir+"/z" {
			syncedZ = true
		} else if p == dir+"/a" && exists(dir+"/b") {
			if os.Rename(dir+"/b", dir+"/z") != nil {
				t.Error("fixture")
			}
			didRename = true
		}
	})
	if err := flushWritten(filepath.Dir(dir), "", []string{dir}); err != nil || !syncedDir || !syncedZ {
		t.Fatalf("F1 dir=%t z=%t %s", syncedDir, syncedZ, plain(err))
	}
}

// A tree that loses an entry on every walk is not reported as flushed.
func TestFlushRefusesUnsettledTree(t *testing.T) {
	var dir string
	walks := 0
	dir = onOpen(t, func(p string) {
		if p != dir+"/a" {
			return
		}
		walks++
		// The walk has listed the old name already, so it always loses one.
		names, err := filepath.Glob(dir + "/b*")
		if err != nil || len(names) != 1 || os.Rename(names[0], names[0]+"b") != nil {
			t.Error("fixture")
		}
	})
	if err := flushWritten(filepath.Dir(dir), "", []string{dir}); err == nil || walks != 5 {
		t.Fatalf("F2 walks=%d %s", walks, plain(err))
	}
}

// A manager killed while writing the marker leaves its temporary file in install_dir.
func TestInstallOpRetryRemovesMarkerTemporary(t *testing.T) {
	for _, op := range []string{"install", "uninstall"} {
		t.Run(op, func(t *testing.T) {
			f := newOpFix(t)
			f.half("ollama")
			f.earlierBoot("ollama")
			tmp := f.dir("ollama") + "/.override-123.tmp"
			if fixtureWrite(tmp, "half marker") != nil {
				t.Fatal("fixture")
			}
			if err := f.run(t.Context(), op, "ollama"); err != nil || exists(tmp) {
				t.Fatalf("R2 %t %s", exists(tmp), plain(err))
			}
		})
	}
}

func TestInstallOpRefusesTargetInModels(t *testing.T) {
	for name, target := range map[string]string{"is": "", "inside": "/sub"} {
		for _, op := range []string{"install", "uninstall"} {
			t.Run(name+"-"+op, func(t *testing.T) {
				f := newOpFix(t)
				if op == "uninstall" {
					f.installed("ollama")
				}
				f.setUninstall("ollama", func(u *Uninstall) { u.Remove = []string{f.models + target} })
				_ = f.lock("ollama").Close() // creates the control files
				before := snapshot(f.base)
				err := f.run(t.Context(), op, "ollama")
				if err == nil || !strings.Contains(err.Error(), "model store") {
					t.Fatalf("R3a %s", plain(err))
				}
				if snapshot(f.base) != before || strings.Contains(f.seen(), "cmd-ollama") {
					t.Fatal("R3b something changed or ran")
				}
			})
		}
	}
}

// The target is in the store only once the link in its parent is followed.
func TestInstallOpRefusesLinkedTargetInModels(t *testing.T) {
	for _, op := range []string{"install", "uninstall"} {
		t.Run(op, func(t *testing.T) {
			f := newOpFix(t)
			if op == "uninstall" {
				f.installed("ollama")
			}
			link := f.apps + "/link"
			if fixtureWrite(f.models+"/sub/m", "model") != nil || os.Symlink(f.models, link) != nil {
				t.Fatal("fixture")
			}
			f.setUninstall("ollama", func(u *Uninstall) { u.Remove = []string{link + "/sub"} })
			_ = f.lock("ollama").Close() // creates the control files
			before := snapshot(f.base)
			err := f.run(t.Context(), op, "ollama")
			if err == nil || !strings.Contains(err.Error(), "model store") {
				t.Fatalf("R3c %s", plain(err))
			}
			if snapshot(f.base) != before || strings.Contains(f.seen(), "cmd-ollama") {
				t.Fatal("R3d something changed or ran")
			}
		})
	}
}

func TestInstallOpResolvesBeforeDownload(t *testing.T) {
	cases := map[string]func(f *opFix){
		"target": func(f *opFix) { f.setUninstall("ollama", func(u *Uninstall) { u.Remove = []string{"{nope}"} }) },
		"argument": func(f *opFix) {
			f.setInstall("ollama", func(i *Install) { i.Run = []string{"{download}", "{nope}"} })
		},
		"leftovers": func(f *opFix) {
			f.half("ollama")
			f.earlierBoot("ollama")
			f.setUninstall("ollama", func(u *Uninstall) { u.Remove = nil })
		},
	}
	for name, prepare := range cases {
		t.Run(name, func(t *testing.T) {
			f := newOpFix(t)
			prepare(f)
			if err := f.install("ollama"); err == nil || strings.Contains(f.seen(), "download-") {
				t.Fatalf("R5 %s %s", f.seen(), plain(err))
			}
		})
	}
}

func TestUninstallOpRetryFailedFlushStays(t *testing.T) {
	f := newOpFix(t)
	f.half("ollama")
	f.earlierBoot("ollama")
	at("removed", func() { _ = os.Chmod(f.dir("ollama"), 0o300) })
	err := f.uninstall("ollama")
	_ = os.Chmod(f.dir("ollama"), 0o700)
	if err == nil || !strings.Contains(err.Error(), "save the removal") || f.phase("ollama") != "effects" {
		t.Fatalf("R4a %s %s", f.phase("ollama"), plain(err))
	}
}

// Something that writes a leftover again after its removal stops the retry.
func TestInstallOpRetryChecksForRemnants(t *testing.T) {
	f := newOpFix(t)
	junk := f.half("ollama")
	f.earlierBoot("ollama")
	at("cleared", func() { _ = fixtureWrite(junk+"/x", "written again") })
	err := f.install("ollama")
	if err == nil || !strings.Contains(err.Error(), "was not removed") || strings.Contains(f.seen(), "installcmd-ollama") {
		t.Fatalf("R4b %s", plain(err))
	}
}
