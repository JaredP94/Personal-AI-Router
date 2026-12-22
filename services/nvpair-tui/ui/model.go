// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"errors"
	"fmt"
	"strings"

	"nvpair-tui/rpc"

	"github.com/charmbracelet/bubbles/help"
	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// chromeHeight is the number of rows the shell reserves outside the
// content area: one header line, one tab-bar line, one footer line.
const chromeHeight = 3

// epochChangedMsg invalidates identity-relative UI actions before any new
// epoch's notifications or asynchronous recovery snapshots are applied.
type epochChangedMsg struct{}

// Model is the root Bubble Tea model: a tab bar over a set of Views, a
// header showing broker status, and a footer of contextual help. It owns
// the broker notification loop and routes messages to the views.
type Model struct {
	client *rpc.Client
	logCh  <-chan string
	keys   globalKeyMap
	help   help.Model

	views  []View
	active int

	width, height int

	ready          bool
	brokerVersion  string
	epoch          string
	connectionLoss error
	disconnected   bool
	showFullHelp   bool

	connectionSetup    bool
	setupErr           error // last setup failure; cleared once setup succeeds
	setupActive        bool  // a setup retry is in flight
	setupFailures      int
	listening          bool // exactly one waitForNotification is parked
	hydratedEpoch      string
	recoveryGeneration uint64
	recoveryActive     bool
	recoveryPushes     map[string]NotificationMsg
	// recoveryWorkloads holds workload upserts and removals seen during
	// recovery, in arrival order. They cannot share recoveryPushes: a removal
	// names only (origin, id) and drops every matching job, so the order of a
	// removal and a later upsert decides the outcome, and a map replays in no
	// particular order.
	recoveryWorkloads []NotificationMsg
}

// New builds the root model over a connected broker client, the broker's
// captured stderr line channel, and the set of views (tabs) to present, in tab
// order. The protocol epoch is learned from notification envelopes.
func New(client *rpc.Client, logCh <-chan string, views []View) Model {
	// Snapshots can arrive before the first terminal-size message. Initialize
	// table columns before any rows are applied, then resize on WindowSizeMsg.
	for _, v := range views {
		v.SetSize(80, 21)
	}
	return Model{
		client: client,
		logCh:  logCh,
		keys:   newGlobalKeyMap(),
		help:   help.New(),
		views:  views,
	}
}

