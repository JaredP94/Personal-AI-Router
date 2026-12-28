// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"nvpair-shared/enginecoord"
)

// snapshot is every name and file content below dir.
func snapshot(dir string) string {
	var b strings.Builder
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		// Reading a store creates its lock file, which is not a change.
		if err != nil || strings.HasSuffix(p, ".lock") {
			return nil
		}
		data, _ := os.ReadFile(p)
		fmt.Fprintf(&b, "%s %v %q\n", strings.TrimPrefix(p, dir), d.Type(), data)
		return nil
	})
	return b.String()
}

func content(path string) string { data, _ := os.ReadFile(path); return string(data) }

func (f *opFix) keepModel() func() bool {
	if err := fixtureWrite(f.models+"/m", "model"); err != nil {
		f.t.Fatal("model fixture")
	}
	return func() bool { return content(f.models+"/m") == "model" }
}

// at runs do the first time the operation reaches point.
func at(point string, do func()) {
	done := false
	installOpPoint = func(p string) {
		if p == point && !done {
			done = true
			do()
		}
	}
}

func (f *opFix) tamper(engine string) {
	p := f.base + "/engine-operation-" + engine + ".json"
	data := strings.Replace(content(p), `"boot":"`, `"boot":"x`, 1)
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		f.t.Error("tamper")
	}
}

func TestInstallOpUndoesOllama(t *testing.T) {
	cases := map[string]func(f *opFix, ctx context.Context, cancel func()){
		"failure": func(f *opFix, _ context.Context, _ func()) { f.set("fail-ollama") },
		"cancel":  func(_ *opFix, _ context.Context, cancel func()) { at("child", cancel) },
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			f := newOpFix(t)
			model := f.keepModel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			arrange(f, ctx, cancel)
			err := f.run(ctx, "install", "ollama")
			if err == nil || (name == "cancel" && !errors.Is(err, context.Canceled)) {
				t.Fatalf("E1 wrong error: %s", plain(err))
			}
			if got := f.phase("ollama"); got != "finished" {
				t.Fatalf("E2 record is %s", got)
			}
			if exists(f.dir("ollama")+"/Ollama.app/bin") || exists(f.dir("ollama")+"/Ollama.app/lib") || exists(installMarkerPath(f.dir("ollama"))) {
				t.Fatal("E3 the undo left files")
			}
			if !model() {
				t.Fatal("E4 the model was removed")
			}
			if strings.Contains(f.seen(), "done-ollama") {
				t.Fatal("E5 done was sent for a failure")
			}
		})
	}
}

func TestInstallOpUndoWaitsForTheChild(t *testing.T) {
	f := newOpFix(t)
	f.set("holdpipe-ollama")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- f.run(ctx, "install", "ollama") }()
	awaitOp(t, "the child", func() bool { return f.flag("started") })
	cancel()
	f.set("release")
	var err error
	select {
	case err = <-result:
	case <-time.After(20 * time.Second):
		t.Fatal("F0 the install did not return")
	}
	if err == nil || f.phase("ollama") != "finished" {
		t.Fatalf("F1 %s %s", f.phase("ollama"), plain(err))
	}
	if !strings.Contains(f.seen(), "released-ollama record=effects intent=unknown dir=true") {
		t.Fatal("F2 the undo ran while a process of the command was alive")
	}
	if !f.flag("ended") {
		t.Fatal("F3 the process did not end first")
	}
}

