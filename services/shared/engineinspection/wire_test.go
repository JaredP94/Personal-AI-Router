// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package engineinspection

import (
	"encoding/json"
	"strings"
	"testing"
)

const validSnapshot = `{"instanceId":"e6f09cec-7aff-405a-8089-cc24b5e31a33","revision":9007199254740991,"entries":[{"engine":"ollama","state":"unknown","reason":"no-proof","bundleVersion":"v0.40.15"},{"engine":"llamacpp","state":"blocked","reason":"archive-verification-required","installedVersion":"b18446744073709551615"},{"engine":"lmstudio","state":"blocked","reason":"guidance-only"},{"engine":"omlx","state":"blocked","reason":"vendor-managed","bundleVersion":"v0.1.2"}]}`

func TestWireSnapshotPreservesTypedFields(t *testing.T) {
	s := DecodeSnapshotFields(DecodeObject(json.RawMessage(validSnapshot)))
	if s == nil || s.InstanceID != "e6f09cec-7aff-405a-8089-cc24b5e31a33" || s.Revision != 9007199254740991 ||
		s.Entries[0] != (Entry{Engine: "ollama", State: "unknown", Reason: "no-proof", BundleVersion: "v0.40.15"}) ||
		s.Entries[1].InstalledVersion != "b18446744073709551615" || s.Entries[2].BundleVersion != "" || s.Entries[3].BundleVersion != "v0.1.2" {
		t.Fatal("wire snapshot did not preserve validated fields")
	}
}

func TestWireSnapshotRejectsInvalidFields(t *testing.T) {
	for _, tc := range []struct{ name, old, replacement string }{
		{"uppercase-instance", "e6f09cec", "E6F09CEC"},
		{"non-v4-instance", "405a", "505a"},
		{"non-rfc-variant", "8089", "7089"},
		{"zero-revision", "9007199254740991", "0"},
		{"unsafe-revision", "9007199254740991", "9007199254740992"},
		{"fractional-revision", "9007199254740991", "1.0"},
		{"missing-entry", `,{"engine":"omlx","state":"blocked","reason":"vendor-managed","bundleVersion":"v0.1.2"}`, ""},
		{"wrong-engine-position", `"engine":"ollama"`, `"engine":"omlx"`},
		{"unknown-state", `"unknown"`, `"unrecognized"`},
		{"mismatched-reason", `"no-proof"`, `"same-artifact"`},
		{"unknown-entry-key", `"bundleVersion":"v0.40.15"`, `"extra":"v0.40.15"`},
		{"escaped-duplicate-key", `"state":"unknown"`, `"state":"unknown","st\u0061te":"unknown"`},
		{"null-label", `"v0.40.15"`, `null`},
		{"empty-label", `"v0.40.15"`, `""`},
		{"noncanonical-label", `"v0.40.15"`, `"v0.040.15"`},
		{"label-build-suffix", `"v0.40.15"`, `"v0.40.15+extra"`},
		{"label-overflow", `"b18446744073709551615"`, `"b18446744073709551616"`},
		{"zero-archive-build", `"b18446744073709551615"`, `"b0"`},
		{"version-on-guidance-engine", `"guidance-only"`, `"guidance-only","bundleVersion":"v0.1.0"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Replace(validSnapshot, tc.old, tc.replacement, 1)
			if raw == validSnapshot || DecodeSnapshotFields(DecodeObject(json.RawMessage(raw))) != nil {
				t.Fatal("invalid snapshot was not rejected")
			}
		})
	}
}

func TestWireObjectRejectsMalformedOrUnboundedInput(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"array", `[]`}, {"null", `null`}, {"trailing", `{} {}`},
		{"duplicate", `{"revision":1,"revisio\u006e":2}`},
		{"oversized", strings.Repeat(" ", 8*1024) + `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if DecodeObject(json.RawMessage(tc.raw)) != nil {
				t.Fatal("invalid object was not rejected")
			}
		})
	}
}
