// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"nvpair-tui/rpc"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/table"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
)

// clusterIdentity is this node's principal, from cluster:get-node-id.
type clusterIdentity struct {
	NodeUUID  string `json:"nodeUuid"`
	NodeID    string `json:"nodeId"`
	Name      string `json:"name"`
	ClusterID string `json:"clusterId"`
}

// clusterNode mirrors nvpair-cluster-manager's ClusterNode (a member or
// pending invitee), the element of nodes:get-initial / nodes:changed.
type clusterNode struct {
	ID        string `json:"id"`
	NodeUUID  string `json:"nodeUuid"`
	Name      string `json:"name"`
	IPAddress string `json:"ipAddress"`
	Port      int    `json:"port"`
	State     string `json:"state"`
}

// inboundInviteResult is shared by respond-to-invite and invite-status. An
// absent attemptsRemaining is not a count, including on older peers.
type inboundInviteResult struct {
	inviteEnd
	AttemptsRemaining *int `json:"attemptsRemaining"`
}

// clusterInvite holds only the fields needed for the inbound prompt.
type clusterInvite struct {
	inboundInviteResult
	FromNodeName string `json:"fromNodeName"`
	invalidPIN   bool   // local format guidance belongs only to this prompt
}

type clusterInputMode int

const (
	clusterInputNone clusterInputMode = iota
	clusterInputAddress
	clusterInputPin
)

// clusterView drives node pairing and membership: identity, the member
// roster (live from nodes:changed), outbound invites (showing the PIN to
// read to the joiner), and inbound invites (entering the PIN to accept).
type clusterView struct {
	client        *rpc.Client
	table         table.Model
	identity      clusterIdentity
	identityReady bool
	nodes         []clusterNode
	pending       *clusterInvite // most recent inbound invite awaiting a response
	input         textinput.Model
	mode          clusterInputMode
	inputInviteID string        // invitation that opened PIN entry
	respondingID  string        // invite with a response in flight; empty if ended
	responding    *inviteAction // response generation, independent of status ownership
	inviteStatus  *inviteAction // current pending-prompt refresh, if any
	status        string
	confirm       *confirmPrompt
	confirmOwner  *inviteAction
	leaveIdentity *clusterIdentity
	outbound      outboundInvite
	promptStatus  inviteAction // ownership token for passive inbound outcomes

	width, height int
}

type clusterIdentityMsg struct {
	id  clusterIdentity
	err error
}

type clusterNodesMsg struct {
	nodes []clusterNode
	err   error
}

// clusterActionMsg reports a membership action (remove, leave).
type clusterActionMsg struct {
	owner *inviteAction
	what  string
	err   error
}

// clusterInviteMsg is the outcome of a cluster:invite-node sent from this tab.
type clusterInviteMsg struct {
	owner *inviteAction
	res   inviteNodeResult
	err   error
}

// clusterRespondMsg is the outcome of cluster:respond-to-invite: the
// invitation's resulting state, which is a success only when it is want.
type clusterRespondMsg struct {
	owner *inviteAction
	what  string
	want  string
	res   inboundInviteResult
	err   error
}

type clusterInviteStatusMsg struct {
	owner *inviteAction
	res   inboundInviteResult
	err   error
}

var (
	clInviteKey  = key.NewBinding(key.WithKeys("i"), key.WithHelp("i", "invite node"))
	clRemoveKey  = key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "remove member"))
	clAcceptKey  = key.NewBinding(key.WithKeys("a"), key.WithHelp("a", "accept invite"))
	clDeclineKey = key.NewBinding(key.WithKeys("d"), key.WithHelp("d", "decline invite"))
	clLeaveKey   = key.NewBinding(key.WithKeys("L"), key.WithHelp("L", "leave cluster"))
)

func newClusterView(client *rpc.Client) *clusterView {
	ti := textinput.New()
	v := &clusterView{client: client, input: ti}
	v.table = newTable(nil)
	return v
}

func (v *clusterView) Title() string { return "Cluster" }

func (v *clusterView) Init() tea.Cmd {
	return tea.Batch(v.identityCmd(), v.nodesCmd(), v.refreshInvite())
}

// Refresh only a known pending invite, once on activation. A response already
// in flight for that invite will return the authoritative state instead.
func (v *clusterView) refreshInvite() tea.Cmd {
	if v.pending == nil || v.pending.InviteID == v.respondingID || v.inviteStatus != nil {
		return nil
	}
	owner := new(inviteAction)
	v.inviteStatus = owner
	return call(v.client, "cluster:invite-status", map[string]string{"inviteId": v.pending.InviteID}, func(msg *rpc.Message, err error) tea.Msg {
		var res inboundInviteResult
		if err == nil {
			err = decodeParams(msg.Result, &res)
		}
		return clusterInviteStatusMsg{owner: owner, res: res, err: err}
	})
}

