package main

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/go-tangra/go-tangra-inventory/v4/internal/config"
)

// The data directory of an MSI install (packaging/windows): agent.yaml, the
// enrollment token or auto-enrollment key, the CA, the credential, the state
// and the upgrade staging directory. The MSI never owns these files, so an
// upgrade never replaces them and an uninstall leaves them (PURGE=1 removes
// them).
const (
	msiConfigName = "agent.yaml"
	msiTokenName  = "enrollment.token"
	msiKeyName    = "auto-enroll.key"
	msiCAName     = "ca.pem"
	msiLogName    = "msi-configure.log"
)

// msiDataDir is %ProgramData%\go-tangra\inventory-agent.
func msiDataDir() string {
	base := os.Getenv("ProgramData")
	if base == "" {
		base = `C:\ProgramData`
	}
	return filepath.Join(base, "go-tangra", "inventory-agent")
}

// msiDeps are the environment of msi-configure (tests replace them).
type msiDeps struct {
	mkdirPrivate func(dir string) error // directory readable by SYSTEM and Administrators only
	startService func() error           // start the agent service (no-op when running)
	recovery     func() error           // restart the service after a crash (as -service install does)
	now          func() time.Time
}

// msiSettings are the MSI public properties handed to msi-configure.
type msiSettings struct {
	ingest, token, keyID, key, caFile, caPEM, serverName string
}

// runMSIConfigure is `inventory-agent msi-configure`, run by the MSI as
// SYSTEM after it installed the files and the service (deferred custom
// action, its command line hidden from the MSI log). It creates the data
// directory (SYSTEM/Administrators only) and a default agent.yaml when
// missing, stores the given token, auto-enrollment key and CA as files,
// writes the given settings into agent.yaml (other settings are kept: an
// upgrade passes none) and starts the service when the agent can run: an
// ingest endpoint and a credential, token or auto-enrollment key. Without
// them the install succeeds and the service stays stopped until configured.
// An invalid setting fails the install. -purge (uninstall with PURGE=1)
// removes the data directory. Secrets are never logged; the outcome is
// logged to msi-configure.log in the data directory.
func runMSIConfigure(args []string, out io.Writer, deps msiDeps) int {
	fs := flag.NewFlagSet("msi-configure", flag.ContinueOnError)
	fs.SetOutput(out)
	dir := fs.String("dir", msiDataDir(), "data directory")
	var s msiSettings
	fs.StringVar(&s.ingest, "ingest", "", "ingest endpoint host:port (INGEST)")
	fs.StringVar(&s.token, "token", "", "enrollment token secret (ENROLLMENT_TOKEN)")
	fs.StringVar(&s.keyID, "key-id", "", "auto-enrollment key id ak_… (AUTO_ENROLL_KEY_ID)")
	fs.StringVar(&s.key, "key", "", "auto-enrollment key secret aks_… (AUTO_ENROLL_KEY)")
	fs.StringVar(&s.caFile, "ca-file", "", "PEM CA bundle on this host to copy (CA_FILE)")
	fs.StringVar(&s.caPEM, "ca-pem", "", "base64 of a PEM CA bundle (CA_PEM_BASE64)")
	fs.StringVar(&s.serverName, "server-name", "", "name to verify in the ingest certificate (SERVER_NAME)")
	purge := fs.Bool("purge", false, "remove the data directory (uninstall with PURGE=1)")
	if err := fs.Parse(args); err != nil {
		return exitError
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(out, "error: msi-configure: unexpected argument %q\n", fs.Arg(0))
		return exitError
	}
	if *purge {
		if err := purgeDataDir(*dir); err != nil {
			fmt.Fprintf(out, "error: msi-configure: purge: %v\n", err)
			return exitError
		}
		fmt.Fprintf(out, "msi-configure: removed %s\n", *dir)
		return exitOK
	}
	msg, err := msiConfigure(*dir, s, deps)
	logMSI(*dir, deps.now(), msg, err)
	if err != nil {
		fmt.Fprintf(out, "error: msi-configure: %v\n", err)
		return exitError
	}
	fmt.Fprintln(out, "msi-configure: "+msg)
	return exitOK
}

