// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tests

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"nvpair-shared/appdir"
	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
	"nvpair-shared/jsonrpc"
	"nvpair-shared/listen"
)

// Two real brokers, each with its own real manager, share one home and journal.
// Engines are always the engine-manager's fake engine.

const (
	cutoverRelayEnv      = "PAIR_CUTOVER_RELAY_DIR"
	cutoverWait          = 90 * time.Second
	cutoverRestoreMethod = "engine:restore-enabled"
)

// cutoverRelay sits between one broker and its manager. A hold-<method> file
// pauses a matching settings callback or drops matching restore notifications.
func cutoverRelay(dir string) {
	cmd := exec.Command(os.Getenv("PAIR_CUTOVER_MANAGER"), "--http-port=0", "--control-port=0",
		"--loaded-poll-interval=0", "--cluster-dir", os.Getenv("PAIR_CUTOVER_CLUSTER"))
	cmd.Stderr = os.Stderr
	in, inErr := cmd.StdinPipe()
	out, outErr := cmd.StdoutPipe()
	if inErr != nil || outErr != nil || cmd.Start() != nil {
		os.Exit(2)
	}
	gone := make(chan struct{})
	go func() {
		reader := bufio.NewReader(os.Stdin)
		moves := 0
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				var msg jsonrpc.Message
				_ = json.Unmarshal(line, &msg)
				// Hold only the lookup made by Ollama's ready reconciliation.
				// Forward all other traffic, including prepare-start, normally.
				const setup = "proxy-ready-lookup"
				if msg.Method == "engine:get-installed" && os.Remove(filepath.Join(dir, "hold-"+setup)) == nil {
					go func(line []byte) {
						deadline := time.NewTimer(5 * time.Second)
						defer deadline.Stop()
						tick := time.NewTicker(10 * time.Millisecond)
						defer tick.Stop()
						_ = os.WriteFile(filepath.Join(dir, "reached-"+setup), nil, 0o600)
						for {
							if _, err := os.Stat(filepath.Join(dir, "release-"+setup)); err == nil {
								_, _ = in.Write(line)
								return
							}
							select {
							case <-tick.C:
							case <-deadline.C:
								return
							case <-gone:
								return
							}
						}
					}(line)
					continue
				}
				if msg.Method == cutoverRestoreMethod && msg.IsNotification() {
					// A later restore can run startup repair again, so keep the hold file.
					if _, err := os.Stat(filepath.Join(dir, "hold-"+cutoverRestoreMethod)); err == nil {
						_ = os.WriteFile(filepath.Join(dir, "reached-"+cutoverRestoreMethod), nil, 0o600)
						continue
					}
				}
				if msg.Method == "internal:set-port" {
					moves++
					_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("move-dispatched-%d", moves)), nil, 0o600)
				}
				if _, writeErr := in.Write(line); writeErr != nil {
					break
				}
				var restore settings.RestoreEnabled
				if msg.Method == cutoverRestoreMethod &&
					json.Unmarshal(msg.Params, &restore) == nil {
					phase := "restore-dispatched-ollama"
					if slices.Contains(restore.ExcludedEngines, "ollama") {
						phase = "restore-left-out-ollama"
					}
					_ = os.WriteFile(filepath.Join(dir, phase), nil, 0o600)
				}
			}
			if err != nil {
				break
			}
		}
		close(gone)
		_ = in.Close()
		time.Sleep(20 * time.Second) // only reached if the manager hangs
		_ = cmd.Process.Kill()
	}()
	kill := func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		os.Exit(1)
	}
	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, name))
		return err == nil
	}
	reader := bufio.NewReader(out)
	for {
		line, err := reader.ReadBytes('\n')
		var msg jsonrpc.Message
		var relay struct{ Method string }
		if json.Unmarshal(line, &msg) == nil && msg.Method == "engine:settings-request" &&
			json.Unmarshal(msg.Params, &relay) == nil && exists("hold-"+relay.Method) &&
			os.Rename(filepath.Join(dir, "hold-"+relay.Method), filepath.Join(dir, "reached-"+relay.Method)) == nil {
			for deadline := time.Now().Add(cutoverWait); !exists("release-" + relay.Method); {
				if exists("kill") || time.Now().After(deadline) {
					kill()
				}
				select {
				case <-gone:
					kill()
				case <-time.After(10 * time.Millisecond):
				}
			}
		}
		if len(line) > 0 {
			_, _ = os.Stdout.Write(line)
		}
		if err != nil {
			break
		}
	}
	_ = cmd.Wait()
}

