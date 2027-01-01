// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Cross-process tests for nvpair-ui-broker's nine-worker supervision: that it
// spawns every backend module, surfaces a worker crash through the
// nvpair-errors pipeline (and auto-restarts the worker), relays the
// engine-manager control plane, and merges manual nodes into the discovery
// snapshot. All binaries are built by TestMain.
package tests

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"nvpair-shared/errors"
	"nvpair-shared/jsonrpc"
)

// startBrokerWith starts the broker with --scanner-path (always) plus any
// extra args, capturing its JSON-RPC stdout as jsonrpc.Message frames and its
// stderr as raw log lines. The cleanup closes stdin (clean shutdown) and
// reaps the process, killing it if it overstays the grace window.
func startBrokerWith(t *testing.T, extraArgs ...string) (stdin io.WriteCloser, msgs <-chan jsonrpc.Message, stderrLines <-chan string, cleanup func()) {
	return startBrokerWithEnv(t, nil, extraArgs...)
}

// startBrokerWithEnv is startBrokerWith plus explicit environment overrides.
// It is reserved for cross-process cases whose contract begins in the parent
// process environment (for example an inherited OLLAMA_HOST).
func startBrokerWithEnv(t *testing.T, extraEnv []string, extraArgs ...string) (stdin io.WriteCloser, msgs <-chan jsonrpc.Message, stderrLines <-chan string, cleanup func()) {
	t.Helper()
	return startBrokerWithConfigDirAndEnv(t, t.TempDir(), extraEnv, extraArgs...)
}

func startBrokerWithConfigDir(t *testing.T, configDir string, extraArgs ...string) (stdin io.WriteCloser, msgs <-chan jsonrpc.Message, stderrLines <-chan string, cleanup func()) {
	t.Helper()
	// An empty --cluster-dir makes this node a NON-MEMBER regardless of the
	// machine's real cluster state: its cluster-scoped workers hold no identity, so
	// the inter-node data plane (mTLS only) neither serves nor broadcasts.
	return startBrokerWithDirs(t, configDir, t.TempDir(), extraArgs...)
}

// startBrokerWithDirs is startBrokerWithConfigDir with an explicit cluster
// identity, for tests that need a working inter-node data plane (see
// newInterNodeCluster).
func startBrokerWithDirs(t *testing.T, configDir, clusterDir string, extraArgs ...string) (stdin io.WriteCloser, msgs <-chan jsonrpc.Message, stderrLines <-chan string, cleanup func()) {
	t.Helper()
	return startBrokerWithDirsAndEnv(t, configDir, clusterDir, nil, extraArgs...)
}

func startBrokerWithConfigDirAndEnv(t *testing.T, configDir string, extraEnv []string, extraArgs ...string) (stdin io.WriteCloser, msgs <-chan jsonrpc.Message, stderrLines <-chan string, cleanup func()) {
	t.Helper()
	// An empty --cluster-dir makes this node a NON-MEMBER regardless of the
	// machine's real cluster state: its cluster-scoped workers hold no identity, so
	// the inter-node data plane (mTLS only) neither serves nor broadcasts.
	return startBrokerWithDirsAndEnv(t, configDir, t.TempDir(), extraEnv, extraArgs...)
}

func startBrokerWithDirsAndEnv(t *testing.T, configDir, clusterDir string, extraEnv []string, extraArgs ...string) (stdin io.WriteCloser, msgs <-chan jsonrpc.Message, stderrLines <-chan string, cleanup func()) {
	t.Helper()
	return startSupervisedBrokerInDir(t, "", configDir, clusterDir, extraEnv, extraArgs...)
}

func startSupervisedBrokerInDir(t *testing.T, workDir, configDir, clusterDir string, extraEnv []string, extraArgs ...string) (stdin io.WriteCloser, msgs <-chan jsonrpc.Message, stderrLines <-chan string, cleanup func()) {
	t.Helper()
	args := append([]string{"--scanner-path", scannerBin, "--cluster-dir", clusterDir}, extraArgs...)
	cmd := testCommandInDir(t, configDir, brokerBin, args...)
	cmd.Dir = workDir
	addTestEnv(t, cmd, extraEnv...)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("broker stdin pipe: %v", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("broker stdout pipe: %v", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("broker stderr pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start broker: %v", err)
	}
	t.Logf("broker started: pid=%d", cmd.Process.Pid)

	ch := startMsgReader(stdoutPipe)
	lines := startLineReader(stderrPipe)

	return stdinPipe, ch, lines, func() {
		stdinPipe.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(8 * time.Second): // broker also tears down every worker (2s grace each)
			cmd.Process.Kill()
			<-done
		}
	}
}

// startLineReader streams a reader's lines onto a channel (broker stderr —
// the broker's own applog plus every worker's forwarded stderr).
func startLineReader(r io.Reader) <-chan string {
	ch := make(chan string, 512)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			ch <- sc.Text()
		}
	}()
	return ch
}