func (v *clusterView) identityCmd() tea.Cmd {
	return call(v.client, "cluster:get-node-id", nil, func(msg *rpc.Message, err error) tea.Msg {
		if err != nil {
			return clusterIdentityMsg{err: err}
		}
		var id clusterIdentity
		err = decodeParams(msg.Result, &id)
		return clusterIdentityMsg{id: id, err: err}
	})
}

func (v *clusterView) nodesCmd() tea.Cmd {
	return call(v.client, "nodes:get-initial", nil, func(msg *rpc.Message, err error) tea.Msg {
		if err != nil {
			return clusterNodesMsg{err: err}
		}
		var r struct {
			Nodes []clusterNode `json:"nodes"`
		}
		_ = decodeParams(msg.Result, &r)
		return clusterNodesMsg{nodes: r.Nodes}
	})
}

func (v *clusterView) SetSize(w, h int) {
	v.width, v.height = w, h
	const state, port = 12, 7
	id := clampWidth((w-state-port-2)/2, 8)
	name := clampWidth(w-state-port-id-2, 10)
	v.table.SetColumns([]table.Column{
		{Title: "ID", Width: id},
		{Title: "NAME", Width: name},
		{Title: "STATE", Width: state},
		{Title: "PORT", Width: port},
	})
	v.table.SetWidth(w)
	v.table.SetHeight(clampWidth(h-7, 1))
}

func (v *clusterView) CapturingInput() bool {
	return v.mode != clusterInputNone || v.confirm.open()
}

func (v *clusterView) Update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case DisconnectedMsg:
		v.clearInvitePrompt()
		v.clearInviteResponse()
		v.replaceStatus(nil, "")
		return nil
	case epochChangedMsg:
		v.identityReady = false
		v.clearInvitePrompt()
		v.clearInviteResponse()
		v.replaceStatus(nil, "")
		if v.leaveIdentity != nil {
			v.confirm = nil
			v.confirmOwner = nil
			v.leaveIdentity = nil
			v.status = "cluster changed; waiting for identity before confirming leave"
		}
		return nil
	case clusterIdentityMsg:
		if msg.err == nil {
			v.identity = msg.id
			v.identityReady = true
		}
		return nil
	case clusterNodesMsg:
		if msg.err == nil {
			v.setNodes(msg.nodes)
		}
		return nil
	case clusterActionMsg:
		if v.outbound.owns(msg.owner) {
			if msg.err != nil {
				v.status = msg.what + " failed: " + msg.err.Error()
			} else {
				v.status = msg.what + " ok"
			}
		}
		return nil
	case clusterInviteMsg:
		v.showInviteResult(msg)
		return nil
	case clusterRespondMsg:
		v.finishInviteResponse(msg)
		return nil
	case clusterInviteStatusMsg:
		v.finishInviteRefresh(msg)
		return nil
	case NotificationMsg:
		return v.handleNotification(msg.Msg)
	case tea.KeyMsg:
		return v.handleKey(msg)
	}
	return nil
}

func (v *clusterView) handleNotification(msg *rpc.Message) tea.Cmd {
	switch msg.Method {
	case "nodes:changed":
		var r struct {
			Nodes []clusterNode `json:"nodes"`
		}
		_ = decodeParams(msg.Params, &r)
		v.setNodes(r.Nodes)
	case "cluster:identity-changed":
		var r struct {
			ClusterID string `json:"clusterId"`
		}
		_ = decodeParams(msg.Params, &r)
		v.identity.ClusterID = r.ClusterID
	case "cluster:invite-received":
		var inv clusterInvite
		if decodeParams(msg.Params, &inv) != nil || strings.TrimSpace(inv.InviteID) == "" || inv.State != "pending" {
			return nil
		}
		if (v.pending != nil && v.pending.InviteID == inv.InviteID) || v.respondingID == inv.InviteID {
			return nil
		}
		// Arrival only changes the prompt row, not the current local action.
		v.clearInvitePrompt()
		v.pending = &inv
	default:
		if end, ok := decodeInviteEnd(msg); ok {
			v.inviteEnded(end)
		}
	}
	return nil
}

