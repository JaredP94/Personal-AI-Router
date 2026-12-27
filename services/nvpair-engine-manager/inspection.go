// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

var inspectionEngines = [...]string{"ollama", "llamacpp", "lmstudio", "omlx"}

type inspectionEntry struct {
	Engine           string `json:"engine"`
	State            string `json:"state"`
	Reason           string `json:"reason"`
	InstalledVersion string `json:"installedVersion,omitempty"`
	BundleVersion    string `json:"bundleVersion,omitempty"`
}

type inspectionEntries [len(inspectionEngines)]inspectionEntry

type inspectionDescriptor struct {
	label string
	// Exact embedded descriptor reviewed for its platforms, URLs, digests,
	// variants, detection and recipes. This is not a hash of installed content.
	descriptorSHA256 string
}

var inspectionDescriptors = map[string]inspectionDescriptor{
	"ollama":   {"v0.40.15", "8865b388aa22c11eeed096ef65ee5aaf3615c13c2473832bb886675fb8738d42"},
	"llamacpp": {"b12171", "2b6ffe592c71733fbbbbfe4bb9b473bc6466af5b81f933a248512029a6028603"},
	"omlx":     {"v0.8.4", "14f78ff49961e3e4049ae91f5431f27df7d6a96d5913f1f28fb887d099ebaaa3"},
}

func inspectionLabel(engine string) string {
	pin, ok := inspectionDescriptors[engine]
	if !ok {
		return ""
	}
	raw, err := bundledManifests.ReadFile("manifests/" + engine + ".json")
	if err != nil {
		return ""
	}
	return pin.labelForDescriptor(raw)
}

