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
