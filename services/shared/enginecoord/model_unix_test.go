// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

// A synthetic model of an engine manager that dies while its child still
// writes. It is test-only: it designs no production record storage.
package enginecoord

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const (
	modelRoleEnv     = "PAIR_ENGINECOORD_MODEL"
	modelRootEnv     = "PAIR_ENGINECOORD_MODEL_ROOT"
	modelEngineEnv   = "PAIR_ENGINECOORD_MODEL_ENGINE"
	modelKindEnv     = "PAIR_ENGINECOORD_MODEL_KIND"
	modelPointEnv    = "PAIR_ENGINECOORD_MODEL_POINT"
	modelLifetimeEnv = "PAIR_ENGINECOORD_MODEL_LIFETIME"
)

const (
	kindInstall   = "install"
	kindUninstall = "uninstall"

	phaseReserved = "reserved" // no effect has begun
	phaseEffects  = "effects"  // effects may have begun
	phaseFinished = "finished" // children joined, result checked, files flushed

	decisionClear   = "clear"
	decisionBlocked = "blocked"
	decisionRetry   = "retry"
	decisionRetire  = "retire"
	decisionBusy    = "busy"

	// failedSuffix marks a successor decision that came with an error.
	failedSuffix = "-error"

	// The kill point inside the very first publication of the store.
	pointFirstSave = "first-save"

	sameBootLifetime = 30 * time.Second
	modelPayload     = "complete engine payload\n"
	modelMarker      = "installed\n"
)

var engineNames = map[Resource]string{Ollama: "ollama", LlamaCPP: "llamacpp", LMStudio: "lmstudio", OMLX: "omlx"}

func engineByName(name string) Resource {
	for engine, n := range engineNames {
		if n == name {
			return engine
		}
	}
	return 0
}

type modelRecord struct {
	Version   int    `json:"version"`
	Engine    string `json:"engine"`
	Operation string `json:"operation"`
	Kind      string `json:"kind"`
	Boot      string `json:"boot"`
	Phase     string `json:"phase"`
}

// Update and Read on the settings journal stand in for record storage that does
// not exist yet. Step 3 designs the real one.
func loadRecords(root string) (map[string]modelRecord, error) {
	data, err := Read(root, SettingsJournal)
	if err != nil {
		return nil, err
	}
	return decodeRecords(data)
}

func decodeRecords(data []byte) (map[string]modelRecord, error) {
	records := map[string]modelRecord{}
	if len(data) == 0 {
		return records, nil
	}
	err := json.Unmarshal(data, &records)
	return records, err
}

// saveRecord replaces the record of one engine; nil retires it.
func saveRecord(root string, engine Resource, record *modelRecord, probe func(storeStage) error) error {
	_, err := transactStoreWithProbe(root, SettingsJournal, func(current []byte) ([]byte, error) {
		records, err := decodeRecords(current)
		if err != nil {
			return nil, err
		}
		if record == nil {
			delete(records, engineNames[engine])
		} else {
			records[engineNames[engine]] = *record
		}
		return json.Marshal(records)
	}, probe)
	return err
}

// decide is what a successor may do with what it finds. explicit means a user
// asked for Install or Uninstall now.
func decide(root string, engine Resource, explicit bool) (string, error) {
	lock, err := TryLock(root, engine)
	if errors.Is(err, ErrBusy) {
		return decisionBusy, nil
	}
	if err != nil {
		return decisionBlocked, err
	}
	defer lock.Close()
	return decideLocked(root, engine, explicit)
}

func decideLocked(root string, engine Resource, explicit bool) (string, error) {
	records, err := loadRecords(root)
	if err != nil {
		return decisionBlocked, err
	}
	record, ok := records[engineNames[engine]]
	if !ok {
		return decisionClear, nil
	}
	if record.Version != 1 || record.Engine != engineNames[engine] || (record.Kind != kindInstall && record.Kind != kindUninstall) {
		return decisionBlocked, errors.New("unknown record")
	}
	switch record.Phase {
	case phaseReserved:
		return decisionClear, nil
	case phaseFinished:
		return decisionRetire, nil
	case phaseEffects:
		current, currentErr := BootID()
		if explicit && retryAfterRestart(engine, record.Boot, current, currentErr) == nil {
			return decisionRetry, nil
		}
	}
	return decisionBlocked, nil
}

