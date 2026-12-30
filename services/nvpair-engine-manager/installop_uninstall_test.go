// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"nvpair-shared/enginecoord"
)

func (f *opFix) installed(engine string) {
	f.t.Helper()
	if err := f.install(engine); err != nil {
		f.t.Fatalf("fixture install: %s", plain(err))
	}
	if err := writeDesiredIntent(f.base, engine, true); err != nil {
		f.t.Fatalf("fixture intent: %s", plain(err))
	}
	_ = os.Remove(f.ctl + "/seen")
}

func (f *opFix) engineBin(engine string) string {
	st, err := f.e.state(engine)
	if err != nil {
		f.t.Fatal("state")
	}
	if ok, _ := f.e.Detect(engine); !ok {
		return ""
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.binPath
}

func quickRetries(t *testing.T) {
	old, bound := uninstallBackoff, installOpCommandBound
	uninstallBackoff = time.Millisecond
	t.Cleanup(func() { uninstallBackoff, installOpCommandBound = old, bound })
}

func TestUninstallOpRemoves(t *testing.T) {
	for _, engine := range allEngines {
		t.Run(engine, func(t *testing.T) {
			f := newOpFix(t)
			models := map[string]string{"ollama": f.models, "llamacpp": f.dir("llamacpp") + "-models",
				"lmstudio": f.home + "/.lmstudio/models", "omlx": f.home + "/.omlx/models"}[engine]
			f.installed(engine)
			if err := fixtureWrite(models+"/m", "model"); err != nil {
				t.Fatal("model fixture")
			}
			bin := f.engineBin(engine)
			var order []string
			installOpPoint = func(p string) {
				order = append(order, p+" "+f.phase(engine)+" "+f.intent(engine)+" "+map[bool]string{true: "present", false: "gone"}[exists(bin)])
			}
			// A cancel after the record is saved is not honoured.
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			observe := installOpPoint
			installOpPoint = func(p string) {
				observe(p)
				if p == "effects" {
					cancel()
				}
			}
			if err := f.run(ctx, "uninstall", engine); err != nil {
				t.Fatalf("Q1 %s", plain(err))
			}
			want := "off finished off present,effects effects off present,removed effects off gone,flushed effects off gone"
			if got := strings.Join(order, ","); got != want {
				t.Fatalf("Q2 order: %s", strings.ReplaceAll(got, "finished", "done"))
			}
			if f.phase(engine) != "finished" || exists(bin) || exists(installMarkerPath(f.dir(engine))) || content(models+"/m") != "model" {
				t.Fatal("Q3 wrong result")
			}
		})
	}
}

func TestUninstallOpRefusalsChangeNothing(t *testing.T) {
	cases := map[string]struct {
		engine  string
		arrange func(f *opFix)
	}{
		"no-marker-command": {"lmstudio", func(f *opFix) { clearInstallMarker(f.dir("lmstudio")) }},
		"no-marker-archive": {"llamacpp", func(f *opFix) { clearInstallMarker(f.dir("llamacpp")) }},
		"outside": {"ollama", func(f *opFix) {
			if err := fixtureWrite(f.home+"/Applications/ollama", "users"); err != nil {
				f.t.Fatal("fixture")
			}
		}},
		"unidentified": {"ollama", func(f *opFix) { f.listen("ollama", 404) }},
		"external":     {"ollama", func(f *opFix) { f.listen("ollama", 200) }},
		"no-uninstall": {"ollama", func(f *opFix) {
			st, err := f.e.state("ollama")
			if err != nil {
				f.t.Fatal("state")
			}
			st.plat.Uninstall = nil
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newOpFix(t)
			f.installed(c.engine)
			c.arrange(f)
			before := snapshot(f.base)
			if err := f.uninstall(c.engine); err == nil {
				t.Fatal("R1 not refused")
			}
			if snapshot(f.base) != before || f.intent(c.engine) != "on" || f.phase(c.engine) != "finished" {
				t.Fatal("R2 a refusal changed something")
			}
		})
	}
}

func TestUninstallOpBeforeEffects(t *testing.T) {
	t.Run("intent-not-saved", func(t *testing.T) {
		f := newOpFix(t)
		f.installed("ollama")
		store := f.base + "/engine-state.json"
		if os.Remove(store) != nil || os.Mkdir(store, 0o700) != nil {
			t.Fatal("fixture")
		}
		reached := false
		installOpPoint = func(string) { reached = true }
		if err := f.uninstall("ollama"); err == nil || reached {
			t.Fatalf("S1 %s", plain(err))
		}
		if f.phase("ollama") != "finished" || f.engineBin("ollama") == "" {
			t.Fatal("S2 something changed")
		}
	})
	t.Run("stop-fails", func(t *testing.T) {
		f := newOpFix(t)
		f.installed("ollama")
		st, err := f.e.state("ollama")
		if err != nil {
			t.Fatal("state")
		}
		st.mu.Lock()
		st.running = true
		st.mu.Unlock()
		err = f.uninstall("ollama")
		if err == nil || !strings.Contains(err.Error(), "cannot uninstall") {
			t.Fatalf("S3 %s", plain(err))
		}
		if f.intent("ollama") != "off" || f.phase("ollama") != "finished" || f.engineBin("ollama") == "" {
			t.Fatal("S4 wrong state after a failed stop")
		}
	})
}

func TestUninstallOpNotEverythingRemoved(t *testing.T) {
	quickRetries(t)
	t.Run("remnant", func(t *testing.T) {
		f := newOpFix(t)
		f.set("stuck")
		f.installed("ollama")
		model := f.keepModel()
		if err := f.uninstall("ollama"); err == nil {
			t.Fatal("T1 a remnant was accepted")
		}
		if f.phase("ollama") != "effects" || f.intent("ollama") != "off" || !model() || !exists(installMarkerPath(f.dir("ollama"))) {
			t.Fatal("T2 wrong state")
		}
		if err := f.uninstall("ollama"); !errors.Is(err, enginecoord.ErrUnfinished) {
			t.Fatalf("T3 %s", plain(err))
		}
		f.earlierBoot("ollama")
		writable(f.dir("ollama"))
		if err := f.uninstall("ollama"); err != nil || f.phase("ollama") != "finished" || !model() {
			t.Fatalf("T4 %s", plain(err))
		}
	})
	t.Run("command-fails", func(t *testing.T) {
		f := newOpFix(t)
		f.installed("ollama")
		f.set("fail-uninstall-ollama")
		if err := f.uninstall("ollama"); err == nil || f.phase("ollama") != "effects" {
			t.Fatalf("T5 %s", plain(err))
		}
	})
	t.Run("command-hangs", func(t *testing.T) {
		f := newOpFix(t)
		f.installed("ollama")
		f.set("hang-uninstall")
		bound := installOpCommandBound
		t.Cleanup(func() { installOpCommandBound = bound })
		// Long enough for the re-executed test binary to start. Each of the
		// uninstall attempts waits it out.
		installOpCommandBound = time.Second
		if err := f.uninstall("ollama"); err == nil || f.phase("ollama") != "effects" {
			t.Fatalf("T6 %s", plain(err))
		}
		if !f.flag("started") {
			t.Fatal("T6b the command did not reach its hang")
		}
	})
	t.Run("finish", func(t *testing.T) {
		f := newOpFix(t)
		f.installed("ollama")
		at("flushed", func() { f.tamper("ollama") })
		if err := f.uninstall("ollama"); !errors.Is(err, enginecoord.ErrUncertain) {
			t.Fatalf("T7 %s", plain(err))
		}
	})
	t.Run("flush", func(t *testing.T) {
		f := newOpFix(t)
		f.installed("ollama")
		at("removed", func() { _ = os.Chmod(f.dir("ollama"), 0o300) })
		if err := f.uninstall("ollama"); err == nil || f.phase("ollama") != "effects" {
			t.Fatalf("T8 %s", plain(err))
		}
	})
}

func TestUninstallOpNotDetected(t *testing.T) {
	t.Run("nothing", func(t *testing.T) {
		f := newOpFix(t)
		if err := f.uninstall("ollama"); err != nil || f.intent("ollama") != "off" || f.phase("ollama") != "none" {
			t.Fatalf("U1 %s", plain(err))
		}
	})
	t.Run("claimed", func(t *testing.T) {
		f := newOpFix(t)
		f.installed("llamacpp")
		if os.Remove(f.dir("llamacpp")+"/llama-server") != nil {
			t.Fatal("fixture")
		}
		f.holdClaim("llamacpp")
		installOpPoint = func(p string) {
			if p == "effects" {
				f.set("effects")
			}
		}
		if err := f.uninstall("llamacpp"); err != nil || !f.flag("effects") || exists(f.dir("llamacpp")) || f.phase("llamacpp") != "finished" {
			t.Fatalf("U2 %s", plain(err))
		}
	})
}
