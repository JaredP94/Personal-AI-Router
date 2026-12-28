// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	settings "nvpair-shared/enginesettings"
)

func TestGetLaunchRefreshesAdoptedEngine(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		running, adopted         bool
		wantRunning, wantAdopted bool
		wantEditable             bool
		wantRequests             int32
	}{
		{name: "closed", running: true, adopted: true, wantEditable: true},
		{name: "serving", running: true, adopted: true, wantRunning: true, wantAdopted: true, wantRequests: 1},
		{name: "no_reply", running: true, adopted: true, wantRunning: true, wantAdopted: true, wantRequests: 1},
		{name: "owned", running: true, wantRunning: true, wantEditable: true},
		{name: "stopped", wantEditable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBlockedReadinessFixture(t)
			switch tc.name {
			case "closed":
				f.closeListener()
			case "no_reply":
				// Leave the handler blocked until the request is canceled.
			default:
				f.releaseProbe()
			}
			st, err := f.executor.state("ollama")
			require.NoError(t, err)
			st.mu.Lock()
			st.running, st.healthy, st.adopted = tc.running, tc.running, tc.adopted
			st.plat.Runtime.EditableLaunch = &EditableLaunch{}
			st.mu.Unlock()

			server, client := net.Pipe()
			defer server.Close()
			defer client.Close()
			manager := NewManager(NewCodec(server), f.executor, nil)
			id := json.RawMessage(`1`)
			// Allow 1 s beyond the 1.5 s probe budget for scheduling and reply
			// overhead, while still catching a wait for the 3 s readiness timeout.
			require.NoError(t, client.SetReadDeadline(time.Now().Add(2500*time.Millisecond)))
			manager.handleMessage(t.Context(), &Message{
				JSONRPC: "2.0", ID: &id, Method: "engine:get-launch", Params: json.RawMessage(`{"engine":"ollama"}`),
			})
			var reply Message
			require.NoError(t, json.NewDecoder(client).Decode(&reply), "get-launch must reply within the probe budget")
			require.Nil(t, reply.Error)
			var launch settings.LaunchState
			require.NoError(t, json.Unmarshal(reply.Result, &launch))
			if launch.Running != tc.wantRunning || launch.Adopted != tc.wantAdopted || launch.Editable != tc.wantEditable {
				t.Errorf("launch running=%t adopted=%t editable=%t; want %t %t %t",
					launch.Running, launch.Adopted, launch.Editable, tc.wantRunning, tc.wantAdopted, tc.wantEditable)
			}
			if got := f.requests.Load(); got != tc.wantRequests {
				t.Fatalf("readiness requests = %d, want %d", got, tc.wantRequests)
			}
			if tc.name == "no_reply" {
				awaitProbeStart(t, f.probeCanceled)
			}
		})
	}
}
