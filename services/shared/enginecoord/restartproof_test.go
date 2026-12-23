// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build restartproof && (linux || darwin)

package enginecoord

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const preparedLifetime = 20 * time.Minute

type restartCase struct {
	engine      Resource
	kind, point string
	// bootOverride replaces the recorded boot value when set is true.
	override bool
	boot     string
	// secondRetry marks the case a case whose retry is killed again.
	secondRetry bool
}

func (c restartCase) dir(data string) string {
	name := engineNames[c.engine] + "-" + c.kind + "-" + c.point
	if c.override {
		name += "-boot" + c.boot
	}
	return filepath.Join(data, name)
}

func (c restartCase) label() string {
	name := c.point
	if c.override {
		if c.boot == "" {
			name += ".emptyboot"
		} else {
			name += ".invalidboot"
		}
	}
	return engineNames[c.engine] + " " + c.kind + " " + name
}

func (c restartCase) hasWriter() bool { return c.point == "K3" }

func restartCases() []restartCase {
	var cases []restartCase
	for _, kind := range modelKinds {
		for _, point := range killPoints[1:8] {
			cases = append(cases, restartCase{engine: Ollama, kind: kind, point: point.name, secondRetry: point.name == "K4"})
		}
		for _, point := range killPoints[2:7] {
			cases = append(cases, restartCase{engine: LlamaCPP, kind: kind, point: point.name, secondRetry: point.name == "K2"})
		}
		for _, engine := range []Resource{LMStudio, OMLX} {
			cases = append(cases, restartCase{engine: engine, kind: kind, point: "K3"})
		}
	}
	return append(cases,
		restartCase{engine: Ollama, kind: kindInstall, point: "K2", override: true},
		restartCase{engine: LlamaCPP, kind: kindInstall, point: "K2", override: true, boot: "1766448000"},
		restartCase{engine: Ollama, kind: kindInstall, point: pointFirstSave})
}

func (c restartCase) expected() string {
	if c.point == pointFirstSave {
		return decisionBlocked
	}
	for _, point := range killPoints {
		if point.name == c.point {
			return point.decision
		}
	}
	return ""
}

func TestRestartProof(t *testing.T) {
	data, phase := os.Getenv("PAIR_RESTART_DIR"), os.Getenv("PAIR_RESTART_PHASE")
	if data == "" || (phase != "prepare" && phase != "same" && phase != "check") {
		t.Fatalf("PAIR_RESTART_DIR and a known PAIR_RESTART_PHASE are required, got phase %q", phase)
	}
	info, err := os.Lstat(data)
	must(t, err)
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 || !supportedVolume(t, data) {
		t.Fatal("restart folder is not a private folder on a supported volume")
	}
	current, err := BootID()
	must(t, err)
	saved := filepath.Join(data, "prepared-boot")
	if phase == "prepare" {
		must(t, os.WriteFile(saved, []byte(current), 0o600))
		for _, c := range restartCases() {
			prepareRestartCase(t, data, c)
		}
		unix.Sync()
		return
	}
	prepared, err := os.ReadFile(saved)
	must(t, err)
	if (phase == "same") != (string(prepared) == current) {
		t.Fatalf("boot value does not fit phase %s", phase)
	}
	// Writers first, so that no later retry can hide a survivor.
	for _, c := range restartCases() {
		if !c.hasWriter() {
			continue
		}
		root := c.dir(data)
		if phase == "same" {
			assertStillWriting(t, root, c.engine, c.kind)
		} else {
			assertGone(t, root, c.engine, c.kind)
		}
	}
	for _, c := range restartCases() {
		checkDecision(t, data, c, phase)
	}
	if phase == "check" && !t.Failed() {
		retryAllowedCases(t, data, current)
	}
}

func prepareRestartCase(t *testing.T, data string, c restartCase) {
	t.Helper()
	root := c.dir(data)
	must(t, os.Mkdir(root, 0o700))
	opts := modelOptions{lifetime: preparedLifetime}
	if c.point == pointFirstSave {
		killManagerAt(t, root, c.engine, c.kind, c.point, opts.lifetime)
		return
	}
	prepareKill(t, root, c.engine, c.kind, c.point, opts)
	if c.override {
		records, err := loadRecords(root)
		must(t, err)
		record := records[engineNames[c.engine]]
		record.Boot = c.boot
		must(t, saveRecord(root, c.engine, &record, nil))
	}
}

