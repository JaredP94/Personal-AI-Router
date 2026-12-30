// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package noderec

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"
)

// AppInfo is the desktop app's report about itself. Display only.
type AppInfo struct {
	Version       string `json:"version"`
	LatestVersion string `json:"latestVersion,omitempty"`
	UpdateStep    string `json:"updateStep,omitempty"`    // "", downloading, waiting, installing, failed
	RemoteUpdates bool   `json:"remoteUpdates,omitempty"` // supported here and turned on
	RequestID     string `json:"requestId,omitempty"`     // the remote request this step belongs to
	StepReason    string `json:"stepReason,omitempty"`    // with failed: busy, stopped
}

// ValidAppInfo returns a copy of a valid record, or nil if absent or invalid.
func ValidAppInfo(a *AppInfo) *AppInfo {
	if a == nil || !ValidAppVersion(a.Version) || (a.LatestVersion != "" && !ValidAppVersion(a.LatestVersion)) {
		return nil
	}
	if a.RequestID != "" && !ValidRequestID(a.RequestID) {
		return nil
	}
	switch a.StepReason {
	case "":
	case "busy", "stopped":
		if a.UpdateStep != "failed" {
			return nil
		}
	default:
		return nil
	}
	switch a.UpdateStep {
	case "", "downloading", "waiting", "installing", "failed":
		copy := *a
		return &copy
	default:
		return nil
	}
}

// ValidRequestID reports whether id is 32 lowercase hex characters.
func ValidRequestID(id string) bool {
	return len(id) == 32 && strings.Trim(id, "0123456789abcdef") == ""
}

// CompareAppVersions orders two canonical app versions, returning -1, 0 or 1.
// Check input from elsewhere with ValidAppVersion first.
// Parts are compared as digit strings, so long numbers keep their precision.
func CompareAppVersions(a, b string) int {
	return slices.CompareFunc(strings.Split(a, "."), strings.Split(b, "."), func(x, y string) int {
		return cmp.Or(cmp.Compare(len(x), len(y)), strings.Compare(x, y))
	})
}

// ValidAppVersion reports whether version is a canonical "X.Y.Z" of at most 32 bytes.
func ValidAppVersion(version string) bool {
	if len(version) > 32 {
		return false
	}
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if part == "" || (len(part) > 1 && part[0] == '0') {
			return false
		}
		for i := range len(part) {
			if part[i] < '0' || part[i] > '9' {
				return false
			}
		}
	}
	return true
}

// Reasons a node gives for not accepting an app update request.
const (
	AppUpdateDisabled       = "disabled"
	AppUpdateAlreadyCurrent = "already-current"
	AppUpdateNotLatest      = "not-latest"
	AppUpdateUndoneBefore   = "undone-before"
	AppUpdateUpdating       = "updating"
	AppUpdateUnsupported    = "unsupported"
	AppUpdateCheckFailed    = "check-failed"
	AppUpdateUnavailable    = "unavailable"
)

// AppUpdateAnswer is a node's answer to an app update request.
type AppUpdateAnswer struct {
	Accepted bool   `json:"accepted"`
	Reason   string `json:"reason,omitempty"`
}

// MaxAppUpdateBytes bounds an app update request or answer.
const MaxAppUpdateBytes = 4096

// NewAppUpdateAnswer builds an answer, dropping the reason from an acceptance
// and replacing an unknown refusal reason with AppUpdateUnavailable.
func NewAppUpdateAnswer(accepted bool, reason string) AppUpdateAnswer {
	if accepted {
		return AppUpdateAnswer{Accepted: true}
	}
	switch reason {
	case AppUpdateDisabled, AppUpdateAlreadyCurrent, AppUpdateNotLatest, AppUpdateUndoneBefore,
		AppUpdateUpdating, AppUpdateUnsupported, AppUpdateCheckFailed, AppUpdateUnavailable:
		return AppUpdateAnswer{Reason: reason}
	}
	return AppUpdateAnswer{Reason: AppUpdateUnavailable}
}

// ParseAppUpdateAnswer reads an untrusted answer; anything malformed or over
// MaxAppUpdateBytes is AppUpdateUnavailable.
func ParseAppUpdateAnswer(raw []byte) AppUpdateAnswer {
	var answer AppUpdateAnswer
	if len(raw) > MaxAppUpdateBytes || json.Unmarshal(raw, &answer) != nil {
		return NewAppUpdateAnswer(false, AppUpdateUnavailable)
	}
	return NewAppUpdateAnswer(answer.Accepted, answer.Reason)
}
