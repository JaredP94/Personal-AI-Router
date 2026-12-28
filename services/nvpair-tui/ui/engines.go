// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"fmt"
	"strconv"
	"strings"

	"nvpair-tui/rpc"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/table"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
)

// engineCapabilities is policy reported by Go for the engine's own host.
// Missing capabilities on an older peer decode to all-false.
type engineCapabilities struct {
	ListModels           bool `json:"list_models"`
	PullModel            bool `json:"pull_model"`
	DeleteModel          bool `json:"delete_model"`
	DeleteRestartsEngine bool `json:"delete_restarts_engine"`
	SetPort              bool `json:"set_port"`
	Install              bool `json:"install"`
	Uninstall            bool `json:"uninstall"`
}

// engineStatus mirrors the local or peer engine-manager's status snapshot.
type engineStatus struct {
	Engine       string             `json:"engine"`
	DisplayName  string             `json:"display_name"`
	Installed    bool               `json:"installed"`
	Running      bool               `json:"running"`
	Healthy      bool               `json:"healthy"`
	Port         int                `json:"port"`
	Capabilities engineCapabilities `json:"capabilities"`

	Blocked        bool   `json:"blocked"`
	BlockReason    string `json:"block_reason"`
	RecoveryAction string `json:"recovery_action"`
}

// enginesView manages inference engines on the selected node. Local state is
// kept live by engine notifications; peers are refreshed through the existing
// remote status method on selection and after lifecycle replies. Model inventory
// uses normalized local snapshots or peer discovery, with capability-gated actions.
type enginesView struct {
	client         *rpc.Client
	table          table.Model
	order          []string
	byName         map[string]engineStatus
	enginePorts    enginePortSnapshots
	status         string
	input          textinput.Model
	pulling        bool
	pullEngine     string
	pullNode       string
	editingPort    bool
	portEngine     string
	models         modelsPane
	confirm        *confirmPrompt
	downloads      []engineDownload
	downloadWorker *workerStatus
	inspection     engineInspection

	intentStatus       engineIntentStatus
	intentGeneration   uint64
	recoveryGeneration uint64

	// Empty target means local; peers are always keyed by hostUuid, never name.
	target         string
	discovered     []availableNode
	members        []clusterNode
	identity       clusterIdentity
	loadGeneration uint64
	stateGen       map[string]uint64

	width, height int
}

type enginesLoadedMsg struct {
	node       string
	generation uint64
	engines    []engineStatus
	err        error
}

type engineOpMsg struct {
	node   string
	what   string
	engine string
	status *engineStatus
	err    error
}

var (
	engTargetKey    = key.NewBinding(key.WithKeys("n"), key.WithHelp("n", "next node"))
	engStartKey     = key.NewBinding(key.WithKeys("s"), key.WithHelp("s", "start"))
	engStopKey      = key.NewBinding(key.WithKeys("x"), key.WithHelp("x", "stop"))
	engRestartKey   = key.NewBinding(key.WithKeys("r"), key.WithHelp("r", "restart"))
	engInstallKey   = key.NewBinding(key.WithKeys("i"), key.WithHelp("i", "install"))
	engUninstallKey = key.NewBinding(key.WithKeys("u"), key.WithHelp("u", "uninstall"))
	engPullKey      = key.NewBinding(key.WithKeys("p"), key.WithHelp("p", "pull model"))
	engPortKey      = key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "engine server port"))
	engInspectKey   = key.NewBinding(key.WithKeys("U"), key.WithHelp("U", "refresh local bundle inspection"))

	engRepairKey      = key.NewBinding(key.WithKeys("R"), key.WithHelp("R", "repair"))
	engResetIntentKey = key.NewBinding(key.WithKeys("Z"), key.WithHelp("Z", "reset on/off choices"))
)

