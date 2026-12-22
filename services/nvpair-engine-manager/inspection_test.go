// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

type inspectionResultFixture struct {
	InstanceID string `json:"instanceId"`
	Revision   uint64 `json:"revision"`
	Entries    []struct {
		Engine           string `json:"engine"`
		State            string `json:"state"`
		Reason           string `json:"reason"`
		InstalledVersion string `json:"installedVersion"`
		BundleVersion    string `json:"bundleVersion"`
	} `json:"entries"`
}

type inspectionDenyTransport struct{ attempts atomic.Int32 }

func (d *inspectionDenyTransport) RoundTrip(*http.Request) (*http.Response, error) {
	d.attempts.Add(1)
	return nil, errors.New("unexpected inspection transport")
}

func inspectionWrite(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal("fixture directory")
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal("fixture file")
	}
}

func inspectionRPC(t *testing.T, e *Executor, params string) Message {
	t.Helper()
	server, client := net.Pipe()
	serverCodec, clientCodec := NewCodec(server), NewCodec(client)
	defer serverCodec.Close()
	defer clientCodec.Close()
	defer server.Close()
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(6 * time.Second))
	m := NewManager(serverCodec, e, nil)
	id := json.RawMessage(`1`)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	go m.handleMessage(ctx, &Message{JSONRPC: "2.0", ID: &id, Method: "engine:inspect-updates", Params: json.RawMessage(params)})
	response, err := clientCodec.Read()
	if err != nil {
		t.Fatal("no inspection response")
	}
	return *response
}

func TestInspectionLegacyOllama(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux managed path fixture")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "ollama", "bin", "ollama")
	sentinel := filepath.Join(root, "unexpected-execution")
	script := "#!/bin/sh\ntouch '" + sentinel + "'\n"
	marker := filepath.Join(root, "ollama", "installed-by-pair.json")
	original := `{"engine":"ollama","installed_at":"2026-01-01T00:00:00Z"}`
	inspectionWrite(t, bin, script, 0700)
	inspectionWrite(t, marker, original, 0600)
	e := NewExecutor(buildRegistry(""), nil, nil, root)
	deny := &inspectionDenyTransport{}
	e.client = &http.Client{Transport: deny}
	msg := inspectionRPC(t, e, `{}`)
	if msg.Error != nil {
		t.Fatalf("RPC code %d", msg.Error.Code)
	}
	var result inspectionResultFixture
	if err := json.Unmarshal(msg.Result, &result); err != nil {
		t.Fatal("invalid snapshot")
	}
	if result.InstanceID == "" || result.Revision == 0 || len(result.Entries) != 4 {
		t.Fatal("missing full snapshot")
	}
	for i, name := range []string{"ollama", "llamacpp", "lmstudio", "omlx"} {
		if result.Entries[i].Engine != name {
			t.Fatal("entry order")
		}
	}
	row := result.Entries[0]
	if row.State != "unknown" || row.Reason != "no-proof" || row.BundleVersion != "v0.40.15" || row.InstalledVersion != "" {
		t.Fatal("legacy marker did not fail closed")
	}
	if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) || deny.attempts.Load() != 0 {
		t.Fatal("unexpected external work")
	}
	for path, want := range map[string]string{bin: script, marker: original} {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Fatal("fixture changed")
		}
	}
}
