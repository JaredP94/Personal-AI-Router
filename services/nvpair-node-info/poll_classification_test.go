// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http/httptest"
	"testing"
)

func TestBackgroundNodeInfoPollRequiresExplicitHeader(t *testing.T) {
	cases := []struct {
		name       string
		header     string
		remoteAddr string
		want       bool
	}{
		{"explicit background remote", "background", "192.0.2.1:12345", true},
		{"explicit background loopback", "background", "127.0.0.1:12345", true},
		{"explicit foreground remote", "foreground", "192.0.2.1:12345", false},
		{"headerless remote", "", "192.0.2.1:12345", false},
		{"headerless remote IPv6", "", "[2001:db8::1]:12345", false},
		{"headerless loopback", "", "127.0.0.1:12345", false},
		{"unknown header remote", "unknown", "192.0.2.1:12345", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/v1/node-info", nil)
			req.RemoteAddr = tc.remoteAddr
			if tc.header != "" {
				req.Header.Set("X-NVPAIR-Poll", tc.header)
			}
			if got := isBackgroundNodeInfoPoll(req); got != tc.want {
				t.Fatalf("isBackgroundNodeInfoPoll = %v, want %v", got, tc.want)
			}
		})
	}
	t.Run("nil request", func(t *testing.T) {
		if isBackgroundNodeInfoPoll(nil) {
			t.Fatal("nil request must not opt into background sampling")
		}
	})
}

func TestEffectivePollIntentBatteryRemoteCap(t *testing.T) {
	cases := []struct {
		name       string
		header     string
		remoteAddr string
		onBattery  bool
		want       string
	}{
		{"loopback ipv4 foreground on battery stays foreground", "foreground", "127.0.0.1:54321", true, PollIntentForeground},
		{"loopback ipv6 foreground on battery stays foreground", "foreground", "[::1]:54321", true, PollIntentForeground},
		{"loopback ipv6 zone foreground on battery stays foreground", "foreground", "[::1%lo0]:54321", true, PollIntentForeground},
		{"remote foreground on AC stays foreground", "foreground", "192.0.2.77:54321", false, PollIntentForeground},
		{"remote foreground on battery capped to background", "foreground", "192.0.2.77:54321", true, PollIntentBackground},
		{"remote missing header on battery capped to background", "", "192.0.2.1:12345", true, PollIntentBackground},
		{"remote ipv6 foreground on battery capped to background", "foreground", "[2001:db8::1]:12345", true, PollIntentBackground},
		{"remote scheduling on battery preserves scheduling", "scheduling", "192.0.2.77:54321", true, PollIntentScheduling},
		{"remote background on battery stays background", "background", "192.0.2.77:54321", true, PollIntentBackground},
		{"loopback scheduling on battery preserves scheduling", "scheduling", "127.0.0.1:54321", true, PollIntentScheduling},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/v1/node-info", nil)
			req.RemoteAddr = tc.remoteAddr
			if tc.header != "" {
				req.Header.Set("X-NVPAIR-Poll", tc.header)
			}
			if got := effectivePollIntent(req, tc.onBattery); got != tc.want {
				t.Fatalf("effectivePollIntent = %q, want %q", got, tc.want)
			}
		})
	}
	if got := effectivePollIntent(nil, true); got != PollIntentForeground {
		t.Fatalf("nil request effectivePollIntent = %q, want foreground", got)
	}
}
