// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"unicode/utf8"

	"nvpair-shared/enginecoord"
	settings "nvpair-shared/enginesettings"
)

var (
	errSettingsConflict         = errors.New("settings journal changed, reload before applying")
	errInvalidSettingsJournal   = errors.New("invalid settings journal")
	errInvalidSettingsCandidate = errors.New("invalid settings journal candidate")
)

func readSettingsJournal(parent string) (map[string]*engineSettingsRecord, error) {
	current, err := enginecoord.Read(parent, enginecoord.SettingsJournal)
	if err != nil {
		return nil, err
	}
	return decodeSettingsJournal(current)
}

func decodeSettingsJournal(current []byte) (map[string]*engineSettingsRecord, error) {
	records := make(map[string]*engineSettingsRecord)
	if current == nil {
		return records, nil
	}
	if !utf8.Valid(current) {
		return nil, errInvalidSettingsJournal
	}
	if err := json.Unmarshal(current, &records); err != nil {
		return nil, errInvalidSettingsJournal
	}
	if records == nil {
		return nil, errInvalidSettingsJournal
	}
	if err := strictRecords(current); err != nil {
		return nil, err
	}
	for engine, record := range records {
		if record == nil || record.Snapshot.Engine != engine {
			return nil, errInvalidSettingsJournal
		}
		if !journalPhase(record.Snapshot.Phase) || !validManagedRecord(record) {
			return nil, errInvalidSettingsJournal
		}
		for _, receipt := range record.Receipts {
			if !journalPhase(receipt.Phase) {
				return nil, errInvalidSettingsJournal
			}
		}
		if record.Receipts == nil {
			record.Receipts = make(map[string]settingsReceipt)
		}
	}
	return records, nil
}

func validManagedPort(port int) bool { return port >= 1 && port <= 65535 }

func validManagedRecord(record *engineSettingsRecord) bool {
	move := record.Managed
	if move == nil {
		return true
	}
	previous := record.Snapshot.Settings
	previous.ServerPort = move.From
	return record.Snapshot.Phase == "applying" && !record.Explicit && !record.Resume && record.Attempt != "" &&
		validManagedPort(move.From) && validManagedPort(move.To) &&
		record.Snapshot.Settings.ServerPort == move.To && record.Previous == previous
}

func journalPhase(phase string) bool {
	return phase == "idle" || phase == "applying" || phase == "succeeded" || phase == "failed"
}

// strictRecords checks exact and required names, which struct decoding does not.
func strictRecords(current []byte) error {
	document, err := strictObject(current, nil, "ollama", "lmstudio", "omlx", "llamacpp")
	if err != nil {
		return err
	}
	configFields := []string{"serverPort", "proxyPort", "launchText"}
	for _, data := range document {
		record, err := strictObject(data, []string{"snapshot", "previous", "resume", "explicit"}, "receipts", "attempt", "managed")
		if err != nil {
			return err
		}
		if managed, present := record["managed"]; present {
			if _, err := strictObject(managed, []string{"from", "to"}); err != nil {
				return err
			}
		}
		snapshot, err := strictObject(record["snapshot"], []string{"nodeId", "engine", "revision", "appliedRevision", "settings", "phase"},
			"sequence", "epoch", "effectiveServerPort", "effectiveProxyPort", "running", "adopted", "editable", "reason", "format", "error", "requestId")
		if err != nil {
			return err
		}
		for _, config := range []json.RawMessage{snapshot["settings"], record["previous"]} {
			if _, err := strictObject(config, configFields); err != nil {
				return err
			}
		}
		data = record["receipts"]
		if string(data) == "null" {
			data = nil
		}
		var receipts map[string]json.RawMessage
		if data != nil {
			if receipts, err = strictObject(data, nil); err != nil {
				return err
			}
		}
		for _, receipt := range receipts {
			if _, err := strictObject(receipt, []string{"hash", "revision", "phase"}); err != nil {
				return err
			}
		}
	}
	return nil
}

// strictObject rejects duplicate decoded names and missing required ones. When
// any name is listed, unlisted ones are rejected too.
func strictObject(data []byte, required []string, optional ...string) (map[string]json.RawMessage, error) {
	members := make(map[string]json.RawMessage)
	dec := json.NewDecoder(bytes.NewReader(data))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil, errInvalidSettingsJournal
	}
	for dec.More() {
		token, err := dec.Token()
		name, ok := token.(string)
		if _, duplicate := members[name]; err != nil || !ok || duplicate || len(required)+len(optional) > 0 && !slices.Contains(required, name) && !slices.Contains(optional, name) {
			return nil, errInvalidSettingsJournal
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return nil, errInvalidSettingsJournal
		}
		if name != "receipts" && string(value) == "null" {
			return nil, errInvalidSettingsJournal
		}
		members[name] = value
	}
	for _, name := range required {
		if _, present := members[name]; !present {
			return nil, errInvalidSettingsJournal
		}
	}
	return members, nil
}

