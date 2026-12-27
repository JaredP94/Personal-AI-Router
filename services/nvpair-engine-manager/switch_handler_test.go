// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin || linux

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nvpair-shared/enginecoord"
)

// switchFix is one base folder that several real managers share. Its engines
// are the test engine under two real names. A download stays open until the
// test allows it, and gate holds an engine or an install command at its start.
type switchFix struct {
	t               *testing.T
	cfg, home, base string
	ports           map[string]int
	binAt           map[string]string
	hit             chan string
	serve           atomic.Bool // downloads end at once
	server          *httptest.Server
	body, bin       []byte
}

func newSwitchFix(t *testing.T) *switchFix {
	f := &switchFix{t: t, cfg: privateDir(t), home: privateDir(t), ports: map[string]int{}, binAt: map[string]string{},
		hit: make(chan string, 64)}
	f.body = []byte("install")
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case f.hit <- r.URL.Path:
		default:
		}
		if f.serve.Load() {
			_, _ = w.Write(f.body)
			return
		}
		<-r.Context().Done()
	}))
	t.Cleanup(func() { f.server.CloseClientConnections(); f.server.Close() })
	root := filepath.Join(f.cfg, "Nvidia Corporation", "Personal AI Router")
	if runtime.GOOS == "darwin" {
		root = filepath.Join(f.home, "Library", "Application Support", "Nvidia Corporation", "Personal AI Router")
	}
	f.base = filepath.Join(root, "engine-bin")
	engines := filepath.Join(root, "engines")
	// As the released PAIR left them.
	for _, dir := range []string{engines, f.base} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal("make fixture folders")
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal("set fixture folder mode")
		}
	}
	bin, err := os.ReadFile(fakeEngineForTest(t))
	if err != nil {
		t.Fatal("read test engine")
	}
	f.bin = bin
	f.add("ollama", nil)
	f.add("lmstudio", nil)
	return f
}

// add gives the managers the test engine under that name. clear names bundled
// platform settings, as dotted paths, that the test engine does without.
func (f *switchFix) add(name string, clear []string) {
	f.ports[name] = fixturePort(f.t)
	f.binAt[name] = filepath.Join(f.home, name+"-engine")
	m := testEngineManifest(f.binAt[name])
	m.Engine = name
	host := runtime.GOOS + "/" + runtime.GOARCH
	p := m.Platforms[host]
	p.Runtime.Mode, p.Runtime.Port = "process", f.ports[name]
	// The bundled LM Studio manifest fixes the arguments of its own command.
	p.Runtime.Args = []string{"serve"}
	p.Runtime.EditableLaunch = &EditableLaunch{FixedArgs: []string{"serve"}, Controls: []LaunchControl{
		{Value: "{server.host}:{server.port}", Env: []string{"OLLAMA_HOST"}}}}
	p.Runtime.Ready = &Probe{HTTP: "http://127.0.0.1:{port}/", Status: 200, TimeoutS: 120}
	p.Install = &Install{Fetch: &Fetch{URL: f.server.URL + "/download", SHA256: fmt.Sprintf("%x", sha256.Sum256(f.body))}, Run: []string{f.installer(), "{download}"}}
	m.Platforms[host] = p
	data, err := json.Marshal(m)
	if err != nil {
		f.t.Fatal("encode manifest")
	}
	if len(clear) != 0 {
		var file map[string]any
		if err := json.Unmarshal(data, &file); err != nil {
			f.t.Fatal("decode manifest")
		}
		for _, path := range clear {
			at := file["platforms"].(map[string]any)[host].(map[string]any)
			keys := strings.Split(path, ".")
			for _, key := range keys[:len(keys)-1] {
				at = at[key].(map[string]any)
			}
			at[keys[len(keys)-1]] = nil
		}
		if data, err = json.Marshal(file); err != nil {
			f.t.Fatal("encode manifest")
		}
	}
	if err := os.WriteFile(f.settingsPath(name), data, 0o644); err != nil {
		f.t.Fatal("write manifest")
	}
	f.put(name, f.bin)
}

func (f *switchFix) installer() string { return filepath.Join(f.home, "installer") }

