# Inventory service — operations

The **inventory** service is a tenant-scoped IT **asset inventory** platform
module. Endpoint **agents** collect hardware (SMBIOS/DMI), software/OS and
network/storage inventory and report immutable **snapshots** to the central
inventory **server**, which resolves each to a stable **host** identity, keeps
the full time-series history, records what changed between snapshots, and serves
query/diff/statistics/backup over the gateway and service-to-service gRPC, plus a
Module-Federation UI.

Vocabulary note (vs the source project): here the **server** is the `inventory`
module (`inventorysvc`) and the endpoint client is the **agent**
(`inventory-agent`) — one agent per host.

## Two trust planes

- **Query/admin API** — an ordinary Freya mesh module: SPIFFE mTLS
  service-to-service, platform token via the application gateway for the browser
  (`/api/inventory`), gateway-registered (routes/permissions/abilities/nav).
- **Ingest edge** — a separate, network-isolated listener that authenticates
  untrusted off-mesh agents by a per-agent credential obtained through a
  tenant-scoped enrollment token. No shared secrets.

## Running the server

```
inventorysvc -config deploy/container.yaml     # run (applies migrations)
inventorysvc bootstrap -config <cfg>           # apply migrations and exit
```

In the containerized platform stack it comes up with one command; see
`deploy/stack/README.md`. The server:

- enrolls for its mesh SVID (`spiffe://<td>/svc/inventory`) over lcm,
- migrates its TimescaleDB schema (per-tenant RLS; snapshots are a hypertable),
- serves the browser API (via the gateway) and `inventory.v1` gRPC on `:9975`,
  the off-mesh **ingest edge** on `:9977`, and admin health/readiness on `:9810`,
- registers routes/permissions/abilities/nav with the gateway and seeds its API
  permissions into auth,
- runs maintenance workers (mark stale hosts, purge snapshots past retention).

## The agent

`inventory-agent` is a cross-platform (Windows/Linux) endpoint binary:

```
inventory-agent -ingest <host:port> -token <enrollment-token>   # one-shot enroll+collect+submit
inventory-agent -config agent.yaml -ingest <host:port> -auto-enroll-key-id ak_… -auto-enroll-key-file <file>   # same, with an auto-enrollment key (agent.yaml sets credential_file + state_file)
inventory-agent -config agent.yaml -daemon                      # enroll once, submit on an interval, hold a refresh stream
inventory-agent -o ./out                                        # collect and write JSON (no submit)
inventory-agent configure -ingest <host:port> -auto-enroll-key-id ak_… -auto-enroll-secret-stdin <<< 'aks_…'   # write the packaged agent.yaml + key file, start the service
inventory-agent -service install | uninstall                    # Windows service only
```

`-service install|uninstall` manages the Windows service. It does not create
a systemd unit: on Linux it fails with "not supported"; run the daemon under
systemd as shown below.

On first run the agent exchanges an operator-issued **enrollment token** for a
persistent per-agent credential (stored locally, 0600), then submits full
snapshots over authenticated TLS to the ingest edge and holds a reconnecting
command stream for on-demand **refresh**. It collects: hardware from the raw SMBIOS table
(BIOS/system/board/chassis/CPU/cache/memory arrays and every memory slot/ports/
slots/OEM/BIOS-language, decoded per DSP0134), physical disks (`collect_disks`),
monitors (EDID, Windows), OS/software/services/users/patches, network interfaces
and filesystems, and the host report data described below. Categories unavailable on
a platform yield empty sections, never failures.

### Installing the agent from a package

Every `v*` release carries `tangra-inventory-agent` packages for amd64 and
arm64 (`.deb` and `.rpm`, with `SHA256SUMS`); `make packages` builds the same
into `dist/`. The package installs `/usr/bin/inventory-agent`, the systemd
unit below as `/usr/lib/systemd/system/inventory-agent.service` (enabled), a
sample `/etc/inventory-agent/agent.yaml` (kept on upgrade) and
`/var/lib/inventory-agent` (0700).

```sh
sudo apt install ./tangra-inventory-agent_<version>_amd64.deb   # or: sudo dnf install ./tangra-inventory-agent-<version>-1.x86_64.rpm
sudoedit /etc/inventory-agent/agent.yaml                        # ingest_endpoint (and ca_file if pinned)
sudo install -m 0600 /dev/stdin /etc/inventory-agent/enrollment.token <<< '<token from Inventory > Agents>'
sudo systemctl start inventory-agent
```

The unit only starts once `/etc/inventory-agent/enrollment.token` or the
stored credential `/var/lib/inventory-agent/credential` exists, so an
unconfigured install stays idle instead of restarting in a loop. Upgrades
restart a running agent; `apt purge` also removes the credential and state.

### Installing the agent on Windows (MSI)