func (pin inspectionDescriptor) labelForDescriptor(raw []byte) string {
	// Git may use CRLF in Windows checkouts. Normalize line endings only;
	// any actual descriptor/recipe edit still requires a reviewed binding.
	digest := sha256.Sum256(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n")))
	if hex.EncodeToString(digest[:]) != pin.descriptorSHA256 {
		return ""
	}
	return pin.label
}

func (row inspectionEntry) decision(state, reason string) inspectionEntry {
	row.State, row.Reason = state, reason
	return row
}

func (e *Executor) sampleInspection(ctx context.Context, busy inspectionMask) inspectionEntries {
	var out inspectionEntries
	for i, engine := range inspectionEngines {
		out[i] = e.inspectEngine(ctx, engine, busy&inspectionBit(engine) != 0)
	}
	return out
}

func (e *Executor) inspectEngine(ctx context.Context, engine string, forceBusy bool) inspectionEntry {
	row := inspectionEntry{Engine: engine}
	shipped, _ := e.inspection.bundled.Get(engine)
	if shipped == nil {
		return row.decision("blocked", "unsupported")
	}
	platform, supported := shipped.HostPlatform()
	if !supported || (engine == "omlx" && (platform.Install == nil || platform.Install.fetchFor(hostOSMajorVersion()) == nil)) {
		return row.decision("blocked", "unsupported")
	}
	row.BundleVersion = inspectionLabel(engine)
	switch engine {
	case "lmstudio":
		return row.decision("blocked", "guidance-only")
	case "omlx":
		return row.decision("blocked", "vendor-managed")
	}
	st, err := e.state(engine)
	if err != nil || !inspectionManifestMatches(shipped, st.manifest) {
		return row.decision("blocked", "override")
	}
	st.mu.Lock()
	live, root, adopted := *st.plat, st.installDir, st.adopted
	installed, selected, busy := st.installed, st.binPath, st.opDone != nil
	st.mu.Unlock()
	if !inspectionPlatformMatches(*platform, live) {
		return row.decision("blocked", "override")
	}
	if forceBusy || busy {
		return row.decision("blocked", "busy")
	}
	if recoveryPending(engineRecord(e.baseDir, engine)) {
		return row.decision("blocked", "recovery-pending")
	}
	return inspectInstallation(ctx, row, platform, root, adopted, installed, selected, runtime.GOOS)
}

// Compare effective descriptors against an independent embedded copy. Allow
// port changes and equivalent default launch representations, not overrides.
func inspectionManifestMatches(shipped, effective *Manifest) bool {
	if effective == nil || len(shipped.Platforms) != len(effective.Platforms) {
		return false
	}
	a, b := *shipped, *effective
	a.Platforms, b.Platforms = nil, nil
	a.Actions, b.Actions = nil, nil
	if !reflect.DeepEqual(a, b) || !inspectionActionsMatch(shipped.Actions, effective.Actions) {
		return false
	}
	for name, expected := range shipped.Platforms {
		actual, ok := effective.Platforms[name]
		if !ok || !inspectionPlatformMatches(expected, actual) {
			return false
		}
	}
	return true
}

func inspectionPlatformMatches(expected, actual Platform) bool {
	shipped, live := &expected.Runtime, &actual.Runtime
	live.Port = shipped.Port
	if shipped.modeOrDefault() == "process" && shipped.EditableLaunch != nil && !live.hasCustomLaunch() {
		// A saved empty env list inherits every process default. Ensure the
		// settings path's environment-key folding cannot drop a default.
		if shipped.LaunchEnv == nil && live.LaunchEnv != nil {
			keys := make(map[string]bool, len(shipped.Env))
			for key := range shipped.Env {
				keys[environmentKey(key)] = true
			}
			if len(keys) == len(shipped.Env) {
				live.LaunchEnv = nil
			}
		}
		if shipped.LaunchArgs == nil && live.LaunchArgs != nil && inspectionDefaultProcessArgs(*shipped) {
			live.LaunchArgs = nil
		}
	}
	return reflect.DeepEqual(expected, actual)
}

// An empty literal override replaces, rather than appends to, the process
// template. Compare the fixed literals and managed bindings symbolically;
// equality must hold for every effective host and port, not just a sample.
func inspectionDefaultProcessArgs(rt Runtime) bool {
	policy := rt.EditableLaunch
	for _, arg := range policy.FixedArgs {
		if placeholderRe.MatchString(arg) {
			return false // fixed arguments are literal, templates are not
		}
	}
	args := slices.Clone(policy.FixedArgs)
	for _, control := range policy.Controls {
		if flag := control.flag(); flag != "" {
			if value, managed := control.managedValue("{host}", "{port}"); managed {
				if placeholderRe.MatchString(flag) || (value != "{host}" && value != "{port}") {
					return false
				}
				args = append(args, flag, value)
			}
		}
	}
	return slices.Equal(rt.Args, args)
}

// The registry's deep merge re-encodes the manifest. Its only raw JSON
// member is informational action schema metadata; compare it by value rather
// than treating that re-encoding as an unrelated override.
func inspectionActionsMatch(shipped, effective map[string]Action) bool {
	if len(shipped) != len(effective) {
		return false
	}
	for name, a := range shipped {
		b, ok := effective[name]
		if !ok || (a.HTTP == nil) != (b.HTTP == nil) {
			return false
		}
		if a.HTTP != nil {
			if a.HTTP.Method != b.HTTP.Method || a.HTTP.Path != b.HTTP.Path || !inspectionSchemaMatches(a.HTTP.BodySchema, b.HTTP.BodySchema) {
				return false
			}
		}
		a.HTTP, b.HTTP = nil, nil
		if !reflect.DeepEqual(a, b) {
			return false
		}
	}
	return true
}

func inspectionSchemaMatches(a, b json.RawMessage) bool {
	if len(a) > 16*1024 || len(b) > 16*1024 {
		return false
	}
	if bytes.Equal(a, b) {
		return true
	}
	var left, right any
	l, r := json.NewDecoder(bytes.NewReader(a)), json.NewDecoder(bytes.NewReader(b))
	l.UseNumber()
	r.UseNumber()
	return l.Decode(&left) == nil && r.Decode(&right) == nil && reflect.DeepEqual(left, right)
}

// These keys are never supplied by clients or written to disk. A historical
// mapping can describe an installed build but cannot authorize a target.
type inspectionFamily struct{ engine, platform, variant string }

type inspectionEligibility uint8

const (
	inspectionHistory inspectionEligibility = iota + 1
	inspectionEligible
	inspectionWithdrawn
)

type inspectionBuild struct {
	family          inspectionFamily
	digest, version string
	status          inspectionEligibility
}

func compareBuilds(engine, installed, target string) (int, bool) {
	a, okA := inspectionBuildTuple(engine, installed)
	b, okB := inspectionBuildTuple(engine, target)
	if !okA || !okB {
		return 0, false
	}
	for i, n := range a {
		if n < b[i] {
			return -1, true
		}
		if n > b[i] {
			return 1, true
		}
	}
	return 0, true
}

func inspectionBuildTuple(engine, build string) ([3]uint64, bool) {
	var tuple [3]uint64
	if len(build) < 2 || len(build) > 63 {
		return tuple, false
	}
	parts := strings.Split(build[1:], ".")
	switch engine {
	case "ollama":
		if build[0] != 'v' || len(parts) != 3 {
			return tuple, false
		}
	case "llamacpp":
		if build[0] != 'b' || len(parts) != 1 || parts[0] == "0" {
			return tuple, false
		}
	default:
		return tuple, false
	}
	for i, part := range parts {
		if part == "" || len(part) > 20 || (len(part) > 1 && part[0] == '0') {
			return tuple, false
		}
		for _, digit := range part {
			if digit < '0' || digit > '9' {
				return tuple, false
			}
		}
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return tuple, false
		}
		tuple[i] = n
	}
	return tuple, true
}

