// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"nvpair-shared/enginecoord"
)

var allEngines = []string{"ollama", "llamacpp", "lmstudio", "omlx"}

// opEnv is everything a fixture needs, shared with re-executed processes by environment.
type opEnv struct {
	root, base, ctl, apps, home, models string
}

type opFix struct {
	opEnv
	t       testing.TB
	e       *Executor
	ports   map[string]int
	url     string
	archive []byte
	serve   func(w http.ResponseWriter, engine string) bool // true when handled
	hook    func(method, engine string)                     // in the start grant calls
}

func plain(err error) string {
	if err == nil {
		return "nil"
	}
	s := regexp.MustCompile("[^A-Za-z0-9_ .,():=-]+").ReplaceAllString(err.Error(), " ")
	s = regexp.MustCompile("(?i)body|password|secret|credential|pin|key|token").ReplaceAllString(s, "x")
	if len(s) > 90 {
		s = s[len(s)-90:]
	}
	return s
}

func fixturePort(t testing.TB) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("no free port")
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func fixtureArchive(files map[string]string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, data := range files {
		_ = tw.WriteHeader(&tar.Header{Name: "wrap/" + name, Mode: 0o755, Size: int64(len(data)), Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte(data))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func newOpFix(t *testing.T) *opFix {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal("resolve temp")
	}
	env := opEnv{root: d, base: d + "/base", ctl: d + "/ctl", apps: d + "/apps", home: d + "/home", models: d + "/base/ollama/Ollama.app/models"}
	for _, dir := range []string{env.base, env.ctl, env.apps, env.home} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal("make fixture folder")
		}
	}
	for k, v := range map[string]string{"HOME": env.home, "INSTALLOP_CTL": env.ctl, "INSTALLOP_BASE": env.base,
		"INSTALLOP_APPS": env.apps, "INSTALLOP_MODELS": env.models, "INSTALLOP_ROOT": env.root} {
		t.Setenv(k, v)
	}
	// A re-executed race binary otherwise sleeps a second on exit.
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Cleanup(func() {
		installOpPoint = func(string) {}
		writable(d)
	})
	f := &opFix{opEnv: env, t: t, ports: map[string]int{}, archive: fixtureArchive(map[string]string{"llama-server": "new server"})}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		engine := strings.TrimPrefix(r.URL.Path, "/")
		f.observe("download-" + engine)
		if f.flag("hang-download") {
			// A flag, not f.serve: the request comes from another process.
			f.set("at")
			for deadline := time.Now().Add(10 * time.Second); !f.flag("release") && time.Now().Before(deadline); {
				time.Sleep(2 * time.Millisecond)
			}
			return
		}
		if f.serve != nil && f.serve(w, engine) {
			return
		}
		_, _ = w.Write(f.payload(engine))
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	for _, name := range allEngines {
		f.ports[name] = fixturePort(t)
	}
	f.writeManifests()
	f.load()
	return f
}

func (f *opFix) payload(engine string) []byte {
	if engine == "llamacpp" {
		return f.archive
	}
	return []byte("artifact " + engine)
}

