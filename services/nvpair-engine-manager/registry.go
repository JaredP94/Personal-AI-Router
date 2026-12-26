// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
)

// ManifestSchemaVersion is the highest manifest_version this binary
// understands. A manifest declaring a higher version is rejected (the
// author is asking for fields/behavior we don't have); unknown
// optional fields within a supported version are ignored so additive
// schema growth stays backward compatible.
const ManifestSchemaVersion = 1

// allowedPlaceholders is the set of `{token}`s the runner can resolve
// at execution time. Validation rejects any other token so a typo in
// a manifest fails at load with a clear message rather than at run
// time with a mangled command line.
var allowedPlaceholders = map[string]bool{
	"bin":         true,
	"cli":         true,
	"host":        true,
	"port":        true,
	"download":    true,
	"install_dir": true,
	"models_dir":  true,
}

var placeholderRe = regexp.MustCompile(`\{([a-zA-Z_][a-zA-Z0-9_]*)\}`)

// engineNameRe restricts engine names to a safe charset — the name is
// used as a filesystem path component (the per-engine install dir), so
// it must not contain separators (and "."/".." are rejected separately).
var engineNameRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// Manifest is one engine's declarative definition. Behavior lives in
// JSON; the engine-agnostic runner executes it. The bundled manifests
// under manifests/ are the authoring reference.
type Manifest struct {
	Engine          string              `json:"engine"`
	DisplayName     string              `json:"display_name"`
	ManifestVersion int                 `json:"manifest_version"`
	Platforms       map[string]Platform `json:"platforms"`
	Actions         map[string]Action   `json:"actions,omitempty"`
}

// Platform is the per-`<goos>/<goarch>` block. Variance lives here
// first; OS-specific Go code is the fallback only for primitives a
// manifest cannot express (process termination, console hiding).
type Platform struct {
	Detect []string `json:"detect,omitempty"`
	// DetectRequires lists files that must also exist (e.g. a launcher target).
	DetectRequires []string   `json:"detect_requires,omitempty"`
	Install        *Install   `json:"install,omitempty"`
	Uninstall      *Uninstall `json:"uninstall,omitempty"`
	Runtime        Runtime    `json:"runtime"`
	// ModelsDir is the engine's on-disk model store, referenced elsewhere as
	// {models_dir}. Nothing this service removes may delete it: Uninstall
	// skips it, and validation rejects a removal at or inside it. It must be a
	// literal path, never derived from {install_dir}, which lives under the
	// app data root that "remove all data" deletes. Declare the engine's real
	// default so PAIR and a user's own copy of the engine share one library.
	ModelsDir string `json:"models_dir,omitempty"`
}

// Install describes how to obtain the engine in user mode. A pinned
// download (fetch.sha256 set) is checksum-verified before its `run`
// command executes; an unpinned fetch is HTTPS-only (see download).
type Install struct {
	Fetch *Fetch `json:"fetch,omitempty"`
	// FetchVariants replaces Fetch for a vendor that publishes one build per
	// OS release. The runner uses the first variant whose min_os_version the
	// host meets (macOS major version; 0 matches any), so list the newest
	// first.
	FetchVariants []Fetch  `json:"fetch_variants,omitempty"`
	Run           []string `json:"run,omitempty"`
	// DiskImage installs an app from the downloaded macOS disk image: the
	// runner mounts it read-only, copies App into Into unless an app is
	// already there, detaches it and, with Open, opens the app. The runner
	// owns the mount, so it is detached on every path, cancellation included.
	DiskImage *DiskImage      `json:"disk_image,omitempty"`
	Archive   *ArchiveInstall `json:"archive,omitempty"`
	// Creates names what the install puts in place, when that is somewhere a
	// user's own copy could already be (an app in /Applications). PAIR records
	// the install as its own only if Creates did not exist before it ran, so
	// uninstall never removes a copy the user installed.
	Creates string `json:"creates,omitempty"`
	// Script is an escape hatch for vendors that only ship a script
	// installer. It runs without checksum verification — strictly opt-in
	// and logged as unpinned. Prefer fetch+run whenever the vendor publishes
	// a script or artifact so remote content is downloaded before execution.
	Script []string `json:"script,omitempty"`
	// Mode defaults to "user" (user-scoped, no elevation). "admin" is
	// an explicit, rarely-used exception the runner surfaces loudly
	// rather than silently escalating.
	Mode string `json:"mode,omitempty"`
}

// Uninstall removes a user-mode install. Run is for work only a command can do
// — stopping the engine's own daemon, or invoking a vendor uninstaller. Remove
// lists the trees this service deletes itself, which is how model weights
// survive: the runner always skips the platform's ModelsDir, so a Remove entry
// that contains the model store takes everything except the models. Prefer
// Remove over an `rm -rf` in Run; a shell string cannot be checked.
type Uninstall struct {
	Run    []string `json:"run,omitempty"`
	Remove []string `json:"remove,omitempty"`
	// CLIRoots declares the directories whose CLI files Run removes. Command
	// mode refuses uninstall unless the resolved CLI is within one of these
	// roots. Paths expand environment, ~ and {install_dir}; no roots means no
	// command-mode uninstall. Process mode retains its managed-directory guard.
	CLIRoots []string `json:"cli_roots,omitempty"`
}

// Fetch is an engine download. SHA256, when set, pins it (verified
// before run); when empty the download is HTTPS-only with a warning.
type Fetch struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	// MinOSVersion is the lowest host OS major version this download supports;
	// it applies to fetch_variants only.
	MinOSVersion int `json:"min_os_version,omitempty"`
}

