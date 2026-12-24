// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"nvpair-shared/enginecoord"
)

func (f *opFix) setInstall(engine string, change func(*Install)) {
	st, err := f.e.state(engine)
	if err != nil {
		f.t.Fatal("state")
	}
	inst := *st.plat.Install
	change(&inst)
	st.plat.Install = &inst
}

func (f *opFix) setUninstall(engine string, change func(*Uninstall)) {
	st, err := f.e.state(engine)
	if err != nil {
		f.t.Fatal("state")
	}
	un := *st.plat.Uninstall
	change(&un)
	st.plat.Uninstall = &un
}

// stays checks that the record keeps the engine blocked in this boot.
func (f *opFix) stays(engine string) {
	f.t.Helper()
	if got := f.phase(engine); got != "effects" {
		f.t.Fatalf("X1 record is %s", got)
	}
	for _, op := range []string{"install", "uninstall"} {
		if err := f.run(f.t.Context(), op, engine); !errors.Is(err, enginecoord.ErrUnfinished) {
			f.t.Fatalf("X2 next operation: %s", plain(err))
		}
	}
}

// attempt prepares a first attempt, or a retry after an earlier boot.
func (f *opFix) attempt(op string, retry bool, engine string) {
	switch {
	case retry:
		f.half(engine)
		f.earlierBoot(engine)
	case op == "uninstall":
		f.installed(engine)
	}
}

var bothKinds = map[bool]string{false: "first", true: "retry"}

func TestInstallOpUnresolvedArgument(t *testing.T) {
	bad := []string{"{nope}"}
	cases := []struct {
		name, op string
		change   func(f *opFix)
	}{
		{"install-remove", "install", func(f *opFix) { f.setUninstall("ollama", func(u *Uninstall) { u.Remove = bad }) }},
		{"install-run", "install", func(f *opFix) { f.setInstall("ollama", func(i *Install) { i.Run = bad }) }},
		{"install-script", "install", func(f *opFix) { f.setInstall("ollama", func(i *Install) { i.Script = bad }) }},
		{"uninstall-remove", "uninstall", func(f *opFix) { f.setUninstall("ollama", func(u *Uninstall) { u.Remove = bad }) }},
		{"uninstall-run", "uninstall", func(f *opFix) { f.setUninstall("ollama", func(u *Uninstall) { u.Run = bad }) }},
	}
	for _, c := range cases {
		for retry, kind := range bothKinds {
			t.Run(c.name+"-"+kind, func(t *testing.T) {
				f := newOpFix(t)
				f.attempt(c.op, retry, "ollama")
				c.change(f)
				_ = f.lock("ollama").Close() // creates the lock's own files
				before := snapshot(f.base)
				if err := f.run(t.Context(), c.op, "ollama"); err == nil {
					t.Fatal("Y1 an unresolved argument was accepted")
				}
				if snapshot(f.base) != before {
					t.Fatal("Y2 something changed")
				}
			})
		}
	}
}

func TestInstallOpNoTargetInside(t *testing.T) {
	outside := func(f *opFix) {
		f.setUninstall("ollama", func(u *Uninstall) { u.Remove = []string{f.root + "/outside"} })
	}
	for _, op := range []string{"install", "uninstall"} {
		t.Run(op+"-retry", func(t *testing.T) {
			f := newOpFix(t)
			f.attempt(op, true, "ollama")
			outside(f)
			before := snapshot(f.base)
			if err := f.run(t.Context(), op, "ollama"); err == nil {
				t.Fatal("Y3 unknown leftovers were accepted")
			}
			if snapshot(f.base) != before {
				t.Fatal("Y4 something changed")
			}
		})
	}
	t.Run("first-fails", func(t *testing.T) {
		f := newOpFix(t)
		outside(f)
		f.set("fail-ollama")
		if err := f.install("ollama"); err == nil {
			t.Fatal("Y5 a failed install succeeded")
		}
		f.stays("ollama")
	})
}

