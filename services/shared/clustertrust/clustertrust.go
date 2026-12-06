// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package clustertrust is the read side of the cluster mTLS trust fabric that
// nvpair-cluster-manager owns and persists. A non-cluster-manager service (e.g.
// nvpair-errors) points it at the same cluster config directory to load this
// node's mTLS leaf and the set of pinned peer certificates, and to build the
// pin-based TLS configs used to authenticate inter-node HTTP.
//
// The trust decision is identical to nvpair-cluster-manager's mtls.go: a server
// requires any client cert and accepts it only if its certificate DER matches a
// pinned peer byte-for-byte; a client presents this node's leaf and pins the
// peer's exact server cert DER. Because only paired cluster members hold a
// mutual pin, "can complete the handshake" is exactly "is a trusted member of
// my cluster" — so gating inter-node traffic on mTLS makes a separate
// cluster-membership check unnecessary.
//
// This package only ever reads the cluster dir; minting identities and writing
// pins stays in nvpair-cluster-manager.
package clustertrust

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// nodeURISANPrefix is the URI SAN scheme nvpair-cluster-manager embeds in every
// leaf, carrying the node UUID as a stable cryptographic principal. Kept in
// sync with nvpair-cluster-manager/identity.go.
const nodeURISANPrefix = "urn:nvpair:node:"

// Identity is this node's mTLS leaf loaded from the cluster dir. Read-only:
// minting lives in nvpair-cluster-manager.
type Identity struct {
	NodeUUID   string
	Cert       tls.Certificate
	notBefore  time.Time
	notAfter   time.Time
	leafSHA256 [32]byte
}

