//go:build e2e

package e2e

// Shared by the Linux (upgrade_test.go) and Windows (windows_test.go)
// suites: an in-process inventory ingest edge (memstore, gRPC over TLS)
// serving dev-signed agent releases, and the helpers that build, sign and
// tamper with them.

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-tangra/go-tangra-inventory/v4/internal/agentrelease"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/audit"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/enroll"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/events"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/hosts"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/ingest"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/memstore"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/registry"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/releases"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/sealed"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/snapshots"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/store"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/upgrades"
)

const (
	tenant = "0190f7c2-6a3e-7c1a-9b2e-2f6f9d1b4c55"
	keyID  = "e2e-dev"
	// gatewayDNS is the edge's name as seen from the Linux containers; the
	// Windows agent runs on the host and reaches it as localhost.
	gatewayDNS = "host.docker.internal"
	localDNS   = "localhost"
)

// Versions: N is installed by hand, N1 upgrades cleanly, NTampered is stored
// with a corrupted chunk, NBroken installs a binary that exits at start.
const (
	vN        = "4.4.0"
	vN1       = "4.4.1"
	vTampered = "4.4.2"
	vBroken   = "4.4.3"
)

type edge struct {
	mem   *memstore.Mem
	rel   *releases.Service
	upg   *upgrades.Service
	enr   *enroll.Service
	port  int
	ca    []byte
	priv  ed25519.PrivateKey
	pub   ed25519.PublicKey
	bdir  string
	build string
}

type memAuditor struct{ m *memstore.Mem }

func (a memAuditor) Record(ctx context.Context, ev audit.Event) error {
	row, err := audit.Row(ev, time.Now().UTC())
	if err != nil {
		return err
	}
	return a.m.AppendAudit(ctx, row)
}

// startEdge serves the ingest gRPC API on listenAddr ("0.0.0.0:0" for the
// containers, "127.0.0.1:0" on Windows).
func startEdge(t *testing.T, listenAddr string) *edge {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	e := &edge{mem: memstore.New(), priv: priv, pub: pub, bdir: t.TempDir(), build: t.TempDir()}
	keys := agentrelease.Keyring{keyID: pub}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	e.rel = releases.New(e.mem, keys, memAuditor{e.mem}, log, releases.Config{BundleDir: e.bdir, KeepVersions: 10, ChunkBytes: 1 << 20})
	env, _ := sealed.NewEnvelope(make([]byte, 32))
	e.enr = enroll.New(e.mem, env)
	reg := registry.NewMemory()
	e.upg = upgrades.New(e.mem, e.rel, reg, events.HubPublisher{}, upgrades.Config{RequestTTL: time.Hour, ProgressTimeout: 15 * time.Minute})
	srv := ingest.New(e.enr, snapshots.New(e.mem, hosts.New(e.mem), events.HubPublisher{}), reg, e.mem, 0, "e2e").WithUpgrades(e.upg, e.rel, 4, 5*time.Minute)
	caPEM, certFile, keyFile := tlsFiles(t)
	e.ca = caPEM
	loader, err := ingest.NewCertLoader(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	gs := ingest.NewGRPCServer(srv, loader.TransportOption())
	lis, err := net.Listen("tcp", listenAddr)
	if err != nil {
		t.Fatal(err)
	}
	e.port = lis.Addr().(*net.TCPAddr).Port
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	return e
}

func tlsFiles(t *testing.T) (caPEM []byte, certFile, keyFile string) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "e2e CA"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(3 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	ca, _ := x509.ParseCertificate(caDER)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: gatewayDNS}, NotBefore: time.Now().Add(-time.Minute),
		NotAfter: time.Now().Add(3 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{gatewayDNS, localDNS}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	keyDER, _ := x509.MarshalECPrivateKey(key)
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	_ = os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), certFile, keyFile
}

func (e *edge) request(t *testing.T, agentID, want string) store.AgentUpgrade {
	t.Helper()
	res, err := e.upg.Request(context.Background(), tenant, upgrades.Actor{Kind: upgrades.ActorUser, ID: "e2e"}, []string{agentID}, false)
	if err != nil || len(res.Created) != 1 || res.TargetVersion != want {
		t.Fatalf("request to %s = %+v, %v", want, res, err)
	}
	return res.Created[0]
}

