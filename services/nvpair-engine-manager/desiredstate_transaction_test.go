// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"nvpair-shared/enginecoord"
)

// The released store's file name.
const desiredStateFileName = "engine-state.json"

func desiredIntentFixture(t *testing.T) (parent string, supported bool) {
	t.Helper()
	// Resolve harness aliases (for example macOS /var) before using the fixture.
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal("resolve synthetic fixture")
	}
	// TempDir mode follows the umask; the store requires a private parent.
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal("make synthetic fixture private")
	}
	lock, err := enginecoord.TryLock(parent, enginecoord.DesiredState)
	if errors.Is(err, enginecoord.ErrUnsupported) {
		enabled, known, err := readDesiredIntent(parent, "fixture")
		if enabled || known || !errors.Is(err, enginecoord.ErrUnsupported) {
			t.Fatal("unsupported intent read did not refuse")
		}
		if err := writeDesiredIntent(parent, "fixture", true); !errors.Is(err, enginecoord.ErrUnsupported) {
			t.Fatal("unsupported intent write did not refuse")
		}
		entries, err := os.ReadDir(parent)
		if err != nil || len(entries) != 0 {
			t.Fatal("unsupported fixture was mutated")
		}
		t.Log("unsupported fixture refused without mutation")
		return parent, false
	}
	if err != nil || lock.Close() != nil {
		t.Fatal("fixture lock acquisition or release failed")
	}
	return parent, true
}

func requireDesiredIntent(t *testing.T, parent, engine string, wantEnabled, wantKnown bool) {
	t.Helper()
	enabled, known, err := readDesiredIntent(parent, engine)
	if err != nil || enabled != wantEnabled || known != wantKnown {
		t.Fatalf("intent mismatch: enabledMatched=%t knownMatched=%t readFailed=%t", enabled == wantEnabled, known == wantKnown, err != nil)
	}
}

func TestDesiredIntentMergesProcesses(t *testing.T) {
	// Only this test binary is re-executed, with a single selected test.
	if args := os.Args; len(args) >= 3 && args[len(args)-3] == "--" && args[len(args)-2] == "desired-intent-writer" {
		runDesiredIntentWriter(t, args[len(args)-1])
		return
	}
	parent, supported := desiredIntentFixture(t)
	if !supported {
		return
	}
	path := filepath.Join(parent, desiredStateFileName)
	requireDesiredIntent(t, parent, "absent", false, false)
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("first read created intent data")
	}
	seed := []byte(`{"engines":{"ollama":false,"llamacpp":true,"lmstudio":true,"omlx":false}}`)
	if err := os.WriteFile(path, seed, 0o600); err != nil {
		t.Fatal("seed synthetic intent")
	}
	lock, err := enginecoord.TryLock(parent, enginecoord.DesiredState)
	if err != nil {
		t.Fatal("acquire fixture contention lock")
	}
	defer lock.Close()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal("locate current test binary")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestDesiredIntentMergesProcesses$", "-test.timeout=50s", "--", "desired-intent-writer", parent)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal("open writer command pipe")
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal("open writer acknowledgement pipe")
	}
	defer stdout.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal("start synthetic writer")
	}
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	var ack [1]byte
	if _, err := io.ReadFull(stdout, ack[:]); err != nil || ack[0] != 'B' {
		t.Fatal("child did not verify busy under parent lock")
	}
	if beforeRetry, err := os.ReadFile(path); err != nil || !bytes.Equal(beforeRetry, seed) {
		t.Fatal("contended child write changed data bytes")
	}
	if err := lock.Close(); err != nil {
		t.Fatal("release fixture contention lock")
	}
	// Child cannot retry until the parent has changed the durable baseline.
	if err := writeDesiredIntent(parent, "ollama", true); err != nil {
		t.Fatal("parent intent write failed")
	}
	requireDesiredIntent(t, parent, "ollama", true, true)
	requireDesiredIntent(t, parent, "llamacpp", true, true)
	if _, err := io.WriteString(stdin, "R"); err != nil {
		t.Fatal("signal deliberate fresh retry")
	}
	if _, err := io.Copy(io.Discard, stdout); err != nil {
		t.Fatal("drain synthetic writer")
	}
	err = cmd.Wait()
	waited = true
	if err != nil {
		t.Fatal("child fresh retry failed")
	}

	data, err := os.ReadFile(path)
	var state desiredStateFile
	if err != nil || json.Unmarshal(data, &state) != nil {
		t.Fatal("published intent was not readable")
	}
	want := map[string]bool{"ollama": true, "llamacpp": false, "lmstudio": true, "omlx": false}
	if !reflect.DeepEqual(state.Engines, want) {
		t.Fatal("two process writes did not preserve exact ON and OFF choices")
	}
	for engine, enabled := range want {
		requireDesiredIntent(t, parent, engine, enabled, true)
	}
	requireDesiredIntent(t, parent, "absent", false, false)
	t.Log("two process writes verified: busy, fresh retry, exact ON and OFF preserved")
}

