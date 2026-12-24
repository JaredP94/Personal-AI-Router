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
		return &engineSettingsRecord{Snapshot: settings.Snapshot{NodeID: node, Engine: engine, Revision: 1, AppliedRevision: 1, Phase: "idle", Settings: config},
			Receipts: map[string]settingsReceipt{}}, nil
	})
}

// acceptSettings applies the rules of an apply after its preview. A known
// request id returns the record with its receipt without writing.
func acceptSettings(parent, engine, requestID, hash string, expected uint64, config settings.Config, resume bool, attempt string) (*engineSettingsRecord, error) {
	if requestID == "" || attempt == "" {
		return nil, errInvalidSettingsCandidate
	}
	return updateSettingsRecord(parent, engine, false, func(record *engineSettingsRecord) (*engineSettingsRecord, error) {
		if record != nil {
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
	if record == nil || attempt == "" || record.Attempt != attempt || record.Snapshot.Phase != "applying" {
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
		if record == nil || !sameDurableRecord(baseline, record) || record.Snapshot.Phase != "applying" && record.Snapshot.Phase != "failed" {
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
		if record == nil || attempt == "" || record.Attempt != attempt || record.Snapshot.Phase != "applying" && record.Snapshot.Phase != "failed" {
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

// checkLegacyPortRules checks the record-level rules shared by admit-port and
// commitLegacyPort. Callers pass fresh when they also need the cross-engine
// reservation check (updateSettingsRecord with reserves=true runs it itself).
func checkLegacyPortRules(engine string, fresh map[string]*engineSettingsRecord, record *engineSettingsRecord, serverPort int) error {
	if serverPort < 1 || serverPort > 65535 {
		return errInvalidSettingsCandidate
	}
	if record == nil || record.Attempt != "" || record.Snapshot.Phase == "applying" {
		return errSettingsConflict
	}
	if record.Snapshot.Settings.ServerPort == serverPort {
		return nil
	}
	if record.Snapshot.Settings.ProxyPort == serverPort {
		return errInvalidSettingsCandidate
	}
	if fresh != nil {
		candidate := *record
		candidate.Snapshot.Settings.ServerPort = serverPort
		if admissionConflict(engine, fresh, &candidate) {
			return errSettingsConflict
		}
	}
	return nil
}

// admitPort reads a fresh record as baseline and checks whether serverPort may
// be changed on engine using the same rules as commitLegacyPort.
func admitPort(parent, engine string, serverPort int) (*engineSettingsRecord, error) {
	fresh, err := readSettingsJournal(parent)
	if err != nil {
		return nil, err
	}
	record := fresh[engine]
	if err := checkLegacyPortRules(engine, fresh, record, serverPort); err != nil {
		return nil, err
	}
	return record, nil
}

// commitLegacyPort records a confirmed legacy change of the server port.
func commitLegacyPort(parent, engine string, baseline *engineSettingsRecord, serverPort int) (*engineSettingsRecord, error) {
	if baseline == nil {
		return nil, errSettingsConflict
	}
	if serverPort < 1 || serverPort > 65535 {
		return nil, errInvalidSettingsCandidate
	}
	// A moved port is a new reservation even though the phase is not applying.
	return updateSettingsRecord(parent, engine, true, func(record *engineSettingsRecord) (*engineSettingsRecord, error) {
		if record == nil || !sameDurableRecord(baseline, record) {
			return nil, errSettingsConflict
		}
		if err := checkLegacyPortRules(engine, nil, record, serverPort); err != nil {
			return nil, err
		}
		if record.Snapshot.Settings.ServerPort == serverPort {
			return nil, nil
		}
		record.Snapshot.Settings.ServerPort = serverPort
		record.Snapshot.Revision++
		if record.Snapshot.Phase == "failed" {
			// Recovery restores Previous, which must not undo the user's port.
			record.Previous.ServerPort = serverPort
		} else {
			record.Snapshot.AppliedRevision = record.Snapshot.Revision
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