// gate places a script that reports itself started, notes every TERM without
// ending, and runs then only once the test opens the gate named
// after the port it was given ("" for a command that gets none).
func (f *switchFix) gate(path, then string) {
	script := `#!/bin/sh
g='` + f.home + `/gate-'"${OLLAMA_HOST##*:}"
trap ': > "$g.term"' TERM
echo $$ > "$g.new" && mv "$g.new" "$g.up"
while [ ! -e "$g.open" ]; do
	[ -e '` + f.home + `/quit' ] && exit 1
	sleep 0.05
done
` + then + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		f.t.Fatal("place the gate")
	}
	f.t.Cleanup(func() {
		if err := os.WriteFile(filepath.Join(f.home, "quit"), nil, 0o600); err != nil {
			f.t.Error("end the gated processes")
		}
		started, _ := filepath.Glob(filepath.Join(f.home, "gate-*.up"))
		for _, up := range started {
			data, _ := os.ReadFile(up)
			pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
			if _, err := os.Stat(strings.TrimSuffix(up, ".up") + ".open"); err == nil {
				continue // it became the test engine, which has its own sweep
			}
			for deadline := time.Now().Add(10 * time.Second); pidAlive(pid); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					f.t.Error("a gated process survived the test")
					break
				}
			}
		}
	})
}

// gateEngine makes every start of the engine wait for open.
func (f *switchFix) gateEngine(name string) {
	real := f.binAt[name] + "-real"
	if err := os.Rename(f.binAt[name], real); err != nil {
		f.t.Fatal("wrap the engine")
	}
	registerFakeExecutable(f.t, real, fakeProcessDir(f.t))
	f.gate(f.binAt[name], `exec '`+real+`' "$@"`)
}

func (f *switchFix) open(port string) {
	if err := os.WriteFile(filepath.Join(f.home, "gate-"+port+".open"), nil, 0o600); err != nil {
		f.t.Fatal("open the gate")
	}
}

// awaitGate waits until the process at that gate is there ("up") or got a stop
// signal ("term").
func (f *switchFix) awaitGate(port, event string) {
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(f.home, "gate-"+port+"."+event)); err == nil {
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("the gated process never reported %s", event)
		}
	}
}

func (f *switchFix) settingsPath(name string) string {
	return filepath.Join(filepath.Dir(f.base), "engines", name+".json")
}

func (f *switchFix) settings(name string) []byte {
	data, err := os.ReadFile(f.settingsPath(name))
	if err != nil {
		f.t.Fatal("read engine settings")
	}
	return data
}

func (f *switchFix) put(name string, bin []byte) {
	if err := os.WriteFile(f.binAt[name], bin, 0o755); err != nil {
		f.t.Fatal("place test engine")
	}
	registerFakeExecutable(f.t, f.binAt[name], fakeProcessDir(f.t))
}

type switchManager struct {
	*e2eManager
	t  *testing.T
	id int
}

func (f *switchFix) manager() *switchManager {
	return &switchManager{e2eManager: startE2EManager(f.t, f.cfg, f.home), t: f.t}
}

func (m *switchManager) post(method string, params any) string {
	m.id++
	send(m.t, m.stdin, m.id, method, params)
	return strconv.Itoa(m.id)
}

func (m *switchManager) reply(id string) frame {
	deadline := time.After(30 * time.Second)
	for {
		select {
		case fr := <-m.frames:
			if string(fr.ID) == id && fr.Method == "" {
				return fr
			}
		case <-deadline:
			m.t.Fatal("no reply from the manager")
		}
	}
}

// call returns the error message of the reply, empty when it succeeded.
func (m *switchManager) call(method, engine string) (EngineStatus, string) {
	return m.answer(m.post(method, map[string]any{"engine": engine}))
}

func (m *switchManager) setPort(engine string, port int) (EngineStatus, string) {
	return m.answer(m.post("engine:set-port", map[string]any{"engine": engine, "port": port}))
}

func (m *switchManager) answer(id string) (EngineStatus, string) {
	fr := m.reply(id)
	var status EngineStatus
	var failure struct {
		Message string `json:"message"`
	}
	if len(fr.Error) != 0 {
		if json.Unmarshal(fr.Error, &failure) != nil || failure.Message == "" {
			m.t.Fatal("unreadable error reply")
		}
		return status, failure.Message
	}
	_ = json.Unmarshal(fr.Result, &status)
	return status, ""
}

