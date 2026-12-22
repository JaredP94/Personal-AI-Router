// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"strings"
	"testing"
)

func TestLlamaLifecycleNotice(t *testing.T) {
	v := newEnginesView(nil)
	v.SetSize(100, 20)
	v.merge(engineStatus{Engine: "llamacpp", DisplayName: "llama.cpp", Installed: true, Running: true, Port: 8082})
	rendered := v.View()
	for _, notice := range []string{"llama.cpp", "8082", "not notarized", "not notarized"} {
		if !strings.Contains(rendered, notice) {
			t.Fatalf("missing %s in %s", notice, rendered)
		}
	}
}
