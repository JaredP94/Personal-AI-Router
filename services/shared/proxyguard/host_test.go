// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package proxyguard

import "testing"

func TestLoopbackHost(t *testing.T) {
	for host, want := range map[string]string{
		"": "127.0.0.1", "LocalHost": "127.0.0.1", "127.0.0.2": "127.0.0.2", "::1": "::1", "::ffff:127.0.0.1": "127.0.0.1",
		"0.0.0.0": "", "::": "", "example.invalid": "", "192.0.2.1": "", "127.0.0.1:1234": "", "http://localhost": "", "[::1]": "", "::1%en0": "", "localhoſt": "",
	} {
		got, ok := LoopbackHost(host)
		if got != want || ok != (want != "") {
			t.Errorf("%q -> %q, %v; want %q", host, got, ok, want)
		}
	}
}
