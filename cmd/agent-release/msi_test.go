package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-tangra/go-tangra-inventory/v4/internal/agentrelease"
)

// TestSignMSIManifest: with the MSI packages in the directory, sign writes
// the separate MSI manifest; the main manifest keeps the eight artifacts
// older agents can parse.
func TestSignMSIManifest(t *testing.T) {
	tmp := t.TempDir()
	priv := filepath.Join(tmp, "k")
	code, out, _ := runCLI(nil, "keygen", "-out-private", priv, "-key-id", "k")
	if code != 0 {
		t.Fatal("keygen")
	}
	keyring := strings.TrimSpace(out)
	seed, _ := os.ReadFile(priv)
	env := map[string]string{"K": strings.TrimSpace(string(seed))}
	sign := func(dir string) (int, string) {
		code, _, errOut := runCLI(env, "sign", "-key-env", "K", "-key-id", "k", "-version", "4.5.0", "-dir", dir)
		return code, errOut
	}

	// Without MSI packages: no MSI manifest; -require-msi fails.
	dir := releaseDir(t)
	if code, errOut := sign(dir); code != 0 {
		t.Fatalf("sign = %s", errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, agentrelease.MSIManifestFile)); err == nil {
		t.Fatal("MSI manifest without MSI packages")
	}
	if code, _, _ := runCLI(nil, "verify", "-dir", dir, "-keyring", keyring, "-require-msi"); code == 0 {
		t.Fatal("-require-msi accepted a release without MSI packages")
	}

	// Both MSIs: a second manifest with exactly them.
	for _, a := range []string{"amd64", "arm64"} {
		_ = os.WriteFile(filepath.Join(dir, "inventory-agent-windows-"+a+".msi"), []byte("msi "+a), 0o644)
	}
	if code, errOut := sign(dir); code != 0 {
		t.Fatalf("sign = %s", errOut)
	}
	main, _ := os.ReadFile(filepath.Join(dir, agentrelease.ManifestFile))
	if m, err := agentrelease.ParseManifest(main); err != nil || len(m.Artifacts) != 8 || strings.Contains(string(main), "msi") {
		t.Fatalf("main manifest = %v %s", err, main)
	}
	b, _ := os.ReadFile(filepath.Join(dir, agentrelease.MSIManifestFile))
	m, err := agentrelease.ParseManifest(b)
	if err != nil || m.Version != "4.5.0" || len(m.Artifacts) != 2 {
		t.Fatalf("msi manifest = %+v %v", m, err)
	}
	if a, err := m.Artifact(agentrelease.Platform{OS: "windows", Arch: "arm64", InstallType: "msi"}); err != nil || a.File != "inventory-agent-windows-arm64.msi" {
		t.Fatalf("arm64 msi = %+v %v", a, err)
	}
	if code, out, errOut := runCLI(nil, "verify", "-dir", dir, "-keyring", keyring, "-require-msi"); code != 0 || !strings.Contains(out, "MSI manifest") {
		t.Fatalf("verify = %d %s %s", code, out, errOut)
	}
	// A changed MSI fails verification.
	_ = os.WriteFile(filepath.Join(dir, "inventory-agent-windows-amd64.msi"), []byte("msi AMD64"), 0o644)
	if code, _, _ := runCLI(nil, "verify", "-dir", dir, "-keyring", keyring); code == 0 {
		t.Fatal("verify accepted a modified MSI")
	}

	// One of the two: refused.
	dir = releaseDir(t)
	_ = os.WriteFile(filepath.Join(dir, "inventory-agent-windows-amd64.msi"), []byte("msi"), 0o644)
	if code, errOut := sign(dir); code == 0 || !strings.Contains(errOut, "1 of 2 MSI packages") {
		t.Fatalf("one MSI = %d %s", code, errOut)
	}
}
