// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"nvpair-tui/rpc"
)

const (
	inspectEngineUpdates = "broker:inspect-engine-updates"
	engineUpdatesChanged = "broker:engine-updates-changed"
	engineUpdatesSource  = "broker:engine-updates-source"
	inspectionTimeout    = 7 * time.Second // worker sample budget plus IPC headroom
	inspectionMaxInteger = 1<<53 - 1
)

// Inspection lives in the UI loop. The source watermark spans mounts in an
// epoch, but the subscription, requests and displayed facts belong to one
// active local mount. No inspection facts are taken from the engine table.
type engineInspection struct {
	active, subscribing, subscribed, offline bool
	scope                                    uint64
	generation                               uint64
	ready                                    bool
	nextRead                                 uint64
	pending                                  *inspectionRead
	instance                                 string
	revision                                 uint64
	last                                     *inspectionSnapshot
}

type inspectionRead struct {
	id, source uint64
	cancel     context.CancelFunc
	buffered   *inspectionSnapshot
	ambiguous  bool
	followup   bool
}

type inspectionSubscribedMsg struct {
	scope uint64
	ok    bool
}

type inspectionResultMsg struct {
	scope, id uint64
	snapshot  *inspectionSnapshot
}

type inspectionSnapshot struct {
	Generation uint64
	InstanceID string
	Revision   uint64
	Entries    [4]inspectionEntry
}

type inspectionEntry struct {
	Engine           string
	State            string
	Reason           string
	InstalledVersion string
	BundleVersion    string
}

func (v *enginesView) localInspectionActive() bool {
	return v.inspection.active && v.target == ""
}

func (s *engineInspection) dropRead() {
	if s.pending != nil {
		s.pending.cancel()
		s.pending = nil
	}
}

func (s *engineInspection) resetMount() {
	s.dropRead()
	s.scope++
	s.subscribing, s.subscribed = false, false
	s.clearBaseline()
}

func (s *engineInspection) clearBaseline() {
	s.instance, s.revision, s.last = "", 0, nil
}

func (v *enginesView) setInspectionActive(active bool) tea.Cmd {
	if active == v.inspection.active {
		return nil
	}
	v.inspection.active = active
	return v.remountInspection()
}

func (v *enginesView) remountInspection() tea.Cmd {
	v.inspection.resetMount()
	v.sizeEnginePanes()
	if !v.localInspectionActive() {
		return nil
	}

	// Do not unsubscribe on hide: the connection also uses this subscription
	// for installed engine state, and source fences still matter while hidden.
	v.inspection.subscribing = true
	scope := v.inspection.scope
	return callWithTimeout(v.client, "engine:subscribe", struct{}{}, inspectionTimeout, func(msg *rpc.Message, err error) tea.Msg {
		var ack struct {
			Subscribed bool `json:"subscribed"`
		}
		ok := err == nil && decodeParams(msg.Result, &ack) == nil && ack.Subscribed
		return inspectionSubscribedMsg{scope, ok}
	})
}

func (v *enginesView) refreshInspection() tea.Cmd {
	s := &v.inspection
	if !v.localInspectionActive() || !s.subscribed || s.pending != nil {
		return nil
	}
	return v.inspectEngineUpdates(false)
}

func (v *enginesView) hydrateInspection() tea.Cmd {
	s := &v.inspection
	if !v.localInspectionActive() || !s.subscribed || s.pending != nil || (s.generation != 0 && !s.ready) {
		return nil
	}
	return v.inspectEngineUpdates(false)
}

func (v *enginesView) inspectEngineUpdates(followup bool) tea.Cmd {
	s := &v.inspection
	s.nextRead++
	client, scope, id := v.client, s.scope, s.nextRead
	parent, cancel := context.WithCancel(context.Background())
	s.pending = &inspectionRead{id: id, source: s.generation, cancel: cancel, followup: followup}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, inspectionTimeout)
		defer cancel()
		result := inspectionResultMsg{scope: scope, id: id}
		if ctx.Err() == nil {
			if msg, err := client.Call(ctx, inspectEngineUpdates, struct{}{}); err == nil {
				result.snapshot = decodeInspectionSnapshot(msg.Result)
			}
		}
		return result
	}
}

