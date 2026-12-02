// Command agent-release is the release tooling of agent self-upgrade
// (feature 023). It is not shipped in any image.
//
//	agent-release keygen -out-private <file> -key-id <id>
//	agent-release sign   -key-env AGENT_RELEASE_SIGNING_KEY -key-id <id> -version <v> -dir dist/agent
//	agent-release verify -dir dist/agent [-version <v>] [-keyring <id>:<base64 public key>] [-require-msi]
//
// keygen writes a new Ed25519 seed (base64, 0600, never overwritten) and
// prints the keyring entry "<id>:<base64 public key>" to inject into builds
// (AGENT_RELEASE_PUBLIC_KEYS). sign writes agent-release.json and
// agent-release.json.sig over the eight agent artifacts in -dir with the
// seed read from the named environment variable — never from a flag value
// or a file; when the Windows MSI packages are in -dir it also writes
// agent-release-msi.json(.sig) over them (a separate manifest: agents
// released before MSI support refuse unknown platforms in the main one).
// verify checks a release directory against the compiled keyring (or
// -keyring): signature, manifest, version and every artifact's size and
// sha256, the MSI manifest too when present (-require-msi: it must be).
// Standard library only.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/go-tangra/go-tangra-inventory/v4/internal/agentrelease"
)

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

