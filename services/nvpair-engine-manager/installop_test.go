// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"

	"nvpair-shared/enginecoord"
)

func TestInstallOpCompletes(t *testing.T) {
	for _, engine := range allEngines {
		t.Run(engine, func(t *testing.T) {
			f := newOpFix(t)
			if err := f.install(engine); err != nil {
				t.Fatalf("A1 install failed: %s", plain(err))
			}
			if got := f.phase(engine); got != "finished" {
				t.Fatalf("A2 record is %s", got)
			}
			if ok, _ := f.e.Detect(engine); !ok {
				t.Fatal("A3 not detected")
			}
			if !exists(installMarkerPath(f.dir(engine))) {
				t.Fatal("A4 no marker")
			}
			seen := f.seen()
			if !strings.Contains(seen, "download-"+engine+" record=none intent=unknown dir=false") {
				t.Fatal("A5 the download did not run before every change")
			}
			if engine != "llamacpp" && !(engine == "omlx" && !strings.Contains(seen, "installcmd-omlx")) &&
				!strings.Contains(seen, "installcmd-"+engine+" record=effects") {
				t.Fatal("A6 the child ran without a saved record")
			}
			if !strings.Contains(seen, "done-"+engine+" record=finished") {
				t.Fatal("A7 done was not sent after the record finished")
			}
		})
	}
}

func TestInstallOpAsksTheRecordFirst(t *testing.T) {
	f := newOpFix(t)
	f.set("fail-lmstudio")
	if err := f.install("lmstudio"); err == nil {
		t.Fatal("B1 a failed vendor command succeeded")
	}
	if ok, _ := f.e.Detect("lmstudio"); !ok {
		t.Fatal("B2 fixture should be detected after the half install")
	}
	before := f.seen()
	err := f.install("lmstudio")
	if !errors.Is(err, enginecoord.ErrUnfinished) {
		t.Fatalf("B3 want unfinished, got %s", plain(err))
	}
	if after := f.seen(); after != before {
		t.Fatal("B4 a refused install did something")
	}
	if err := f.install("ollama"); err != nil || f.phase("ollama") != "finished" {
		t.Fatalf("B5 another engine did not install: %s", plain(err))
	}
}

func TestInstallOpWithoutRetryKeepsOutcomes(t *testing.T) {
	t.Run("already-installed", func(t *testing.T) {
		f := newOpFix(t)
		if err := fixtureWrite(f.home+"/Applications/ollama", "users"); err != nil {
			t.Fatal("fixture")
		}
		if err := f.install("ollama"); err != nil {
			t.Fatalf("C1 %s", plain(err))
		}
		if !strings.Contains(f.seen(), "already-installed-ollama record=none") || strings.Contains(f.seen(), "download-") || exists(f.dir("ollama")) {
			t.Fatal("C2 wrong already installed outcome")
		}
	})
	listen := func(t *testing.T, f *opFix, engine string) {
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(f.ports[engine]))
		if err != nil {
			t.Fatal("cannot listen")
		}
		srv := &http.Server{Handler: http.NotFoundHandler()}
		go func() { _ = srv.Serve(l) }()
		t.Cleanup(func() { _ = srv.Close() })
	}
	for _, engine := range []string{"ollama", "llamacpp"} {
		t.Run("occupied-"+engine, func(t *testing.T) {
			f := newOpFix(t)
			listen(t, f, engine)
			if err := f.install(engine); err == nil {
				t.Fatal("C3 installed over an occupied port")
			}
			if f.phase(engine) != "none" || exists(f.dir(engine)) || strings.Contains(f.seen(), "download-") {
				t.Fatal("C4 a refusal changed something")
			}
		})
	}
	t.Run("llamacpp-unclaimed", func(t *testing.T) {
		f := newOpFix(t)
		if err := fixtureWrite(f.dir("llamacpp")+"/llama-server", "users"); err != nil {
			t.Fatal("fixture")
		}
		if err := f.install("llamacpp"); err == nil || f.phase("llamacpp") != "none" || strings.Contains(f.seen(), "download-") {
			t.Fatalf("C5 an unclaimed install was not refused: %s", plain(err))
		}
	})
	t.Run("llamacpp-same", func(t *testing.T) {
		f := newOpFix(t)
		if err := f.install("llamacpp"); err != nil {
			t.Fatalf("C6 %s", plain(err))
		}
		_ = os.Remove(f.ctl + "/seen")
		if err := f.install("llamacpp"); err != nil {
			t.Fatalf("C7 %s", plain(err))
		}
		if !strings.Contains(f.seen(), "already-installed-llamacpp") || strings.Contains(f.seen(), "download-") {
			t.Fatal("C8 the same version was downloaded again")
		}
	})
	t.Run("admin", func(t *testing.T) {
		f := newOpFix(t)
		st, err := f.e.state("ollama")
		if err != nil {
			t.Fatal("state")
		}
		inst := *st.plat.Install
		inst.Mode = "admin"
		st.plat.Install = &inst
		if err := f.install("ollama"); err == nil || f.phase("ollama") != "none" || exists(f.dir("ollama")) || strings.Contains(f.seen(), "download-") {
			t.Fatal("C9 an admin install was not refused")
		}
	})
	t.Run("unknown-engine", func(t *testing.T) {
		if _, err := engineResource("other"); err == nil {
			t.Fatal("C10 an unknown engine has a resource")
		}
	})
}

func TestInstallOpStopsBeforeEffects(t *testing.T) {
	for _, engine := range allEngines {
		t.Run("download-"+engine, func(t *testing.T) {
			f := newOpFix(t)
			f.serve = func(w http.ResponseWriter, _ string) bool { w.WriteHeader(500); return true }
			if err := f.install(engine); err == nil {
				t.Fatal("D1 a failed download succeeded")
			}
			if f.phase(engine) != "none" || exists(f.dir(engine)) {
				t.Fatal("D2 a failed download left a change")
			}
		})
		t.Run("cancel-"+engine, func(t *testing.T) {
			f := newOpFix(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			installOpPoint = func(point string) {
				if point == "downloaded" {
					cancel()
				}
			}
			t.Cleanup(func() { installOpPoint = func(string) {} })
			err := f.run(ctx, "install", engine)
			if !errors.Is(err, context.Canceled) || f.phase(engine) != "none" || exists(f.dir(engine)) {
				t.Fatalf("D3 cancel before effects: %s %s", f.phase(engine), plain(err))
			}
		})
	}
}
