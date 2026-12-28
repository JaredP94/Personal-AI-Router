// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"nvpair-shared/enginecoord"
)

// The install and uninstall operations under an engine lock. The caller holds
// the engine's operation lock and held.

var (
	installOpDiskImage    = installAppFromDiskImage
	installOpVerify       = verifyArchivePlatform
	installOpPoint        = func(string) {}
	installOpOpen         = os.Open
	installOpCommandBound = 5 * time.Minute
)

const archiveStagePrefix = ".engine-stage-"

func engineResource(engine string) (enginecoord.Resource, error) {
	switch engine {
	case "ollama":
		return enginecoord.Ollama, nil
	case "llamacpp":
		return enginecoord.LlamaCPP, nil
	case "lmstudio":
		return enginecoord.LMStudio, nil
	case "omlx":
		return enginecoord.OMLX, nil
	default:
		return 0, errUnsupportedEngineName
	}
}

// installRun is one installLocked.
type installRun struct {
	e       *Executor
	st      *engineState
	engine  string
	op      *enginecoord.Operation
	inst    *Install
	archive bool

	// Resolved once, before anything changes.
	targets   []string // the manifest's removal targets
	leftovers []string // retry: what an earlier attempt may have left
	argv      []string // the script or run command

	download  string
	exists    bool // archive: an earlier install is being replaced
	oldID     string
	stage     string
	made      os.FileInfo // the folder created at stage
	published bool
}

// installLocked makes one Begin on held, so a refused or already installed call uses
// the lock up for another install or uninstall; Unfinished still answers.
func (e *Executor) installLocked(ctx context.Context, held *enginecoord.EngineLock, engine string) (err error) {
	resource, err := engineResource(engine)
	if err != nil {
		return err
	}
	if held.Resource() != resource {
		return fmt.Errorf("the held engine lock is not the one for %q", engine)
	}
	st, err := e.state(engine)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			e.reportInstallFailed(engine, err)
		}
	}()
	op, err := held.Begin(enginecoord.Install)
	if err != nil {
		return err
	}
	r := &installRun{e: e, st: st, engine: engine, op: op, inst: st.plat.Install}
	r.archive = r.inst != nil && r.inst.Archive != nil
	if r.archive {
		if err := r.inst.validateArchive(); err != nil {
			return err
		}
	}

	fromOutside := false
	if op.Retry() {
		// An earlier attempt stopped part way, so nothing on disk is trusted.
		if err := r.allowed(); err != nil {
			return err
		}
		if e.portInUse(ctx, st) {
			return userFail(fmt.Errorf("stop %s before installing it again; its server port must be available", st.manifest.DisplayName), "Stop %s before installing or updating it; its server port must be available.", st.manifest.DisplayName)
		}
		fromOutside = e.copyOutside(st)
	} else if done, err := r.precheck(ctx); done || err != nil {
		return err
	}

	if err := r.resolve(fromOutside); err != nil {
		return err
	}
	if !fromOutside {
		if err := r.fetch(ctx); err != nil {
			return err
		}
		if r.download != "" {
			defer os.Remove(r.download)
		}
		if r.archive {
			if err := rejectArchiveQuarantine(r.download); err != nil {
				return err
			}
			if !op.Retry() {
				if r.exists, r.oldID, err = archiveTarget(st.installDir, st.manifest.DisplayName); err != nil {
					return err
				}
			}
		}
	}
	if r.download != "" {
		if err := r.command(fromOutside, r.download); err != nil {
			return err
		}
	}
	installOpPoint("downloaded")
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := op.Effects(); err != nil {
		return err
	}
	installOpPoint("effects")

	if fromOutside {
		if err := e.removeAll(r.leftovers, st.modelsDir); err != nil {
			return err
		}
		installOpPoint("cleared")
		if err := checkAllRemoved(r.leftovers, st.modelsDir); err != nil {
			return err
		}
		return r.finish("already-installed")
	}
	if err := r.apply(ctx); err != nil {
		// LM Studio and oMLX stay blocked: a vendor script can leave a
		// detached child that nothing here can rule out. For the others
		// runCommand has waited for its direct child and, on Unix, for every
		// process still holding the child's output (on Windows one second, then
		// the job is closed). A process that closed its output or left by itself
		// is not seen: the bundled Ollama and llama.cpp installs start none, a
		// user's own manifest could.
		undoable := resource == enginecoord.Ollama || resource == enginecoord.LlamaCPP
		if !undoable || r.published {
			return err
		}
		return r.undo(err)
	}
	return r.finish("done")
}

