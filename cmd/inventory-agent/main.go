// Command inventory-agent is the Freya inventory endpoint agent. It collects a
// local hardware/software inventory and, depending on mode, prints or writes it
// as JSON and/or submits it to the off-mesh ingest edge. It can run one-shot,
// as a long-lived daemon, or install/uninstall itself as an OS service.
//
// Subcommands (feature 023): `update [-check]` checks the enrolled platform
// for a newer agent and upgrades; `upgrade-apply -state <file>` is the helper
// the agent itself starts to install a verified upgrade; `configure` writes
// command-line settings into the packaged agent.yaml and starts the service;
// `msi-configure` is the same for the Windows MSI (run by the package).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-tangra/go-tangra-inventory/v4/internal/agentcerts"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/agentmodules"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/collector"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/config"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/daemon"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/upgrader"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/winsvc"
)

// version is stamped via -ldflags "-X main.version=...".
var version = "dev"

const serviceName = "FreyaInventoryAgent"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "update":
			collector.Version = version
			os.Exit(runUpdate(os.Args[2:], os.Stderr, defaultDeps()))
		case "upgrade-apply":
			os.Exit(runApply(os.Args[2:], os.Stderr, defaultDeps()))
		case "configure":
			os.Exit(runConfigure(os.Args[2:], os.Stdin, os.Stderr, defaultConfigureDeps()))
		case "msi-configure":
			os.Exit(runMSIConfigure(os.Args[2:], os.Stderr, defaultMSIDeps()))
		}
	}
	var (
		configPath = flag.String("config", "", "path to agent config YAML")
		ingest     = flag.String("ingest", "", "ingest endpoint host:port (overrides config)")
		token      = flag.String("token", "", "path to enrollment token file (overrides config)")
		outputDir  = flag.String("o", "", "directory to write collected inventory JSON")
		daemonMode = flag.Bool("daemon", false, "run as a long-lived daemon (periodic submit + command stream)")
		service    = flag.String("service", "", "OS service action: install or uninstall")
		insecure   = flag.Bool("insecure", false, "use a plaintext connection to the ingest edge (development only)")
		caFile     = flag.String("ca-file", "", "PEM CA bundle that signs the ingest server certificate; pins trust to it (overrides config; default: system roots)")
		serverName = flag.String("server-name", "", "name to verify in the ingest server certificate (overrides config; default: the endpoint host)")
		autoKeyID  = flag.String("auto-enroll-key-id", "", "auto-enrollment key id ak_… (overrides config; enrolls without a token)")
		autoKey    = flag.String("auto-enroll-key-file", "", "path to the auto-enrollment key secret aks_… (overrides config)")
	)
	flag.Parse()

	collector.Version = version

	fl := flags{ingest: *ingest, token: *token, insecure: *insecure, caFile: *caFile, serverName: *serverName, autoKeyID: *autoKeyID, autoKeyFile: *autoKey}
	cfg, err := resolveConfig(*configPath, fl)
	if err != nil {
		fatalf("config: %v", err)
	}

	switch {
	case *service != "":
		if err := handleService(*service, *configPath, fl); err != nil {
			fatalf("service %s: %v", *service, err)
		}
	case *daemonMode:
		if err := runDaemon(cfg, *configPath); err != nil {
			fatalf("daemon: %v", err)
		}
	default:
		if err := runOnce(cfg, *outputDir); err != nil {
			fatalf("%v", err)
		}
	}
}

// flags are the command-line overrides of the agent config file.
type flags struct {
	ingest, token      string
	insecure           bool
	caFile, serverName string
	autoKeyID          string // feature 029
	autoKeyFile        string
}

// resolveConfig loads the optional config file and applies flag overrides.
func resolveConfig(configPath string, f flags) (config.AgentConfig, error) {
	cfg := config.DefaultAgent()
	if configPath != "" {
		loaded, err := config.LoadAgent(configPath)
		if err != nil {
			return cfg, err
		}
		cfg = loaded
	}
	if f.ingest != "" {
		cfg.IngestEndpoint = f.ingest
	}
	if f.token != "" {
		cfg.TokenFile = f.token
	}
	if f.insecure {
		cfg.Insecure = true
	}
	if f.caFile != "" {
		cfg.CAFile = f.caFile
	}
	if f.serverName != "" {
		cfg.ServerName = f.serverName
	}
	if f.autoKeyID != "" {
		cfg.AutoEnroll.KeyID = f.autoKeyID
	}
	if f.autoKeyFile != "" {
		cfg.AutoEnroll.KeyFile = f.autoKeyFile
	}
	return cfg, nil
}