func installDir(root string, engine Resource) string {
	return filepath.Join(root, "engines", engineNames[engine])
}

func stagingDir(root string, engine Resource) string { return installDir(root, engine) + ".staging" }

func writerFile(root string, engine Resource, suffix string) string {
	return filepath.Join(root, "writer."+engineNames[engine]+"."+suffix)
}

// installed is the model's detection: the marker and the whole payload.
func installed(root string, engine Resource) bool {
	marker, markerErr := os.ReadFile(filepath.Join(installDir(root, engine), "marker"))
	payload, payloadErr := os.ReadFile(filepath.Join(installDir(root, engine), "bin", "engine"))
	return markerErr == nil && payloadErr == nil && string(marker) == modelMarker && string(payload) == modelPayload
}

type modelOptions struct {
	lifetime    time.Duration
	pause       func(point string)
	effectFault func(storeStage) error // faults the save of "effects" only
}

// runOperation is the synthetic manager for one explicit user request.
func runOperation(root string, engine Resource, kind string, opts modelOptions) error {
	pause := opts.pause
	if pause == nil {
		pause = func(string) {}
	}
	lock, err := TryLock(root, engine)
	if err != nil {
		return err
	}
	defer lock.Close()
	decision, err := decideLocked(root, engine, true)
	if err != nil {
		return err
	}
	switch decision {
	case decisionBlocked:
		return ErrUnfinished
	case decisionRetire:
		if err := saveRecord(root, engine, nil, nil); err != nil {
			return err
		}
	}
	pause("K0")
	boot, err := BootID()
	if err != nil {
		return err
	}
	record := modelRecord{Version: 1, Engine: engineNames[engine], Operation: rand.Text(), Kind: kind, Boot: boot, Phase: phaseReserved}
	// A retry goes straight to "effects": saving "reserved" over the old record
	// would declare its leftovers free of effects.
	if decision != decisionRetry {
		var probe func(storeStage) error
		if os.Getenv(modelPointEnv) == pointFirstSave {
			probe = func(stage storeStage) error {
				if stage == renameTemp {
					pause(pointFirstSave)
				}
				return nil
			}
		}
		if err := saveRecord(root, engine, &record, probe); err != nil {
			return err
		}
		pause("K1")
	}
	record.Phase = phaseEffects
	if err := saveRecord(root, engine, &record, opts.effectFault); err != nil {
		return err
	}
	pause("K2")
	if err := applyEffects(root, engine, kind, opts.lifetime, pause); err != nil {
		return err
	}
	pause("K6")
	record.Phase = phaseFinished
	if err := saveRecord(root, engine, &record, nil); err != nil {
		return err
	}
	pause("K7")
	if err := saveRecord(root, engine, nil, nil); err != nil {
		return err
	}
	pause("K8")
	return nil
}

func applyEffects(root string, engine Resource, kind string, lifetime time.Duration, pause func(string)) error {
	target, staging := installDir(root, engine), stagingDir(root, engine)
	engines := filepath.Dir(target)
	// Leftovers of an earlier attempt are never trusted.
	if err := os.RemoveAll(staging); err != nil {
		return err
	}
	work := target
	if kind == kindInstall {
		if err := os.RemoveAll(target); err != nil {
			return err
		}
		work = staging
	}
	if err := os.MkdirAll(filepath.Join(work, "bin"), 0o700); err != nil {
		return err
	}
	for _, suffix := range []string{"release", "stop"} {
		if err := os.Remove(writerFile(root, engine, suffix)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	writer, err := startWriter(root, engine, kind, work, lifetime)
	if err != nil {
		return err
	}
	pause("K3")
	if err := os.WriteFile(writerFile(root, engine, "release"), nil, 0o600); err != nil {
		return err
	}
	if err := writer.Wait(); err != nil {
		return fmt.Errorf("writer failed: %w", err)
	}
	pause("K4")
	if kind == kindUninstall {
		if err := os.Remove(filepath.Join(target, "marker")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := syncPaths(target); err != nil {
			return err
		}
		pause("K5")
		if err := os.RemoveAll(target); err != nil {
			return err
		}
		return syncPaths(engines, root)
	}
	payload, err := os.ReadFile(filepath.Join(staging, "bin", "engine"))
	if err != nil {
		return fmt.Errorf("incomplete payload: %w", err)
	}
	if string(payload) != modelPayload {
		return errors.New("incomplete payload")
	}
	if err := syncTree(staging); err != nil {
		return err
	}
	if err := os.Rename(staging, target); err != nil {
		return err
	}
	if err := syncPaths(engines, root); err != nil {
		return err
	}
	pause("K5")
	if err := os.WriteFile(filepath.Join(target, "marker"), []byte(modelMarker), 0o600); err != nil {
		return err
	}
	return syncPaths(filepath.Join(target, "marker"), target)
}

func syncPaths(paths ...string) error {
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		err = errors.Join(syncDescriptor(int(f.Fd())), f.Close())
		if err != nil {
			return err
		}
	}
	return nil
}

func syncTree(dir string) error {
	return filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return syncPaths(path)
	})
}

