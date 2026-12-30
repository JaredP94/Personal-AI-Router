// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package noderec

import "strings"

// AppInfo is the desktop app's report about itself. Display only.
type AppInfo struct {
	Version       string `json:"version"`
	LatestVersion string `json:"latestVersion,omitempty"`
	UpdateStep    string `json:"updateStep,omitempty"`
}

// ValidAppInfo returns a copy of a valid record, or nil if absent or invalid.
func ValidAppInfo(a *AppInfo) *AppInfo {
	if a == nil || !validAppVersion(a.Version) || (a.LatestVersion != "" && !validAppVersion(a.LatestVersion)) {
		return nil
	}
	switch a.UpdateStep {
	case "", "downloading", "installing", "failed":
		copy := *a
		return &copy
	default:
		return nil
	}
}

func validAppVersion(version string) bool {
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