func TestDesiredIntentRejectsCorruption(t *testing.T) {
	for _, tc := range []struct{ name, data string }{
		{"missing-engines", `{}`},
		{"empty-file", ``},
		{"malformed", `{"engines":`},
		{"invalid-utf8", "{\"engines\":{\"\xff\":true}}"},
		{"trailing-value", `{"engines":{}} {}`},
		{"null-document", `null`},
		{"array-document", `[]`},
		{"null-engines", `{"engines":null}`},
		{"array-engines", `{"engines":[]}`},
		{"null-intent", `{"engines":{"ollama":null}}`},
		{"string-intent", `{"engines":{"ollama":"true"}}`},
		{"numeric-intent", `{"engines":{"ollama":0}}`},
		{"object-intent", `{"engines":{"ollama":{}}}`},
		{"array-intent", `{"engines":{"ollama":[]}}`},
		{"unknown-field", `{"engines":{},"unknown":true}`},
		{"case-alias-only", `{"Engines":{"ollama":false}}`},
		{"case-alias-overwrites", `{"engines":{"ollama":true},"ENGINES":{"ollama":false}}`},
		{"duplicate-field", `{"engines":{"ollama":true},"engines":{"ollama":false}}`},
		{"duplicate-decoded-field", `{"engines":{"ollama":true},"\u0065ngines":{"ollama":false}}`},
		{"duplicate-engine", `{"engines":{"ollama":true,"ollama":false}}`},
		{"duplicate-decoded-engine", `{"engines":{"ollama":true,"\u006fllama":false}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, supported := desiredIntentFixture(t)
			if !supported {
				return
			}
			path := filepath.Join(parent, desiredStateFileName)
			before := []byte(tc.data)
			if err := os.WriteFile(path, before, 0o600); err != nil {
				t.Fatal("seed corrupt synthetic intent")
			}
			enabled, known, readErr := readDesiredIntent(parent, "ollama")
			writeErr := writeDesiredIntent(parent, "ollama", true)
			after, err := os.ReadFile(path)
			if enabled || known || !errors.Is(readErr, errInvalidDesiredIntent) || !errors.Is(writeErr, errInvalidDesiredIntent) || err != nil || !bytes.Equal(before, after) {
				t.Fatalf("corruption refusal: unknownResult=%t readRejected=%t writeRejected=%t preserved=%t", !enabled && !known, errors.Is(readErr, errInvalidDesiredIntent), errors.Is(writeErr, errInvalidDesiredIntent), err == nil && bytes.Equal(before, after))
			}
		})
	}
}

func TestDesiredIntentReadErrorNotOff(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"busy", enginecoord.ErrBusy},
		{"uncertain", enginecoord.ErrUncertain},
		{"unsafe", enginecoord.ErrUnsafe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, supported := desiredIntentFixture(t)
			if !supported {
				return
			}
			path := filepath.Join(parent, desiredStateFileName)
			if err := writeDesiredIntent(parent, "ollama", true); err != nil {
				t.Fatal("write first synthetic intent")
			}
			requireDesiredIntent(t, parent, "ollama", true, true)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal("read synthetic intent before refusal")
			}
			if tc.want == enginecoord.ErrBusy {
				lock, err := enginecoord.TryLock(parent, enginecoord.DesiredState)
				if err != nil {
					t.Fatal("hold desired intent lock")
				}
				defer lock.Close()
			} else {
				if err := os.Remove(path); err != nil {
					t.Fatal("remove initialized synthetic intent")
				}
				if tc.want == enginecoord.ErrUnsafe {
					if err := os.Mkdir(path, 0o700); err != nil {
						t.Fatal("substitute synthetic directory for data file")
					}
				}
			}

			enabled, known, readErr := readDesiredIntent(parent, "ollama")
			writeErr := writeDesiredIntent(parent, "ollama", false)
			if enabled || known || !errors.Is(readErr, tc.want) || !errors.Is(writeErr, tc.want) {
				t.Fatalf("store refusal: unknownResult=%t readMatched=%t writeMatched=%t", !enabled && !known, errors.Is(readErr, tc.want), errors.Is(writeErr, tc.want))
			}
			switch tc.want {
			case enginecoord.ErrBusy:
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(before, after) {
					t.Fatal("busy operation changed data bytes")
				}
			case enginecoord.ErrUncertain:
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("uncertain operation recreated initialized store")
				}
			case enginecoord.ErrUnsafe:
				if info, err := os.Lstat(path); err != nil || !info.IsDir() {
					t.Fatal("unsafe operation replaced data object")
				}
			}
		})
	}
}

func runDesiredIntentWriter(t *testing.T, parent string) {
	if err := writeDesiredIntent(parent, "llamacpp", false); !errors.Is(err, enginecoord.ErrBusy) {
		t.Fatal("first child write did not refuse contention")
	}
	if _, err := io.WriteString(os.Stdout, "B"); err != nil {
		t.Fatal("acknowledge contention")
	}
	var cmd [1]byte
	if _, err := io.ReadFull(os.Stdin, cmd[:]); err != nil || cmd[0] != 'R' {
		t.Fatal("missing explicit fresh retry signal")
	}
	if err := writeDesiredIntent(parent, "llamacpp", false); err != nil {
		t.Fatal("fresh child write failed")
	}
}
