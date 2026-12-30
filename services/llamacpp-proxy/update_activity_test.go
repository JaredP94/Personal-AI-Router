// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net"
	"testing"
	"time"

	"nvpair-shared/clustertrust"
	"nvpair-shared/jsonrpc"
	"nvpair-shared/proxyroutetest"
)

func TestProxyActivity(t *testing.T) {
	proxyroutetest.TestProxyActivity(t, func(t *testing.T, codec *jsonrpc.Codec, mesh *clustertrust.Mesh, ln net.Listener, upstream string) func(*jsonrpc.Message) {
		node := nodeFor(t, "fixture-engine", upstream)
		proxyPort := ln.Addr().(*net.TCPAddr).Port
		p := NewProxy(codec, NewDiscovery(), proxyPort)
		p.mesh = mesh
		if err := p.setLocalBackend(localBackend{Host: "127.0.0.1", Port: node.Port, Healthy: true}); err != nil {
			t.Fatal(err)
		}
		node.Port = proxyPort // the promoted local node advertises the proxy port
		p.discovery.SetSubscribed([]Node{node})
		ctx, cancel := context.WithCancel(context.Background())
		p.serveHTTP(ctx, ln)
		t.Cleanup(func() {
			cancel()
			shutdown, done := context.WithTimeout(context.Background(), time.Second)
			defer done()
			p.shutdown(shutdown)
		})
		return p.handleMessage
	})
}
