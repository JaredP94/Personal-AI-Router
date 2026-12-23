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

// The engine files live apart from the record here, so that only the listing fails.
func TestInstallOpUnlistableBase(t *testing.T) {
	for _, op := range []string{"install", "uninstall"} {
		t.Run(op, func(t *testing.T) {
			f := newOpFix(t)
			f.attempt(op, true, "llamacpp")
			records, engines := f.base, f.root+"/engines"
			if os.Mkdir(engines, 0o700) != nil {
				t.Fatal("fixture")
			}
			for _, name := range []string{"llamacpp", archiveStagePrefix + "junk"} {
				if os.Rename(records+"/"+name, engines+"/"+name) != nil {
					t.Fatal("fixture")
				}
			}
			f.base = engines
			f.load()
			f.base = records
			// Already OFF, so that saving it again does not need to list the folder.
			if err := writeDesiredIntent(engines, "llamacpp", false); err != nil {
				t.Fatalf("fixture intent: %s", plain(err))
			}
			before := snapshot(engines) + snapshot(records)
			if os.Chmod(engines, 0o300) != nil {
				t.Fatal("fixture")
			}
			t.Cleanup(func() { _ = os.Chmod(engines, 0o700) })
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