func TestInstallOpFailedCleanUpStaysUnfinished(t *testing.T) {
	t.Run("removal", func(t *testing.T) {
		f := newOpFix(t)
		f.set("stuck")
		f.set("fail-ollama")
		err := f.install("ollama")
		if err == nil || !strings.Contains(err.Error(), "clean-up failed") || !strings.Contains(err.Error(), "install command failed") {
			t.Fatalf("G1 %s", plain(err))
		}
		if got := f.phase("ollama"); got != "effects" {
			t.Fatalf("G2 record is %s", got)
		}
	})
	t.Run("finish", func(t *testing.T) {
		f := newOpFix(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		at("child", func() { f.tamper("ollama"); cancel() })
		err := f.run(ctx, "install", "ollama")
		if !errors.Is(err, context.Canceled) || !errors.Is(err, enginecoord.ErrUncertain) {
			t.Fatalf("G3 %s", plain(err))
		}
	})
}

func TestInstallOpLlamaKeepsTheOldInstall(t *testing.T) {
	for _, name := range []string{"failure", "cancel"} {
		t.Run(name, func(t *testing.T) {
			f := newOpFix(t)
			if err := f.install("llamacpp"); err != nil {
				t.Fatalf("H1 %s", plain(err))
			}
			model := fixtureWrite(f.dir("llamacpp")+"-models/m", "model")
			before := snapshot(f.dir("llamacpp"))
			f.archive = fixtureArchive(map[string]string{"llama-server": "newer server"})
			f.writeManifests()
			f.load()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			installOpVerify = func(context.Context, string, *ArchiveInstall) error {
				if name == "cancel" {
					cancel()
					return nil
				}
				return errors.New("bad signature")
			}
			err := f.run(ctx, "install", "llamacpp")
			if err == nil || (name == "cancel" && !errors.Is(err, context.Canceled)) {
				t.Fatalf("H2 %s", plain(err))
			}
			if f.phase("llamacpp") != "finished" {
				t.Fatalf("H3 record is %s", f.phase("llamacpp"))
			}
			if snapshot(f.dir("llamacpp")) != before || !installedByPAIR(f.dir("llamacpp"), f.dir("llamacpp")) {
				t.Fatal("H4 the old install changed")
			}
			if left, _ := filepath.Glob(f.base + "/" + archiveStagePrefix + "*"); len(left) != 0 {
				t.Fatal("H5 the stage was left")
			}
			if model != nil || content(f.dir("llamacpp")+"-models/m") != "model" {
				t.Fatal("H6 model lost")
			}
		})
	}
}

func TestInstallOpLlamaAfterTheSwap(t *testing.T) {
	update := func(t *testing.T) *opFix {
		f := newOpFix(t)
		if err := f.install("llamacpp"); err != nil {
			t.Fatalf("I1 %s", plain(err))
		}
		f.archive = fixtureArchive(map[string]string{"llama-server": "newer server"})
		f.writeManifests()
		f.load()
		return f
	}
	t.Run("cancel", func(t *testing.T) {
		f := update(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		at("flushed", cancel)
		if runtime.GOOS != "darwin" {
			// The atomic swap exists on macOS only, so the update fails before it.
			if err := f.run(ctx, "install", "llamacpp"); err == nil || f.phase("llamacpp") != "finished" || content(f.dir("llamacpp")+"/llama-server") != "new server" {
				t.Fatalf("I2 %s", plain(err))
			}
			return
		}
		if err := f.run(ctx, "install", "llamacpp"); err != nil || f.phase("llamacpp") != "finished" {
			t.Fatalf("I2 %s", plain(err))
		}
		if content(f.dir("llamacpp")+"/llama-server") != "newer server" {
			t.Fatal("I3 not updated")
		}
	})
	t.Run("cancel-at-swap", func(t *testing.T) {
		// The atomic swap of an update exists on macOS only.
		var f *opFix
		want := "new server"
		if runtime.GOOS == "darwin" {
			f, want = update(t), "newer server"
		} else {
			f = newOpFix(t)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		at("published", cancel)
		if err := f.run(ctx, "install", "llamacpp"); err != nil || f.phase("llamacpp") != "finished" || ctx.Err() == nil {
			t.Fatalf("I6 %s %s", f.phase("llamacpp"), plain(err))
		}
		left, _ := filepath.Glob(f.base + "/" + archiveStagePrefix + "*")
		if content(f.dir("llamacpp")+"/llama-server") != want || len(left) != 0 {
			t.Fatal("I7 not a complete update")
		}
	})
	t.Run("old-removal-fails", func(t *testing.T) {
		f := update(t)
		if err := fixtureWrite(f.dir("llamacpp")+"/locked/f", "x"); err != nil || os.Chmod(f.dir("llamacpp")+"/locked", 0o500) != nil {
			t.Fatal("fixture")
		}
		f.holdClaim("llamacpp")
		if runtime.GOOS != "darwin" {
			if err := f.install("llamacpp"); err == nil || f.phase("llamacpp") != "finished" || content(f.dir("llamacpp")+"/locked/f") != "x" {
				t.Fatalf("I4 %s", plain(err))
			}
			return
		}
		if err := f.install("llamacpp"); err == nil || f.phase("llamacpp") != "effects" {
			t.Fatalf("I4 %s %s", f.phase("llamacpp"), plain(err))
		}
		if content(f.dir("llamacpp")+"/llama-server") != "newer server" {
			t.Fatal("I5 the new install was undone")
		}
	})
}

func TestInstallOpVendorStaysUnfinished(t *testing.T) {
	for _, engine := range []string{"lmstudio", "omlx"} {
		for _, name := range []string{"failure", "cancel"} {
			t.Run(engine+"-"+name, func(t *testing.T) {
				f := newOpFix(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if name == "cancel" {
					at("child", cancel)
				} else {
					f.set("fail-" + engine)
					if engine == "omlx" && runtime.GOOS == "darwin" {
						installOpDiskImage = func(_ context.Context, _ string, di *DiskImage) (string, error) {
							_ = fixtureWrite(filepath.Join(di.Into, di.App, "bin", "omlx"), "half")
							return "", errors.New("copy failed")
						}
					}
				}
				err := f.run(ctx, "install", engine)
				if err == nil || (name == "cancel" && !errors.Is(err, context.Canceled)) {
					t.Fatalf("J1 %s", plain(err))
				}
				if got := f.phase(engine); got != "effects" {
					t.Fatalf("J2 record is %s", got)
				}
				if ok, _ := f.e.Detect(engine); !ok {
					t.Fatal("J3 a vendor install was cleaned up")
				}
			})
		}
	}
}

func TestInstallOpAfterTheChild(t *testing.T) {
	t.Run("marker", func(t *testing.T) {
		f := newOpFix(t)
		at("child", func() { _ = fixtureWrite(installMarkerPath(f.dir("ollama"))+"/x", "x") })
		if err := f.install("ollama"); err != nil || f.phase("ollama") != "finished" {
			t.Fatalf("K1 a failed marker failed the install: %s", plain(err))
		}
		if installedByPAIR(f.dir("ollama"), "") {
			t.Fatal("K2 claimed without a marker")
		}
	})
	t.Run("flush", func(t *testing.T) {
		f := newOpFix(t)
		f.set("unreadable")
		err := f.install("ollama")
		if !errors.Is(err, fs.ErrPermission) || f.phase("ollama") != "effects" || strings.Contains(f.seen(), "done-ollama") {
			t.Fatalf("K3 %s %s", f.phase("ollama"), plain(err))
		}
	})
	t.Run("finish", func(t *testing.T) {
		f := newOpFix(t)
		at("flushed", func() { f.tamper("ollama") })
		err := f.install("ollama")
		if !errors.Is(err, enginecoord.ErrUncertain) || strings.Contains(f.seen(), "done-ollama") {
			t.Fatalf("K4 %s", plain(err))
		}
	})
}

func TestInstallOpFlushTime(t *testing.T) {
	f := newOpFix(t)
	dir := f.base + "/many"
	for i := 0; i < 2000; i++ {
		if err := fixtureWrite(fmt.Sprintf("%s/d%02d/f%04d", dir, i%20, i), "small file"); err != nil {
			t.Fatal("fixture")
		}
	}
	start := time.Now()
	if err := flushWritten(f.base, "", []string{dir}); err != nil {
		t.Fatalf("L1 %s", plain(err))
	}
	t.Logf("flushed 2000 files in %d ms", time.Since(start).Milliseconds())
}