type cutoverHome struct {
	t                                  *testing.T
	home, base, cluster, shim, engines string
	install                            map[string]string
}

var (
	cutoverFakeOnce sync.Once
	cutoverFakeData []byte
	cutoverFakeErr  error
)

func cutoverFakeEngine(t *testing.T) []byte {
	t.Helper()
	cutoverFakeOnce.Do(func() {
		out := filepath.Join(filepath.Dir(brokerBin), "cutover-fake-engine")
		cutoverFakeErr = goBuild(filepath.Join("..", "nvpair-engine-manager", "testdata", "fakeengine"), out)
		if cutoverFakeErr == nil {
			cutoverFakeData, cutoverFakeErr = os.ReadFile(out)
		}
	})
	if cutoverFakeErr != nil {
		t.Fatal("build the fake engine")
	}
	return cutoverFakeData
}

// cutoverLlamaFiles lists what a start checks on an installed llama.cpp.
func cutoverLlamaFiles(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "nvpair-engine-manager", "manifests", "llamacpp.json"))
	var manifest struct {
		Platforms map[string]struct {
			Install struct {
				Archive struct {
					Required []string `json:"required"`
				} `json:"archive"`
			} `json:"install"`
		} `json:"platforms"`
	}
	if err != nil || json.Unmarshal(data, &manifest) != nil {
		t.Fatal("read the llama.cpp manifest")
	}
	names := manifest.Platforms["darwin/arm64"].Install.Archive.Required
	if len(names) == 0 || names[0] != "llama-server" {
		t.Fatal("unexpected llama.cpp manifest")
	}
	return names
}

func newCutoverHome(t *testing.T) *cutoverHome {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell shim; engine coordination tests are Unix only")
	}
	// The manifest finds a real application before the fake one.
	if _, err := os.Stat("/Applications/Ollama.app"); err == nil {
		t.Skip("a real engine application is installed on this machine")
	}
	fake := cutoverFakeEngine(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal("resolve test root")
	}
	h := &cutoverHome{t: t, home: filepath.Join(root, "home"), base: filepath.Join(root, "base"),
		install: make(map[string]string), engines: filepath.Join(root, "processes")}
	h.cluster = filepath.Join(h.base, "cluster")
	h.shim = filepath.Join(root, "manager")
	for _, dir := range []string{h.home, h.base, h.cluster, filepath.Join(h.engines, "owners")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal("create test folder")
		}
	}
	shim := "#!/bin/sh\nexec \"$PAIR_CUTOVER_TEST_BINARY\"\n"
	if err := os.WriteFile(h.shim, []byte(shim), 0o700); err != nil {
		t.Fatal("create manager shim")
	}
	for _, key := range isolatedHomeKeys {
		t.Setenv(key, h.home)
	}
	binaries := map[string][]string{"ollama": {"bin/ollama"}, "llamacpp": {"llama-server"}}
	if runtime.GOOS == "darwin" {
		binaries["ollama"] = []string{"Ollama.app/Contents/Resources/ollama"}
		binaries["llamacpp"] = cutoverLlamaFiles(t)
	}
	for _, port := range cutoverHeld() {
		t.Logf("port %d is already held as the test starts", port)
	}
	// Cleanups run last to first: every broker stops, what is left is noted,
	// the fake engines are ended, and then nothing may remain.
	t.Cleanup(h.checkReleased)
	t.Cleanup(h.killEngines)
	t.Cleanup(h.noteLeftovers)
	if !hasLlama() {
		delete(binaries, "llamacpp")
	}
	for engine, names := range binaries {
		dir, err := appdir.Path("engine-bin", engine)
		if err != nil {
			t.Fatal("resolve install folder")
		}
		h.install[engine] = dir
		for _, name := range names {
			path := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil || os.WriteFile(path, fake, 0o700) != nil {
				t.Fatal("install the fake engine")
			}
		}
		image := filepath.Join(dir, names[0])
		if image, err = filepath.EvalSymlinks(image); err != nil {
			t.Fatal("resolve the fake engine")
		}
		owner := filepath.Join(h.engines, "owners", fmt.Sprintf("%x", sha256.Sum256([]byte(image))))
		if os.WriteFile(owner, []byte(h.engines), 0o600) != nil {
			t.Fatal("register the fake engine")
		}
	}
	return h
}