var envNameRE = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,63}$`)

// artifactPatterns maps each platform to the file name pattern of its build
// output (nfpm names deb/rpm packages after the version and architecture).
// pattern is a platform and the file name pattern of its build output.
type pattern struct {
	p    agentrelease.Platform
	glob string
}

var artifactPatterns = []pattern{
	{agentrelease.Platform{OS: "linux", Arch: "amd64", InstallType: "deb"}, "*_amd64.deb"},
	{agentrelease.Platform{OS: "linux", Arch: "arm64", InstallType: "deb"}, "*_arm64.deb"},
	{agentrelease.Platform{OS: "linux", Arch: "amd64", InstallType: "rpm"}, "*.x86_64.rpm"},
	{agentrelease.Platform{OS: "linux", Arch: "arm64", InstallType: "rpm"}, "*.aarch64.rpm"},
	{agentrelease.Platform{OS: "linux", Arch: "amd64", InstallType: "binary"}, "inventory-agent-linux-amd64"},
	{agentrelease.Platform{OS: "linux", Arch: "arm64", InstallType: "binary"}, "inventory-agent-linux-arm64"},
	{agentrelease.Platform{OS: "windows", Arch: "amd64", InstallType: "binary"}, "inventory-agent-windows-amd64.exe"},
	{agentrelease.Platform{OS: "windows", Arch: "arm64", InstallType: "binary"}, "inventory-agent-windows-arm64.exe"},
}

// msiPatterns are the Windows MSI packages (packaging/windows), described by
// the MSI manifest.
var msiPatterns = []pattern{
	{agentrelease.Platform{OS: "windows", Arch: "amd64", InstallType: "msi"}, "inventory-agent-windows-amd64.msi"},
	{agentrelease.Platform{OS: "windows", Arch: "arm64", InstallType: "msi"}, "inventory-agent-windows-arm64.msi"},
}

func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: agent-release keygen|sign|verify [flags]")
		return 2
	}
	var err error
	switch args[0] {
	case "keygen":
		err = keygen(args[1:], stdout)
	case "sign":
		err = sign(args[1:], getenv, stdout)
	case "verify":
		err = verify(args[1:], stdout)
	default:
		fmt.Fprintf(stderr, "agent-release: unknown command %q\n", args[0])
		return 2
	}
	if err != nil {
		fmt.Fprintln(stderr, "agent-release:", err)
		var ue usageError
		if errors.As(err, &ue) {
			return 2
		}
		return 1
	}
	return 0
}

type usageError struct{ error }

func parse(fs *flag.FlagSet, args []string) error {
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return usageError{err}
	}
	return nil
}

func keygen(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	out := fs.String("out-private", "", "file for the new private key seed (base64, mode 0600)")
	keyID := fs.String("key-id", "", "key id, ^[a-z0-9-]{1,32}$")
	if err := parse(fs, args); err != nil {
		return err
	}
	if *out == "" || !regexp.MustCompile(`^[a-z0-9-]{1,32}$`).MatchString(*keyID) {
		return usageError{errors.New("keygen needs -out-private <file> and -key-id <id>")}
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- operator-chosen output path
	if err != nil {
		return fmt.Errorf("keygen: %w", err)
	}
	if _, err := fmt.Fprintln(f, base64.StdEncoding.EncodeToString(priv.Seed())); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s:%s\n", *keyID, base64.StdEncoding.EncodeToString(pub))
	return nil
}

func sign(args []string, getenv func(string) string, stdout io.Writer) error {
	fs := flag.NewFlagSet("sign", flag.ContinueOnError)
	keyEnv := fs.String("key-env", "", "name of the environment variable holding the base64 private key seed")
	keyID := fs.String("key-id", "", "key id recorded in the manifest")
	version := fs.String("version", "", "release version")
	dir := fs.String("dir", "", "directory with the agent artifacts")
	if err := parse(fs, args); err != nil {
		return err
	}
	if *keyEnv == "" || *keyID == "" || *version == "" || *dir == "" {
		return usageError{errors.New("sign needs -key-env, -key-id, -version and -dir")}
	}
	if !envNameRE.MatchString(*keyEnv) {
		return errors.New("sign: -key-env takes an environment variable name, not a key")
	}
	secret := strings.TrimSpace(getenv(*keyEnv))
	if secret == "" {
		return fmt.Errorf("sign: %s is not set (the signing key exists only in the protected release environment)", *keyEnv)
	}
	seed, err := base64.StdEncoding.DecodeString(secret)
	if err != nil || len(seed) != ed25519.SeedSize {
		return fmt.Errorf("sign: %s does not hold a base64 Ed25519 seed", *keyEnv)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	created := time.Now().UTC().Truncate(time.Second)
	n, err := signManifest(*dir, *version, *keyID, created, priv, artifactPatterns, agentrelease.ManifestFile, agentrelease.SignatureFile)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "signed %s with key %s: %d artifacts\n", *version, *keyID, n)
	found := 0
	for _, ap := range msiPatterns {
		if m, _ := filepath.Glob(filepath.Join(*dir, ap.glob)); len(m) > 0 {
			found++
		}
	}
	switch {
	case found == 0:
		return nil
	case found != len(msiPatterns):
		return fmt.Errorf("sign: %d of %d MSI packages in %s (amd64 and arm64 are released together)", found, len(msiPatterns), *dir)
	}
	n, err = signManifest(*dir, *version, *keyID, created, priv, msiPatterns, agentrelease.MSIManifestFile, agentrelease.MSISignatureFile)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "signed %s MSI manifest with key %s: %d packages\n", *version, *keyID, n)
	return nil
}

// signManifest writes manifestName and its signature over the artifacts
// matching patterns (each exactly once) in dir.
func signManifest(dir, version, keyID string, created time.Time, priv ed25519.PrivateKey, patterns []pattern, manifestName, sigName string) (int, error) {
	m := agentrelease.Manifest{Schema: agentrelease.ManifestSchema, Version: version, KeyID: keyID, CreatedAt: created}
	for _, ap := range patterns {
		matches, _ := filepath.Glob(filepath.Join(dir, ap.glob))
		switch len(matches) {
		case 0:
			return 0, fmt.Errorf("sign: no artifact for %s (%s) in %s", ap.p, ap.glob, dir)
		case 1:
		default:
			return 0, fmt.Errorf("sign: ambiguous artifacts for %s: %v", ap.p, matches)
		}
		a, err := describe(matches[0], ap.p)
		if err != nil {
			return 0, err
		}
		m.Artifacts = append(m.Artifacts, a)
	}
	b := m.Encode()
	if _, err := agentrelease.ParseManifest(b); err != nil {
		return 0, fmt.Errorf("sign: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, manifestName), b, 0o644); err != nil { // #nosec G306 -- public release metadata
		return 0, err
	}
	sig := agentrelease.EncodeSignature(ed25519.Sign(priv, b)) + "\n"
	if err := os.WriteFile(filepath.Join(dir, sigName), []byte(sig), 0o644); err != nil { // #nosec G306 -- public signature
		return 0, err
	}
	return len(m.Artifacts), nil
}

// describe hashes one artifact file.
func describe(path string, p agentrelease.Platform) (agentrelease.Artifact, error) {
	f, err := os.Open(path) // #nosec G304 -- file found in the release directory
	if err != nil {
		return agentrelease.Artifact{}, err
	}
	defer f.Close()
	h := agentrelease.NewSHA256()
	n, err := io.Copy(h, f)
	if err != nil {
		return agentrelease.Artifact{}, err
	}
	return agentrelease.Artifact{OS: p.OS, Arch: p.Arch, InstallType: p.InstallType, File: filepath.Base(path), Size: n, SHA256: h.Hex()}, nil
}

func verify(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	dir := fs.String("dir", "", "release directory")
	version := fs.String("version", "", "expected version (optional)")
	keyringFlag := fs.String("keyring", "", "public keyring <id>:<base64> (default: the keyring compiled into this binary)")
	requireMSI := fs.Bool("require-msi", false, "fail when the release has no MSI manifest")
	if err := parse(fs, args); err != nil {
		return err
	}
	if *dir == "" {
		return usageError{errors.New("verify needs -dir")}
	}
	keys, err := agentrelease.Compiled()
	if *keyringFlag != "" {
		keys, err = agentrelease.ParseKeyring(*keyringFlag)
	}
	if err != nil {
		return err
	}
	m, err := verifyManifest(*dir, keys, *version, agentrelease.ManifestFile, agentrelease.SignatureFile)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "release %s verified (key %s, %d artifacts)\n", m.Version, m.KeyID, len(m.Artifacts))
	if _, err := os.Lstat(filepath.Join(*dir, agentrelease.MSIManifestFile)); err != nil {
		if *requireMSI {
			return fmt.Errorf("verify: %s: %w", agentrelease.MSIManifestFile, err)
		}
		return nil
	}
	mm, err := verifyManifest(*dir, keys, m.Version, agentrelease.MSIManifestFile, agentrelease.MSISignatureFile)
	if err != nil {
		return err
	}
	for _, a := range mm.Artifacts {
		if a.InstallType != agentrelease.InstallMSI {
			return fmt.Errorf("verify: %s lists a %s artifact", agentrelease.MSIManifestFile, a.InstallType)
		}
	}
	fmt.Fprintf(stdout, "MSI manifest of %s verified (key %s, %d packages)\n", mm.Version, mm.KeyID, len(mm.Artifacts))
	return nil
}

// verifyManifest checks one signed manifest of dir and its artifacts.
func verifyManifest(dir string, keys agentrelease.Keyring, version, manifestName, sigName string) (agentrelease.Manifest, error) {
	var none agentrelease.Manifest
	manifest, err := os.ReadFile(filepath.Join(dir, manifestName)) // #nosec G304 -- release directory
	if err != nil {
		return none, err
	}
	sigRaw, err := os.ReadFile(filepath.Join(dir, sigName)) // #nosec G304 -- release directory
	if err != nil {
		return none, err
	}
	sig, err := agentrelease.DecodeSignature(sigRaw)
	if err != nil {
		return none, err
	}
	m, err := agentrelease.ParseManifest(manifest)
	if err != nil {
		return none, err
	}
	if _, err := keys.Verify(manifest, sig, m.KeyID); err != nil {
		return none, err
	}
	if version != "" && m.Version != version {
		return none, fmt.Errorf("verify: %s version %s, want %s", manifestName, m.Version, version)
	}
	for _, a := range m.Artifacts {
		f, err := os.Open(filepath.Join(dir, a.File)) // #nosec G304 -- name validated by the manifest parser
		if err != nil {
			return none, err
		}
		v := agentrelease.NewArtifactVerifier(a)
		_, err = io.Copy(v, f)
		_ = f.Close()
		if err == nil {
			err = v.Finish()
		}
		if err != nil {
			return none, fmt.Errorf("verify: %s: %w", a.File, err)
		}
	}
	return m, nil
}