// LoadIdentity reads node.crt + node.key from clusterDir and returns the leaf
// plus its UUID. It does not mint: a missing keypair is an error (the caller
// runs unclustered / plain-HTTP in that case).
func LoadIdentity(clusterDir string) (*Identity, error) {
	certPEM, err := os.ReadFile(filepath.Join(clusterDir, "node.crt"))
	if err != nil {
		return nil, fmt.Errorf("read node.crt: %w", err)
	}
	keyPEM, err := os.ReadFile(filepath.Join(clusterDir, "node.key"))
	if err != nil {
		return nil, fmt.Errorf("read node.key: %w", err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("parse node keypair: %w", err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("parse node leaf: %w", err)
	}
	return &Identity{
		NodeUUID:   UUIDFromCert(leaf),
		Cert:       cert,
		notBefore:  leaf.NotBefore,
		notAfter:   leaf.NotAfter,
		leafSHA256: sha256.Sum256(cert.Certificate[0]),
	}, nil
}

type pinMeta struct {
	notBefore time.Time
	notAfter  time.Time
	rawSHA256 [32]byte
}

// Trust is a reloadable, read-only view of clusterDir/trusted/*.json: the set of
// pinned peer certificate DERs keyed by peer UUID. nvpair-cluster-manager writes
// these on pairing; consumers Reload() to pick up newly-paired (or removed)
// peers without a restart.
type Trust struct {
	dir  string
	mu   sync.RWMutex
	ders map[string][]byte
	raw  map[string][]byte
	meta map[string]pinMeta
	gen  uint64

	reloadMu   sync.Mutex
	dirChecked bool
	dirStamp   fileStamp
	fileStamps map[string]fileStamp
	now        func() time.Time
}

func (t *Trust) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

// newTrust opens clusterDir/trusted. The pins are read by the owning Mesh's
// first Refresh, not here, so there is one place that decides when the cluster
// dir is read.
func newTrust(clusterDir string) *Trust {
	return &Trust{
		dir:  filepath.Join(clusterDir, "trusted"),
		ders: map[string][]byte{},
		raw:  map[string][]byte{},
		meta: map[string]pinMeta{},
	}
}

// Reload re-reads the trusted/ directory, replacing the in-memory pin set.
//
// A missing dir yields an empty set: that is the durable, authoritative
// statement that this node trusts no peer (an unclustered node, or one whose
// cluster was torn down). A dir that exists but cannot be READ yields no new
// information, so the previous set is kept rather than being replaced with an
// empty one — the same distinction Mesh.Refresh already draws for the identity,
// and for the same reason: a transient I/O error (an antivirus lock on a
// freshly written pin, a descriptor exhaustion) must not momentarily untrust
// every peer in the cluster. Callers act on this set on a short poll, so a
// single bad read would otherwise drop every peer out of routing and out of the
// directory's trust annotation for a tick, then restore them on the next.
//
// Teardown is unaffected: a successful read that no longer lists a pin removes
// it immediately, which is how a removal is meant to propagate.
func (t *Trust) Reload() {
	t.reload()
}

func (t *Trust) reload() bool {
	t.reloadMu.Lock()
	defer t.reloadMu.Unlock()

	now := t.clock()
	curDir, statErr := statFile(t.dir)
	if statErr != nil {
		return false
	}
	if !curDir.exists {
		if t.dirChecked && !t.dirStamp.exists {
			return false
		}
		t.mu.Lock()
		changed := len(t.ders) > 0 || len(t.raw) > 0
		if changed {
			t.ders = map[string][]byte{}
			t.raw = map[string][]byte{}
			t.meta = map[string]pinMeta{}
			t.gen++
		}
		t.mu.Unlock()
		t.fileStamps = nil
		t.dirStamp = fileStamp{}
		t.dirChecked = true
		return changed
	}

	if t.dirChecked && t.dirStamp.stableMatch(curDir, now) && t.allPinStampsMatch(now) {
		return false
	}

	entries, err := os.ReadDir(t.dir)
	if err != nil && !os.IsNotExist(err) {
		return false
	}
	// A missing dir leaves entries nil, so the loop below is a no-op and the
	// empty set is published — the authoritative "no peers trusted".
	ders := make(map[string][]byte, len(entries))
	raw := make(map[string][]byte, len(entries))
	meta := make(map[string]pinMeta, len(entries))
	nextStamps := make(map[string]fileStamp, len(entries))
	allClean := true
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".tmp") {
			continue
		}
		fileUUID := strings.TrimSuffix(name, ".json")
		pinPath := filepath.Join(t.dir, name)
		curFile, fileStatErr := statFile(pinPath)

		t.mu.RLock()
		prevDER, hadDER := t.ders[fileUUID]
		prevRaw, hadRaw := t.raw[fileUUID]
		prevMeta, hadMeta := t.meta[fileUUID]
		t.mu.RUnlock()

		if fileStatErr == nil && hadDER && hadRaw && hadMeta {
			if prevStamp, ok := t.fileStamps[fileUUID]; ok && prevStamp.stableMatch(curFile, now) {
				ders[fileUUID] = prevDER
				raw[fileUUID] = prevRaw
				meta[fileUUID] = prevMeta
				nextStamps[fileUUID] = curFile
				continue
			}
		}

		data, err := os.ReadFile(pinPath)
		if err != nil {
			allClean = false
			// The pin is listed but momentarily unreadable. Carry the value we
			// already hold for the same reason the whole set is kept when the
			// dir won't read: the file's presence says the peer is still
			// trusted, so failing to open it is missing information rather than
			// a revocation. A pin we have never read stays absent.
			if hadDER {
				ders[fileUUID] = prevDER
				raw[fileUUID] = prevRaw
				meta[fileUUID] = prevMeta
			}
			continue
		}
		if hadRaw && hadDER && hadMeta && bytes.Equal(data, prevRaw) {
			ders[fileUUID] = prevDER
			raw[fileUUID] = prevRaw
			meta[fileUUID] = prevMeta
			if fileStatErr == nil && curFile.isSettled(now) {
				nextStamps[fileUUID] = curFile
			} else {
				allClean = false
			}
			continue
		}
		var pin struct {
			NodeUUID string `json:"nodeUuid"`
			CertPem  string `json:"certPem"`
		}
		// A pin that reads but does not parse or does not validate is dropped,
		// not carried: that is a content problem, and honoring a certificate we
		// can no longer verify the provenance of is the one failure this store
		// exists to prevent.
		if err := json.Unmarshal(data, &pin); err != nil {
			allClean = false
			continue
		}
		der, notBefore, notAfter, err := pinInfo(pin.NodeUUID, pin.CertPem, fileUUID)
		if err != nil {
			allClean = false
			continue
		}
		ders[fileUUID] = der
		raw[fileUUID] = data
		meta[fileUUID] = pinMeta{
			notBefore: notBefore,
			notAfter:  notAfter,
			rawSHA256: sha256.Sum256(data),
		}
		if fileStatErr == nil && curFile.isSettled(now) {
			nextStamps[fileUUID] = curFile
		} else {
			allClean = false
		}
	}

	t.mu.Lock()
	changed := !maps.EqualFunc(t.raw, raw, bytes.Equal) || !maps.EqualFunc(t.ders, ders, bytes.Equal)
	t.ders = ders
	t.raw = raw
	t.meta = meta
	if changed {
		t.gen++
	}
	t.mu.Unlock()

	t.fileStamps = nextStamps
	t.dirStamp = curDir
	t.dirChecked = allClean && curDir.isSettled(now)
	return changed
}

func (t *Trust) allPinStampsMatch(now time.Time) bool {
	for fileUUID, prevStamp := range t.fileStamps {
		curFile, err := statFile(filepath.Join(t.dir, fileUUID+".json"))
		if err != nil || !prevStamp.stableMatch(curFile, now) {
			return false
		}
	}
	return true
}

