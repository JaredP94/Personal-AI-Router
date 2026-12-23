// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import (
	"errors"
	"strings"
)

// BootID identifies the current OS boot as a lowercase UUID. Equal values
// normally mean the same boot. A different value means the processes of the
// recorded boot are gone only if both were read in the same OS instance: a
// container can be given its own value, and a restored process checkpoint can
// outlive its recorded one. Containers on one host usually share the value.
// There is no fallback: an unreadable or invalid value is an error, and
// unsupported platforms return ErrUnsupported.
func BootID() (string, error) {
	raw, err := readBootID()
	if err != nil {
		return "", err
	}
	return parseBootID(raw)
}

// parseBootID accepts one hyphenated UUID, with an optional final newline.
func parseBootID(raw string) (string, error) {
	id := strings.ToLower(strings.TrimSuffix(raw, "\n"))
	valid := len(id) == 36
	zero := true
	for i := 0; valid && i < len(id); i++ {
		switch c := id[i]; i {
		case 8, 13, 18, 23:
			valid = c == '-'
		default:
			valid = c >= '0' && c <= '9' || c >= 'a' && c <= 'f'
			zero = zero && c == '0'
		}
	}
	if !valid || zero {
		return "", errors.New("invalid boot identity")
	}
	return id, nil
}
