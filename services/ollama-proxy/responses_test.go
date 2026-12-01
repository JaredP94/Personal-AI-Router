// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"net/http"
	"nvpair-shared/proxyroutetest"
	"testing"
)

func TestResponsesRouting(t *testing.T) {
	for _, pair := range [][2]string{{"GET", "/v1/responses"}, {"POST", "/v1/responses/id/cancel"}} {
		if isInferenceRequest(pair[0], pair[1]) {
			t.Fatalf("unexpected inference: %v", pair)
		}
	}
	proxyroutetest.Responses(t, func(t *testing.T, wire *bytes.Buffer, owners ...proxyroutetest.Owner) http.HandlerFunc {
		disc := NewDiscovery()
		var ids []string
		for _, o := range owners {
			disc.AddManual(nodeForModel(t, o.ID, o.URL, o.Model))
			ids = append(ids, o.ID)
		}
		p := NewProxy(NewCodec(wire), disc, 0)
		t.Cleanup(p.closeIdleTransports)
		if len(ids) > 0 {
			p.SetSelected(ids[0])
			p.SetPriority(ids)
		}
		return p.handleHTTP
	})
}