// apart moves the llama.cpp files out of the folder that holds the records.
func (f *opFix) apart() (engines string) {
	records := f.base
	engines = f.root + "/engines"
	if os.Mkdir(engines, 0o700) != nil {
		f.t.Fatal("fixture")
	}
	for _, name := range []string{"llamacpp", archiveStagePrefix + "junk"} {
		if os.Rename(records+"/"+name, engines+"/"+name) != nil {
			f.t.Fatal("fixture")
		}
	}
	f.base = engines
	f.load()
	f.base = records
	f.t.Cleanup(func() { _ = os.Chmod(engines, 0o700) })
	return engines
}

// The engine files live apart from the record here, so that only the listing fails.
func TestInstallOpUnlistableBase(t *testing.T) {
	for _, op := range []string{"install", "uninstall"} {
		t.Run(op, func(t *testing.T) {
			f := newOpFix(t)
			f.attempt(op, true, "llamacpp")
			records := f.base
			engines := f.apart()
			// Already OFF, so that saving it again does not need to list the folder.
			if err := writeDesiredIntent(engines, "llamacpp", false); err != nil {
				t.Fatalf("fixture intent: %s", plain(err))
			}
			before := snapshot(engines) + snapshot(records)
			if os.Chmod(engines, 0o300) != nil {
				t.Fatal("fixture")
			}
			err := f.run(t.Context(), op, "llamacpp")
			if os.Chmod(engines, 0o700) != nil {
				t.Fatal("fixture")
			}
			if err == nil || !strings.Contains(err.Error(), "list the engines folder") {
				t.Fatalf("Y6 not refused for the listing: %s", plain(err))
			}
			if snapshot(engines)+snapshot(records) != before {
				t.Fatal("Y7 something changed")
			}
		})
	}
}

// gone checks that nothing of a half installation from f.half is left.
func (f *opFix) gone(engine, junk string) {
	f.t.Helper()
	bin := f.dir(engine) + wholeBins[engine].path
	if exists(junk) || exists(bin) || exists(installMarkerPath(f.dir(engine))) {
		f.t.Fatal("X3 leftovers remain")
	}
}

func TestInstallOpRetryLeftoverStays(t *testing.T) {
	for engine := range wholeBins {
		t.Run(engine, func(t *testing.T) {
			f := newOpFix(t)
			junk := f.half(engine)
			f.earlierBoot(engine)
			if os.Chmod(junk, 0o500) != nil {
				t.Fatal("fixture")
			}
			err := f.install(engine)
			if err == nil || !strings.Contains(err.Error(), "clean-up failed") {
				t.Fatalf("Z1 %s", plain(err))
			}
			f.stays(engine)
			if !exists(junk+"/x") || exists(installMarkerPath(f.dir(engine))) || f.intent(engine) != "unknown" {
				t.Fatal("Z2 wrong files or intent")
			}
		})
	}
}

func TestInstallOpRetryNoStage(t *testing.T) {
	for name, c := range map[string]struct {
		mode  os.FileMode
		phase string
	}{"flushed": {0o500, "finished"}, "not-flushed": {0o100, "effects"}} {
		t.Run(name, func(t *testing.T) {
			f := newOpFix(t)
			f.half("llamacpp")
			f.earlierBoot("llamacpp")
			engines := f.apart()
			at("cleared", func() { _ = os.Chmod(engines, c.mode) })
			err := f.install("llamacpp")
			if os.Chmod(engines, 0o700) != nil {
				t.Fatal("fixture")
			}
			if err == nil || f.phase("llamacpp") != c.phase {
				t.Fatalf("Z3 record is %s: %s", f.phase("llamacpp"), plain(err))
			}
			if exists(engines+"/llamacpp") || exists(engines+"/"+archiveStagePrefix+"junk") || f.intent("llamacpp") != "unknown" {
				t.Fatal("Z4 wrong files or intent")
			}
		})
	}
}

