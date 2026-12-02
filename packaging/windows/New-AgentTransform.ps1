<#
.SYNOPSIS
Creates an MSI transform (.mst) that configures the go-tangra inventory
agent MSI for a site, for silent fleet deployment (GPO, Intune, SCCM).

.DESCRIPTION
Writes the agent's MSI properties into a transform generated against the
given MSI with the Windows Installer COM API (no other tools needed):

    INGEST               -Ingest            host:port of the inventory ingest edge
    AUTO_ENROLL_KEY_ID   -AutoEnrollKeyId   tenant auto-enrollment key id (ak_...)
    AUTO_ENROLL_KEY      -AutoEnrollKey     its secret (aks_...)          [recommended for fleets]
    ENROLLMENT_TOKEN     -EnrollmentToken   single-use enrollment token   [one host only]
    CA_PEM_BASE64        -CaFile            PEM CA bundle read here and embedded
    CA_FILE              -CaPath            path of a PEM CA bundle on the target hosts
    SERVER_NAME          -ServerName        name to verify in the ingest certificate

Deploy with:

    msiexec /i inventory-agent-windows-amd64.msi TRANSFORMS=site.mst /qn

THE TRANSFORM CONTAINS A SECRET (the key or token) in clear text. Keep it
where only the deployment system can read it. Enrollment tokens are single
use: a token enrolls exactly one host, so a transform for many hosts needs
an auto-enrollment key, ideally limited to the site's networks, with an
expiry and an enrollment limit (Inventory > Agents > Automatic enrollment).
The secret is used only until the agent has its credential; upgrades and
reinstalls keep the configuration and need no transform.

.EXAMPLE
./New-AgentTransform.ps1 -Msi .\inventory-agent-windows-amd64.msi -Ingest portal.example.org:9977 -AutoEnrollKeyId ak_0123456789abcdef01234567 -AutoEnrollKey (Get-Content .\key.txt) -Out .\site.mst

.EXAMPLE
./New-AgentTransform.ps1 -Msi .\inventory-agent-windows-amd64.msi -Ingest portal.example.org:9977 -EnrollmentToken $token -CaFile .\ingest-ca.pem -Out .\host42.mst
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$Msi,
    [Parameter(Mandatory)][string]$Ingest,
    [string]$EnrollmentToken,
    [string]$AutoEnrollKeyId,
    [string]$AutoEnrollKey,
    [string]$CaFile,
    [string]$CaPath,
    [string]$ServerName,
    [Parameter(Mandatory)][string]$Out
)
$ErrorActionPreference = 'Stop'

if ($Ingest -notmatch '^[^\s:]+:\d{1,5}$' -and $Ingest -notmatch '^\[[0-9A-Fa-f:.]+\]:\d{1,5}$') {
    throw "-Ingest must be host:port, got '$Ingest'"
}
if (-not $EnrollmentToken -and -not $AutoEnrollKey) {
    throw 'give -AutoEnrollKeyId with -AutoEnrollKey (fleets) or -EnrollmentToken (one host)'
}
if ($EnrollmentToken -and $AutoEnrollKey) {
    throw 'give -EnrollmentToken or -AutoEnrollKey, not both'
}
if ([bool]$AutoEnrollKeyId -ne [bool]$AutoEnrollKey) {
    throw '-AutoEnrollKeyId and -AutoEnrollKey go together'
}
if ($AutoEnrollKeyId -and $AutoEnrollKeyId -notmatch '^ak_[0-9a-f]{24}$') {
    throw "-AutoEnrollKeyId must look like ak_ followed by 24 hex digits"
}
if ($AutoEnrollKey -and ($AutoEnrollKey.Trim() -notmatch '^aks_\S+$')) {
    throw '-AutoEnrollKey must look like aks_...'
}
if ($EnrollmentToken -and ($EnrollmentToken.Trim() -match '\s')) {
    throw '-EnrollmentToken must be a single word'
}
if ($CaFile -and $CaPath) {
    throw 'give -CaFile (embedded) or -CaPath (path on the hosts), not both'
}