Every `v*` release carries `inventory-agent-windows-amd64.msi` and
`inventory-agent-windows-arm64.msi` (WiX, built from the released exes; not
Authenticode-signed yet: Windows SmartScreen may warn when one is opened by
hand, silent installs are unaffected) and `New-AgentTransform.ps1`. The MSI
installs `%ProgramFiles%\go-tangra\inventory-agent\inventory-agent.exe` and
the service `FreyaInventoryAgent` (LocalSystem, automatic, restarted after a
crash) running `-daemon -config %ProgramData%\go-tangra\inventory-agent\agent.yaml`.
The agent's data lives in `%ProgramData%\go-tangra\inventory-agent`
(SYSTEM and Administrators only): `agent.yaml`, `enrollment.token` or
`auto-enroll.key`, `ca.pem`, `credential`, `state.json`, `upgrade\` and
`msi-configure.log`. These files are not part of the MSI: an upgrade never
replaces them and an uninstall leaves them.

| MSI property | agent.yaml / file | |
|---|---|---|
| `INGEST` | `ingest_endpoint` | `host:port` of the ingest edge |
| `AUTO_ENROLL_KEY_ID` + `AUTO_ENROLL_KEY` | `auto_enroll`, `auto-enroll.key` | tenant enrollment key (recommended for fleets); the secret is a hidden property |
| `ENROLLMENT_TOKEN` | `token_file` → `enrollment.token` | single-use token: one host; hidden property |
| `CA_PEM_BASE64` or `CA_FILE` | `ca_file` → `ca.pem` | base64 of a PEM CA bundle, or the path of one on the host (copied) |
| `SERVER_NAME` | `server_name` | name to verify in the ingest certificate |
| `PURGE=1` | | uninstall only: also remove the data directory |

On install and upgrade the package runs `inventory-agent msi-configure` (as
SYSTEM, its command line hidden from the MSI log): it creates the data
directory and a default `agent.yaml` if missing, writes the given
properties (only those; your other edits stay), and starts the service once
the agent has an ingest endpoint and a credential, token or key. **Without
properties the install succeeds and the service stays stopped** until
configured (edit `agent.yaml`, add the token or key, `Start-Service
FreyaInventoryAgent`). An invalid property (e.g. `INGEST` without a port, a
CA that is not PEM) **fails the install** (exit 1603); the reason is in
`msi-configure.log`.

**Fleet deployment with a transform.** Make a site transform once, on any
Windows machine (Windows Installer COM API, no other tools):

```powershell
.\New-AgentTransform.ps1 -Msi .\inventory-agent-windows-amd64.msi -Ingest portal.example.org:9977 `
    -AutoEnrollKeyId ak_0123456789abcdef01234567 -AutoEnrollKey (Get-Content .\site-key.txt) `
    -CaFile .\ingest-ca.pem -Out .\site.mst            # -CaPath C:\certs\ca.pem: a CA already on the hosts
msiexec /i inventory-agent-windows-amd64.msi TRANSFORMS=site.mst /qn /l*v agent-install.log
```

- **GPO**: Computer Configuration > Software Settings > Software
  installation > New package (UNC path to the MSI) > Advanced >
  Modifications > add `site.mst`. Use one MSI + transform per architecture.
- **Intune**: a Line-of-business app takes no transform; package the MSI,
  the MST and an install command (`msiexec /i inventory-agent-windows-amd64.msi
  TRANSFORMS=site.mst /qn`) as a Win32 app (`.intunewin`); detection rule:
  registry `HKLM\SOFTWARE\go-tangra\inventory-agent`, value `InstallType`
  equals `msi` (present for any installed version, so self-upgrades do not
  trigger a reinstall).
- **SCCM/ConfigMgr**: an MSI deployment type with the program
  `msiexec /i inventory-agent-windows-amd64.msi TRANSFORMS=site.mst /qn`.
- One host by hand: `msiexec /i inventory-agent-windows-amd64.msi INGEST=portal.example.org:9977 ENROLLMENT_TOKEN=<token> /qn`.

**The transform holds a secret in clear text** (key or token) — anyone who
can read the MST can enroll agents with it. Enrollment tokens are
**single-use** and expire after `enroll.token_ttl_seconds` (default one
hour): a token transform enrolls exactly one host. For a fleet use an
**auto-enrollment key** (see below) restricted to the site's networks, with
an expiry and an enrollment limit, and disable or rotate it after the
rollout. The secret only matters until a host has its credential; agents
that are already enrolled ignore it. Keep the MST on a share only the
deployment system (computer accounts) can read. The properties are marked
hidden, so a verbose MSI log does not contain them.

**Upgrades.** The MSI's UpgradeCode is fixed and every version replaces the
installed one (MajorUpgrade, downgrades allowed); the configuration and
credential stay. Enrolled MSI agents report install type `msi` and upgrade
themselves (see "Agent self-upgrade"): no transform is needed for upgrades
or reinstalls — deploy a newer MSI by GPO/Intune/SCCM, or let the platform
upgrade the agents. A host that runs the agent as a binary install
(`-service install`) must remove that service first (`inventory-agent
-service uninstall`; its config is elsewhere) before installing the MSI.

**Uninstall.** Programs and Features, or `msiexec /x
inventory-agent-windows-amd64.msi /qn` (or `/x {product code}`): removes
the program, the service and its registration and keeps
`%ProgramData%\go-tangra\inventory-agent` (reinstalling picks up the same
identity). `msiexec /x inventory-agent-windows-amd64.msi PURGE=1 /qn` also
deletes the data directory, credential included (the agent's record stays
in the console until you delete it there).

**Building it.** `packaging/windows/build-msi.ps1 -Exe <exe> -Version <x.y.z>
-Arch amd64|arm64 -Out <msi>` with WiX Toolset 5.0.2 (`dotnet tool install
--global wix --version 5.0.2`); CI job `msi` builds both on windows-latest and
installs the amd64 one as a smoke test. The MSI ProductVersion is
`MAJOR.MINOR.PATCH` of the release (pre-release suffixes are dropped).
Authenticode signing is prepared in CI: set the repository secrets
`WINDOWS_SIGNING_CERT_PFX_BASE64` and `WINDOWS_SIGNING_CERT_PASSWORD` and
the exes inside the MSIs and the MSIs are signed with `signtool`.

### Automatic enrollment (without a token)

A tenant can let agents enroll without a single-use token (feature 029), e.g.
when go-tangra-client or configuration management installs agents on many
hosts. In **Inventory > Agents > Automatic enrollment** an inventory
administrator (`agents:manage`) turns the tenant switch on and creates
**enrollment keys**. Each key has a name, the networks agents may enroll from
(required; a bare address is one host; `/0` is refused), an optional expiry
and an optional enrollment limit, and can be disabled, edited, rotated or
deleted at any time. Its secret (`aks_…`) is shown once, at creation or
rotation; afterwards only the public key id (`ak_…`) is visible.

```sh
sudo inventory-agent configure -ingest <host:9977> -auto-enroll-key-id ak_… -auto-enroll-secret-stdin <<< '<secret aks_… from the console>'
# configure stores the secret in /etc/inventory-agent/auto-enroll.key (0600), sets
# ingest_endpoint and auto_enroll in /etc/inventory-agent/agent.yaml (comments and
# other settings kept; nothing written if the result is invalid), then enables and
# restarts inventory-agent (-no-start: only write). By hand instead:
sudo install -m 0600 /dev/stdin /etc/inventory-agent/auto-enroll.key <<< '<secret aks_… from the console>'
sudoedit /etc/inventory-agent/agent.yaml     # auto_enroll: { key_id: ak_…, key_file: /etc/inventory-agent/auto-enroll.key }
sudo systemctl start inventory-agent
# or: inventory-agent -daemon -config /etc/inventory-agent/agent.yaml -ingest <host:9977> -auto-enroll-key-id ak_… -auto-enroll-key-file /etc/inventory-agent/auto-enroll.key
#     (-config is required: credential_file and state_file come from it)
```

The agent uses the key only when it has no stored credential and no token
file exists. The key never travels: the request carries
`AutoEnrollProof{key_id, timestamp, nonce, signature}` where signature is
base64url(HMAC-SHA256(secret, canonical message)) over the key id, the unix
timestamp, the nonce and the request identity (hardware UUID, machine id,
hostname) — see `sdk/pkg/autoenroll` (`NewProof`, `Message`, a fixed test
vector) for other implementations such as go-tangra-client. The ingest edge
accepts it only when the tenant switch is on, the key is enabled, not
expired and under its limit, the **caller's address** (the TCP peer of the
ingest connection) is inside the key's networks, the signature matches, the
timestamp is within 5 minutes of the server clock and the nonce was not used
before. Every refusal is the same `PermissionDenied`; the reason
(`address_not_allowed`, `bad_signature`, `stale_timestamp`, `replay`,
`tenant_disabled`, `key_disabled`, `key_expired`, `key_exhausted`,
`rate_limited`, `state_changed`) is audited in the key's tenant
(`auto_enroll_refused`, at most once per key, reason and address every 10 s).
A key accepts at most 60 enrollments per minute per replica, so a leaked
secret cannot mint agents quickly; set an enrollment limit on keys that only
serve a known batch of hosts. Accepted enrollments are audited as `agent_auto_enrolled` with
the key id and address, and the fleet view shows which key enrolled an agent.

Because the address check uses the TCP peer, the ingest port must be reached
directly (Docker's published ports keep the client address); a TCP proxy or
NAT in front of it makes every agent appear with the proxy's address. Key
secrets are sealed with the module KEK and never exported by backups.

### Running the agent under systemd

```ini
# /etc/systemd/system/inventory-agent.service
[Unit]
Description=go-tangra inventory agent
Wants=network-online.target
After=network-online.target