func modelCommand(role, root string, engine Resource, kind, point string, lifetime time.Duration) (*exec.Cmd, error) {
	bin, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin, "-test.run=^TestModelProcess$")
	cmd.Env = append(os.Environ(), modelRoleEnv+"="+role, modelRootEnv+"="+root,
		modelEngineEnv+"="+engineNames[engine], modelKindEnv+"="+kind, modelPointEnv+"="+point,
		modelLifetimeEnv+"="+strconv.FormatInt(int64(lifetime), 10))
	cmd.WaitDelay = time.Second
	return cmd, nil
}

// startWriter returns once the detached writer holds its lock and has written.
// The writer has its own session and keeps nothing of the manager's but the
// readiness pipe, which it closes.
func startWriter(root string, engine Resource, kind, work string, lifetime time.Duration) (*exec.Cmd, error) {
	cmd, err := modelCommand("writer", root, engine, kind, work, lifetime)
	if err != nil {
		return nil, err
	}
	ready, signal, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer ready.Close()
	cmd.ExtraFiles = []*os.File{signal}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = cmd.Start()
	_ = signal.Close()
	if err != nil {
		return nil, err
	}
	if err := ready.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return nil, err
	}
	got, err := io.ReadAll(ready)
	if err != nil {
		return nil, fmt.Errorf("writer did not become ready: %w", err)
	}
	if string(got) != "ready" {
		return nil, errors.New("writer did not become ready")
	}
	return cmd, nil
}

// writeUntilReleased holds its own lock and keeps writing into work. It ends on
// release after finishing its job, on stop, at the end of its lifetime, or when
// its lock file is removed with the folder.
func writeUntilReleased(t *testing.T, root string, engine Resource, kind, work string, lifetime time.Duration) {
	lockPath := writerFile(root, engine, "lock")
	lock, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	must(t, err)
	defer lock.Close()
	must(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB))
	beat, err := os.OpenFile(filepath.Join(work, "partial"), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	must(t, err)
	defer beat.Close()
	write := func(n int) {
		_, err := beat.WriteAt(fmt.Appendf(nil, "%020d", n), 0)
		must(t, err)
	}
	write(0)
	ready := os.NewFile(3, "ready")
	_, err = ready.WriteString("ready")
	must(t, err)
	must(t, ready.Close())
	exists := func(path string) bool { _, err := os.Lstat(path); return err == nil }
	for n, deadline := 1, time.Now().Add(lifetime); time.Now().Before(deadline); n++ {
		if !exists(lockPath) || exists(writerFile(root, engine, "stop")) {
			return
		}
		if exists(writerFile(root, engine, "release")) {
			if kind == kindInstall {
				must(t, os.WriteFile(filepath.Join(work, "bin", "engine"), []byte(modelPayload), 0o600))
			}
			must(t, os.Remove(beat.Name()))
			return
		}
		write(n)
		time.Sleep(10 * time.Millisecond) // pacing only, never a proof
	}
}

func TestModelProcess(t *testing.T) {
	role := os.Getenv(modelRoleEnv)
	if role == "" {
		return
	}
	root, engine := os.Getenv(modelRootEnv), engineByName(os.Getenv(modelEngineEnv))
	kind, point := os.Getenv(modelKindEnv), os.Getenv(modelPointEnv)
	n, err := strconv.ParseInt(os.Getenv(modelLifetimeEnv), 10, 64)
	must(t, err)
	lifetime := time.Duration(n)
	switch role {
	case "writer":
		writeUntilReleased(t, root, engine, kind, point, lifetime)
	case "successor":
		report := func(explicit bool) string {
			decision, err := decide(root, engine, explicit)
			if err != nil {
				decision += failedSuffix
			}
			return decision
		}
		fmt.Println("decision " + report(false) + " " + report(true))
	case "manager":
		err := runOperation(root, engine, kind, modelOptions{lifetime: lifetime, pause: func(at string) {
			if at != point {
				return
			}
			fmt.Println("model at " + at)
			// Wait to be killed; a lost parent must not let the model continue.
			_, _ = io.Copy(io.Discard, os.Stdin)
			os.Exit(3)
		}})
		must(t, err)
		fmt.Println("model done")
	}
}

