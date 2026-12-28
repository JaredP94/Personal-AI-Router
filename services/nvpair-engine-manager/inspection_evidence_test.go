// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	settings "nvpair-shared/enginesettings"
)

func TestInspectionEvidenceVendorFallback(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal("fixture base")
	}
	root := filepath.Join(base, "managed")
	first, second := filepath.Join(base, "first", "ollama"), filepath.Join(base, "second", "ollama")
	managed := filepath.Join("{install_dir}", "ollama")
	plat := &Platform{Detect: []string{managed, first, second}, Runtime: Runtime{Bin: managed}}
	inspect := func() inspectionEntry {
		return inspectInstallation(context.Background(), inspectionEntry{Engine: "ollama"}, plat, root, false, false, "", runtime.GOOS)
	}
	if row := inspect(); row.Reason != "absent" {
		t.Errorf("all missing: got %s", row.Reason)
	}
	inspectionWrite(t, second, "synthetic vendor binary", 0700)
	if row := inspect(); row.State != "external" || row.Reason != "not-owned" {
		t.Errorf("ordered fallback: got %s/%s", row.State, row.Reason)
	}
	inspectionWrite(t, filepath.Join(root, "ollama"), "synthetic managed binary", 0700)
	if row := inspect(); row.State != "unknown" || row.Reason != "no-proof" {
		t.Errorf("managed precedence: got %s/%s", row.State, row.Reason)
	}
}

func TestInspectionEvidenceArchive(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("fixture needs directory identity")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal("fixture path")
	}
	root := filepath.Join(base, "llamacpp")
	marker := filepath.Join(root, installMarkerName)
	const digest = "870ef967970fa18bbd31460bc5f7929bbb5f091359d8dc0f58e20133aa4b5fcd"
	plat := &Platform{
		Runtime: Runtime{Bin: filepath.Join("{install_dir}", "llama-server")},
		Install: &Install{Fetch: &Fetch{SHA256: digest}, Archive: &ArchiveInstall{
			Required: []string{"llama-server", "lib.dylib", "versioned.dylib"}, Codesign: "llama-server",
		}},
	}
	sentinel := filepath.Join(root, "unexpected-execution")
	inspectionWrite(t, filepath.Join(root, "llama-server"), "#!/bin/sh\ntouch '"+sentinel+"'\n", 0700)
	inspectionWrite(t, filepath.Join(root, "versioned.dylib"), "synthetic library", 0600)
	if err := os.Symlink("versioned.dylib", filepath.Join(root, "lib.dylib")); err != nil {
		t.Fatal("fixture link")
	}
	inspectionWrite(t, marker, "", 0600)
	writeMarker := func(hash, id string) {
		inspectionWrite(t, marker, fmt.Sprintf(`{"engine":"llamacpp","installed_at":"2026-01-01T00:00:00Z","creates":%q,"identity":%q,"artifact_sha256":%q}`, root, id, hash), 0600)
	}
	inspect := func() inspectionEntry {
		return inspectInstallation(context.Background(), inspectionEntry{Engine: "llamacpp", BundleVersion: "b99"}, plat, root, false, false, "", runtime.GOOS)
	}
	writeMarker(digest, fileIdentity(root))
	if row := inspect(); row.State != "blocked" || row.Reason != "archive-verification-required" || row.InstalledVersion != "b12171" || row.BundleVersion != "b99" {
		t.Errorf("archive got %s/%s", row.State, row.Reason)
	}
	// Neither a matching current fetch nor a bundled label may create history.
	newDigest := strings.Repeat("b", 64)
	plat.Install.Fetch.SHA256 = newDigest
	writeMarker(newDigest, fileIdentity(root))
	if row := inspect(); row.Reason != "unmapped" || row.InstalledVersion != "" {
		t.Error("current fetch manufactured unreviewed history")
	}
	writeMarker(digest, fileIdentity(root))
	if row := inspect(); row.Reason != "archive-verification-required" || row.InstalledVersion != "b12171" {
		t.Error("reviewed history depended on current fetch")
	}
	writeMarker(digest, "different")
	if row := inspect(); row.Reason != "ownership-changed" {
		t.Error("changed archive root identity")
	}
	if err := os.Remove(filepath.Join(root, "lib.dylib")); err != nil {
		t.Fatal("fixture layout")
	}
	writeMarker(digest, fileIdentity(root))
	if row := inspect(); row.Reason != "unsafe" {
		t.Error("incomplete archive layout")
	}
	if err := os.Mkdir(filepath.Join(base, ".engine-stage-synthetic"), 0700); err != nil {
		t.Fatal("fixture stage")
	}
	if row := inspect(); row.Reason != "recovery-pending" {
		t.Error("archive staging not blocked")
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Error("archive executed")
	}
}

