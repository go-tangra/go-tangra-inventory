package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-tangra/go-tangra-inventory/v4/internal/config"
)

type msiEnv struct {
	dir         string
	starts      int
	startFn     func() error
	recoveryErr error
}

func newMSIEnv(t *testing.T) *msiEnv {
	t.Helper()
	return &msiEnv{dir: filepath.Join(t.TempDir(), "go-tangra", "inventory-agent")}
}

func (e *msiEnv) run(t *testing.T, args ...string) (int, string) {
	t.Helper()
	var out strings.Builder
	deps := msiDeps{
		mkdirPrivate: func(dir string) error { return os.MkdirAll(dir, 0o700) },
		startService: func() error {
			e.starts++
			if e.startFn != nil {
				return e.startFn()
			}
			return nil
		},
		recovery: func() error { return e.recoveryErr },
		now:      func() time.Time { return time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC) },
	}
	code := runMSIConfigure(append([]string{"-dir", e.dir}, args...), &out, deps)
	return code, out.String()
}

func (e *msiEnv) config(t *testing.T) config.AgentConfig {
	t.Helper()
	cfg, err := config.LoadAgent(filepath.Join(e.dir, msiConfigName))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func (e *msiEnv) read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func testCAPEM(t *testing.T) []byte {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// TestMSIConfigureNoProperties: an install without properties succeeds,
// writes the default agent.yaml and leaves the service stopped.
func TestMSIConfigureNoProperties(t *testing.T) {
	e := newMSIEnv(t)
	code, out := e.run(t)
	if code != exitOK || !strings.Contains(out, "not started: no ingest endpoint") || e.starts != 0 {
		t.Fatalf("exit %d starts %d: %s", code, e.starts, out)
	}
	cfg := e.config(t)
	if cfg.IngestEndpoint != "" || cfg.CredentialFile != filepath.Join(e.dir, "credential") || cfg.StateFile != filepath.Join(e.dir, "state.json") ||
		cfg.TokenFile != filepath.Join(e.dir, msiTokenName) || !cfg.Upgrade.Enabled {
		t.Fatalf("default config = %+v", cfg)
	}
	if !strings.Contains(e.read(t, msiLogName), "not started") {
		t.Fatal("outcome not logged")
	}
}

// TestMSIConfigureToken: INGEST + ENROLLMENT_TOKEN + CA_PEM_BASE64 (what a
// transform carries) configure and start the agent; the secret is written
// to a 0600 file and never to the log or the output. An upgrade (no
// properties) keeps everything and starts the service again.
func TestMSIConfigureToken(t *testing.T) {
	e := newMSIEnv(t)
	ca := testCAPEM(t)
	code, out := e.run(t, "-ingest", " portal.example.org:9977 ", "-token", "tok-secret-1", "-ca-pem", base64.StdEncoding.EncodeToString(ca), "-server-name", "portal.example.org")
	if code != exitOK || e.starts != 1 || !strings.Contains(out, "service started") {
		t.Fatalf("exit %d starts %d: %s", code, e.starts, out)
	}
	cfg := e.config(t)
	if cfg.IngestEndpoint != "portal.example.org:9977" || cfg.CAFile != filepath.Join(e.dir, msiCAName) || cfg.ServerName != "portal.example.org" {
		t.Fatalf("config = %+v", cfg)
	}
	if got := e.read(t, msiTokenName); got != "tok-secret-1\n" {
		t.Fatalf("token file = %q", got)
	}
	if st, _ := os.Stat(filepath.Join(e.dir, msiTokenName)); st.Mode().Perm() != 0o600 {
		t.Fatalf("token mode %o", st.Mode().Perm())
	}
	if e.read(t, msiCAName) != string(ca) {
		t.Fatal("ca.pem")
	}
	if strings.Contains(out, "tok-secret-1") || strings.Contains(e.read(t, msiLogName), "tok-secret-1") {
		t.Fatal("secret logged")
	}

	// Operator edits survive; an upgrade passes no properties.
	raw := strings.Replace(e.read(t, msiConfigName), "interval_seconds: 3600", "interval_seconds: 600", 1)
	if err := os.WriteFile(filepath.Join(e.dir, msiConfigName), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := e.run(t, "-ingest", "", "-token", ""); code != exitOK || e.starts != 2 {
		t.Fatalf("upgrade run: %d %s", code, out)
	}
	if cfg := e.config(t); cfg.IntervalSeconds != 600 || cfg.IngestEndpoint != "portal.example.org:9977" {
		t.Fatalf("config after upgrade = %+v", cfg)
	}
}

func TestMSIConfigureAutoEnrollAndCAFile(t *testing.T) {
	e := newMSIEnv(t)
	caFile := filepath.Join(t.TempDir(), "corp-ca.pem")
	_ = os.WriteFile(caFile, testCAPEM(t), 0o644)
	code, out := e.run(t, "-ingest", "portal.example.org:9977", "-key-id", testKeyID, "-key", "aks_secret", "-ca-file", caFile)
	if code != exitOK || e.starts != 1 {
		t.Fatalf("exit %d: %s", code, out)
	}
	cfg := e.config(t)
	if cfg.AutoEnroll.KeyID != testKeyID || cfg.AutoEnroll.KeyFile != filepath.Join(e.dir, msiKeyName) || cfg.CAFile != filepath.Join(e.dir, msiCAName) {
		t.Fatalf("config = %+v", cfg)
	}
	if e.read(t, msiKeyName) != "aks_secret\n" {
		t.Fatal("key file")
	}
}

func TestMSIConfigureRefusals(t *testing.T) {
	cases := map[string][]string{
		"bad ingest":        {"-ingest", "no-port"},
		"key without id":    {"-ingest", "h:1", "-key", "aks_x"},
		"bad key":           {"-ingest", "h:1", "-key-id", testKeyID, "-key", "secret"},
		"bad key id":        {"-ingest", "h:1", "-key-id", "ak_short", "-key", "aks_x"},
		"token with spaces": {"-ingest", "h:1", "-token", "a b"},
		"ca not base64":     {"-ingest", "h:1", "-ca-pem", "%%%"},
		"ca not pem":        {"-ingest", "h:1", "-ca-pem", base64.StdEncoding.EncodeToString([]byte("hello"))},
		"ca file missing":   {"-ingest", "h:1", "-ca-file", "/nonexistent/ca.pem"},
		"ca twice":          {"-ingest", "h:1", "-ca-file", "x", "-ca-pem", "eA=="},
		"argument":          {"extra"},
		"flag":              {"-nope"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			e := newMSIEnv(t)
			if code, out := e.run(t, args...); code != exitError || e.starts != 0 {
				t.Fatalf("exit %d starts %d: %s", code, e.starts, out)
			}
			if _, err := os.Stat(filepath.Join(e.dir, msiTokenName)); err == nil {
				t.Fatal("token written although refused")
			}
		})
	}
	// Ingest without a way to enroll: configured, not started.
	e := newMSIEnv(t)
	if code, out := e.run(t, "-ingest", "h:1"); code != exitOK || e.starts != 0 || !strings.Contains(out, "no credential") {
		t.Fatalf("exit %d: %s", code, out)
	}
	// Recovery actions are best effort.
	e = newMSIEnv(t)
	e.recoveryErr = errors.New("no SCM")
	if code, out := e.run(t, "-ingest", "h:1", "-token", "t"); code != exitOK || !strings.Contains(out, "recovery actions not set: no SCM") {
		t.Fatalf("exit %d: %s", code, out)
	}
	// A start failure fails the install.
	e = newMSIEnv(t)
	e.startFn = func() error { return errors.New("access denied") }
	if code, out := e.run(t, "-ingest", "h:1", "-token", "t"); code != exitError || !strings.Contains(out, "access denied") {
		t.Fatalf("exit %d: %s", code, out)
	}
	// A broken agent.yaml is reported, not replaced.
	e = newMSIEnv(t)
	_ = os.MkdirAll(e.dir, 0o700)
	_ = os.WriteFile(filepath.Join(e.dir, msiConfigName), []byte("- a list\n"), 0o600)
	if code, _ := e.run(t, "-ingest", "h:1"); code != exitError || e.read(t, msiConfigName) != "- a list\n" {
		t.Fatal("broken config replaced")
	}
}

func TestMSIConfigurePurge(t *testing.T) {
	e := newMSIEnv(t)
	if code, _ := e.run(t, "-ingest", "h:1", "-token", "t"); code != exitOK {
		t.Fatal("configure")
	}
	if code, out := e.run(t, "-purge"); code != exitOK {
		t.Fatalf("purge: %s", out)
	}
	if _, err := os.Stat(filepath.Dir(e.dir)); !os.IsNotExist(err) {
		t.Fatalf("data directory left: %v", err)
	}
	other := filepath.Join(t.TempDir(), "important")
	_ = os.MkdirAll(other, 0o700)
	var out strings.Builder
	if code := runMSIConfigure([]string{"-dir", other, "-purge"}, &out, msiDeps{}); code != exitError || !strings.Contains(out.String(), "refusing") {
		t.Fatalf("purge of another directory: %d %s", code, out.String())
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("other directory removed")
	}
}

func TestMSIDataDir(t *testing.T) {
	t.Setenv("ProgramData", "/pd")
	if got := msiDataDir(); got != filepath.Join("/pd", "go-tangra", "inventory-agent") {
		t.Fatal(got)
	}
	t.Setenv("ProgramData", "")
	if got := msiDataDir(); !strings.HasSuffix(got, filepath.Join("go-tangra", "inventory-agent")) {
		t.Fatal(got)
	}
	if yamlPath(`C:\it's`) != `'C:\it''s'` {
		t.Fatal(yamlPath(`C:\it's`))
	}
}