// DiskImage is an app bundle to copy out of a downloaded disk image.
type DiskImage struct {
	App  string `json:"app"`
	Into string `json:"into"`
	Open bool   `json:"open,omitempty"`
}

// fetchFor returns the download for a host OS major version: the single
// fetch, or the first variant the host meets. Nil when no variant fits.
func (i *Install) fetchFor(osMajor int) *Fetch {
	if i.Fetch != nil {
		return i.Fetch
	}
	for idx := range i.FetchVariants {
		if i.FetchVariants[idx].MinOSVersion <= osMajor {
			return &i.FetchVariants[idx]
		}
	}
	return nil
}

// Runtime is how to launch + probe the engine. By default the launched
// engine binds loopback; an engine may set Bind (substituted as {host})
// to listen elsewhere — inference engines use "0.0.0.0" to serve the
// cluster — and a per-call bind (engine:start) overrides it. Readiness
// and health probes always target 127.0.0.1, which a 0.0.0.0 listener
// also answers. The open default is an interim exception to loopback-only and
// should be narrowed once authenticated inference transport is available.
//
// Mode selects the lifecycle model:
//   - "process" (default): the engine is a foreground process this
//     service spawns and owns; liveness = the process is alive.
//   - "command": the engine is a daemon brought up/down by commands
//     (e.g. LM Studio's `lms`); liveness = the readiness/health probe,
//     and Stop.Cmd brings it down.
type Runtime struct {
	EditableLaunch *EditableLaunch   `json:"editable_launch,omitempty"`
	LaunchArgs     *[]string         `json:"launch_args,omitempty"` // literal arguments after managed fields
	LaunchEnv      *[]string         `json:"launch_env,omitempty"`  // complete literal explicit environment
	Mode           string            `json:"mode,omitempty"`
	Bin            string            `json:"bin,omitempty"`
	Args           []string          `json:"args,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	Port           int               `json:"port"`            // 0 => auto-assign a free loopback port
	Bind           string            `json:"bind,omitempty"`  // listen addr, substituted as {host}; "" => 127.0.0.1
	Start          [][]string        `json:"start,omitempty"` // command mode: ordered bring-up commands
	// CLI is an explicit control-CLI path, referenced elsewhere as {cli}.
	// In command mode it overrides Detect for both installation detection and
	// execution; when omitted, Detect is the ordered list of CLI candidates.
	// A process-mode engine may declare a separate optional control CLI.
	CLI    string    `json:"cli,omitempty"`
	Ready  *Probe    `json:"ready,omitempty"`
	Stop   *StopSpec `json:"stop,omitempty"`
	Health *Probe    `json:"health,omitempty"`
}

type EditableLaunch struct {
	OptionPolicy             string          `json:"option_policy,omitempty"`
	ForbiddenFlags           []string        `json:"forbidden_flags,omitempty"`
	ForbiddenEnv             []string        `json:"forbidden_env,omitempty"`
	NormalizeFlagUnderscores bool            `json:"normalize_flag_underscores,omitempty"`
	FixedArgs                []string        `json:"fixed_args"`
	Controls                 []LaunchControl `json:"controls"`
	StartIndex               int             `json:"start_index,omitempty"`
}

// LaunchControl binds CLI/environment syntax to PAIR policy fields. Value is a
// format such as "{server.port}" or "{server.host}:{server.port}". Implicit is
// the value supplied by flag presence; environment sources always take a value.
type LaunchControl struct {
	Flags    []string `json:"flags,omitempty"`
	Env      []string `json:"env,omitempty"`
	Value    string   `json:"value"`
	Implicit *string  `json:"implicit,omitempty"`
}

func (r *Runtime) modeOrDefault() string {
	if r.Mode == "" {
		return "process"
	}
	return r.Mode
}

// hasCustomLaunch reports whether the user supplied any literal argument or
// environment assignment. A saved override writes both keys, so the untouched
// one persists as an empty — not absent — slice. Emptiness, not nil, is what
// separates a default launch from a customized one.
func (r *Runtime) hasCustomLaunch() bool {
	return (r.LaunchArgs != nil && len(*r.LaunchArgs) > 0) ||
		(r.LaunchEnv != nil && len(*r.LaunchEnv) > 0)
}

// Probe is an HTTP or TCP reachability check. Exactly one of HTTP/TCP
// should be set; HTTP wins if both are.
type ProbeJSONMatch struct {
	Field string `json:"field"`
	Value string `json:"value"`
}

type Probe struct {
	JSONMatch *ProbeJSONMatch `json:"json_match,omitempty"`
	HTTP      string          `json:"http,omitempty"`   // url template, e.g. "http://127.0.0.1:{port}/"
	TCP       string          `json:"tcp,omitempty"`    // host:port template, e.g. "127.0.0.1:{port}"
	Status    int             `json:"status,omitempty"` // expected HTTP status (default 200)
	TimeoutS  int             `json:"timeout_s,omitempty"`
	IntervalS int             `json:"interval_s,omitempty"`
}

// StopSpec is how to terminate the engine. Default is a graceful
// signal followed by a forced kill after grace.
type StopSpec struct {
	Signal string   `json:"signal,omitempty"` // "term" (default) | "kill"
	Cmd    []string `json:"cmd,omitempty"`    // optional explicit stop command
	GraceS int      `json:"grace_s,omitempty"`
	// WaitForExit requires command-mode shutdown to confirm the serving PID
	// exits as well as releasing the listener. Most apps only stop the server.
	WaitForExit bool `json:"wait_for_exit,omitempty"`
}

// Action is a config-declared operation exposed over engine:action.
// Exactly one of HTTP (call the engine's loopback control API), Cmd
// (run a CLI command, e.g. `lms get`), or RemovePath (guarded filesystem
// delete) is set. Only a Cmd action templates the action's params as
// placeholders (e.g. {model}); an HTTP action sends params as the JSON
// request body.
type Action struct {
	Description string            `json:"description,omitempty"`
	HTTP        *ActionHTTP       `json:"http,omitempty"`
	Cmd         []string          `json:"cmd,omitempty"`
	RemovePath  *ActionRemovePath `json:"remove_path,omitempty"`
	// ModelResolution, when set, expands or resolves the model param:
	//   - "lms-get" on Cmd actions: try as-given → Hub id → Hugging Face URL.
	//   - "lms-disk-path" on RemovePath actions: map logical ids to on-disk
	//     files via `lms ls --json`.
	ModelResolution string `json:"model_resolution,omitempty"`
	// TimeoutS, when > 0 on an HTTP action, bounds how long the runner waits
	// for that action's response headers, in seconds; 0 means the 30 s
	// default. An engine sends nothing until a cold model load or a long
	// prefill finishes, so such an action declares a longer wait.
	TimeoutS int `json:"timeout_s,omitempty"`
	// Result, when set, declares how to extract a normalized string list from
	// this action's JSON response — the top-level array field to iterate and the
	// string field to pull from each element. engine:models uses it to turn
	// engine-specific list_models shapes (Ollama {models:[{name}]}, LM Studio
	// {models:[{key}]}) into a flat []string with no per-engine code in the runner.
	Result *ActionResult `json:"result,omitempty"`
	// RestartAfter restarts the engine once this action succeeds, for an action
	// that changes state the engine only reads at startup. LM Studio's
	// delete_model removes the files, but its server keeps serving the model
	// from an index it builds at startup and exposes no rescan operation, so
	// only a restart makes the deletion visible to clients. A stopped engine is
	// left stopped; a restart failure fails the action.
	RestartAfter bool `json:"restart_after,omitempty"`
}

// ActionResult is the list-extraction spec on an Action (see Action.Result).
type ActionResult struct {
	Array string `json:"array"` // top-level array field, e.g. "models" / "data"
	Field string `json:"field"` // string field per element, e.g. "name" / "id"
	// Match, when set, keeps only array elements that pass the ResultMatch
	// filter. It lets loaded_models reuse the same extractor as list_models
	// across engines whose list endpoint tags residency (LM Studio's
	// /api/v1/models models[].loaded_instances nonempty, or a string state
	// field) rather than returning a presence-only list (Ollama's /api/ps,
	// every row of which is resident and so needs no Match).
	Match *ResultMatch `json:"match,omitempty"`
}

// ResultMatch is the optional row filter on an ActionResult. Exactly one of
// In, Nonempty, or True must be set:
//   - In: keep the element when Field (decoded as a JSON string) equals one of In.
//   - Nonempty: keep the element when Field is a JSON array with length > 0
//     (LM Studio's /api/v1/models models[].loaded_instances).
//   - True: keep the element when Field is a JSON boolean true
//     (oMLX's /v1/models/status models[].loaded).
type ResultMatch struct {
	Field    string   `json:"field"`              // element field to test, e.g. "state" / "loaded_instances" / "loaded"
	In       []string `json:"in,omitempty"`       // accepted string values, e.g. ["loaded"]
	Nonempty bool     `json:"nonempty,omitempty"` // true → Field must be a nonempty JSON array
	True     bool     `json:"true,omitempty"`     // true → Field must decode as a JSON boolean true
}

// ActionRemovePath deletes a filesystem path declared in the manifest.
// Path and Root are templated; the resolved target must stay under Root.
type ActionRemovePath struct {
	Path string `json:"path"`
	Root string `json:"root"`
}

// ActionHTTP is a templated call against the engine's loopback base
// URL. The caller's params (engine:action params) are sent as the
// JSON request body; BodySchema is informational only.
type ActionHTTP struct {
	Method     string          `json:"method"`
	Path       string          `json:"path"`
	BodySchema json.RawMessage `json:"body_schema,omitempty"`
}

// ModeOrDefault returns the effective install mode ("user" when unset).
func (i *Install) ModeOrDefault() string {
	if i == nil || i.Mode == "" {
		return "user"
	}
	return i.Mode
}

// Registry holds validated manifests keyed by engine name.
type Registry struct {
	engines map[string]*Manifest
	// bundledRaw is the raw JSON of each bundled manifest (pre-merge),
	// keyed by engine name. LoadOverrideDir deep-merges a per-user
	// override onto this base so a partial override file pins only the
	// fields it sets (e.g. runtime.port) while inheriting everything else.
	bundledRaw map[string][]byte
}

// Get returns the manifest for an engine name.
func (r *Registry) Get(name string) (*Manifest, bool) {
	m, ok := r.engines[name]
	return m, ok
}

// Names returns all known engine names, sorted for stable output.
func (r *Registry) Names() []string {
	names := make([]string, 0, len(r.engines))
	for n := range r.engines {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// NewRegistry returns an empty registry ready for LoadDir / LoadFS.
func NewRegistry() *Registry {
	return &Registry{
		engines:    make(map[string]*Manifest),
		bundledRaw: make(map[string][]byte),
	}
}

// LoadRegistry reads *.json manifests from each filesystem dir in
// order; a later dir overrides an earlier one by engine name (so a
// user manifest shadows a bundled one). Missing dirs are skipped. An
// invalid manifest is a hard error naming the file.
func LoadRegistry(dirs ...string) (*Registry, error) {
	r := NewRegistry()
	for _, dir := range dirs {
		if err := r.LoadDir(dir); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// LoadDir merges all *.json manifests from a filesystem directory.
// A missing directory is not an error (skipped). Manifests already
// loaded are overridden by same-engine entries found here.
func (r *Registry) LoadDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read manifest dir %s: %w", dir, err)
	}
	sort.Slice(entries, func(a, b int) bool { return entries[a].Name() < entries[b].Name() })
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".json") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("read manifest %s: %w", p, err)
		}
		if _, err := r.addManifest(p, data); err != nil {
			return err
		}
	}
	return nil
}

// LoadFS merges all *.json manifests under root within an fs.FS — used
// for the manifests embedded in the binary via go:embed.
func (r *Registry) LoadFS(fsys fs.FS, root string) error {
	entries, err := fs.ReadDir(fsys, root)
	if err != nil {
		return fmt.Errorf("read embedded manifests %s: %w", root, err)
	}
	sort.Slice(entries, func(a, b int) bool { return entries[a].Name() < entries[b].Name() })
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(path.Ext(e.Name()), ".json") {
			continue
		}
		name := path.Join(root, e.Name())
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			return fmt.Errorf("read embedded manifest %s: %w", name, err)
		}
		eng, err := r.addManifest(name, data)
		if err != nil {
			return err
		}
		// Remember the raw bundled JSON so LoadOverrideDir can deep-merge
		// a per-user override onto it later.
		r.bundledRaw[eng] = append([]byte(nil), data...)
	}
	return nil
}

func (r *Registry) addManifest(src string, data []byte) (string, error) {
	m, err := parseManifest(src, data)
	if err != nil {
		return "", err
	}
	r.engines[m.Engine] = m
	return m.Engine, nil
}

func parseManifest(src string, data []byte) (*Manifest, error) {
	merged, err := applyPlatformDefaults(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", src, err)
	}
	var m Manifest
	if err := json.Unmarshal(merged, &m); err != nil {
		return nil, fmt.Errorf("%s: invalid JSON: %w", src, err)
	}
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", src, err)
	}
	return &m, nil
}

// isManifestFile is the loader's rule for which directory entries it reads.
func isManifestFile(e fs.DirEntry) bool {
	return !e.IsDir() && strings.EqualFold(filepath.Ext(e.Name()), ".json")
}

// namedEngine is the engine an override file says it is for.
func namedEngine(data []byte) (string, error) {
	var named struct {
		Engine string `json:"engine"`
	}
	err := json.Unmarshal(data, &named)
	return named.Engine, err
}

// otherOverrideNames reports whether a file other than <engine>.json in dir
// would be loaded for engine by LoadOverrideDir. On a case-insensitive volume,
// an entry whose name differs only in case and is the same file as
// <engine>.json counts as the engine's own file. A file that cannot be read
// or fails the loader's merge or manifest validation does not count.
func (r *Registry) otherOverrideNames(dir, engine string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	ownName := engine + ".json"
	var ownInfo os.FileInfo
	ownInfoTried := false
	for _, e := range entries {
		if !isManifestFile(e) {
			continue
		}
		name := e.Name()
		if name == ownName {
			continue
		}
		if strings.EqualFold(name, ownName) {
			if !ownInfoTried {
				ownInfoTried = true
				ownInfo, _ = os.Stat(filepath.Join(dir, ownName))
			}
			if ownInfo != nil {
				if info, err := os.Stat(filepath.Join(dir, name)); err == nil && os.SameFile(ownInfo, info) {
					continue
				}
			}
		}
		p := filepath.Join(dir, name)
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		merged, err := r.mergeOntoBundled(data)
		if err != nil {
			continue
		}
		m, err := parseManifest(p, merged)
		if err != nil {
			continue
		}
		if m.Engine == engine {
			return true, nil
		}
	}
	return false, nil
}

// resolveOverride returns the host runtime that <engine>.json in dir gives over
// the bundled manifest; a missing file means the bundled values. The loader
// applies every valid file naming the engine, so when another one would be
// loaded, that file alone says nothing about memory: found is false, as it is
// when neither a file nor a bundled manifest says anything about the engine.
func (r *Registry) resolveOverride(dir, engine string) (rt Runtime, found bool, err error) {
	return r.resolveRuntime(dir, engine, false)
}

// resolveRuntime can require an actual override rather than falling back to
// the bundled manifest. In either mode, other files for the engine make the
// canonical file non-authoritative (E9a).
func (r *Registry) resolveRuntime(dir, engine string, requireOverride bool) (rt Runtime, found bool, err error) {
	if other, err := r.otherOverrideNames(dir, engine); err != nil || other {
		return Runtime{}, false, err
	}
	data, ok := r.bundledRaw[engine]
	path := filepath.Join(dir, engine+".json")
	override, err := os.ReadFile(path)
	switch {
	case os.IsNotExist(err):
		if requireOverride || !ok {
			return Runtime{}, false, nil
		}
	case err != nil:
		return Runtime{}, false, err
	default:
		name, err := namedEngine(override)
		if err != nil {
			return Runtime{}, false, err
		}
		if name != engine {
			return Runtime{}, false, errors.New("override names another engine")
		}
		// A null block would erase the bundled values instead of keeping them.
		var parts map[string]any
		if err := json.Unmarshal(override, &parts); err != nil {
			return Runtime{}, false, err
		}
		for _, key := range []string{"runtime", "platforms"} {
			if _, err := overrideObject(parts, key); err != nil {
				return Runtime{}, false, err
			}
		}
		if data, err = r.mergeOntoBundled(override); err != nil {
			return Runtime{}, false, err
		}
	}
	m, err := parseManifest(path, data)
	if err != nil {
		return Runtime{}, false, err
	}
	platform, ok := m.HostPlatform()
	if !ok {
		return Runtime{}, false, errors.New("no platform for this host")
	}
	return platform.Runtime, true, nil
}

// LoadOverrideDir overlays per-user manifests from a config directory onto
// the bundled manifests already loaded via LoadFS. Unlike LoadDir's
// wholesale replace, each file is deep-merged onto the bundled manifest of
// the same engine (override keys win), so a partial override — e.g. just a
// changed runtime.port — pins only that field and keeps inheriting every
// other bundled value (install URLs, actions, fixes) across upgrades. A file
// for an engine with no bundled base is loaded standalone. A missing dir is
// not an error; a single bad file is skipped (logged) so it can't brick
// startup.
func (r *Registry) LoadOverrideDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read override dir %s: %w", dir, err)
	}
	sort.Slice(entries, func(a, b int) bool { return entries[a].Name() < entries[b].Name() })
	for _, e := range entries {
		if !isManifestFile(e) {
			continue
		}
		p := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(p)
		if err != nil {
			slog.Warn("skipping unreadable override manifest", "path", p, "err", err)
			continue
		}
		merged, err := r.mergeOntoBundled(data)
		if err != nil {
			slog.Warn("skipping invalid override manifest", "path", p, "err", err)
			continue
		}
		if _, err := r.addManifest(p, merged); err != nil {
			slog.Warn("skipping invalid override manifest", "path", p, "err", err)
			continue
		}
	}
	return nil
}

// bundledDefaultPort returns the host-platform runtime.port from the bundled
// (un-overridden) manifest for an engine, used to decide whether a chosen
// port is back at the default (so only its port override can be dropped).
func (r *Registry) bundledDefaultPort(engine string) (int, bool) {
	raw, ok := r.bundledRaw[engine]
	if !ok {
		return 0, false
	}
	merged, err := applyPlatformDefaults(raw)
	if err != nil {
		return 0, false
	}
	var m Manifest
	if err := json.Unmarshal(merged, &m); err != nil {
		return 0, false
	}
	p, ok := m.HostPlatform()
	if !ok {
		return 0, false
	}
	return p.Runtime.Port, true
}

// mergeOntoBundled deep-merges an override manifest's raw JSON onto the
// bundled manifest of the same engine (override wins). When the override
// declares no engine, or no bundled base exists for it, the override is
// returned unchanged to be loaded as a standalone manifest.
func (r *Registry) mergeOntoBundled(override []byte) ([]byte, error) {
	var om map[string]any
	if err := json.Unmarshal(override, &om); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	eng, _ := om["engine"].(string)
	base, ok := r.bundledRaw[eng]
	if eng == "" || !ok {
		return override, nil
	}
	var bm map[string]any
	if err := json.Unmarshal(base, &bm); err != nil {
		return nil, fmt.Errorf("bundled manifest for %q: %w", eng, err)
	}
	return json.Marshal(deepMerge(bm, om))
}

// applyPlatformDefaults implements manifest-level shared defaults: a
// top-level "detect" / "install" / "uninstall" / "runtime" block is
// merged into every entry under "platforms", with the per-platform block
// winning key-by-key. Nested objects (runtime, runtime.env, …) merge
// recursively; arrays and scalars are replaced wholesale. The merge runs
// at the JSON level before unmarshalling, so an omitted key truly
// inherits the default while an explicit zero value (e.g. "port": 0)
// still overrides — a distinction a Go zero value can't express. A
// manifest with no top-level defaults is returned unchanged, so fully
// per-platform manifests keep loading exactly as before.
func applyPlatformDefaults(data []byte) ([]byte, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	base := map[string]any{}
	for _, k := range []string{"detect", "detect_requires", "install", "uninstall", "runtime", "models_dir"} {
		raw, ok := top[k]
		if !ok {
			continue
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("top-level %s: %w", k, err)
		}
		base[k] = v
		delete(top, k) // these now live inside each platform after the merge
	}
	if len(base) == 0 {
		return data, nil // no shared defaults — nothing to merge
	}
	raw, ok := top["platforms"]
	if !ok {
		return data, nil // Validate() will report the missing platforms
	}
	var platforms map[string]json.RawMessage
	if err := json.Unmarshal(raw, &platforms); err != nil {
		return nil, fmt.Errorf("platforms: %w", err)
	}
	merged := make(map[string]any, len(platforms))
	for key, praw := range platforms {
		var pv map[string]any
		if err := json.Unmarshal(praw, &pv); err != nil {
			return nil, fmt.Errorf("platform %q: %w", key, err)
		}
		merged[key] = deepMerge(base, pv)
	}
	mb, err := json.Marshal(merged)
	if err != nil {
		return nil, err
	}
	top["platforms"] = mb
	return json.Marshal(top)
}

// deepMerge overlays override onto base and returns the result without
// mutating either: nested JSON objects merge recursively (override keys
// win); arrays and scalars are replaced by override.
func deepMerge(base, override map[string]any) map[string]any {
	out := make(map[string]any, len(base))
	for k, v := range base {
		out[k] = v
	}
	for k, ov := range override {
		if bv, ok := out[k]; ok {
			if bm, ok1 := bv.(map[string]any); ok1 {
				if om, ok2 := ov.(map[string]any); ok2 {
					out[k] = deepMerge(bm, om)
					continue
				}
			}
		}
		out[k] = ov
	}
	return out
}

// Validate enforces the schema rules. Errors are specific and
// human-readable so a manifest author can fix them without reading
// the code.
func (m *Manifest) Validate() error {
	if strings.TrimSpace(m.Engine) == "" {
		return errors.New("engine is required")
	}
	if !engineNameRe.MatchString(m.Engine) || m.Engine == "." || m.Engine == ".." {
		return fmt.Errorf("engine %q must match [A-Za-z0-9._-]+ (it is used as a filesystem path component)", m.Engine)
	}
	if strings.TrimSpace(m.DisplayName) == "" {
		return errors.New("display_name is required")
	}
	if m.ManifestVersion <= 0 {
		return errors.New("manifest_version must be >= 1")
	}
	if m.ManifestVersion > ManifestSchemaVersion {
		return fmt.Errorf("manifest_version %d is newer than supported %d", m.ManifestVersion, ManifestSchemaVersion)
	}
	if len(m.Platforms) == 0 {
		return errors.New("at least one platforms entry is required")
	}
	for key, p := range m.Platforms {
		if !validPlatformKey(key) {
			return fmt.Errorf("platform key %q must be \"<goos>/<goarch>\"", key)
		}
		if err := p.validate(key); err != nil {
			return err
		}
	}
	for name, a := range m.Actions {
		if err := a.validate(name); err != nil {
			return err
		}
		// restart_after promises the caller that the action's effect is visible
		// by the time it replies, and the runner keeps that promise by not
		// replying until the engine passes its readiness probe. Without a
		// runtime.ready the probe is a no-op: doStart returns the moment the
		// process is spawned, the reply races the engine's own startup, and the
		// caller can still be handed the pre-restart state. Fail at load rather
		// than ship a guarantee the manifest cannot keep.
		if a.RestartAfter {
			for key, p := range m.Platforms {
				if p.Runtime.Ready == nil {
					return fmt.Errorf("action %q: restart_after requires platform %q to declare runtime.ready (the restart is only observable once the engine is ready again)", name, key)
				}
			}
		}
	}
	return m.validatePlaceholders()
}

func (p *Platform) validate(key string) error {
	if policy := p.Runtime.EditableLaunch; policy != nil {
		if policy.StartIndex < 0 || (p.Runtime.modeOrDefault() == "command" && policy.StartIndex >= len(p.Runtime.Start)) {
			return fmt.Errorf("platform %q: invalid editable launch definition", key)
		}
		if _, err := formatLaunchText(policy.FixedArgs); err != nil {
			return fmt.Errorf("platform %q: invalid fixed launch arguments", key)
		}
		if err := policy.validateControls(); err != nil {
			return fmt.Errorf("platform %q: %w", key, err)
		}
	}
	if args := p.Runtime.LaunchArgs; args != nil {
		if p.Runtime.EditableLaunch == nil {
			return fmt.Errorf("platform %q: launch_args requires editable_launch", key)
		}
		if _, err := formatLaunchText(append([]string{"arguments"}, (*args)...)); err != nil {
			return fmt.Errorf("platform %q: invalid literal launch arguments", key)
		}
	}
	if env := p.Runtime.LaunchEnv; env != nil {
		if p.Runtime.EditableLaunch == nil {
			return fmt.Errorf("platform %q: launch_env requires editable_launch", key)
		}
		if _, err := literalEnvironment(*env); err != nil {
			return fmt.Errorf("platform %q: invalid literal launch environment", key)
		}
	}
	switch p.Runtime.modeOrDefault() {
	case "process":
		if strings.TrimSpace(p.Runtime.Bin) == "" {
			return fmt.Errorf("platform %q: runtime.bin is required in process mode", key)
		}
	case "command":
		if len(p.Runtime.Start) == 0 {
			return fmt.Errorf("platform %q: runtime.start is required in command mode", key)
		}
	default:
		return fmt.Errorf("platform %q: runtime.mode %q invalid (want \"process\" or \"command\")", key, p.Runtime.Mode)
	}
	if p.Install != nil {
		hasFetch := p.Install.Fetch != nil || len(p.Install.FetchVariants) > 0
		if len(p.Install.Script) > 0 && (hasFetch || len(p.Install.Run) > 0) {
			return fmt.Errorf("platform %q: install.script is mutually exclusive with fetch/run (a script install cannot also be checksum-pinned)", key)
		}
		if p.Install.Fetch != nil && len(p.Install.FetchVariants) > 0 {
			return fmt.Errorf("platform %q: install.fetch and install.fetch_variants are mutually exclusive", key)
		}
		if len(p.Install.Run) > 0 && !hasFetch {
			return fmt.Errorf("platform %q: install.run requires a fetch (the artifact the run command unpacks)", key)
		}
		if p.Install.Fetch != nil && strings.TrimSpace(p.Install.Fetch.URL) == "" {
			return fmt.Errorf("platform %q: install.fetch.url is required when fetch is present", key)
		}
		for _, v := range p.Install.FetchVariants {
			if strings.TrimSpace(v.URL) == "" {
				return fmt.Errorf("platform %q: every install.fetch_variants entry needs a url", key)
			}
			if v.MinOSVersion < 0 {
				return fmt.Errorf("platform %q: install.fetch_variants min_os_version must be >= 0", key)
			}
		}
		if di := p.Install.DiskImage; di != nil {
			if !hasFetch {
				return fmt.Errorf("platform %q: install.disk_image requires a fetch (the image it copies from)", key)
			}
			if di.App != filepath.Base(di.App) || !strings.HasSuffix(di.App, ".app") || strings.ContainsAny(di.App, `/\`) {
				return fmt.Errorf("platform %q: install.disk_image.app %q must be a bundle name such as Name.app", key, di.App)
			}
			// Disk images are macOS-only, and every bundled platform is
			// validated on every host, so the paths are checked as the POSIX
			// paths they are, not as the host would read them.
			if !strings.HasPrefix(key, "darwin/") {
				return fmt.Errorf("platform %q: install.disk_image is macOS-only", key)
			}
			if strings.Contains(di.Into, "{") || !path.IsAbs(di.Into) {
				return fmt.Errorf("platform %q: install.disk_image.into %q must be a literal absolute path", key, di.Into)
			}
			if p.Install.Creates != "" && path.Clean(p.Install.Creates) != path.Join(di.Into, di.App) {
				return fmt.Errorf("platform %q: install.creates must name the app disk_image copies", key)
			}
		}
		if p.Install.Archive != nil {
			if err := p.Install.validateArchive(); err != nil {
				return fmt.Errorf("platform %q: %w", key, err)
			}
		}
		if strings.Contains(p.Install.Creates, "{") {
			return fmt.Errorf("platform %q: install.creates %q must be a literal path", key, p.Install.Creates)
		}
		switch p.Install.Mode {
		case "", "user", "admin":
		default:
			return fmt.Errorf("platform %q: install.mode %q invalid (want \"user\" or \"admin\")", key, p.Install.Mode)
		}
	}
	if strings.Contains(p.ModelsDir, "{") && !(p.Install != nil && p.Install.Archive != nil && p.ModelsDir == "{install_dir}-models") {
		return fmt.Errorf("platform %q: models_dir %q must be a literal path, not a template — the model store must not be derived from the install directory", key, p.ModelsDir)
	}
	if p.Uninstall != nil {
		if len(p.Uninstall.Run) == 0 && len(p.Uninstall.Remove) == 0 {
			return fmt.Errorf("platform %q: uninstall needs run, remove, or both when present", key)
		}
		// Without a model store there is nothing for the runner to preserve, so
		// a removal would be the unconditional delete this field exists to
		// prevent.
		if len(p.Uninstall.Remove) > 0 && strings.TrimSpace(p.ModelsDir) == "" {
			return fmt.Errorf("platform %q: uninstall.remove requires models_dir, so the removal knows what to keep", key)
		}
		for _, target := range p.Uninstall.Remove {
			if strings.Contains(target, "{models_dir}") {
				return fmt.Errorf("platform %q: uninstall.remove %q names the model store — uninstall removes the engine, not the user's models", key, target)
			}
			resolved := filepath.Clean(expandPath(target))
			store := filepath.Clean(expandPath(p.ModelsDir))
			// Compared without case: one manifest runs on filesystems of both
			// kinds, and wherever case is ignored a second spelling is the store.
			if pathWithinRoot(strings.ToLower(store), strings.ToLower(resolved)) {
				return fmt.Errorf("platform %q: uninstall.remove %q is at or inside the model store %q — uninstall removes the engine, not the user's models", key, target, p.ModelsDir)
			}
		}
	}
	if sp := p.Runtime.Stop; sp != nil && sp.WaitForExit {
		if p.Runtime.modeOrDefault() != "command" || len(sp.Cmd) == 0 || p.Runtime.Ready == nil {
			return fmt.Errorf("platform %q: runtime.stop.wait_for_exit requires command mode, stop.cmd, and runtime.ready", key)
		}
	}
	if err := validateProbe(key, "ready", p.Runtime.Ready); err != nil {
		return err
	}
	if err := validateProbe(key, "health", p.Runtime.Health); err != nil {
		return err
	}
	return nil
}

// validateProbe rejects a present-but-empty probe. probe() treats a
// non-nil probe with neither http nor tcp set as "instantly ready", which
// would silently disable the readiness/health check the manifest author
// declared — so fail at load instead.
func validateProbe(key, which string, p *Probe) error {
	if p == nil {
		return nil
	}
	if p.JSONMatch != nil && (p.HTTP == "" || p.JSONMatch.Field == "" || p.JSONMatch.Value == "") {
		return fmt.Errorf("platform %q: runtime.%s.json_match requires HTTP, field and value", key, which)
	}
	if strings.TrimSpace(p.HTTP) == "" && strings.TrimSpace(p.TCP) == "" {
		return fmt.Errorf("platform %q: runtime.%s must set either http or tcp", key, which)
	}
	return nil
}

func (a *Action) validate(name string) error {
	hasHTTP := a.HTTP != nil
	hasCmd := len(a.Cmd) > 0
	hasRemovePath := a.RemovePath != nil
	kinds := 0
	if hasHTTP {
		kinds++
	}
	if hasCmd {
		kinds++
	}
	if hasRemovePath {
		kinds++
	}
	if kinds != 1 {
		return fmt.Errorf("action %q: exactly one of http, cmd, or remove_path is required", name)
	}
	if hasRemovePath {
		if strings.TrimSpace(a.RemovePath.Path) == "" || strings.TrimSpace(a.RemovePath.Root) == "" {
			return fmt.Errorf("action %q: remove_path.path and remove_path.root are required", name)
		}
	}
	if hasHTTP && (strings.TrimSpace(a.HTTP.Method) == "" || strings.TrimSpace(a.HTTP.Path) == "") {
		return fmt.Errorf("action %q: http.method and http.path are required", name)
	}
	if a.TimeoutS < 0 {
		return fmt.Errorf("action %q: timeout_s must be >= 0", name)
	}
	if a.TimeoutS > 0 && !hasHTTP {
		return fmt.Errorf("action %q: timeout_s requires an http action (it bounds the response-header wait)", name)
	}
	if a.Result != nil && (strings.TrimSpace(a.Result.Array) == "" || strings.TrimSpace(a.Result.Field) == "") {
		return fmt.Errorf("action %q: result.array and result.field are required when result is set", name)
	}
	if a.Result != nil && a.Result.Match != nil {
		m := a.Result.Match
		if strings.TrimSpace(m.Field) == "" {
			return fmt.Errorf("action %q: result.match.field is required when result.match is set", name)
		}
		hasIn := len(m.In) > 0
		modes := 0
		if hasIn {
			modes++
		}
		if m.Nonempty {
			modes++
		}
		if m.True {
			modes++
		}
		if modes != 1 {
			return fmt.Errorf("action %q: result.match requires exactly one of a non-empty in, nonempty=true, or true=true", name)
		}
	}
	if a.ModelResolution != "" {
		switch a.ModelResolution {
		case modelResolutionLMSGet:
			if !hasCmd {
				return fmt.Errorf("action %q: model_resolution requires a cmd action", name)
			}
			if !cmdReferencesModel(a.Cmd) {
				return fmt.Errorf("action %q: model_resolution requires the cmd to template {model}", name)
			}
		case modelResolutionLMSDiskPath:
			if !hasRemovePath {
				return fmt.Errorf("action %q: model_resolution %q requires remove_path", name, a.ModelResolution)
			}
		default:
			return fmt.Errorf("action %q: model_resolution %q invalid (want %q or %q)", name, a.ModelResolution, modelResolutionLMSGet, modelResolutionLMSDiskPath)
		}
	}
	return nil
}

// validatePlaceholders rejects any `{token}` outside allowedPlaceholders
// across every templated string in the manifest.
func (m *Manifest) validatePlaceholders() error {
	for _, s := range m.templatedStrings() {
		for _, match := range placeholderRe.FindAllStringSubmatch(s, -1) {
			if !allowedPlaceholders[match[1]] {
				return fmt.Errorf("unknown placeholder {%s} (allowed: %s)", match[1], strings.Join(allowedPlaceholderList(), ", "))
			}
		}
	}
	return nil
}

// allowedPlaceholderList returns the allowed placeholder names, sorted,
// so error messages can't drift from the actual allow-set.
func allowedPlaceholderList() []string {
	out := make([]string, 0, len(allowedPlaceholders))
	for k := range allowedPlaceholders {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// templatedStrings collects every string the runner resolves
// placeholders in, so validatePlaceholders can scan them all.
func (m *Manifest) templatedStrings() []string {
	var out []string
	for _, p := range m.Platforms {
		out = append(out, p.Detect...)
		out = append(out, p.DetectRequires...)
		if p.Install != nil {
			out = append(out, p.Install.Run...)
			out = append(out, p.Install.Script...)
		}
		if p.Uninstall != nil {
			out = append(out, p.Uninstall.Run...)
			out = append(out, p.Uninstall.Remove...)
			out = append(out, p.Uninstall.CLIRoots...)
		}
		out = append(out, p.Runtime.Bin)
		out = append(out, p.Runtime.Args...)
		for _, cmd := range p.Runtime.Start {
			out = append(out, cmd...)
		}
		for _, v := range p.Runtime.Env {
			out = append(out, v)
		}
		out = append(out, probeStrings(p.Runtime.Ready)...)
		out = append(out, probeStrings(p.Runtime.Health)...)
		if p.Runtime.Stop != nil {
			out = append(out, p.Runtime.Stop.Cmd...)
		}
	}
	for _, act := range m.Actions {
		if act.RemovePath != nil {
			out = append(out, act.RemovePath.Root)
			// Path may template caller params (e.g. {model}); validated at call time.
		}
	}
	// Action http.path / cmd are resolved from runtime params (e.g.
	// {model}), so they're validated at call time, not statically here.
	return out
}

func probeStrings(p *Probe) []string {
	if p == nil {
		return nil
	}
	return []string{p.HTTP, p.TCP}
}

// PlatformFor returns the platform block for the given goos/goarch.
func (m *Manifest) PlatformFor(goos, goarch string) (*Platform, bool) {
	key, ok := m.platformKeyFor(goos, goarch)
	if !ok {
		return nil, false
	}
	p := m.Platforms[key]
	return &p, true
}

// platformKeyFor shares the registry's matching rule with override persistence,
// which must edit the same block that PlatformFor selects when loading it.
func (m *Manifest) platformKeyFor(goos, goarch string) (string, bool) {
	key := goos + "/" + goarch
	_, ok := m.Platforms[key]
	return key, ok
}

// HostPlatform returns the platform block for the running host.
func (m *Manifest) HostPlatform() (*Platform, bool) {
	return m.PlatformFor(runtime.GOOS, runtime.GOARCH)
}

func validPlatformKey(k string) bool {
	parts := strings.Split(k, "/")
	return len(parts) == 2 && parts[0] != "" && parts[1] != ""
}

// resolvePlaceholders substitutes {token}s using vars and errors on
// any token not provided. Used at execution time once concrete values
// (bin path, chosen port, download path) are known.
func resolvePlaceholders(s string, vars map[string]string) (string, error) {
	var missing string
	out := placeholderRe.ReplaceAllStringFunc(s, func(tok string) string {
		name := tok[1 : len(tok)-1]
		if v, ok := vars[name]; ok {
			return v
		}
		if missing == "" {
			missing = name
		}
		return tok
	})
	if missing != "" {
		return "", fmt.Errorf("unresolved placeholder {%s}", missing)
	}
	return out, nil
}

// resolveArgs resolves placeholders across a slice (argv / args).
func resolveArgs(in []string, vars map[string]string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]string, len(in))
	for i, s := range in {
		r, err := resolvePlaceholders(s, vars)
		if err != nil {
			return nil, err
		}
		out[i] = r
	}
	return out, nil
}