// ollamaBinary is the fake engine's path inside its install folder.
func (h *cutoverHome) ollamaBinary() string {
	if runtime.GOOS == "darwin" {
		return "Ollama.app/Contents/Resources/ollama"
	}
	return "bin/ollama"
}

// cutoverPorts are the managed ports that every cutover home may bind.
var cutoverPorts = []int{11434, 11435}

const cutoverReleaseWait = 30 * time.Second

// cutoverHeld lists the managed ports that PAIR could not bind now.
func cutoverHeld() (held []int) {
	for _, port := range cutoverPorts {
		listener, err := listen.TCP(fmt.Sprintf(":%d", port))
		if err != nil {
			held = append(held, port)
			continue
		}
		_ = listener.Close()
	}
	return held
}

// running names the processes that this home's brokers started and are alive.
func (h *cutoverHome) running(ctx context.Context) (names []string) {
	var commands []string
	if runtime.GOOS == "linux" {
		files, _ := filepath.Glob("/proc/[0-9]*/cmdline")
		for _, file := range files {
			if data, err := os.ReadFile(file); err == nil && filepath.Base(filepath.Dir(file)) != strconv.Itoa(os.Getpid()) {
				commands = append(commands, strings.ReplaceAll(string(data), "\x00", " "))
			}
		}
	} else {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		cmd := testCommandInDir(h.t, h.home, "/bin/ps", "-axww", "-o", "pid=,command=")
		var output bytes.Buffer
		cmd.Stdout = &output
		cmd.WaitDelay = 100 * time.Millisecond
		if ctx.Err() != nil || cmd.Start() != nil {
			return []string{"process list unavailable"}
		}
		stop := context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })
		err := cmd.Wait()
		stop()
		if err != nil {
			return []string{"process list unavailable"}
		}
		for _, line := range strings.Split(output.String(), "\n") {
			pid, command, _ := strings.Cut(strings.TrimSpace(line), " ")
			if pid != strconv.Itoa(os.Getpid()) {
				commands = append(commands, strings.TrimSpace(command))
			}
		}
	}
	self, err := os.Executable()
	if err != nil {
		return []string{"test binary unknown"}
	}
	root, built := filepath.Dir(h.base), filepath.Dir(brokerBin)+string(filepath.Separator)
	for _, command := range commands {
		switch {
		case strings.HasPrefix(command, self): // the shim runs this binary again
			names = append(names, "manager relay")
		case strings.HasPrefix(command, h.home):
			names = append(names, "fake engine")
		case strings.Contains(command, root) || strings.Contains(command, built):
			names = append(names, filepath.Base(strings.Fields(command)[0]))
		}
	}
	return names
}

// engineRuns looks for the process, because a proxy may listen on the port.
func (h *cutoverHome) engineRuns() bool {
	return slices.Contains(h.running(context.Background()), "fake engine")
}

// cutoverList writes ports and process names without paths.
func cutoverList(ports []int, names []string) string {
	text := "ports"
	for _, port := range ports {
		text += fmt.Sprintf(" %d", port)
	}
	return cutoverScrub(text + ", processes " + strings.Join(names, " "))
}

// noteLeftovers records what outlived the brokers, before any engine is ended.
func (h *cutoverHome) noteLeftovers() {
	if held, names := cutoverHeld(), h.running(context.Background()); len(held)+len(names) != 0 {
		h.t.Logf("left after the brokers: %s", cutoverList(held, names))
	}
}