func TestInstallOpRetryFails(t *testing.T) {
	for engine := range wholeBins {
		t.Run(engine, func(t *testing.T) {
			f := newOpFix(t)
			model := f.keepModel()
			junk := f.half(engine)
			f.earlierBoot(engine)
			f.set("fail-ollama")
			installOpVerify = func(context.Context, string, *ArchiveInstall) error { return errors.New("bad signature") }
			if err := f.install(engine); err == nil {
				t.Fatal("Z5 a failed install succeeded")
			}
			if f.phase(engine) != "finished" || f.intent(engine) != "unknown" || !model() {
				t.Fatalf("Z6 record is %s", f.phase(engine))
			}
			f.gone(engine, junk)
			if left, _ := filepath.Glob(f.base + "/" + archiveStagePrefix + "*"); len(left) != 0 {
				t.Fatal("Z7 a stage was left")
			}
		})
	}
}

// A leftover that is back after its removal must not be called gone.
func TestInstallOpRetryOutsideCopyChecks(t *testing.T) {
	f := newOpFix(t)
	junk := f.half("ollama")
	f.earlierBoot("ollama")
	if err := fixtureWrite(f.home+"/Applications/ollama", "users"); err != nil {
		t.Fatal("fixture")
	}
	at("cleared", func() { _ = fixtureWrite(junk+"/late", "late") })
	err := f.install("ollama")
	if err == nil {
		t.Fatal("Z8 a remnant was accepted")
	}
	f.stays("ollama")
	if content(junk+"/late") != "late" || content(f.home+"/Applications/ollama") != "users" || f.intent("ollama") != "unknown" {
		t.Fatal("Z9 wrong files or intent")
	}
}

func TestUninstallOpRetryStuckStage(t *testing.T) {
	f := newOpFix(t)
	junk := f.half("llamacpp")
	f.earlierBoot("llamacpp")
	if os.Chmod(junk, 0o500) != nil {
		t.Fatal("fixture")
	}
	if err := f.uninstall("llamacpp"); err == nil {
		t.Fatal("V8 a remnant was accepted")
	}
	f.stays("llamacpp")
	if !exists(junk+"/x") || exists(f.dir("llamacpp")) || f.intent("llamacpp") != "off" {
		t.Fatal("V9 wrong files or intent")
	}
}

func TestUninstallOpRetryIgnoresOutsideTarget(t *testing.T) {
	f := newOpFix(t)
	junk := f.half("ollama")
	f.earlierBoot("ollama")
	outside := f.root + "/outside"
	if err := fixtureWrite(outside+"/x", "users"); err != nil {
		t.Fatal("fixture")
	}
	f.setUninstall("ollama", func(u *Uninstall) { u.Remove = append(u.Remove[:len(u.Remove):len(u.Remove)], outside) })
	before := snapshot(outside)
	if err := f.uninstall("ollama"); err != nil {
		t.Fatalf("W3 %s", plain(err))
	}
	if snapshot(outside) != before {
		t.Fatal("W4 the outside copy changed")
	}
	f.gone("ollama", junk)
	if f.phase("ollama") != "finished" || f.intent("ollama") != "off" {
		t.Fatal("W5 wrong record or intent")
	}
}

func TestUninstallOpCommandFailsAfterRemoving(t *testing.T) {
	quickRetries(t)
	f := newOpFix(t)
	f.installed("ollama")
	f.set("wipe-uninstall")
	f.set("fail-uninstall-ollama")
	err := f.uninstall("ollama")
	if err == nil {
		t.Fatal("W6 a failed command was accepted")
	}
	f.stays("ollama")
	if exists(f.dir("ollama")+"/Ollama.app") || !exists(installMarkerPath(f.dir("ollama"))) || f.intent("ollama") != "off" {
		t.Fatal("W7 wrong files or intent")
	}
}

func TestInstallOpWrongLock(t *testing.T) {
	for _, op := range []string{"install", "uninstall"} {
		for _, unfinished := range []bool{false, true} {
			t.Run(op+"-"+map[bool]string{false: "clear", true: "unfinished"}[unfinished], func(t *testing.T) {
				f := newOpFix(t)
				if unfinished {
					f.half("llamacpp")
				} else {
					f.attempt(op, false, "llamacpp")
				}
				held := f.lock("ollama")
				defer held.Close()
				before, intent := snapshot(f.base), f.intent("llamacpp")
				var err error
				if op == "install" {
					err = f.e.installLocked(t.Context(), held, "llamacpp")
				} else {
					err = f.e.uninstallLocked(t.Context(), held, "llamacpp")
				}
				if err == nil {
					t.Fatal("E1 the wrong lock was accepted")
				}
				if snapshot(f.base) != before || f.intent("llamacpp") != intent {
					t.Fatal("E2 something changed")
				}
				if _, err := held.Begin(enginecoord.Install); err != nil {
					t.Fatalf("E3 the lock was used up: %s", plain(err))
				}
				_ = held.Close()
				if unfinished {
					f.stays("llamacpp")
				}
			})
		}
	}
}