[Service]
ExecStart=/usr/local/bin/inventory-agent -config /etc/inventory-agent/agent.yaml -daemon
Restart=on-failure
RestartSec=30
# root reads SMBIOS, /dev/ipmi0 (BMC) and the package managers' state.
User=root
StateDirectory=inventory-agent
NoNewPrivileges=yes
ProtectHome=yes
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
```

`systemctl daemon-reload && systemctl enable --now inventory-agent`. Keep
`credential_file` and `state_file` under `/var/lib/inventory-agent`.

### Host report collection

What the agent reports for the IPAM host sync, per platform:

| Data | Linux | Windows |
|---|---|---|
| interfaces: kind, speed, master, VLAN, addresses with prefix and DHCP/temporary/deprecated flags, gateway, default route | sysfs + rtnetlink (5 s budget) | `GetAdaptersAddresses` |
| primary IPv4/IPv6 | first global, non-temporary address of the lowest-metric default-route interface | same |
| virtualization role and kind | container markers, WSL, Xen, SMBIOS, cpuinfo | SMBIOS |
| BMC LAN settings | OpenIPMI `/dev/ipmi0`, 10 s budget | not collected |
| Proxmox guests (VMID, name, MACs) | `/etc/pve/qemu-server`, `/etc/pve/lxc` | not collected |
| update state, pending and security updates | apt, dnf, yum, apk, pacman (`checkupdates`) | `unknown` |

Bounds: 256 interfaces, 64 addresses per interface, 1000 guests, 32 MACs per
guest, 5000 pending updates, 8 BMC ports; the excess is counted in the
snapshot's `truncated` counters, and the ingest edge enforces the same bounds.

Agent options (`agent.yaml`):

```yaml
collect_bmc: true              # read-only BMC LAN parameters (Linux)
collect_updates: true          # package update state (Linux)
refresh_package_lists: false   # never refresh package lists unless enabled
update_timeout_seconds: 120    # 30-600, whole update collection
```

- **BMC**: needs root and the `ipmi_devintf` and `ipmi_si` kernel modules
  (`modprobe ipmi_devintf ipmi_si`, or load them at boot). The agent never loads
  modules. It reads only IPMI LAN parameters 3 (IP), 4 (IP source), 5 (MAC),
  6 (subnet mask), 12 (default gateway) and 20 (VLAN id): never parameter 16
  (community string) and no user, password, session or cipher command. No
  device, no permission or a timeout means "no BMC".
- **Updates**: the agent reads the package lists the OS keeps fresh (apt/dnf
  timers) and does **not** run `apt update`, `dnf makecache` or `apk update`
  by default. With `refresh_package_lists: true` it refreshes at most once per
  24 h. Every command runs without a shell, with `LANG=C`, a 60 s deadline, and
  the whole collection stops at `update_timeout_seconds`. pacman needs
  `pacman-contrib` (`checkupdates`); without it the state is `unsupported`.

### Hardware and disks

| Data | Linux | Windows |
|---|---|---|
| SMBIOS (BIOS, system, board, chassis, processors, memory arrays and slots) | `/sys/firmware/dmi/tables/DMI` (root), go-smbios fallback | `GetSystemFirmwareTable` via go-smbios |
| physical disks: name, model, serial, size, SSD/HDD/NVMe, interface, removable | `/sys/block` (loop, ram, zram, dm, md excluded) | `Get-PhysicalDisk` / `Win32_DiskDrive` |
| filesystem to disk | `/proc/self/mountinfo` + sysfs holders | partitions to disk number |

Bounds: 256 disks, 1024 memory slots, 64 memory arrays, 256 processors, 1024 filesystems, 16 type-detail flags per module.
Each category reports its availability (`ok`, `partial`, `unavailable`,
`unsupported`, `unknown`) instead of failing the snapshot.

```yaml
collect_disks: true            # physical disks and filesystem-to-disk mapping
```

### Agent self-upgrade

Agents from 4.4.0 on upgrade themselves on request (see the
[README](../README.md#agent-self-upgrade) for the model). Requirements and
knobs:

- **Linux**: systemd (the helper runs as a transient unit
  `inventory-agent-upgrade-<id>` and restarts `inventory-agent.service`);
  deb/rpm installs keep the package database right (`dpkg -i
  --force-confold`, `rpm -U [--oldpackage]`); other installs swap the binary.
  Without systemd the request fails `unsupported_install`.
- **Windows**: the service `FreyaInventoryAgent`, upgraded by a detached
  helper (a staged copy of the agent). **MSI installs** (install type `msi`:
  the MSI registered the running exe under
  `HKLM\SOFTWARE\go-tangra\inventory-agent`) download the release's MSI —
  listed in the separately signed `agent-release-msi.json`, verified like
  every artifact — and the helper runs `msiexec /i <msi> /qn /norestart`
  (log `<staging>\<version>\*.msiexec.log`): the MajorUpgrade replaces the
  package, the configuration stays, the package starts the service. A failed
  msiexec has already rolled its own transaction back; when the new version
  fails or does not confirm in time the helper reinstalls the previous
  version's MSI, which the agent downloaded into staging before starting
  (`rolled_back`; if that fails too, the previous exe is put back:
  `package_db_mismatch`, reinstall the MSI). Other Windows installs swap the
  binary in place and restart the service.
- **One manual install** of 4.4.0 per host. Older agents show
  `manual_upgrade_required` in the fleet view.
- Staging: `/var/lib/inventory-agent/upgrade` (0700, root; Windows:
  `%ProgramData%\go-tangra\inventory-agent\upgrade`), the two newest versions are kept.

```yaml
upgrade:
  enabled: true                  # false: ignore platform requests (`inventory-agent update` still works)
  confirm_timeout_seconds: 300   # 60-1800: the new version must connect and submit, else rollback
  # staging_dir: /var/lib/inventory-agent/upgrade