func (v *enginesView) finishInspection(msg inspectionResultMsg) tea.Cmd {
	s := &v.inspection
	if !v.localInspectionActive() || s.scope != msg.scope || s.pending == nil || s.pending.id != msg.id {
		return nil
	}
	read := s.pending
	s.dropRead()
	if read.source != s.generation {
		// A ready fence can precede the very reply that activated the source.
		// Even that reply is stale for our mount; coalesce one fresh read.
		cmd := v.hydrateInspection()
		if cmd != nil {
			s.pending.buffered, s.pending.ambiguous = read.buffered, read.ambiguous
		}
		return cmd
	}
	snapshot := msg.snapshot
	if snapshot == nil || read.ambiguous || snapshot.Generation < s.generation ||
		(snapshot.Generation == s.generation && !s.ready) {
		s.last = nil
		return nil
	}
	if next := read.buffered; next != nil {
		if next.Generation > snapshot.Generation {
			s.last = nil
			if !read.followup && (s.generation == 0 || s.ready) {
				cmd := v.inspectEngineUpdates(true)
				s.pending.buffered = next
				return cmd
			}
			return nil
		}
		if next.Generation == snapshot.Generation && next.InstanceID == snapshot.InstanceID && next.Revision > snapshot.Revision {
			snapshot = next
		}
	}
	if snapshot.Generation == s.generation && s.instance != "" {
		if s.instance != snapshot.InstanceID {
			s.last = nil
			return nil
		}
		if snapshot.Revision < s.revision || (snapshot.Revision == s.revision && s.last != nil) {
			return nil
		}
	}
	s.generation, s.ready = snapshot.Generation, true
	s.accept(snapshot)
	return nil
}

func (s *engineInspection) accept(snapshot *inspectionSnapshot) {
	s.instance, s.revision, s.last = snapshot.InstanceID, snapshot.Revision, snapshot
}

func (v *enginesView) inspectionNotification(msg *rpc.Message) tea.Cmd {
	s := &v.inspection
	switch msg.Method {
	case engineUpdatesSource:
		fields := inspectionFields(msg.Params)
		var generation uint64
		var ready *bool
		if len(fields) != 2 || json.Unmarshal(fields["generation"], &generation) != nil ||
			generation == 0 || generation > inspectionMaxInteger || json.Unmarshal(fields["ready"], &ready) != nil || ready == nil {
			s.dropRead()
			s.last = nil
			return nil
		}
		if generation <= s.generation {
			return nil
		}
		s.generation, s.ready = generation, *ready
		s.clearBaseline()
		if !s.ready {
			s.dropRead()
			return nil
		}
		if read := s.pending; read != nil {
			if read.buffered != nil && read.buffered.Generation != generation {
				read.buffered, read.ambiguous = nil, false
			}
			read.cancel()
			return nil // the completion will hydrate the newest ready source once
		}
		return v.hydrateInspection()
	case engineUpdatesChanged:
		if !v.localInspectionActive() || !s.subscribed {
			return nil
		}
		snapshot := decodeInspectionSnapshot(msg.Params)
		if snapshot == nil {
			s.dropRead()
			s.last = nil
			return nil
		}
		if snapshot.Generation < s.generation || (snapshot.Generation == s.generation && !s.ready) {
			return nil
		}
		if last := s.last; last != nil && snapshot.Generation == last.Generation {
			if snapshot.InstanceID == last.InstanceID && snapshot.Revision > last.Revision {
				s.accept(snapshot)
			}
			return nil
		}
		if read := s.pending; read != nil && (read.source == s.generation || snapshot.Generation == s.generation) {
			if old := read.buffered; old == nil || snapshot.Generation > old.Generation {
				read.buffered, read.ambiguous = snapshot, false
			} else if snapshot.Generation == old.Generation {
				if snapshot.InstanceID != old.InstanceID {
					read.ambiguous = true
				} else if snapshot.Revision > old.Revision {
					read.buffered = snapshot
				}
			}
		}
	}
	return nil
}

