// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"

	"nvpair-shared/enginecoord"
)

type desiredStateFile struct {
	Engines map[string]bool `json:"engines"`
}

func readDesiredIntent(parent, engine string) (enabled, known bool, err error) {
	current, err := enginecoord.Read(parent, enginecoord.DesiredState)
	if err != nil {
		return false, false, err
	}
	state, err := decodeDesiredIntent(current)
	if err != nil {
		return false, false, err
	}
	enabled, known = state.Engines[engine]
	return enabled, known, nil
}

func writeDesiredIntent(parent, engine string, enabled bool) error {
	return enginecoord.Update(parent, enginecoord.DesiredState, func(current []byte) ([]byte, error) {
		state, err := decodeDesiredIntent(current)
		if err != nil {
			return nil, err
		}
		state.Engines[engine] = enabled
		return json.Marshal(state)
	})
}

var errInvalidDesiredIntent = errors.New("invalid desired intent store")

func decodeDesiredIntent(current []byte) (desiredStateFile, error) {
	state := desiredStateFile{Engines: make(map[string]bool)}
	if current == nil {
		return state, nil
	}
	if !utf8.Valid(current) {
		return desiredStateFile{}, errInvalidDesiredIntent
	}
	dec := json.NewDecoder(bytes.NewReader(current))
	// Read the exact schema as tokens: struct/map unmarshaling can silently
	// accept case aliases, discard duplicate decoded names, or treat null as OFF.
	if !expectDesiredToken(dec, json.Delim('{')) || !expectDesiredToken(dec, "engines") || !expectDesiredToken(dec, json.Delim('{')) {
		return desiredStateFile{}, errInvalidDesiredIntent
	}
	for dec.More() {
		name, err := dec.Token()
		engine, ok := name.(string)
		if err != nil || !ok {
			return desiredStateFile{}, errInvalidDesiredIntent
		}
		if _, duplicate := state.Engines[engine]; duplicate {
			return desiredStateFile{}, errInvalidDesiredIntent
		}
		value, err := dec.Token()
		enabled, ok := value.(bool)
		if err != nil || !ok {
			return desiredStateFile{}, errInvalidDesiredIntent
		}
		state.Engines[engine] = enabled
	}
	if !expectDesiredToken(dec, json.Delim('}')) || !expectDesiredToken(dec, json.Delim('}')) {
		return desiredStateFile{}, errInvalidDesiredIntent
	}
	if _, err := dec.Token(); err != io.EOF {
		return desiredStateFile{}, errInvalidDesiredIntent
	}
	return state, nil
}

func expectDesiredToken(dec *json.Decoder, expected json.Token) bool {
	got, err := dec.Token()
	return err == nil && got == expected
}