```

On the host: `inventory-agent update -check [-config agent.yaml]` (exit 0 up
to date, 10 upgrade available, 1 error, 2 another upgrade running) and
`inventory-agent update` (root/Administrator). Reason codes in the fleet view
and the audit trail: `signature_invalid`, `unknown_key`, `checksum_mismatch`,
`size_mismatch`, `platform_mismatch`, `version_mismatch`, `downgrade_refused`,
`disk_full`, `download_failed`, `install_failed`, `start_timeout`,
`unsupported_install`, `busy`, `package_db_mismatch` (rolled back by binary
restore; reinstall the package), `expired`.

Releases list the MSIs in a second manifest, `agent-release-msi.json` +
`.sig` (same key and version): agents released before MSI support refuse a
main manifest that names a platform they do not know, so the main
`agent-release.json` keeps the eight deb/rpm/binary artifacts. `agent-release
verify -require-msi` and the server's import check both.

Server side (`agent_releases` in `container.yaml`):

```yaml
agent_releases:
  bundle_dir: /app/agent-releases   # signed releases shipped in the image ("" = none)
  keep_versions: 5                  # 2-50 releases kept in PostgreSQL (~80 MB each); current, pins and active targets always kept
  max_concurrent_downloads: 20      # 1-500 per server instance; one download per agent
  chunk_bytes: 1048576              # 64 KiB-1 MiB storage and download chunk
  request_ttl_hours: 168            # pending/delivered requests expire
  progress_timeout_minutes: 15      # downloading/installing without a report fails
