// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"fmt"
	"strings"
	"time"

	"nvpair-tui/rpc"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/table"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
)

// manualRefreshInterval re-lists manual nodes so the probe-driven
// reachability columns stay current (nvpair-manual-nodes re-probes every
// 10s).
const manualRefreshInterval = 10 * time.Second

// manualNode is the subset of nvpair-manual-nodes' ManualNodeStatus shown.
type manualNode struct {
	Kind                 string `json:"kind"`
	IdentityVerification string `json:"identityVerification"`
	FromCluster          bool   `json:"from_cluster"`
	ID                   string `json:"id"`
	Name                 string `json:"name"`
	Address              string `json:"address"`
	OllamaUp             bool   `json:"ollama_up"`
	NodeInfoUp           bool   `json:"node_info_up"`
}

// manualView manages user-added nodes that don't appear via mDNS: list,
// add by address, and remove. The list refreshes on a timer to reflect
// the manager's periodic reachability probes.
type manualView struct {
	client        *rpc.Client
	table         table.Model
	nodes         []manualNode
	input         textinput.Model
	adding        bool
	kind          string
	status        string
	confirm       *confirmPrompt
	confirmOwner  *inviteAction
	outbound      outboundInvite
	width, height int
}

// manualInviteMsg is the outcome of a cluster:invite-node sent from this tab.
// It is distinct from the Cluster tab's messages: every tab receives every RPC
// result, and each shows only its own invitation.
type manualInviteMsg struct {
	owner *inviteAction
	res   inviteNodeResult
	err   error
}

type manualNodesMsg struct {
	nodes []manualNode
	err   error
}

type manualTickMsg struct{}

type manualActionMsg struct {
	owner *inviteAction
	what  string
	err   error
}

type manualPairSavedMsg struct {
	owner   *inviteAction
	address string
	err     error
}

var (
	manualAddKey    = key.NewBinding(key.WithKeys("a"), key.WithHelp("a", "add PAIR machine"))
	manualEngineKey = key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "add engine only"))
	manualPairKey   = key.NewBinding(key.WithKeys("p"), key.WithHelp("p", "pair selected"))
	manualRemoveKey = key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "remove node"))
)

func newManualView(client *rpc.Client) *manualView {
	ti := textinput.New()
	// nvpair-manual-nodes appends its own fixed ports (11434 for Ollama, 14318
	// for node-info) to whatever's entered, so a host:port form yields a
	// malformed URL and the node always reads down. Only a bare host works.
	ti.Placeholder = "host"
	v := &manualView{client: client, input: ti}
	v.table = newTable(nil)
	return v
}

func (v *manualView) Title() string { return "Manual" }

func (v *manualView) Init() tea.Cmd {
	return tea.Batch(v.listCmd(), v.tickCmd())
}

func (v *manualView) listCmd() tea.Cmd {
	return call(v.client, "nodes/list", nil, func(msg *rpc.Message, err error) tea.Msg {
		if err != nil {
			return manualNodesMsg{err: err}
		}
		var r struct {
			Nodes []manualNode `json:"nodes"`
		}
		_ = decodeParams(msg.Result, &r)
		return manualNodesMsg{nodes: r.Nodes}
	})
}

func (v *manualView) tickCmd() tea.Cmd {
	return tea.Tick(manualRefreshInterval, func(time.Time) tea.Msg { return manualTickMsg{} })
}

func (v *manualView) SetSize(w, h int) {
	v.width, v.height = w, h
	const ollama, nodeinfo = 8, 24
	id := clampWidth((w-ollama-nodeinfo-2)/2, 8)
	addr := clampWidth(w-ollama-nodeinfo-id-2, 10)
	v.table.SetColumns([]table.Column{
		{Title: "ID", Width: id},
		{Title: "ADDRESS", Width: addr},
		{Title: "OLLAMA", Width: ollama},
		{Title: "KIND / VERIFICATION", Width: nodeinfo},
	})
	v.table.SetWidth(w)
	v.table.SetHeight(clampWidth(h-2, 1))
}

func (v *manualView) CapturingInput() bool { return v.adding || v.confirm.open() }

func (v *manualView) Update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case epochChangedMsg:
		v.outbound.claim(nil)
		v.status = ""
		return nil
	case manualNodesMsg:
		if msg.err == nil {
			v.setNodes(msg.nodes)
		}
		return nil
	case manualPairSavedMsg:
		if !v.outbound.owns(msg.owner) {
			return nil
		}
		if msg.err != nil {
			v.outbound.claim(nil)
			v.status = "add " + msg.address + " failed"
			return nil
		}
		// Persistence completed for the still-current add. Only now dispatch
		// the invite as its own generation; a repeated save cannot pair again.
		return v.pairCmd(msg.address)
	case manualInviteMsg:
		res, current := v.outbound.finish(msg.owner, msg.res)
		if !current {
			return nil
		}
		switch {
		case msg.err != nil:
			v.status = "pairing failed (address kept)"
		case res.State == "rejected":
			v.status = "pairing rejected: " + rejectReason(res.Reason)
		case res.State == "pending":
			v.status = "Pairing PIN: " + *res.Pin + " (read it to the joining node)"
		default:
			v.status = "pairing " + inviteOutcome(res.State, res.Reason) + " (address kept)"
		}
		return v.listCmd()
	case NotificationMsg:
		if end, ok := decodeInviteEnd(msg.Msg); ok && v.outbound.end(end) {
			v.status = "pairing " + inviteOutcome(end.State, end.Reason) + " (address kept)"
		}
		return nil
	case manualTickMsg:
		return tea.Batch(v.listCmd(), v.tickCmd())
	case manualActionMsg:
		if !v.outbound.owns(msg.owner) {
			return nil
		}
		if msg.err != nil {
			v.status = msg.what + " failed: " + msg.err.Error()
		} else {
			v.status = msg.what + " ok"
		}
		return v.listCmd()
	case tea.KeyMsg:
		return v.handleKey(msg)
	}
	return nil
}