// showInviteResult renders only the current action's result. finish verifies
// that a pending result can own the PIN before it reaches the status line.
func (v *clusterView) showInviteResult(msg clusterInviteMsg) {
	res, current := v.outbound.finish(msg.owner, msg.res)
	if !current {
		return
	}
	switch {
	case msg.err != nil:
		v.status = "invite failed"
	case res.State == "rejected":
		v.status = fmt.Sprintf("invite rejected (%s) - remove the existing relationship first", rejectReason(res.Reason))
	case res.State == "pending":
		v.status = fmt.Sprintf("invite sent - PIN %s (read it to the joining node)", *res.Pin)
	default:
		v.status = "invite " + inviteOutcome(res.State, res.Reason)
	}
}

func (v *clusterView) finishInviteResponse(msg clusterRespondMsg) {
	if msg.owner == nil || msg.owner != v.responding {
		return
	}
	id := v.respondingID
	v.clearInviteResponse()
	if id == "" {
		return // a terminal push already settled this invite
	}
	valid := msg.err == nil && msg.res.InviteID == id
	if valid && msg.res.State == "pending" {
		// A pending result cannot revive an invite superseded by a newer one.
		if v.pending != nil && v.pending.InviteID == id {
			v.pending.inboundInviteResult = msg.res
		}
		if v.outbound.owns(msg.owner) {
			v.replaceStatus(nil, "")
		}
		return
	}
	// A failed call says nothing about admission. Keep the invitation ID
	// for a status refresh, never the submitted digits or previous count.
	if v.pending != nil && v.pending.InviteID == id && (valid || unknownInvite(msg.err)) {
		v.clearInvitePrompt()
	}
	if !v.outbound.owns(msg.owner) {
		return
	}
	switch {
	case !valid:
		v.status = msg.what + " failed"
	case msg.res.State == msg.want:
		v.status = msg.what + " ok"
	case msg.res.State == "rejected":
		v.status = msg.what + " rejected - this node is already in a cluster"
	case msg.res.State == "paired":
		// A paired result is not success for a decline request.
		v.status = msg.what + " failed"
	default:
		v.status = msg.what + " " + inviteOutcome(msg.res.State, msg.res.Reason)
	}
}

func unknownInvite(err error) bool {
	const unknownInviteCode = -32001
	var rpcErr *rpc.RPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == unknownInviteCode
}

func (v *clusterView) finishInviteRefresh(msg clusterInviteStatusMsg) {
	if msg.owner == nil || msg.owner != v.inviteStatus || v.pending == nil {
		return
	}
	v.inviteStatus = nil
	if msg.err != nil {
		// A transient lookup failure is not a terminal outcome. Do not reuse
		// a count that could not be refreshed. An unknown invite is gone.
		if unknownInvite(msg.err) {
			v.clearInvitePrompt()
		} else {
			v.pending.AttemptsRemaining = nil
		}
		return
	}
	if msg.res.InviteID != v.pending.InviteID || msg.res.State == "" {
		v.pending.AttemptsRemaining = nil
		return
	}
	if msg.res.State == "pending" {
		v.pending.inboundInviteResult = msg.res
		return
	}
	v.inviteEnded(msg.res.inviteEnd)
}

func (v *clusterView) replaceStatus(owner *inviteAction, text string) {
	v.outbound.claim(owner)
	v.status = text
}

func (v *clusterView) clearInviteResponse() {
	v.respondingID, v.responding = "", nil
}

func (v *clusterView) clearInvitePrompt() {
	v.pending = nil
	v.inviteStatus = nil
	if v.mode == clusterInputPin {
		v.cancelInput()
	}
}

// A matching terminal event always dismisses the inbound prompt/input. A
// passive prompt may report its outcome only on an idle or prompt-owned line.
func (v *clusterView) inviteEnded(end inviteEnd) {
	outcome := inviteOutcome(end.State, end.Reason)
	if v.outbound.end(end) {
		v.status = "invite " + outcome
	}
	if v.respondingID == end.InviteID {
		if v.outbound.owns(v.responding) {
			v.replaceStatus(nil, "invite "+outcome)
		}
		// Retire the result without allowing another response to overlap it.
		v.respondingID = ""
	}
	if v.pending != nil && v.pending.InviteID == end.InviteID {
		if (v.outbound.owner == nil && v.status == "") || v.outbound.owns(&v.promptStatus) {
			v.replaceStatus(&v.promptStatus, "invite from "+v.pending.FromNodeName+" "+outcome)
		}
		v.clearInvitePrompt()
	}
}

