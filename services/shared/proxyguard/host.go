// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package proxyguard

import (
	"net/netip"
	"strings"
)

// LoopbackHost accepts only unzoned loopback literals or the conventional local
// defaults. Return a literal even for localhost so dialing never depends on DNS.
func LoopbackHost(host string) (string, bool) {
	if host == "" || (len(host) == len("localhost") && strings.EqualFold(host, "localhost")) {
		return "127.0.0.1", true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.Zone() != "" || !ip.Unmap().IsLoopback() {
		return "", false
	}
	return ip.Unmap().String(), true
}