func (f *opFix) writeManifests() {
	exe, err := os.Executable()
	if err != nil {
		f.t.Fatal("no executable")
	}
	if err := os.MkdirAll(f.root+"/manifests", 0o700); err != nil {
		f.t.Fatal("manifest folder")
	}
	child := func(args ...string) []string {
		return append([]string{exe, "-test.run=^TestInstallOpChild$", "--", "child"}, args...)
	}
	fetch := func(engine string) map[string]any {
		sum := sha256.Sum256(f.payload(engine))
		return map[string]any{"url": f.url + "/" + engine, "sha256": hex.EncodeToString(sum[:])}
	}
	runtimeFor := func(engine string, extra map[string]any) map[string]any {
		m := map[string]any{"port": f.ports[engine], "ready": map[string]any{"http": "http://127.0.0.1:{port}/", "status": 200}}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	lms := "~/.lmstudio/bin/lms"
	omlxBin := "$INSTALLOP_APPS/oMLX.app/bin/omlx"
	omlxInstall := map[string]any{"mode": "user", "fetch": fetch("omlx"), "creates": "$INSTALLOP_APPS/oMLX.app",
		"run": child("install", "omlx", "{install_dir}")}
	if runtime.GOOS == "darwin" {
		omlxInstall = map[string]any{"mode": "user", "fetch": fetch("omlx"), "creates": f.apps + "/oMLX.app",
			"disk_image": map[string]any{"app": "oMLX.app", "into": f.apps}}
		omlxBin = f.apps + "/oMLX.app/bin/omlx"
		if f.flag("omlx-child") {
			omlxInstall["run"] = child("install", "omlx", "{install_dir}")
		}
	}
	lmsStop := map[string]any{"cmd": []string{lms, "stop"}}
	if f.flag("quick-stop") {
		lmsStop["grace_s"] = 1
	}
	platforms := map[string]map[string]any{
		"ollama": {
			"detect":     []string{"~/Applications/ollama", "{install_dir}/Ollama.app/bin/ollama"},
			"models_dir": "$INSTALLOP_MODELS",
			"install":    map[string]any{"mode": "user", "fetch": fetch("ollama"), "run": child("install", "ollama", "{install_dir}")},
			"uninstall":  map[string]any{"run": child("uninstall", "ollama", "{install_dir}"), "remove": []string{"{install_dir}/Ollama.app"}},
			"runtime":    runtimeFor("ollama", map[string]any{"bin": "{install_dir}/Ollama.app/bin/ollama", "args": []string{"{port}"}}),
		},
		"llamacpp": {
			"detect":     []string{"{install_dir}/llama-server"},
			"models_dir": "{install_dir}-models",
			"install": map[string]any{"mode": "user", "fetch": fetch("llamacpp"),
				"archive": map[string]any{"required": []string{"llama-server"}, "codesign": "llama-server"}},
			"uninstall": map[string]any{"remove": []string{"{install_dir}"}},
			"runtime":   runtimeFor("llamacpp", map[string]any{"bin": "{install_dir}/llama-server", "args": []string{"{port}"}}),
		},
		"lmstudio": {
			"detect":     []string{lms},
			"models_dir": "~/.lmstudio/models",
			"install":    map[string]any{"mode": "user", "fetch": fetch("lmstudio"), "run": child("install", "lmstudio", "{install_dir}")},
			"uninstall": map[string]any{"cli_roots": []string{"~/.lmstudio/bin"}, "run": child("uninstall", "lmstudio", "{install_dir}"),
				"remove": []string{"~/.lmstudio/bin"}},
			"runtime": runtimeFor("lmstudio", map[string]any{"mode": "command", "cli": lms, "start": [][]string{{lms, "start", "{port}"}}, "stop": lmsStop}),
		},
		"omlx": {
			"detect":     []string{omlxBin},
			"models_dir": "~/.omlx/models",
			"install":    omlxInstall,
			"uninstall":  map[string]any{"cli_roots": []string{"$INSTALLOP_APPS/oMLX.app"}, "remove": []string{"$INSTALLOP_APPS/oMLX.app"}},
			"runtime":    runtimeFor("omlx", map[string]any{"mode": "command", "cli": omlxBin, "start": [][]string{{omlxBin, "start", "{port}"}}, "stop": map[string]any{"cmd": []string{omlxBin, "stop"}}}),
		},
	}
	for name, p := range platforms {
		m := map[string]any{"engine": name, "display_name": name, "manifest_version": 1,
			"platforms": map[string]any{runtime.GOOS + "/" + runtime.GOARCH: p}}
		data, err := json.Marshal(m)
		if err != nil {
			f.t.Fatal("marshal manifest")
		}
		if err := os.WriteFile(f.root+"/manifests/"+name+".json", data, 0o600); err != nil {
			f.t.Fatal("write manifest")
		}
	}
}

// load builds an Executor from the manifests on disk, as a new manager would.
func (f *opFix) load() {
	reg := NewRegistry()
	if err := reg.LoadDir(f.root + "/manifests"); err != nil {
		f.t.Fatalf("manifests: %s", plain(err))
	}
	f.e = NewExecutor(reg, NewReporter(nil), func(method string, params any) {
		if p, ok := params.(map[string]any); ok && method == "engine:install-progress" {
			engine, _ := p["engine"].(string)
			stage, _ := p["stage"].(string)
			if stage == "done" || stage == "already-installed" {
				f.observe(stage + "-" + engine)
			}
		}
	}, f.base)
	quickReady(f.e)
	f.e.detectTimeout = 100 * time.Millisecond
	f.e.settingsParent = f.parent
	installOpVerify = func(context.Context, string, *ArchiveInstall) error { return nil }
	installOpDiskImage = func(_ context.Context, _ string, di *DiskImage) (string, error) {
		app := filepath.Join(di.Into, di.App)
		if err := fixtureWrite(app+"/bin/omlx", f.content("omlx", "omlx")); err != nil {
			return "", err
		}
		return fileIdentity(app), nil
	}
}

func fixtureWrite(path, data string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(data), 0o700)
}

