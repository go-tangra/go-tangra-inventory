//go:build e2e && linux

// Package e2e runs the agent self-upgrade end to end (feature 023, SC-005):
// real deb/rpm packages installed in Debian 12 and Rocky 9 containers that
// run systemd, an in-process inventory ingest edge serving dev-signed
// releases, and the agent's own upgrade path (download, verify, install
// through dpkg/rpm, confirm or roll back).
//
//	make e2e-upgrade     # needs Docker with privileged containers
package e2e

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/go-tangra/go-tangra-inventory/v4/internal/store"
	"github.com/go-tangra/go-tangra-inventory/v4/internal/upgrades"
)

const (
	nfpm    = "github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.47.0"
	pkgName = "tangra-inventory-agent"
)

type distro struct {
	name, image, install, format, packageDB string
}

var distros = []distro{
	{name: "debian12", format: "deb", image: `FROM debian:12
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends systemd systemd-sysv dbus ca-certificates && apt-get clean && rm -rf /var/lib/apt/lists/*
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
`, install: "dpkg -i", packageDB: `dpkg-query -W -f='${Version}' ` + pkgName},
	{name: "rocky9", format: "rpm", image: `FROM rockylinux:9
RUN dnf -y install systemd procps-ng && dnf clean all
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
`, install: "rpm -i", packageDB: `rpm -q --qf %{VERSION} ` + pkgName},
}

func TestAgentSelfUpgradeInSystemdContainers(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	// Reachable from the containers through the Docker host gateway.
	e := startEdge(t, "0.0.0.0:0")
	repoRoot := findRepoRoot(t)
	for _, v := range []string{vN, vN1, vTampered} {
		e.buildAgent(t, repoRoot, v)
	}
	e.brokenAgent(t, vBroken)
	for _, d := range distros {
		for _, v := range []string{vN, vN1, vTampered, vBroken} {
			e.pack(t, repoRoot, v, d.format)
		}
	}
	// The platform starts with N and N1 bundled: N1 is the current version.
	for _, v := range []string{vN, vN1} {
		e.bundle(t, v)
	}
	if n := e.rel.SeedBundles(context.Background()); n != 2 {
		t.Fatalf("seeded %d releases", n)
	}
	for _, d := range distros {
		t.Run(d.name, func(t *testing.T) { e.run(t, d) })
	}
}

func (e *edge) run(t *testing.T, d distro) {
	ctx := context.Background()
	// Drop the tampered and broken releases afterwards so the next distro starts from N1.
	t.Cleanup(func() { e.forget(vBroken); e.forget(vTampered) })
	c := startSystemd(t, d)
	sh := func(cmd string) string {
		t.Helper()
		code, out := execIn(t, c, cmd)
		if code != 0 {
			t.Fatalf("%s: exit %d\n%s", cmd, code, out)
		}
		return strings.TrimSpace(out)
	}

	// Manual first install of N, configured to reach the in-process edge.
	copyTo(t, c, e.pkgPath(vN, d.format), "/root/agent-n."+d.format)
	sh(d.install + " /root/agent-n." + d.format)
	secret, _, err := e.enr.MintToken(ctx, tenant, "e2e", d.name, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`ingest_endpoint: "%s:%d"
token_file: /etc/inventory-agent/enrollment.token
credential_file: /var/lib/inventory-agent/credential
state_file: /var/lib/inventory-agent/state.json
ca_file: /etc/inventory-agent/ca.pem
interval_seconds: 3600
collect_bmc: false
collect_updates: false
collect_disks: true
upgrade:
  enabled: true
  confirm_timeout_seconds: 60
`, gatewayDNS, e.port)
	copyBytes(t, c, []byte(cfg), "/etc/inventory-agent/agent.yaml", 0o640)
	copyBytes(t, c, e.ca, "/etc/inventory-agent/ca.pem", 0o644)
	copyBytes(t, c, []byte(secret+"\n"), "/etc/inventory-agent/enrollment.token", 0o600)
	sh("systemctl start inventory-agent.service")

	agentID := e.waitAgent(t, func(f upgrades.FleetEntry) bool {
		return f.Online && f.Version == vN && f.InstallType == d.format
	}, 2*time.Minute, "agent N online with its platform").AgentID
	onN1 := func(f upgrades.FleetEntry) bool { return f.AgentID == agentID && f.Online && f.Version == vN1 }

	// 1. N -> N1 through the package manager; the agent reports N1.
	u := e.request(t, agentID, vN1)
	e.waitUpgrade(t, func() { dumpJournal(t, c) }, u, store.UpgradeSucceeded, 4*time.Minute)
	if got := sh(d.packageDB); got != vN1 {
		t.Fatalf("package DB after upgrade = %q, want %s", got, vN1)
	}
	e.waitAgent(t, onN1, time.Minute, "agent reports N1")

	// 2. Tampered artifact: refused by the agent, N1 keeps running.
	e.bundle(t, vTampered)
	e.rel.SeedBundles(ctx)
	e.corrupt(t, vTampered, d.format)
	u = e.request(t, agentID, vTampered)
	got := e.waitUpgrade(t, func() { dumpJournal(t, c) }, u, store.UpgradeFailed, 3*time.Minute)
	if got.Reason != "checksum_mismatch" {
		t.Fatalf("tampered artifact reason = %q", got.Reason)
	}
	if v := sh(d.packageDB); v != vN1 {
		t.Fatalf("package DB after tampered artifact = %q", v)
	}
	if sh("systemctl is-active inventory-agent.service") != "active" {
		t.Fatal("agent stopped after a tampered artifact")
	}

	// 3. A release whose binary exits at start: rolled back to N1 within the
	// confirm timeout, the package DB shows N1 again.
	e.bundle(t, vBroken)
	e.rel.SeedBundles(ctx)
	u = e.request(t, agentID, vBroken)
	e.waitUpgrade(t, func() { dumpJournal(t, c) }, u, store.UpgradeRolledBack, 5*time.Minute)
	if v := sh(d.packageDB); v != vN1 {
		t.Fatalf("package DB after rollback = %q, want %s", v, vN1)
	}
	e.waitAgent(t, onN1, 2*time.Minute, "agent back on N1")
}