func msiConfigure(dir string, s msiSettings, deps msiDeps) (string, error) {
	s = s.trimmed()
	if err := deps.mkdirPrivate(dir); err != nil {
		return "", err
	}
	cfgPath := filepath.Join(dir, msiConfigName)
	raw, err := os.ReadFile(cfgPath) // #nosec G304 -- fixed path in the data directory
	switch {
	case errors.Is(err, fs.ErrNotExist):
		raw = []byte(defaultMSIConfig(dir))
	case err != nil:
		return "", err
	}
	if s.ingest != "" {
		if host, port, err := net.SplitHostPort(s.ingest); err != nil || host == "" || port == "" {
			return "", fmt.Errorf("INGEST must be host:port, got %q", s.ingest)
		}
	}
	if s.key != "" && s.keyID == "" {
		return "", errors.New("AUTO_ENROLL_KEY needs AUTO_ENROLL_KEY_ID")
	}
	if s.key != "" && (!strings.HasPrefix(s.key, "aks_") || strings.ContainsAny(s.key, " \t\r\n")) {
		return "", errors.New("AUTO_ENROLL_KEY must look like aks_…")
	}
	if s.token != "" && strings.ContainsAny(s.token, " \t\r\n") {
		return "", errors.New("ENROLLMENT_TOKEN must be a single word")
	}
	if s.caFile != "" && s.caPEM != "" {
		return "", errors.New("give CA_FILE or CA_PEM_BASE64, not both")
	}
	var ca []byte
	switch {
	case s.caFile != "":
		if ca, err = os.ReadFile(s.caFile); err != nil { // #nosec G304 -- administrator-supplied CA_FILE
			return "", fmt.Errorf("CA_FILE: %w", err)
		}
	case s.caPEM != "":
		if ca, err = base64.StdEncoding.DecodeString(s.caPEM); err != nil {
			return "", errors.New("CA_PEM_BASE64 is not base64")
		}
	}
	if ca != nil && !isPEMCertificates(ca) {
		return "", errors.New("the CA is not a PEM certificate bundle")
	}

	type kv struct {
		path  []string
		value string
	}
	set := []kv{{[]string{"ingest_endpoint"}, s.ingest}, {[]string{"server_name"}, s.serverName}}
	if s.token != "" {
		set = append(set, kv{[]string{"token_file"}, filepath.Join(dir, msiTokenName)})
	}
	if s.keyID != "" {
		set = append(set, kv{[]string{"auto_enroll", "key_id"}, s.keyID}, kv{[]string{"auto_enroll", "key_file"}, filepath.Join(dir, msiKeyName)})
	}
	if ca != nil {
		set = append(set, kv{[]string{"ca_file"}, filepath.Join(dir, msiCAName)})
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("%s: %w", cfgPath, err)
	}
	if doc.Kind == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return "", fmt.Errorf("%s: not a YAML mapping", cfgPath)
	}
	for _, kv := range set {
		if kv.value != "" {
			setScalar(doc.Content[0], kv.path, kv.value)
		}
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}

	// Validate before anything is written, the way the daemon reads it.
	next, err := writeTemp(cfgPath, buf.Bytes(), 0o600)
	if err != nil {
		return "", err
	}
	defer os.Remove(next)
	caNext := ""
	if ca != nil {
		if caNext, err = writeTemp(filepath.Join(dir, msiCAName), ca, 0o600); err != nil {
			return "", err
		}
		defer os.Remove(caNext)
	}
	cfg, err := config.LoadAgent(next)
	if err == nil && cfg.IngestEndpoint != "" {
		if caNext != "" {
			cfg.CAFile = caNext // the new CA, not yet in place
		}
		err = cfg.Validate()
	}
	if err != nil {
		return "", fmt.Errorf("the resulting configuration is not valid: %w", err)
	}
	if s.token != "" {
		if err := writeFile(filepath.Join(dir, msiTokenName), []byte(s.token+"\n"), 0o600); err != nil {
			return "", err
		}
	}
	if s.key != "" {
		if err := writeFile(filepath.Join(dir, msiKeyName), []byte(s.key+"\n"), 0o600); err != nil {
			return "", err
		}
	}
	if caNext != "" {
		if err := os.Rename(caNext, filepath.Join(dir, msiCAName)); err != nil {
			return "", err
		}
	}
	if err := os.Rename(next, cfgPath); err != nil {
		return "", err
	}

	recovery := ""
	if err := deps.recovery(); err != nil {
		recovery = "; service recovery actions not set: " + err.Error()
	}
	if why := notReady(cfg); why != "" {
		return cfgPath + " written; the service is not started: " + why + recovery, nil
	}
	if err := deps.startService(); err != nil {
		return "", fmt.Errorf("start the service: %w", err)
	}
	return cfgPath + " written; service started" + recovery, nil
}

