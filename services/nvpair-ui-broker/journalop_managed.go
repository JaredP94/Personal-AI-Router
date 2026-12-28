// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"

	settings "nvpair-shared/enginesettings"
)

var errManagedSavedPort = errors.New("saved port does not match managed move")

// beginManagedMove accepts and admits in a single transaction. For a missing
// record, saved supplies the initial configuration; a concurrent seed wins.
// Call only while holding the engine lock, before changing the engine.
func beginManagedMove(parent, node, engine string, baseline *engineSettingsRecord, saved settings.Config, from, to int, attempt string) (*engineSettingsRecord, error) {
	if attempt == "" || !validManagedPort(from) || !validManagedPort(to) {
		return nil, errInvalidSettingsCandidate
	}
	return updateSettingsRecord(parent, engine, false, func(record *engineSettingsRecord) (*engineSettingsRecord, error) {
		if !sameDurableRecord(baseline, record) {
			return nil, errSettingsConflict
		}
		if record == nil {
			record = firstSettingsRecord(node, engine, saved)
		}
		if !mirrorsConfiguration(record) || record.Snapshot.Settings.ServerPort != from {
			return nil, errSettingsConflict
		}
		record.Previous = record.Snapshot.Settings
		record.Snapshot.Settings.ServerPort = to
		record.Snapshot.Revision++
		record.Snapshot.Phase, record.Snapshot.Error = "applying", ""
		record.Explicit, record.Resume = false, false
		record.Attempt, record.Managed = attempt, &managedSettingsMove{From: from, To: to}
		return record, nil
	})
}

// settleManagedMove also completes recovery after reclaim. The caller holds
// the engine lock and has determined the authoritative saved port.
func settleManagedMove(parent, engine, attempt string, revision uint64, savedPort int) (*engineSettingsRecord, error) {
	return updateSettingsRecord(parent, engine, false, func(record *engineSettingsRecord) (*engineSettingsRecord, error) {
		if record == nil || record.Managed == nil || attempt == "" || record.Attempt != attempt || record.Snapshot.Revision != revision {
			return nil, errSettingsConflict
		}
		if savedPort != record.Managed.From && savedPort != record.Managed.To {
			return nil, errManagedSavedPort
		}
		record.Snapshot.Settings.ServerPort = savedPort
		record.Snapshot.AppliedRevision = revision
		record.Snapshot.Phase = "idle"
		if record.Snapshot.RequestID != "" {
			// Keep the last user success visible without changing its receipt.
			record.Snapshot.Phase = "succeeded"
		}
		record.Snapshot.Error, record.Attempt, record.Managed = "", "", nil
		return record, nil
	})
}

// reclaimManagedMove changes only the attempt. The caller holds the engine lock
// and will settle from saved configuration without replaying the operation.
func reclaimManagedMove(parent, engine string, baseline *engineSettingsRecord, attempt string) (*engineSettingsRecord, error) {
	if baseline == nil || baseline.Managed == nil {
		return nil, errSettingsConflict
	}
	if attempt == "" || attempt == baseline.Attempt {
		return nil, errInvalidSettingsCandidate
	}
	return updateSettingsRecord(parent, engine, false, func(record *engineSettingsRecord) (*engineSettingsRecord, error) {
		if !sameDurableRecord(baseline, record) {
			return nil, errSettingsConflict
		}
		record.Attempt = attempt
		return record, nil
	})
}

// These predicates check a single fresh journal read after an uncertain result.
// They do not authorize a retry or any engine effect by themselves.
func managedBeginConfirmed(record *engineSettingsRecord, attempt string, revision uint64, from, to int) bool {
	return record != nil && record.Managed != nil && record.Snapshot.Phase == "applying" &&
		attempt != "" && record.Attempt == attempt && record.Snapshot.Revision == revision &&
		record.Managed.From == from && record.Managed.To == to
}

func managedSettleConfirmed(record *engineSettingsRecord, revision uint64, savedPort int) bool {
	return mirrorsConfiguration(record) && record.Managed == nil && !record.Resume && record.Snapshot.Error == "" &&
		record.Snapshot.Revision == revision && record.Snapshot.AppliedRevision == revision &&
		record.Snapshot.Settings.ServerPort == savedPort
}
