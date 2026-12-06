// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package clustertrust

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeAdmission drops an admission.json into dir carrying the given active
// pair. clusterID="" / epoch=0 models a torn-down (leave/removal) record.
func writeAdmission(t *testing.T, dir, clusterID string, epoch uint64) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"counter":   epoch,
		"activated": epoch,
		"clusterId": clusterID,
		"epoch":     epoch,
		"retired":   clusterID == "",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, admissionFileName), body, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestClustered_KeypairIsNotMembership is the regression guard for the invite
// deadlock: "clustered" must track live membership (admission / pins), never the
// mere presence of a keypair that survives a leave or removal by design.
func TestClustered_KeypairIsNotMembership(t *testing.T) {
	certPEM, keyPEM, _ := genLeaf(t, "uuid-self")

	// (a) A left/removed node: the durable keypair is still on disk, but there is
	// no active admission and no pinned peer. It must read as NOT clustered so it
	// stops advertising cluster-uuid= and can be invited back.
	leftover := t.TempDir()
	writeIdentity(t, leftover, certPEM, keyPEM)
	m := Open(leftover)
	if !m.hasIdentity() {
		t.Fatal("the keypair on disk must load as an identity")
	}
	if m.Clustered() {
		t.Fatal("a leftover keypair with no admission/pins must NOT be clustered")
	}

	// (b) An already-clustered node: a live admission (even a cluster of one with
	// no pinned peers) reads as clustered, so it re-advertises.
	writeAdmission(t, leftover, "cluster-abc", 1)
	m.Refresh()
	if !m.Clustered() {
		t.Fatal("an active admission must make the node clustered")
	}

	// (c) A torn-down admission (clusterId cleared, epoch 0) is not membership,
	// even with the keypair still present.
	writeAdmission(t, leftover, "", 0)
	m.Refresh()
	if m.Clustered() {
		t.Fatal("a cleared admission must NOT be clustered")
	}

	// (d) A pinned peer means membership even on a legacy dir with no
	// admission.json (older builds predate it).
	legacy := t.TempDir()
	writeIdentity(t, legacy, certPEM, keyPEM)
	peerPEM, _, _ := genLeaf(t, "uuid-peer")
	writePin(t, legacy, "uuid-peer", string(peerPEM))
	if !Open(legacy).Clustered() {
		t.Fatal("a node with a pinned peer must be clustered")
	}

	// (e) A dir with no keypair at all is never clustered, admission or not.
	bare := t.TempDir()
	writeAdmission(t, bare, "cluster-abc", 1)
	if Open(bare).Clustered() {
		t.Fatal("a node with no identity must never be clustered")
	}

	// (f) A nil mesh (a service with no cluster dir) reads as unclustered rather
	// than panicking, so callers need no special case.
	var nilMesh *Mesh
	if nilMesh.Clustered() || nilMesh.hasIdentity() || nilMesh.NodeUUID() != "" || nilMesh.HasPin("uuid-self") {
		t.Fatal("a nil mesh must read as permanently unclustered")
	}
}

// TestMesh_ConvergesOnACluster_JoinedAfterOpen is the regression guard for the
// half-clustered node: a service that opened its Mesh BEFORE
// nvpair-cluster-manager wrote the cluster dir must converge on the cluster in
// place. Deriving membership once at startup is what previously left such a
// service permanently on plain HTTP — in the roster, ranked by the scheduler,
// yet exchanging no cluster traffic — with a process restart as the only cure.
func TestMesh_ConvergesOnACluster_JoinedAfterOpen(t *testing.T) {
	dir := t.TempDir()

	// The cluster dir exists but is empty: this is a service that started before
	// the cluster-manager minted anything (the startup-order race).
	m := Open(dir)
	if m.Clustered() || m.hasIdentity() {
		t.Fatal("an empty cluster dir must read as unclustered")
	}
	if _, ok := m.ClientTLSConfig("uuid-peer"); ok {
		t.Fatal("an unclustered mesh must not build a peer client")
	}
	if _, ok := m.ClientTLSConfigAny(); ok {
		t.Fatal("an unclustered mesh must not build an any-pin client")
	}

	// The user creates/joins a cluster: the cluster-manager mints the keypair,
	// activates the admission, and writes the peer's pin.
	certPEM, keyPEM, _ := genLeaf(t, "uuid-self")
	writeIdentity(t, dir, certPEM, keyPEM)
	writeAdmission(t, dir, "cluster-abc", 1)
	peerPEM, _, _ := genLeaf(t, "uuid-peer")
	writePin(t, dir, "uuid-peer", string(peerPEM))

	m.Refresh()
	if !m.Clustered() {
		t.Fatal("the mesh must be clustered once the dir is populated")
	}
	if m.NodeUUID() != "uuid-self" {
		t.Fatalf("NodeUUID = %q, want uuid-self", m.NodeUUID())
	}
	if _, ok := m.ClientTLSConfig("uuid-peer"); !ok {
		t.Fatal("a pinned peer must be dialable after the transition")
	}
	if _, ok := m.ClientTLSConfigAny(); !ok {
		t.Fatal("the any-pin client must be available after the transition")
	}
	// Refreshing again with nothing on disk changed must leave the answer alone:
	// a repeat read is not a teardown.
	m.Refresh()
	if !m.Clustered() || m.NodeUUID() != "uuid-self" {
		t.Fatal("a no-op Refresh must not disturb a live membership")
	}
}