// Read object keys individually; normal struct decoding accepts duplicate
// keys and case-folded field names. Neither is part of this fixed contract.
func inspectionFields(raw json.RawMessage) map[string]json.RawMessage {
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

var inspectionInstance = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func decodeInspectionSnapshot(raw json.RawMessage) *inspectionSnapshot {
	var s inspectionSnapshot
	engines := [...]string{"ollama", "llamacpp", "lmstudio", "omlx"}
	fields := inspectionFields(raw)
	var entries []json.RawMessage
	if len(fields) != 4 || json.Unmarshal(fields["generation"], &s.Generation) != nil ||
		s.Generation == 0 || s.Generation > inspectionMaxInteger || json.Unmarshal(fields["revision"], &s.Revision) != nil ||
		s.Revision == 0 || s.Revision > inspectionMaxInteger || json.Unmarshal(fields["instanceId"], &s.InstanceID) != nil ||
		!inspectionInstance.MatchString(s.InstanceID) || json.Unmarshal(fields["entries"], &entries) != nil || len(entries) != len(engines) {
		return nil
	}
	for i, rawEntry := range entries {
		entry := &s.Entries[i]
		for key, value := range inspectionFields(rawEntry) {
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
		if entry.Engine != engines[i] || !inspectionDecision(entry.State, entry.Reason) ||
			!inspectionVersion(entry.Engine, entry.InstalledVersion) || !inspectionVersion(entry.Engine, entry.BundleVersion) {
			return nil
		}
	}
	return &s
}

// Validate wire codes, not update policy. Neither the state nor the version
// text enables any other command in this client.
func inspectionDecision(state, reason string) bool {
	switch state {
	case "blocked":
		switch reason {
		case "unsupported", "guidance-only", "vendor-managed", "override", "busy", "unstable", "unreadable", "unsafe",
			"recovery-pending", "ownership-changed", "withdrawn", "archive-verification-required", "unreviewed", "repack":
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

func inspectionVersion(engine, version string) bool {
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

func (v *enginesView) inspectionView() string {
	s := &v.inspection
	if v.target == "" && s.offline {
		return "\n" + footerStyle.Render("Inspection unavailable — reconnect to check again.")
	}
	if !v.localInspectionActive() {
		return ""
	}
	if s.last == nil {
		if s.pending != nil || s.subscribing {
			return "\n" + footerStyle.Render("Checking local engine bundle…")
		}
		if !s.subscribed {
			return "\n" + footerStyle.Render("Inspection unavailable — reopen Engines to retry the subscription.")
		}
		return "\n" + footerStyle.Render("Inspection unavailable — press U to retry.")
	}
	var out strings.Builder
	out.WriteString("\n" + footerStyle.Render("Last checked — local engine bundle (U to refresh; no apply)"))
	for _, entry := range s.last.Entries {
		name := entry.Engine
		if name == "llamacpp" {
			name = "llama.cpp"
		}
		fmt.Fprintf(&out, "\n%s: %s (%s)", name, entry.State, entry.Reason)
		if entry.InstalledVersion != "" {
			fmt.Fprintf(&out, " · installed %s", entry.InstalledVersion)
		}
		if entry.BundleVersion != "" {
			fmt.Fprintf(&out, " · bundled %s", entry.BundleVersion)
		}
	}
	out.WriteString("\n" + footerStyle.Render("For guidance-only or vendor-managed engines, follow the vendor’s instructions."))
	return out.String()
}