func exists(path string) bool { _, err := os.Lstat(path); return err == nil }

func (o opEnv) dir(engine string) string { return o.base + "/" + engine }

// phase is the saved record of an engine: none, effects or finished.
func (o opEnv) phase(engine string) string {
	data, err := os.ReadFile(o.base + "/engine-operation-" + engine + ".json")
	if errors.Is(err, fs.ErrNotExist) {
		return "none"
	}
	var r struct{ Phase string }
	if err != nil || json.Unmarshal(data, &r) != nil {
		return "unreadable"
	}
	return r.Phase
}

func (o opEnv) intent(engine string) string {
	enabled, known, err := readDesiredIntent(o.base, engine)
	switch {
	case err != nil:
		return "unreadable"
	case !known:
		return "unknown"
	case enabled:
		return "on"
	}
	return "off"
}

// observe appends what is saved at this moment, so tests can check order.
func (o opEnv) observe(step string) {
	engine := step[strings.LastIndex(step, "-")+1:]
	line := fmt.Sprintf("%s record=%s intent=%s dir=%t\n", step, o.phase(engine), o.intent(engine), exists(o.dir(engine)))
	f, err := os.OpenFile(o.ctl+"/seen", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_, _ = f.WriteString(line)
		_ = f.Close()
	}
}

func (o opEnv) seen() string { data, _ := os.ReadFile(o.ctl + "/seen"); return string(data) }

func (o opEnv) flag(name string) bool { return exists(o.ctl + "/" + name) }

func (o opEnv) set(name string) {
	if err := os.WriteFile(o.ctl+"/"+name, nil, 0o600); err != nil {
		panic("cannot set flag")
	}
}

func (f *opFix) lock(engine string) *enginecoord.EngineLock {
	f.t.Helper()
	resource, err := engineResource(engine)
	if err != nil {
		f.t.Fatalf("resource: %s", plain(err))
	}
	held, err := enginecoord.OpenEngine(f.base, resource)
	if err != nil {
		f.t.Fatalf("open engine: %s", plain(err))
	}
	return held
}

func (f *opFix) run(ctx context.Context, op, engine string) error {
	f.t.Helper()
	st, err := f.e.state(engine)
	if err != nil {
		f.t.Fatalf("state: %s", plain(err))
	}
	st.lockOperation()
	defer st.unlockOperation()
	held := f.lock(engine)
	defer held.Close()
	if op == "install" {
		err := f.e.installLocked(ctx, held, engine)
		if err == nil {
			f.holdClaim(engine)
		}
		return err
	}
	return f.e.uninstallLocked(ctx, held, engine)
}

func (f *opFix) install(engine string) error {
	return f.run(context.Background(), "install", engine)
}