func newEnginesView(client *rpc.Client) *enginesView {
	ti := textinput.New()
	ti.Placeholder = "model name (e.g. llama3.2)"
	v := &enginesView{client: client, byName: map[string]engineStatus{}, stateGen: map[string]uint64{}, input: ti}
	v.table = newTable(nil)
	v.models.table = newTable(nil)
	return v
}

func (e engineStatus) canInstall() bool {
	return e.Capabilities.Install && (!e.Blocked || e.RecoveryAction == "reinstall")
}

func (v *enginesView) Title() string {
	if v.target == "" {
		return "Engines — This node"
	}
	return "Engines — " + nodeLabel(v.target, v.identity, v.discovered, v.members)
}

func (v *enginesView) Init() tea.Cmd {
	return tea.Batch(
		call(v.client, "engine:subscribe", nil, func(_ *rpc.Message, _ error) tea.Msg { return nil }),
		v.loadCmd(),
	)
}

func (v *enginesView) loadCmd() tea.Cmd {
	return tea.Batch(v.loadCommands()...)
}

// Keep individual commands available to the epoch recovery collector, which
// awaits each snapshot before replaying intervening pushes.
func (v *enginesView) loadCommands() []tea.Cmd {
	v.invalidateStatusRefreshes()
	node, generation := v.target, v.loadGeneration
	method := "engine:get-installed"
	var params any
	if node != "" {
		method = "engine:remote-get-installed"
		params = map[string]string{"node": node}
	}
	load := call(v.client, method, params, func(msg *rpc.Message, err error) tea.Msg {
		var r struct {
			Engines []engineStatus `json:"engines"`
		}
		if err == nil {
			err = decodeParams(msg.Result, &r)
		}
		return enginesLoadedMsg{node: node, generation: generation, engines: r.Engines, err: err}
	})
	if intent := v.loadIntentStatusCmd(); intent != nil {
		return []tea.Cmd{load, intent}
	}
	return []tea.Cmd{load}
}

func (v *enginesView) SetSize(w, h int) {
	v.width, v.height = w, h
	const inst, run, heal, port = 10, 8, 8, 7
	// Bubbles pads every column on both sides. Reserve all ten cells so the
	// engine server port stays visible at ordinary terminal widths.
	name := clampWidth(w-inst-run-heal-port-10, 10)
	v.table.SetColumns([]table.Column{
		{Title: "ENGINE", Width: name},
		{Title: "INSTALLED", Width: inst},
		{Title: "RUNNING", Width: run},
		{Title: "HEALTHY", Width: heal},
		{Title: "PORT", Width: port},
	})
	v.table.SetWidth(w)
	v.sizeEnginePanes()
}

func (v *enginesView) sizeEnginePanes() {
	h := v.height
	if v.localInspectionActive() {
		h -= 6 // heading, four reported engine rows and vendor guidance
	}
	v.table.SetHeight(clampWidth(h-2, 1))
	v.sizeModels(v.width, h)
}

