// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestEngineConfirmedLocalActionsDoNotRetargetPeer(t *testing.T) {
	for _, k := range []string{"e", "u"} {
		t.Run(k, func(t *testing.T) {
			v, c := localEditableEngine(t)
			v.Update(engineKey(k))
			if k == "e" {
				v.input.SetValue("2345")
				v.Update(enterKey())
			}
			// A programmatic target replacement while the confirmation is open must
			// not rewrite the captured local request or populate the peer with its reply.
			v.target = "peer-uuid"
			v.order = nil
			v.byName = map[string]engineStatus{}
			v.status = "peer selected"
			cmd := v.Update(engineKey("y"))
			if cmd == nil {
				t.Fatal("frozen local confirmation lost")
			}
			var result tea.Msg
			switch k {
			case "e":
				result = engineRequest(t, cmd, c, "engine:set-port", `{"engine":"custom","port":2345}`, `{"engine":"custom","port":2345}`)
			case "u":
				result = engineRequest(t, cmd, c, "engine:uninstall", `{"engine":"custom"}`, `{"engine":"custom"}`)
			}
			if cmd := v.Update(result); cmd != nil || v.status != "peer selected" || len(v.order) != 0 {
				t.Fatalf("local result contaminated peer: %s %v", v.status, v.order)
			}
		})
	}
}
