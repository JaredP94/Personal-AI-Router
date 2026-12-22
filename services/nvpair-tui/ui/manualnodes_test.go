// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"strings"
	"testing"
)

func TestManualPairPersistsBeforeInviting(t *testing.T) {
	w := newInviteWire(t)
	v := newManualView(w.client)
	v.SetSize(100, 24)
	v.Update(engineKey("a"))
	v.Update(engineKey("  Workstation.tail.example  "))
	saved := w.request(t, v.Update(enterInviteKey), "node/add", `{"address":"Workstation.tail.example","kind":"pair"}`, `{"id":"manual:Workstation.tail.example","kind":"pair"}`)
	invite := v.Update(saved)
	result := w.request(t, invite, "cluster:invite-node", `{"address":"Workstation.tail.example"}`, pendingResult("inv-saved", outcomePinA))
	v.Update(result)
	if !strings.Contains(v.View(), outcomePinA) {
		t.Fatal("saved pair PIN not shown")
	}
}

func TestManualEngineChoiceIsExplicitAndDoesNotPair(t *testing.T) {
	w := newInviteWire(t)
	v := newManualView(w.client)
	v.SetSize(100, 24)
	v.Update(engineKey("e"))
	if !strings.Contains(v.View(), "trusts no PAIR claims") {
		t.Fatal("engine bypass not explained")
	}
	v.Update(engineKey("engine.example"))
	saved := w.request(t, v.Update(enterInviteKey), "node/add", `{"address":"engine.example","kind":"engine"}`, `{"id":"manual:engine.example","kind":"engine"}`)
	if _, ok := saved.(manualActionMsg); !ok {
		t.Fatal("engine triggered pairing")
	}
}

func TestManualViewListsOnlyConfiguredEntriesWithIntent(t *testing.T) {
	v := newManualView(nil)
	v.SetSize(100, 24)
	v.setNodes([]manualNode{{ID: "auto", FromCluster: true}, {ID: "overlay", Kind: "pair", Address: "overlay.example", IdentityVerification: "unverified"}, {ID: "engine", Kind: "engine", IdentityVerification: "manual"}})
	if len(v.nodes) != 2 || !strings.Contains(v.View(), "unverified") || !strings.Contains(v.View(), "engine / manual") {
		t.Fatalf("manual listing = %s", v.View())
	}
}