func (m *switchManager) restore() {
	if err := m.codec.Notify(restoreEnabledMethod, nil); err != nil {
		m.t.Fatal("request restore")
	}
}

// awaitUnrestored waits until the whole restore has ended with an error.
func (m *switchManager) awaitUnrestored() {
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		log, err := os.ReadFile(m.log)
		if err == nil && bytes.Contains(log, []byte("enabled engines could not be restored")) {
			return
		}
		if time.Now().After(deadline) {
			m.t.Fatal("the restore never reported its refused engine")
		}
	}
}

func (m *switchManager) awaitRunning(engine string) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		if status, _ := m.call("engine:status", engine); status.Running {
			return
		}
		if time.Now().After(deadline) {
			m.t.Fatalf("%s was not restored", engine)
		}
	}
}

func (m *switchManager) shutdown() {
	m.reply(m.post(prepareShutdownMethod, nil))
	m.stop(m.t)
}

func (f *switchFix) await(path string) {
	deadline := time.After(30 * time.Second)
	for {
		select {
		case got := <-f.hit:
			if got == path {
				return
			}
		case <-deadline:
			f.t.Fatalf("the manager never reached %s", path)
		}
	}
}

func (f *switchFix) intent(engine string) (enabled, known bool) {
	enabled, known, err := readDesiredIntent(f.base, engine)
	if err != nil {
		f.t.Fatal("read intent")
	}
	return enabled, known
}

func (f *switchFix) listening(engine string) bool { return portListening(f.ports[engine]) }