// runOnce collects a single inventory, optionally writes it as JSON, and
// optionally submits it when an ingest endpoint is configured.
func runOnce(cfg config.AgentConfig, outputDir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	inv, err := collector.CollectWith(ctx, collector.OptionsFrom(cfg))
	if err != nil {
		return fmt.Errorf("collect: %w", err)
	}

	if outputDir != "" {
		path, err := writeJSON(outputDir, inv.Identity.Hostname, inv)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "inventory written to %s\n", path)
	}

	if cfg.IngestEndpoint != "" {
		if err := cfg.Validate(); err != nil {
			return err
		}
		snapID, err := daemon.New(cfg, version).SubmitCollected(ctx, inv)
		if err != nil {
			return fmt.Errorf("submit: %w", err)
		}
		fmt.Fprintf(os.Stderr, "inventory submitted to %s (snapshot %s)\n", cfg.IngestEndpoint, snapID)
		return nil
	}

	// No output target at all: print to stdout so the run is useful.
	if outputDir == "" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(inv); err != nil {
			return fmt.Errorf("encode inventory: %w", err)
		}
	}
	return nil
}

// runDaemon validates config and runs the agent loop, under the SCM when the
// process is launched as a Windows service.
func runDaemon(cfg config.AgentConfig, configPath string) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	for _, w := range cfg.Warnings() {
		log.Printf("warning: %s", w)
	}
	d := daemon.New(cfg, version)
	// Certificate delivery (feature 033, Linux): files only below the local
	// certificates.directory, a hook only from the local configuration.
	if st := certificateStore(cfg.Certificates, agentcerts.Deps{}); st != nil {
		d.WithCertificates(st)
	}
	// Module delivery (feature 037, Linux): bundles only below the local
	// modules.directory, never over an existing module, a hook only from
	// the local configuration.
	if w := moduleWriter(cfg.Modules, agentmodules.Deps{}); w != nil {
		d.WithModules(w)
	}
	// Teleport join (feature 038, Linux with systemd): Teleport only from
	// https://cdn.teleport.dev, checked against its published SHA-256; the
	// configuration and unit at fixed paths.
	d.WithTeleport(teleportJoiner(cfg.Teleport))
	// Self-upgrade (feature 023): announce the platform, confirm or report an
	// upgrade in flight, act on upgrade commands when enabled.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	platform := upgrader.Platform(ctx, upgrader.ExecRunner{})
	cancel()
	d.WithUpgrades(platform, func(agentID, credential string) daemon.Upgrader {
		u, _, err := buildUpdater(cfg, configPath, agentID, credential)
		if err != nil {
			log.Printf("self-upgrade unavailable: %v", err)
			return nil
		}
		return u
	})

	if winsvc.IsWindowsService() {
		winsvc.SetupEventLog(serviceName)
		return winsvc.RunService(serviceName, d.Run)
	}

	ctx, stop := signalContext()
	defer stop()
	return d.Run(ctx)
}

// handleService installs or uninstalls the agent as an OS service. Install
// records the flags needed to run the daemon.
func handleService(action, configPath string, f flags) error {
	switch action {
	case "install":
		exe, err := winsvc.ExePath()
		if err != nil {
			return err
		}
		args := []string{"-daemon"}
		if configPath != "" {
			abs, _ := filepath.Abs(configPath)
			args = append(args, "-config", abs)
		}
		if f.ingest != "" {
			args = append(args, "-ingest", f.ingest)
		}
		if f.token != "" {
			abs, _ := filepath.Abs(f.token)
			args = append(args, "-token", abs)
		}
		if f.insecure {
			args = append(args, "-insecure")
		}
		if f.caFile != "" {
			abs, _ := filepath.Abs(f.caFile)
			args = append(args, "-ca-file", abs)
		}
		if f.serverName != "" {
			args = append(args, "-server-name", f.serverName)
		}
		if f.autoKeyID != "" {
			args = append(args, "-auto-enroll-key-id", f.autoKeyID)
		}
		if f.autoKeyFile != "" {
			abs, _ := filepath.Abs(f.autoKeyFile)
			args = append(args, "-auto-enroll-key-file", abs)
		}
		if err := winsvc.Install(serviceName, "Freya Inventory Agent",
			"Collects endpoint inventory and submits it to the Freya inventory service.",
			exe, args); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "service %s installed\n", serviceName)
		return nil
	case "uninstall":
		if err := winsvc.Uninstall(serviceName); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "service %s uninstalled\n", serviceName)
		return nil
	default:
		return fmt.Errorf("unknown service action %q (use install or uninstall)", action)
	}
}

// writeJSON writes the inventory as an indented JSON file named
// <hostname>-<timestamp>.json in dir, returning the full path.
func writeJSON(dir, hostname string, v any) (string, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", fmt.Errorf("create output directory: %w", err)
	}
	if hostname == "" {
		hostname = "unknown"
	}
	hostname = strings.ReplaceAll(hostname, string(os.PathSeparator), "_")
	name := fmt.Sprintf("%s-%s.json", hostname, time.Now().Format("20060102-150405"))
	path := filepath.Join(dir, name)

	f, err := os.Create(path) // #nosec G304 -- operator-supplied output directory
	if err != nil {
		return "", fmt.Errorf("create output file: %w", err)
	}
	defer f.Close()

	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return "", fmt.Errorf("encode inventory: %w", err)
	}
	return path, nil
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", args...)
	os.Exit(1)
}
