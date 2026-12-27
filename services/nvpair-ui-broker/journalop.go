// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import settings "nvpair-shared/enginesettings"

// The functions here are single journal transactions (or one read). They decide
// only on the fresh record and take no broker lock, so a caller may hold any.

type requestReusedError struct{}

func (requestReusedError) Error() string {
	return "request identifier was already used for different settings"
}
func (requestReusedError) Is(target error) bool { return target == errInvalidSettingsCandidate }

// seedSettings creates the first record of an engine; an existing one wins.
func seedSettings(parent, node, engine string, config settings.Config) (*engineSettingsRecord, error) {
	return updateSettingsRecord(parent, engine, false, func(current *engineSettingsRecord) (*engineSettingsRecord, error) {
		if current != nil {
			return nil, nil
		}
		return firstSettingsRecord(node, engine, config), nil
	})
}

// firstSettingsRecord mirrors the configuration of an engine nobody changed.
func firstSettingsRecord(node, engine string, config settings.Config) *engineSettingsRecord {
	return &engineSettingsRecord{Snapshot: settings.Snapshot{NodeID: node, Engine: engine, Revision: 1, AppliedRevision: 1, Phase: "idle", Settings: config},
		Receipts: map[string]settingsReceipt{}}
}

// acceptSettings applies the rules of an apply after its preview. A known
// request id returns the record with its receipt without writing.
func acceptSettings(parent, engine, requestID, hash string, expected uint64, config settings.Config, resume bool, attempt string) (*engineSettingsRecord, error) {
	if requestID == "" || attempt == "" {
		return nil, errInvalidSettingsCandidate
	}
	return updateSettingsRecord(parent, engine, false, func(record *engineSettingsRecord) (*engineSettingsRecord, error) {
		if record != nil {
			if record.Managed != nil {
				return nil, errSettingsConflict
			}
			if receipt, exists := record.Receipts[requestID]; exists {
				if receipt.Hash != hash {
					return nil, requestReusedError{}
				}
				return nil, nil
			}
		}
		if record == nil || record.Snapshot.Revision != expected || record.Snapshot.Phase == "applying" {
			return nil, errSettingsConflict
		}
		unchanged := config == record.Snapshot.Settings && record.Snapshot.Phase != "failed"
		record.Snapshot.RequestID = requestID
		if unchanged {
			record.Snapshot.Phase = "succeeded"
		} else {
			record.Previous = record.Snapshot.Settings
			record.Resume = record.Resume || resume
			record.Explicit = true
			record.Snapshot.Settings = config
			record.Snapshot.Revision++
			record.Snapshot.Phase = "applying"
			record.Snapshot.Error = ""
			record.Attempt = attempt
		}
		record.Receipts[requestID] = settingsReceipt{Hash: hash, Revision: record.Snapshot.Revision, Phase: record.Snapshot.Phase}
		return record, nil
	})
}

// admitAttempt says whether an attempt may still cause effects. A late reclaim
// by another broker whose manager lost the lock (or died after sending the
// request) is still possible; that is safe because the reclaim replaces the
// stored attempt, so this caller's later settleAttempt conflicts, leaving the
// operation unresolved and reclaimable.
func admitAttempt(parent, engine, attempt string) (*engineSettingsRecord, error) {
	records, err := readSettingsJournal(parent)
	if err != nil {
		return nil, err
	}
	record := records[engine]
	if record == nil || record.Managed != nil || attempt == "" || record.Attempt != attempt || record.Snapshot.Phase != "applying" {
		return nil, errSettingsConflict
	}
	return record, nil
}

// reclaimAttempt hands an interrupted or failed operation to a new attempt.
// Call it only while holding the engine lock.
func reclaimAttempt(parent, engine string, baseline *engineSettingsRecord, attempt string) (*engineSettingsRecord, error) {
	if baseline == nil {
		return nil, errSettingsConflict
	}
	if attempt == "" || attempt == baseline.Attempt {
		return nil, errInvalidSettingsCandidate
	}
	return updateSettingsRecord(parent, engine, false, func(record *engineSettingsRecord) (*engineSettingsRecord, error) {
		if record == nil || record.Managed != nil || !sameDurableRecord(baseline, record) || record.Snapshot.Phase != "applying" && record.Snapshot.Phase != "failed" {
			return nil, errSettingsConflict
		}
		record.Attempt, record.Resume = attempt, false
		return record, nil
	})
}

const settingsRestoredError = "Settings could not be applied; previous settings were restored."

// settleAttempt records the outcome of an attempt; an empty failure is success.
func settleAttempt(parent, engine, attempt, failure string) (*engineSettingsRecord, error) {
	return updateSettingsRecord(parent, engine, false, func(record *engineSettingsRecord) (*engineSettingsRecord, error) {
		if record == nil || record.Managed != nil || attempt == "" || record.Attempt != attempt || record.Snapshot.Phase != "applying" && record.Snapshot.Phase != "failed" {
			return nil, errSettingsConflict
		}
		record.Attempt, record.Resume = "", false
		if record.Snapshot.Phase == "failed" {
			// A recovery: the original receipt and applied revision stay.
			record.Snapshot.Error = failure
			if failure == "" {
				record.Snapshot.Error = settingsRestoredError
			}
			return record, nil
		}
		record.Snapshot.Error = failure
		if failure == "" {
			record.Snapshot.Phase, record.Snapshot.AppliedRevision = "succeeded", record.Snapshot.Revision
		} else {
			record.Snapshot.Phase, record.Snapshot.Settings = "failed", record.Previous
		}
		if receipt, exists := record.Receipts[record.Snapshot.RequestID]; exists {
			receipt.Phase = record.Snapshot.Phase
			record.Receipts[record.Snapshot.RequestID] = receipt
		}
		return record, nil
	})
}

// projectSettings adds observed facts to a copy of the record's snapshot.
// Observation never replaces the saved settings or revision.
func projectSettings(record *engineSettingsRecord, launch settings.LaunchState, proxyReady bool, proxyPort int) settings.Snapshot {
	snapshot := record.Snapshot
	snapshot.EffectiveServerPort = launch.EffectivePort
	snapshot.EffectiveProxyPort = proxyPort
	snapshot.Running = launch.Running
	snapshot.Adopted = launch.Adopted
	snapshot.Format = launch.Format
	snapshot.Editable = launch.Editable && proxyReady
	snapshot.Reason = launch.Reason
	if !proxyReady {
		snapshot.Reason = "The proxy service is unavailable."
	}
	if snapshot.Phase == "applying" {
		snapshot.Editable = false
		snapshot.Reason = "Settings are being applied."
	}
	return snapshot
}

// mirrorsConfiguration: a record no user choice or apply has touched.
func mirrorsConfiguration(record *engineSettingsRecord) bool {
	return record != nil && !record.Explicit && record.Attempt == "" &&
		(record.Snapshot.Phase == "idle" || record.Snapshot.Phase == "succeeded")
}

// followServerPort moves a mirroring record from one configured port to another.
func followServerPort(parent, engine string, from, to int) (bool, error) {
	followed := false
	_, err := updateSettingsRecord(parent, engine, false, func(record *engineSettingsRecord) (*engineSettingsRecord, error) {
		if record != nil && record.Managed != nil {
			return nil, errSettingsConflict
		}
		if !mirrorsConfiguration(record) || record.Snapshot.Settings.ServerPort != from || from == to || to <= 0 {
			return nil, nil
		}
		record.Snapshot.Settings.ServerPort = to
		record.Snapshot.Revision++
		record.Snapshot.AppliedRevision = record.Snapshot.Revision
		followed = true
		return record, nil
	})
	return followed, err
}
