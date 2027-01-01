// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tests

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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

func TestAppInfoBetweenPairedNodes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("alternate pairing listener uses a POSIX exec wrapper")
	}
	// The sender advertises fixed node-info and workload ports. The
	// receiver's proxy uses the standard managed or fallback Ollama port.
	for _, port := range []int{14318, 14320, 11434, 11435} {
		if portBusy(port) {
			t.Skipf("app info test needs default port %d, already in use", port)
		}
	}
	// Give each cluster manager a private listener so neither side of this
	// pairing can reach the system's default pairing port.
	shim := filepath.Join(t.TempDir(), "cluster-manager")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\nexec \"$PAIR_APP_CLUSTER_MANAGER\" --port \"$PAIR_APP_CLUSTER_PORT\" \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	receiverPort := freePort(t)
	workloadShim := filepath.Join(t.TempDir(), "workload-manager")
	if err := os.WriteFile(workloadShim, []byte("#!/bin/sh\nexec \"$PAIR_APP_WORKLOAD_MANAGER\" --port \"$PAIR_APP_WORKLOAD_PORT\" \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	receiverWorkloadPort := freePort(t)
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
	receiverBase := t.TempDir()
	receiver := start(receiverBase, []string{
		"PAIR_APP_CLUSTER_MANAGER=" + clusterMgrBin, "PAIR_APP_CLUSTER_PORT=" + strconv.Itoa(receiverPort),
		"PAIR_APP_WORKLOAD_MANAGER=" + workloadMgrBin, "PAIR_APP_WORKLOAD_PORT=" + strconv.Itoa(receiverWorkloadPort), "OLLAMA_HOST=",
	}, "--cluster-manager-path", shim, "--manual-nodes-path", manualNodesBin,
		"--workload-manager-path", workloadShim, "--proxy-path", proxyBin)
	senderPort := freePort(t)
	sender := start(t.TempDir(), []string{
		"PAIR_APP_CLUSTER_MANAGER=" + clusterMgrBin, "PAIR_APP_CLUSTER_PORT=" + strconv.Itoa(senderPort),
	}, "--cluster-manager-path", shim, "--node-info-path", nodeInfoBin, "--workload-manager-path", workloadMgrBin)
	receiverID := decodeResult[cmNodeID](t, receiver.call("cluster:get-node-id", nil)).NodeUUID
	peer := decodeResult[cmNodeID](t, sender.call("cluster:get-node-id", nil)).NodeUUID
	pairNodes(t, receiver, sender, senderPort, peer)
	receiver.call("discovery:subscribe", nil)
	// Use the real manual address path over loopback, independent of multicast
	// delivery on the test host. No key, proof or node status is injected.
	receiver.call("node/add", map[string]any{"name": "paired-app-sender", "address": "127.0.0.1", "kind": "pair"})

	type row struct {
		HostUUID     string           `json:"hostUuid"`
		IPAddress    string           `json:"ipAddress"`
		Port         int              `json:"port"`
		Trusted      bool             `json:"trusted"`
		Verification string           `json:"identityVerification"`
		App          *noderec.AppInfo `json:"app"`
	}
	find := func(rows []row) (row, bool) {
		for _, n := range rows {
			if n.HostUUID == peer && n.Trusted && n.Verification == "verified" {
				return n, true
			}
		}
		return row{}, false
	}
	readRows := func() []row {
		return decodeResult[struct {
			Nodes []row `json:"nodes"`
		}](t, receiver.call("discovery:get-nodes", nil)).Nodes
	}
	var old row
	for deadline := time.Now().Add(15 * time.Second); ; {
		var ok bool
		old, ok = find(readRows())
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("peer without app info did not become verified")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if old.App != nil || old.IPAddress == "" || old.Port != 14318 {
		t.Fatalf("legacy peer should have a usable address and no app record: %+v", old)
	}
	mesh := clustertrust.Open(filepath.Join(receiverBase, "cluster"))
	mesh.Refresh()
	cfg, ok := mesh.ClientTLSConfig(peer)
	if !ok {
		t.Fatal("real pairing did not establish the sender's pin")
	}
	pairedClient := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg}}
	t.Cleanup(pairedClient.CloseIdleConnections)
	type info struct {
		HostUUID     string `json:"hostUuid"`
		Verification string `json:"identityVerification"`
		PeerMetadata *struct {
			App      *noderec.AppInfo           `json:"app"`
			Services map[noderec.ServiceKey]int `json:"services"`
		} `json:"peerMetadata"`
	}
	readInfo := func(c *http.Client, scheme string) info {
		t.Helper()
		res, err := c.Get(scheme + "://" + net.JoinHostPort(old.IPAddress, strconv.Itoa(old.Port)) + "/v1/node-info")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var payload info
		if err := json.NewDecoder(res.Body).Decode(&payload); err != nil || res.StatusCode != http.StatusOK || payload.HostUUID != peer {
			t.Fatalf("node-info response status=%d host=%q decode error=%v", res.StatusCode, payload.HostUUID, err)
		}
		return payload
	}
	verified := readInfo(pairedClient, "https")
	if verified.Verification != "verified" || verified.PeerMetadata == nil || verified.PeerMetadata.App != nil {
		t.Fatalf("expected old-style authenticated inventory: %+v", verified)
	}
	port := verified.PeerMetadata.Services[noderec.ServiceWorkload]
	if port <= 0 {
		t.Fatal("old-style peer did not advertise a workload route")
	}
	res, err := pairedClient.Post("https://"+net.JoinHostPort(old.IPAddress, strconv.Itoa(port))+"/v1/workloads/events", "application/json",
		strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","method":"workload:started","params":{"workloadInfo":{"id":"app-info-route-check","model":"m","engine":"ollama","state":"running","originatedFrom":%q,"createdAt":1716998400000}}}`, receiverID)))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("old-style peer workload route returned HTTP %d", res.StatusCode)
	}
	assertAppLessWorkloadRelay(t, receiver, sender, receiverID)

	app := noderec.AppInfo{Version: "1.4.0", LatestVersion: "1.5.0", UpdateStep: "failed",
		RemoteUpdates: true, RequestID: strings.Repeat("a", 32), StepReason: "busy"}
	sender.call("app:set-info", app)
	notify := func(m jsonrpc.Message) bool {
		if m.Method != "discovery:nodes-changed" {
			return false
		}
		var rows []row
		if err := json.Unmarshal(m.Params, &rows); err != nil {
			t.Fatal(err)
		}
		n, ok := find(rows)
		return ok && n.App != nil && *n.App == app
	}
	// Poll the paired endpoint separately so any propagation failure identifies
	// the exact gap rather than mistaking failed publishing for a receiver bug.
	for deadline := time.Now().Add(5 * time.Second); ; {
		meta := readInfo(pairedClient, "https").PeerMetadata
		if meta != nil && meta.App != nil && *meta.App == app {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sender did not publish app on the verified endpoint")
		}
		time.Sleep(50 * time.Millisecond)
	}
	public := readInfo(&http.Client{Timeout: 5 * time.Second}, "http")
	if public.Verification != "unverified" || (public.PeerMetadata != nil && public.PeerMetadata.App != nil) {
		t.Fatal("unpaired client saw verified app data")
	}
	awaitChange := func() {
		t.Helper()
		deadline := time.Now().Add(25 * time.Second) // covers the idle probe cadence
		for {
			for _, msg := range receiver.buf {
				if notify(msg) {
					n, ok := find(readRows())
					if !ok || n.App == nil || *n.App != app {
						t.Fatal("discovery snapshot did not match the app change event")
					}
					return
				}
			}
			if time.Now().After(deadline) {
				t.Fatal("verified app missing from receiver's discovery:nodes-changed")
			}
			if _, ok := find(readRows()); !ok {
				t.Fatalf("peer %s stopped being verified after app update", peer)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	awaitChange()

	// A change of the permission alone must reach the other computer too.
	app.RemoteUpdates = false
	sender.call("app:set-info", app)
	awaitChange()
}

// Prove that the receiver's broker passed the App-less route to its real
// workload worker: only that worker can broadcast this local proxy request
// to the other broker. The direct pinned HTTP check above cannot prove this.
func assertAppLessWorkloadRelay(t *testing.T, receiver, sender *cmProc, receiverID string) {
	t.Helper()
	const model = "app-less-relay-model"
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"done":true}`)
	}))
	defer ollama.Close()
	host, portString, err := net.SplitHostPort(ollama.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		t.Fatal(err)
	}

	var proxyPort int
	for deadline := time.Now().Add(10 * time.Second); ; {
		status := decodeResult[struct {
			Ready bool `json:"ready"`
			Port  int  `json:"port"`
		}](t, receiver.call("proxy:get-status", nil))
		if status.Ready && status.Port > 0 {
			proxyPort = status.Port
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("receiver proxy did not become ready")
		}
		time.Sleep(50 * time.Millisecond)
	}
	receiver.call("proxy:node/add-manual", map[string]any{
		"id": "app-less-upstream", "host": host, "port": port, "addresses": []string{host}, "models": []string{model},
	})
	receiver.call("proxy:node/select", map[string]string{"id": "app-less-upstream"})

	client := &http.Client{Timeout: 3 * time.Second}
	url := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(proxyPort)) + "/api/chat"
	for deadline := time.Now().Add(15 * time.Second); ; {
		res, err := client.Post(url, "application/json", strings.NewReader(`{"model":"`+model+`","messages":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("receiver proxy returned HTTP %d", res.StatusCode)
		}
		result := decodeResult[struct {
			Workloads []struct {
				Model          string `json:"model"`
				OriginatedFrom string `json:"originatedFrom"`
			} `json:"workloads"`
		}](t, sender.call("workloads:get-initial", nil))
		for _, workload := range result.Workloads {
			if workload.Model == model && workload.OriginatedFrom == receiverID {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("App-less peer never received the receiver workload broadcast")
		}
		time.Sleep(500 * time.Millisecond)
	}
}