func (v *clusterView) handleKey(msg tea.KeyMsg) tea.Cmd {
	if v.confirm.open() {
		// cluster:leave has no target parameter. If the local principal changed,
		// the frozen cluster can no longer be addressed: never leave its replacement.
		if msg.String() == "y" && v.leaveIdentity != nil && (!v.identityReady || v.identity.ClusterID != v.leaveIdentity.ClusterID || v.identity.NodeUUID != v.leaveIdentity.NodeUUID) {
			v.confirm.done = true
			v.confirmOwner = nil
			v.leaveIdentity = nil
			v.replaceStatus(nil, "cluster changed; confirm leave again")
			return nil
		}
		cmd := v.confirm.Update(msg)
		if cmd != nil {
			v.replaceStatus(v.confirmOwner, "updating cluster...")
		}
		if !v.confirm.open() {
			v.confirmOwner = nil
			v.leaveIdentity = nil
		}
		return cmd
	}
	if v.mode != clusterInputNone {
		switch msg.String() {
		case "enter":
			if v.mode == clusterInputPin && v.responding != nil {
				return nil
			}
			return v.submit()
		case "esc":
			v.cancelInput()
			return nil
		}
		var cmd tea.Cmd
		v.input, cmd = v.input.Update(msg)
		return cmd
	}

	switch {
	case key.Matches(msg, clInviteKey):
		v.beginInput(clusterInputAddress, "host (or host:port; default 14321)")
		return textinput.Blink
	case key.Matches(msg, clAcceptKey):
		if v.pending != nil && v.pending.InviteID != v.respondingID {
			v.beginInput(clusterInputPin, "PIN from inviting node")
			v.inputInviteID = v.pending.InviteID
			return textinput.Blink
		}
		return nil
	case key.Matches(msg, clDeclineKey):
		if v.pending != nil {
			return v.respondToInvite(v.pending.InviteID, false, "")
		}
		return nil
	case key.Matches(msg, clRemoveKey):
		return v.removeSelected()
	case key.Matches(msg, clLeaveKey):
		return v.leaveCluster()
	}
	var cmd tea.Cmd
	v.table, cmd = v.table.Update(msg)
	return cmd
}

func (v *clusterView) beginInput(mode clusterInputMode, placeholder string) {
	v.mode = mode
	v.input.SetValue("")
	v.input.Placeholder = placeholder
	v.input.Focus()
}

func (v *clusterView) cancelInput() {
	v.mode = clusterInputNone
	v.inputInviteID = ""
	v.input.SetValue("")
	v.input.Blur()
}

func (v *clusterView) submit() tea.Cmd {
	val := v.input.Value()
	mode, id := v.mode, v.inputInviteID
	v.cancelInput()
	switch mode {
	case clusterInputAddress:
		val = strings.TrimSpace(val)
		if val == "" {
			v.replaceStatus(nil, "address required")
			return nil
		}
		// nvpair-cluster-manager treats "address" as a bare host and appends the
		// port itself (default 14321). If the operator typed host:port, split
		// it so the port lands in the manager's separate int field instead of
		// being glued onto the host (which would dial [host:port]:14321).
		params := map[string]any{"address": val}
		if host, portStr, err := net.SplitHostPort(val); err == nil {
			if port, perr := strconv.Atoi(portStr); perr == nil {
				params["address"] = host
				params["port"] = port
			}
		}
		owner := v.outbound.begin()
		v.status = "inviting " + val + "..."
		return inviteNodeCmd(v.client, params, func(res inviteNodeResult, err error) tea.Msg {
			return clusterInviteMsg{owner: owner, res: res, err: err}
		})
	case clusterInputPin:
		return v.respondToInvite(id, true, val)
	}
	return nil
}

func (v *clusterView) respondToInvite(id string, accept bool, pin string) tea.Cmd {
	if id == "" || v.responding != nil || v.pending == nil || v.pending.InviteID != id {
		return nil
	}
	params := map[string]any{"inviteId": id, "accept": accept}
	if accept {
		if !validInvitePIN(&pin) {
			v.pending.invalidPIN = true
			return nil
		}
		params["pin"] = pin
	}
	v.inviteStatus = nil
	v.pending.invalidPIN = false
	v.pending.Reason = ""
	v.pending.AttemptsRemaining = nil
	what, want := "decline invite", "declined"
	if accept {
		what, want = "accept invite", "paired"
	}
	owner := new(inviteAction)
	v.replaceStatus(owner, what+"...")
	v.respondingID, v.responding = id, owner
	return call(v.client, "cluster:respond-to-invite", params, func(msg *rpc.Message, err error) tea.Msg {
		var res inboundInviteResult
		if err == nil {
			err = decodeParams(msg.Result, &res)
		}
		return clusterRespondMsg{owner: owner, what: what, want: want, res: res, err: err}
	})
}