func (s msiSettings) trimmed() msiSettings {
	t := strings.TrimSpace
	return msiSettings{ingest: t(s.ingest), token: t(s.token), keyID: t(s.keyID), key: t(s.key), caFile: t(s.caFile),
		caPEM: t(s.caPEM), serverName: t(s.serverName)}
}

// notReady says why the agent cannot run yet ("" = it can): it needs an
// ingest endpoint and a credential, a token file or an auto-enrollment key.
func notReady(cfg config.AgentConfig) string {
	if cfg.IngestEndpoint == "" {
		return "no ingest endpoint (INGEST)"
	}
	for _, p := range []string{cfg.CredentialFile, cfg.TokenFile, cfg.AutoEnroll.KeyFile} {
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err == nil {
			return ""
		}
	}
	return "no credential, enrollment token (ENROLLMENT_TOKEN) or auto-enrollment key (AUTO_ENROLL_KEY_ID + AUTO_ENROLL_KEY)"
}

func isPEMCertificates(b []byte) bool {
	n := 0
	for {
		var blk *pem.Block
		blk, b = pem.Decode(b)
		if blk == nil {
			return n > 0 && len(bytes.TrimSpace(b)) == 0
		}
		if blk.Type != "CERTIFICATE" {
			return false
		}
		if _, err := x509.ParseCertificate(blk.Bytes); err != nil {
			return false
		}
		n++
	}
}

// yamlPath quotes a Windows path for YAML (single quotes keep backslashes).
func yamlPath(p string) string { return "'" + strings.ReplaceAll(p, "'", "''") + "'" }

// defaultMSIConfig is the agent.yaml an MSI install starts from.
func defaultMSIConfig(dir string) string {
	p := func(name string) string { return yamlPath(filepath.Join(dir, name)) }
	return `# go-tangra inventory agent, installed by the MSI. The MSI writes the
# settings it is given (INGEST, ENROLLMENT_TOKEN, AUTO_ENROLL_KEY_ID and
# AUTO_ENROLL_KEY, CA_FILE or CA_PEM_BASE64, SERVER_NAME) into this file on
# install; everything else here is yours and is kept across upgrades and
# uninstalls. Options: deploy/README.md in go-tangra-inventory.
ingest_endpoint: ""                # host:port of the inventory ingest edge
token_file: ` + p(msiTokenName) + `
credential_file: ` + p("credential") + `
state_file: ` + p("state.json") + `
interval_seconds: 3600             # 60-604800
collect_bmc: false
collect_updates: true
update_timeout_seconds: 120
collect_disks: true

# Self-upgrade: the agent installs the next MSI (msiexec) and rolls back to
# the previous one when the new version does not report in time.
upgrade:
  enabled: true
  confirm_timeout_seconds: 300     # 60-1800
`
}

// purgeDataDir removes the data directory (and go-tangra when it is left
// empty). Only a directory named go-tangra\inventory-agent is removed.
func purgeDataDir(dir string) error {
	dir = filepath.Clean(dir)
	if filepath.Base(dir) != "inventory-agent" || filepath.Base(filepath.Dir(dir)) != "go-tangra" {
		return fmt.Errorf("refusing to remove %s", dir)
	}
	// An upgrade helper still running from staging holds its exe open.
	stopProcessesUnder(dir)
	// A file can be locked for a moment (a process exiting, a virus
	// scanner): retry for up to 30 s.
	var err error
	for i := 0; i < 30; i++ {
		if err = os.RemoveAll(dir); err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil {
		return err
	}
	_ = os.Remove(filepath.Dir(dir)) // only when empty
	return nil
}

// logMSI appends the outcome (never a secret) to msi-configure.log.
func logMSI(dir string, now time.Time, msg string, err error) {
	line := now.UTC().Format(time.RFC3339) + " " + msg
	if err != nil {
		line = now.UTC().Format(time.RFC3339) + " error: " + err.Error()
	}
	f, ferr := os.OpenFile(filepath.Join(dir, msiLogName), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600) // #nosec G304 -- fixed path in the data directory
	if ferr != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintln(f, line)
}