func (v *enginesView) Update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case epochChangedMsg:
		v.setInspectionActive(false)
		v.inspection.generation, v.inspection.ready = 0, false
		v.invalidateStatusRefreshes()
		v.enginePorts = nil
		v.identity = clusterIdentity{}
		v.models.selectionGeneration++
		v.confirm = nil
		v.intentStatus = engineIntentStatus{}
		v.intentGeneration++
		v.recoveryGeneration++
		v.interruptDownloads(nil)
		v.downloadWorker = nil
		return nil
	case DisconnectedMsg:
		v.invalidateStatusRefreshes()
		v.inspection.offline = true
		v.confirm = nil
		v.intentStatus = engineIntentStatus{}
		v.intentGeneration++
		v.recoveryGeneration++
		return v.setInspectionActive(false)
	case inspectionSubscribedMsg:
		if v.localInspectionActive() && msg.scope == v.inspection.scope && v.inspection.subscribing {
			v.inspection.subscribing, v.inspection.subscribed = false, msg.ok
			return v.hydrateInspection()
		}
		return nil
	case inspectionResultMsg:
		return v.finishInspection(msg)
	case workersLoadedMsg:
		if msg.err == nil {
			v.applyDownloadWorkers(msg.workers)
		}
		return nil
	case discoverySnapshotMsg:
		v.discovered = msg.nodes
		v.interruptMissingPeerDownloads()
		v.peerModelsChanged()
		return nil
	case clusterNodesMsg:
		if msg.err == nil {
			v.members = msg.nodes
		}
		return nil
	case clusterIdentityMsg:
		if msg.err == nil && v.identity.NodeUUID != msg.id.NodeUUID {
			v.identity = msg.id
			v.enginePorts = nil
			return v.loadEnginePortsCmd()
		}
		if msg.err == nil {
			v.identity = msg.id
		}
		return nil
	case engineIntentStatusMsg:
		if v.target == "" && msg.generation == v.intentGeneration {
			v.intentStatus = msg.status
		}
		return nil
	case engineRecoveryReplyMsg:
		return v.applyRecoveryReply(msg)
	case engineStatusRefreshMsg:
		if v.target == "" && msg.loadGeneration == v.loadGeneration && msg.stateGen == v.stateGen[msg.status.Engine] {
			v.merge(msg.status)
		}
		return nil
	case enginesLoadedMsg:
		if msg.node != v.target || msg.generation != v.loadGeneration {
			return nil
		}
		if msg.err != nil {
			v.status = "load engines failed: " + msg.err.Error()
			return nil
		}
		if v.status == "loading engines..." || strings.HasPrefix(v.status, "load engines failed:") {
			v.status = ""
		}
		v.order = nil
		v.byName = map[string]engineStatus{}
		for _, e := range msg.engines {
			v.merge(e)
		}
		v.refreshRows()
		if v.table.Cursor() < 0 {
			v.table.SetCursor(0)
		}
		v.refreshModels()
		if v.models.open && v.target == "" {
			return tea.Batch(v.loadModelsCmd(), v.loadEnginePortsCmd())
		}
		return v.loadEnginePortsCmd()

	case enginePortsMsg:
		if msg.err == nil && v.target == "" && msg.generation == v.loadGeneration {
			v.receiveEnginePorts(msg.snapshot)
		}
		return nil

	case llamaModelsMsg:
		if msg.node != v.target || msg.generation != v.models.generation || v.selectedEngine() != "llamacpp" {
			return nil
		}
		v.models.loading = false
		v.models.err, v.models.catalog, v.models.llama = msg.err, msg.catalog, msg.models
		v.refreshModels()
		return nil
	case llamaSettingsMsg:
		return v.previewLlamaStartup(msg)
	case llamaPreviewMsg:
		return v.confirmLlamaStartup(msg)

	case modelsLoadedMsg:
		if msg.node == v.target && msg.generation == v.models.generation {
			v.models.err = msg.err
			if msg.err == nil {
				v.models.inventory = msg.inventory
				if msg.node != "" {
					v.discovered = msg.nodes
				}
			} else {
				v.models.inventory = modelSnapshot{}
			}
			v.refreshModels()
		}
		return nil

	case downloadCancelMsg:
		i := v.downloadIndex(msg.id)
		if i >= 0 {
			if msg.err != nil {
				v.status = "Cancellation acceptance could not be confirmed; press c to retry."
			} else if !msg.accepted {
				v.status = "Canceling — awaiting the engine's final status."
			}
		}
		return nil

	case modelOpMsg:
		return v.modelOperationDone(msg)

	case engineOpMsg:
		if msg.node != v.target {
			return nil
		}
		if msg.err != nil {
			v.status = fmt.Sprintf("%s %s failed: %s", msg.what, msg.engine, msg.err.Error())
			if msg.node == "" && msg.what == "stop" {
				return v.refreshAfterStopError(msg.engine)
			}
		} else {
			v.status = fmt.Sprintf("%s %s ok", msg.what, msg.engine)
			if msg.status != nil && msg.status.Engine == msg.engine {
				v.merge(*msg.status)
			}
		}
		if msg.node != "" {
			return v.loadCmd()
		}
		return nil

	case NotificationMsg:
		if msg.Msg.Method == engineUpdatesChanged || msg.Msg.Method == engineUpdatesSource {
			return v.inspectionNotification(msg.Msg)
		}
		if msg.Msg.Method == "engine:pull-progress" || msg.Msg.Method == "engine:remote-progress" {
			var p downloadProgress
			if decodeParams(msg.Msg.Params, &p) == nil && p.Model != "" {
				return v.applyDownloadProgress(p)
			}
		}
		switch msg.Msg.Method {
		case "workers:update":
			var p struct {
				Workers []workerStatus `json:"workers"`
			}
			if decodeParams(msg.Msg.Params, &p) == nil {
				v.applyDownloadWorkers(p.Workers)
			}
			return nil
		case "discovery:nodes-changed":
			var nodes []availableNode
			if decodeParams(msg.Msg.Params, &nodes) == nil {
				v.discovered = nodes
				v.interruptMissingPeerDownloads()
				v.peerModelsChanged()
			}
			return nil
		case "nodes:changed":
			var p struct {
				Nodes []clusterNode `json:"nodes"`
			}
			if decodeParams(msg.Msg.Params, &p) == nil {
				v.members = p.Nodes
			}
			return nil
		}
		// Local pushes must never overwrite a peer's authoritative table or
		// operation status. Remote progress is not a completion signal; only
		// the RPC reply completes the pending remote action.
		if v.target != "" {
			return nil
		}
		switch msg.Msg.Method {
		case "engine:settings-changed":
			var result enginePortsMsg
			if decodeParams(msg.Msg.Params, &result.snapshot) == nil {
				v.receiveEnginePorts(result.snapshot)
			}
		case "engine:models-changed":
			if v.models.open && v.selectedEngine() == "llamacpp" {
				if v.models.catalog {
					return nil
				}
				return v.loadModelsCmd()
			}
			var p struct {
				Models modelSnapshot `json:"models"`
			}
			if decodeParams(msg.Msg.Params, &p) == nil {
				v.models.generation++
				v.models.err = nil
				v.models.inventory = p.Models
				v.refreshModels()
			}
		case "engine:state-changed":
			var e engineStatus
			if decodeParams(msg.Msg.Params, &e) == nil && e.Engine != "" {
				v.stateGen[e.Engine]++
				v.merge(e)
			}
		case "engine:install-progress":
			var p struct {
				Engine  string `json:"engine"`
				Stage   string `json:"stage"`
				Percent int    `json:"percent"`
				Error   string `json:"error"`
			}
			_ = decodeParams(msg.Msg.Params, &p)
			v.status = fmt.Sprintf("install %s: %s", p.Engine, p.Stage)
			if p.Stage == "failed" && p.Error != "" {
				v.status = fmt.Sprintf("install %s failed: %s", p.Engine, p.Error)
			} else if p.Percent > 0 {
				v.status += fmt.Sprintf(" (%d%%)", p.Percent)
			}

		}
		return nil

	case tea.KeyMsg:
		return v.handleKey(msg)
	}
	return nil
}