func TestInspectionEvidenceLabels(t *testing.T) {
	for name, want := range map[string]string{"ollama": "v0.40.15", "llamacpp": "b12171", "omlx": "v0.8.4"} {
		raw, err := bundledManifests.ReadFile("manifests/" + name + ".json")
		if err != nil || inspectionLabel(name) != want {
			t.Fatal("reviewed descriptor missing")
		}
		pin := inspectionDescriptors[name]
		lf := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
		crlf := bytes.ReplaceAll(lf, []byte("\n"), []byte("\r\n"))
		if pin.labelForDescriptor(crlf) != want {
			t.Fatal("line endings changed descriptor identity")
		}
		if pin.labelForDescriptor(append(lf, ' ')) != "" {
			t.Fatal("unreviewed descriptor acquired a label")
		}
	}
}

func TestInspectionEvidenceObservedFiles(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal("fixture path")
	}
	root := filepath.Join(base, "managed")
	external := filepath.Join(base, "vendor", "ollama")
	inspectionWrite(t, external, "synthetic vendor executable", 0600)
	managed := filepath.Join("{install_dir}", "ollama")
	plat := &Platform{Detect: []string{external, managed}, Runtime: Runtime{Bin: managed}}
	row := inspectInstallation(context.Background(), inspectionEntry{Engine: "ollama"}, plat, root, false, false, "", runtime.GOOS)
	if row.State != "external" || row.Reason != "not-owned" {
		t.Fatal("an observed external candidate was not reported")
	}
	marker := filepath.Join(root, installMarkerName)
	inspectionWrite(t, marker, `{"engine":"ollama","installed_at":"2026-01-01T00:00:00Z"}`, 0600)
	walk := inspectionWalk{ctx: context.Background()}
	defer walk.close()
	parent, name, err := walk.parent(root)
	if err != nil {
		t.Fatal("fixture parent")
	}
	dir, _, err := walk.directory(parent, name)
	if err != nil {
		t.Fatal("fixture root")
	}
	if _, valid, err := walk.marker(dir); err != nil || !valid {
		t.Fatal("fixture marker")
	}
	if err := os.Rename(marker, filepath.Join(root, "previous")); err != nil {
		t.Fatal("fixture rename")
	}
	inspectionWrite(t, marker, `{"engine":"ollama","installed_at":"2026-01-01T00:00:00Z"}`, 0600)
	if walk.stable() {
		t.Fatal("replaced marker recognized as same sample")
	}
}

