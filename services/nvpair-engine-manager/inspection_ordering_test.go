// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
)

func TestInspectionOrdering(t *testing.T) {
	for _, tc := range []struct {
		engine, a, b string
		order        int
		ok           bool
	}{
		{"ollama", "v0.9.9", "v0.10.0", -1, true},
		{"ollama", "v7.0.0", "v6.300.400", 1, true},
		{"ollama", "v18446744073709551615.0.0", "v18446744073709551615.0.0", 0, true},
		{"ollama", "v18446744073709551616.0.0", "v1.0.0", 0, false},
		{"ollama", "v0.10.00", "v0.10.0", 0, false},
		{"ollama", "v1.2.3+local", "v1.2.3", 0, false},
		{"ollama", "v1.2.3-rc1", "v1.2.3", 0, false},
		{"ollama", "v1.+2.3", "v1.2.3", 0, false},
		{"ollama", "v1. 2.3", "v1.2.3", 0, false},
		{"ollama", "1.2.3", "v1.2.3", 0, false},
		{"ollama", "v1.2", "v1.2.3", 0, false},
		{"llamacpp", "b9", "b10", -1, true},
		{"llamacpp", "b0", "b10", 0, false},
		{"llamacpp", "b01", "b10", 0, false},
		{"llamacpp", "b18446744073709551616", "b10", 0, false},
		{"omlx", "v1.2.3", "v1.2.3", 0, false},
	} {
		if order, ok := compareBuilds(tc.engine, tc.a, tc.b); order != tc.order || ok != tc.ok {
			t.Errorf("build comparison: %s %s %s", tc.engine, tc.a, tc.b)
		}
	}

	a, b, c, d := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 64)
	scope := inspectionFamily{"ollama", "linux/arm64", "synthetic"}
	other := inspectionFamily{"ollama", "linux/arm64", "other"}
	archive := inspectionFamily{"llamacpp", "darwin/arm64", "synthetic"}
	books := []inspectionBuild{
		{scope, a, "v0.9.9", inspectionHistory}, {scope, b, "v0.10.0", inspectionEligible},
		{scope, c, "v0.10.0", inspectionEligible}, {scope, d, "v99.0.0", inspectionWithdrawn},
		{other, b, "v0.1.0", inspectionEligible}, {archive, a, "b9", inspectionHistory}, {archive, b, "b10", inspectionEligible},
	}
	for _, tc := range []struct {
		name                   string
		family                 inspectionFamily
		installed, target      string
		reviewed               bool
		state, reason, version string
	}{
		{"same", scope, b, b, true, "current", "same-artifact", "v0.10.0"},
		{"repack", scope, c, b, true, "blocked", "repack", "v0.10.0"},
		{"older", scope, a, b, true, "available", "reviewed-newer", "v0.9.9"},
		{"newer", scope, b, a, true, "blocked", "unreviewed", "v0.10.0"},
		{"newer versus eligible", scope, b, strings.Repeat("e", 64), true, "newer-than-bundle", "no-downgrade", "v0.10.0"},
		{"no digest", scope, "", b, true, "unknown", "unmapped", ""},
		{"malformed digest", scope, "not-a-digest", b, true, "unknown", "unmapped", ""},
		{"unknown digest", scope, strings.Repeat("f", 64), b, true, "unknown", "unmapped", ""},
		{"withdrawn", scope, d, b, true, "blocked", "withdrawn", "v99.0.0"},
		{"withdrawn target", scope, b, d, true, "blocked", "withdrawn", "v0.10.0"},
		{"unreviewed target", scope, a, b, false, "blocked", "unreviewed", "v0.9.9"},
		{"different variant", other, a, b, true, "unknown", "unmapped", ""},
		{"signature outstanding", archive, a, b, true, "blocked", "archive-verification-required", "b9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := append(append([]inspectionBuild(nil), books...), inspectionBuild{scope, strings.Repeat("e", 64), "v0.1.0", inspectionEligible})
			row := classifyInspectionBuild(inspectionEntry{Engine: tc.family.engine}, tc.family, tc.installed, tc.target, tc.reviewed, data)
			if row.State != tc.state || row.Reason != tc.reason || row.InstalledVersion != tc.version {
				t.Errorf("got %s/%s; want %s/%s", row.State, row.Reason, tc.state, tc.reason)
			}
		})
	}
	for _, fixture := range [][]inspectionBuild{
		append(append([]inspectionBuild(nil), books...), books[0]),
		{{scope, a, "v0.09.9", inspectionHistory}},
	} {
		if row := classifyInspectionBuild(inspectionEntry{Engine: "ollama"}, scope, a, b, true, fixture); row.Reason != "unmapped" || row.InstalledVersion != "" {
			t.Error("ambiguous or invalid mapping was accepted")
		}
	}
}
