//go:build e2e && windows

// The Windows agent end to end, on a real Windows host (CI: GitHub-hosted
// windows-latest, run as an administrator): enrollment and a first
// snapshot with the Windows collectors, the agent as a service under the
// SCM logging to the Event Log, the self-upgrade by the detached helper
// (binary swap + service restart), rollback of a release that does not
// start, refusal of a tampered artifact and uninstall.
//
//	make e2e-windows     # elevated prompt; installs and removes a service
package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/go-tangra/go-tangra-inventory/v4/internal/agentrelease"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/store"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/upgrades"
)

const winService = "FreyaInventoryAgent"

type winAgent struct {
	dir, exe, cfg string
}

func TestWindowsAgent(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs an elevated (administrator) process: installs a Windows service")
	}
	if m, err := mgr.Connect(); err == nil {
		if s, err := m.OpenService(winService); err == nil {
			s.Close()
			_ = m.Disconnect()
			t.Fatalf("service %s already exists on this host; refusing to touch it", winService)
		}
		_ = m.Disconnect()
	}
	ctx := context.Background()
	e := startEdge(t, "127.0.0.1:0")
	root := findRepoRoot(t)
	arch := runtime.GOARCH
	for _, v := range []string{vN, vN1, vTampered} {
		e.buildAgentFor(t, root, v, "windows", arch, e.exePath(v))
	}
	e.brokenExe(t, vBroken)
	for _, v := range []string{vN, vN1} {
		e.bundleExe(t, v)
	}
	if n := e.rel.SeedBundles(ctx); n != 2 {
		t.Fatalf("seeded %d releases", n)
	}

	a := installFiles(t, e)
	t.Cleanup(func() { cleanupService(t) })

	// 1. One-shot run: enrolls with the token and submits a snapshot that
	// the Windows collectors filled.
	if out, err := exec.Command(a.exe, "-config", a.cfg).CombinedOutput(); err != nil {
		t.Fatalf("one-shot run: %v\n%s", err, out)
	}
	checkSnapshot(t, e)

	// 2. The service: installed by the agent, started through the SCM,
	// online with its platform and logging to the Event Log.
	if out, err := exec.Command(a.exe, "-service", "install", "-config", a.cfg).CombinedOutput(); err != nil {
		t.Fatalf("service install: %v\n%s", err, out)
	}
	checkServiceConfig(t, a)
	startService(t)
	dump := func() { a.dump(t) }
	agentID := e.waitAgent(t, func(f upgrades.FleetEntry) bool {
		return f.Online && f.Version == vN && f.OS == "windows" && f.Arch == arch && f.InstallType == agentrelease.InstallBinary
	}, 3*time.Minute, "service agent N online with its platform").AgentID
	onN1 := func(f upgrades.FleetEntry) bool { return f.AgentID == agentID && f.Online && f.Version == vN1 }

	// 3. N -> N1: the detached helper stops the service, swaps the exe and
	// starts it again; N1 confirms.
	u := e.request(t, agentID, vN1)
	e.waitUpgrade(t, dump, u, store.UpgradeSucceeded, 6*time.Minute)
	e.waitAgent(t, onN1, 2*time.Minute, "service agent reports N1")
	a.wantExe(t, e, vN1)
	waitRunning(t, time.Minute)
	checkEventLog(t)

	// 4. Tampered artifact: refused by the agent, N1 keeps running.
	e.bundleExe(t, vTampered)
	e.rel.SeedBundles(ctx)
	e.corrupt(t, vTampered, agentrelease.InstallBinary)
	u = e.request(t, agentID, vTampered)
	got := e.waitUpgrade(t, dump, u, store.UpgradeFailed, 3*time.Minute)
	if got.Reason != "checksum_mismatch" {
		t.Fatalf("tampered artifact reason = %q", got.Reason)
	}
	a.wantExe(t, e, vN1)
	waitRunning(t, 10*time.Second)
	e.forget(vTampered)

	// 5. A release whose exe exits at start: the helper restores N1 after
	// the confirm timeout and starts the service again.
	e.bundleExe(t, vBroken)
	e.rel.SeedBundles(ctx)
	u = e.request(t, agentID, vBroken)
	e.waitUpgrade(t, dump, u, store.UpgradeRolledBack, 6*time.Minute)
	a.wantExe(t, e, vN1)
	e.waitAgent(t, onN1, 2*time.Minute, "service agent back on N1")
	waitRunning(t, time.Minute)

	// 6. Uninstall removes the service and its event source.
	if out, err := exec.Command(a.exe, "-service", "uninstall").CombinedOutput(); err != nil {
		t.Fatalf("service uninstall: %v\n%s", err, out)
	}
	if serviceExists(t) {
		t.Fatal("service still registered after uninstall")
	}
}

// ---- artifacts ----

func (e *edge) exePath(v string) string { return filepath.Join(e.build, "agent-"+v+".exe") }