// waitForStderr blocks until a stderr line matching re arrives, returning
// the matching line. Lines are consumed sequentially, so successive calls
// scan forward from where the previous one stopped.
func waitForStderr(t *testing.T, lines <-chan string, re *regexp.Regexp, timeout time.Duration) string {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatalf("broker stderr closed before matching %q", re.String())
			}
			if re.MatchString(line) {
				return line
			}
		case <-timer.C:
			t.Fatalf("timed out (%s) waiting for stderr matching %q", timeout, re.String())
		}
	}
}

// errorsUpdateContains scans the broker's stdout for an errors:update push
// carrying an entry with the given id, failing on timeout.
func waitForErrorsUpdateContaining(t *testing.T, msgs <-chan jsonrpc.Message, id string, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case msg, ok := <-msgs:
			if !ok {
				t.Fatalf("broker stream closed before errors:update containing %q", id)
			}
			if msg.Method == methodErrorsUpdate {
				if errorsListHasID(t, msg.Params, id) {
					return
				}
			}
		case <-timer.C:
			t.Fatalf("timed out (%s) waiting for errors:update containing %q", timeout, id)
		}
	}
}

func errorsListHasID(t *testing.T, raw json.RawMessage, id string) bool {
	t.Helper()
	var list []errors.ServiceError
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("unmarshal errors:update: %v\nraw: %s", err, raw)
	}
	for _, e := range list {
		if e.ID == id {
			return true
		}
	}
	return false
}

const methodErrorsUpdate = "errors:update"

var proxyPidRe = regexp.MustCompile(`proxy started.*\bpid=(\d+)`)

// portBusy checks wildcard and loopback binds before tests start workers or
// probe engine ports. The generic wildcard and loopback probes can miss an
// IPv4-only wildcard listener on macOS, so probe that bind explicitly too.
func portBusy(port int) bool {
	for _, addr := range []struct{ network, host string }{
		{"tcp", ""},
		{"tcp4", "0.0.0.0"},
		{"tcp", "127.0.0.1"},
		{"tcp", "::1"},
	} {
		host := addr.host
		if host == "::1" {
			// An unavailable IPv6 loopback is not an occupied port. Probe
			// support independently before interpreting a bind failure.
			probe, err := net.Listen("tcp6", "[::1]:0")
			if err != nil {
				continue
			}
			probe.Close()
		}
		ln, err := net.Listen(addr.network, net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return true
		}
		ln.Close()
	}
	return false
}

func TestPortBusyDetectsIPv6Listener(t *testing.T) {
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 unavailable: %v", err)
	}
	defer ln.Close()
	if !portBusy(ln.Addr().(*net.TCPAddr).Port) {
		t.Fatal("IPv6 listener was missed by the worker-port preflight")
	}
}

func TestPortBusyDetectsIPv4WildcardListener(t *testing.T) {
	ln, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("listen on an ephemeral IPv4 wildcard port: %v", err)
	}
	defer ln.Close()
	if !portBusy(ln.Addr().(*net.TCPAddr).Port) {
		t.Fatal("IPv4 wildcard listener was missed by the worker-port preflight")
	}
}

// TestBrokerCrashSurfacingAndRestart kills the broker's supervised proxy
// and asserts the crash is surfaced as supervisor:subprocess-crashed:proxy
// through the nvpair-errors pipeline (errors:update relay + errors:get-initial),
// and that the supervisor restarts the proxy.
func TestBrokerCrashSurfacingAndRestart(t *testing.T) {
	if portBusy(14319) {
		t.Skip("nvpair-errors --peer-sync port 14319 already in use; skipping")
	}
	if portBusy(11435) {
		t.Skip("ollama-proxy port 11435 already in use; skipping")
	}

	stdin, msgs, stderr, cleanup := startBrokerWith(t,
		"--errors-path", errorsBin,
		"--proxy-path", proxyBin,
	)
	t.Cleanup(cleanup)

	waitForMethod(t, msgs, "app:ready", 10*time.Second)

	// The proxy logs "proxy started ... pid=N" at startup (before app:ready),
	// so it's already buffered. Grab the first pid and kill that process.
	firstLine := waitForStderr(t, stderr, proxyPidRe, 10*time.Second)
	pid1 := mustPid(t, firstLine)
	t.Logf("killing supervised proxy pid=%d", pid1)
	if proc, err := os.FindProcess(pid1); err == nil {
		_ = proc.Kill()
	}

	// The crash must surface as a sticky supervisor error via errors:update.
	waitForErrorsUpdateContaining(t, msgs, "supervisor:subprocess-crashed:proxy", 15*time.Second)
	t.Log("crash surfaced via errors:update")

	// errors:get-initial must relay the same entry from nvpair-errors.
	sendReq(t, stdin, 900, "errors:get-initial")
	resp := waitForResponse(t, msgs, 5*time.Second)
	if !errorsListHasID(t, resp.Result, "supervisor:subprocess-crashed:proxy") {
		t.Fatalf("errors:get-initial missing the crash entry: %s", resp.Result)
	}
	t.Log("errors:get-initial carries the crash entry")

	// The supervisor must restart the proxy: a second "proxy started" with
	// a different pid (backoff is ~1s).
	secondLine := waitForStderr(t, stderr, proxyPidRe, 15*time.Second)
	pid2 := mustPid(t, secondLine)
	if pid2 == pid1 {
		t.Fatalf("proxy was not restarted: same pid %d", pid2)
	}
	t.Logf("proxy auto-restarted: pid %d -> %d", pid1, pid2)
}