// resolve turns the manifest's paths and command into what the operation uses,
// before anything is downloaded.
func (r *installRun) resolve(fromOutside bool) (err error) {
	if r.targets, err = removalTargets(r.st); err != nil {
		return err
	}
	if r.op.Retry() {
		if r.leftovers, err = r.e.leftovers(r.st, r.targets); err != nil {
			return err
		}
	}
	// The download has no path yet; this finds every other bad argument.
	return r.command(fromOutside, "pending")
}

// command resolves the script or run command for a download at that path.
func (r *installRun) command(fromOutside bool, download string) (err error) {
	if fromOutside || r.archive {
		return nil
	}
	inst := r.inst
	if inst == nil {
		return userFail(fmt.Errorf("engine %q has no install block for this platform", r.engine), "PAIR cannot install %s on this computer.", r.st.manifest.DisplayName)
	}
	declared := inst.Run
	if len(inst.Script) > 0 {
		declared = inst.Script
	}
	vars := map[string]string{"install_dir": r.st.installDir}
	if len(inst.Script) == 0 && (inst.Fetch != nil || len(inst.FetchVariants) > 0) {
		vars["download"] = download
	}
	r.argv, err = resolveCommand(declared, vars)
	return err
}

func resolveCommand(declared []string, vars map[string]string) ([]string, error) {
	argv, err := resolveArgs(declared, vars)
	if err != nil {
		return nil, err
	}
	for i := range argv {
		argv[i] = expandPath(argv[i])
	}
	return argv, nil
}

// precheck refuses or completes a first attempt before anything is downloaded.
func (r *installRun) precheck(ctx context.Context) (done bool, err error) {
	e, st, engine, inst := r.e, r.st, r.engine, r.inst
	already := func() (bool, error) {
		e.reporter.clear(installFailedID(engine))
		e.emitInstallProgress(engine, "already-installed", 100)
		return true, nil
	}
	detected, _ := e.Detect(engine)
	st.mu.Lock()
	port := st.port
	running := st.running
	st.mu.Unlock()
	if r.archive {
		if detected {
			if !installedByPAIR(st.installDir, st.installDir) {
				return false, userFail(fmt.Errorf("PAIR has no identity-bound record of installing %s; leaving it unchanged", engine), "PAIR has no record of installing this copy of %s, so it was left unchanged.", r.st.manifest.DisplayName)
			}
			data, readErr := os.ReadFile(installMarkerPath(st.installDir))
			var marker installMarker
			if readErr == nil && json.Unmarshal(data, &marker) == nil && marker.Engine == engine && strings.EqualFold(marker.ArtifactSHA256, inst.Fetch.SHA256) {
				if err := installOpVerify(ctx, st.installDir, inst.Archive); err != nil {
					return false, err
				}
				return already()
			}
		}
		presence := e.reconcilePresence(ctx, engine, st, fileExists(filepath.Join(st.installDir, inst.Archive.Codesign)), port, false)
		if running || presence.Occupied {
			return false, userFail(fmt.Errorf("stop %s before installing or updating it; its server port must be available", st.manifest.DisplayName), "Stop %s before installing or updating it; its server port must be available.", st.manifest.DisplayName)
		}
	} else {
		if detected {
			return already()
		}
		presence := e.reconcilePresence(ctx, engine, st, false, port, false)
		if presence.Identified {
			return already()
		}
		if presence.Occupied && st.plat.Runtime.modeOrDefault() == "process" {
			return false, userFail(fmt.Errorf("cannot install engine %q for port %d: the port is occupied by a service that did not identify as %s; use the existing service or choose another port", engine, port, st.manifest.DisplayName), "PAIR could not install %s on port %d: the port is occupied by another service. Use that service or choose another port.", r.st.manifest.DisplayName, port)
		}
	}
	return false, r.allowed()
}