// assertGone takes the writer's free lock as the proof. The unchanged file over
// a short interval, many writes long, only supplements it.
func assertGone(t *testing.T, root string, engine Resource, kind string) {
	t.Helper()
	if writerAlive(t, root, engine) {
		t.Fatalf("%s %s writer survived", engineNames[engine], kind)
	}
	first, firstErr := os.ReadFile(beatPath(root, engine, kind))
	time.Sleep(300 * time.Millisecond)
	next, nextErr := os.ReadFile(beatPath(root, engine, kind))
	must(t, errors.Join(firstErr, nextErr))
	if string(first) != string(next) {
		t.Errorf("%s %s files are still changing", engineNames[engine], kind)
	}
}

func checkDecision(t *testing.T, data string, c restartCase, phase string) {
	t.Helper()
	root := c.dir(data)
	automatic, explicit := successor(t, root, c.engine)
	want := c.expected()
	wantExplicit := want
	allowed := want == decisionBlocked && !c.override && c.point != pointFirstSave &&
		(c.engine == Ollama || c.engine == LlamaCPP)
	if phase == "check" && allowed {
		wantExplicit = decisionRetry
	}
	t.Logf("B1B %s: %s", c.label(), explicit)
	if automatic != want || explicit != wantExplicit {
		t.Errorf("%s decided %s and %s, want %s and %s", c.label(), automatic, explicit, want, wantExplicit)
	}
}

func retryAllowedCases(t *testing.T, data, current string) {
	t.Helper()
	opts := modelOptions{lifetime: sameBootLifetime}
	for _, c := range restartCases() {
		root := c.dir(data)
		if c.point == "K7" {
			must(t, runRetirement(root, c.engine))
			if _, explicit := successor(t, root, c.engine); explicit != decisionClear {
				t.Errorf("%s was not retired: %s", c.label(), explicit)
			}
			if installed(root, c.engine) != (c.kind == kindInstall) {
				t.Errorf("%s retirement changed the result", c.label())
			}
			t.Logf("B1B %s: retired", c.label())
			continue
		}
		if c.override || c.point == pointFirstSave || c.point == "K1" || (c.engine != Ollama && c.engine != LlamaCPP) {
			continue
		}
		if c.secondRetry {
			killManagerAt(t, root, c.engine, c.kind, "K3", opts.lifetime)
			assertRecordedBoot(t, root, c.engine, current)
			assertStillWriting(t, root, c.engine, c.kind)
			automatic, explicit := successor(t, root, c.engine)
			if automatic != decisionBlocked || explicit != decisionBlocked {
				t.Errorf("%s second retry decided %s and %s", c.label(), automatic, explicit)
			}
			t.Logf("B1B %s retry.K3: %s", c.label(), explicit)
			stopWriter(t, root, c.engine)
			continue
		}
		// Plant leftovers that a retry must not take over.
		leftovers := []string{filepath.Join(stagingDir(root, c.engine), "leftover")}
		if c.kind == kindInstall {
			leftovers = append(leftovers, filepath.Join(installDir(root, c.engine), "leftover"))
		}
		for _, leftover := range leftovers {
			must(t, os.MkdirAll(filepath.Dir(leftover), 0o700))
			must(t, os.WriteFile(leftover, nil, 0o600))
		}
		recorded := false
		retry := opts
		retry.pause = func(at string) {
			// The new boot value is on record before any effect.
			if at == "K2" {
				recorded = true
				assertRecordedBoot(t, root, c.engine, current)
			}
		}
		must(t, runOperation(root, c.engine, c.kind, retry))
		for _, leftover := range leftovers {
			mustBeAbsent(t, leftover)
		}
		records, err := loadRecords(root)
		must(t, err)
		if !recorded || len(records) != 0 || installed(root, c.engine) != (c.kind == kindInstall) {
			t.Errorf("%s retry did not finish", c.label())
		}
		t.Logf("B1B %s retry: finished", c.label())
	}
}

func runRetirement(root string, engine Resource) error {
	lock, err := TryLock(root, engine)
	if err != nil {
		return err
	}
	return errors.Join(saveRecord(root, engine, nil, nil), lock.Close())
}

func assertRecordedBoot(t *testing.T, root string, engine Resource, current string) {
	t.Helper()
	records, err := loadRecords(root)
	must(t, err)
	if record := records[engineNames[engine]]; record.Boot != current || record.Phase != phaseEffects {
		t.Errorf("retry recorded phase %q before its effects, with the new boot: %v", record.Phase, record.Boot == current)
	}
}
