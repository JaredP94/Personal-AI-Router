// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package enginecoord

import (
	"regexp"
	"strings"
	"testing"
)

const sampleBootID = "0f8fad5b-d9cb-469f-a165-70867728950e"

func TestBootIDCanonicalForm(t *testing.T) {
	for _, raw := range []string{sampleBootID, sampleBootID + "\n", strings.ToUpper(sampleBootID)} {
		if got, err := parseBootID(raw); err != nil || got != sampleBootID {
			t.Errorf("valid boot identity was not normalized: %v", err)
		}
	}
}

func TestBootIDRejected(t *testing.T) {
	for name, raw := range map[string]string{
		"empty":        "",
		"newline only": "\n",
		"zero":         "00000000-0000-0000-0000-000000000000",
		"short":        sampleBootID[:35],
		"long":         sampleBootID + "0",
		"not hex":      "g" + sampleBootID[1:],
		"no hyphens":   strings.ReplaceAll(sampleBootID, "-", "0"),
		"moved hyphen": "0f8fad5-bd9cb-469f-a165-70867728950e",
		"extra line":   sampleBootID + "\n\n",
		"spaced":       " " + sampleBootID[1:],
		"timestamp":    "1766448000",
		"braced":       "{" + sampleBootID + "}",
	} {
		if got, err := parseBootID(raw); err == nil || got != "" {
			t.Errorf("%s boot identity was accepted", name)
		}
	}
}

func TestBootIDStable(t *testing.T) {
	first, err := BootID()
	if err != nil {
		t.Fatalf("boot identity: %v", err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`).MatchString(first) {
		t.Error("boot identity is not a lowercase UUID")
	}
	if again, err := BootID(); err != nil || again != first {
		t.Errorf("boot identity changed within a process: %v", err)
	}
	out, err := helper(t, "boot", testParent(t)).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "boot id "+first+"\n") {
		t.Errorf("child process saw a different boot identity: %v", err)
	}
}