func (v *enginesView) CapturingInput() bool {
	return v.pulling || v.editingPort || v.models.searching || v.confirm.open()
}

func (v *enginesView) handleKey(msg tea.KeyMsg) tea.Cmd {
	if !v.CapturingInput() && key.Matches(msg, engCancelPullKey) {
		return v.cancelDownload()
	}
	if v.confirm.open() {
		return v.confirm.Update(msg)
	}
	if v.models.searching {
		switch msg.String() {
		case "enter":
			v.models.searching = false
			v.input.Blur()
			v.models.query = v.input.Value()
			return v.loadLlamaModelsCmd()
		case "esc":
			v.models.searching = false
			v.input.Blur()
			return nil
		}
		var cmd tea.Cmd
		v.input, cmd = v.input.Update(msg)
		return cmd
	}
	if v.editingPort {
		switch msg.String() {
		case "enter":
			return v.submitPort()
		case "esc":
			v.editingPort = false
			v.input.Blur()
			return nil
		}
		var cmd tea.Cmd
		v.input, cmd = v.input.Update(msg)
		return cmd
	}
	if v.pulling {
		switch msg.String() {
		case "enter":
			return v.submitPull()
		case "esc":
			v.pulling = false
			v.input.Blur()
			return nil
		}
		var cmd tea.Cmd
		v.input, cmd = v.input.Update(msg)
		return cmd
	}
	if v.selectedEngine() == "llamacpp" {
		switch {
		case key.Matches(msg, engCatalogKey):
			if !v.byName["llamacpp"].Capabilities.PullModel {
				return nil
			}
			v.models.open, v.models.catalog = true, !v.models.catalog
			v.models.err, v.models.query = nil, ""
			v.models.generation++
			v.models.loading = false
			v.models.llama = nil
			if !v.models.catalog && v.target != "" {
				v.refreshModels()
				return nil
			}
			return v.loadLlamaModelsCmd()
		case key.Matches(msg, engCatalogSearchKey):
			if !v.models.catalog || !v.byName["llamacpp"].Capabilities.PullModel {
				return nil
			}
			v.models.searching = true
			v.input.Placeholder = "Public catalog query (up to 100 characters)"
			v.input.SetValue(v.models.query)
			v.input.Focus()
			return textinput.Blink
		case key.Matches(msg, engSelectModelKey):
			return v.selectLlamaStartup(false)
		case key.Matches(msg, engRouterKey):
			return v.selectLlamaStartup(true)
		}
	}
	if key.Matches(msg, engTargetKey) {
		return v.cycleTarget()
	}
	if key.Matches(msg, engModelsKey) {
		return v.toggleModels()
	}
	if key.Matches(msg, engDeleteModelKey) {
		return v.confirmDeleteModel()
	}
	if key.Matches(msg, engPortKey) {
		engine := v.selectedEngine()
		if v.target != "" || engine == "" || !v.byName[engine].Capabilities.SetPort {
			return nil
		}
		v.portEngine = engine
		v.editingPort = true
		v.input.Placeholder = "engine server port (1–65535)"
		v.input.SetValue("")
		if snapshot, ok := v.enginePorts[engine]; ok {
			v.input.SetValue(strconv.Itoa(snapshot.Settings.ServerPort))
		}
		v.input.Focus()
		return textinput.Blink
	}
	if key.Matches(msg, engRepairKey) {
		v.confirmRepair()
		return nil
	}
	if key.Matches(msg, engResetIntentKey) {
		v.confirmIntentReset()
		return nil
	}
	if key.Matches(msg, engInspectKey) {
		return v.refreshInspection()
	}
	if key.Matches(msg, engPullKey) {
		engine := v.selectedEngine()
		if engine == "" || !v.byName[engine].Capabilities.PullModel {
			return nil
		}
		if engine == "llamacpp" && v.models.open && v.models.catalog {
			entry, ok := v.selectedLlamaEntry()
			if !ok {
				return nil
			}
			v.pullEngine, v.pullNode = engine, v.target
			v.input.SetValue(entry.ID)
			return v.submitPull()
		}
		v.pullEngine = engine
		v.pullNode = v.target
		v.pulling = true
		v.input.SetValue("")
		v.input.Placeholder = "model name (e.g. llama3.2)"
		v.input.Focus()
		return textinput.Blink
	}
	if cmd, handled := v.handleAction(msg); handled {
		return cmd
	}
	var cmd tea.Cmd
	if v.models.open {
		v.models.table, cmd = v.models.table.Update(msg)
	} else {
		v.table, cmd = v.table.Update(msg)
	}
	return cmd
}