func TestInspectionEvidenceRegistryOverride(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux managed path fixture")
	}
	base := t.TempDir()
	inspectionWrite(t, filepath.Join(base, "ollama", "bin", "ollama"), "synthetic", 0700)
	path := filepath.Join(t.TempDir(), "ollama.json")
	for _, tc := range []struct{ override, reason string }{
		{`"runtime":{"port":23456}`, "no-proof"},
		{`"install":{"fetch":{"url":"https://example.invalid/synthetic"}}`, "override"},
	} {
		inspectionWrite(t, path, fmt.Sprintf(`{"engine":"ollama","platforms":{"linux/%s":{%s}}}`, runtime.GOARCH, tc.override), 0600)
		e := NewExecutor(buildRegistry(filepath.Dir(path)), nil, nil, base)
		if tc.reason == "no-proof" {
			if st, err := e.state("ollama"); err != nil || st.port != 23456 {
				t.Fatal("port override not applied by registry")
			}
		}
		if row := e.inspectEngine(context.Background(), "ollama", false); row.Reason != tc.reason || row.BundleVersion != "v0.40.15" {
			t.Errorf("effective registry got %s/%s; want reason %s", row.State, row.Reason, tc.reason)
		}
	}
}

func TestInspectionEvidencePersistedLaunchSettings(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux managed path fixture")
	}
	for _, tc := range []struct{ name, launch, reason string }{
		{"port only", "", "no-proof"},
		{"custom environment", `FIXTURE_MODE="custom"`, "override"},
		{"custom arguments", "--custom-argument", "override"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, overrides := privateDir(t), privateDir(t)
			inspectionWrite(t, filepath.Join(base, "ollama", "bin", "ollama"), "synthetic", 0700)
			deny := &inspectionDenyTransport{}
			newExecutor := func() *Executor {
				e := NewExecutor(buildRegistry(overrides), NewReporter(nil), nil, base)
				e.overrideDir = overrides
				e.client = &http.Client{Transport: deny}
				return e
			}
			e := newExecutor()
			old, err := e.LaunchSettings("ollama")
			if err != nil || old.Running || !old.Editable {
				t.Fatal("expected stopped engine with default launch settings")
			}
			const port = 23456
			st, err := e.state("ollama")
			if err != nil {
				t.Fatal("missing fixture engine")
			}
			shipped, err := launchForState(st, port)
			if err != nil {
				t.Fatal("could not resolve shipped launch")
			}
			ctx := context.Background()
			applied, err := e.ConfigureLaunch(ctx, settings.Configure{
				Engine: "ollama", Resume: false,
				Settings: settings.Config{ServerPort: port, ProxyPort: 23457, LaunchText: strings.TrimSpace(old.LaunchText + " " + tc.launch)},
			}, func(context.Context, bool) error { return nil }, allowAdmit, allowSettle) // no proxy rebind
			if err != nil || applied.Running || applied.ServerPort != port {
				t.Fatal("could not save stopped fixture settings")
			}
			for _, phase := range []struct {
				name string
				exec *Executor
			}{{"live", e}, {"reloaded", newExecutor()}} {
				st, err := phase.exec.state("ollama")
				if err != nil || st.running || st.port != port || st.plat.Runtime.LaunchArgs == nil || st.plat.Runtime.LaunchEnv == nil {
					t.Fatalf("%s: expected stopped fixture with persisted port and launch arrays", phase.name)
				}
				launch, err := launchForState(st, port)
				if err != nil || reflect.DeepEqual(shipped, launch) != (tc.launch == "") {
					t.Errorf("%s: resolved command equivalence disagrees with fixture", phase.name)
				}
				if row := phase.exec.inspectEngine(ctx, "ollama", false); row.Reason != tc.reason {
					t.Errorf("%s: got reason %s, want %s", phase.name, row.Reason, tc.reason)
				}
			}
			if deny.attempts.Load() != 0 {
				t.Fatal("fixture attempted HTTP")
			}
		})
	}
}