// TestMesh_UnreadableKeypairDoesNotDemoteAMember: once an identity is loaded, a
// later failure to READ the keypair must not demote a live member. The keypair
// outlives a membership by design, so it carries no membership signal; teardown
// is reported by the admission record. A transient read failure (an antivirus
// quarantine of a freshly written private key, a locked file) previously had the
// same effect as leaving the cluster.
func TestMesh_UnreadableKeypairDoesNotDemoteAMember(t *testing.T) {
	dir := t.TempDir()
	certPEM, keyPEM, _ := genLeaf(t, "uuid-self")
	writeIdentity(t, dir, certPEM, keyPEM)
	writeAdmission(t, dir, "cluster-abc", 1)

	m := Open(dir)
	if !m.Clustered() {
		t.Fatal("a populated dir must be clustered")
	}

	if err := os.Remove(filepath.Join(dir, "node.key")); err != nil {
		t.Fatal(err)
	}
	m.Refresh()
	if !m.Clustered() || m.NodeUUID() != "uuid-self" {
		t.Fatal("a live member must keep serving after a failed keypair read")
	}

	// Teardown, on the other hand, is authoritative: clearing the admission
	// drops membership even though the identity stays loaded in memory.
	writeAdmission(t, dir, "", 0)
	m.Refresh()
	if m.Clustered() {
		t.Fatal("a cleared admission must drop membership")
	}
}

// TestMesh_RotatedKeypairIsPickedUp: a rejoin can mint a new identity in place,
// so a keypair whose stamp moved must be re-parsed rather than served from the
// cached leaf.
func TestMesh_RotatedKeypairIsPickedUp(t *testing.T) {
	dir := t.TempDir()
	firstCert, firstKey, _ := genLeaf(t, "uuid-first")
	writeIdentity(t, dir, firstCert, firstKey)
	writeAdmission(t, dir, "cluster-abc", 1)

	m := Open(dir)
	if m.NodeUUID() != "uuid-first" {
		t.Fatalf("NodeUUID = %q, want uuid-first", m.NodeUUID())
	}

	secondCert, secondKey, _ := genLeaf(t, "uuid-second")
	writeIdentity(t, dir, secondCert, secondKey)
	m.Refresh()
	if m.NodeUUID() != "uuid-second" {
		t.Fatalf("NodeUUID = %q, want uuid-second after rotation", m.NodeUUID())
	}
	if !m.HasPin("uuid-second") {
		t.Fatal("self-trust must follow the rotated principal")
	}
	if m.HasPin("uuid-first") {
		t.Fatal("the retired principal must no longer be self-trusted")
	}
}

func TestPeerRecordIDUsesCachedValidityAndMatchesFormat(t *testing.T) {
	dir := t.TempDir()
	selfPEM, selfKey, selfDER := genLeaf(t, "uuid-self")
	peerPEM, _, _ := genLeaf(t, "uuid-peer")
	writeIdentity(t, dir, selfPEM, selfKey)
	writeAdmission(t, dir, "cluster-abc", 3)
	writePin(t, dir, "uuid-peer", string(peerPEM))

	// Backdate files past statTrustAge to exercise stat-fast-path Refresh too.
	past := time.Now().Add(-10 * time.Second)
	for _, p := range []string{
		filepath.Join(dir, "node.crt"),
		filepath.Join(dir, "admission.json"),
		filepath.Join(dir, "trusted", "uuid-peer.json"),
		filepath.Join(dir, "trusted"),
	} {
		_ = os.Chtimes(p, past, past)
	}

	m := Open(dir)
	m.Refresh()

	peerRaw, err := os.ReadFile(filepath.Join(dir, "trusted", "uuid-peer.json"))
	if err != nil {
		t.Fatal(err)
	}
	wantBinding := fmt.Sprintf("%x:%x:%s:%d", sha256.Sum256(selfDER), sha256.Sum256(peerRaw), "cluster-abc", 3)
	want := fmt.Sprintf("peer:%s:%x", "uuid-peer", sha256.Sum256([]byte(wantBinding)))

	if got := m.PeerRecordID("uuid-peer"); got != want {
		t.Fatalf("PeerRecordID = %q, want %q", got, want)
	}
	// Repeated lookup hits cache cleanly and stays identical.
	if got := m.PeerRecordID("uuid-peer"); got != want {
		t.Fatalf("cached PeerRecordID = %q, want %q", got, want)
	}
}

func TestMeshServerImmediateRefreshOnAuthMiss(t *testing.T) {
	selfDir := t.TempDir()
	peerDir := t.TempDir()

	selfPEM, selfKey, _ := genLeaf(t, "uuid-self")
	peerPEM, peerKey, _ := genLeaf(t, "uuid-peer")

	// Start self server while cluster dir is still empty.
	selfMesh := Open(selfDir)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := selfMesh.VerifyClientPin(r); !ok {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	srv.TLS = selfMesh.ServerTLSConfig()
	srv.StartTLS()
	defer srv.Close()

	writeIdentity(t, peerDir, peerPEM, peerKey)
	writeAdmission(t, peerDir, "cluster-abc", 1)
	writePin(t, peerDir, "uuid-self", string(selfPEM))
	peerMesh := Open(peerDir)

	// Populate self's cluster dir without calling selfMesh.Refresh(); the inbound
	// handshake + VerifyClientPin miss should refresh immediately.
	writeIdentity(t, selfDir, selfPEM, selfKey)
	writeAdmission(t, selfDir, "cluster-abc", 1)
	writePin(t, selfDir, "uuid-peer", string(peerPEM))

	cfg, ok := peerMesh.ClientTLSConfig("uuid-self")
	if !ok {
		t.Fatal("peer missing client TLS config")
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("request after join without prior Refresh failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}