// pullParams builds the engine:action{action:"pull_model"} params for a pull.
// The model name is sent under BOTH "name" and "model" — mirroring
// PullModelStream's own empty-params default — because the two engines key it
// differently: Ollama's pull_model is HTTP /api/pull (body key "name"), while
// LM Studio's is a CLI action `lms get {model}` resolved from the "model" key.
// Sending only one key silently no-ops the pull on the other engine.
func pullParams(engine, model string) map[string]any {
	return map[string]any{"engine": engine, "action": "pull_model", "params": map[string]string{"name": model, "model": model}}
}

// submitPull uses the node and engine captured when the name prompt opened.
// Progress is informational; the local or remote RPC reply reports completion
// with the long operation lifetime, including any terminal error.
func (v *enginesView) submitPull() tea.Cmd {
	v.pulling = false
	v.input.Blur()
	model := strings.TrimSpace(v.input.Value())
	engine, node := v.pullEngine, v.pullNode
	if model == "" || engine == "" {
		v.status = "model name required"
		return nil
	}
	id := downloadID()
	v.downloads = append(v.downloads, engineDownload{id: id, node: node, engine: engine, model: model, status: "pulling"})
	v.status = fmt.Sprintf("pull %s: %s...", engine, model)
	method := "engine:action"
	params := pullParams(engine, model)
	if node != "" {
		method = "engine:remote-pull-model"
		params = map[string]any{"node": node, "engine": engine, "model": model}
	}
	params["opId"] = id
	return callWithTimeout(v.client, method, params, pullOpTimeout, func(_ *rpc.Message, err error) tea.Msg {
		return modelOpMsg{node: node, action: "pull", model: model, engine: engine, opID: id, err: err}
	})
}