// A rename or swap may take effect and still report an error.
func TestInstallOpStageNotOurs(t *testing.T) {
	for _, how := range []string{"swapped", "renamed", "replaced"} {
		t.Run(how, func(t *testing.T) {
			f := newOpFix(t)
			dir := f.dir("llamacpp")
			if how != "renamed" {
				f.installed("llamacpp")
				f.archive = fixtureArchive(map[string]string{"llama-server": "newer server"})
				f.setInstall("llamacpp", func(i *Install) {
					fetch := *i.Fetch
					fetch.SHA256 = fmt.Sprintf("%x", sha256.Sum256(f.archive))
					i.Fetch = &fetch
				})
			}
			before, intent := snapshot(dir), f.intent("llamacpp")
			var stagePath string
			installOpVerify = func(_ context.Context, stage string, _ *ArchiveInstall) error {
				stagePath = stage
				var err error
				switch how {
				case "swapped":
					if runtime.GOOS == "darwin" {
						err = swapArchiveDirectories(stage, dir)
					} else {
						// No atomic swap here; renames leave the same state.
						aside := f.root + "/aside"
						err = errors.Join(os.Rename(dir, aside), os.Rename(stage, dir), os.Rename(aside, stage))
					}
				case "renamed":
					err = renameArchiveNew(stage, dir)
				case "replaced":
					err = errors.Join(os.Rename(stage, f.root+"/aside"), fixtureWrite(stage+"/other", "other"))
				}
				if err != nil {
					t.Error("fixture")
				}
				return errors.New("reported failure")
			}
			if err := f.install("llamacpp"); err == nil {
				t.Fatal("F1 a failed install succeeded")
			}
			switch how {
			case "swapped":
				if snapshot(stagePath) != before || content(dir+"/llama-server") != "newer server" {
					t.Fatal("F2 the old installation changed")
				}
			case "renamed":
				if content(dir+"/llama-server") != "new server" {
					t.Fatal("F3 the renamed stage changed")
				}
			case "replaced":
				if snapshot(dir) != before || content(stagePath+"/other") != "other" {
					t.Fatal("F4 something was removed")
				}
			}
			f.stays("llamacpp")
			if f.intent("llamacpp") != intent {
				t.Fatal("F5 intent changed")
			}
		})
	}
}

func TestInstallOpRetryRefusedManifest(t *testing.T) {
	for _, how := range []string{"admin", "no-block"} {
		t.Run(how, func(t *testing.T) {
			f := newOpFix(t)
			f.half("ollama")
			f.earlierBoot("ollama")
			if how == "admin" {
				f.setInstall("ollama", func(i *Install) { i.Mode = "admin" })
			} else {
				// A copy outside needs no installer, so only the check refuses.
				if err := fixtureWrite(f.home+"/Applications/ollama", "users"); err != nil {
					t.Fatal("fixture")
				}
				st, err := f.e.state("ollama")
				if err != nil {
					t.Fatal("state")
				}
				st.plat.Install = nil
			}
			_ = f.lock("ollama").Close()
			_ = os.Remove(f.ctl + "/seen")
			before, intent := snapshot(f.base), f.intent("ollama")
			if err := f.install("ollama"); err == nil {
				t.Fatal("G1 the retry was accepted")
			}
			if f.phase("ollama") != "effects" || snapshot(f.base) != before || f.intent("ollama") != intent {
				t.Fatal("G2 something changed")
			}
			if strings.Contains(content(f.ctl+"/seen"), "download") {
				t.Fatal("G3 it downloaded")
			}
		})
	}
}