// waitUpgrade waits for the upgrade to reach want; dump logs the agent side
// on failure.
func (e *edge) waitUpgrade(t *testing.T, dump func(), u store.AgentUpgrade, want string, limit time.Duration) store.AgentUpgrade {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		got, err := e.mem.GetAgentUpgrade(context.Background(), tenant, u.ID)
		if err == nil && got.State == want {
			return got
		}
		if err == nil && !got.Active() {
			dump()
			t.Fatalf("upgrade to %s ended %s (%s), want %s", u.TargetVersion, got.State, got.Reason, want)
		}
		if time.Now().After(deadline) {
			dump()
			t.Fatalf("upgrade to %s still %s (%s) after %s, want %s", u.TargetVersion, got.State, got.Reason, limit, want)
		}
		time.Sleep(time.Second)
	}
}

func (e *edge) waitAgent(t *testing.T, ok func(upgrades.FleetEntry) bool, limit time.Duration, what string) upgrades.FleetEntry {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		fleet, _, err := e.upg.Fleet(context.Background(), tenant, upgrades.FleetFilter{})
		if err == nil {
			for _, f := range fleet {
				if ok(f) {
					return f
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: not reached within %s (fleet %+v, err %v)", what, limit, fleet, err)
		}
		time.Sleep(time.Second)
	}
}

func findRepoRoot(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(strings.TrimSpace(string(out)))
}

// buildAgentFor builds an agent of version v for goos/goarch into out; it
// trusts the e2e release key.
func (e *edge) buildAgentFor(t *testing.T, root, v, goos, goarch, out string) {
	t.Helper()
	keys := keyID + ":" + base64.StdEncoding.EncodeToString(e.pub)
	cmd := exec.Command("go", "build", "-trimpath", "-o", out, "-ldflags",
		"-s -w -X main.version="+v+" -X github.com/go-tangra/go-tangra-inventory/v4/internal/agentrelease.productionKeys="+keys, "./cmd/inventory-agent")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build agent %s for %s/%s: %v\n%s", v, goos, goarch, err, b)
	}
}

// relFile is one artifact of a release: its platform, published file name
// and the local file it is copied from.
type relFile struct {
	OS, Arch, InstallType, File, Src string
}

// bundleFiles writes the dev-signed release directory of version v: the
// MSI packages in agent-release-msi.json, everything else in the main
// manifest (as cmd/agent-release signs a release).
func (e *edge) bundleFiles(t *testing.T, v string, files []relFile) {
	t.Helper()
	d := filepath.Join(e.bdir, v)
	_ = os.MkdirAll(d, 0o755)
	m := agentrelease.Manifest{Schema: 1, Version: v, CreatedAt: time.Now().UTC().Truncate(time.Second), KeyID: keyID}
	msi := m
	for _, f := range files {
		data, err := os.ReadFile(f.Src)
		if err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(d, f.File), data, 0o644)
		sum := sha256.Sum256(data)
		a := agentrelease.Artifact{OS: f.OS, Arch: f.Arch, InstallType: f.InstallType, File: f.File, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
		if f.InstallType == agentrelease.InstallMSI {
			msi.Artifacts = append(msi.Artifacts, a)
		} else {
			m.Artifacts = append(m.Artifacts, a)
		}
	}
	e.writeSigned(d, m, agentrelease.ManifestFile, agentrelease.SignatureFile)
	if len(msi.Artifacts) > 0 {
		e.writeSigned(d, msi, agentrelease.MSIManifestFile, agentrelease.MSISignatureFile)
	}
}

func (e *edge) writeSigned(dir string, m agentrelease.Manifest, manifestName, sigName string) {
	b := m.Encode()
	_ = os.WriteFile(filepath.Join(dir, manifestName), b, 0o644)
	_ = os.WriteFile(filepath.Join(dir, sigName), []byte(agentrelease.EncodeSignature(ed25519.Sign(e.priv, b))), 0o644)
}

// corrupt damages the first stored chunk of v's artifact of installType.
func (e *edge) corrupt(t *testing.T, v, installType string) {
	t.Helper()
	rel, err := e.mem.GetAgentRelease(context.Background(), v)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range rel.Artifacts {
		if a.InstallType == installType {
			e.mem.CorruptArtifactChunk(a, 0)
			return
		}
	}
	t.Fatalf("no %s artifact in %s", installType, v)
}

// forget removes a release from the bundle and the store (if present).
func (e *edge) forget(v string) {
	_ = os.RemoveAll(filepath.Join(e.bdir, v))
	_ = e.mem.DeleteAgentRelease(context.Background(), v)
	e.rel.SeedBundles(context.Background())
}