func portListening(port int) bool {
	conn, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func wantBusy(t *testing.T, what, message string) {
	t.Helper()
	if !strings.Contains(message, "Another PAIR process is changing this engine") || !strings.Contains(message, "Try again") {
		t.Errorf("%s was not refused as busy (refused: %v)", what, message != "")
	}
}

func TestSwitchSecondManagerIsBusyDuringStart(t *testing.T) {
	f := newSwitchFix(t)
	f.gateEngine("ollama")
	port := strconv.Itoa(f.ports["ollama"])
	a, b := f.manager(), f.manager()
	settings := f.settings("ollama")
	starting := a.post("engine:start", map[string]any{"engine": "ollama"})
	f.awaitGate(port, "up")
	for _, method := range []string{"engine:start", "engine:stop", "engine:restart", "engine:uninstall", "engine:install"} {
		_, message := b.call(method, "ollama")
		wantBusy(t, method, message)
	}
	_, message := b.setPort("ollama", fixturePort(t))
	wantBusy(t, "engine:set-port", message)
	if _, known := f.intent("ollama"); known {
		t.Error("a refused request saved an intent")
	}
	if !bytes.Equal(settings, f.settings("ollama")) {
		t.Error("a refused request changed the settings")
	}
	f.open(port)
	if fr := a.reply(starting); len(fr.Error) != 0 {
		t.Fatal("the first start failed")
	}
	a.shutdown()
}

func TestSwitchSecondManagerIsBusyDuringInstall(t *testing.T) {
	f := newSwitchFix(t)
	if err := os.Remove(f.binAt["lmstudio"]); err != nil {
		t.Fatal("remove engine")
	}
	settings := f.settings("lmstudio")
	a := f.manager()
	a.post("engine:install", map[string]any{"engine": "lmstudio"})
	f.await("/download")
	// An unreadable lock must not stop the restore of the others.
	if err := writeDesiredIntent(f.base, "ollama", true); err != nil {
		t.Fatal("save intent")
	}
	b := f.manager()
	for _, method := range []string{"engine:start", "engine:install", "engine:uninstall"} {
		_, message := b.call(method, "lmstudio")
		wantBusy(t, method, message)
	}
	_, message := b.setPort("lmstudio", fixturePort(t))
	wantBusy(t, "engine:set-port", message)
	if _, known := f.intent("lmstudio"); known {
		t.Error("a refused request saved an intent")
	}
	if !bytes.Equal(settings, f.settings("lmstudio")) {
		t.Error("a refused request changed the settings")
	}
	b.restore()
	b.awaitRunning("ollama")
	b.shutdown()
}

func TestSwitchStopThenRestoreStaysOff(t *testing.T) {
	f := newSwitchFix(t)
	a := f.manager()
	for _, engine := range []string{"ollama", "lmstudio"} {
		if _, message := a.call("engine:start", engine); message != "" {
			t.Fatalf("start %s failed", engine)
		}
	}
	if _, message := a.call("engine:stop", "ollama"); message != "" {
		t.Fatal("stop failed")
	}
	a.shutdown()
	for _, engine := range []string{"ollama", "lmstudio"} {
		if f.listening(engine) {
			t.Errorf("%s survived shutdown", engine)
		}
	}
	if on, known := f.intent("lmstudio"); !on || !known {
		t.Error("shutdown changed the intent")
	}
	b := f.manager()
	b.restore()
	b.awaitRunning("lmstudio") // started by the same restore
	if status, _ := b.call("engine:status", "ollama"); status.Running || f.listening("ollama") {
		t.Error("a stopped engine was restored")
	}
	if on, known := f.intent("ollama"); on || !known {
		t.Error("the saved OFF changed")
	}
	b.shutdown()
}

func TestSwitchManagerKilledDuringInstall(t *testing.T) {
	f := newSwitchFix(t)
	bin, err := os.ReadFile(f.binAt["ollama"])
	if err != nil {
		t.Fatal("read engine")
	}
	if err := os.Remove(f.binAt["ollama"]); err != nil {
		t.Fatal("remove engine")
	}
	f.gate(f.installer(), "exit 1")
	f.serve.Store(true)
	a := f.manager()
	a.post("engine:install", map[string]any{"engine": "ollama", "start": true})
	f.awaitGate("", "up") // the install command runs
	if err := a.cmd.Process.Kill(); err != nil {
		t.Fatal("kill manager")
	}
	_ = a.cmd.Wait()
	a.stopped = true
	// Only the unfinished record keeps this engine off.
	f.put("ollama", bin)
	for _, engine := range []string{"ollama", "lmstudio"} {
		if err := writeDesiredIntent(f.base, engine, true); err != nil {
			t.Fatal("save intent")
		}
	}
	b := f.manager()
	b.restore()
	b.awaitUnrestored()
	b.awaitRunning("lmstudio")
	if f.listening("ollama") {
		t.Error("the restore started a blocked engine")
	}
	_, message := b.call("engine:start", "ollama")
	if !strings.Contains(message, "did not finish") && !strings.Contains(message, "unfinished") {
		t.Errorf("the blocked engine was not refused clearly (refused: %v)", message != "")
	}
	if status, _ := b.call("engine:status", "ollama"); status.Running || f.listening("ollama") {
		t.Error("a blocked engine was started")
	}
	b.shutdown()
}

func TestSwitchReadersIgnoreTheEngineLock(t *testing.T) {
	f := newSwitchFix(t)
	a := f.manager()
	if _, message := a.call("engine:start", "lmstudio"); message != "" {
		t.Fatal("start failed")
	}
	for _, engine := range []string{"ollama", "lmstudio"} {
		held, err := enginecoord.TryLock(f.base, mustResource(engine))
		if err != nil {
			t.Fatal("hold the engine lock")
		}
		t.Cleanup(func() { _ = held.Close() })
	}
	if status, message := a.call("engine:status", "lmstudio"); message != "" || !status.Running {
		t.Errorf("status under a held lock: running=%v refused=%v", status.Running, message != "")
	}
	for _, method := range []string{"engine:get-installed", "engine:models"} {
		if fr := a.reply(a.post(method, nil)); len(fr.Error) != 0 || len(fr.Result) == 0 {
			t.Errorf("%s was refused under a held lock", method)
		}
	}
	list := map[string]any{"engine": "lmstudio", "action": "list_models"}
	if fr := a.reply(a.post("engine:action", list)); len(fr.Error) != 0 {
		t.Error("a reading action was refused under a held lock")
	}
	_, message := a.call("engine:stop", "lmstudio") // the locks were really held
	wantBusy(t, "engine:stop", message)
}

func TestSwitchAdoptedEngineFollowsItsOwnersMove(t *testing.T) {
	f := newSwitchFix(t)
	a, b := f.manager(), f.manager()
	for _, m := range []*switchManager{a, b} { // a starts it, b adopts it
		if status, message := m.call("engine:start", "ollama"); message != "" || !status.Running {
			t.Fatal("start failed")
		}
	}
	moved := fixturePort(t)
	if status, message := a.setPort("ollama", moved); message != "" || status.Port != moved {
		t.Fatal("the owner could not move its engine")
	}
	if status, message := b.call("engine:start", "ollama"); message != "" || !status.Running || status.Port != moved {
		t.Fatalf("the other manager did not follow: refused=%v running=%v moved=%v", message != "", status.Running, status.Port == moved)
	}
	// Saved elsewhere, while the engine still serves its port: both refuse.
	saved := bytes.ReplaceAll(f.settings("ollama"), []byte(strconv.Itoa(moved)), []byte(strconv.Itoa(fixturePort(t))))
	if err := os.WriteFile(f.settingsPath("ollama"), saved, 0o600); err != nil {
		t.Fatal("save other settings")
	}
	for name, m := range map[string]*switchManager{"owner": a, "adopter": b} {
		if _, message := m.call("engine:start", "ollama"); !strings.Contains(message, "another PAIR process") {
			t.Errorf("%s: a running engine took other settings (refused: %v)", name, message != "")
		}
	}
	if status, _ := a.call("engine:status", "ollama"); !status.Running || status.Port != moved {
		t.Error("a refused start changed the running engine")
	}
}

func TestSwitchUnusableIntentStoreStartsNothing(t *testing.T) {
	f := newSwitchFix(t)
	store := filepath.Join(f.base, "engine-state.json")
	saved := []byte(`{"engines":{"lmstudio":true,"ollama":"on"}}`)
	if err := os.WriteFile(store, saved, 0o600); err != nil {
		t.Fatal("write store")
	}
	a := f.manager()
	a.restore()
	a.awaitUnrestored()
	for _, engine := range []string{"ollama", "lmstudio"} {
		if f.listening(engine) {
			t.Errorf("%s was started", engine)
		}
	}
	// An explicit start works, and says that the choice was not saved.
	if _, message := a.call("engine:start", "ollama"); message == "" || !f.listening("ollama") {
		t.Errorf("explicit start: reported=%v listening=%v", message != "", f.listening("ollama"))
	}
	if now, err := os.ReadFile(store); err != nil || !bytes.Equal(now, saved) {
		t.Error("the store was changed")
	}
	a.shutdown()
}

func TestSwitchCancelAnswersAfterTheMove(t *testing.T) {
	f := newSwitchFix(t)
	f.gateEngine("ollama")
	f.open(strconv.Itoa(f.ports["ollama"]))
	a := f.manager()
	if _, message := a.call("engine:start", "ollama"); message != "" {
		t.Fatal("start failed")
	}
	moved := strconv.Itoa(fixturePort(t))
	port, _ := strconv.Atoi(moved)
	a.post("internal:set-port", map[string]any{"engine": "ollama", "port": port, "expectedSourcePort": f.ports["ollama"], "operationId": "move", "journaled": true})
	f.awaitGate(moved, "up")
	canceled := a.post("internal:cancel-set-port", map[string]any{"operationId": "move"})
	// The canceled move now waits for its engine, which does not end yet.
	f.awaitGate(moved, "term")
	status := a.post("engine:status", map[string]any{"engine": "lmstudio"})
	for answered := false; !answered; {
		select {
		case fr := <-a.frames:
			if fr.Method == "" && string(fr.ID) == canceled {
				t.Fatal("cancel answered before the move ended")
			}
			answered = fr.Method == "" && string(fr.ID) == status
		case <-time.After(30 * time.Second):
			t.Fatal("no status reply")
		}
	}
	if held, err := enginecoord.TryLock(f.base, mustResource("ollama")); err == nil {
		_ = held.Close()
		t.Fatal("the move does not hold the engine")
	}
	if err := os.WriteFile(filepath.Join(f.home, "quit"), nil, 0o600); err != nil {
		t.Fatal("end the engine")
	}
	if fr := a.reply(canceled); len(fr.Error) != 0 {
		t.Fatal("cancel failed")
	}
	held, err := enginecoord.TryLock(f.base, mustResource("ollama"))
	if err != nil {
		t.Fatal("cancel answered while the move still held the engine")
	}
	defer held.Close()
	if portListening(port) || f.listening("ollama") {
		t.Error("an engine still runs after the canceled move")
	}
}
