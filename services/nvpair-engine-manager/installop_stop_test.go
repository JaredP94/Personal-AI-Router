// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"os"
	"strings"
	"testing"

	"nvpair-shared/enginecoord"
)

func TestInstallOpStopDamagedIntent(t *testing.T) {
	const file = "engine-state.json"
	for _, how := range []string{"unreadable", "marker"} {
		stop := func(t *testing.T, f *opFix, engine string) error {
			t.Helper()
			f.want(engine, "on")
			f.damageSave(file, how)
			before := f.saved()
			err := f.e.stopOp(engine)
			want := errInvalidDesiredIntent
			if how == "marker" {
				want = enginecoord.ErrUncertain
			}
			if !errors.Is(err, want) || errors.Is(err, errCommandStillRunning) || f.saved() != before {
				t.Fatalf("S1 %s", plain(err))
			}
			f.free(engine)
			return err
		}
		t.Run(how+"-own", func(t *testing.T) {
			f := newLifeFix(t)
			f.started("ollama")
			stop(t, f, "ollama")
			awaitOp(t, "the engine to end", func() bool { return !f.serving("ollama") })
		})
		t.Run(how+"-command", func(t *testing.T) {
			f := newLifeFix(t)
			f.started("lmstudio")
			stop(t, f, "lmstudio")
			if f.serving("lmstudio") || !strings.Contains(f.seen(), "stopcmd-lmstudio") {
				t.Fatalf("S2 %s", f.seen())
			}
		})
		for _, engine := range []string{"ollama", "lmstudio"} {
			t.Run(how+"-adopted-"+engine, func(t *testing.T) {
				f := newLifeFix(t)
				f.external(engine)
				stop(t, f, engine)
				if !f.serving(engine) || strings.Contains(f.seen(), "signal-") || strings.Contains(f.seen(), "stopcmd-") {
					t.Fatalf("S3 %s", f.seen())
				}
				// Blocked too: both faults are answered.
				f.block(engine, "this-boot")
				err := f.e.stopOp(engine)
				damaged := errors.Is(err, errInvalidDesiredIntent) || errors.Is(err, enginecoord.ErrUncertain)
				if !errors.Is(err, enginecoord.ErrUnfinished) || !damaged || !f.serving(engine) {
					t.Fatalf("S9 %s", plain(err))
				}
			})
			t.Run(how+"-blocked-"+engine, func(t *testing.T) {
				f := newLifeFix(t)
				f.started(engine)
				f.block(engine, "this-boot")
				if err := stop(t, f, engine); !errors.Is(err, enginecoord.ErrUnfinished) {
					t.Fatalf("S10 the block reason was lost: %s", plain(err))
				}
				if engine == "ollama" {
					awaitOp(t, "the engine to end", func() bool { return !f.serving(engine) })
				} else if !f.serving(engine) {
					t.Fatal("S4 a blocked command engine was stopped")
				}
				if strings.Contains(f.seen(), "stopcmd-") {
					t.Fatalf("S5 %s", f.seen())
				}
			})
		}
		t.Run(how+"-foreign", func(t *testing.T) {
			f := newLifeFix(t)
			f.ready("ollama")
			f.listen("ollama", 200)
			stop(t, f, "ollama")
			if !f.serving("ollama") || strings.Contains(f.seen(), "signal-") {
				t.Fatalf("S6 %s", f.seen())
			}
		})
	}
	t.Run("stop-fails-too", func(t *testing.T) {
		f := newLifeFix(t)
		f.set("quick-stop")
		f.writeManifests()
		f.load()
		f.started("lmstudio")
		f.damageSave(file, "unreadable")
		f.set("stopfail")
		err := f.e.stopOp("lmstudio")
		if !errors.Is(err, errInvalidDesiredIntent) || !errors.Is(err, errCommandStillRunning) {
			t.Fatalf("S7 %s", plain(err))
		}
		f.free("lmstudio")
	})
	t.Run("readable-store", func(t *testing.T) {
		for _, engine := range []string{"ollama", "lmstudio"} {
			f := newLifeFix(t)
			f.started(engine)
			f.want(engine, "on")
			before := f.saved()
			if os.Chmod(f.base, 0o500) != nil {
				t.Fatal("fixture")
			}
			t.Cleanup(func() { _ = os.Chmod(f.base, 0o700) })
			err := f.e.stopOp(engine)
			if os.Chmod(f.base, 0o700) != nil {
				t.Fatal("fixture")
			}
			if err == nil || !f.serving(engine) || f.ran() || strings.Contains(f.seen(), "signal-") || f.saved() != before {
				t.Fatalf("S8 %s %s", f.seen(), plain(err))
			}
			f.free(engine)
		}
	})
}