// submitPort edits the engine server's persistent port, not a proxy listener.
// Capture the engine at editor creation and the port at confirmation creation.
func (v *enginesView) submitPort() tea.Cmd {
	port, err := strconv.Atoi(strings.TrimSpace(v.input.Value()))
	if err != nil || port < 1 || port > 65535 {
		v.status = "engine server port must be an integer in 1–65535"
		return nil
	}
	v.editingPort = false
	v.input.Blur()
	engine := v.portEngine
	cmd := callWithTimeout(v.client, "engine:set-port", map[string]any{"engine": engine, "port": port}, lifecycleOpTimeout, func(msg *rpc.Message, err error) tea.Msg {
		var status engineStatus
		if err == nil {
			err = decodeParams(msg.Result, &status)
		}
		return engineOpMsg{what: "set-port", engine: engine, status: &status, err: err}
	})
	v.status = ""
	v.confirm = newConfirm("Change engine server port?", fmt.Sprintf("%s will restart on port %d if it is running.", engine, port), cmd)
	return nil
}

func (v *enginesView) handleAction(msg tea.KeyMsg) (tea.Cmd, bool) {
	var method, what string
	switch {
	case key.Matches(msg, engStartKey):
		method, what = "engine:start", "start"
	case key.Matches(msg, engStopKey):
		method, what = "engine:stop", "stop"
	case key.Matches(msg, engRestartKey):
		method, what = "engine:restart", "restart"
	case key.Matches(msg, engInstallKey):
		method, what = "engine:install", "install"
	case key.Matches(msg, engUninstallKey):
		method, what = "engine:uninstall", "uninstall"
	default:
		return nil, false
	}
	engine := v.selectedEngine()
	if engine == "" {
		return nil, true
	}
	e := v.byName[engine]
	if (what == "install" && !e.canInstall()) || (what == "uninstall" && !e.Capabilities.Uninstall) {
		return nil, true
	}
	node := v.target
	params := map[string]any{"engine": engine}
	timeout := callTimeout
	switch what {
	case "start", "stop", "restart", "uninstall":
		timeout = lifecycleOpTimeout
	case "install":
		timeout = longOpTimeout
	}
	if node != "" {
		if what != "start" && what != "stop" && what != "install" {
			return nil, true
		}
		method = "engine:remote-" + what
		params["node"] = node
		if what == "install" {
			params["start"] = true
		}
	}
	cmd := callWithTimeout(v.client, method, params, timeout, func(_ *rpc.Message, err error) tea.Msg {
		return engineOpMsg{node: node, what: what, engine: engine, err: err}
	})
	if what == "uninstall" {
		v.confirm = newConfirm("Uninstall engine?", fmt.Sprintf("Uninstall %s on This node? Inference stops, and files the engine's uninstaller removes are deleted.", engine), cmd)
		return nil, true
	}
	v.status = what + " " + engine + "..."
	return cmd, true
}