// Classify only already-bound evidence against a reviewed data set. The exact
// target must also match the embedded recipe. U1 has no eligible shipped
// target; Ollama has no bound evidence, and llama.cpp always requires a cold
// signature check not undertaken by this worker.
func classifyInspectionBuild(row inspectionEntry, family inspectionFamily, installedDigest, targetDigest string, reviewedTarget bool, data []inspectionBuild) inspectionEntry {
	if row.Engine != family.engine || !validInspectionDigest(installedDigest) {
		return row.decision("unknown", "unmapped")
	}
	builds := make(map[string]inspectionBuild)
	for _, build := range data {
		if build.family != family {
			continue
		}
		digest := strings.ToLower(build.digest)
		_, duplicate := builds[digest]
		_, validVersion := inspectionBuildTuple(family.engine, build.version)
		if duplicate || !validInspectionDigest(digest) || !validVersion || build.status < inspectionHistory || build.status > inspectionWithdrawn {
			return row.decision("unknown", "unmapped")
		}
		builds[digest] = build
	}
	installedDigest, targetDigest = strings.ToLower(installedDigest), strings.ToLower(targetDigest)
	installed, ok := builds[installedDigest]
	if !ok {
		return row.decision("unknown", "unmapped")
	}
	row.InstalledVersion = installed.version
	target, ok := builds[targetDigest]
	if installed.status == inspectionWithdrawn || (reviewedTarget && target.status == inspectionWithdrawn) {
		return row.decision("blocked", "withdrawn")
	}
	if family.engine == "llamacpp" {
		return row.decision("blocked", "archive-verification-required")
	}
	if !ok || !reviewedTarget || target.status != inspectionEligible {
		return row.decision("blocked", "unreviewed")
	}
	if installedDigest == targetDigest {
		return row.decision("current", "same-artifact")
	}
	order, _ := compareBuilds(family.engine, installed.version, target.version) // validated above
	switch {
	case order == 0:
		return row.decision("blocked", "repack")
	case order > 0:
		return row.decision("newer-than-bundle", "no-downgrade")
	default:
		return row.decision("available", "reviewed-newer")
	}
}

type inspectionMask uint8

func inspectionBit(engine string) inspectionMask {
	for i, name := range inspectionEngines {
		if engine == name {
			return 1 << i
		}
	}
	return 0
}