// durableRecord drops the local and observed facts, which never cause a conflict.
func durableRecord(r *engineSettingsRecord) engineSettingsRecord {
	d, s := *r, r.Snapshot
	d.unobserved = false
	d.Snapshot = settings.Snapshot{NodeID: s.NodeID, Engine: s.Engine, Revision: s.Revision, AppliedRevision: s.AppliedRevision,
		Settings: s.Settings, Phase: s.Phase, Error: s.Error, RequestID: s.RequestID}
	if len(d.Receipts) == 0 {
		d.Receipts = nil
	}
	return d
}

func reservedPorts(r *engineSettingsRecord) map[int]bool {
	ports := map[int]bool{r.Snapshot.Settings.ServerPort: true, r.Snapshot.Settings.ProxyPort: true}
	if r.Snapshot.Phase == "applying" || r.Snapshot.Phase == "failed" {
		ports[r.Previous.ServerPort], ports[r.Previous.ProxyPort] = true, true
	}
	return ports
}

// admissionConflict guards only new reservations; other phases report existing facts.
func admissionConflict(engine string, fresh map[string]*engineSettingsRecord, next *engineSettingsRecord) bool {
	taken := reservedPorts(next)
	delete(taken, 0)
	if own := fresh[engine]; own != nil {
		for port := range reservedPorts(own) {
			delete(taken, port)
		}
	}
	for other, record := range fresh {
		if other == engine {
			continue
		}
		for port := range reservedPorts(record) {
			if taken[port] {
				return true
			}
		}
	}
	return false
}

func commitSettingsRecord(parent, engine string, baseline map[string]*engineSettingsRecord, next *engineSettingsRecord) error {
	if baseline == nil {
		return errSettingsConflict
	}
	if next == nil || next.Snapshot.Engine != engine {
		return errInvalidSettingsCandidate
	}
	_, err := updateSettingsRecord(parent, engine, false, func(current *engineSettingsRecord) (*engineSettingsRecord, error) {
		if !sameDurableRecord(baseline[engine], current) {
			return nil, errSettingsConflict
		}
		return next, nil
	})
	return err
}

func sameDurableRecord(a, b *engineSettingsRecord) bool {
	return (a == nil) == (b == nil) && (a == nil || reflect.DeepEqual(durableRecord(a), durableRecord(b)))
}

// updateSettingsRecord runs one store transaction for one engine. change gets a
// private copy of the fresh record, nil when absent, and returns the record to
// publish or nil to write nothing. It returns the record as stored. Ports are
// checked against other engines for an applying record or when reserves is set.
func updateSettingsRecord(parent, engine string, reserves bool, change func(current *engineSettingsRecord) (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
	var result *engineSettingsRecord
	err := enginecoord.Update(parent, enginecoord.SettingsJournal, func(current []byte) ([]byte, error) {
		fresh, err := decodeSettingsJournal(current)
		if err != nil {
			return nil, err
		}
		before := fresh[engine]
		var private *engineSettingsRecord
		if before != nil {
			copied := *before
			copied.Receipts = maps.Clone(before.Receipts)
			private = &copied
		}
		next, err := change(private)
		if err != nil {
			return nil, err
		}
		if next == nil || before != nil && sameDurableRecord(before, next) {
			result = before
			return nil, nil
		}
		if next.Snapshot.Engine != engine {
			return nil, errInvalidSettingsCandidate
		}
		if before != nil && next.Snapshot.Revision < before.Snapshot.Revision {
			return nil, errInvalidSettingsCandidate
		}
		if before != nil {
			for id, old := range before.Receipts {
				if got, kept := next.Receipts[id]; !kept || got.Hash != old.Hash || got.Revision != old.Revision || got.Phase != old.Phase && (old.Phase != "applying" || got.Phase != "succeeded" && got.Phase != "failed") {
					return nil, errInvalidSettingsCandidate
				}
			}
		}
		if (reserves || next.Snapshot.Phase == "applying") && admissionConflict(engine, fresh, next) {
			return nil, errSettingsConflict
		}
		published := *next
		published.Snapshot.Epoch, published.Snapshot.Sequence = "", 0
		published.Receipts = maps.Clone(published.Receipts)
		for len(published.Receipts) > 256 {
			oldest, revision, found := "", ^uint64(0), false
			for id, receipt := range published.Receipts {
				if (published.Snapshot.RequestID == "" || id != published.Snapshot.RequestID) && receipt.Phase != "applying" && (!found || receipt.Revision < revision || receipt.Revision == revision && id < oldest) {
					oldest, revision, found = id, receipt.Revision, true
				}
			}
			if !found {
				break
			}
			delete(published.Receipts, oldest)
		}
		fresh[engine] = &published
		data, err := json.Marshal(fresh)
		if err != nil {
			return nil, err
		}
		// Encoding can alter strings (invalid UTF-8) without failing.
		stored, err := decodeSettingsJournal(data)
		if err != nil || !reflect.DeepEqual(durableRecord(&published), durableRecord(stored[engine])) {
			return nil, errInvalidSettingsCandidate
		}
		result = stored[engine]
		return data, nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
