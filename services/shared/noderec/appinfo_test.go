// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package noderec

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPeerMetadataOmittedAppResetsReusedTarget(t *testing.T) {
	var metadata PeerMetadataParams
	if err := json.Unmarshal([]byte(`{"app":{"version":"1.4.0"}}`), &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata.App == nil || metadata.App.Version != "1.4.0" {
		t.Fatalf("valid record was not decoded: %+v", metadata.App)
	}
	if err := json.Unmarshal([]byte(`{}`), &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata.App != nil {
		t.Fatalf("omitted app retained a previous record: %+v", metadata.App)
	}
}

func TestValidAppInfo(t *testing.T) {
	for _, step := range []string{"", "downloading", "installing", "failed"} {
		in := AppInfo{Version: "1.4.0", LatestVersion: "10.24.31", UpdateStep: step}
		got := ValidAppInfo(&in)
		if got == nil || *got != in || got == &in {
			t.Errorf("step %q: want equal, independent copy; got %+v", step, got)
		}
	}
	id := strings.Repeat("0123456789abcdef", 2)
	accepted := []AppInfo{{Version: "1.4.0", RemoteUpdates: true}}
	for _, step := range []string{"", "downloading", "waiting", "installing", "failed"} {
		accepted = append(accepted, AppInfo{Version: "1.4.0", UpdateStep: step, RemoteUpdates: true, RequestID: id})
	}
	for _, reason := range []string{"busy", "stopped"} {
		accepted = append(accepted, AppInfo{Version: "1.4.0", UpdateStep: "failed", RequestID: id, StepReason: reason})
	}
	for _, in := range accepted {
		if got := ValidAppInfo(&in); got == nil || *got != in {
			t.Errorf("record %+v: got %+v", in, got)
		}
	}
	for _, in := range []AppInfo{
		{Version: "1.4.0", UpdateStep: "downloading", RequestID: "abc"},
		{Version: "1.4.0", UpdateStep: "downloading", RequestID: strings.ToUpper(id)},
		{Version: "1.4.0", UpdateStep: "failed", StepReason: "disabled"},
		{Version: "1.4.0", StepReason: "busy"},
		{Version: "1.4.0", UpdateStep: "waiting", StepReason: "stopped"},
	} {
		if ValidAppInfo(&in) != nil {
			t.Errorf("invalid record %+v accepted", in)
		}
	}
	boundary := AppInfo{Version: strings.Repeat("1", 28) + ".0.0"}
	if got := ValidAppInfo(&boundary); got == nil || *got != boundary {
		t.Errorf("32-character version with optional fields omitted rejected: %+v", got)
	}
	if ValidAppInfo(nil) != nil {
		t.Error("nil record accepted")
	}
	for _, version := range []string{"", "v1.4.0", "1.4", "1.4.0-beta", "01.4.0", "1.04.0", "1.4.00", strings.Repeat("1", 29) + ".0.0", "<b>1.4.0</b>", "1.4.０", "1.4.0\n"} {
		if ValidAppInfo(&AppInfo{Version: version}) != nil {
			t.Errorf("invalid version %q accepted", version)
		}
	}
	for _, in := range []AppInfo{
		{Version: "1.4.0", LatestVersion: "1.04.1"},
		{Version: "1.4.0", LatestVersion: strings.Repeat("1", 29) + ".0.0"},
		{Version: "1.4.0", UpdateStep: "checking"},
	} {
		if ValidAppInfo(&in) != nil {
			t.Errorf("invalid record %+v accepted", in)
		}
	}
}

func TestAppInfoWireNames(t *testing.T) {
	data, err := json.Marshal(AppInfo{Version: "1.4.0", RemoteUpdates: true, RequestID: "r", StepReason: "busy"})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"version":"1.4.0","remoteUpdates":true,"requestId":"r","stepReason":"busy"}`; string(data) != want {
		t.Errorf("record = %s, want %s", data, want)
	}
	if data, err = json.Marshal(AppInfo{Version: "1.4.0"}); err != nil || string(data) != `{"version":"1.4.0"}` {
		t.Errorf("empty optional fields must be omitted: %s, %v", data, err)
	}
}

func TestValidRequestID(t *testing.T) {
	if !ValidRequestID(strings.Repeat("0123456789abcdef", 2)) {
		t.Error("32 lowercase hex characters rejected")
	}
	for _, id := range []string{
		"", strings.Repeat("a", 31), strings.Repeat("a", 33), strings.Repeat("A", 32),
		strings.Repeat("g", 32), strings.Repeat("a", 31) + "\n", strings.Repeat("a", 30) + "é",
	} {
		if ValidRequestID(id) {
			t.Errorf("invalid request ID %q accepted", id)
		}
	}
}

func TestCompareAppVersions(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"1.10.0", "1.9.0", 1},
		{"2.0.0", "10.0.0", -1},
		{"1.4.1", "1.4.0", 1},
		{"1.4.0", "1.4.0", 0},
		{"1.4.99999999999999999999", "1.4.99999999999999999998", 1},
		{"99999999999999999999.0.0", "9.0.0", 1},
	} {
		if got := CompareAppVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareAppVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
		if got := CompareAppVersions(tc.b, tc.a); got != -tc.want {
			t.Errorf("CompareAppVersions(%q, %q) = %d, want %d", tc.b, tc.a, got, -tc.want)
		}
	}
}

func TestParseAppUpdateAnswer(t *testing.T) {
	for raw, want := range map[string]AppUpdateAnswer{
		`{"accepted":true}`:                          {Accepted: true},
		`{"accepted":true,"reason":"busy"}`:          {Accepted: true},
		`{"accepted":false,"reason":"disabled"}`:     {Reason: AppUpdateDisabled},
		`{"accepted":false}`:                         {Reason: AppUpdateUnavailable},
		`{"accepted":false,"reason":"run this now"}`: {Reason: AppUpdateUnavailable},
	} {
		if got, err := ParseAppUpdateAnswer([]byte(raw)); err != nil || got != want {
			t.Errorf("%s: %+v %v, want %+v", raw, got, err, want)
		}
	}
	for _, raw := range []string{
		``, `null`, `[]`, `{}`, `{"accepted":null}`, `{"accepted":"true"}`, `{"accepted":1}`,
		`{"Accepted":true}`, `{"accepted":false,"accepted":true}`, `{"accepted":true,"extra":1}`,
		`{"accepted":false,"reason":1}`, `{"accepted":true}{}`, `{"accepted":true`,
		`{"accepted":true,"reason":"` + strings.Repeat("x", MaxAppUpdateBytes) + `"}`,
	} {
		if got, err := ParseAppUpdateAnswer([]byte(raw)); err == nil {
			t.Errorf("%.60s: read as %+v", raw, got)
		}
	}
}