// killManagerAt runs the manager up to point and kills it there with SIGKILL.
func killManagerAt(t *testing.T, root string, engine Resource, kind, point string, lifetime time.Duration) {
	t.Helper()
	cmd, err := modelCommand("manager", root, engine, kind, point, lifetime)
	must(t, err)
	killAt(t, cmd, point)
}

// killAt starts cmd, waits until it reports point and kills it with SIGKILL.
func killAt(t *testing.T, cmd *exec.Cmd, point string) {
	t.Helper()
	in, err := cmd.StdinPipe()
	must(t, err)
	defer in.Close()
	out, outWrite, err := os.Pipe()
	must(t, err)
	defer out.Close()
	cmd.Stdout = outWrite
	err = cmd.Start()
	_ = outWrite.Close()
	must(t, err)
	want := "model at " + point + "\n"
	got := make([]byte, len(want))
	must(t, out.SetReadDeadline(time.Now().Add(10*time.Second)))
	_, err = io.ReadFull(out, got)
	killErr := cmd.Process.Kill()
	waitErr := cmd.Wait()
	if err != nil || string(got) != want {
		rest, _ := io.ReadAll(out)
		t.Fatalf("manager did not reach %s: %s%s", point, got, rest)
	}
	must(t, killErr)
	var exited *exec.ExitError
	if !errors.As(waitErr, &exited) || exited.ProcessState.ExitCode() != -1 {
		t.Fatal("manager did not die by signal")
	}
}

// successor asks a new process for the automatic and the explicit decision.
// A decision that came with an error ends in failedSuffix.
func successor(t *testing.T, root string, engine Resource) (automatic, explicit string) {
	t.Helper()
	cmd, err := modelCommand("successor", root, engine, kindInstall, "", sameBootLifetime)
	must(t, err)
	out, err := cmd.Output()
	must(t, err)
	line, _, _ := strings.Cut(string(out), "\n")
	fields := strings.Fields(line)
	if len(fields) != 3 || fields[0] != "decision" {
		t.Fatalf("successor output: %s", out)
	}
	return fields[1], fields[2]
}

// writerAlive asks the writer's own lock, not a pid.
func writerAlive(t *testing.T, root string, engine Resource) bool {
	t.Helper()
	f, err := os.OpenFile(writerFile(root, engine, "lock"), os.O_RDWR, 0)
	must(t, err)
	defer f.Close()
	err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return true
	}
	must(t, err)
	return false
}

func writerStarted(root string, engine Resource) bool {
	_, err := os.Lstat(writerFile(root, engine, "lock"))
	return !errors.Is(err, fs.ErrNotExist)
}

func beatPath(root string, engine Resource, kind string) string {
	if kind == kindInstall {
		return filepath.Join(stagingDir(root, engine), "partial")
	}
	return filepath.Join(installDir(root, engine), "partial")
}

func assertStillWriting(t *testing.T, root string, engine Resource, kind string) {
	t.Helper()
	if !writerAlive(t, root, engine) {
		t.Fatal("writer is gone")
	}
	first, err := os.ReadFile(beatPath(root, engine, kind))
	must(t, err)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		next, err := os.ReadFile(beatPath(root, engine, kind))
		must(t, err)
		if len(next) != 0 && string(next) != string(first) {
			return
		}
	}
	t.Fatal("writer stopped writing")
}

// stopWriter asks the writer to end and waits for its lock.
func stopWriter(t *testing.T, root string, engine Resource) {
	t.Helper()
	if !writerStarted(root, engine) {
		return
	}
	must(t, os.WriteFile(writerFile(root, engine, "stop"), nil, 0o600))
	for deadline := time.Now().Add(10 * time.Second); writerAlive(t, root, engine); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("writer did not stop")
		}
	}
}