func mustPid(t *testing.T, line string) int {
	t.Helper()
	m := proxyPidRe.FindStringSubmatch(line)
	if m == nil {
		t.Fatalf("no proxy pid in line: %q", line)
	}
	pid, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatalf("bad pid %q: %v", m[1], err)
	}
	return pid
}

// TestBrokerShutsDownOnSignal verifies the broker exits promptly when it
// receives SIGINT/SIGTERM, even though its read loop is parked on stdin
// (no input arriving) — and that the supervisors do NOT resurrect the
// workers during teardown. This guards the regression where Ctrl+C left
// the broker hung and self-restarting its children.
func TestBrokerShutsDownOnSignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		// os.Process.Signal(os.Interrupt) is unsupported on Windows — you
		// can't deliver SIGINT to an arbitrary process there. The bug this
		// guards (ctx cancelled by a signal while the read loop is parked on
		// stdin) is a Unix interactive-terminal concern; on Windows the
		// broker is shut down by its parent closing stdin (EOF), which the
		// other tests' teardown already exercises.
		t.Skip("signalling a specific process is not supported on Windows")
	}
	cmd := testCommand(t, brokerBin,
		"--scanner-path", scannerBin,
		"--proxy-path", proxyBin,
		"--cluster-dir", t.TempDir(),
	)
	cmd.Stderr = os.Stderr
	// Keep stdin OPEN for the lifetime of the test so shutdown is driven
	// purely by the signal, not by stdin EOF (closing stdin would shut the
	// broker down even with the old blocking read loop, masking the bug).
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("broker stdin pipe: %v", err)
	}
	defer stdin.Close()
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("broker stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start broker: %v", err)
	}
	msgs := startMsgReader(stdoutPipe)
	waitForMethod(t, msgs, "app:ready", 10*time.Second)

	// SIGINT to the broker only (children are in their own process groups).
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatalf("signal broker: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
		// Exited — the broker observed the signal and tore down cleanly.
	case <-time.After(10 * time.Second):
		cmd.Process.Kill()
		t.Fatal("broker did not exit within 10s of SIGINT (read loop blocked on stdin?)")
	}
}

// TestBrokerSpawnsAllModules points the broker at every worker binary and
// asserts each one is spawned (its "started" log line) and the broker
// reaches app:ready. The advertiser is excluded — it's poll-driven and
// only starts once local ollama is detected.
func TestBrokerSpawnsAllModules(t *testing.T) {
	stdin, msgs, stderr, cleanup := startBrokerWith(t,
		"--errors-path", errorsBin,
		"--node-info-path", nodeInfoBin,
		"--proxy-path", proxyBin,
		"--workload-manager-path", workloadMgrBin,
		"--engine-manager-path", engineMgrBin,
		"--manual-nodes-path", manualNodesBin,
		"--settings-path", nodeSettingsBin,
		"--cluster-manager-path", clusterMgrBin,
	)
	_ = stdin
	t.Cleanup(cleanup)

	waitForMethod(t, msgs, "app:ready", 10*time.Second)

	// Each supervised worker logs "<name> started" on spawn (before any
	// bind), so these lines appear regardless of later port conflicts.
	for _, want := range []string{
		"scanner started",
		"nvpair-errors started",
		"settings started",
		"engine-manager started",
		"node-info started",
		"proxy started",
		"workload-manager started",
		"manual-nodes started",
		"cluster-manager started",
	} {
		waitForStderr(t, stderr, regexp.MustCompile(regexp.QuoteMeta(want)), 10*time.Second)
		t.Logf("observed: %s", want)
	}
}

// TestBrokerEngineRelay verifies the broker relays an engine-manager
// request: engine:get-installed round-trips to the supervised
// engine-manager and returns its (read-only) installed-engines snapshot.
func TestBrokerEngineRelay(t *testing.T) {
	stdin, msgs, _, cleanup := startBrokerWith(t, "--engine-manager-path", engineMgrBin)
	t.Cleanup(cleanup)

	waitForMethod(t, msgs, "app:ready", 10*time.Second)

	sendReq(t, stdin, 700, "engine:get-installed")
	resp := waitForResponse(t, msgs, 10*time.Second)
	if resp.Error != nil {
		t.Fatalf("engine:get-installed errored: code=%d msg=%s", resp.Error.Code, resp.Error.Message)
	}
	var result struct {
		Engines []json.RawMessage `json:"engines"`
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("unmarshal engine:get-installed result: %v\nraw: %s", err, resp.Result)
	}
	// The host may have zero installed engines; the contract is just that
	// the relay returns a well-formed { engines: [...] } payload.
	t.Logf("engine:get-installed returned %d engine(s)", len(result.Engines))
}

