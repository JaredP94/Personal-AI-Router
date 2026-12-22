// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"strings"

	"nvpair-tui/rpc"

	tea "github.com/charmbracelet/bubbletea"
)

// inviteNodeResult is the decoded cluster:invite-node result the UI acts on: a
// PIN to display while the invitation is pending, or an explicit rejection
// (e.g. the target is already clustered) carrying its reason. Any other state
// (failed, canceled, expired) means the invitation already ended. No PIN
// accompanies a non-pending result.
type inviteNodeResult struct {
	InviteID string  `json:"inviteId"`
	State    string  `json:"state"`
	Pin      *string `json:"pin"`
	Reason   string  `json:"reason"`
}

// inviteEnd is the identity and outcome carried by the PIN-free terminal
// invitation notifications (and by an invite RPC result that already ended).
type inviteEnd struct {
	InviteID string `json:"inviteId"`
	State    string `json:"state"`
	Reason   string `json:"reason"`
}

// decodeInviteEnd recognizes cluster:invite-canceled, -declined, -expired and
// -failed. Each ends exactly the invitation its inviteId names.
func decodeInviteEnd(msg *rpc.Message) (inviteEnd, bool) {
	switch msg.Method {
	case "cluster:invite-canceled", "cluster:invite-declined", "cluster:invite-expired", "cluster:invite-failed":
	default:
		return inviteEnd{}, false
	}
	var end inviteEnd
	if decodeParams(msg.Params, &end) != nil || strings.TrimSpace(end.InviteID) == "" {
		return inviteEnd{}, false
	}
	end.State = strings.TrimPrefix(msg.Method, "cluster:invite-")
	return end, true
}

// inviteOutcome renders an ended invitation's state as user-facing text.
func inviteOutcome(state, reason string) string {
	switch {
	case state == "failed" && reason == "incorrect-pin":
		return "failed (incorrect PIN)"
	case state == "failed" && reason == "pin-attempts-exhausted":
		return "failed (PIN attempts exhausted)"
	case state == "canceled" || state == "declined" || state == "expired" || state == "rejected" || state == "paired":
		return state
	default:
		return "failed"
	}
}

// A fresh, non-zero-sized token is a generation unique to the dispatching
// view. Commands carry it without capturing any mutable view state.
type inviteAction struct{ _ byte }

const maxEarlyInviteEnds = 128

// outboundInvite ties the shared status line to a local action generation,
// then (for a valid pending result) to the broker's invitation ID. Early ends
// are relevant only while that generation is waiting to learn its ID.
type outboundInvite struct {
	owner    *inviteAction
	awaiting bool
	shown    string
	early    map[string]inviteEnd
	overflow bool
}

func (o *outboundInvite) claim(owner *inviteAction) {
	*o = outboundInvite{owner: owner}
}

func (o *outboundInvite) owns(owner *inviteAction) bool {
	return owner != nil && o.owner == owner
}

func (o *outboundInvite) begin() *inviteAction {
	owner := new(inviteAction)
	o.claim(owner)
	o.awaiting = true
	return owner
}

// end reports whether it ended the displayed invitation. While the current
// request is waiting for a result, retain distinct ends without evicting one
// that might belong to it. An overflow makes an unknown pending ID unsafe.
func (o *outboundInvite) end(e inviteEnd) bool {
	if o.awaiting {
		if o.early == nil {
			o.early = make(map[string]inviteEnd)
		}
		if _, known := o.early[e.InviteID]; !known {
			if len(o.early) < maxEarlyInviteEnds {
				o.early[e.InviteID] = e
			} else {
				o.overflow = true
			}
		}
	}
	if o.shown == "" || o.shown != e.InviteID {
		return false
	}
	o.shown = ""
	return true
}

// finish resolves only the current request. An invalid pending result or an
// untracked ID after overflow fails closed rather than advertising a PIN.
func (o *outboundInvite) finish(owner *inviteAction, res inviteNodeResult) (inviteNodeResult, bool) {
	if !o.owns(owner) || !o.awaiting {
		return inviteNodeResult{}, false
	}
	end, ended := o.early[res.InviteID]
	overflow := o.overflow
	o.awaiting, o.early, o.overflow = false, nil, false
	if res.State != "pending" {
		res.Pin = nil
		return res, true
	}
	if ended {
		return inviteNodeResult{State: end.State, Reason: end.Reason}, true
	}
	if overflow || strings.TrimSpace(res.InviteID) == "" || !validInvitePIN(res.Pin) {
		return inviteNodeResult{}, true
	}
	o.shown = res.InviteID
	return res, true
}

func validInvitePIN(pin *string) bool {
	if pin == nil || len(*pin) != 6 {
		return false
	}
	for _, digit := range *pin {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	return true
}

// inviteNodeCmd issues a single cluster:invite-node request and maps the
// decoded result (or error) into the caller's view message (shared by the
// Cluster and Nodes tabs so the decode lives in one place).
//
// There is no separate "create cluster" step: the backend auto-founds a
// cluster of one when this node isn't clustered yet, so the invite is
// the one authoritative call and the UI carries no membership orchestration.
func inviteNodeCmd(client *rpc.Client, params map[string]any, finish func(res inviteNodeResult, err error) tea.Msg) tea.Cmd {
	return call(client, "cluster:invite-node", params, func(msg *rpc.Message, err error) tea.Msg {
		if err != nil {
			return finish(inviteNodeResult{}, err)
		}
		var r inviteNodeResult
		if err := decodeParams(msg.Result, &r); err != nil {
			return finish(inviteNodeResult{}, err)
		}
		return finish(r, nil)
	})
}