$props = [ordered]@{ INGEST = $Ingest }
if ($AutoEnrollKey) {
    $props.AUTO_ENROLL_KEY_ID = $AutoEnrollKeyId
    $props.AUTO_ENROLL_KEY = $AutoEnrollKey.Trim()
}
if ($EnrollmentToken) { $props.ENROLLMENT_TOKEN = $EnrollmentToken.Trim() }
if ($CaFile) {
    $pem = [IO.File]::ReadAllBytes((Resolve-Path -LiteralPath $CaFile).Path)
    if ([Text.Encoding]::ASCII.GetString($pem) -notmatch '-----BEGIN CERTIFICATE-----') {
        throw "$CaFile is not a PEM certificate bundle"
    }
    $props.CA_PEM_BASE64 = [Convert]::ToBase64String($pem)
}
if ($CaPath) { $props.CA_FILE = $CaPath }
if ($ServerName) { $props.SERVER_NAME = $ServerName }

function Invoke-Com($Object, [string]$Name, [Reflection.BindingFlags]$Kind, [object[]]$Arguments) {
    # COM objects and values reach here wrapped in PSObject; IDispatch
    # needs the raw objects (else DISP_E_TYPEMISMATCH).
    $raw = $null
    if ($null -ne $Arguments) {
        $raw = [object[]]@($Arguments | ForEach-Object { if ($_ -is [psobject]) { $_.psobject.BaseObject } else { $_ } })
    }
    $target = if ($Object -is [psobject]) { $Object.psobject.BaseObject } else { $Object }
    $target.GetType().InvokeMember($Name, $Kind, $null, $target, $raw)
}
$call = [Reflection.BindingFlags]::InvokeMethod
$set = [Reflection.BindingFlags]::SetProperty

$msiPath = (Resolve-Path -LiteralPath $Msi).Path
$outPath = [IO.Path]::GetFullPath($Out)
$work = Join-Path ([IO.Path]::GetTempPath()) ('agent-mst-' + [guid]::NewGuid().ToString('N') + '.msi')
Copy-Item -LiteralPath $msiPath -Destination $work
$installer = New-Object -ComObject WindowsInstaller.Installer
$base = $null
$db = $null
try {
    $base = Invoke-Com $installer 'OpenDatabase' $call @($msiPath, 0)  # read-only
    $db = Invoke-Com $installer 'OpenDatabase' $call @($work, 1)       # transacted
    foreach ($p in $props.GetEnumerator()) {
        $rec = Invoke-Com $installer 'CreateRecord' $call @(2)
        Invoke-Com $rec 'StringData' $set @(1, $p.Key) | Out-Null
        Invoke-Com $rec 'StringData' $set @(2, [string]$p.Value) | Out-Null
        $del = Invoke-Com $db 'OpenView' $call @('DELETE FROM `Property` WHERE `Property` = ?')
        $key = Invoke-Com $installer 'CreateRecord' $call @(1)
        Invoke-Com $key 'StringData' $set @(1, $p.Key) | Out-Null
        Invoke-Com $del 'Execute' $call @($key) | Out-Null
        Invoke-Com $del 'Close' $call $null | Out-Null
        $ins = Invoke-Com $db 'OpenView' $call @('INSERT INTO `Property` (`Property`, `Value`) VALUES (?, ?)')
        Invoke-Com $ins 'Execute' $call @($rec) | Out-Null
        Invoke-Com $ins 'Close' $call $null | Out-Null
    }
    Invoke-Com $db 'Commit' $call $null | Out-Null
    if (Test-Path -LiteralPath $outPath) { Remove-Item -LiteralPath $outPath }
    Invoke-Com $db 'GenerateTransform' $call @($base, $outPath) | Out-Null
    # Error conditions suppressed (add existing / delete missing row or
    # table, update missing row) and no product validation: the transform
    # only sets properties and also applies to later versions of the MSI.
    Invoke-Com $db 'CreateTransformSummaryInfo' $call @($base, $outPath, 31, 0) | Out-Null
}
finally {
    foreach ($o in @($db, $base, $installer)) {
        if ($null -ne $o) { [void][Runtime.InteropServices.Marshal]::FinalReleaseComObject($o) }
    }
    [GC]::Collect()
    [GC]::WaitForPendingFinalizers()
    Remove-Item -LiteralPath $work -ErrorAction SilentlyContinue
}
Write-Host "wrote $outPath ($(($props.Keys | ForEach-Object { $_ }) -join ', ')); it contains a secret: store it like one"
