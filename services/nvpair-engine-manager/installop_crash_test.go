// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"nvpair-shared/enginecoord"
)

// TestInstallOpManager is a manager that stops at one point and waits to be killed.
func TestInstallOpManager(t *testing.T) {
	args := flag.Args()
	if len(args) != 4 || args[0] != "manager" {
		return
	}
	op, engine, point := args[1], args[2], args[3]
	f := &opFix{t: t, opEnv: opEnv{root: os.Getenv("INSTALLOP_ROOT"), base: os.Getenv("INSTALLOP_BASE"), ctl: os.Getenv("INSTALLOP_CTL"),
		apps: os.Getenv("INSTALLOP_APPS"), home: os.Getenv("HOME"), models: os.Getenv("INSTALLOP_MODELS")}}
	f.load()
	if point == "unpacking" {
		// The stage is unpacked but not yet published.
		installOpVerify = func(context.Context, string, *ArchiveInstall) error {
			installOpPoint(point)
			return nil
		}
	}
	installOpPoint = func(p string) {
		if p == point {
			f.set("at")
			time.Sleep(30 * time.Second)
			os.Exit(4)
		}
	}
	_ = f.run(context.Background(), op, engine)
	os.Exit(5)
}

// killAt runs a manager up to point and kills it there.
func (f *opFix) killAt(op, engine, point string) {
	f.t.Helper()
	exe, err := os.Executable()
	if err != nil {
		f.t.Fatal("no executable")
	}
	for _, name := range []string{"at", "started", "release", "ticks", "ended"} {
		_ = os.Remove(f.ctl + "/" + name)
	}
	reached := "at"
	switch point {
	case "download":
		f.set("hang-download")
	case "writing":
		f.set("hang-" + engine)
		reached = "started"
	case "removing":
		f.set("hang-uninstall")
		reached = "started"
	}
	cmd := exec.Command(exe, "-test.run=^TestInstallOpManager$", "--", "manager", op, engine, point)
	if err := cmd.Start(); err != nil {
		f.t.Fatal("start manager")
	}
	f.t.Cleanup(func() { _ = cmd.Process.Kill() })
	waitFor(f.t, "the manager at "+point, func() bool { return f.flag(reached) })
	if err := cmd.Process.Kill(); err != nil {
		f.t.Fatal("kill manager")
	}
	_ = cmd.Wait()
	if point == "download" {
		f.set("release")
		_ = os.Remove(f.ctl + "/hang-download") // later downloads are served
	}
}

// releaseChild lets a child that outlived its manager end.
func (f *opFix) releaseChild() {
	f.t.Helper()
	f.set("release")
	waitFor(f.t, "the child to end", func() bool { return f.flag("ended") })
	for _, name := range []string{"hang-ollama", "hang-lmstudio", "hang-omlx", "hang-uninstall"} {
		_ = os.Remove(f.ctl + "/" + name)
	}
}

// decide asks, as the next manager would, whether the engine is blocked.
func (f *opFix) decide(engine string) error {
	held := f.lock(engine)
	defer held.Close()
	return held.Unfinished()
}

type crash struct {
	op, engine, point string
	blocked           bool
}

func crashes() []crash {
	var out []crash
	add := func(op, engine string, blocked bool, points ...string) {
		for _, p := range points {
			out = append(out, crash{op, engine, p, blocked})
		}
	}
	add("install", "ollama", false, "download", "finished")
	add("install", "ollama", true, "effects", "writing", "child", "marked", "flushed")
	add("install", "llamacpp", false, "download", "finished")
	add("install", "llamacpp", true, "effects", "unpacking", "flushed")
	add("install", "lmstudio", false, "download", "finished")
	add("install", "lmstudio", true, "effects", "writing", "child", "marked", "flushed")
	add("install", "omlx", false, "download")
	add("install", "omlx", true, "effects", "writing", "marked", "flushed")
	add("uninstall", "ollama", false, "off")
	add("uninstall", "ollama", true, "effects", "removing", "removed", "flushed")
	add("uninstall", "llamacpp", false, "off")
	add("uninstall", "llamacpp", true, "effects", "removed", "flushed")
	add("uninstall", "lmstudio", true, "effects", "flushed")
	return out
}

