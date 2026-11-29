# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

# The reference installer requires admin and changes machine-wide firewall/ARP
# state. Never exercise it on a developer machine or a persistent runner.
if ($env:GITHUB_ACTIONS -ne 'true' -or $env:RUNNER_ENVIRONMENT -ne 'github-hosted' -or
    $env:RUNNER_OS -ne 'Windows' -or $env:RUNNER_ARCH -ne 'X64') {
    throw 'This check requires a disposable GitHub-hosted Windows x64 runner.'
}
$principal = [Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw 'The standalone NSIS installer requires the hosted VM administrator context.'
}

$artifacts = New-Item -ItemType Directory -Path (Join-Path $env:RUNNER_TEMP 'pair-windows-installer')
$installDir = Join-Path $env:RUNNER_TEMP 'PAIR standalone smoke'
$product = 'NVIDIA Personal AI Router'
$arpKey = "Software\Microsoft\Windows\CurrentVersion\Uninstall\$product"
$registry = [Microsoft.Win32.RegistryKey]::OpenBaseKey('LocalMachine', 'Registry32')
$shortcut = Join-Path ([Environment]::GetFolderPath('Programs')) "$product\Uninstall.lnk"
$uninstaller = Join-Path $installDir 'uninstall.exe'

function Write-Evidence($Name, $Data) {
    $json = ConvertTo-Json -InputObject $Data -Depth 6
    $json | Set-Content -LiteralPath (Join-Path $artifacts.FullName "$Name.json") -Encoding utf8
    Write-Host $json
}

function Get-PairFirewallRules {
    Get-NetFirewallRule -PolicyStore PersistentStore | Where-Object DisplayName -like 'NVPAIR *'
}

function Assert-Absent {
    if (Test-Path -LiteralPath $installDir) { throw "Install directory still exists: $installDir" }
    if (Test-Path -LiteralPath (Split-Path $shortcut)) { throw "Start Menu directory still exists: $shortcut" }
    $key = $registry.OpenSubKey($arpKey)
    if ($null -ne $key) {
        $key.Dispose()
        throw 'PAIR still has an Add/Remove Programs registry entry.'
    }
    $rules = @(Get-PairFirewallRules)
    if ($rules.Count) { throw "PAIR firewall rules still exist: $($rules.DisplayName -join ', ')" }
}

function Invoke-Silent($Path, $Arguments, $Operation) {
    # On Windows -Wait waits on the process tree, including NSIS's temporary
    # uninstaller process, not just the initial process that hands off to it.
    $process = Start-Process -FilePath $Path -ArgumentList $Arguments -Wait -PassThru
    Write-Evidence $Operation @{ exit_code = $process.ExitCode; arguments = $Arguments }
    if ($process.ExitCode -ne 0) { throw "$Operation exited $($process.ExitCode)" }
}

$sha = git rev-parse HEAD
if ($LASTEXITCODE -ne 0 -or $sha -ne $env:GITHUB_SHA) { throw 'Checkout does not match the event SHA.' }
$go = go env -json GOOS GOARCH GOHOSTOS GOHOSTARCH | ConvertFrom-Json
if ($LASTEXITCODE -ne 0 -or $go.GOOS -ne 'windows' -or $go.GOHOSTOS -ne 'windows' -or
    $go.GOARCH -ne 'amd64' -or $go.GOHOSTARCH -ne 'amd64') {
    throw 'This check requires a native Windows amd64 Go toolchain.'
}
Write-Evidence 'environment' @{
    tested_sha = $sha; pr_head_sha = $env:PAIR_PR_HEAD_SHA; runner_os = $env:RUNNER_OS
    runner_arch = $env:RUNNER_ARCH; os_version = [Environment]::OSVersion.VersionString; go = $go
}
Assert-Absent

$versions = Get-Content -LiteralPath 'services/versions.json' -Raw | ConvertFrom-Json
$version = $versions.installer
$installer = Join-Path $PWD "services\dist\NVIDIA-Personal-AI-Router-$version-Setup.exe"
& cmd.exe /d /c 'services\installer_build.bat'
if ($LASTEXITCODE -ne 0) { throw "Standalone installer build exited $LASTEXITCODE" }
$sha256 = (Get-FileHash -LiteralPath $installer -Algorithm SHA256).Hash
Write-Evidence 'unsigned-reference-build' @{ version = $version; sha256 = $sha256 }