// checkReleased waits for the managed ports and the processes. It ends nothing.
func (h *cutoverHome) checkReleased() {
	if h.t.Skipped() {
		return
	}
	start := time.Now()
	ctx, cancel := context.WithDeadline(context.Background(), start.Add(cutoverReleaseWait))
	defer cancel()
	ports, processes := time.Duration(-1), time.Duration(-1)
	for {
		held, names := cutoverHeld(), h.running(ctx)
		if len(held) == 0 && ports < 0 {
			ports = time.Since(start)
		}
		if len(names) == 0 && processes < 0 {
			processes = time.Since(start)
		}
		if len(held)+len(names) == 0 {
			h.t.Logf("released: ports after %d ms, processes after %d ms", ports.Milliseconds(), processes.Milliseconds())
			return
		}
		select {
		case <-ctx.Done():
			h.t.Errorf("still there %d s after the test: %s", int(cutoverReleaseWait.Seconds()), cutoverList(held, names))
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// killEngines ends every fake engine that a killed manager left behind.
func (h *cutoverHome) killEngines() {
	records, _ := filepath.Glob(filepath.Join(h.engines, "process-*"))
	for _, record := range records {
		pid, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(record), "process-"))
		if err != nil {
			continue
		}
		process, err := os.FindProcess(pid)
		if err != nil || process.Signal(syscall.Signal(0)) != nil {
			continue
		}
		_ = process.Kill()
		for deadline := time.Now().Add(10 * time.Second); process.Signal(syscall.Signal(0)) == nil; {
			if time.Now().After(deadline) {
				h.t.Error("a fake engine outlived its test")
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

type cutoverBroker struct {
	t       *testing.T
	home    *cutoverHome
	name    string
	hold    string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	mu      sync.Mutex
	waiting map[string]chan jsonrpc.Message
	nextID  int
	done    chan struct{}
}

func (h *cutoverHome) start(name string, startupHolds ...string) *cutoverBroker {
	t := h.t
	t.Helper()
	hold, err := os.MkdirTemp(filepath.Dir(h.base), "hold-*")
	if err != nil {
		t.Fatal("create hold folder")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal("find the test binary")
	}
	b := &cutoverBroker{t: t, home: h, name: name, hold: hold, waiting: make(map[string]chan jsonrpc.Message), done: make(chan struct{})}
	for _, callback := range startupHolds {
		b.holdAt(callback)
	}
	b.cmd = testCommandInDir(t, h.home, brokerBin, "--scanner-path", scannerBin, "--cluster-dir", h.cluster,
		"--engine-manager-path", h.shim, "--proxy-path", proxyBin, "--llamacpp-proxy-path", llamacppProxyBin,
		"--lmstudio-proxy-path", lmstudioProxyBin, "--settings-path", nodeSettingsBin, "--errors-path", errorsBin)
	b.cmd.Dir = hold
	addTestEnv(t, b.cmd, "PAIR_CUTOVER_TEST_BINARY="+self, cutoverRelayEnv+"="+hold,
		"PAIR_CUTOVER_MANAGER="+engineMgrBin, "PAIR_CUTOVER_CLUSTER="+h.cluster, "PAIR_TEST_PROCESS_ROOT="+h.engines)
	b.cmd.WaitDelay = 5 * time.Second
	stdin, inErr := b.cmd.StdinPipe()
	stdout, outErr := b.cmd.StdoutPipe()
	if inErr != nil || outErr != nil || b.cmd.Start() != nil {
		t.Fatal("start broker")
	}
	b.stdin = stdin
	ready := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 4096), 4*1024*1024)
		var once sync.Once
		for scanner.Scan() {
			var msg jsonrpc.Message
			if json.Unmarshal(scanner.Bytes(), &msg) != nil {
				continue
			}
			if msg.Method == "app:ready" {
				once.Do(func() { close(ready) })
			}
			if msg.Method != "" || msg.ID == nil {
				continue
			}
			b.mu.Lock()
			ch := b.waiting[string(*msg.ID)]
			delete(b.waiting, string(*msg.ID))
			b.mu.Unlock()
			if ch != nil {
				ch <- msg
			}
		}
		_ = b.cmd.Wait()
		close(b.done)
	}()
	t.Cleanup(b.stop)
	select {
	case <-ready:
	case <-time.After(cutoverWait):
		t.Fatal("broker never became ready")
	}
	return b
}

func (b *cutoverBroker) stop() {
	_ = b.stdin.Close()
	select {
	case <-b.done:
	case <-time.After(30 * time.Second):
		b.kill()
		b.t.Error("broker did not exit")
	}
}

func (b *cutoverBroker) kill() {
	_ = b.cmd.Process.Kill()
	select {
	case <-b.done:
	case <-time.After(30 * time.Second):
		b.t.Error("killed broker was not reaped")
	}
}

func (b *cutoverBroker) send(method string, params any) <-chan jsonrpc.Message {
	b.t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		b.t.Fatal("encode request")
	}
	b.mu.Lock()
	b.nextID++
	id := strconv.Itoa(b.nextID)
	reply := make(chan jsonrpc.Message, 1)
	b.waiting[id] = reply
	b.mu.Unlock()
	if _, err := fmt.Fprintf(b.stdin, `{"jsonrpc":"2.0","id":%s,"method":%q,"params":%s}`+"\n", id, method, raw); err != nil {
		b.t.Fatal("write request")
	}
	return reply
}

func (b *cutoverBroker) await(method string, reply <-chan jsonrpc.Message) jsonrpc.Message {
	b.t.Helper()
	select {
	case msg := <-reply:
		return msg
	case <-b.done:
		b.t.Fatalf("broker %s exited during %s", b.name, method)
	case <-time.After(cutoverWait):
		b.t.Fatalf("broker %s did not answer %s", b.name, method)
	}
	return jsonrpc.Message{}
}

func (b *cutoverBroker) call(method string, params any) jsonrpc.Message {
	b.t.Helper()
	return b.await(method, b.send(method, params))
}

// ok retries while the manager is still starting, then requires success.
func (b *cutoverBroker) ok(method string, params any, result any) {
	b.t.Helper()
	msg := b.call(method, params)
	if msg.Error != nil {
		b.t.Fatalf("broker %s refused %s: %s", b.name, cutoverScrub(method), cutoverScrub(msg.Error.Message))
	}
	if result != nil && json.Unmarshal(msg.Result, result) != nil {
		b.t.Fatalf("broker %s answered %s in an unknown shape", b.name, method)
	}
}

// startsEventually retries a refused start. A block that only a manual restart
// would lift shows as more refusals than cutoverStartRefusals.
func (b *cutoverBroker) startsEventually(engine string) {
	b.t.Helper()
	for refused := 0; ; time.Sleep(200 * time.Millisecond) {
		msg := b.call("engine:start", map[string]string{"engine": engine})
		if msg.Error == nil {
			b.t.Logf("broker %s started %s after %d refusals", b.name, engine, refused)
			return
		}
		cutoverClear(b.t, msg.Error.Message)
		if refused++; refused > cutoverStartRefusals {
			b.t.Fatalf("broker %s was refused %d starts of %s: %s", b.name, refused, engine, cutoverScrub(msg.Error.Message))
		}
	}
}

const cutoverStartRefusals = 25

func (b *cutoverBroker) snapshot(engine string) (settings.Snapshot, string) {
	b.t.Helper()
	msg := b.call("engine:get-settings", map[string]string{"engine": engine})
	var snapshot settings.Snapshot
	if msg.Error != nil {
		return snapshot, msg.Error.Message
	}
	if json.Unmarshal(msg.Result, &snapshot) != nil {
		b.t.Fatal("settings snapshot has an unknown shape")
	}
	return snapshot, ""
}

// eventually polls until check passes; the deadline only bounds a failure.
func (b *cutoverBroker) eventually(what string, check func() bool) {
	b.t.Helper()
	for deadline := time.Now().Add(cutoverWait); !check(); {
		if time.Now().After(deadline) {
			b.t.Fatalf("broker %s: %s never happened", b.name, what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (b *cutoverBroker) editable(engine string) settings.Snapshot {
	b.t.Helper()
	var snapshot settings.Snapshot
	var failure string
	for deadline := time.Now().Add(cutoverWait); ; time.Sleep(50 * time.Millisecond) {
		snapshot, failure = b.snapshot(engine)
		if failure == "" && snapshot.Editable {
			return snapshot
		}
		if time.Now().After(deadline) {
			b.t.Fatalf("broker %s: %s not editable: phase %s reason %q error %q failure %q", b.name, engine,
				snapshot.Phase, cutoverScrub(snapshot.Reason), cutoverScrub(snapshot.Error), cutoverScrub(failure))
		}
	}
}

type cutoverReply struct {
	Phase string `json:"phase"`
	Error string `json:"error"`
}

// configured returns Ollama's settings once the managed move has finished. It
// writes nothing: an apply at a future revision is refused either way.
func (b *cutoverBroker) configured() settings.Snapshot {
	b.t.Helper()
	var seen settings.Snapshot
	var last string
	for deadline := time.Now().Add(cutoverWait); ; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			b.t.Fatalf("broker %s: the managed move never finished: %s", b.name, last)
		}
		var failure string
		seen, failure = b.snapshot("ollama")
		last = fmt.Sprintf("%s editable %v saved %d/%d effective %d/%d running %v override %v failure %s",
			seen.Phase, seen.Editable, seen.Settings.ServerPort, seen.Settings.ProxyPort, seen.EffectiveServerPort,
			seen.EffectiveProxyPort, seen.Running, b.home.hasOverride("ollama"), cutoverScrub(failure))
		if failure != "" || !seen.Editable || seen.Settings.ServerPort == seen.Settings.ProxyPort {
			continue
		}
		probe := b.applyRequest(seen, func(*settings.Config) {})
		probe.ExpectedRevision += 1000
		refused := b.applied(b.call("engine:apply-settings", probe))
		if refused == "" {
			b.t.Fatal("an apply at a future revision succeeded")
		}
		if !strings.Contains(refused, "still reconciling") {
			return seen
		}
		last = "still reconciling: " + last
	}
}

func (b *cutoverBroker) applyRequest(current settings.Snapshot, change func(*settings.Config)) settings.Request {
	config := current.Settings
	change(&config)
	return settings.Request{Engine: current.Engine, ExpectedRevision: current.Revision,
		RequestID: fmt.Sprintf("%s-%d", b.name, time.Now().UnixNano()), Settings: config}
}

// apply returns "" for a succeeded apply and the refusal or failure otherwise.
func (b *cutoverBroker) applied(msg jsonrpc.Message) string {
	b.t.Helper()
	if msg.Error != nil {
		return msg.Error.Message
	}
	var reply struct {
		Snapshot settings.Snapshot `json:"snapshot"`
		cutoverReply
	}
	if json.Unmarshal(msg.Result, &reply) != nil {
		b.t.Fatal("apply result has an unknown shape")
	}
	if reply.Phase == "" {
		reply.Phase, reply.Error = reply.Snapshot.Phase, reply.Snapshot.Error
	}
	if reply.Phase != "succeeded" {
		return "phase " + reply.Phase + " " + reply.Error
	}
	return ""
}

func (b *cutoverBroker) apply(current settings.Snapshot, change func(*settings.Config)) {
	b.t.Helper()
	if failure := b.applied(b.call("engine:apply-settings", b.applyRequest(current, change))); failure != "" {
		b.t.Fatalf("broker %s apply failed: %s", b.name, failure)
	}
}

func (b *cutoverBroker) holdAt(callback string) {
	b.t.Helper()
	if os.WriteFile(filepath.Join(b.hold, "hold-"+callback), nil, 0o600) != nil {
		b.t.Fatal("set a hold")
	}
}

func (b *cutoverBroker) reached(callback string) {
	b.t.Helper()
	b.eventually("callback "+callback, func() bool {
		_, err := os.Stat(filepath.Join(b.hold, "reached-"+callback))
		return err == nil
	})
}

func (b *cutoverBroker) signal(name string) {
	b.t.Helper()
	if os.WriteFile(filepath.Join(b.hold, name), nil, 0o600) != nil {
		b.t.Fatal("signal the relay")
	}
}

type cutoverRecord struct {
	Snapshot settings.Snapshot `json:"snapshot"`
	Attempt  string            `json:"attempt"`
}

func (h *cutoverHome) journal(engine string) settings.Snapshot {
	h.t.Helper()
	return h.journalRecord(engine).Snapshot
}

func (h *cutoverHome) journalRecord(engine string) cutoverRecord {
	h.t.Helper()
	data, err := enginecoord.Read(h.base, enginecoord.SettingsJournal)
	var records map[string]cutoverRecord
	if err != nil || (data != nil && json.Unmarshal(data, &records) != nil) {
		h.t.Fatal("read the settings journal")
	}
	return records[engine]
}

// hasOverride reports whether an engine's override file exists.
func (h *cutoverHome) hasOverride(engine string) bool {
	dir, err := appdir.Path("engines")
	if err != nil {
		h.t.Fatal("resolve override folder")
	}
	_, err = os.Stat(filepath.Join(dir, engine+".json"))
	return err == nil
}

// hasSavedProxyPort says whether Ollama's proxy saved a port of its own.
func (h *cutoverHome) hasSavedProxyPort() bool {
	path, err := appdir.Path("proxy-port.json")
	if err != nil {
		h.t.Fatal("resolve proxy settings")
	}
	_, err = os.Stat(path)
	return err == nil
}

// savedPort is the port in the override file the managers load.
func (h *cutoverHome) savedPort(engine string) int {
	h.t.Helper()
	dir, err := appdir.Path("engines")
	if err != nil {
		h.t.Fatal("resolve override folder")
	}
	data, err := os.ReadFile(filepath.Join(dir, engine+".json"))
	var override struct {
		Runtime struct {
			Port int `json:"port"`
		} `json:"runtime"`
		Platforms map[string]struct {
			Runtime struct {
				Port int `json:"port"`
			} `json:"runtime"`
		} `json:"platforms"`
	}
	if err != nil || json.Unmarshal(data, &override) != nil {
		return 0
	}
	if port := override.Platforms[runtime.GOOS+"/"+runtime.GOARCH].Runtime.Port; port != 0 {
		return port
	}
	return override.Runtime.Port
}

func (h *cutoverHome) agree(engine string, want settings.Config, brokers ...*cutoverBroker) {
	h.t.Helper()
	if got := h.journal(engine).Settings; got != want {
		h.t.Fatalf("journal ports = %d %d, want %d %d", got.ServerPort, got.ProxyPort, want.ServerPort, want.ProxyPort)
	}
	if got := h.savedPort(engine); got != want.ServerPort {
		h.t.Fatalf("saved engine port = %d, want %d", got, want.ServerPort)
	}
	for _, b := range brokers {
		got, failure := b.snapshot(engine)
		if failure != "" || got.Settings != want {
			h.t.Fatalf("broker %s shows ports %d %d, want %d %d %s", b.name,
				got.Settings.ServerPort, got.Settings.ProxyPort, want.ServerPort, want.ProxyPort, cutoverScrub(failure))
		}
	}
}

// serves reports whether a fake engine answers on port.
func cutoverServes(port int) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// cutoverClear requires a refusal that says something without naming a user path.
func cutoverClear(t *testing.T, message string) {
	t.Helper()
	home, err := os.UserHomeDir()
	if strings.TrimSpace(message) == "" || err != nil || strings.Contains(message, filepath.Dir(home)) {
		t.Fatal("refusal is empty or names a user path")
	}
}

// desired is the saved on/off choice.
func (h *cutoverHome) desired(engine string) bool {
	h.t.Helper()
	dir, err := appdir.Path("engine-bin")
	if err != nil {
		h.t.Fatal("resolve install folder")
	}
	data, err := enginecoord.Read(dir, enginecoord.DesiredState)
	var state struct {
		Engines map[string]bool `json:"engines"`
	}
	if err != nil || data == nil || json.Unmarshal(data, &state) != nil {
		h.t.Fatalf("read the saved engine choices: empty %v %s", data == nil, cutoverScrub(fmt.Sprint(err)))
	}
	on, known := state.Engines[engine]
	if !known {
		h.t.Fatalf("no saved choice for %s", engine)
	}
	return on
}

// cutoverScrub keeps the test runner from withholding a whole diagnostic.
func cutoverScrub(s string) string {
	plain := regexp.MustCompile(`[^A-Za-z0-9_ .,():=<>%-]`).ReplaceAllString(s, " ")
	return regexp.MustCompile(`(?i)body|password|secret|credential|pin|key|token`).ReplaceAllString(plain, "..")
}

// hasLlama reports whether a second engine that needs no real CLI exists here.
func hasLlama() bool { return runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" }
