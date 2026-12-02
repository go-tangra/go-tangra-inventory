<#
.SYNOPSIS
Builds the MSI package of the go-tangra inventory agent with WiX Toolset v5.

.DESCRIPTION
Packages a built inventory-agent.exe (amd64 or arm64) into an MSI
(inventory-agent.wxs next to this script). The MSI ProductVersion is the
MAJOR.MINOR.PATCH of -Version (a pre-release or git-describe suffix is
dropped: MSI versions are numeric). Needs the `wix` .NET tool on PATH:

    dotnet tool install --global wix --version 5.0.2

.EXAMPLE
./build-msi.ps1 -Exe dist/agent/inventory-agent-windows-amd64.exe -Version 4.14.0 -Arch amd64 -Out dist/msi/inventory-agent-windows-amd64.msi
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$Exe,
    [Parameter(Mandatory)][string]$Version,
    [Parameter(Mandatory)][ValidateSet('amd64', 'arm64')][string]$Arch,
    [Parameter(Mandatory)][string]$Out
)
$ErrorActionPreference = 'Stop'

$v = $Version -replace '^v', ''
if ($v -notmatch '^(\d+)\.(\d+)\.(\d+)') {
    throw "version '$Version' does not start with MAJOR.MINOR.PATCH"
}
$major, $minor, $patch = [int]$Matches[1], [int]$Matches[2], [int]$Matches[3]
if ($major -gt 255 -or $minor -gt 255 -or $patch -gt 65535) {
    throw "version '$Version' exceeds the MSI limits (255.255.65535)"
}
$msiVersion = "$major.$minor.$patch"
$wixArch = @{ amd64 = 'x64'; arm64 = 'arm64' }[$Arch]
$exePath = (Resolve-Path -LiteralPath $Exe).Path
$outPath = [IO.Path]::GetFullPath($Out)
New-Item -ItemType Directory -Force -Path (Split-Path -Parent $outPath) | Out-Null
$wxs = Join-Path $PSScriptRoot 'inventory-agent.wxs'

& wix build -nologo -arch $wixArch -d "Version=$msiVersion" -d "AgentExe=$exePath" -pdbtype none -o $outPath $wxs
if ($LASTEXITCODE -ne 0) {
    throw "wix build failed (exit $LASTEXITCODE)"
}
Write-Host "built $outPath (version $msiVersion, $Arch)"