// allowed refuses a manifest that must not be installed, first attempt or retry.
func (r *installRun) allowed() error {
	if r.inst == nil {
		return userFail(fmt.Errorf("engine %q has no install block for this platform", r.engine), "PAIR cannot install %s on this computer.", r.st.manifest.DisplayName)
	}
	if r.inst.ModeOrDefault() == "admin" {
		return userFail(fmt.Errorf("engine %q declares an admin install, which is refused (engine-manager is user-mode only)", r.engine), "%s needs an administrator install, which PAIR does not do. Install it yourself.", r.st.manifest.DisplayName)
	}
	return nil
}

func (r *installRun) fetch(ctx context.Context) error {
	inst := r.inst
	if inst == nil {
		return userFail(fmt.Errorf("engine %q has no install block for this platform", r.engine), "PAIR cannot install %s on this computer.", r.st.manifest.DisplayName)
	}
	if len(inst.Script) > 0 || (len(inst.FetchVariants) == 0 && inst.Fetch == nil) {
		return nil
	}
	fetch := inst.fetchFor(hostOSMajorVersion())
	if fetch == nil {
		return userFail(fmt.Errorf("%s has no build for this version of the operating system", r.st.manifest.DisplayName), "%s has no build for this version of the operating system.", r.st.manifest.DisplayName)
	}
	r.e.emitInstallProgress(r.engine, "downloading", 0)
	path, err := r.e.download(ctx, r.engine, fetch)
	if err != nil {
		return err
	}
	r.download = path
	r.e.emitInstallProgress(r.engine, "verified", 0)
	return nil
}

// apply makes the changes, after effects are on record.
func (r *installRun) apply(ctx context.Context) error {
	if r.op.Retry() {
		if err := r.e.removeAll(r.leftovers, r.st.modelsDir); err != nil {
			return err
		}
		installOpPoint("cleared")
		if err := checkAllRemoved(r.leftovers, r.st.modelsDir); err != nil {
			return err
		}
	}
	if r.archive {
		return r.applyArchive(ctx)
	}
	return r.applyCommand(ctx)
}

func (r *installRun) applyArchive(ctx context.Context) error {
	e, st := r.e, r.st
	e.emitInstallProgress(r.engine, "installing", 0)
	stage, err := os.MkdirTemp(e.baseDir, archiveStagePrefix+"*")
	if err != nil {
		return err
	}
	r.stage = stage
	if r.made, err = os.Lstat(stage); err != nil {
		return err
	}
	if stage, err = filepath.EvalSymlinks(stage); err != nil {
		return err
	}
	r.stage = stage
	if err := buildArchiveStage(ctx, r.download, stage, r.inst.Archive, installOpVerify); err != nil {
		var known *userError
		if errors.As(err, &known) {
			return err
		}
		return userFail(err, "PAIR could not verify or unpack the %s download. Check free disk space, then try again.", st.manifest.DisplayName)
	}
	if err := publishArchiveStage(stage, st.installDir, r.engine, r.inst.Fetch.SHA256, r.exists, r.oldID); err != nil {
		return err
	}
	r.published = true
	installOpPoint("published")
	if r.exists {
		if err := removeTreePreserving(stage, st.modelsDir); err != nil {
			return fmt.Errorf("remove the replaced install: %w", err)
		}
	}
	e.Detect(r.engine)
	return nil
}