// Init installs connection subscriptions and arms the notification/log loops.
// Ordered notification envelopes own epoch recovery.
func (m Model) Init() tea.Cmd {
	// Subscriptions are installed once per new transport, before consuming pushes.
	// All initial cached getters belong to the generation-owned recovery path.
	cmds := []tea.Cmd{m.setupConnection(), waitForLog(m.logCh)}
	for _, v := range m.views {
		switch v := v.(type) {
		case *healthView:
			cmds = append(cmds, v.pingCmd(), v.tickCmd())
		case *manualView:
			cmds = append(cmds, v.tickCmd())
		case *logsView:
			cmds = append(cmds, v.Init())
		}
	}
	return tea.Batch(cmds...)
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.help.Width = msg.Width
		m.resizeViews()
		return m, nil

	case tea.KeyMsg:
		// A view editing a text field (e.g. a port or PIN entry) captures
		// all keys, so global bindings like tab/q don't steal characters
		// mid-input.
		if v := m.activeView(); v != nil {
			if ic, ok := v.(inputCapturer); ok && ic.CapturingInput() {
				return m, v.Update(msg)
			}
		}
		switch {
		case key.Matches(msg, m.keys.Quit):
			return m, tea.Quit
		case key.Matches(msg, m.keys.Help):
			m.showFullHelp = !m.showFullHelp
			m.resizeViews()
			return m, nil
		case key.Matches(msg, m.keys.NextTab):
			return m.switchTab(1)
		case key.Matches(msg, m.keys.PrevTab):
			return m.switchTab(-1)
		}
		// Anything else is for the active view only.
		if v := m.activeView(); v != nil {
			return m, v.Update(msg)
		}
		return m, nil

	case connectionSetupMsg:
		m.setupActive = false
		if msg.err != nil {
			// Keep consuming: the disconnect / silence-loss exit must still fire and
			// the client's notification buffer must keep draining. Later inbound
			// traffic retries setup, a bounded number of times.
			m.setupErr = msg.err
			m.setupFailures++
			return m, m.listen()
		}
		m.connectionSetup, m.setupErr = true, nil
		return m, tea.Batch(m.listen(), m.syncInspection(), m.beginRecovery())

	case NotificationMsg:
		// Same-epoch traffic retries dirty hydration; no polling timer.
		var cmds []tea.Cmd
		if msg.Msg.Epoch != nil {
			if m.epoch != *msg.Msg.Epoch {
				cmds = append(cmds, m.broadcast(epochChangedMsg{})...)
			}
			m.epoch = *msg.Msg.Epoch
		}
		if msg.Msg.Method == "app:ready" {
			m.ready = true
			m.brokerVersion = readyVersion(msg.Msg)
		}
		if m.recoveryActive {
			if isWorkloadPush(msg.Msg.Method) {
				m.recoveryWorkloads = append(m.recoveryWorkloads, msg)
			} else if key := recoveryPushKey(msg); key != "" {
				m.recoveryPushes[key] = msg
			}
		}
		cmds = append(cmds, m.broadcast(msg)...)
		cmds = append(cmds, waitForNotification(m.client), m.retrySetup(), m.syncInspection(), m.beginRecovery())
		return m, tea.Batch(cmds...)

	case DisconnectedMsg:
		m.disconnected = true
		m.listening = false
		cmds := m.broadcast(msg)
		if errors.Is(m.client.Err(), rpc.ErrHeartbeatTimeout) {
			m.connectionLoss = rpc.ErrHeartbeatTimeout
			return m, tea.Quit
		}
		return m, tea.Batch(cmds...)

	case recoveryResultMsg:
		if !m.recoveryActive || msg.generation != m.recoveryGeneration {
			return m, nil
		}
		m.recoveryActive = false
		if msg.epoch != m.epoch {
			return m, m.beginRecovery() // exactly one latest follow-up
		}
		if msg.err != nil {
			return m, nil
		} // broker:resync failed: dirty; retry on later traffic
		var cmds []tea.Cmd
		for _, result := range msg.results {
			if m.recoveryResultSuperseded(result) {
				continue
			}
			cmds = append(cmds, m.broadcast(result)...)
		}
		// Newer facts and tombstones win over the fetched baseline.
		for _, push := range m.recoveryPushes {
			// Proxy pushes already issue their ordinary authoritative getter commands.
			// Replaying them would issue duplicate queries; skip the older baseline.
			if proxyPush(push.Msg.Method) {
				continue
			}
			cmds = append(cmds, m.broadcast(push)...)
		}
		for _, push := range m.recoveryWorkloads {
			cmds = append(cmds, m.broadcast(push)...)
		}
		m.recoveryPushes = nil
		m.recoveryWorkloads = nil
		// Hydrated even if optional getters errored: their views received the
		// error result, and healthy same-epoch traffic must not re-burst (§4).
		m.hydratedEpoch = msg.epoch
		return m, tea.Batch(cmds...)

	case LogLineMsg:
		cmds := m.broadcast(msg)
		cmds = append(cmds, waitForLog(m.logCh))
		return m, tea.Batch(cmds...)

	case LogClosedMsg:
		return m, nil

	default:
		// Background work (RPC results, ticks, spinner frames) goes to
		// every view; each ignores messages it doesn't own.
		return m, tea.Batch(m.broadcast(msg)...)
	}
}

// listen parks the single notification consumer unless it is already parked.
// A NotificationMsg re-arms it itself, so a second consumer would race the
// first and could reorder frames.
func (m *Model) listen() tea.Cmd {
	if m.listening {
		return nil
	}
	m.listening = true
	return waitForNotification(m.client)
}

// retrySetup re-runs a failed connection setup on inbound traffic, one attempt
// at a time and at most maxSetupAttempts per transport.
func (m *Model) retrySetup() tea.Cmd {
	if m.connectionSetup || m.setupErr == nil || m.setupActive || m.disconnected || m.setupFailures >= maxSetupAttempts {
		return nil
	}
	m.setupActive = true
	return m.setupConnection()
}

