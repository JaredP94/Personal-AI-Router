// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"testing"
	"time"
)

// Every wake re-arms a full-interval timer, so wakes arriving faster than the
// sweep interval postpone expirePendingInvites indefinitely. Wakes come from
// putSession/registerJoinerSession/putInvite(pending); registerJoinerSession is
// reachable from the unauthenticated pairing "initial" phase on an unclustered node.
func TestInviteExpiryNotPostponedByWake(t *testing.T) {
	oldTTL, oldInterval := inviteTTLOverride, inviteExpiryIntervalOverride
	inviteTTLOverride = 30 * time.Millisecond
	inviteExpiryIntervalOverride = 50 * time.Millisecond
	t.Cleanup(func() { inviteTTLOverride, inviteExpiryIntervalOverride = oldTTL, oldInterval })

	m := newTestManager(t)
	m.putInvite(&Invite{
		InviteID: "inv-stale", FromNodeID: m.identity.NodeID, FromNodeUUID: m.identity.NodeUUID,
		ClusterID: "cluster-1", State: inviteStatePending,
		CreatedAt: time.Now().Add(-time.Minute).UnixMilli(),
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	go func() { defer close(done); m.inviteExpiryLoop(ctx) }()

	deadline := time.After(1500 * time.Millisecond) // 30 sweep intervals
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		m.wakeInviteExpiry() // what each new pairing session does
		if inv, _ := m.getInvite("inv-stale"); inv.State != inviteStatePending {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("invite 1 minute past its 30 ms TTL is still pending after 30 sweep intervals of wakes")
		case <-tick.C:
		}
	}
}
