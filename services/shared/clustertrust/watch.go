// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package clustertrust

import (
	"context"
	"log/slog"
	"time"
)

// RefreshInterval is the polling backstop at which a cluster-scoped service
// re-derives its membership from the cluster dir. File stat-fingerprinting keeps
// unchanged refreshes metadata-only (zero ReadDir/ReadFile/X.509 work), while
// inbound mTLS handshakes and pin checks refresh immediately on a miss so a
// create/join converges on first contact.
//
// This poll is the background mechanism by which a service notices a
// membership change written by sibling process nvpair-cluster-manager, so
// convergence still depends only on durable state on disk.
const RefreshInterval = 10 * time.Second

// Watch re-derives membership every RefreshInterval until ctx is done, calling
// onChange with the new answer whenever it flips. onChange runs on the watch
// goroutine and must not block; it may be nil for a service that only needs its
// gates to follow membership (every gate reads live state, so most services need
// no callback at all).
//
// A service starts this once and thereafter binds its listeners and builds its
// peer URLs from the live Mesh, so a node that starts unclustered and joins a
// cluster — in either order relative to the cluster-manager writing the dir —
// converges within one interval instead of needing a process restart.
//
// The transition is detected against this watcher's own last-seen answer rather
// than a value Refresh hands back. Every gate in every service refreshes the
// same Mesh on its own schedule, so a shared one-shot "did it change?" is
// consumed by whichever caller happens to run first — which is how a scanner
// that refreshes from four other paths silently never observed its own node
// joining a cluster. A private baseline cannot be stolen.
func (m *Mesh) Watch(ctx context.Context, onChange func(clustered bool)) {
	if m == nil || m.dir == "" {
		return
	}
	ticker := time.NewTicker(RefreshInterval)
	defer ticker.Stop()
	last := m.Clustered()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.Refresh()
			clustered := m.Clustered()
			if clustered == last {
				continue
			}
			last = clustered
			slog.Info("cluster membership changed",
				"clustered", clustered, "clusterUuid", m.NodeUUID(), "pinnedPeers", m.PeerCount())
			if onChange != nil {
				onChange(clustered)
			}
		}
	}
}
