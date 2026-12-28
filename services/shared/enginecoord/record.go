// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// Kind is what an operation does to its engine.
type Kind string

const (
	Install   Kind = "install"
	Uninstall Kind = "uninstall"
)

const (
	recordVersion = 1
	effectsPhase  = "effects" // effects may have begun, a writer may remain
	// No writer remains. After an operation the checked result, installed or
	// not, is on disk. After a repair the files may be partial, so the manager
	// saves the intent OFF first.
	finishedPhase = "finished"
	repairPhase   = "repair" // a confirmed repair waits for a restart of the computer

	operationIDSize = 16
)

type operationRecord struct {
	Version   int    `json:"version"`
	Engine    string `json:"engine"`
	Operation string `json:"operation"`
	Kind      Kind   `json:"kind"`
	Boot      string `json:"boot"`
	Phase     string `json:"phase"`
}

// decodeRecord accepts only the exact bytes this version writes, and returns
// nil for an absent record. Its errors never carry the contents.
func decodeRecord(data []byte, engine string) (*operationRecord, error) {
	if data == nil {
		return nil, nil
	}
	var r operationRecord
	err := json.Unmarshal(data, &r)
	if err == nil && r.valid(engine) {
		// Unknown, repeated, reordered or differently spelled fields all
		// change the bytes.
		if written, err := json.Marshal(r); err == nil && bytes.Equal(written, data) {
			return &r, nil
		}
	}
	return nil, fmt.Errorf("%w: unreadable engine operation record", ErrUncertain)
}

func (r *operationRecord) valid(engine string) bool {
	boot, err := parseBootID(r.Boot)
	id, idErr := hex.DecodeString(r.Operation)
	kind := r.Kind.valid() && (r.Phase == effectsPhase || r.Phase == finishedPhase || r.Phase == repairPhase) ||
		r.Kind == repairKind && (r.Phase == repairPhase || r.Phase == finishedPhase)
	return r.Version == recordVersion && r.Engine == engine && kind &&
		err == nil && boot == r.Boot &&
		idErr == nil && len(id) == operationIDSize && r.Operation == hex.EncodeToString(id)
}

func (k Kind) valid() bool { return k == Install || k == Uninstall }