func (v *manualView) handleKey(msg tea.KeyMsg) tea.Cmd {
	if v.confirm.open() {
		cmd := v.confirm.Update(msg)
		if cmd != nil {
			v.outbound.claim(v.confirmOwner)
			v.status = "removing node..."
		}
		if !v.confirm.open() {
			v.confirmOwner = nil
		}
		return cmd
	}
	if v.adding {
		switch msg.String() {
		case "enter":
			return v.submitAdd()
		case "esc":
			v.adding = false
			v.input.Blur()
			return nil
		}
		var cmd tea.Cmd
		v.input, cmd = v.input.Update(msg)
		return cmd
	}
	switch {
	case key.Matches(msg, manualPairKey):
		idx := v.table.Cursor()
		if idx >= 0 && idx < len(v.nodes) && v.nodes[idx].Kind == "pair" {
			return v.pairCmd(v.nodes[idx].Address)
		}
		return nil
	case key.Matches(msg, manualAddKey), key.Matches(msg, manualEngineKey):
		v.kind = "pair"
		if key.Matches(msg, manualEngineKey) {
			v.kind = "engine"
		}
		v.adding = true
		v.input.SetValue("")
		v.input.Focus()
		return textinput.Blink
	case key.Matches(msg, manualRemoveKey):
		return v.removeSelected()
	}
	var cmd tea.Cmd
	v.table, cmd = v.table.Update(msg)
	return cmd
}

func (v *manualView) submitAdd() tea.Cmd {
	v.adding = false
	v.input.Blur()
	addr := strings.TrimSpace(v.input.Value())
	owner := new(inviteAction)
	v.outbound.claim(owner)
	if addr == "" {
		v.status = "address required"
		return nil
	}
	kind := v.kind
	if kind == "" {
		kind = "pair"
	}
	v.status = "saving " + addr + "..."
	return call(v.client, "node/add", map[string]string{"address": addr, "kind": kind}, func(_ *rpc.Message, err error) tea.Msg {
		if kind == "pair" {
			return manualPairSavedMsg{owner: owner, address: addr, err: err}
		}
		return manualActionMsg{owner: owner, what: "add " + addr, err: err}
	})
}

func (v *manualView) pairCmd(address string) tea.Cmd {
	owner := v.outbound.begin()
	v.status = "inviting " + address + "..."
	return inviteNodeCmd(v.client, map[string]any{"address": address}, func(res inviteNodeResult, err error) tea.Msg {
		return manualInviteMsg{owner: owner, res: res, err: err}
	})
}

func (v *manualView) removeSelected() tea.Cmd {
	idx := v.table.Cursor()
	if idx < 0 || idx >= len(v.nodes) {
		return nil
	}
	n := v.nodes[idx]
	owner := new(inviteAction)
	cmd := call(v.client, "node/remove", map[string]string{"id": n.ID}, func(_ *rpc.Message, err error) tea.Msg {
		return manualActionMsg{owner: owner, what: "remove " + n.ID, err: err}
	})
	v.confirmOwner = owner
	v.confirm = newConfirm("Remove manual node?", fmt.Sprintf("Remove %s (%s, %s) from manual nodes?", n.Name, n.ID, n.Address), cmd)
	return nil
}

func (v *manualView) setNodes(nodes []manualNode) {
	v.nodes = nil
	rows := make([]table.Row, 0, len(nodes))
	for _, n := range nodes {
		if n.FromCluster {
			continue
		}
		v.nodes = append(v.nodes, n)
		rows = append(rows, table.Row{
			truncate(n.ID, 16),
			n.Address,
			yesNo(n.OllamaUp),
			n.Kind + " / " + n.IdentityVerification,
		})
	}
	v.table.SetRows(rows)
}

func (v *manualView) View() string {
	var b strings.Builder
	if len(v.nodes) == 0 {
		b.WriteString(footerStyle.Render("No manual entries. Press a for a PAIR machine or e for an engine."))
	} else {
		b.WriteString(v.table.View())
	}
	if v.adding {
		b.WriteString("\nadd " + v.kind + ": " + v.input.View())
		if v.kind == "engine" {
			b.WriteString("\nManual bypass: trusts no PAIR claims. A PAIR owner's engine needs LAN engine binding enabled.")
		}
	}
	if v.confirm.open() {
		b.WriteString("\n" + v.confirm.View())
	}
	if v.status != "" {
		b.WriteString("\n" + footerStyle.Render(v.status))
	}
	return b.String()
}

func (v *manualView) Help() []key.Binding {
	if v.confirm.open() {
		return v.confirm.Help()
	}
	return []key.Binding{manualAddKey, manualEngineKey, manualPairKey, manualRemoveKey}
}
