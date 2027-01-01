// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tests

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"nvpair-shared/clustertrust"
	"nvpair-shared/jsonrpc"
	"nvpair-shared/noderec"
)

type appUpdateAsked struct {
	RequestID string `json:"requestId"`
	Version   string `json:"version"`
	Local     bool   `json:"local"`
}

// TestAppUpdateBetweenPairedNodes drives a remote update request through two
// real brokers, with the test standing in for the target's desktop app.
func TestAppUpdateBetweenPairedNodes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("alternate listeners use POSIX exec wrappers")
	}
	// The target uses the default inventory and engine route ports. Both
	// engine managers can also probe default engine ports. Skip before
	// starting either broker if any of these ports is already in use.
	for _, port := range []int{14318, 14322, 14323, 11434, 1235, 8082} {
		if portBusy(port) {
			t.Skipf("app update test needs default port %d, already in use", port)
		}
	}
	// Both pairing listeners use private ports. The asker's engine listeners
	// also move so the target can use the advertised defaults.
	shimDir := t.TempDir()
	writeShim := func(name, script string) string {
		path := filepath.Join(shimDir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	clusterShim := writeShim("cluster-manager", `exec "$PAIR_AU_CLUSTER_MANAGER" --port "$PAIR_AU_CLUSTER_PORT" "$@"`)
	engineShim := writeShim("engine-manager", `exec "$PAIR_AU_ENGINE_MANAGER" "$@" --control-port "$PAIR_AU_CONTROL_PORT" --http-port "$PAIR_AU_HTTP_PORT"`)
	start := func(base string, env []string, args ...string) *cmProc {
		in, messages, stderr, stop := startBrokerWithDirsAndEnv(t, base, filepath.Join(base, "cluster"), env, args...)
		t.Cleanup(stop)
		go func() {
			for range stderr {
			}
		}()
		broker := &cmProc{t: t, stdin: in, msgs: messages, nextID: 1}
		broker.waitNotify("app:ready")
		return broker
	}
	askerBase := t.TempDir()
	asker := start(askerBase, []string{
		"PAIR_AU_CLUSTER_MANAGER=" + clusterMgrBin, "PAIR_AU_CLUSTER_PORT=" + strconv.Itoa(freePort(t)),
		"PAIR_AU_ENGINE_MANAGER=" + engineMgrBin, "PAIR_AU_CONTROL_PORT=" + strconv.Itoa(freePort(t)),
		"PAIR_AU_HTTP_PORT=" + strconv.Itoa(freePort(t)),
	}, "--cluster-manager-path", clusterShim, "--manual-nodes-path", manualNodesBin, "--engine-manager-path", engineShim)
	targetPort := freePort(t)
	target := start(t.TempDir(), []string{
		"PAIR_AU_CLUSTER_MANAGER=" + clusterMgrBin, "PAIR_AU_CLUSTER_PORT=" + strconv.Itoa(targetPort),
	}, "--cluster-manager-path", clusterShim, "--node-info-path", nodeInfoBin,
		"--engine-manager-path", engineMgrBin, "--settings-path", nodeSettingsBin)
	targetID := decodeResult[cmNodeID](t, target.call("cluster:get-node-id", nil)).NodeUUID
	pairNodes(t, asker, target, targetPort, targetID)
	asker.call("discovery:subscribe", nil)
	asker.call("node/add", map[string]any{"name": "update-target", "address": "127.0.0.1", "kind": "pair"})
	target.call("app:set-info", noderec.AppInfo{Version: "1.4.0"})

	asked := func(m jsonrpc.Message) bool { return m.Method == "app:update-requested" }
	// ask sends the request without blocking, so the test can answer as the
	// target's desktop app while the call is open.
	ask := func(requestID string) int {
		id := asker.nextID
		asker.nextID++
		data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "engine:remote-update-app",
			"params": map[string]string{"node": targetID, "requestId": requestID, "version": "1.5.0"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := asker.stdin.Write(append(data, '\n')); err != nil {
			t.Fatal(err)
		}
		return id
	}
	answerTo := func(id int) jsonrpc.Message {
		return asker.pump(func(m jsonrpc.Message) bool { return m.Method == "" && idEquals(m.ID, id) }, 40*time.Second)
	}
	decode := func(m jsonrpc.Message) noderec.AppUpdateAnswer {
		return decodeResult[noderec.AppUpdateAnswer](t, m)
	}

	// The permission is off by default. The first answer also proves the asker
	// has found the target.
	var off noderec.AppUpdateAnswer
	for deadline := time.Now().Add(30 * time.Second); ; {
		m := answerTo(ask(strings.Repeat("a", 32)))
		if m.Error == nil {
			off = decode(m)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("asker never reached the target: %s", m.Error.Message)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if off != noderec.NewAppUpdateAnswer(false, noderec.AppUpdateDisabled) {
		t.Fatalf("answer with the permission off = %+v", off)
	}

	target.call("settings/set-remote-app-updates", map[string]bool{"value": true})
	nextQuestion := func(requestID string) {
		t.Helper()
		var question appUpdateAsked
		if err := json.Unmarshal(target.pump(asked, 20*time.Second).Params, &question); err != nil {
			t.Fatal(err)
		}
		if question != (appUpdateAsked{RequestID: requestID, Version: "1.5.0"}) {
			t.Fatalf("desktop was asked %+v", question)
		}
	}
	accepted := noderec.NewAppUpdateAnswer(true, "")

	// A lost reply: the asker's certificate posts, then drops the connection
	// before the desktop answers. The off request above must not have reached
	// the desktop app, so the first question it sees is this one.
	config, ok := clustertrust.Open(filepath.Join(askerBase, "cluster")).ClientTLSConfig(targetID)
	if !ok {
		t.Fatal("the asker does not pin the target")
	}
	lostID := strings.Repeat("d", 32)
	ctx, drop := context.WithCancel(context.Background())
	defer drop()
	post, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://127.0.0.1:14323/v1/app-update",
		strings.NewReader(`{"requestId":"`+lostID+`","version":"1.5.0"}`))
	if err != nil {
		t.Fatal(err)
	}
	dropped := make(chan error, 1)
	go func() {
		res, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: config, DisableKeepAlives: true}}).Do(post)
		if err == nil {
			res.Body.Close()
		}
		dropped <- err
	}()
	nextQuestion(lostID)
	drop()
	if err := <-dropped; err == nil {
		t.Fatal("the reply was not lost")
	}
	target.call("app:update-reply", map[string]any{"requestId": lostID, "accepted": true})
	// The same ID gets the same answer, without a new question.
	if got := decode(answerTo(ask(lostID))); got != accepted {
		t.Fatalf("answer after the lost reply = %+v", got)
	}

	requestID := strings.Repeat("b", 32)
	pending := ask(requestID)
	nextQuestion(requestID)
	target.call("app:update-reply", map[string]any{"requestId": requestID, "accepted": true})
	if got := decode(answerTo(pending)); got != accepted {
		t.Fatalf("answer = %+v", got)
	}
	gate := func() (allowed, busy bool) {
		result := decodeResult[struct {
			Allowed bool `json:"allowed"`
			Busy    bool `json:"busy"`
		}](t, target.call("app:get-update-gate", map[string]string{"requestId": requestID}))
		return result.Allowed, result.Busy
	}
	if allowed, busy := gate(); !allowed || busy {
		t.Fatalf("gate after accepting: allowed=%v busy=%v", allowed, busy)
	}
	// A repeat of an answered request gets the same answer without a new question.
	if got := decode(answerTo(ask(requestID))); got != accepted {
		t.Fatalf("repeat answer = %+v", got)
	}

	// An unpaired client has no certificate the target pins.
	unpaired := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true,
	}}
	res, err := unpaired.Post("https://127.0.0.1:14323/v1/app-update", "application/json",
		strings.NewReader(`{"requestId":"`+strings.Repeat("c", 32)+`","version":"1.5.0"}`))
	if err == nil {
		res.Body.Close()
		t.Fatalf("unpaired client got HTTP %d, want the handshake refused", res.StatusCode)
	}
	// The alert can only come from the target's listener, not from a failed dial.
	if !strings.Contains(err.Error(), "tls: certificate required") {
		t.Fatalf("unpaired client failed for another reason: %v", err)
	}

	target.call("settings/set-remote-app-updates", map[string]bool{"value": false})
	if allowed, _ := gate(); allowed {
		t.Fatal("gate stayed open after the permission was turned off")
	}
	for _, m := range target.buf {
		if asked(m) {
			t.Fatalf("desktop was asked again: %s", m.Params)
		}
	}

	// A run of one, started on the asker and followed through the target's record.
	target.call("settings/set-remote-app-updates", map[string]bool{"value": true})
	type run struct {
		ID    string `json:"id"`
		Nodes []struct {
			NodeID string `json:"nodeId"`
			State  string `json:"state"`
			Reason string `json:"reason"`
		} `json:"nodes"`
		Finished bool `json:"finished"`
	}
	started := decodeResult[run](t, asker.call("app:update-nodes", map[string]any{"nodes": []string{targetID}, "version": "1.5.0"}))
	var question appUpdateAsked
	if err := json.Unmarshal(target.pump(asked, 20*time.Second).Params, &question); err != nil {
		t.Fatal(err)
	}
	if question.Version != "1.5.0" || question.RequestID == requestID || question.RequestID == lostID {
		t.Fatalf("desktop was asked %+v by the run", question)
	}
	target.call("app:update-reply", map[string]any{"requestId": question.RequestID, "accepted": true})
	target.call("app:set-info", noderec.AppInfo{Version: "1.4.0", UpdateStep: "installing", RequestID: question.RequestID})
	target.call("app:set-info", noderec.AppInfo{Version: "1.5.0", RequestID: question.RequestID})
	var ended run
	asker.pump(func(m jsonrpc.Message) bool {
		if m.Method != "app:update-run" {
			return false
		}
		if err := json.Unmarshal(m.Params, &ended); err != nil {
			t.Fatal(err)
		}
		return ended.Finished
	}, time.Minute)
	if ended.ID != started.ID || len(ended.Nodes) != 1 || ended.Nodes[0].NodeID != targetID || ended.Nodes[0].State != "updated" {
		t.Fatalf("run ended as %+v", ended)
	}
}