```

At start the server verifies every bundled release with its compiled keyring
(refused bundles are logged and audited `agent_release_imported` refused) and
copies it into PostgreSQL under an advisory lock, so several replicas seed
once. Import a release for an offline site or another version from a verified
directory (`<version>/agent-release.json`, `.sig` and the artifacts):

```sh
inventorysvc agent-release import -config /app/deploy/container.yaml /path/to/4.4.2
```

Automatic upgrades (`GET/PUT /api/inventory/v1/agents/upgrade-policy`,
`POST .../resume`): the scheduler runs every minute per tenant under a
cluster-wide lock, upgrades outdated online agents inside the window (oldest
version first) up to `max_concurrent` (one at a time until an agent runs the
target version), and pauses the policy on the first failed or rolled-back
automatic upgrade (audit `upgrade_policy_paused`).

## Configuration

Server `container.yaml` sections: `db`, `valkey`, `kek` (envelope key),
`ingest` (`addr` — the off-mesh listener; `tls_cert_file`/`tls_key_file`/
`tls_reload_seconds` — its TLS certificate; `insecure` — plaintext, dev only;
see [Ingest TLS](#ingest-tls)), `registry`
(shared agent-connection registry; Valkey-backed when configured, else
in-memory), `retention` (`days`), `stale` (`after_seconds`), `jobs`, `events`,
`gateway`, `enroll` (`token_ttl_seconds` — minted enrollment-token lifetime),
`mesh_enroll` (the server's own SVID enrollment), `limits_inventory`
(`max_request_bytes`, `max_snapshot_bytes`), `agent_releases` (agent
self-upgrade, see [above](#agent-self-upgrade)), `cert_delivery`,
`module_delivery` and `teleport_join` (see below), and `host_reports`
(`consumers` — mesh service names allowed to call HostReportService, default
`[ipam, asset]` (asset reads the virtualization role for its inventory-sync filter); `max_page_bytes` — bound of one ListHostReports page, default 3 MiB). Framework `server`/`admin`/
`discovery` sections supply the mesh gRPC/HTTP and admin listeners.

## Ingest TLS

The ingest edge serves server-authenticated TLS (minimum TLS 1.2; current
agents negotiate 1.3). Agents authenticate with their per-agent credential in
call metadata, so no client certificate is requested.

```yaml
ingest:
  addr: 0.0.0.0:9977
  tls_cert_file: /app/deploy/ingest/tls.crt   # PEM chain, leaf first
  tls_key_file: /app/deploy/ingest/tls.key
  tls_reload_seconds: 60                      # optional; 0 = 60
```

- The certificate must carry a DNS (or IP) SAN matching the name agents dial.
- The pair is re-read every `tls_reload_seconds`; a renewed certificate needs
  no restart. A pair that fails to load on reload is logged and the current
  certificate stays in use.
- Unless `insecure: true` is set, `tls_cert_file` and `tls_key_file` are
  required, and a missing or unloadable pair refuses start.
- `insecure: true` serves plaintext and is refused with `env: production`. It is
  for the development stack only, and it cannot be combined with the TLS keys.

Agent side (`agent.yaml`, or the matching flags):

```yaml
ingest_endpoint: inventory.example.org:9977
token_file: /etc/inventory-agent/token
credential_file: /var/lib/inventory-agent/credential
ca_file: /etc/inventory-agent/ingest-ca.pem   # optional (-ca-file)
server_name: inventory.example.org            # optional (-server-name)
```

With `insecure: false` (the default) the agent always verifies the server
certificate. Without `ca_file` it uses the operating-system roots. With
`ca_file` it trusts **only** the CAs in that PEM bundle (for a private CA), and
a certificate from any other CA is refused. `server_name` overrides the name
checked against the certificate, which is otherwise the endpoint host. The agent
refuses `insecure` combined with `ca_file` or `server_name`. A plaintext
(`-insecure`) agent cannot talk to a TLS ingest edge.

## Hosts, snapshots, change tracking

A submission is resolved to a host by **hardware UUID → machine id → hostname**
within the agent's tenant (created on first sighting, updated thereafter). Each
submission is stored as an immutable snapshot (hypertable, keyed by host +
collected time) with the full payload plus normalized, queryable component tables
(processors, memory modules, disks, network interfaces, software, services,
monitors). On ingest the server diffs the new snapshot against the host's
previous one and records a **change history** (added/removed/modified per
category); a `diff` API compares any two snapshots.

## Host reports (IPAM)

`inventory.v1.HostReportService` is served on the mesh gRPC listener only (no
gateway route). It exposes, per host, a projection of the latest snapshot
(identity, interfaces, addresses, virtualization, BMC, guests, update state and
the packages with a pending update) with a digest and the time the projection
last changed:

- `ListReportTenants(changed_since)` — tenants with a changed host (cross-tenant);
- `ListHostReports(tenant, changed_since, view full|digest, limit ≤ 200, cursor)` —
  ordered by change time, pages bounded by `host_reports.max_page_bytes`;
- `GetHostReport(tenant, host)`.

A caller needs both the inbound policy rule and its service name in
`host_reports.consumers`. `deploy/policy.yaml` carries the rules for IPAM and asset (`asset-sync`); IPAM:

```yaml
  - id: ipam-hostsync
    from: ["spiffe://example.org/svc/ipam"]
    to: ["inventory"]
    operations: ["/inventory.v1.HostReportService/ListReportTenants",
                 "/inventory.v1.HostReportService/ListHostReports",
                 "/inventory.v1.HostReportService/GetHostReport",
                 "/grpc.health.v1.Health/Check"]
    effect: allow
```

Production stacks copy their own policy file (go-tangra-docker
`policies/inventory.yaml`): add the rule there, with the real trust domain,
when deploying this version. Without it IPAM's host sync reports `degraded` and
writes nothing. Deploy the server before rolling out new agents: an older server
drops the new report fields.

## Certificate delivery (deployer, feature 033)

The deployer's `inventory-agent` provider delivers lcm certificates to agents
through `inventory.v1.CertificateDeliveryService` (mesh only, references
only). Inventory persists one delivery item per host, pushes a `CERTIFICATE`
command carrying the item id and, when the agent pulls the item over the
ingest edge, downloads the certificate (and retained key) from lcm, validates
and relays it, and keeps nothing. Server switch (off by default):

```yaml
cert_delivery:
  enabled: true
  sources: ["deployer"]          # mesh services allowed to create deliveries (on top of the policy)
  lcm_service: lcm               # discovery name of lcm (discovery.static.lcm)
  pending_ttl_hours: 168         # 1-720
  report_timeout_minutes: 15     # 5-120
  max_concurrent_fetches: 50     # 1-500 per replica
  lcm_timeout_seconds: 10        # 2-60
  allow_plaintext_ingest: false  # dev stack with ingest.insecure only; refused in production
