// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"nvpair-shared/noderec"
	"testing"
)

func TestPeerInventoryAppIsOptional(t *testing.T) {
	const peer = "verified-peer"
	const inventory = `{"hostUuid":"verified-peer","clusterUuid":"verified-peer","telemetryValid":true,"peerMetadata":{"hostUuid":"verified-peer","name":"peer","services":%s,"app":%s}}`
	const ports = `{"ni":14318,"em":14322}`
	valid := noderec.AppInfo{Version: "1.4.0", LatestVersion: "1.5.0", UpdateStep: "installing"}
	for _, tc := range []struct {
		name, app string
		want      *noderec.AppInfo
	}{
		{"valid", `{"version":"1.4.0","latestVersion":"1.5.0","updateStep":"installing"}`, &valid},
		{"number", `42`, nil},
		{"list", `[]`, nil},
		{"string", `"1.4.0"`, nil},
		{"null", `null`, nil},
		{"nonstring-version", `{"version":123}`, nil},
		{"nonstring-latest", `{"version":"1.4.0","latestVersion":[]}`, nil},
		{"nonstring-step", `{"version":"1.4.0","updateStep":true}`, nil},
		{"invalid-version", `{"version":"<b>1.4.0</b>"}`, nil},
		{"invalid-latest", `{"version":"1.4.0","latestVersion":"01.5.0"}`, nil},
		{"invalid-step", `{"version":"1.4.0","updateStep":"unknown"}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got NodeInfoResponse
			if err := json.Unmarshal([]byte(fmt.Sprintf(inventory, ports, tc.app)), &got); err != nil {
				t.Fatalf("inventory decode failed: %v", err)
			}
			meta := got.PeerMetadata
			if got.HostUUID != peer || got.ClusterUUID == nil || *got.ClusterUUID != peer || !got.TelemetryValid ||
				meta == nil || meta.HostUUID != peer || meta.Name != "peer" ||
				meta.Services[noderec.ServiceNodeInfo] != 14318 || meta.Services[noderec.ServiceEngineManager] != 14322 {
				t.Fatalf("core inventory was not preserved: %+v", got)
			}
			if tc.want == nil && meta.App != nil || tc.want != nil && (meta.App == nil || *meta.App != *tc.want) {
				t.Fatalf("app = %+v, want %+v", meta.App, tc.want)
			}
		})
	}
	t.Run("malformed-core", func(t *testing.T) {
		var got NodeInfoResponse
		if err := json.Unmarshal([]byte(fmt.Sprintf(inventory, `{"ni":"14318"}`, `42`)), &got); err == nil {
			t.Fatal("accepted invalid service port")
		}
	})
}
