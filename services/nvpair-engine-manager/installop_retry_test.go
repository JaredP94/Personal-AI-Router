// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"nvpair-shared/enginecoord"
)

const otherBoot = `"boot":"11111111-2222-3333-4444-555555555555"`

// earlierBoot rewrites the saved record as if an earlier boot had written it.
func (f *opFix) earlierBoot(engine string) {
	p := f.base + "/engine-operation-" + engine + ".json"
	data := regexp.MustCompile(`"boot":"[0-9a-f-]{36}"`).ReplaceAllString(content(p), otherBoot)
	if !strings.Contains(data, otherBoot) || os.WriteFile(p, []byte(data), 0o600) != nil {
		f.t.Fatal("no record to age")
	}
}

// unfinished saves the record an operation leaves when it stops after Effects.
func (f *opFix) unfinished(engine string) {
	held := f.lock(engine)
	defer held.Close()
	op, err := held.Begin(enginecoord.Install)
	if err != nil {
		f.t.Fatalf("begin: %s", plain(err))
	}
	if err := op.Effects(); err != nil {
		f.t.Fatalf("effects: %s", plain(err))
	}
}

// half leaves a half installation that detection and the marker both accept.
func (f *opFix) half(engine string) (junk string) {
	bin := map[string]string{"ollama": f.dir("ollama") + "/Ollama.app/bin/ollama", "llamacpp": f.dir("llamacpp") + "/llama-server"}[engine]
	junk = f.dir("ollama") + "/Ollama.app/junk"
	if engine == "llamacpp" {
		junk = f.base + "/" + archiveStagePrefix + "junk"
	}
	for _, p := range []string{bin, junk + "/x"} {
		if err := fixtureWrite(p, "half"); err != nil {
			f.t.Fatal("fixture")
		}
	}
	creates, identity := "", ""
	if engine == "llamacpp" {
		creates, identity = f.dir(engine), fileIdentity(f.dir(engine))
	}
	if err := writeInstallMarker(f.dir(engine), engine, creates, identity); err != nil {
		f.t.Fatal("marker fixture")
	}
	f.unfinished(engine)
	return junk
}

func (f *opFix) listen(engine string, status int) {
	l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(f.ports[engine]))
	if err != nil {
		f.t.Fatal("cannot listen")
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })}
	go func() { _ = srv.Serve(l) }()
	f.t.Cleanup(func() { _ = srv.Close() })
}

var wholeBins = map[string]struct{ path, data string }{
	"ollama":   {"/Ollama.app/bin/ollama", "whole ollama"},
	"llamacpp": {"/llama-server", "new server"},
}

func TestInstallOpRetry(t *testing.T) {
	for engine, bin := range wholeBins {
		t.Run(engine, func(t *testing.T) {
			f := newOpFix(t)
			model := f.keepModel()
			junk := f.half(engine)
			sameBoot := snapshot(f.base)
			for _, op := range []string{"install", "uninstall"} {
				if err := f.run(t.Context(), op, engine); !errors.Is(err, enginecoord.ErrUnfinished) {
					t.Fatalf("M1 same boot: %s", plain(err))
				}
			}
			if snapshot(f.base) != sameBoot {
				t.Fatal("M2 a refused operation changed something")
			}
			f.earlierBoot(engine)
			atDownload, atPoint := false, map[string]bool{}
			f.serve = func(http.ResponseWriter, string) bool { atDownload = exists(junk); return false }
			installOpPoint = func(p string) { atPoint[p] = exists(junk) }
			if err := f.install(engine); err != nil {
				t.Fatalf("M3 %s", plain(err))
			}
			if !strings.Contains(f.seen(), "download-"+engine) || content(f.dir(engine)+bin.path) != bin.data {
				t.Fatal("M4 the half install was accepted")
			}
			if !atDownload || !atPoint["downloaded"] || !atPoint["effects"] {
				t.Fatal("M5 leftovers were removed before the record was saved")
			}
			if exists(junk) || f.phase(engine) != "finished" || !model() {
				t.Fatal("M6 leftovers, record or model wrong")
			}
		})
	}
}

func TestInstallOpRetryUninstall(t *testing.T) {
	for engine := range wholeBins {
		t.Run(engine, func(t *testing.T) {
			f := newOpFix(t)
			model := f.keepModel()
			junk := f.half(engine)
			f.earlierBoot(engine)
			if err := f.uninstall(engine); err != nil {
				t.Fatalf("N1 %s", plain(err))
			}
			if exists(junk) || exists(f.dir(engine)+wholeBins[engine].path) || exists(installMarkerPath(f.dir(engine))) {
				t.Fatal("N2 files left")
			}
			if f.phase(engine) != "finished" || f.intent(engine) != "off" || !model() {
				t.Fatal("N3 record, intent or model wrong")
			}
			if strings.Contains(f.seen(), "uninstallcmd-") {
				t.Fatal("N4 a command from the half install ran")
			}
		})
	}
}

func TestInstallOpRetryLeavesOutsideCopy(t *testing.T) {
	for _, op := range []string{"install", "uninstall"} {
		t.Run(op, func(t *testing.T) {
			f := newOpFix(t)
			model := f.keepModel()
			junk := f.half("ollama")
			f.earlierBoot("ollama")
			apps := f.home + "/Applications"
			if err := fixtureWrite(apps+"/ollama", "users"); err != nil {
				t.Fatal("fixture")
			}
			before := snapshot(f.home)
			if err := f.run(t.Context(), op, "ollama"); err != nil {
				t.Fatalf("O1 %s", plain(err))
			}
			if snapshot(f.home) != before {
				t.Fatal("O2 the outside copy changed")
			}
			if exists(junk) || f.phase("ollama") != "finished" || !model() || strings.Contains(f.seen(), "download-") {
				t.Fatal("O3 wrong result")
			}
			if op == "install" && !strings.Contains(f.seen(), "already-installed-ollama record=finished") {
				t.Fatal("O4 not reported installed after the record finished")
			}
		})
	}
}

func TestInstallOpRetryRefusals(t *testing.T) {
	for _, status := range []int{200, 404} {
		for _, op := range []string{"install", "uninstall"} {
			t.Run(op+strconv.Itoa(status), func(t *testing.T) {
				f := newOpFix(t)
				f.half("ollama")
				f.earlierBoot("ollama")
				before := snapshot(f.base)
				f.listen("ollama", status)
				if err := f.run(t.Context(), op, "ollama"); err == nil {
					t.Fatal("P1 an occupied port was accepted")
				}
				if snapshot(f.base) != before {
					t.Fatal("P2 a refusal changed something")
				}
			})
		}
	}
	t.Run("download", func(t *testing.T) {
		f := newOpFix(t)
		f.half("ollama")
		f.earlierBoot("ollama")
		before := snapshot(f.base)
		f.serve = func(w http.ResponseWriter, _ string) bool { w.WriteHeader(500); return true }
		err := f.install("ollama")
		if err == nil || snapshot(f.base) != before {
			t.Fatalf("P3 %s", plain(err))
		}
	})
	for _, engine := range []string{"lmstudio", "omlx"} {
		t.Run(engine, func(t *testing.T) {
			f := newOpFix(t)
			f.unfinished(engine)
			f.earlierBoot(engine)
			for _, op := range []string{"install", "uninstall"} {
				if err := f.run(t.Context(), op, engine); !errors.Is(err, enginecoord.ErrUnfinished) {
					t.Fatalf("P4 %s", plain(err))
				}
			}
		})
	}
}