```

Two mesh rules are needed. `deploy/policy.yaml` here carries the inventory
side; lcm's `deploy/policy.yaml` carries `inventory-download`:

```yaml
  - id: deployer-cert-delivery           # policies/inventory.yaml
    from: ["spiffe://example.org/svc/deployer"]
    to: ["inventory"]
    operations: ["/inventory.v1.CertificateDeliveryService/CreateCertificateDelivery",
                 "/inventory.v1.CertificateDeliveryService/GetCertificateDelivery",
                 "/inventory.v1.CertificateDeliveryService/PreviewCertificateTargets",
                 "/inventory.v1.CertificateDeliveryService/VerifyHostCertificates",
                 "/inventory.v1.CertificateDeliveryService/MarkCertificateRevoked",
                 "/grpc.health.v1.Health/Check"]
    effect: allow
  - id: inventory-download               # policies/lcm.yaml
    from: ["spiffe://example.org/svc/inventory"]
    to: ["lcm"]
    operations: ["/lcm.v1.Certificates/Download"]
    effect: allow
```

Production stacks copy both into go-tangra-docker `policies/inventory.yaml`
and `policies/lcm.yaml`, add the `cert_delivery` section to
`configs/inventory.yaml` and, for the deployer, `discovery.static.inventory:
["inventory:9975"]` and `inventory: { service: inventory }` to
`configs/deployer.yaml` (go-tangra-docker branch `033-agent-cert-delivery`
prepares all of it). The development stack in go-tangra `deploy/stack`
needs the same three changes in `configs/inventory.yaml` and
`configs/deployer.yaml`; its images already carry the policies of their
release (inventory ≥ 4.7.0, lcm with the `inventory-download` rule).

**Lifecycle.** An item is `pending` (agent offline: replayed, at most 50 per
connect, when it reconnects), `delivered` (command pushed), `fetched`
(material served once to the item's own agent, at most 5 fetches) and ends
`installed`, `unchanged`, `failed`, `hook_failed`, `unsupported`,
`superseded` (a newer delivery of the same host and name, or the host
already holds a later-expiring certificate for an automatic deployment),
`expired` (not picked up within `pending_ttl_hours`, or not reported within
`report_timeout_minutes` — keep that above the agents'
`hook_timeout_seconds`) or `cancelled` (user, certificate revoked, agent
revoked, host deleted). A deployer retry re-arms failed items (same item id,
next attempt, at most 5); every transition writes its audit row in the same
transaction (`cert_delivery_requested`, `_delivered`, `_fetched`,
`_installed`, `_unchanged`, `_failed`, `_hook_failed`, `_unsupported`,
`_superseded`, `_expired`, `_cancelled`, `_rearmed`,
`host_certificate_revoked`).

**Refusals.** A fetch or report for an item that is not the caller's own,
not active, past its delivery window or out of fetches answers `NotFound`
(no oracle) and is audited as `cert_delivery_refused` (reason `not_found`,
`not_active`, `fetch_limit`, `plaintext`, `source_not_allowed`; at most one
row per actor and reason in 10 s, the next row counts the suppressed ones).
A host claimed by more than one non-revoked agent is `unsupported` with
reason `ambiguous_agent` and receives nothing: an agent binds itself to a
host by the identity it reports, so revoke the stale or foreign agent
(Inventory > Agents) and deploy again. An idempotency key reused for another
certificate, name or key policy is refused (`InvalidArgument`).

**Metrics.** `inventory.cert_deliveries` (state, reason),
`inventory.cert_delivery_refusals` (reason) and
`inventory.cert_delivery_lcm_seconds` (outcome).

## Module delivery (gateway add-module wizard, feature 037)

**Modules > Add > Deliver to a host** in the console hands a rendered module
bundle (compose file, rendered configuration, `.env` with the join token and
store passwords) straight to the host's enrolled agent instead of a zip
download. The gateway calls `inventory.v1.ModuleDeliveryService` (mesh only,
references only): inventory stores one item per host and module and pushes
a `MODULE` command carrying the item id. When the agent pulls the item with
`FetchModuleBundle`, inventory asks the gateway to render the bundle at that
moment (`inventory.v1.ModuleBundleSource/RenderModuleBundle`, served by the
gateway, for the verified agent's host), checks its size (at most 12 MiB)
and SHA-256, relays it as a header plus chunks of at most 1 MiB, zeroes its
buffer and keeps nothing. Server switch (off by default):

```yaml
module_delivery:
  enabled: true
  sources: [gateway]              # mesh services allowed to call ModuleDeliveryService (on top of the policy)
  source_service: gateway         # discovery name of the service serving ModuleBundleSource
  report_timeout_minutes: 30      # 5-120; keep it above the agents' modules.hook_timeout_seconds
  max_concurrent_fetches: 20      # 1-500 per replica (one per agent)
  source_timeout_seconds: 30      # 2-120, one RenderModuleBundle call
  allow_plaintext_ingest: false   # dev stack with ingest.insecure only; refused in production
```

Policies: inventory's `gateway-forwards` rule already admits the gateway to
every inventory method (the handler additionally requires `gateway` in
`module_delivery.sources`). The gateway's policy (portal `deploy/policy.yaml`,
production `policies/gateway.yaml`) needs the rule that lets inventory
render:

```yaml
  - id: inventory-module-bundle
    from: ["spiffe://example.org/svc/inventory"]
    to: ["gateway"]
    operations: ["/inventory.v1.ModuleBundleSource/RenderModuleBundle"]
    effect: allow
