// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package pollcadence

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestDemandWakesEveryPollerAndRearmsIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var d Demand
		var calls [2]atomic.Int32
		for i := range calls {
			go d.Run(ctx, 2*time.Second, 15*time.Second, func() { calls[i].Add(1) })
		}
		check := func(n int32) {
			t.Helper()
			synctest.Wait()
			if got := [2]int32{calls[0].Load(), calls[1].Load()}; got != [2]int32{n, n} {
				t.Fatalf("polls = %v, want %d per worker", got, n)
			}
		}
		time.Sleep(14 * time.Second)
		check(0)
		time.Sleep(time.Second)
		check(1)
		d.Store(true)
		check(2)
		d.Store(true)
		check(2)
		time.Sleep(2 * time.Second)
		check(3)
		d.Store(false)
		check(3)
		time.Sleep(14 * time.Second)
		check(3)
		time.Sleep(time.Second)
		check(4)
	})
}