func (r *installRun) applyCommand(ctx context.Context) error {
	e, st, engine, inst := r.e, r.st, r.engine, r.inst
	if inst == nil {
		return userFail(fmt.Errorf("engine %q has no install block for this platform", engine), "PAIR cannot install %s on this computer.", r.st.manifest.DisplayName)
	}
	if err := os.MkdirAll(st.installDir, 0o755); err != nil {
		return fmt.Errorf("create install dir: %w", err)
	}
	// Claim only what this install puts at Creates, not a copy already there.
	claims := true
	createdID := ""
	if inst.Creates != "" {
		if _, err := os.Lstat(expandPath(inst.Creates)); err == nil {
			claims = false
		}
	}
	e.emitInstallProgress(engine, "installing", 0)
	if len(inst.Script) > 0 {
		slog.Warn("running UNPINNED script install (no checksum verification)", "engine", engine)
		if err := e.runCommand(ctx, r.argv); err != nil {
			return userFail(fmt.Errorf("script install failed: %w", err), "The %s installer failed. Check free disk space, then try again.", r.st.manifest.DisplayName)
		}
	} else {
		if inst.DiskImage != nil {
			id, err := installOpDiskImage(ctx, r.download, inst.DiskImage)
			if err != nil {
				return userFail(fmt.Errorf("install from disk image failed: %w", err), "PAIR could not install %s from its disk image. Check free disk space, then try again.", r.st.manifest.DisplayName)
			}
			createdID = id
		}
		if err := e.runCommand(ctx, r.argv); err != nil {
			return userFail(fmt.Errorf("install command failed: %w", err), "The %s installer failed. Check free disk space, then try again.", r.st.manifest.DisplayName)
		}
	}
	installOpPoint("child")
	if err := ctx.Err(); err != nil {
		return err
	}
	if inst.Creates != "" {
		if inst.DiskImage == nil && claims {
			createdID = fileIdentity(expandPath(inst.Creates))
		}
		if createdID == "" || fileIdentity(expandPath(inst.Creates)) != createdID {
			claims = false
		}
	}
	if !e.waitDetect(engine, true, e.detectTimeout) {
		return userFail(fmt.Errorf("engine %q was not detected after install", engine), "%s was not found after installing. Try installing it again.", r.st.manifest.DisplayName)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Without a claim only uninstall is declined, so this never fails the install.
	if !claims {
		clearInstallMarker(st.installDir)
		slog.Info("engine was already in place; not recording it as installed by PAIR", "engine", engine, "path", inst.Creates)
	} else if err := writeInstallMarker(st.installDir, engine, inst.Creates, createdID); err != nil {
		clearInstallMarker(st.installDir)
		slog.Warn("could not record that PAIR installed this engine; uninstall will decline it", "engine", engine, "err", err)
	}
	installOpPoint("marked")
	return nil
}

// undo removes what a failed install left, then finishes the record. It takes
// no context: a cancelled install is undone too.
func (r *installRun) undo(cause error) error {
	e, st := r.e, r.st
	// A rename or swap may have taken effect although it reported an error, and
	// the stage path may then hold the user's old installation.
	if r.stage != "" {
		if now, err := os.Lstat(r.stage); err != nil || !os.SameFile(r.made, now) {
			return fmt.Errorf("%w; the stage folder is not the one made for this install, the engine stays blocked", cause)
		}
	}
	// A retry answers for the earlier attempt's leftovers as well as its own.
	targets := append([]string(nil), r.leftovers...)
	if r.archive {
		if r.stage != "" {
			targets = append(targets, r.stage)
		}
	} else if !r.op.Retry() {
		inside := e.inBase(r.targets)
		if len(inside) == 0 {
			return fmt.Errorf("%w; what it left is unknown, the engine stays blocked", cause)
		}
		targets = append(inside, installMarkerPath(st.installDir))
	}
	err := e.removeAll(targets, st.modelsDir)
	if err == nil {
		err = checkAllRemoved(targets, st.modelsDir)
	}
	if err == nil {
		err = flushWritten(e.baseDir, st.modelsDir, targets)
	}
	if err == nil {
		err = r.op.Finish()
	}
	if err != nil {
		return fmt.Errorf("%w; clean-up failed, the engine stays blocked: %w", cause, err)
	}
	installOpPoint("undone")
	e.Detect(r.engine)
	e.emitState(r.engine)
	return cause
}

func (r *installRun) finish(stage string) error {
	e, st, engine := r.e, r.st, r.engine
	paths := append([]string{st.installDir}, r.leftovers...)
	if engine == "lmstudio" || engine == "omlx" {
		if creates := installCreates(st.plat); creates != "" {
			paths = append(paths, expandPath(creates))
		}
		paths = append(paths, r.targets...)
		st.mu.Lock()
		if st.binPath != "" {
			paths = append(paths, st.binPath)
		}
		st.mu.Unlock()
	}
	if err := flushWritten(e.baseDir, st.modelsDir, paths); err != nil {
		return fmt.Errorf("save the installed files: %w", err)
	}
	installOpPoint("flushed")
	if err := r.op.Finish(); err != nil {
		return err
	}
	installOpPoint("finished")
	e.reporter.clear(installFailedID(engine))
	e.emitInstallProgress(engine, stage, 100)
	e.emitState(engine)
	return nil
}

// uninstallLocked makes one Begin on held, as installLocked does.
func (e *Executor) uninstallLocked(ctx context.Context, held *enginecoord.EngineLock, engine string) (err error) {
	resource, err := engineResource(engine)
	if err != nil {
		return err
	}
	if held.Resource() != resource {
		return fmt.Errorf("the held engine lock is not the one for %q", engine)
	}
	st, err := e.state(engine)
	if err != nil {
		return err
	}
	action := "none"
	defer func() {
		if err != nil {
			e.reporter.report(serviceError{ID: uninstallFailedID(engine), Message: e.lifecycleMessage(engine, err), Severity: "error", Action: action, EngineType: engine, Operation: "uninstall"})
		}
	}()
	op, err := held.Begin(enginecoord.Uninstall)
	if err != nil {
		return err
	}
	targets, err := removalTargets(st)
	if err != nil {
		return err
	}
	var argv, leftovers []string
	if un := st.plat.Uninstall; un != nil {
		if argv, err = resolveCommand(un.Run, st.pathVars()); err != nil {
			return err
		}
	}
	if op.Retry() {
		if leftovers, err = e.leftovers(st, targets); err != nil {
			return err
		}
		if e.portInUse(ctx, st) {
			return userFail(fmt.Errorf("cannot uninstall engine %q: stop it first; its server port must be available", engine), "Stop %s before uninstalling it; its server port must be available.", st.manifest.DisplayName)
		}
	} else {
		installed, _ := e.Detect(engine)
		if !installed && !claimsInstalled(st, targets) {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := writeDesiredIntent(e.baseDir, engine, false); err != nil {
				return err
			}
			clearInstallMarker(st.installDir)
			e.reporter.clear(uninstallFailedID(engine))
			e.emitState(engine)
			return nil
		}
		if err := e.refuseUninstall(ctx, st, engine, installed); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// OFF is saved before the stop so a restart never brings the engine back.
	if err := writeDesiredIntent(e.baseDir, engine, false); err != nil {
		return err
	}
	installOpPoint("off")
	if !op.Retry() {
		if err := e.doStop(st, engine); err != nil {
			return fmt.Errorf("cannot uninstall engine %q: %w", engine, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := op.Effects(); err != nil {
		return err
	}
	installOpPoint("effects")
	action = "retry"
	// From here a cancel would only leave a half-removed engine.
	ctx = context.WithoutCancel(ctx)

	// What is removed, checked and flushed. A retry leaves declared targets
	// outside PAIR's directory alone.
	paths := targets
	if op.Retry() {
		paths = leftovers
	}
	var runErr error
	failed := "uninstall failed"
	if op.Retry() {
		runErr = e.removeAll(paths, st.modelsDir)
	} else {
		attempt := func() error {
			if len(argv) > 0 {
				bounded, cancel := context.WithTimeout(ctx, installOpCommandBound)
				defer cancel()
				if err := e.runCommand(bounded, argv); err != nil {
					return err
				}
			}
			return e.removeAll(targets, st.modelsDir)
		}
		for i := 1; i <= uninstallRetries; i++ {
			if runErr = attempt(); runErr == nil {
				break
			}
			if i < uninstallRetries {
				slog.Warn("uninstall command failed; retrying", "engine", engine, "attempt", i, "of", uninstallRetries, "err", runErr)
				<-time.After(uninstallBackoff)
			}
		}
		if runErr != nil {
			failed = fmt.Sprintf("uninstall failed after %d attempts", uninstallRetries)
		}
	}
	if err := errors.Join(checkAllRemoved(paths, st.modelsDir), runErr); err != nil {
		msg := "%s was not completely removed. Close it, then uninstall it again."
		if runErr != nil && !op.Retry() {
			msg = "%s could not be uninstalled after several attempts. Close it, then try again."
		}
		return userFail(fmt.Errorf("%s: %w", failed, err), msg, st.manifest.DisplayName)
	}
	installOpPoint("removed")
	clearInstallMarker(st.installDir)
	if _, err := os.Lstat(installMarkerPath(st.installDir)); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("could not clear the record that PAIR installed %s", engine)
	}
	if !op.Retry() {
		paths = append([]string{st.installDir}, targets...)
	}
	if err := flushWritten(e.baseDir, st.modelsDir, paths); err != nil {
		return fmt.Errorf("save the removal: %w", err)
	}
	installOpPoint("flushed")
	if err := op.Finish(); err != nil {
		return err
	}
	st.mu.Lock()
	st.binPath = ""
	st.mu.Unlock()
	e.reporter.clear(uninstallFailedID(engine))
	e.Detect(engine)
	e.emitState(engine)
	return nil
}

// claimsInstalled reports that PAIR's claim still covers files that detection misses.
func claimsInstalled(st *engineState, targets []string) bool {
	creates := installCreates(st.plat)
	if st.plat.Install != nil && st.plat.Install.Archive != nil {
		creates = st.installDir
	}
	for _, t := range targets {
		if pathWithinRoot(st.installDir, t) {
			if _, err := os.Lstat(t); err == nil && installedByPAIR(st.installDir, creates) {
				return true
			}
		}
	}
	return false
}

func (e *Executor) refuseUninstall(ctx context.Context, st *engineState, engine string, installed bool) error {
	un := st.plat.Uninstall
	if un == nil || (len(un.Run) == 0 && len(un.Remove) == 0) {
		return userFail(fmt.Errorf("engine %q has no uninstall defined for this platform", engine), "PAIR cannot uninstall %s on this computer.", st.manifest.DisplayName)
	}
	st.mu.Lock()
	binPath, port := st.binPath, st.port
	st.mu.Unlock()
	mode := st.plat.Runtime.modeOrDefault()
	if installed {
		if mode == "command" && !uninstallerCoversCLI(un, binPath, st.installDir, runtime.GOOS) {
			return userFail(fmt.Errorf("cannot uninstall engine %q: declared uninstaller does not cover the resolved CLI (%s); remove this installation using its original package manager or installer", engine, binPath), "This copy of %s is not managed by PAIR. Remove it with the tool that installed it.", st.manifest.DisplayName)
		}
		if mode == "process" && !isOwnedInstallPath(binPath, st.installDir) {
			return userFail(fmt.Errorf("cannot uninstall engine %q: its executable is outside NVPAIR's managed install directory (%s)", engine, binPath), "This copy of %s is not managed by PAIR. Remove it with the tool that installed it.", st.manifest.DisplayName)
		}
	}
	if mode == "command" && !installedByPAIR(st.installDir, installCreates(st.plat)) {
		return userFail(fmt.Errorf("cannot uninstall engine %q: NVIDIA PAIR has no record of installing it, so it may be your own installation; remove it with %s's own uninstaller", engine, st.manifest.DisplayName), "PAIR has no record of installing this copy of %s. Remove it with its own uninstaller.", st.manifest.DisplayName)
	}
	if st.plat.Install != nil && st.plat.Install.Archive != nil && !installedByPAIR(st.installDir, st.installDir) {
		return userFail(fmt.Errorf("cannot uninstall %s: PAIR has no identity-bound record of installing it", engine), "PAIR has no record of installing this copy of %s. Remove it with its own uninstaller.", st.manifest.DisplayName)
	}
	presence := e.reconcilePresence(ctx, engine, st, true, port, false)
	st.mu.Lock()
	owned := st.proc != nil
	external := st.running && st.adopted && st.proc == nil && mode != "command"
	port = st.port
	st.mu.Unlock()
	if presence.Occupied && !presence.Identified && !owned {
		return userFail(fmt.Errorf("cannot uninstall engine %q: port %d is occupied by an unidentified service", engine, port), "PAIR cannot uninstall %s: port %d is occupied by another service. Stop it, then try again.", st.manifest.DisplayName, port)
	}
	if external && presence.Occupied {
		listener, ok := findLegacyListener(port)
		if ok {
			defer listener.close()
		}
		if !ok || !isOwnedInstallPath(binPath, st.installDir) || !isOurEngineImage(listener.imagePath(), binPath) {
			return userFail(fmt.Errorf("cannot uninstall engine %q: it is running under external management", engine), "%s is running under external management. Stop it in its own application, then try again.", st.manifest.DisplayName)
		}
	}
	return nil
}

// portInUse reports that something may be serving the engine's port.
func (e *Executor) portInUse(ctx context.Context, st *engineState) bool {
	st.mu.Lock()
	running, port := st.running, st.port
	st.mu.Unlock()
	if running {
		return true
	}
	plat, installDir := st.platformSnapshot()
	ready := llamaRuntimeProbes(plat.Runtime, installDir).Ready
	if port == 0 || ready == nil {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, presenceRefusalWindow)
	defer cancel()
	return probeListener(probeCtx, ready, port) != listenerProbeRefused
}

// copyOutside reports a detected copy that PAIR's install directory does not hold.
func (e *Executor) copyOutside(st *engineState) bool {
	plat, installDir := st.platformSnapshot()
	resolvedDir, err := filepath.EvalSymlinks(installDir)
	if err != nil {
		resolvedDir = installDir
	}
	for _, path := range plat.Detect {
		one := plat
		one.Detect = []string{path}
		bin := detectedExecutable(&one, installDir, runtime.GOOS)
		if bin == "" {
			continue
		}
		resolved, err := filepath.EvalSymlinks(bin)
		if err == nil && !pathWithinRoot(resolvedDir, resolved) && !pathWithinRoot(installDir, bin) {
			return true
		}
	}
	return false
}

func removalTargets(st *engineState) ([]string, error) {
	un := st.plat.Uninstall
	if un == nil {
		return nil, nil
	}
	targets, err := resolveArgs(un.Remove, st.pathVars())
	if err != nil {
		return nil, err
	}
	for i := range targets {
		targets[i] = filepath.Clean(expandPath(targets[i]))
		if holdsTarget(st.modelsDir, targets[i]) {
			return nil, fmt.Errorf("removal target %s is in the preserved model store", targets[i])
		}
	}
	return targets, nil
}

// holdsTarget reports that the model store is target or contains it.
func holdsTarget(models, target string) bool {
	if models == "" {
		return false
	}
	models = filepath.Clean(expandPath(models))
	if pathWithinRoot(models, target) {
		return true
	}
	store := locateStore(models)
	info, err := os.Lstat(target)
	return err == nil && store.is(info) || store.contains(target)
}

// inBase keeps the targets inside PAIR's own directory.
func (e *Executor) inBase(targets []string) []string {
	var out []string
	for _, t := range targets {
		if t != e.baseDir && pathWithinRoot(e.baseDir, t) {
			out = append(out, t)
		}
	}
	return out
}

// leftovers is what an earlier attempt may have left in PAIR's own directory.
func (e *Executor) leftovers(st *engineState, targets []string) ([]string, error) {
	out := e.inBase(targets)
	if len(out) == 0 {
		return nil, fmt.Errorf("engine %q has no removal target in the engines folder, so what an earlier attempt left is unknown", st.manifest.Engine)
	}
	out = append(out, installMarkerPath(st.installDir))
	// A manager killed while writing the marker leaves its temporary file.
	entries, err := os.ReadDir(st.installDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("list the install folder: %w", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".override-") && strings.HasSuffix(entry.Name(), ".tmp") {
			out = append(out, filepath.Join(st.installDir, entry.Name()))
		}
	}
	if st.plat.Install != nil && st.plat.Install.Archive != nil {
		entries, err = os.ReadDir(e.baseDir)
		if err != nil {
			return nil, fmt.Errorf("list the engines folder: %w", err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), archiveStagePrefix) {
				out = append(out, filepath.Join(e.baseDir, entry.Name()))
			}
		}
	}
	return out, nil
}

func (e *Executor) removeAll(paths []string, models string) error {
	var failures []error
	for _, p := range paths {
		if err := removeTreePreserving(p, models); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// checkRemoved accepts target only if it is gone or holds nothing but the model
// store and the directories leading to it.
func checkRemoved(target, models string) error {
	remnant := func(p string) error { return fmt.Errorf("%s was not removed", p) }
	if _, err := os.Lstat(target); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if models == "" {
		return remnant(target)
	}
	store := locateStore(expandPath(models))
	return filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case store.is(info):
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		case store.under(info):
			return nil
		}
		return remnant(p)
	})
}

func checkAllRemoved(targets []string, models string) error {
	for _, t := range targets {
		if err := checkRemoved(t, models); err != nil {
			return err
		}
	}
	return nil
}

// flushWritten syncs what an operation wrote or removed, so a finished record
// never outlives the files it speaks for. The model store is not touched.
// Names below a parent that is a symlink are not flushed. A binary that is a
// symlink is not followed, only its folder is synced; the bundled engines flush
// the real files as removal targets.
func flushWritten(base, models string, paths []string) error {
	done := map[string]bool{}
	sync := func(p string) error {
		if done[p] {
			return nil
		}
		done[p] = true
		f, err := installOpOpen(p)
		if err != nil {
			return err
		}
		return errors.Join(f.Sync(), f.Close())
	}
	var store modelStore
	if models != "" {
		store = locateStore(expandPath(models))
	}
	visit := func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			if store.is(info) {
				return filepath.SkipDir
			}
			return sync(p)
		}
		if d.Type().IsRegular() {
			return sync(p)
		}
		return nil
	}
	// An entry that vanishes below root may live on under a new name that is
	// not synced yet, so the tree is walked again until nothing vanishes.
	tree := func(root string) error {
		for range 5 {
			lost := false
			err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
				err = visit(p, d, err)
				if p != root && errors.Is(err, fs.ErrNotExist) {
					lost = true
					return nil
				}
				return err
			})
			if err != nil || !lost {
				return err
			}
			clear(done)
		}
		return fmt.Errorf("%s kept changing while it was saved", root)
	}
	for _, p := range paths {
		info, err := os.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return err
		case info.IsDir():
			if err := tree(p); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := sync(p); err != nil {
				return err
			}
		}
		// The parents hold the names, up to base and at least the first that exists.
		for dir := filepath.Dir(p); ; dir = filepath.Dir(dir) {
			info, err := os.Lstat(dir)
			if errors.Is(err, fs.ErrNotExist) && filepath.Dir(dir) != dir {
				continue
			}
			if err != nil {
				return err
			}
			if !info.IsDir() {
				break
			}
			if err := sync(dir); err != nil {
				return err
			}
			if dir == base || !pathWithinRoot(base, dir) {
				break
			}
		}
	}
	return nil
}