# Source rules are the expected inventory; only live snapshots of firewall,
# registry, shortcut and file state below count as install/uninstall evidence.
$rulePrograms = @{}
foreach ($line in Get-Content -LiteralPath 'services/installer/nvpair-setup.nsi') {
    if ($line -match 'firewall add rule name="([^"]+)".*?program="\$INSTDIR\\([^"]+)"') {
        $rulePrograms.Add($Matches[1], (Join-Path $installDir $Matches[2]))
    }
}
if (-not $rulePrograms.Count) { throw 'No expected NSIS firewall rules found.' }

# /D must be last and unquoted for NSIS, even when the path contains spaces.
try {
    Invoke-Silent $installer "/S /D=$installDir" 'install'
    $expectedFiles = @{
        'EULA.txt' = 'services/installer/EULA.txt'
        'LICENSE' = 'LICENSE'
        'THIRD_PARTY_NOTICES.md' = 'THIRD_PARTY_NOTICES.md'
        'uninstall.exe' = $null
    }
    foreach ($component in $versions.components.PSObject.Properties.Name) {
        $expectedFiles.Add("bin\$component.exe", "services\build\bin\$component.exe")
    }
    $files = @{}
    foreach ($file in Get-ChildItem -LiteralPath $installDir -Recurse -Force -File) {
        $name = [IO.Path]::GetRelativePath($installDir, $file.FullName)
        $files.Add($name, (Get-FileHash -LiteralPath $file.FullName -Algorithm SHA256).Hash)
    }
    Write-Evidence 'installed-files' $files
    if ($files.Count -ne $expectedFiles.Count) { throw 'Installed file count differs from expected inventory.' }
    foreach ($name in $expectedFiles.Keys) {
        if (-not $files.ContainsKey($name)) { throw "Missing installed file: $name" }
        $source = $expectedFiles[$name]
        if ($null -ne $source -and $files[$name] -ne (Get-FileHash -LiteralPath $source -Algorithm SHA256).Hash) {
            throw "Installed bytes differ from staged source: $name"
        }
    }

    $key = $registry.OpenSubKey($arpKey)
    if ($null -eq $key) { throw 'Missing Add/Remove Programs entry.' }
    try {
        $entry = @{}
        foreach ($name in 'InstallLocation', 'UninstallString', 'QuietUninstallString', 'DisplayVersion') {
            $entry.Add($name, $key.GetValue($name))
        }
        Write-Evidence 'installed-registry' $entry
        if ($entry.InstallLocation -ne $installDir -or $entry.UninstallString -ne "`"$uninstaller`"" -or
            $entry.QuietUninstallString -ne "`"$uninstaller`" /S" -or $entry.DisplayVersion -ne $version) {
            throw 'Add/Remove Programs entry differs from the installed location/version.'
        }
    } finally { $key.Dispose() }

    if (-not (Test-Path -LiteralPath $shortcut -PathType Leaf)) { throw 'Missing uninstaller Start Menu shortcut.' }
    $target = (New-Object -ComObject WScript.Shell).CreateShortcut($shortcut).TargetPath
    if ($target -ne $uninstaller) { throw "Unexpected shortcut target: $target" }
    Write-Evidence 'installed-shortcut' @{ path = $shortcut; target = $target }

    $rules = @{}
    foreach ($rule in Get-PairFirewallRules) {
        $program = ($rule | Get-NetFirewallApplicationFilter).Program
        $rules.Add($rule.DisplayName, $program)
    }
    Write-Evidence 'installed-firewall' $rules
    if ($rules.Count -ne $rulePrograms.Count) { throw 'Installed firewall rule count differs from NSIS inventory.' }
    foreach ($name in $rulePrograms.Keys) {
        if ($rules[$name] -ne $rulePrograms[$name]) { throw "Missing or incorrect firewall rule: $name" }
    }
} finally {
    if (Test-Path -LiteralPath $uninstaller -PathType Leaf) {
        Invoke-Silent $uninstaller '/S' 'uninstall'
    }
}
Assert-Absent
Write-Evidence 'removed-inventory' @{ files = 0; arp_entries = 0; start_menu_entries = 0; firewall_rules = 0 }