func TestInspectionEvidenceEmptyArgumentsCanChangeLaunch(t *testing.T) {
	for _, tc := range []struct {
		name string
		rt   Runtime
		want bool
	}{
		{"retains shipped arguments", Runtime{Args: []string{"serve"}, EditableLaunch: &EditableLaunch{FixedArgs: []string{"serve"}}}, true},
		{"removes shipped arguments", Runtime{Args: []string{"serve", "--additional"}, EditableLaunch: &EditableLaunch{FixedArgs: []string{"serve"}}}, false},
		{"turns a template into a literal", Runtime{Args: []string{"{port}"}, EditableLaunch: &EditableLaunch{FixedArgs: []string{"{port}"}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expected := Platform{Runtime: tc.rt}
			actual := expected
			actual.Runtime.LaunchArgs = &[]string{}
			shipped := Manifest{Platforms: map[string]Platform{"fixture": expected}}
			effective := Manifest{Platforms: map[string]Platform{"fixture": actual}}
			if inspectionManifestMatches(&shipped, &effective) != tc.want {
				t.Fatal("incorrect decision for an empty literal argument override")
			}
		})
	}
}

func TestInspectionEvidenceLlamaDefaultLaunch(t *testing.T) {
	shipped, _ := buildRegistry("").Get("llamacpp")
	platform, ok := shipped.PlatformFor("darwin", "arm64")
	if !ok {
		t.Fatal("missing shipped llama.cpp descriptor")
	}
	actual := *platform
	actual.Runtime.LaunchArgs, actual.Runtime.LaunchEnv = &[]string{}, &[]string{}
	vars := map[string]string{"install_dir": t.TempDir(), "host": "127.0.0.1", "port": "23456"}
	baseline, baseErr := resolveProcessLaunch(platform.Runtime, "synthetic", vars)
	persisted, err := resolveProcessLaunch(actual.Runtime, "synthetic", vars)
	if baseErr != nil || err != nil || !reflect.DeepEqual(baseline, persisted) || !inspectionPlatformMatches(*platform, actual) {
		t.Fatal("empty launch settings should preserve shipped llama.cpp arguments and environment")
	}
}

func TestInspectionEvidence(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux managed path fixture")
	}
	const plausible = `{"engine":"ollama","installed_at":"2026-01-01T00:00:00Z","artifact_sha256":"7f699ead5cdb4ae1ed89b888b148a238af188708800871e1889ab9dcee95f247"}`
	for _, tc := range []struct {
		name, state, reason, fixture string
	}{
		{"absent", "not-installed", "absent", ""},
		{"partial", "blocked", "unsafe", ""},
		{"adopted", "external", "not-owned", ""},
		{"external", "external", "not-owned", ""},
		{"unreadable", "blocked", "unreadable", plausible},
		{"linked executable", "blocked", "unsafe", ""},
		{"hard linked executable", "blocked", "unsafe", ""},
		{"linked root", "blocked", "unsafe", ""},
		{"linked marker", "blocked", "unsafe", plausible},
		{"duplicate key", "unknown", "no-proof", `{"engine":"bogus","engine":"ollama","installed_at":"2026-01-01T00:00:00Z"}`},
		{"oversized", "unknown", "no-proof", plausible + strings.Repeat(" ", 16*1024)},
		{"wrong engine", "blocked", "ownership-changed", `{"engine":"lmstudio","installed_at":"2026-01-01T00:00:00Z"}`},
		{"wrong identity", "blocked", "ownership-changed", ""},
		{"forged digest", "unknown", "no-proof", plausible},
		{"fully populated ordinary marker", "unknown", "no-proof", ""},
		{"port override", "unknown", "no-proof", plausible},
		{"fetch override", "blocked", "override", plausible},
		{"recipe override", "blocked", "override", plausible},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			install := filepath.Join(base, "ollama")
			bin := filepath.Join(install, "bin", "ollama")
			marker := filepath.Join(install, installMarkerName)
			reg := buildRegistry("")
			e := NewExecutor(reg, nil, nil, base)
			deny := &inspectionDenyTransport{}
			e.client = &http.Client{Transport: deny}
			st, err := e.state("ollama")
			if err != nil {
				t.Fatal("fixture state")
			}
			st.plat.Runtime.Port = 0 // port alone is allowed; no probe desired
			switch tc.name {
			case "absent":
			case "partial":
				inspectionWrite(t, filepath.Join(install, "partial"), "", 0600)
			case "adopted":
				st.adopted = true
			case "external":
				st.installed = true
				st.binPath = filepath.Join(base, "external", "ollama")
				inspectionWrite(t, st.binPath, "external", 0600)
			case "hard linked executable":
				inspectionWrite(t, bin, "synthetic executable", 0700)
				if err := os.Link(bin, filepath.Join(base, "alias")); err != nil {
					t.Fatal("fixture hard link")
				}
			case "linked executable", "linked root":
				other := filepath.Join(base, "other")
				if tc.name == "linked executable" {
					inspectionWrite(t, other, "external", 0600)
					if err := os.MkdirAll(filepath.Dir(bin), 0700); err != nil {
						t.Fatal("fixture path")
					}
					if err := os.Symlink(other, bin); err != nil {
						t.Fatal("fixture link")
					}
				} else {
					inspectionWrite(t, filepath.Join(other, "bin", "ollama"), "external", 0600)
					if err := os.Symlink(other, install); err != nil {
						t.Fatal("fixture link")
					}
				}
			default:
				inspectionWrite(t, bin, "synthetic executable", 0700)
				if tc.fixture != "" {
					inspectionWrite(t, marker, tc.fixture, 0600)
				}
			}
			switch tc.name {
			case "unreadable":
				if err := os.Chmod(marker, 0); err != nil {
					t.Fatal("fixture permissions")
				}
				f, err := os.Open(marker)
				if err == nil {
					_ = f.Close()
					t.Skip("test identity can open a mode-zero marker")
				}
				if !os.IsPermission(err) {
					t.Fatal("fixture did not deny marker access by permissions")
				}
			case "linked marker":
				other := filepath.Join(base, "other")
				if err := os.Rename(marker, other); err != nil {
					t.Fatal("fixture rename")
				}
				if err := os.Symlink(other, marker); err != nil {
					t.Fatal("fixture link")
				}
			case "wrong identity", "fully populated ordinary marker":
				id := fileIdentity(bin)
				if tc.name == "wrong identity" {
					id = "wrong"
				}
				data := fmt.Sprintf(`{"engine":"ollama","installed_at":"2026-01-01T00:00:00Z","creates":%q,"identity":%q,"artifact_sha256":"7f699ead5cdb4ae1ed89b888b148a238af188708800871e1889ab9dcee95f247"}`, bin, id)
				inspectionWrite(t, marker, data, 0600)
			case "port override":
				st.plat.Runtime.Port = 23456
			case "fetch override":
				install := *st.plat.Install
				fetch := *install.Fetch
				fetch.URL = "https://example.invalid/synthetic"
				install.Fetch = &fetch
				st.plat.Install = &install
			case "recipe override":
				st.plat.Runtime.Bin = filepath.Join(base, "not-to-be-inspected")
			}
			msg := inspectionRPC(t, e, `{}`)
			if msg.Error != nil {
				t.Fatalf("RPC code %d", msg.Error.Code)
			}
			var result inspectionResultFixture
			if json.Unmarshal(msg.Result, &result) != nil || len(result.Entries) != 4 {
				t.Fatal("invalid snapshot")
			}
			row := result.Entries[0]
			if row.State != tc.state || row.Reason != tc.reason || row.InstalledVersion != "" || row.BundleVersion != "v0.40.15" {
				t.Errorf("got %s/%s; want %s/%s", row.State, row.Reason, tc.state, tc.reason)
			}
			if result.Entries[1].Reason != "unsupported" || result.Entries[2].Reason != "guidance-only" || result.Entries[3].Reason != "unsupported" {
				t.Error("unsupported/guidance order")
			}
			if deny.attempts.Load() != 0 {
				t.Error("unexpected transport")
			}
		})
	}
}