// proxyStatus queries proxy:get-status through the broker and returns the
// proxy's readiness + bound port (the broker's captured view of the proxy's
// last "ready").
func proxyStatus(t *testing.T, stdin io.Writer, msgs <-chan jsonrpc.Message, id int) (bool, int) {
	t.Helper()
	sendReq(t, stdin, id, "proxy:get-status")
	resp := waitForResponse(t, msgs, 5*time.Second)
	if resp.Error != nil {
		t.Fatal("proxy status RPC returned an error")
	}
	var s struct {
		Ready bool `json:"ready"`
		Port  int  `json:"port"`
	}
	if err := json.Unmarshal(resp.Result, &s); err != nil {
		t.Fatal("could not decode proxy status result")
	}
	return s.Ready, s.Port
}

const brokerPortSetupInProgress = "Engine port setup is still running; try again shortly."

// TestBrokerProxySetPortRebinds drives proxy:set-port through the broker and
// asserts the proxy live-rebinds onto the new port (reflected by
// proxy:get-status). The broker is given a private config dir so the proxy's
// persisted port doesn't touch the developer's real config. With no engine
// running, the requested port is free, so the broker relays it unchanged (no
// bump) — exercising the interception + relay + rebind wiring end to end.
func TestBrokerProxySetPortRebinds(t *testing.T) {
	if portBusy(11435) {
		t.Skip("ollama-proxy default port 11435 already in use; skipping")
	}
	cmd := testCommand(t, brokerBin,
		"--scanner-path", scannerBin,
		"--proxy-path", proxyBin,
		"--engine-manager-path", engineMgrBin,
	)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("broker stdin pipe: %v", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("broker stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start broker: %v", err)
	}
	t.Cleanup(func() {
		stdin.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(8 * time.Second):
			cmd.Process.Kill()
			<-done
		}
	})
	msgs := startMsgReader(stdoutPipe)

	waitForMethod(t, msgs, "app:ready", 10*time.Second)

	// Wait for the proxy to announce its (default) port.
	id := 850
	deadline := time.Now().Add(15 * time.Second)
	for {
		if ready, _ := proxyStatus(t, stdin, msgs, id); ready {
			break
		}
		id++
		if time.Now().After(deadline) {
			t.Fatal("proxy never reported ready")
		}
		time.Sleep(500 * time.Millisecond)
	}

	var resp jsonrpc.Message
	setupDeadline := time.Now().Add(15 * time.Second)
	target, err := retryPortBind(t, func() int { return freePort(t) }, func(port int) error {
		for {
			id++
			req := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"proxy:set-port","params":{"port":%d}}`, id, port) + "\n"
			if _, err := stdin.Write([]byte(req)); err != nil {
				return err
			}
			resp = waitForResponseID(t, msgs, id, 10*time.Second)
			if resp.Error == nil {
				return nil
			}
			if resp.Error.Code != -32000 || resp.Error.Message != brokerPortSetupInProgress {
				return resp.Error
			}
			// Startup refused before binding, so retry with the same port.
			time.Sleep(min(100*time.Millisecond, time.Until(setupDeadline)))
			if !time.Now().Before(setupDeadline) {
				return resp.Error
			}
		}
	})
	if err != nil {
		t.Fatalf("proxy:set-port: %v", err)
	}
	var sp struct {
		Port int `json:"port"`
	}
	if err := json.Unmarshal(resp.Result, &sp); err != nil {
		t.Fatalf("parse proxy:set-port result: %v\nraw: %s", err, resp.Result)
	}
	if sp.Port != target {
		t.Fatalf("set-port result port = %d, want %d (no engine running, so no bump expected)", sp.Port, target)
	}

	// proxy:get-status must now reflect the rebound port.
	id++
	deadline = time.Now().Add(10 * time.Second)
	for {
		if ready, port := proxyStatus(t, stdin, msgs, id); ready && port == target {
			t.Logf("proxy rebound to %d via the broker", target)
			break
		}
		id++
		if time.Now().After(deadline) {
			t.Fatalf("proxy:get-status never reported the rebound port %d", target)
		}
		time.Sleep(300 * time.Millisecond)
	}

	// Status alone is not proof of a live listener: request the model listing
	// on exactly the requested port. With no engine, the proxy serves its own
	// inventory-unavailable response rather than a successful upstream listing.
	client := &http.Client{Timeout: 5 * time.Second}
	httpResp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/tags", target))
	if err != nil {
		t.Fatalf("request rebound proxy: %v", err)
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("rebound proxy status = %d, want 503 without an engine", httpResp.StatusCode)
	}
	var inventory struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(httpResp.Body).Decode(&inventory); err != nil {
		t.Fatalf("decode rebound proxy inventory response: %v", err)
	}
	if inventory.Error != "model inventory unavailable" {
		t.Fatalf("rebound proxy error = %q, want model inventory unavailable", inventory.Error)
	}
}

func TestBrokerProxySurvivesRejectedSettings(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"models":[{"name":"synthetic-model"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer target.Close()
	targetPort := portOfURL(t, target.URL)

	// Hold both ephemeral ports during allocation so they cannot collide.
	origLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	origProxyPort := origLn.Addr().(*net.TCPAddr).Port
	foreignLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = origLn.Close()
		t.Fatal(err)
	}
	defer foreignLn.Close()
	foreignPort := foreignLn.Addr().(*net.TCPAddr).Port
	_ = origLn.Close()

	root := t.TempDir()
	clusterParent := filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(clusterParent, 0o700); err != nil {
		t.Fatal(err)
	}
	cluster := filepath.Join(clusterParent, "cluster")
	base := root
	if runtime.GOOS == "darwin" {
		base = filepath.Join(root, "Library", "Application Support")
	}
	store := filepath.Join(base, "Nvidia Corporation", "Personal AI Router")
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "proxy-port.json"), []byte(fmt.Sprintf(`{"port":%d}`, origProxyPort)), 0o600); err != nil {
		t.Fatal(err)
	}

	// Each broker's cleanup is registered once, immediately after it starts and
	// before any check can fail, so a fatal path still runs it. That cleanup
	// closes the broker's stdin, waits, and kills only the broker process if it
	// does not exit in time; it does not guarantee that the broker's workers or
	// other descendants are stopped. The returned stop runs the same once-only
	// cleanup, preserving the deliberate restart below.
	startIsolated := func() (io.WriteCloser, <-chan jsonrpc.Message, func()) {
		stdin, msgs, stderr, cleanup := startBrokerWithDirsAndEnv(t, root, cluster, []string{"OLLAMA_HOST="},
			"--proxy-path", proxyBin,
			"--engine-manager-path", engineMgrBin,
		)
		var once sync.Once
		stop := func() { once.Do(cleanup) }
		t.Cleanup(stop)
		go func() {
			for range stderr {
			}
		}()
		waitForMethod(t, msgs, "app:ready", 15*time.Second)
		if got := waitRoutingProxyReady(t, stdin, msgs, "proxy"); got != origProxyPort {
			t.Fatalf("proxy started on %d, want %d", got, origProxyPort)
		}
		return stdin, msgs, stop
	}

	selectSyntheticTarget := func(stdin io.Writer, msgs <-chan jsonrpc.Message, baseID int) {
		add := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"proxy:node/add-manual","params":{"id":"fake-ollama","host":"127.0.0.1","port":%d,"addresses":["127.0.0.1"],"models":["synthetic-model"]}}`, baseID, targetPort)
		writeRawFrame(t, stdin, add)
		if resp := waitForResponseID(t, msgs, baseID, 5*time.Second); resp.Error != nil {
			t.Fatalf("proxy:node/add-manual failed: code %d", resp.Error.Code)
		}
		sel := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"proxy:node/select","params":{"id":"fake-ollama"}}`, baseID+1)
		writeRawFrame(t, stdin, sel)
		if resp := waitForResponseID(t, msgs, baseID+1, 5*time.Second); resp.Error != nil {
			t.Fatalf("proxy:node/select failed: code %d", resp.Error.Code)
		}
	}

	assertProxyServesModel := func(phase string) {
		t.Helper()
		client := &http.Client{Timeout: 5 * time.Second}
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/tags", origProxyPort))
		if err != nil {
			t.Fatalf("%s: GET proxy /api/tags failed", phase)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("%s: read /api/tags body failed", phase)
		}
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "synthetic-model") {
			t.Fatalf("%s: GET proxy /api/tags = %d, want 200 listing the synthetic model", phase, resp.StatusCode)
		}
	}

	type settingsConfig struct {
		ServerPort int    `json:"serverPort"`
		ProxyPort  int    `json:"proxyPort"`
		LaunchText string `json:"launchText"`
	}
	type settingsSnapshot struct {
		Revision           uint64         `json:"revision"`
		AppliedRevision    uint64         `json:"appliedRevision"`
		Phase              string         `json:"phase"`
		RequestID          string         `json:"requestId"`
		Settings           settingsConfig `json:"settings"`
		EffectiveProxyPort int            `json:"effectiveProxyPort"`
		Editable           bool           `json:"editable"`
		Reason             string         `json:"reason"`
	}

	getSettings := func(stdin io.Writer, msgs <-chan jsonrpc.Message, id int) settingsSnapshot {
		sendLine(t, stdin, map[string]any{"jsonrpc": "2.0", "id": id, "method": "engine:get-settings", "params": map[string]string{"engine": "ollama"}})
		resp := waitForResponseID(t, msgs, id, 10*time.Second)
		if resp.Error != nil {
			t.Fatalf("engine:get-settings failed: code %d", resp.Error.Code)
		}
		var snap settingsSnapshot
		if err := json.Unmarshal(resp.Result, &snap); err != nil {
			t.Fatal("settings snapshot could not be decoded")
		}
		return snap
	}

	stdin, msgs, stop := startIsolated()
	selectSyntheticTarget(stdin, msgs, 100)
	assertProxyServesModel("before rejection")

	// A serving proxy can precede the broker's startup port check.
	id := 110
	deadline := time.Now().Add(15 * time.Second)
	snap := getSettings(stdin, msgs, id)
	for !snap.Editable && snap.Reason == brokerPortSetupInProgress {
		time.Sleep(min(100*time.Millisecond, time.Until(deadline)))
		if !time.Now().Before(deadline) {
			t.Fatalf("ollama settings not editable: %s", snap.Reason)
		}
		id++
		snap = getSettings(stdin, msgs, id)
	}
	if snap.Settings.ProxyPort != origProxyPort || snap.EffectiveProxyPort != origProxyPort {
		t.Fatalf("initial proxy ports configured=%d effective=%d, want %d", snap.Settings.ProxyPort, snap.EffectiveProxyPort, origProxyPort)
	}
	if !snap.Editable {
		t.Fatal("ollama settings not editable in isolated environment")
	}

	const rejectedRequestID = "reject-occupied-listener"
	candidate := snap.Settings
	candidate.ProxyPort = foreignPort
	id++
	sendLine(t, stdin, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "engine:preview-settings",
		"params": map[string]any{
			"engine":           "ollama",
			"expectedRevision": snap.Revision,
			"settings":         candidate,
		},
	})
	previewResp := waitForResponseID(t, msgs, id, 10*time.Second)
	if previewResp.Error != nil {
		t.Fatalf("engine:preview-settings errored: code %d", previewResp.Error.Code)
	}
	var preview struct {
		Errors map[string]string `json:"errors"`
	}
	if err := json.Unmarshal(previewResp.Result, &preview); err != nil {
		t.Fatal("preview could not be decoded")
	}
	if !strings.Contains(preview.Errors["ports"], "already in use") {
		t.Fatalf("expected a ports error for occupied listener %d", foreignPort)
	}

	id++
	sendLine(t, stdin, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "engine:apply-settings",
		"params": map[string]any{
			"engine":           "ollama",
			"expectedRevision": snap.Revision,
			"requestId":        rejectedRequestID,
			"settings":         candidate,
		},
	})
	applyResp := waitForResponseID(t, msgs, id, 10*time.Second)
	if applyResp.Error == nil || !strings.Contains(applyResp.Error.Message, "already in use") {
		t.Fatalf("expected apply rejection for occupied port %d (rpc error present=%v)", foreignPort, applyResp.Error != nil)
	}

	if ready, port := proxyStatus(t, stdin, msgs, id+1); !ready || port != origProxyPort {
		t.Fatalf("proxy binding changed after rejection: ready=%v port=%d want=%d", ready, port, origProxyPort)
	}
	assertProxyServesModel("after rejection")

	journalBytes, err := os.ReadFile(filepath.Join(clusterParent, "engine-settings-operations.json"))
	if err != nil {
		t.Fatal("settings journal could not be read")
	}
	var journal map[string]struct {
		Snapshot settingsSnapshot          `json:"snapshot"`
		Receipts map[string]map[string]any `json:"receipts"`
	}
	if err := json.Unmarshal(journalBytes, &journal); err != nil {
		t.Fatal("settings journal could not be decoded")
	}
	record, ok := journal["ollama"]
	if !ok {
		t.Fatal("settings journal has no ollama record")
	}
	if record.Snapshot.Settings.ProxyPort != origProxyPort {
		t.Fatalf("journal persisted proxy port %d, want %d", record.Snapshot.Settings.ProxyPort, origProxyPort)
	}
	if record.Snapshot.Revision != snap.Revision || record.Snapshot.AppliedRevision != snap.AppliedRevision || record.Snapshot.Phase != snap.Phase {
		t.Fatalf("rejected apply advanced the journal: revision %d->%d applied %d->%d phase %q->%q",
			snap.Revision, record.Snapshot.Revision, snap.AppliedRevision, record.Snapshot.AppliedRevision, snap.Phase, record.Snapshot.Phase)
	}
	if _, recorded := record.Receipts[rejectedRequestID]; recorded || record.Snapshot.RequestID == rejectedRequestID {
		t.Fatal("journal recorded a receipt for the rejected request")
	}

	stop()

	// This restart proves only that the original proxy keeps serving after a
	// rejected move onto a foreign listener; the effective-listener rule itself
	// is covered by the broker's settings harness.
	stdin2, msgs2, _ := startIsolated()
	snap2 := getSettings(stdin2, msgs2, 120)
	if snap2.Settings.ProxyPort != origProxyPort || snap2.EffectiveProxyPort != origProxyPort {
		t.Fatalf("proxy ports across restart configured=%d effective=%d, want %d", snap2.Settings.ProxyPort, snap2.EffectiveProxyPort, origProxyPort)
	}
	selectSyntheticTarget(stdin2, msgs2, 121)
	assertProxyServesModel("after restart")
}

// workerHealthStatus is the public broker lifecycle contract, independent of
// worker domain status and the errors datastore.
type workerHealthStatus struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	PID       int    `json:"pid"`
	LastError string `json:"lastError"`
	Healthy   *bool  `json:"healthy"`
}

func waitWorkerState(t *testing.T, msgs <-chan jsonrpc.Message, name, state string, timeout time.Duration) workerHealthStatus {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case msg, ok := <-msgs:
			if !ok {
				t.Fatal("broker stream closed")
			}
			if msg.Method != "workers:update" {
				continue
			}
			var snapshot struct {
				Workers []workerHealthStatus `json:"workers"`
			}
			if err := json.Unmarshal(msg.Params, &snapshot); err != nil {
				t.Fatal(err)
			}
			for _, status := range snapshot.Workers {
				if status.Name == name && status.State == state {
					if status.Healthy == nil || (state != "running" && *status.Healthy) {
						t.Fatalf("invalid health proof for %s in workers:update: %+v", name, status)
					}
					return status
				}
			}
		case <-timer.C:
			t.Fatalf("worker %s never reached %s", name, state)
		}
	}
}

func waitWorkerRunning(t *testing.T, stdin io.Writer, msgs <-chan jsonrpc.Message, name string) workerHealthStatus {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for id := 10000; ; id++ {
		sendReq(t, stdin, id, "workers:get-status")
		response := waitForResponseID(t, msgs, id, time.Second)
		var snapshot struct {
			Workers []workerHealthStatus `json:"workers"`
		}
		if err := json.Unmarshal(response.Result, &snapshot); err != nil {
			t.Fatal(err)
		}
		for _, s := range snapshot.Workers {
			if s.Name == name && s.State == "running" && s.PID != 0 {
				return s
			}
		}
		select {
		case <-deadline.C:
			t.Fatalf("worker %s never published a running PID", name)
		case <-tick.C:
		}
	}
}

func signalWorker(t *testing.T, pid int, signal string) {
	t.Helper()
	if output, err := testCommand(t, "kill", "-"+signal, strconv.Itoa(pid)).CombinedOutput(); err != nil {
		t.Fatalf("kill -%s %d: %v %s", signal, pid, err, output)
	}
}

func TestEveryWorkerPublishesHealthProof(t *testing.T) {
	stdin, msgs, _, cleanup := startBrokerWith(t, "--worker-health-interval", "1s",
		"--errors-path", errorsBin, "--settings-path", nodeSettingsBin,
		"--engine-manager-path", engineMgrBin, "--node-info-path", nodeInfoBin,
		"--proxy-path", proxyBin, "--lmstudio-proxy-path", lmstudioProxyBin,
		"--omlx-proxy-path", omlxProxyBin, "--llamacpp-proxy-path", llamacppProxyBin,
		"--workload-manager-path", workloadMgrBin, "--manual-nodes-path", manualNodesBin,
		"--cluster-manager-path", clusterMgrBin, "--scheduler-path", schedulerBin)
	t.Cleanup(cleanup)
	waitForMethod(t, msgs, "app:ready", 10*time.Second)
	deadline := time.Now().Add(10 * time.Second)
	want := []string{"scanner", "errors", "settings", "engine-manager", "node-info", "proxy",
		"lmstudio-proxy", "omlx-proxy", "llamacpp-proxy", "workload-manager", "manual-nodes", "cluster-manager", "scheduler"}
	for id := 10000; ; id++ {
		sendReq(t, stdin, id, "workers:get-status")
		response := waitForResponseID(t, msgs, id, time.Second)
		var snapshot struct {
			Workers []workerHealthStatus `json:"workers"`
		}
		if err := json.Unmarshal(response.Result, &snapshot); err != nil {
			t.Fatal(err)
		}
		if len(snapshot.Workers) != len(want) {
			t.Fatalf("got %d workers, want %d", len(snapshot.Workers), len(want))
		}
		var unproven []string
		for i, worker := range snapshot.Workers {
			if worker.Name != want[i] || worker.Healthy == nil {
				t.Fatalf("invalid snapshot row for %s: %+v", want[i], worker)
			}
			if worker.State != "running" || !*worker.Healthy {
				unproven = append(unproven, worker.Name)
			}
		}
		if len(unproven) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("workers without a successful probe: %v", unproven)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestHungSchedulerRestarts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix-only SIGSTOP/SIGCONT worker supervision proof")
	}
	stdin, msgs, _, cleanup := startBrokerWith(t, "--worker-health-interval", "1s", "--scheduler-path", schedulerBin)
	t.Cleanup(cleanup)
	waitForMethod(t, msgs, "app:ready", 10*time.Second)
	old := waitWorkerRunning(t, stdin, msgs, "scheduler").PID
	signalWorker(t, old, "STOP")
	t.Cleanup(func() { _ = testCommand(t, "kill", "-CONT", strconv.Itoa(old)).Run() })
	waitWorkerState(t, msgs, "scheduler", "degraded", 8*time.Second)
	waitWorkerState(t, msgs, "scheduler", "restarting", 10*time.Second)
	status := waitWorkerState(t, msgs, "scheduler", "running", 5*time.Second)
	if status.PID == 0 || status.PID == old {
		t.Fatalf("replacement PID = %d, old = %d", status.PID, old)
	}
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		if testCommand(t, "kill", "-0", strconv.Itoa(old)).Run() != nil {
			break
		}
		select {
		case <-deadline.C:
			t.Fatalf("old PID %d not reaped", old)
		case <-tick.C:
		}
	}
}

func TestHungEngineManagerOnlyDegrades(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix-only SIGSTOP/SIGCONT worker supervision proof")
	}
	stdin, msgs, _, cleanup := startBrokerWith(t, "--worker-health-interval", "1s", "--engine-manager-path", engineMgrBin)
	t.Cleanup(cleanup)
	waitForMethod(t, msgs, "app:ready", 10*time.Second)
	pid := waitWorkerRunning(t, stdin, msgs, "engine-manager").PID
	var snapshot struct {
		Workers []workerHealthStatus `json:"workers"`
	}
	signalWorker(t, pid, "STOP")
	t.Cleanup(func() { _ = testCommand(t, "kill", "-CONT", strconv.Itoa(pid)).Run() })
	waitWorkerState(t, msgs, "engine-manager", "degraded", 8*time.Second)
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	id := 910
	for monitoring := true; monitoring; {
		select {
		case <-timer.C:
			monitoring = false
		case <-tick.C:
			sendReq(t, stdin, id, "workers:get-status")
			response := waitForResponseID(t, msgs, id, 2*time.Second)
			id++
			if err := json.Unmarshal(response.Result, &snapshot); err != nil {
				t.Fatal(err)
			}
			for _, s := range snapshot.Workers {
				if s.Name == "engine-manager" && (s.State != "degraded" || s.PID != pid) {
					t.Fatalf("hung engine-manager restarted: %+v", s)
				}
			}
		}
	}
	signalWorker(t, pid, "CONT")
	if status := waitWorkerState(t, msgs, "engine-manager", "running", 5*time.Second); !*status.Healthy {
		t.Fatal("recovered engine-manager did not publish health proof")
	}
}

func TestMissingWorkerThenRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix-only executable-copy worker supervision proof")
	}
	workDir := t.TempDir()
	stdin, msgs, _, cleanup := startSupervisedBrokerInDir(t, workDir, t.TempDir(), t.TempDir(), nil, "--worker-health-interval", "1s")
	t.Cleanup(cleanup)
	waitForMethod(t, msgs, "app:ready", 10*time.Second)
	sendReq(t, stdin, 903, "workers:get-status")
	response := waitForResponseID(t, msgs, 903, 5*time.Second)
	var snapshot struct {
		Workers []workerHealthStatus `json:"workers"`
	}
	if err := json.Unmarshal(response.Result, &snapshot); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range snapshot.Workers {
		if s.Name == "manual-nodes" {
			found = true
			if s.State != "missing" || s.PID != 0 || s.LastError == "" || s.Healthy == nil || *s.Healthy {
				t.Fatalf("missing status = %+v", s)
			}
		}
	}
	if !found {
		t.Fatal("manual-nodes missing from inventory")
	}
	data, err := os.ReadFile(manualNodesBin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "nvpair-manual-nodes"), data, 0700); err != nil {
		t.Fatal(err)
	}
	sendLine(t, stdin, map[string]any{"jsonrpc": "2.0", "id": 904, "method": "workers:restart", "params": map[string]string{"name": "manual-nodes"}})
	status := waitWorkerState(t, msgs, "manual-nodes", "running", 5*time.Second)
	if status.PID == 0 {
		t.Fatal("restarted worker PID missing")
	}
}

// TestBrokerManualNodeMergedIntoDiscovery adds a manual node through the
// broker and asserts it surfaces in the shared discovery snapshot.
func TestBrokerManualNodeMergedIntoDiscovery(t *testing.T) {
	const nodeName = "xproc-manual-merge-1"

	stdin, msgs, _, cleanup := startBrokerWith(t, "--manual-nodes-path", manualNodesBin)
	t.Cleanup(cleanup)

	waitForMethod(t, msgs, "app:ready", 10*time.Second)

	// Add a manual node with a unique name (which becomes its id) at a
	// loopback address so the probe resolves quickly whether or not a
	// local service answers.
	addReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":800,"method":"node/add","params":{"address":"127.0.0.1","name":%q}}`, nodeName) + "\n"
	if _, err := stdin.Write([]byte(addReq)); err != nil {
		t.Fatalf("write node/add: %v", err)
	}

	// Poll discovery:get-nodes until the manual node's id appears (the
	// node/discovered event fires after the first probe completes).
	deadline := time.After(20 * time.Second)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	reqID := 801
	sendReq(t, stdin, reqID, "discovery:get-nodes")
	for {
		select {
		case msg, ok := <-msgs:
			if !ok {
				t.Fatal("broker stream closed before the manual node appeared")
			}
			if msg.Method == "" && msg.ID != nil {
				var res availableNodesResult
				if json.Unmarshal(msg.Result, &res) == nil && containsNode(res.Nodes, nodeName) {
					t.Logf("manual node %q present in discovery snapshot", nodeName)
					return
				}
			}
		case <-ticker.C:
			reqID++
			sendReq(t, stdin, reqID, "discovery:get-nodes")
		case <-deadline:
			t.Fatalf("timed out waiting for manual node %q in discovery:get-nodes", nodeName)
		}
	}
}