func (m Model) View() string {
	if m.width == 0 {
		return "starting..."
	}
	var b strings.Builder
	b.WriteString(m.headerView())
	b.WriteByte('\n')
	b.WriteString(m.tabBarView())
	b.WriteByte('\n')
	if v := m.activeView(); v != nil {
		b.WriteString(v.View())
	}
	b.WriteByte('\n')
	b.WriteString(m.footerView())
	return b.String()
}

func (m Model) switchTab(delta int) (tea.Model, tea.Cmd) {
	previous := m.active
	m.active = (m.active + delta + len(m.views)) % len(m.views)
	if m.active == previous {
		return m, nil
	}
	inspection := m.syncInspection()
	if v, ok := m.activeView().(*clusterView); ok && !m.disconnected {
		return m, tea.Batch(inspection, v.refreshInvite())
	}
	return m, inspection
}

// Only the visible Engines tab may mount inspection. Other engine state keeps
// using the connection-wide subscription and the ordinary recovery burst.
func (m *Model) syncInspection() tea.Cmd {
	var cmd tea.Cmd
	for i, view := range m.views {
		if v, ok := view.(*enginesView); ok {
			if next := v.setInspectionActive(i == m.active && m.connectionSetup && m.epoch != "" && !m.disconnected); next != nil {
				cmd = next
			}
		}
	}
	return cmd
}

func (m Model) activeView() View {
	if m.active < 0 || m.active >= len(m.views) {
		return nil
	}
	return m.views[m.active]
}

func (m *Model) broadcast(msg tea.Msg) []tea.Cmd {
	cmds := make([]tea.Cmd, 0, len(m.views))
	for _, v := range m.views {
		if c := v.Update(msg); c != nil {
			cmds = append(cmds, c)
		}
	}
	return cmds
}

func (m *Model) resizeViews() {
	footerH := 1
	if m.showFullHelp {
		footerH = len(m.views) // rough room for the full help block
	}
	contentH := m.height - (chromeHeight - 1) - footerH
	if contentH < 1 {
		contentH = 1
	}
	for _, v := range m.views {
		v.SetSize(m.width, contentH)
	}
}

func (m Model) headerView() string {
	left := titleStyle.Render("NVPAIR TUI")
	var status string
	switch {
	case m.disconnected:
		status = statusErrStyle.Render("broker disconnected")
	case m.setupErr != nil:
		status = statusErrStyle.Render("broker subscriptions failed")
	case m.ready:
		status = statusOKStyle.Render(fmt.Sprintf("broker ready  v%s%s", m.brokerVersion, epochSuffix(m.epoch)))
	default:
		status = footerStyle.Render("connecting to broker...")
	}
	gap := m.width - lipgloss.Width(left) - lipgloss.Width(status)
	if gap < 1 {
		gap = 1
	}
	return left + strings.Repeat(" ", gap) + status
}

func (m Model) tabBarView() string {
	cells := make([]string, len(m.views))
	for i, v := range m.views {
		label := fmt.Sprintf("%d %s", i+1, v.Title())
		if i == m.active {
			cells[i] = tabActiveStyle.Render(label)
		} else {
			cells[i] = tabInactiveStyle.Render(label)
		}
	}
	return lipgloss.JoinHorizontal(lipgloss.Top, cells...)
}

func (m Model) footerView() string {
	global := []key.Binding{m.keys.NextTab, m.keys.PrevTab, m.keys.Help, m.keys.Quit}
	var viewKeys []key.Binding
	if v := m.activeView(); v != nil {
		viewKeys = v.Help()
	}
	if m.showFullHelp {
		return m.help.FullHelpView([][]key.Binding{global, viewKeys})
	}
	return m.help.ShortHelpView(append(viewKeys, global...))
}

// epochSuffix renders the broker's protocol epoch for the header, or nothing
// while no epoch is known yet. The header is where a restart that re-fetched
// every snapshot becomes visible without opening the logs, which is the whole
// point of tracking the epoch; the value is a random UUID and carries no prompt,
// message or credential material.
func epochSuffix(epoch string) string {
	const shown = 8
	if epoch == "" {
		return ""
	}
	if len(epoch) > shown {
		epoch = epoch[:shown]
	}
	return "  epoch " + epoch
}

func readyVersion(msg *rpc.Message) string {
	var p struct {
		Version string `json:"version"`
	}
	_ = decodeParams(msg.Params, &p)
	return p.Version
}
