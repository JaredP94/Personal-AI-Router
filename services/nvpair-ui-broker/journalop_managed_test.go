// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"nvpair-shared/enginecoord"
)

const managedSource = 11001
const managedTarget = 11003
const managedAttempt = "move-a"

// JSON fixture independent of the encoding under test.
const managedDocument = `{"ollama":{"snapshot":{"nodeId":"node","engine":"ollama","revision":2,"appliedRevision":1,"settings":{"serverPort":11003,"proxyPort":11002,"launchText":"one"},"phase":"applying","requestId":"known","error":"old error"},"previous":{"serverPort":11001,"proxyPort":11002,"launchText":"one"},"resume":false,"explicit":false,"receipts":{"known":{"hash":"known-hash","revision":1,"phase":"succeeded"}},"attempt":"move-a","managed":{"from":11001,"to":11003}}}`

func TestJournalOpManagedFormat(t *testing.T) {
	if _, err := decodeSettingsJournal([]byte(managedDocument)); err != nil {
		t.Errorf("valid managed journal refused: %v", err)
	}
	for _, tc := range []struct{ name, from, to string }{
		{"wrong-record-name", `"managed":`, `"Managed":`},
		{"duplicate-record-name", `"managed":`, `"managed":{"from":11001,"to":11003},"managed":`},
		{"null", `{"from":11001,"to":11003}`, `null`},
		{"not-object", `{"from":11001,"to":11003}`, `[]`},
		{"wrong-member-name", `"from":11001`, `"From":11001`},
		{"extra-member", `"from":11001`, `"from":11001,"extra":42`},
		{"duplicate-member", `"from":11001`, `"from":11001,"from":11001`},
		{"missing-from", `"from":11001,`, ``},
		{"missing-to", `,"to":11003`, ``},
		{"null-port", `"from":11001`, `"from":null`},
		{"non-integer", `"from":11001`, `"from":11001.5`},
		{"zero-from", `11001`, `0`},
		{"too-high-to", `11003`, `65536`},
		{"idle", `"phase":"applying"`, `"phase":"idle"`},
		{"failed", `"phase":"applying"`, `"phase":"failed"`},
		{"succeeded", `"phase":"applying"`, `"phase":"succeeded"`},
		{"explicit", `"explicit":false`, `"explicit":true`},
		{"resume", `"resume":false`, `"resume":true`},
		{"no-attempt", `"attempt":"move-a",`, ``},
		{"empty-attempt", `"attempt":"move-a"`, `"attempt":""`},
		{"source-mismatch", `"from":11001`, `"from":11004`},
		{"target-mismatch", `"to":11003`, `"to":11004`},
		{"proxy-mismatch", `"previous":{"serverPort":11001,"proxyPort":11002`, `"previous":{"serverPort":11001,"proxyPort":11004`},
		{"launch-mismatch", `"launchText":"one"},"resume":`, `"launchText":"two"},"resume":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(managedDocument, tc.from) {
				t.Fatal("fixture replacement missing")
			}
			data := strings.ReplaceAll(managedDocument, tc.from, tc.to)
			if got, err := decodeSettingsJournal([]byte(data)); got != nil || !errors.Is(err, errInvalidSettingsJournal) {
				t.Fatal("invalid managed journal accepted")
			}
		})
	}
}

func TestJournalOpManagedRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name          string
		mirror        bool
		target, saved int
		phase         string
	}{{"absent-to-target", false, managedTarget, managedTarget, "idle"}, {"mirror-to-source", true, managedTarget, managedSource, "succeeded"}, {"mirror-same-port", true, managedSource, managedSource, "succeeded"}} {
		t.Run(tc.name, func(t *testing.T) {
			parent, ok := opStore(t)
			if !ok {
				return
			}
			var baseline *engineSettingsRecord
			want := firstSettingsRecord("node", "ollama", opConfig)
			if tc.mirror {
				_, err := seedSettings(parent, "node", "ollama", opConfig)
				if err != nil {
					t.Fatal(err)
				}
				baseline, err = acceptSettings(parent, "ollama", "known", "known-hash", 1, opConfig, false, "user-a")
				if err != nil {
					t.Fatal(err)
				}
				want.Snapshot.Phase, want.Snapshot.RequestID = "succeeded", "known"
				want.Receipts["known"] = settingsReceipt{Hash: "known-hash", Revision: 1, Phase: "succeeded"}
			}
			want.Previous = opConfig
			want.Snapshot.Settings.ServerPort = tc.target
			want.Snapshot.Phase, want.Snapshot.Revision = "applying", 2
			want.Attempt = managedAttempt
			want.Managed = &managedSettingsMove{From: managedSource, To: tc.target}
			got, err := beginManagedMove(parent, "node", "ollama", baseline, opConfig, managedSource, tc.target, managedAttempt)
			if err != nil || got == nil {
				t.Fatalf("begin refused an eligible mirror or absence: %v", err)
			}
			requireResult(t, got, err, want)
			requireWorld(t, parent, want)

			settled, err := settleManagedMove(parent, "ollama", managedAttempt, 2, tc.saved)
			if err != nil || settled == nil {
				t.Fatalf("settle refused the saved endpoint: %v", err)
			}
			want.Snapshot.Phase, want.Snapshot.AppliedRevision = tc.phase, 2
			want.Snapshot.Settings.ServerPort = tc.saved
			want.Attempt, want.Managed = "", nil
			requireResult(t, settled, err, want)
			requireWorld(t, parent, want)
			var disk map[string]map[string]json.RawMessage
			if err := json.Unmarshal(journalOpBytes(t, parent), &disk); err != nil {
				t.Fatal(err)
			}
			if r := disk["ollama"]; len(r) != 5 || r["snapshot"] == nil || r["previous"] == nil || r["receipts"] == nil || r["explicit"] == nil || r["resume"] == nil {
				t.Fatal("settled record does not have the old field set")
			}
			if !mirrorsConfiguration(settled) {
				t.Fatal("settled record is not an eligible mirror")
			}
		})
	}
}

func TestJournalOpManagedBeginRefuses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*engineSettingsRecord)
	}{{"explicit", func(r *engineSettingsRecord) { r.Explicit = true }}, {"applying", func(r *engineSettingsRecord) { r.Snapshot.Phase = "applying" }}, {"failed", func(r *engineSettingsRecord) { r.Snapshot.Phase = "failed" }}, {"attempt-bearing", func(r *engineSettingsRecord) { r.Attempt = "older" }}, {"different-source", func(r *engineSettingsRecord) { r.Snapshot.Settings.ServerPort++ }}} {
		t.Run(tc.name, func(t *testing.T) {
			r := firstSettingsRecord("node", "ollama", opConfig)
			tc.mutate(r)
			parent, ok := opStore(t, r)
			if !ok {
				return
			}
			requireNoEffect(t, parent, errSettingsConflict, func() (*engineSettingsRecord, error) {
				return beginManagedMove(parent, "node", "ollama", r, opConfig, managedSource, managedTarget, managedAttempt)
			})
		})
	}
	t.Run("changed-mirror", func(t *testing.T) {
		old := firstSettingsRecord("node", "ollama", opConfig)
		fresh := *old
		fresh.Snapshot.Settings.LaunchText = "new configuration"
		parent, ok := opStore(t, &fresh)
		if !ok {
			return
		}
		requireNoEffect(t, parent, errSettingsConflict, func() (*engineSettingsRecord, error) {
			return beginManagedMove(parent, "node", "ollama", old, opConfig, managedSource, managedTarget, managedAttempt)
		})
	})
	t.Run("unreadable", func(t *testing.T) {
		parent, ok := opStore(t)
		if !ok {
			return
		}
		writeJournalDocument(t, parent, `{"bad":`)
		requireNoEffect(t, parent, errInvalidSettingsJournal, func() (*engineSettingsRecord, error) {
			return beginManagedMove(parent, "node", "ollama", nil, opConfig, managedSource, managedTarget, managedAttempt)
		})
	})
	t.Run("other-engine-reservation", func(t *testing.T) {
		r := firstSettingsRecord("node", "ollama", opConfig)
		parent, ok := opStore(t, r, journalRecord("lmstudio", managedTarget, 11004))
		if !ok {
			return
		}
		requireNoEffect(t, parent, errSettingsConflict, func() (*engineSettingsRecord, error) {
			return beginManagedMove(parent, "node", "ollama", r, opConfig, managedSource, managedTarget, managedAttempt)
		})
	})
	for _, tc := range []struct {
		name     string
		from, to int
		attempt  string
	}{
		{"invalid-source", -1, managedTarget, managedAttempt}, {"invalid-target", managedSource, 65536, managedAttempt}, {"missing-attempt", managedSource, managedTarget, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, ok := opStore(t)
			if !ok {
				return
			}
			requireNoEffect(t, parent, errInvalidSettingsCandidate, func() (*engineSettingsRecord, error) {
				return beginManagedMove(parent, "node", "ollama", nil, opConfig, tc.from, tc.to, tc.attempt)
			})
		})
	}
}

func TestJournalOpManagedBeginOrdering(t *testing.T) {
	for _, first := range []string{"seed", "move-before-seed", "explicit-edit", "move-before-explicit-edit"} {
		t.Run(first, func(t *testing.T) {
			parent, ok := opStore(t)
			if !ok {
				return
			}
			begin := func(base *engineSettingsRecord) (*engineSettingsRecord, error) {
				return beginManagedMove(parent, "node", "ollama", base, opConfig, managedSource, managedTarget, managedAttempt)
			}
			seed := func() (*engineSettingsRecord, error) { return seedSettings(parent, "other-node", "ollama", opConfig) }
			edit := func() (*engineSettingsRecord, error) {
				config := opConfig
				config.LaunchText = "explicit edit at the same server port"
				return acceptSettings(parent, "ollama", "edit", "edit-hash", 1, config, false, "user-a")
			}
			switch first {
			case "seed":
				if _, err := seed(); err != nil {
					t.Fatal(err)
				}
				requireNoEffect(t, parent, errSettingsConflict, func() (*engineSettingsRecord, error) { return begin(nil) })
			case "move-before-seed":
				move, err := begin(nil)
				if err != nil {
					t.Fatalf("begin before seed: %v", err)
				}
				before := journalOpBytes(t, parent)
				got, err := seed()
				requireResult(t, got, err, move)
				requireUnchanged(t, parent, before)
			default:
				base, err := seed()
				if err != nil {
					t.Fatal(err)
				}
				if first == "explicit-edit" {
					if _, err := edit(); err != nil {
						t.Fatal(err)
					}
					explicit, err := settleAttempt(parent, "ollama", "user-a", "")
					if err != nil || !explicit.Explicit || explicit.Snapshot.Settings.ServerPort != managedSource {
						t.Fatal("explicit edit fixture failed")
					}
					for _, baseline := range []*engineSettingsRecord{base, explicit} {
						requireNoEffect(t, parent, errSettingsConflict, func() (*engineSettingsRecord, error) { return begin(baseline) })
					}
				} else {
					if _, err := begin(base); err != nil {
						t.Fatalf("begin before explicit edit: %v", err)
					}
					requireNoEffect(t, parent, errSettingsConflict, edit)
				}
			}
		})
	}
}

func managedFixture(t *testing.T) (string, *engineSettingsRecord) {
	t.Helper()
	parent, ok := journalFixture(t)
	if !ok {
		return "", nil
	}
	writeJournalDocument(t, parent, managedDocument)
	view, err := readSettingsJournal(parent)
	if err != nil {
		t.Fatalf("could not read managed fixture: %v", err)
	}
	return parent, view["ollama"]
}

func TestJournalOpManagedSettleAndReclaim(t *testing.T) {
	parent, base := managedFixture(t)
	if base == nil {
		return
	}
	for _, tc := range []struct {
		name, attempt string
		rev           uint64
		port          int
		kind          error
	}{
		{"wrong-attempt", "older", 2, managedTarget, errSettingsConflict}, {"wrong-revision", managedAttempt, 3, managedTarget, errSettingsConflict}, {"third-port", managedAttempt, 2, 11004, errManagedSavedPort},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireNoEffect(t, parent, tc.kind, func() (*engineSettingsRecord, error) {
				return settleManagedMove(parent, "ollama", tc.attempt, tc.rev, tc.port)
			})
		})
	}
	t.Run("same-attempt", func(t *testing.T) {
		requireNoEffect(t, parent, errInvalidSettingsCandidate, func() (*engineSettingsRecord, error) {
			return reclaimManagedMove(parent, "ollama", base, managedAttempt)
		})
	})
	t.Run("changed-managed-field", func(t *testing.T) {
		changed := *base
		changed.Managed = &managedSettingsMove{From: managedSource, To: 11004}
		requireNoEffect(t, parent, errSettingsConflict, func() (*engineSettingsRecord, error) { return reclaimManagedMove(parent, "ollama", &changed, "move-b") })
	})
	t.Run("reclaim-then-fence-old-settle", func(t *testing.T) {
		want := *base
		want.Attempt = "move-b"
		got, err := reclaimManagedMove(parent, "ollama", base, "move-b")
		if err != nil {
			t.Fatalf("reclaim refused exact managed baseline: %v", err)
		}
		requireResult(t, got, err, &want)
		requireResult(t, readJournal(t, parent)["ollama"], nil, &want)
		requireNoEffect(t, parent, errSettingsConflict, func() (*engineSettingsRecord, error) {
			return settleManagedMove(parent, "ollama", managedAttempt, 2, managedTarget)
		})
		final, err := settleManagedMove(parent, "ollama", "move-b", 2, managedTarget)
		if err != nil || final == nil || final.Managed != nil || final.Attempt != "" || final.Snapshot.Error != "" {
			t.Fatal("new attempt could not settle")
		}
	})
}

func TestJournalOpManagedRefusesUserOperations(t *testing.T) {
	for _, name := range []string{"accept", "admit", "settle", "reclaim"} {
		t.Run(name, func(t *testing.T) {
			parent, base := managedFixture(t)
			if base == nil {
				return
			}
			requireNoEffect(t, parent, errSettingsConflict, func() (*engineSettingsRecord, error) {
				switch name {
				case "accept":
					return acceptSettings(parent, "ollama", "known", "known-hash", 2, opConfig, false, "user-a")
				case "admit":
					return admitAttempt(parent, "ollama", managedAttempt)
				case "settle":
					return settleAttempt(parent, "ollama", managedAttempt, "")
				default:
					return reclaimAttempt(parent, "ollama", base, "user-a")
				}
			})
		})
	}
	t.Run("follow", func(t *testing.T) {
		parent, base := managedFixture(t)
		if base == nil {
			return
		}
		before := journalOpBytes(t, parent)
		followed, err := followServerPort(parent, "ollama", managedTarget, managedSource)
		if followed || !errors.Is(err, errSettingsConflict) {
			t.Fatal("user follow did not refuse managed record")
		}
		requireUnchanged(t, parent, before)
	})
}

func TestJournalOpManagedUncertainConfirmation(t *testing.T) {
	for _, mode := range []string{"begin", "settle"} {
		for _, lost := range []string{"written", "not-written"} {
			t.Run(mode+"/"+lost, func(t *testing.T) {
				parent, ok := opStore(t)
				if !ok {
					return
				}
				if mode == "settle" {
					writeJournalDocument(t, parent, managedDocument)
				}
				want := lost == "written"
				var b Broker
				setSettingsJournalHook(&b, func(_, _ string, run func() (*engineSettingsRecord, error)) (*engineSettingsRecord, error) {
					if want {
						if _, err := run(); err != nil {
							return nil, err
						}
					}
					return nil, enginecoord.ErrUncertain
				})
				before := journalOpBytes(t, parent)
				_, err := b.callSettingsJournal(mode, "ollama", func() (*engineSettingsRecord, error) {
					if mode == "settle" {
						return settleManagedMove(parent, "ollama", managedAttempt, 2, managedTarget)
					}
					return beginManagedMove(parent, "node", "ollama", nil, opConfig, managedSource, managedTarget, managedAttempt)
				})
				if !errors.Is(err, enginecoord.ErrUncertain) {
					t.Fatalf("did not produce the expected uncertain result: %v", err)
				}
				r := readJournal(t, parent)["ollama"]
				confirmed := managedBeginConfirmed(r, managedAttempt, 2, managedSource, managedTarget)
				if mode == "settle" {
					confirmed = managedSettleConfirmed(r, 2, managedTarget)
				}
				if confirmed != want {
					t.Fatalf("fresh read confirmation: got %t want %t", confirmed, want)
				}
				if want == bytes.Equal(before, journalOpBytes(t, parent)) {
					t.Fatal("unexpected on-disk result")
				}
				if want && mode == "begin" && (managedBeginConfirmed(r, "different", 2, managedSource, managedTarget) || managedBeginConfirmed(r, managedAttempt, 3, managedSource, managedTarget) || managedBeginConfirmed(r, managedAttempt, 2, managedSource, 11004)) {
					t.Fatal("unrelated begin confirmed")
				}
				if want && mode == "settle" && (managedSettleConfirmed(r, 3, managedTarget) || managedSettleConfirmed(r, 2, managedSource)) {
					t.Fatal("unrelated settle confirmed")
				}
			})
		}
	}
}