// bundleExe writes the dev-signed release of v with the Windows exe of
// this host's architecture.
func (e *edge) bundleExe(t *testing.T, v string) {
	t.Helper()
	e.bundleFiles(t, v, []relFile{{OS: "windows", Arch: runtime.GOARCH, InstallType: agentrelease.InstallBinary,
		File: "inventory-agent-windows-" + runtime.GOARCH + ".exe", Src: e.exePath(v)}})
}

// brokenExe is a Windows exe that exits at start and never confirms.
func (e *edge) brokenExe(t *testing.T, v string) {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte("package main\n\nimport \"os\"\n\nfunc main() { os.Stderr.WriteString(\"broken agent\\n\"); os.Exit(3) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module broken\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-o", e.exePath(v), ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOTOOLCHAIN=local", "GOFLAGS=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build broken exe: %v\n%s", err, out)
	}
}

func sha(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// ---- the installed agent ----

// installFiles lays out N with its configuration in a private directory
// below ProgramData (removed afterwards).
func installFiles(t *testing.T, e *edge) winAgent {
	t.Helper()
	base := os.Getenv("ProgramData")
	if base == "" {
		base = `C:\ProgramData`
	}
	dir := filepath.Join(base, "go-tangra-e2e", "inventory-agent")
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(dir)) })
	a := winAgent{dir: dir, exe: filepath.Join(dir, "inventory-agent.exe"), cfg: filepath.Join(dir, "agent.yaml")}
	b, err := os.ReadFile(e.exePath(vN))
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("inventory-agent.exe", b)
	secret, _, err := e.enr.MintToken(context.Background(), tenant, "e2e", "windows", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	write("enrollment.token", []byte(secret+"\n"))
	write("ca.pem", e.ca)
	p := func(name string) string { return filepath.Join(dir, name) }
	cfg := fmt.Sprintf(`ingest_endpoint: '%s:%d'
token_file: '%s'
credential_file: '%s'
state_file: '%s'
ca_file: '%s'
interval_seconds: 3600
collect_bmc: false
collect_updates: false
collect_disks: true
upgrade:
  enabled: true
  confirm_timeout_seconds: 60
  staging_dir: '%s'
`, localDNS, e.port, p("enrollment.token"), p("credential"), p("state.json"), p("ca.pem"), p("upgrade"))
	write("agent.yaml", []byte(cfg))
	return a
}

func (a winAgent) wantExe(t *testing.T, e *edge, v string) {
	t.Helper()
	if got, want := sha(t, a.exe), sha(t, e.exePath(v)); got != want {
		a.dump(t)
		t.Fatalf("installed exe is not %s (sha256 %s, want %s)", v, got, want)
	}
}

// dump logs what the agent side knows: service state, event log, staging.
func (a winAgent) dump(t *testing.T) {
	t.Helper()
	if st, err := queryService(); err == nil {
		t.Logf("service state %d", st.State)
	} else {
		t.Logf("service query: %v", err)
	}
	t.Log("event log:\n" + eventLog(t, 60))
	out, _ := exec.Command("cmd", "/c", "dir", "/s", a.dir).CombinedOutput()
	t.Log("install dir:\n" + string(out))
	_ = filepath.Walk(filepath.Join(a.dir, "upgrade"), func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(p, ".json") {
			b, _ := os.ReadFile(p)
			t.Logf("%s:\n%s", p, b)
		}
		return nil
	})
}

// ---- snapshot ----

func checkSnapshot(t *testing.T, e *edge) {
	t.Helper()
	ctx := context.Background()
	hs, err := e.mem.ListHosts(ctx, tenant, store.HostFilter{})
	if err != nil || len(hs) != 1 {
		t.Fatalf("hosts after one-shot run = %d (%v)", len(hs), err)
	}
	snap, err := e.mem.GetLatestForHost(ctx, tenant, hs[0].ID)
	if err != nil {
		t.Fatalf("latest snapshot: %v", err)
	}
	inv := snap.Payload
	if inv.AgentVersion != vN && snap.AgentVersion != vN {
		t.Errorf("snapshot agent version = %q/%q, want %s", inv.AgentVersion, snap.AgentVersion, vN)
	}
	if inv.OS.Family != "windows" {
		t.Errorf("os.family = %q, want windows (os %+v)", inv.OS.Family, inv.OS)
	}
	if !strings.Contains(strings.ToLower(inv.OS.Name), "windows") {
		t.Errorf("os.name = %q", inv.OS.Name)
	}
	host, _ := os.Hostname()
	if !strings.EqualFold(inv.Identity.Hostname, host) {
		t.Errorf("hostname = %q, want %q", inv.Identity.Hostname, host)
	}
	if inv.Identity.MachineID == "" {
		t.Error("machine id empty")
	}
	addr := false
	for _, n := range inv.Networks {
		if len(n.IPAddresses) > 0 || len(n.Addresses) > 0 {
			addr = true
		}
	}
	if !addr {
		t.Errorf("no network interface with an address: %+v", inv.Networks)
	}
	disk := false
	for _, d := range inv.Disks {
		if d.SizeBytes > 0 {
			disk = true
		}
	}
	if !disk {
		t.Errorf("no physical disk with a size: %+v", inv.Disks)
	}
	if len(inv.Programs) == 0 {
		t.Error("no installed software")
	}
	if inv.System.Manufacturer == "" && inv.System.ProductName == "" {
		t.Errorf("SMBIOS system section empty: %+v", inv.System)
	}
	if t.Failed() {
		t.FailNow()
	}
	t.Logf("snapshot: %s %s, system %q %q, %d interfaces, %d disks, %d programs",
		inv.OS.Name, inv.OS.Version, inv.System.Manufacturer, inv.System.ProductName, len(inv.Networks), len(inv.Disks), len(inv.Programs))
}