```

and inventory needs `discovery.static.gateway` (it already has it for the
gateway registration). The gateway's `catalogue.agent_delivery.
inventory_service` names inventory. Agents need release ≥ 4.8.0 and the
`modules` section of `agent.yaml` (enabled by default, directory
`/opt/tangra/modules`, see `packaging/agent.yaml`); only the local
configuration chooses the directory, the owner and the hook
(`packaging/examples/module-compose-up.sh` is an example hook running
`docker compose up -d` in `MODULE_DIR`). The agent announces `module.v1`
only on Linux and over TLS (or with `modules.allow_insecure_transport`).

**Eligibility.** `ListModuleTargets` reports each non-retired host's
capability: `enabled`, `disabled_on_host` (agent ≥ 4.8.0 without
`module.v1`), `upgrade_required`, `not_supported_platform` (Windows),
`no_agent` or `ambiguous_agent` (more than one non-revoked agent claims the
host: revoke the stale or foreign one), with the latest snapshot's
addresses (no loopback or link-local, at most 16) for the wizard's
pre-fill. `CreateModuleDelivery` refuses any other host with
`FailedPrecondition` whose message is exactly the reason token (also
`retired`), stores nothing and audits `module_delivery_refused`; while
`module_delivery.enabled` is false every method answers `FailedPrecondition`
`disabled_on_server`.

**Lifecycle.** An item is `pending` (agent offline: replayed, at most 50 per
connect, until it expires), `delivered` (command pushed), `fetched`
(bundle relayed to the item's own agent; at most 5 fetches, each counted
even when the gateway fails) and ends `installed`, `failed`, `hook_failed`,
`unsupported` (the agent stopped announcing `module.v1`, or a second agent
claimed the host), `superseded` (a newer delivery for the same host and
module) or `expired` (past the join's expiry). It fails with
`source_refused` when the gateway answers `NotFound` (join unknown, expired,
for another host, or out of renders), `fetch_budget` after five fetches that
the gateway could not serve, and `report_timeout` when a fetched item is not
reported within `report_timeout_minutes`. The agent never overwrites
`<directory>/<module>` (`already_installed`): a reinstall means removing the
directory first, since a new bundle carries new store passwords. Agent
reasons: `invalid_module`, `invalid_bundle`, `checksum_mismatch`,
`too_large`, `already_installed`, `write_failed`, `disk_full`, `hook_failed`,
`hook_timeout`, `hook_refused`, `disabled_locally`, `busy`, `fetch_failed`.
Every transition writes its audit row in the same transaction
(`module_delivery_created`, `_delivered`, `_fetched`, `_installed`,
`_failed`, `_hook_failed`, `_unsupported`, `_superseded`, `_expired`,
`_refused`); rows, commands and logs carry ids, module, version, state and
reason only, never bundle bytes, the token or a password.

**Refusals.** A fetch or report for an item that is not the caller's own,
not active, expired or out of fetches answers `NotFound` (no oracle) and is
audited as `module_delivery_refused` (reason `not_found`, `not_active`,
`fetch_limit`, `plaintext`, `source_not_allowed`, `not_fetched`; at most one
row per actor and reason in 10 s).

**Metrics.** `inventory.module_deliveries` (state, reason),
`inventory.module_delivery_refusals` (reason) and
`inventory.module_delivery_source_seconds` (outcome: ok, refused,
bad_bundle, unavailable).

## Teleport join (teleport module SSH-node enrollment, feature 038)

The teleport module (go-tangra-teleport, `specs/002-agent-ssh-enrollment`)
enrolls inventory hosts as Teleport SSH nodes through their enrolled
agents. It calls `inventory.v1.TeleportJoinDeliveryService` (mesh only,
references only: host id, cluster id, its own enrollment id): inventory
stores one item per host and cluster and pushes a `TELEPORT_JOIN` command
carrying the item id. When the agent pulls the item with
`FetchTeleportJoin`, inventory asks the teleport module for the join
material at that moment (`inventory.v1.TeleportJoinSource/RenderTeleportJoin`,
served by the teleport module, for the verified agent's host): a
single-use provision token (role Node), the proxy address, the CA pins, the
cluster's Teleport version and static `tangra.io/` labels. Inventory relays
it to the item's own agent and keeps no token material anywhere (not in
the database, the audit, logs or metrics). Server switch (off by default):

```yaml
teleport_join:
  enabled: true
  sources: [teleport]             # mesh services allowed to call TeleportJoinDeliveryService (on top of the policy)
  source_service: teleport        # discovery name of the service serving TeleportJoinSource
  report_timeout_minutes: 30      # 15-180; keep it above the agents' teleport.timeout_minutes
  max_concurrent_fetches: 20      # 1-500 per replica (one per agent)
  source_timeout_seconds: 10      # 2-120, one RenderTeleportJoin call
  allow_plaintext_ingest: false   # dev stack with ingest.insecure only; refused in production
```

Policies: inventory's policy has the rule `teleport-join` (in
`deploy/policy.yaml` and the bundle):

```yaml
  - id: teleport-join
    from: ["spiffe://example.org/svc/teleport"]
    to: ["inventory"]
    operations: ["/inventory.v1.TeleportJoinDeliveryService/*",
                 "/grpc.health.v1.Health/Check"]
    effect: allow