func (v *enginesView) selectedEngine() string {
	idx := v.table.Cursor()
	if idx < 0 || idx >= len(v.order) {
		return ""
	}
	return v.order[idx]
}

func (v *enginesView) merge(e engineStatus) {
	if _, ok := v.byName[e.Engine]; !ok {
		v.order = append(v.order, e.Engine)
	}
	v.byName[e.Engine] = e
	v.refreshRows()
}

func (v *enginesView) refreshRows() {
	rows := make([]table.Row, 0, len(v.order))
	for _, name := range v.order {
		e := v.byName[name]
		label := e.Engine
		if e.DisplayName != "" {
			label = e.DisplayName
		}
		port := "-"
		if e.Port != 0 {
			port = strconv.Itoa(e.Port)
		}
		rows = append(rows, table.Row{
			label,
			yesNo(e.Installed),
			yesNo(e.Running),
			yesNo(e.Healthy),
			port,
		})
	}
	v.table.SetRows(rows)
}

func (v *enginesView) View() string {
	details := v.engineDetailsView()
	// A line added below the table must take a row from its viewport; Bubble
	// Tea otherwise clips the top of the view (including the table header).
	if v.height > 0 {
		height := v.height - strings.Count(details, "\n")
		const headerRows = 2 // table title row and underline from newTable
		setHeight := func(t *table.Model, h int) {
			if h = clampWidth(h, headerRows+1); t.Height() != h-headerRows {
				t.SetHeight(h)
				t.MoveDown(0) // SetHeight alone can leave the selected row outside the viewport.
			}
		}
		setHeight(&v.table, height)
		setHeight(&v.models.table, height-1) // models pane title
	}
	if v.models.open {
		return v.modelsView() + details
	}
	if len(v.order) == 0 {
		return footerStyle.Render("No engines known on this host.") + details
	}
	return v.table.View() + details
}

func (v *enginesView) engineDetailsView() string {
	out := v.inspectionView()
	out += v.enginePortNotes()
	if e := v.byName[v.selectedEngine()]; e.Blocked && e.BlockReason != "" {
		out += "\n" + renderAtWidth(statusErrStyle, v.width, "Engine blocked: "+e.BlockReason)
	}
	if v.target == "" && v.intentStatus.State != "ok" && v.intentStatus.Message != "" {
		out += "\n" + renderAtWidth(statusErrStyle, v.width, v.intentStatus.Message)
		if v.canResetIntent() {
			out += "\n" + renderAtWidth(footerStyle, v.width, "Press Z to reset on/off choices.")
		}
	}
	if v.selectedEngine() == "llamacpp" {
		out += "\n" + renderAtWidth(footerStyle, v.width, "llama.cpp: macOS arm64 only; not notarized, like PAIR. Single-file Q4_K_M GGUF catalog.")
	}
	if v.confirm.open() {
		out += "\n" + v.confirm.viewAtWidth(v.width)
	}
	if downloads := v.downloadsView(); downloads != "" {
		out += "\n" + downloads
	}
	if v.models.searching {
		out += "\nsearch catalog: " + v.input.View()
	}
	if v.pulling {
		out += "\npull model: " + v.input.View()
	}
	if v.editingPort {
		out += "\nengine server port: " + v.input.View()
	}
	if v.status != "" {
		out += "\n" + renderAtWidth(footerStyle, v.width, v.status)
	}
	return out
}