func (t *Trust) generation() uint64 {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.gen
}

// pinDER validates that a pin file's inner nodeUuid, filename, and embedded
// certificate principal all agree (so a renamed/tampered file can't masquerade
// as another UUID) and returns the certificate DER. Mirrors
// nvpair-cluster-manager/truststore.go validatePin.
func pinDER(innerUUID, certPem, fileUUID string) ([]byte, error) {
	der, _, _, err := pinInfo(innerUUID, certPem, fileUUID)
	return der, err
}

func pinInfo(innerUUID, certPem, fileUUID string) ([]byte, time.Time, time.Time, error) {
	if innerUUID != fileUUID {
		return nil, time.Time{}, time.Time{}, fmt.Errorf("inner nodeUuid %q != filename %q", innerUUID, fileUUID)
	}
	block, _ := pem.Decode([]byte(certPem))
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, time.Time{}, time.Time{}, fmt.Errorf("no CERTIFICATE block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, time.Time{}, time.Time{}, fmt.Errorf("parse cert: %w", err)
	}
	if got := UUIDFromCert(cert); got != fileUUID {
		return nil, time.Time{}, time.Time{}, fmt.Errorf("cert principal %q != filename %q", got, fileUUID)
	}
	return block.Bytes, cert.NotBefore, cert.NotAfter, nil
}

// MatchDER reports whether der byte-for-byte matches the pinned cert for uuid.
func (t *Trust) MatchDER(uuid string, der []byte) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	pinned, ok := t.ders[uuid]
	return ok && bytes.Equal(pinned, der)
}

// DER returns a copy of the pinned cert DER for uuid, used to pin a peer's
// server cert on an outbound call.
func (t *Trust) DER(uuid string) ([]byte, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	der, ok := t.ders[uuid]
	if !ok {
		return nil, false
	}
	cp := make([]byte, len(der))
	copy(cp, der)
	return cp, true
}

// Count returns the number of currently-pinned peers.
func (t *Trust) Count() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.ders)
}

// ServerTLSConfig builds the inbound mTLS config from a node's leaf: present it
// and require a client cert at the TLS layer (RequireAnyClientCert). The
// byte-for-byte pin match is enforced per-request by VerifyClientPin, so a
// non-pinned client gets a real HTTP 403 rather than an opaque handshake
// failure. Takes the leaf directly so every holder of a cluster identity —
// nvpair-cluster-manager included — shares this one builder.
func ServerTLSConfig(leaf tls.Certificate) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{leaf},
		ClientAuth:   tls.RequireAnyClientCert,
		MinVersion:   tls.VersionTLS12,
	}
}

// VerifyClientPin reads the authenticated client cert from r, extracts its
// claimed UUID, and accepts it only when match reports that cert's DER is pinned
// for that UUID byte-for-byte. match is the caller's trust store — both
// clustertrust.Trust.MatchDER and nvpair-cluster-manager's TrustStore.MatchDER
// satisfy it — so the gate decision lives in one place. Returns ("", false) for
// a missing/unpinned client; the caller answers 403.
func VerifyClientPin(r *http.Request, match func(uuid string, der []byte) bool) (string, bool) {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return "", false
	}
	cert := r.TLS.PeerCertificates[0]
	uuid := UUIDFromCert(cert)
	if uuid == "" || !match(uuid, cert.Raw) {
		return "", false
	}
	return uuid, true
}

// ClientTLSConfig builds the outbound mTLS config: present this node's leaf and
// pin the peer's server cert to pinnedPeerDER byte-for-byte (the CA chain is
// irrelevant). The caller resolves the peer's pinned DER first — an unpinned
// peer is not a trusted member and must not be contacted, so that lookup is the
// cluster gate. Takes primitives so nvpair-cluster-manager shares this builder.
func ClientTLSConfig(leaf tls.Certificate, pinnedPeerDER []byte) *tls.Config {
	return &tls.Config{
		Certificates:       []tls.Certificate{leaf},
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, // CA chain is irrelevant; we pin the exact DER below
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 || !bytes.Equal(rawCerts[0], pinnedPeerDER) {
				return fmt.Errorf("server cert not pinned")
			}
			return nil
		},
	}
}

// UUIDFromCert extracts the node UUID from a certificate's URI SAN
// (urn:nvpair:node:<uuid>, preferred) or its subject CN. Mirrors
// nvpair-cluster-manager/identity.go uuidFromCert.
func UUIDFromCert(cert *x509.Certificate) string {
	for _, u := range cert.URIs {
		if u == nil {
			continue
		}
		if s := u.String(); strings.HasPrefix(s, nodeURISANPrefix) {
			return s[len(nodeURISANPrefix):]
		}
	}
	return cert.Subject.CommonName
}
