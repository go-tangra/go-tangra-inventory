//go:build e2e && windows

// The Windows MSI end to end, on a real Windows host (CI: windows-latest,
// administrator, WiX on PATH): the MSI is built from the agent with
// packaging/windows/build-msi.ps1, a transform with the ingest address, an
// enrollment token and the CA is made with New-AgentTransform.ps1, the MSI
// is installed silently with it, the agent enrolls and reports install type
// msi, upgrades itself to N+1 by installing the next MSI (Programs list
// updated), rolls back a release whose MSI fails, and the MSI uninstalls
// keeping the data, reinstalls without a transform onto the kept identity
// and uninstalls with PURGE=1.
//
//	make e2e-windows     # elevated prompt with wix on PATH
package e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/go-tangra/go-tangra-inventory/v4/internal/agentrelease"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/store"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/upgrader"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/upgrades"
)

const msiProductName = "go-tangra Inventory Agent"

func TestWindowsMSI(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("needs an elevated (administrator) process: installs an MSI")
	}
	if _, err := exec.LookPath("wix"); err != nil {
		if os.Getenv("E2E_REQUIRE_MSI") != "" {
			t.Fatal("wix is not on PATH (dotnet tool install --global wix)")
		}
		t.Skip("wix is not on PATH: cannot build the MSI")
	}
	if m, err := mgr.Connect(); err == nil {
		if s, err := m.OpenService(winService); err == nil {
			s.Close()
			_ = m.Disconnect()
			t.Fatalf("service %s already exists on this host; refusing to touch it", winService)
		}
		_ = m.Disconnect()
	}
	data := msiDataDir()
	if _, err := os.Stat(data); err == nil {
		t.Fatalf("%s exists on this host; refusing to touch it", data)
	}
	if _, ok := arpVersion(t); ok {
		t.Fatalf("%s is installed on this host; refusing to touch it", msiProductName)
	}

	ctx := context.Background()
	e := startEdge(t, "127.0.0.1:0")
	root := findRepoRoot(t)
	arch := runtime.GOARCH
	for _, v := range []string{vN, vN1} {
		e.buildAgentFor(t, root, v, "windows", arch, e.exePath(v))
	}
	e.brokenExe(t, vBroken)
	for _, v := range []string{vN, vN1, vBroken} {
		buildMSI(t, root, e.exePath(v), v, arch, e.msiPath(v))
	}
	for _, v := range []string{vN, vN1} {
		e.bundleMSI(t, v)
	}
	if n := e.rel.SeedBundles(ctx); n != 2 {
		t.Fatalf("seeded %d releases", n)
	}
	t.Cleanup(func() { cleanupMSI(t, e) })
	dump := func() { dumpMSI(t) }

	// 1. A transform with the ingest address, a token and the CA.
	secret, _, err := e.enr.MintToken(ctx, tenant, "e2e", "windows-msi", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	caFile := filepath.Join(tmp, "ingest-ca.pem")
	if err := os.WriteFile(caFile, e.ca, 0o600); err != nil {
		t.Fatal(err)
	}
	mst := filepath.Join(tmp, "site.mst")
	powershell(t, filepath.Join(root, "packaging", "windows", "New-AgentTransform.ps1"), "-Msi", e.msiPath(vN),
		"-Ingest", fmt.Sprintf("%s:%d", localDNS, e.port), "-EnrollmentToken", secret, "-CaFile", caFile, "-Out", mst)

	// 2. Silent install with the transform: the service runs, the agent
	// enrolls with the MSI install type; the token never reaches the log.
	log := msiexec(t, "/i", e.msiPath(vN), "TRANSFORMS="+mst)
	if strings.Contains(log, secret) {
		t.Fatal("the enrollment token is in the MSI log")
	}
	waitRunning(t, time.Minute)
	agentID := e.waitAgent(t, func(f upgrades.FleetEntry) bool {
		return f.Online && f.Version == vN && f.OS == "windows" && f.Arch == arch && f.InstallType == agentrelease.InstallMSI
	}, 3*time.Minute, "MSI agent N online with install type msi").AgentID
	checkMSIInstall(t, e, vN)
	for _, name := range []string{"agent.yaml", "enrollment.token", "ca.pem", "credential"} {
		if _, err := os.Stat(filepath.Join(data, name)); err != nil {
			t.Fatalf("data file %s: %v", name, err)
		}
	}

	// 3. N -> N1: the helper installs N1's MSI (MajorUpgrade); the Programs
	// list shows N1 and only N1.
	u := e.request(t, agentID, vN1)
	e.waitUpgrade(t, dump, u, store.UpgradeSucceeded, 8*time.Minute)
	e.waitAgent(t, func(f upgrades.FleetEntry) bool {
		return f.AgentID == agentID && f.Online && f.Version == vN1 && f.InstallType == agentrelease.InstallMSI
	}, 2*time.Minute, "MSI agent reports N1")
	checkMSIInstall(t, e, vN1)
	waitRunning(t, time.Minute)

	// 4. A release whose MSI fails (its agent cannot configure itself):
	// msiexec rolls its transaction back, the helper reinstalls N1's MSI
	// and reports the rollback.
	e.bundleMSI(t, vBroken)
	e.rel.SeedBundles(ctx)
	u = e.request(t, agentID, vBroken)
	e.waitUpgrade(t, dump, u, store.UpgradeRolledBack, 8*time.Minute)
	e.waitAgent(t, func(f upgrades.FleetEntry) bool {
		return f.AgentID == agentID && f.Online && f.Version == vN1
	}, 2*time.Minute, "MSI agent back on N1")
	checkMSIInstall(t, e, vN1)
	waitRunning(t, time.Minute)

	// 5. Uninstall removes the program, the service and the registration
	// and keeps the configuration and the credential.
	msiexec(t, "/x", e.msiPath(vN1))
	if serviceExists(t) {
		t.Fatal("service still registered after uninstall")
	}
	if v, ok := arpVersion(t); ok {
		t.Fatalf("still in the Programs list (%s) after uninstall", v)
	}
	if _, err := registry.OpenKey(registry.LOCAL_MACHINE, upgrader.MSIRegistryKey, registry.QUERY_VALUE); err == nil {
		t.Fatal("MSI registration key left after uninstall")
	}
	for _, name := range []string{"agent.yaml", "credential", "state.json"} {
		if _, err := os.Stat(filepath.Join(data, name)); err != nil {
			t.Fatalf("uninstall removed %s: %v", name, err)
		}
	}
	e.waitAgent(t, func(f upgrades.FleetEntry) bool { return f.AgentID == agentID && !f.Online }, 2*time.Minute, "agent offline after uninstall")

	// 6. Reinstall without a transform: the kept configuration and
	// credential bring the same agent back.
	msiexec(t, "/i", e.msiPath(vN1))
	waitRunning(t, time.Minute)
	e.waitAgent(t, func(f upgrades.FleetEntry) bool {
		return f.AgentID == agentID && f.Online && f.Version == vN1 && f.InstallType == agentrelease.InstallMSI
	}, 3*time.Minute, "reinstalled agent back with its identity")

	// 7. Uninstall with PURGE=1 removes the data directory too.
	msiexec(t, "/x", e.msiPath(vN1), "PURGE=1")
	if serviceExists(t) {
		t.Fatal("service still registered after the purge uninstall")
	}
	if _, err := os.Stat(data); !errors.Is(err, os.ErrNotExist) {
		out, _ := exec.Command("tasklist", "/v").CombinedOutput()
		t.Logf("processes:\n%s", out)
		t.Fatalf("data directory left after PURGE=1")
	}
}