// leaveCluster unjoins this node from its cluster (cluster:leave). The
// cluster-manager tears down local trust and pushes cluster:identity-changed
// (empty) + nodes:changed (empty), which refresh the view; the broker persists
// the now-unclustered state so the node stays out after a restart.
func (v *clusterView) leaveCluster() tea.Cmd {
	if !v.identityReady {
		v.replaceStatus(nil, "waiting for cluster identity; cannot confirm leave")
		return nil
	}
	if v.identity.ClusterID == "" {
		v.replaceStatus(nil, "not in a cluster")
		return nil
	}
	id := v.identity
	v.leaveIdentity = &id
	owner := new(inviteAction)
	v.confirmOwner = owner
	cmd := call(v.client, "cluster:leave", nil, func(_ *rpc.Message, err error) tea.Msg {
		return clusterActionMsg{owner: owner, what: "leave cluster", err: err}
	})
	v.confirm = newConfirm("Leave cluster?", fmt.Sprintf("Leave cluster %s on %s (%s)? This removes this node's cluster trust.", id.ClusterID, id.Name, id.NodeUUID), cmd)
	return nil
}

func (v *clusterView) removeSelected() tea.Cmd {
	idx := v.table.Cursor()
	if idx < 0 || idx >= len(v.nodes) {
		return nil
	}
	n := v.nodes[idx]
	// Remove by the stable nodeUuid, not the display name: a member that renamed
	// its PC still carries the same UUID, so keying on the (possibly stale) shown
	// name would silently fail to match. Fall back to nodeId only if the
	// manager didn't supply a UUID.
	params := map[string]string{}
	if n.NodeUUID != "" {
		params["nodeUuid"] = n.NodeUUID
	} else {
		params["nodeId"] = n.ID
	}
	owner := new(inviteAction)
	cmd := call(v.client, "nodes:remove", params, func(_ *rpc.Message, err error) tea.Msg {
		return clusterActionMsg{owner: owner, what: "remove " + n.ID, err: err}
	})
	v.confirmOwner = owner
	v.leaveIdentity = nil
	v.confirm = newConfirm("Remove cluster member?", fmt.Sprintf("Remove %s (%s, %s) from the cluster?", n.Name, n.ID, n.NodeUUID), cmd)
	return nil
}

func (v *clusterView) setNodes(nodes []clusterNode) {
	v.nodes = nodes
	rows := make([]table.Row, 0, len(nodes))
	for _, n := range nodes {
		rows = append(rows, table.Row{
			truncate(n.ID, 14),
			n.Name,
			n.State,
			strconv.Itoa(n.Port),
		})
	}
	v.table.SetRows(rows)
}

func (v *clusterView) View() string {
	var b strings.Builder
	cluster := v.identity.ClusterID
	if cluster == "" {
		cluster = "(none - invite a node to form one)"
	}
	b.WriteString(titleStyle.Render("This node"))
	b.WriteByte('\n')
	b.WriteString(fmt.Sprintf("  name=%s  nodeId=%s\n", v.identity.Name, truncate(v.identity.NodeID, 24)))
	b.WriteString("  cluster=" + cluster + "\n\n")

	b.WriteString(titleStyle.Render("Members"))
	b.WriteByte('\n')
	if len(v.nodes) == 0 {
		b.WriteString(footerStyle.Render("No members."))
	} else {
		b.WriteString(v.table.View())
	}

	if v.pending != nil && v.pending.InviteID != v.respondingID {
		prompt := "invite received from " + v.pending.FromNodeName + " - press a to accept, d to decline"
		if remaining := v.pending.AttemptsRemaining; remaining != nil {
			unit := "attempts"
			if *remaining == 1 {
				unit = "attempt"
			}
			prompt += fmt.Sprintf(" - incorrect PIN (%d %s remaining)", *remaining, unit)
		}
		if v.pending.invalidPIN {
			prompt += " - PIN must be six ASCII digits"
		}
		b.WriteString("\n" + footerStyle.Render(prompt))
	}
	if v.mode != clusterInputNone {
		b.WriteString("\n" + v.input.View())
	}
	if v.confirm.open() {
		b.WriteString("\n" + v.confirm.View())
	}
	if v.status != "" {
		b.WriteString("\n" + footerStyle.Render(v.status))
	}
	return b.String()
}

func (v *clusterView) Help() []key.Binding {
	if v.confirm.open() {
		return v.confirm.Help()
	}
	return []key.Binding{clInviteKey, clAcceptKey, clDeclineKey, clRemoveKey, clLeaveKey}
}