func (f *opFix) uninstall(engine string) error {
	return f.run(context.Background(), "uninstall", engine)
}

// awaitOp is a bounded barrier on a condition another process or goroutine sets.
func awaitOp(t testing.TB, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestInstallOpChild is the installer and uninstaller command when re-executed.
func TestInstallOpChild(t *testing.T) {
	args := flag.Args()
	if len(args) != 4 || args[0] != "child" {
		return
	}
	kind, engine, dir := args[1], args[2], args[3]
	env := opEnv{base: os.Getenv("INSTALLOP_BASE"), ctl: os.Getenv("INSTALLOP_CTL"), apps: os.Getenv("INSTALLOP_APPS"), home: os.Getenv("HOME")}
	env.observe(kind + "cmd-" + engine)
	hung := false
	defer func() {
		if hung {
			env.set("ended")
		}
	}()
	hang := func() {
		hung = true
		if err := os.WriteFile(env.ctl+"/pid", []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			os.Exit(3)
		}
		env.set("started")
		deadline := time.Now().Add(30 * time.Second)
		for !env.flag("release") && time.Now().Before(deadline) {
			f, err := os.OpenFile(env.ctl+"/ticks", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err == nil {
				_, _ = f.WriteString(".")
				_ = f.Close()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if kind == "grand" {
		hang()
		env.observe("released-" + engine)
		return
	}
	if kind == "uninstall" {
		_ = os.Remove(dir + "/Ollama.app/lib")
		if env.flag("hang-uninstall") {
			hang()
		}
		if env.flag("wipe-uninstall") {
			_ = os.RemoveAll(dir + "/Ollama.app")
		}
		if env.flag("fail-uninstall-" + engine) {
			os.Exit(1)
		}
		return
	}
	bin := map[string]string{"ollama": dir + "/Ollama.app/bin/ollama", "lmstudio": env.home + "/.lmstudio/bin/lms", "omlx": env.apps + "/oMLX.app/bin/omlx"}[engine]
	if err := fixtureWrite(bin, "half "+engine); err != nil {
		os.Exit(3)
	}
	if env.flag("hang-" + engine) {
		hang()
	}
	if env.flag("holdpipe-" + engine) {
		// A grandchild that keeps the command's output open after the command is killed.
		cmd := exec.Command(os.Args[0], "-test.run=^TestInstallOpChild$", "--", "child", "grand", engine, dir)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		_ = cmd.Run()
	}
	if engine == "ollama" {
		_ = fixtureWrite(dir+"/Ollama.app/lib", "library")
		if env.flag("unreadable") {
			_ = os.Chmod(dir+"/Ollama.app/lib", 0)
		}
		if env.flag("stuck") {
			_ = fixtureWrite(dir+"/Ollama.app/locked/f", "x")
			_ = os.Chmod(dir+"/Ollama.app/locked", 0o500)
		}
	}
	if env.flag("fail-" + engine) {
		os.Exit(1)
	}
	_ = fixtureWrite(bin, env.content(engine, "whole "+engine))
}

// writable lets the temporary folder be removed after a test locked part of it.
func writable(root string) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, _ error) error {
		if d != nil && d.Type()&fs.ModeSymlink == 0 {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
}

// holdClaim keeps the llama.cpp claim valid on Linux, where a folder's identity
// is its change time and writing the marker moves it. The shipped manifest
// installs this archive on macOS only.
func (f *opFix) holdClaim(engine string) {
	dir := f.dir(engine)
	data, err := os.ReadFile(installMarkerPath(dir))
	var marker installMarker
	if runtime.GOOS != "linux" || engine != "llamacpp" || err != nil || json.Unmarshal(data, &marker) != nil {
		return
	}
	marker.Identity = fileIdentity(dir)
	// Rewriting the file in place leaves the folder unchanged.
	if data, err = json.Marshal(marker); err != nil || os.WriteFile(installMarkerPath(dir), data, 0o600) != nil {
		f.t.Fatal("claim fixture")
	}
}
