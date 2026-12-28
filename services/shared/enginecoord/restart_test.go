// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package enginecoord

import (
	"errors"
	"testing"
)

const otherBootID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"

func TestRetryAllowedAfterRestart(t *testing.T) {
	current, err := BootID()
	must(t, err)
	recorded := otherBootID
	if recorded == current {
		recorded = sampleBootID
	}
	for _, engine := range []Resource{Ollama, LlamaCPP} {
		if err := retryAfterRestart(engine, recorded, current, nil); err != nil {
			t.Errorf("engine %d was refused after a restart: %v", engine, err)
		}
	}
}

func TestRetryRefused(t *testing.T) {
	bootFailure := errors.New("boot identity unavailable")
	for _, tc := range []struct {
		name              string
		engine            Resource
		recorded, current string
		currentErr        error
	}{
		{"same boot", Ollama, sampleBootID, sampleBootID, nil},
		{"same boot in another spelling", LlamaCPP, "0F8FAD5B-D9CB-469F-A165-70867728950E\n", sampleBootID, nil},
		{"lm studio after a restart", LMStudio, otherBootID, sampleBootID, nil},
		{"omlx after a restart", OMLX, otherBootID, sampleBootID, nil},
		{"desired state", DesiredState, otherBootID, sampleBootID, nil},
		{"settings journal", SettingsJournal, otherBootID, sampleBootID, nil},
		{"no engine", 0, otherBootID, sampleBootID, nil},
		{"unknown engine", OMLX + 1, otherBootID, sampleBootID, nil},
		{"nothing recorded", Ollama, "", sampleBootID, nil},
		{"invalid record", Ollama, "1766448000", sampleBootID, nil},
		{"zero record", LlamaCPP, "00000000-0000-0000-0000-000000000000", sampleBootID, nil},
		{"no current value", Ollama, otherBootID, "", nil},
		{"invalid current value", Ollama, otherBootID, "1766448000", nil},
		{"current value unavailable", LlamaCPP, otherBootID, sampleBootID, bootFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := retryAfterRestart(tc.engine, tc.recorded, tc.current, tc.currentErr)
			if !errors.Is(err, ErrUnfinished) {
				t.Errorf("unfinished operation was not kept blocking: %v", err)
			}
			if tc.currentErr != nil && !errors.Is(err, tc.currentErr) {
				t.Errorf("reason was lost: %v", err)
			}
		})
	}
}