// ---- artifacts ----

func (e *edge) msiPath(v string) string { return filepath.Join(e.build, "agent-"+v+".msi") }

// bundleMSI writes the dev-signed release of v with the exe and the MSI of
// this host's architecture.
func (e *edge) bundleMSI(t *testing.T, v string) {
	t.Helper()
	a := runtime.GOARCH
	e.bundleFiles(t, v, []relFile{
		{OS: "windows", Arch: a, InstallType: agentrelease.InstallBinary, File: "inventory-agent-windows-" + a + ".exe", Src: e.exePath(v)},
		{OS: "windows", Arch: a, InstallType: agentrelease.InstallMSI, File: "inventory-agent-windows-" + a + ".msi", Src: e.msiPath(v)},
	})
}

func buildMSI(t *testing.T, root, exe, version, arch, out string) {
	t.Helper()
	powershell(t, filepath.Join(root, "packaging", "windows", "build-msi.ps1"), "-Exe", exe, "-Version", version, "-Arch", arch, "-Out", out)
}

// powershell runs a script with Windows PowerShell (5.1: what an
// administrator's box has).
func powershell(t *testing.T, script string, args ...string) {
	t.Helper()
	cmd := exec.Command("powershell", append([]string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", script}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", filepath.Base(script), err, out)
	}
	t.Logf("%s: %s", filepath.Base(script), strings.TrimSpace(string(out)))
}

// msiexec runs msiexec silently with a verbose log and returns the log;
// a non-zero exit fails the test (1618, another install running, is
// retried).
func msiexec(t *testing.T, args ...string) string {
	t.Helper()
	logFile := filepath.Join(t.TempDir(), "msiexec.log")
	line := `msiexec.exe ` + strings.Join(args, " ") + ` /qn /norestart /l*v "` + logFile + `"`
	for attempt := 0; ; attempt++ {
		cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "msiexec.exe"))
		cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: line}
		err := cmd.Run()
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1618 && attempt < 10 {
			time.Sleep(15 * time.Second)
			continue
		}
		log := readMSILog(logFile)
		if err != nil {
			t.Logf("msiexec log tail:\n%s", tail(log, 120))
			dumpMSI(t)
			t.Fatalf("%s: %v", line, err)
		}
		return log
	}
}

