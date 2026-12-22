// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// pairingInviteBudget bounds one invitation's network work, from before its
	// endpoints are ordered by reachability to the end of any dismissal.
	pairingInviteBudget = 24 * time.Second
	// pairingDismissBudget is the end of that budget, reserved for dismissing a
	// setup that may have reached a joiner; setup gets what precedes it.
	pairingDismissBudget = 2 * time.Second
	// pairingConnectTimeout bounds connecting for one setup or dismissal
	// request. It is shorter than pairingHTTPTimeout so a connect that never
	// completes fails as a typed dial error, proof that nothing was sent,
	// rather than at the request's own deadline, which proves nothing.
	pairingConnectTimeout = 3 * time.Second
)

// newInviteBudget returns the contexts bounding one invitation: setup, which
// ends pairingDismissBudget before total, and total.
func newInviteBudget() (setup, total context.Context, cancel context.CancelFunc) {
	total, cancelTotal := context.WithTimeout(context.Background(), pairingInviteBudget)
	setup, cancelSetup := context.WithTimeout(total, pairingInviteBudget-pairingDismissBudget)
	return setup, total, func() {
		cancelSetup()
		cancelTotal()
	}
}

// budgetLeft reports whether ctx still allows network work: it has not been
// canceled and its deadline, if any, has not passed, even when the context's
// own timer has not fired yet.
func budgetLeft(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	deadline, ok := ctx.Deadline()
	return !ok || time.Now().Before(deadline)
}

// routeTo returns the local address that routes to target.
func (m *Manager) routeTo(ctx context.Context, target string) string {
	if m.localRoute != nil {
		return m.localRoute(ctx, target)
	}
	return outboundIP(ctx, target)
}

// firstReachable returns the best-ranked candidate, in the order given, that
// accepted a connection before ctx ended. Candidates are probed together, all
// within ctx, so the probe as a whole ends at ctx's deadline however late any
// one of them started. A candidate wins as soon as every better-ranked one has
// refused. At the deadline the best-ranked candidate that has accepted by then
// wins, so a leader that never answers cannot discard a lower-ranked one that
// already accepted. A probe still running then is canceled, not waited for,
// and an outcome published after the deadline or the cancellation is not used
// (see reachRanking).
func (m *Manager) firstReachable(ctx context.Context, candidates []string) (string, bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ranking := newReachRanking(candidates)
	for i, address := range candidates {
		if address == "" {
			continue
		}
		go func(rank int, address string) {
			ranking.recordOutcome(ctx, rank, m.probeDial(ctx, address) == nil)
		}(i, address)
	}
	if rank := ranking.wait(ctx); rank >= 0 {
		return candidates[rank], true
	}
	return "", false
}

const (
	reachProbing = iota
	reachRefused
	reachAccepted
)

// reachRanking collects one reachability probe's outcomes by rank. A probe's
// outcome becomes visible when the probe publishes it, under mu: it counts as
// accepted only if, at that moment, the probe context is neither canceled nor
// past its absolute deadline, whether or not its timer has fired. Whether and
// when the reader gets to run does not change which outcomes count. The reader
// takes its answer under the same lock and closes the ranking, after which
// nothing more is recorded. Publishing never blocks: it records the outcome
// and leaves at most one pending wakeup in a buffered channel. No lock is held
// across I/O.
type reachRanking struct {
	mu     sync.Mutex
	state  []int
	closed bool
	wake   chan struct{}
}

func newReachRanking(candidates []string) *reachRanking {
	r := &reachRanking{state: make([]int, len(candidates)), wake: make(chan struct{}, 1)}
	for i, address := range candidates {
		if address == "" {
			r.state[i] = reachRefused
		}
	}
	return r
}

