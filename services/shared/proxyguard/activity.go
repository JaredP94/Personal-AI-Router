// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package proxyguard

import (
	"net/http"
	"strings"
	"sync/atomic"
)

// TrackActivity counts requests an app update should not interrupt. It leaves
// ResponseWriter untouched, including flushing and hijacking. ReverseProxy
// closes a hijacked client connection before its handler returns.
func TrackActivity(active *atomic.Int64, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if countsAsActivity(r) {
			active.Add(1)
			defer active.Add(-1)
		}
		next(w, r)
	}
}

func countsAsActivity(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		if strings.TrimSpace(r.Header.Get("Upgrade")) == "" {
			return false
		}
		for _, value := range r.Header.Values("Connection") {
			for token := range strings.SplitSeq(value, ",") {
				if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
					return true
				}
			}
		}
		return false
	default:
		return true
	}
}
