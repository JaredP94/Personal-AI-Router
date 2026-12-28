// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package engineinspection decodes common engine inspection wire fields. It
// does not interpret the fields as update policy or own either IPC envelope.
package engineinspection

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// MaxInteger is the maximum safe JSON integer for inspection counters.
const MaxInteger = 1<<53 - 1

var engines = [...]string{"ollama", "llamacpp", "lmstudio", "omlx"}

// Entry is a typed engine state and its optional reviewed version labels.
type Entry struct {
	Engine           string `json:"engine"`
	State            string `json:"state"`
	Reason           string `json:"reason"`
	InstalledVersion string `json:"installedVersion,omitempty"`
	BundleVersion    string `json:"bundleVersion,omitempty"`
}

// Snapshot holds worker-owned fields, without the broker source generation.
type Snapshot struct {
	InstanceID string              `json:"instanceId"`
	Revision   uint64              `json:"revision"`
	Entries    [len(engines)]Entry `json:"entries"`
}

// DecodeSnapshotFields validates worker-owned fields from a decoded object.
// The caller must check its own envelope (required keys, unknown keys and
// generation, if applicable) separately.
func DecodeSnapshotFields(fields map[string]json.RawMessage) *Snapshot {
	var s Snapshot
	if json.Unmarshal(fields["instanceId"], &s.InstanceID) != nil ||
		json.Unmarshal(fields["revision"], &s.Revision) != nil || s.Revision == 0 || s.Revision > MaxInteger {
		return nil
	}
	id, err := uuid.Parse(s.InstanceID)
	if err != nil || id.String() != s.InstanceID || id.Version() != 4 || id.Variant() != uuid.RFC4122 {
		return nil
	}
	var entries []json.RawMessage
	if json.Unmarshal(fields["entries"], &entries) != nil || len(entries) != len(s.Entries) {
		return nil
	}
	for i, rawEntry := range entries {
		entry := &s.Entries[i]
		for key, value := range DecodeObject(rawEntry) {
			var dest *string
			switch key {
			case "engine":
				dest = &entry.Engine
			case "state":
				dest = &entry.State
			case "reason":
				dest = &entry.Reason
			case "installedVersion":
				dest = &entry.InstalledVersion
			case "bundleVersion":
				dest = &entry.BundleVersion
			default:
				return nil
			}
			if json.Unmarshal(value, dest) != nil || *dest == "" {
				return nil
			}
		}
		if entry.Engine != engines[i] || !validDecision(entry.State, entry.Reason) ||
			!validVersion(entry.Engine, entry.InstalledVersion) || !validVersion(entry.Engine, entry.BundleVersion) {
			return nil
		}
	}
	return &s
}

// DecodeObject reads a bounded JSON object without accepting duplicate keys,
// including keys with equivalent JSON escapes.
func DecodeObject(raw json.RawMessage) map[string]json.RawMessage {
	if len(raw) > 8*1024 || !json.Valid(raw) {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return nil
	}
	fields := make(map[string]json.RawMessage)
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok || fields[key] != nil {
			return nil
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return nil
		}
		fields[key] = value
	}
	return fields
}

func validDecision(state, reason string) bool {
	switch state {
	case "blocked":
		switch reason {
		case "unsupported", "guidance-only", "vendor-managed", "override", "busy", "unstable",
			"unreadable", "unsafe", "recovery-pending", "ownership-changed", "withdrawn",
			"archive-verification-required", "unreviewed", "repack":
			return true
		}
	case "external":
		return reason == "not-owned"
	case "not-installed":
		return reason == "absent"
	case "unknown":
		return reason == "no-proof" || reason == "unmapped"
	case "current":
		return reason == "same-artifact"
	case "newer-than-bundle":
		return reason == "no-downgrade"
	case "available":
		return reason == "reviewed-newer"
	}
	return false
}

func validVersion(engine, version string) bool {
	if version == "" {
		return true
	}
	parts := strings.Split(version[1:], ".")
	switch engine {
	case "ollama", "omlx":
		if version[0] != 'v' || len(parts) != 3 {
			return false
		}
	case "llamacpp":
		if version[0] != 'b' || len(parts) != 1 || parts[0] == "0" {
			return false
		}
	default:
		return false
	}
	for _, part := range parts {
		if len(part) > 1 && part[0] == '0' {
			return false
		}
		if _, err := strconv.ParseUint(part, 10, 64); err != nil {
			return false
		}
	}
	return true
}