// ---- release artifacts (Linux) ----

func (e *edge) binPath(v string) string { return filepath.Join(e.build, "bin-"+v) }
func (e *edge) pkgPath(v, format string) string {
	return filepath.Join(e.build, "pkg-"+v+"."+format)
}

// buildAgent builds a linux/amd64 agent of version v that trusts the e2e key.
func (e *edge) buildAgent(t *testing.T, root, v string) {
	t.Helper()
	e.buildAgentFor(t, root, v, "linux", "amd64", e.binPath(v))
}

// brokenAgent is a "binary" that exits at start and never confirms.
func (e *edge) brokenAgent(t *testing.T, v string) {
	t.Helper()
	if err := os.WriteFile(e.binPath(v), []byte("#!/bin/sh\necho broken agent >&2\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// pack builds the deb/rpm of version v with the repository's nfpm definition.
func (e *edge) pack(t *testing.T, root, v, format string) {
	t.Helper()
	stage := t.TempDir()
	if out, err := exec.Command("cp", "-r", filepath.Join(root, "packaging"), stage).CombinedOutput(); err != nil {
		t.Fatalf("stage packaging: %v %s", err, out)
	}
	_ = os.MkdirAll(filepath.Join(stage, "bin", "pkg"), 0o755)
	b, err := os.ReadFile(e.binPath(v))
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(stage, "bin", "pkg", "inventory-agent"), b, 0o755)
	cmd := exec.Command("go", "run", nfpm, "package", "-f", "packaging/nfpm.yaml", "-p", format, "-t", e.pkgPath(v, format))
	cmd.Dir = stage
	cmd.Env = append(os.Environ(), "VERSION="+v, "ARCH=amd64")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("nfpm %s %s: %v\n%s", v, format, err, out)
	}
}

// bundle writes the dev-signed release directory of version v (deb + rpm).
func (e *edge) bundle(t *testing.T, v string) {
	t.Helper()
	var files []relFile
	for _, format := range []string{"deb", "rpm"} {
		files = append(files, relFile{OS: "linux", Arch: "amd64", InstallType: format, File: "inventory-agent-linux-amd64." + format, Src: e.pkgPath(v, format)})
	}
	e.bundleFiles(t, v, files)
}

// ---- containers ----

func startSystemd(t *testing.T, d distro) testcontainers.Container {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(d.image), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			FromDockerfile: testcontainers.FromDockerfile{Context: dir, Repo: "inventory-e2e-" + d.name, Tag: "latest", KeepImage: true},
			HostConfigModifier: func(hc *container.HostConfig) {
				hc.Privileged = true
				hc.Tmpfs = map[string]string{"/run": "rw", "/run/lock": "rw"}
				hc.CgroupnsMode = "host"
				hc.Binds = append(hc.Binds, "/sys/fs/cgroup:/sys/fs/cgroup:rw")
				hc.ExtraHosts = append(hc.ExtraHosts, gatewayDNS+":host-gateway")
			},
			WaitingFor: wait.ForExec([]string{"systemctl", "is-system-running", "--wait"}).
				WithExitCodeMatcher(func(int) bool { return true }).WithStartupTimeout(2 * time.Minute),
		},
		Started: true,
	})
	if err != nil {
		t.Skipf("systemd container unavailable (Docker with privileged containers is required): %v", err)
	}
	t.Cleanup(func() { _ = c.Terminate(ctx) })
	return c
}

func execIn(t *testing.T, c testcontainers.Container, cmd string) (int, string) {
	t.Helper()
	code, r, err := c.Exec(context.Background(), []string{"sh", "-c", cmd}, tcexec.Multiplexed())
	if err != nil {
		t.Fatalf("exec %s: %v", cmd, err)
	}
	out, _ := io.ReadAll(r)
	return code, string(out)
}

func copyTo(t *testing.T, c testcontainers.Container, src, dst string) {
	t.Helper()
	if err := c.CopyFileToContainer(context.Background(), src, dst, 0o644); err != nil {
		t.Fatal(err)
	}
}

func copyBytes(t *testing.T, c testcontainers.Container, b []byte, dst string, mode int64) {
	t.Helper()
	if err := c.CopyToContainer(context.Background(), b, dst, mode); err != nil {
		t.Fatal(err)
	}
}

func dumpJournal(t *testing.T, c testcontainers.Container) {
	t.Helper()
	_, out := execIn(t, c, "journalctl --no-pager -n 200 -u inventory-agent.service -u 'inventory-agent-upgrade-*'")
	t.Log("journal:\n" + out)
}