// readMSILog reads an msiexec log (UTF-16LE with a BOM, or ANSI).
func readMSILog(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return fmt.Sprintf("(log: %v)", err)
	}
	if len(b) >= 2 && b[0] == 0xFF && b[1] == 0xFE {
		u := make([]uint16, (len(b)-2)/2)
		for i := range u {
			u[i] = uint16(b[2+2*i]) | uint16(b[3+2*i])<<8
		}
		return string(utf16.Decode(u))
	}
	return string(b)
}

func tail(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// ---- the installed MSI ----

func msiDataDir() string {
	base := os.Getenv("ProgramData")
	if base == "" {
		base = `C:\ProgramData`
	}
	return filepath.Join(base, "go-tangra", "inventory-agent")
}

func msiExe() string {
	base := os.Getenv("ProgramFiles")
	if base == "" {
		base = `C:\Program Files`
	}
	return filepath.Join(base, "go-tangra", "inventory-agent", "inventory-agent.exe")
}

// arpVersion returns DisplayVersion of the agent in the Programs list
// (Uninstall registry key); exactly one entry may exist.
func arpVersion(t *testing.T) (string, bool) {
	t.Helper()
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	names, err := k.ReadSubKeyNames(-1)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, n := range names {
		sk, err := registry.OpenKey(k, n, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		name, _, _ := sk.GetStringValue("DisplayName")
		ver, _, _ := sk.GetStringValue("DisplayVersion")
		sk.Close()
		if name == msiProductName {
			found = append(found, ver)
		}
	}
	switch len(found) {
	case 0:
		return "", false
	case 1:
		return found[0], true
	}
	t.Fatalf("%d entries of %s in the Programs list: %v", len(found), msiProductName, found)
	return "", false
}

// checkMSIInstall: the Programs list shows v, the installed exe is v's,
// the MSI registration names its folder and the service runs it with the
// ProgramData config.
func checkMSIInstall(t *testing.T, e *edge, v string) {
	t.Helper()
	if got, ok := arpVersion(t); !ok || got != v {
		dumpMSI(t)
		t.Fatalf("Programs list version = %q (present %v), want %s", got, ok, v)
	}
	if got, want := sha(t, msiExe()), sha(t, e.exePath(v)); got != want {
		t.Fatalf("installed exe is not %s", v)
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, upgrader.MSIRegistryKey, registry.QUERY_VALUE)
	if err != nil {
		t.Fatalf("MSI registration: %v", err)
	}
	typ, _, _ := k.GetStringValue(upgrader.MSIInstallType)
	dir, _, _ := k.GetStringValue(upgrader.MSIInstallDir)
	k.Close()
	if typ != "msi" || !strings.EqualFold(filepath.Clean(dir), filepath.Dir(msiExe())) {
		t.Fatalf("MSI registration = %q %q", typ, dir)
	}
	m, s, err := openService()
	if err != nil {
		t.Fatalf("service: %v", err)
	}
	defer m.Disconnect()
	defer s.Close()
	c, err := s.Config()
	if err != nil {
		t.Fatal(err)
	}
	if c.StartType != mgr.StartAutomatic || !strings.Contains(strings.ToLower(c.BinaryPathName), strings.ToLower(msiExe())) ||
		!strings.Contains(c.BinaryPathName, "-daemon") || !strings.Contains(c.BinaryPathName, filepath.Join(msiDataDir(), "agent.yaml")) {
		t.Fatalf("service = start %d, %q", c.StartType, c.BinaryPathName)
	}
}

// dumpMSI logs the agent side of an MSI install.
func dumpMSI(t *testing.T) {
	t.Helper()
	if st, err := queryService(); err == nil {
		t.Logf("service state %d", st.State)
	} else {
		t.Logf("service query: %v", err)
	}
	t.Log("event log:\n" + eventLog(t, 60))
	data := msiDataDir()
	if b, err := os.ReadFile(filepath.Join(data, "msi-configure.log")); err == nil {
		t.Logf("msi-configure.log:\n%s", b)
	}
	_ = filepath.Walk(filepath.Join(data, "upgrade"), func(p string, info os.FileInfo, err error) error {
		switch {
		case err != nil || info.IsDir():
		case strings.HasSuffix(p, ".json"):
			b, _ := os.ReadFile(p)
			t.Logf("%s:\n%s", p, b)
		case strings.HasSuffix(p, ".msiexec.log"):
			t.Logf("%s (tail):\n%s", p, tail(readMSILog(p), 80))
		default:
			t.Logf("%s (%d bytes)", p, info.Size())
		}
		return nil
	})
}

// cleanupMSI uninstalls whatever a failed run left installed and removes
// the data directory.
func cleanupMSI(t *testing.T, e *edge) {
	if t.Failed() {
		dumpMSI(t)
	}
	if _, ok := arpVersion(t); ok {
		for _, v := range []string{vN1, vN, vBroken} {
			cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "msiexec.exe"))
			cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `msiexec.exe /x "` + e.msiPath(v) + `" /qn /norestart`}
			_ = cmd.Run()
			if _, ok := arpVersion(t); !ok {
				break
			}
		}
	}
	cleanupService(t)
	_ = os.RemoveAll(msiDataDir())
	_ = os.Remove(filepath.Dir(msiDataDir()))
}
