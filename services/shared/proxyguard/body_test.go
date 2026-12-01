// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package proxyguard

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

type observedBody struct {
	io.Reader
	closed bool
}

func (b *observedBody) Close() error { b.closed = true; return nil }

func TestReadBodyBoundaries(t *testing.T) {
	if MaxBufferedBodyBytes != 33554432 {
		t.Fatal("unexpected replay buffer budget")
	}
	for _, n := range []int{0, 7, 8, 9, 24} {
		raw := strings.NewReader(strings.Repeat("x", n))
		b := &observedBody{Reader: raw}
		got, err := ReadBody(b, 8)
		if n <= 8 {
			if err != nil || string(got) != strings.Repeat("x", n) {
				t.Fatalf("n=%d got=%q err=%v", n, got, err)
			}
		} else if !errors.Is(err, ErrBodyTooLarge) || got != nil || n-raw.Len() != 9 {
			t.Fatalf("n=%d read=%d err=%v", n, n-raw.Len(), err)
		}
		if !b.closed {
			t.Fatal("body not closed")
		}
	}
	if got, err := ReadBody(nil, 8); got != nil || err != nil {
		t.Fatal("absent body rejected")
	}
}
func TestReadBodyInterrupted(t *testing.T) {
	fault := errors.New("reader interrupted")
	b := &observedBody{Reader: iotest.DataErrReader(io.MultiReader(strings.NewReader("part"), iotest.ErrReader(fault)))}
	got, err := ReadBody(b, 8)
	if got != nil || !errors.Is(err, fault) || !b.closed {
		t.Fatalf("partial body %q, err=%v, closed=%v", got, err, b.closed)
	}
}