// recordOutcome records the outcome of the probe at rank. An acceptance published
// once ctx is canceled or past its deadline counts as a refusal.
func (r *reachRanking) recordOutcome(ctx context.Context, rank int, accepted bool) {
	r.mu.Lock()
	if !r.closed && r.state[rank] == reachProbing {
		if accepted && budgetLeft(ctx) {
			r.state[rank] = reachAccepted
		} else {
			r.state[rank] = reachRefused
		}
	}
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// bestLocked returns the best-ranked accepted candidate (-1 for none), and
// whether that answer is final. Before the deadline it is final only once no
// better-ranked probe is still running; at the deadline it always is. The
// caller holds r.mu.
func (r *reachRanking) bestLocked(expired bool) (int, bool) {
	for i, s := range r.state {
		switch {
		case s == reachAccepted:
			return i, true
		case s == reachProbing && !expired:
			return -1, false
		}
	}
	return -1, true
}

// wait returns the rank of the winning candidate, or -1 for none: as soon as
// the answer is final, or when ctx ends, the best-ranked outcome published in
// time by then. It never waits for a probe still running at that point.
func (r *reachRanking) wait(ctx context.Context) int {
	for {
		r.mu.Lock()
		rank, final := r.bestLocked(false)
		if final {
			r.closed = true
			r.mu.Unlock()
			return rank
		}
		r.mu.Unlock()
		select {
		case <-r.wake:
		case <-ctx.Done():
			r.mu.Lock()
			r.closed = true
			rank, _ := r.bestLocked(true)
			r.mu.Unlock()
			return rank
		}
	}
}

// pairingEndpoint is one invitation candidate, frozen before any pairing
// traffic. addr is the numeric host:port (with any IPv6 zone) that every setup
// round, the session and both cancellation paths use; name is the candidate as
// it was given, which a completed pairing reports for the broker's manual-node
// association.
type pairingEndpoint struct {
	addr string
	name string
}

// freezeEndpoints turns an invitation's candidates, in their published order,
// into numeric endpoints. A numeric host is used as given, without a lookup. A
// host name is resolved once, within ctx, to the first address returned; a
// name that cannot be resolved is dropped rather than left for the transport
// to resolve later, and so is any name once ctx has ended. A candidate whose
// numeric endpoint is already in the list (an alias) is not added again.
//
// One address per name: a name with several addresses contributes only the
// first, so freezing never adds destinations the caller did not name.
func (m *Manager) freezeEndpoints(ctx context.Context, candidates []string) []pairingEndpoint {
	frozen := make([]pairingEndpoint, 0, len(candidates))
	seen := make(map[string]bool, len(candidates))
	unresolved := 0
	for _, candidate := range candidates {
		host, port, err := net.SplitHostPort(candidate)
		if err != nil {
			continue
		}
		bare, zone, _ := strings.Cut(host, "%")
		ip := net.ParseIP(bare)
		if ip == nil {
			if !budgetLeft(ctx) {
				unresolved++
				continue
			}
			if ip, zone = m.resolveHost(ctx, bare, zone); ip == nil {
				unresolved++
				continue
			}
		}
		host = ip.String()
		if zone != "" {
			host += "%" + zone
		}
		addr := net.JoinHostPort(host, port)
		if seen[addr] {
			continue
		}
		seen[addr] = true
		frozen = append(frozen, pairingEndpoint{addr: addr, name: candidate})
	}
	if unresolved > 0 {
		log.Printf("invite: %d candidate address(es) could not be resolved; not using them", unresolved)
	}
	return frozen
}

// resolveHost resolves name within ctx to its first address. A link-local IPv6
// result without a zone takes the zone the candidate carried.
func (m *Manager) resolveHost(ctx context.Context, name, zone string) (net.IP, string) {
	lookup := m.lookupHost
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	addrs, err := lookup(ctx, name)
	if err != nil || len(addrs) == 0 || addrs[0].IP == nil {
		return nil, ""
	}
	first := addrs[0]
	switch {
	case first.Zone != "":
		return first.IP, first.Zone
	case zone != "" && first.IP.To4() == nil && first.IP.IsLinkLocalUnicast():
		return first.IP, zone
	default:
		return first.IP, ""
	}
}

// probeDial connects to address within ctx and closes the connection at once:
// the handshake is the whole question.
func (m *Manager) probeDial(ctx context.Context, address string) error {
	if m.reachDial != nil {
		return m.reachDial(ctx, address)
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return err
	}
	return conn.Close()
}

// errUnfrozenPairingHost refuses a pairing connection to a host that is not
// numeric: every destination is frozen before pairing traffic starts.
var errUnfrozenPairingHost = errors.New("pairing destination is not a numeric host")

// pairingClient returns the client for the inviter's setup and dismissal
// requests, and a release function to call when done with it. Callers bound
// each request with a context within ctx.
//
// The client is direct. It ignores proxy settings from the environment, never
// follows a redirect (a 3xx is returned as the reply), connects only to
// numeric hosts (it never resolves a name), and opens a connection per
// request, bounded by pairingConnectTimeout and by ctx's deadline. A candidate
// endpoint is unauthenticated, so nothing about a request may be handed on to
// another destination.
func (m *Manager) pairingClient(ctx context.Context) (*http.Client, func()) {
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if m.pairingTransport != nil {
		return &http.Client{Transport: m.pairingTransport, CheckRedirect: noRedirect}, func() {}
	}
	// The transport dials on a context detached from the request, so the
	// dialer needs the deadline itself.
	deadline, _ := ctx.Deadline()
	dialer := &net.Dialer{Timeout: pairingConnectTimeout, Deadline: deadline}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(address)
			bare, _, _ := strings.Cut(host, "%")
			if err != nil || net.ParseIP(bare) == nil {
				return nil, &net.OpError{Op: "dial", Net: network, Err: errUnfrozenPairingHost}
			}
			return dialer.DialContext(ctx, network, address)
		},
		DisableKeepAlives: true,
	}
	return &http.Client{Transport: transport, CheckRedirect: noRedirect}, transport.CloseIdleConnections
}