func (v *enginesView) Help() []key.Binding {
	if v.confirm.open() {
		return v.confirm.Help()
	}
	bindings := []key.Binding{engTargetKey, engStartKey, engStopKey}
	for _, p := range v.downloads {
		if p.node == v.target && p.engine == v.selectedEngine() && p.canCancel {
			bindings = append(bindings, engCancelPullKey)
			break
		}
	}
	e := v.byName[v.selectedEngine()]
	// Keep the toggle visible to close an already-open unavailable pane.
	if e.Capabilities.ListModels || v.models.open {
		bindings = append(bindings, engModelsKey)
	}
	if v.target == "" {
		bindings = append(bindings, engRestartKey, engInspectKey)
	}
	if v.canRepair() {
		bindings = append(bindings, engRepairKey)
	}
	if v.canResetIntent() {
		bindings = append(bindings, engResetIntentKey)
	}
	if e.canInstall() {
		bindings = append(bindings, engInstallKey)
	}
	if v.target == "" {
		if e.Capabilities.Uninstall {
			bindings = append(bindings, engUninstallKey)
		}
		if e.Capabilities.SetPort {
			bindings = append(bindings, engPortKey)
		}
	}
	if v.selectedEngine() == "llamacpp" {
		if e.Capabilities.PullModel {
			bindings = append(bindings, engCatalogKey)
			if v.models.catalog {
				bindings = append(bindings, engCatalogSearchKey)
			}
		}
		if v.target == "" && e.Capabilities.ListModels {
			bindings = append(bindings, engRouterKey)
			if v.models.open && !v.models.catalog {
				bindings = append(bindings, engSelectModelKey)
			}
		}
	}
	if e.Capabilities.PullModel {
		bindings = append(bindings, engPullKey)
	}
	if v.models.open && e.Capabilities.DeleteModel && v.selectedModel() != "" {
		bindings = append(bindings, engDeleteModelKey)
	}
	return bindings
}

func (v *enginesView) cycleTarget() tea.Cmd {
	// Membership keeps offline peers selectable so their transport/trust errors
	// remain visible. Discovery contributes paired peers only, not strangers.
	targets := []string{""}
	seen := map[string]bool{"": true, v.identity.NodeUUID: true}
	add := func(uuid string) {
		if !seen[uuid] {
			targets = append(targets, uuid)
			seen[uuid] = true
		}
	}
	for _, n := range v.discovered {
		if n.Trusted {
			add(n.HostUUID)
		}
	}
	for _, n := range v.members {
		add(n.NodeUUID)
	}
	next := ""
	for i, target := range targets {
		if target == v.target {
			next = targets[(i+1)%len(targets)]
			break
		}
	}
	previous := v.target
	v.target = next
	var inspection tea.Cmd
	if previous != next {
		inspection = v.remountInspection()
	}
	v.enginePorts = nil
	v.models.loading = false
	v.models.searching = false
	v.models.query = ""
	v.models.catalog = false
	v.models.llama = nil
	v.models.selectionGeneration++
	v.models.generation++
	v.models.inventory = modelSnapshot{}
	v.models.err = nil
	v.models.open = false
	v.refreshModels()
	v.order = nil
	v.byName = map[string]engineStatus{}
	v.refreshRows()
	v.table.SetCursor(0)
	v.status = "loading engines..."
	load := v.loadCmd()
	if inspection != nil {
		return tea.Batch(load, inspection)
	}
	return load
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