func TestInstallOpManagerKilled(t *testing.T) {
	for _, c := range crashes() {
		t.Run(c.op+"-"+c.engine+"-"+c.point, func(t *testing.T) {
			f := newOpFix(t)
			if c.op == "uninstall" {
				f.installed(c.engine)
			}
			if c.engine == "omlx" && c.point == "writing" {
				// macOS copies from a disk image; a command stands for its child.
				f.set("omlx-child")
				f.writeManifests()
				f.load()
			}
			f.killAt(c.op, c.engine, c.point)
			if c.point == "unpacking" {
				stages, _ := filepath.Glob(f.base + "/" + archiveStagePrefix + "*")
				if len(stages) != 1 || content(stages[0]+"/llama-server") != "new server" || exists(f.dir(c.engine)) {
					t.Fatal("V10 not killed while unpacking")
				}
			}
			err := f.decide(c.engine)
			if c.blocked != errors.Is(err, enginecoord.ErrUnfinished) || (!c.blocked && err != nil) {
				t.Fatalf("V1 wrong decision: %s", plain(err))
			}
			if c.point == "writing" || c.point == "removing" {
				seen := len(content(f.ctl + "/ticks"))
				for _, op := range []string{"install", "uninstall"} {
					if err := f.run(t.Context(), op, c.engine); !errors.Is(err, enginecoord.ErrUnfinished) {
						t.Fatalf("V2 %s", plain(err))
					}
				}
				waitFor(t, "the child still writing", func() bool { return len(content(f.ctl+"/ticks")) > seen })
				f.releaseChild()
			}
			if !c.blocked {
				return
			}
			f.earlierBoot(c.engine)
			if c.engine != "ollama" && c.engine != "llamacpp" {
				for _, op := range []string{"install", "uninstall"} {
					if err := f.run(t.Context(), op, c.engine); !errors.Is(err, enginecoord.ErrUnfinished) {
						t.Fatalf("V3 %s", plain(err))
					}
				}
				return
			}
			model := f.keepModel()
			if c.op == "install" {
				if err := f.install(c.engine); err != nil {
					t.Fatalf("V4 %s", plain(err))
				}
				if content(f.dir(c.engine)+wholeBins[c.engine].path) != wholeBins[c.engine].data {
					t.Fatal("V5 not a complete new install")
				}
			}
			if err := f.uninstall(c.engine); err != nil {
				t.Fatalf("V6 %s", plain(err))
			}
			if f.phase(c.engine) != "finished" || exists(f.dir(c.engine)+wholeBins[c.engine].path) || !model() {
				t.Fatal("V7 not removed")
			}
		})
	}
}

// The kill falls between the new tree taking its place and the old one going.
func TestInstallOpManagerKilledAfterSwap(t *testing.T) {
	f := newOpFix(t)
	// The atomic swap of an update exists on macOS only.
	update := runtime.GOOS == "darwin"
	if update {
		f.installed("llamacpp")
		f.archive = fixtureArchive(map[string]string{"llama-server": "newer server"})
		f.writeManifests()
		f.load()
	}
	bin := f.dir("llamacpp") + "/llama-server"
	f.killAt("install", "llamacpp", "published")
	stages, _ := filepath.Glob(f.base + "/" + archiveStagePrefix + "*")
	want := "new server"
	if update {
		want = "newer server"
		if len(stages) != 1 || content(stages[0]+"/llama-server") != "new server" {
			t.Fatal("V11 the old tree is not in the stage")
		}
	}
	if content(bin) != want || f.phase("llamacpp") != "effects" {
		t.Fatal("V12 not killed after the swap")
	}
	if err := f.decide("llamacpp"); !errors.Is(err, enginecoord.ErrUnfinished) {
		t.Fatalf("V13 %s", plain(err))
	}
	f.earlierBoot("llamacpp")
	if err := f.install("llamacpp"); err != nil {
		t.Fatalf("V14 %s", plain(err))
	}
	left, _ := filepath.Glob(f.base + "/" + archiveStagePrefix + "*")
	if content(bin) != want || len(left) != 0 || f.phase("llamacpp") != "finished" {
		t.Fatal("V15 not a complete new install")
	}
}

// Uninstall goes on after a killed install, and Install after a killed uninstall.
func TestInstallOpOtherKindAfterKill(t *testing.T) {
	for engine, bin := range wholeBins {
		t.Run(engine, func(t *testing.T) {
			f := newOpFix(t)
			f.killAt("install", engine, "effects")
			f.earlierBoot(engine)
			if err := f.uninstall(engine); err != nil || f.phase(engine) != "finished" || exists(f.dir(engine)+bin.path) {
				t.Fatalf("W1 %s", plain(err))
			}
			f.installed(engine)
			f.killAt("uninstall", engine, "effects")
			f.earlierBoot(engine)
			if err := f.install(engine); err != nil || content(f.dir(engine)+bin.path) != bin.data {
				t.Fatalf("W2 %s", plain(err))
			}
		})
	}
}