```

and the handler additionally requires the caller in
`teleport_join.sources`. The teleport module's policy needs a rule that
lets inventory call `/inventory.v1.TeleportJoinSource/RenderTeleportJoin`,
and inventory needs `discovery.static.teleport`. Agents need the release
with feature 038 and the `teleport` section of `agent.yaml` (enabled by
default, see `packaging/agent.yaml`).

**Agent.** A Linux agent always announces `teleport.v1`; with
`teleport.enabled: false` it answers every join with `disabled_locally`.
It handles one join at a time (another is `busy`) and refuses, before
fetching (so the token is not spent), a host without systemd or on an
architecture other than amd64/arm64 (`unsupported_platform`) and a host
that already has `/etc/teleport.yaml` or an active or enabled teleport unit
(`already_installed`). It validates the material strictly
(`invalid_material`: version `x.y.z`; proxy `host:port`, DNS name or a
non-loopback, non-link-local IP; 1-4 `sha256:<hex>` CA pins; a printable
token without whitespace of at most 256 bytes; at most 64 labels under
`tangra.io/`), reports `installing`, downloads
`https://cdn.teleport.dev/teleport-v<version>-linux-<arch>-bin.tar.gz`
(fixed origin; at most 512 MiB) and checks it against the published
`.sha256` (`checksum_mismatch`), installs only the `teleport` binary to
`/usr/local/bin/teleport` (0755), writes `/etc/teleport.yaml` (0600:
`version: v3`, nodename = hostname, `data_dir: /var/lib/teleport`, token
join, `proxy_server`, `ca_pin`, only `ssh_service` with the labels) and
`/etc/systemd/system/teleport.service`, runs `systemctl daemon-reload` and
`systemctl enable --now teleport`, and reports `joined` with the node's
`/var/lib/teleport/host_uuid` once the unit is active and that file
exists, within `teleport.timeout_minutes` (default 15). Any failure after
the configuration was written rewrites it with an empty `token_name` and
stops and disables the unit (`download_failed`, `install_failed`,
`join_failed`, `timeout`); such a token-free configuration of the agent
does not count as `already_installed`, so the join can be retried.

**Eligibility.** `ListTeleportJoinTargets` (by query or host ids) reports
each host's facts (hostname, OS, architecture, manufacturer, model, tags)
for the module's labels, and its capability: `enabled`, `upgrade_required`
(agent without `teleport.v1`), `not_supported_platform` (not Linux),
`no_agent`, `ambiguous_agent` or `retired`. `CreateTeleportJoin` refuses any
other host with `FailedPrecondition` whose message is exactly the reason
token, stores nothing and audits `teleport_join_refused`; while
`teleport_join.enabled` is false every method answers `FailedPrecondition`
`disabled_on_server`. A repeated create with the same enrollment id returns
the existing item with `created: false`; a new enrollment for the same host
and cluster supersedes the active one. `GetTeleportJoins` reads up to 200
items by enrollment id; `CancelTeleportJoin` cancels an active item.

**Lifecycle.** An item is `pending` (agent offline: replayed, at most 50
per connect, until it expires), `delivered`, `fetched` (material relayed;
at most 5 fetches, each counted even when the source fails), `installing`
and ends `joined` (with the node host uuid), `failed`, `unsupported`,
`superseded`, `expired` or `cancelled`. It fails with `source_refused` when
the teleport module answers `NotFound`, `fetch_budget` after five fetches,
and `report_timeout` when a fetched or installing item is not reported
within `report_timeout_minutes`. A report for a terminal item or a
repeated report answers `accepted: false`; report details are sanitised
and at most 256 bytes. Every transition writes its audit row in the same
transaction (`teleport_join_created`, `_superseded`, `_delivered`,
`_fetched`, `_installing`, `_joined`, `_failed`, `_unsupported`, `_expired`,
`_cancelled`, `_refused`) with ids, state and reason only.

**Refusals.** A fetch or report for an item that is not the caller's own,
not active or out of fetches answers `NotFound` and is audited as
`teleport_join_refused` (reason `not_found`, `not_active`, `fetch_limit`,
`plaintext`, `source_not_allowed`, `not_fetched`; at most one row per actor
and reason in 10 s).

**Metrics.** `inventory.teleport_joins` (state, reason),
`inventory.teleport_join_refusals` (reason) and
`inventory.teleport_join_source_seconds` (outcome: ok, refused,
bad_material, unavailable).

## On-demand refresh & live status

`POST /api/inventory/v1/agents/{host_id}/refresh` delivers a refresh command to
the host's connected agent through the shared registry (Valkey pub/sub, so it
works across horizontally-scaled server instances) and reports whether it was
delivered. agent-online/offline and snapshot-received events publish to the
platform bus (`platform:events:<tenant>`) for the gateway SSE hub, so the UI
updates live.

## Security notes

- Off-mesh agents are untrusted until enrolled; **enrollment tokens** are
  tenant-scoped, single-use and expiring; **auto-enrollment keys** (feature
  029, off by default) are tenant-scoped, network-restricted, optionally
  expiring and limited, and proven with an HMAC that never reveals the key. Per-agent and enrollment credentials
  are **sealed** (envelope encryption + KEK) and never returned in any response,
  log, audit entry or backup.
- The ingest edge binds every accepted submission to the verified agent's
  tenant/host scope — an agent cannot write another tenant's data. It is
  network-isolated from the mesh API and bounds submission size, rejecting
  oversized/malformed payloads with no partial write.
- Per-tenant PostgreSQL row-level security isolates all data; the shared
  connection registry and event bus are tenant-partitioned. Trusted worker paths
  (stale marking, retention purge) run under a scoped system subject.
- Every ingest, enrollment, refresh, deletion and admin action is recorded in the
  append-only, tamper-evident audit trail.
- Agent upgrades: only releases signed with a key compiled into the agent are
  installed (manifest signature, then size and SHA-256 of the streamed
  artifact); the server re-verifies bundles and imports with its own keyring.
  Downloads need the agent's credential and an active request of that agent
  (or its own current version for rollback), are capped per agent and per
  instance and time-bounded. Key custody and rotation: [SECURITY.md](../SECURITY.md).

## Backup

`POST /api/inventory/v1/backup/export` exports the tenant's hosts, their latest
snapshots (or full history when requested), tags and change history, versioned by
schema; agent/enrollment secrets are never included. `POST
/api/inventory/v1/backup/import` recreates them (mode `skip` or `overwrite`),
preserving ids.

## UI

The remote under `services/inventory/ui` is built on the shared kit `@freya/ui` (FlyonUI + Zod,
see `docs/frontend.md`): forms validate through Zod schemas in `src/schemas/`, the
shell provides the theme and shared singletons, and `npm run lint` runs
`check-no-legacy`. Rebuild the image after UI changes; the Dockerfile builds `ui/kit`
first.