// ---- service ----

func openService() (*mgr.Mgr, *mgr.Service, error) {
	m, err := mgr.Connect()
	if err != nil {
		return nil, nil, err
	}
	s, err := m.OpenService(winService)
	if err != nil {
		_ = m.Disconnect()
		return nil, nil, err
	}
	return m, s, nil
}

func queryService() (svc.Status, error) {
	m, s, err := openService()
	if err != nil {
		return svc.Status{}, err
	}
	defer m.Disconnect()
	defer s.Close()
	return s.Query()
}

func serviceExists(t *testing.T) bool {
	t.Helper()
	_, err := queryService()
	if err == nil {
		return true
	}
	if !errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		t.Fatalf("query service: %v", err)
	}
	return false
}

// checkServiceConfig: the service runs the installed exe as a daemon with
// the absolute config path and starts automatically.
func checkServiceConfig(t *testing.T, a winAgent) {
	t.Helper()
	m, s, err := openService()
	if err != nil {
		t.Fatalf("service not registered after install: %v", err)
	}
	defer m.Disconnect()
	defer s.Close()
	c, err := s.Config()
	if err != nil {
		t.Fatal(err)
	}
	if c.StartType != mgr.StartAutomatic {
		t.Errorf("start type = %d, want automatic", c.StartType)
	}
	if !strings.Contains(strings.ToLower(c.BinaryPathName), strings.ToLower(a.exe)) ||
		!strings.Contains(c.BinaryPathName, "-daemon") || !strings.Contains(c.BinaryPathName, a.cfg) {
		t.Errorf("service command line = %q", c.BinaryPathName)
	}
}

func startService(t *testing.T) {
	t.Helper()
	m, s, err := openService()
	if err != nil {
		t.Fatal(err)
	}
	defer m.Disconnect()
	defer s.Close()
	if err := s.Start(); err != nil {
		t.Fatalf("start service: %v", err)
	}
	waitRunning(t, time.Minute)
}

func waitRunning(t *testing.T, limit time.Duration) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		st, err := queryService()
		if err == nil && st.State == svc.Running {
			return
		}
		if time.Now().After(deadline) {
			t.Log("event log:\n" + eventLog(t, 40))
			t.Fatalf("service not running within %s (state %d, %v)", limit, st.State, err)
		}
		time.Sleep(time.Second)
	}
}

// cleanupService stops and deletes the service and its event source if a
// failed run left them behind.
func cleanupService(t *testing.T) {
	m, err := mgr.Connect()
	if err != nil {
		return
	}
	defer m.Disconnect()
	s, err := m.OpenService(winService)
	if err != nil {
		return
	}
	defer s.Close()
	if t.Failed() {
		t.Log("event log at cleanup:\n" + eventLog(t, 60))
	}
	if st, err := s.Query(); err == nil && st.State != svc.Stopped {
		_, _ = s.Control(svc.Stop)
		for range 60 {
			if st, err := s.Query(); err != nil || st.State == svc.Stopped {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	if err := s.Delete(); err != nil {
		t.Logf("cleanup: delete service: %v", err)
	}
	_ = exec.Command("powershell", "-NoProfile", "-Command",
		"Remove-EventLog -Source "+winService+" -ErrorAction SilentlyContinue").Run()
	// A process left behind (e.g. a helper) would keep the files open.
	_ = exec.Command("taskkill", "/F", "/IM", "inventory-agent.exe").Run()
	_ = exec.Command("taskkill", "/F", "/IM", "inventory-agent-helper").Run()
}

// ---- event log ----

func eventLog(t *testing.T, n int) string {
	t.Helper()
	out, err := exec.Command("powershell", "-NoProfile", "-Command",
		fmt.Sprintf("Get-EventLog -LogName Application -Source %s -Newest %d -ErrorAction SilentlyContinue | Sort-Object Index | ForEach-Object { '{0:u} {1}: {2}' -f $_.TimeGenerated, $_.EntryType, $_.Message.Trim() }", winService, n)).CombinedOutput()
	if err != nil {
		return fmt.Sprintf("(Get-EventLog: %v) %s", err, out)
	}
	return string(out)
}

// checkEventLog: the service logs through the Event Log source it
// registers (the upgrade command at least is logged).
func checkEventLog(t *testing.T) {
	t.Helper()
	got := eventLog(t, 50)
	if !strings.Contains(got, "daemon:") {
		t.Fatalf("no agent entries in the Application event log under %s:\n%s", winService, got)
	}
	t.Log("event log:\n" + got)
}
