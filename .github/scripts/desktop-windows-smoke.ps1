# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

# NSIS changes HKLM, the all-users shortcuts and the machine firewall, and
# force-closes processes by image name. Never run this on a persistent machine.
if ($env:GITHUB_ACTIONS -ne 'true' -or $env:RUNNER_ENVIRONMENT -ne 'github-hosted' -or
    $env:RUNNER_OS -ne 'Windows' -or $env:RUNNER_ARCH -ne 'X64') {
    throw 'This smoke requires a disposable GitHub-hosted Windows x64 runner.'
}
$identity = [Security.Principal.WindowsIdentity]::GetCurrent()
$principal = [Security.Principal.WindowsPrincipal]::new($identity)
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw 'This per-machine installer requires the runner administrator context.'
}
$sha = git rev-parse HEAD
if ($LASTEXITCODE -ne 0 -or $sha -ne $env:PAIR_TEST_SHA) { throw 'The checkout does not match the requested revision.' }

$product = 'Personal AI Router'
$installDir = Join-Path $env:ProgramW6432 'PAIR'
$app = Join-Path $installDir 'PAIR.exe'
$uninstaller = Join-Path $installDir 'Uninstall PAIR.exe'
$guid = 'eafd1530-9af3-5c5d-bb19-0b27768efdac'
$installKey = "Software\$guid"
$arpKey = "Software\Microsoft\Windows\CurrentVersion\Uninstall\$guid"
$registry = [Microsoft.Win32.RegistryKey]::OpenBaseKey('LocalMachine', 'Registry64')
$shortcuts = @{
    desktop = Join-Path ([Environment]::GetFolderPath('CommonDesktopDirectory')) "$product.lnk"
    start_menu = Join-Path ([Environment]::GetFolderPath('CommonPrograms')) "$product.lnk"
}
$version = (Get-Content -LiteralPath 'desktop/package.json' -Raw | ConvertFrom-Json).version
$release = "desktop/release/$version/windows"
$installer = Join-Path $release "NVPAIR-Setup-$version-x64.exe"
$packed = Join-Path $release 'win-unpacked'
$artifactDir = New-Item -ItemType Directory -Path (Join-Path $env:RUNNER_TEMP 'pair-windows-desktop')
$evidence = [ordered]@{
    tested_sha = $sha; event_sha = $env:GITHUB_SHA; runner_image = $env:ImageOS
    runner_image_version = $env:ImageVersion; os_version = [Environment]::OSVersion.VersionString
    arch = $env:RUNNER_ARCH; desktop_version = $version
}

function Assert-Equal($Actual, $Expected, $Label) {
    if ($Actual -ne $Expected) { throw "${Label}: expected '$Expected', got '$Actual'." }
}

function Read-Registration($Path) {
    $key = $registry.OpenSubKey($Path)
    if ($null -eq $key) { return $null }
    try {
        $values = @{}
        foreach ($name in $key.GetValueNames()) { $values[$name] = $key.GetValue($name) }
        return $values
    } finally { $key.Dispose() }
}

function Get-PairRules {
    Get-NetFirewallRule -PolicyStore PersistentStore | Where-Object DisplayName -like "$product *"
}

function Assert-CleanInstallState {
    foreach ($path in @($installDir) + @($shortcuts.Values)) {
        if (Test-Path -LiteralPath $path) { throw "Unexpected install path or shortcut: $path" }
    }
    if ($null -ne (Read-Registration $arpKey) -or $null -ne (Read-Registration $installKey)) {
        throw 'Unexpected per-machine PAIR registration.'
    }
    if (@(Get-PairRules).Count) { throw 'Unexpected PAIR firewall rules.' }
}

function Get-FileInventory($Root) {
    $rootPath = (Get-Item -LiteralPath $Root).FullName
    $files = @{}
    foreach ($file in Get-ChildItem -LiteralPath $rootPath -Recurse -Force -File) {
        $relative = [IO.Path]::GetRelativePath($rootPath, $file.FullName)
        $files.Add($relative, (Get-FileHash -LiteralPath $file.FullName).Hash)
    }
    return $files
}

function Invoke-Silent($Path, $Arguments, $Operation) {
    # Wait for the process tree, including NSIS's temporary uninstaller process.
    $process = Start-Process -FilePath $Path -ArgumentList $Arguments -Wait -PassThru
    $evidence[$Operation] = @{ exit_code = $process.ExitCode; arguments = $Arguments }
    Assert-Equal $process.ExitCode 0 $Operation
}

# The fixture exercises the custom process-closing hook without running a
# broker or exposing a service. Keep it alive until NSIS or our cleanup stops
# it, so a slow install cannot pass because the fixture ran out of pings.
# Neither this probe nor /S tests a visible UI.
$probe = Join-Path $env:RUNNER_TEMP 'nvpair-errors.exe'
function Start-HookProbe {
    $process = Start-Process -FilePath $probe -ArgumentList '-t 127.0.0.1' -WindowStyle Hidden -PassThru
    if ($process.HasExited) { throw 'The process-closing fixture exited before NSIS ran.' }
    return $process
}

# Assert independently of the NSIS source. Unlisted port/protocol filters are Any.
$expectedRules = @{
    'Ollama Proxy' = @('ollama-proxy', 'Any', 'Any')
    'LM Studio Proxy' = @('lmstudio-proxy', 'Any', 'Any')
    'llama.cpp Proxy' = @('llamacpp-proxy', 'Any', 'Any')
    'Node Info' = @('nvpair-node-info', 'Any', 'Any')
    'Node Scanner' = @('nvpair-node-scanner', 'Any', 'Any')
    'Workload Manager' = @('nvpair-workload-manager', 'Any', 'Any')
    'Errors' = @('nvpair-errors', 'Any', 'Any')
    'Cluster Manager' = @('nvpair-cluster-manager', 'Any', 'Any')
    'Engine Manager' = @('nvpair-engine-manager', 'Any', 'Any')
    'mDNS (UDP 5353)' = @('ollama-proxy', 'UDP', '5353')
    'mDNS LM Studio Proxy (UDP 5353)' = @('lmstudio-proxy', 'UDP', '5353')
    'mDNS llama.cpp Proxy (UDP 5353)' = @('llamacpp-proxy', 'UDP', '5353')
    'mDNS Node Info (UDP 5353)' = @('nvpair-node-info', 'UDP', '5353')
    'mDNS Node Scanner (UDP 5353)' = @('nvpair-node-scanner', 'UDP', '5353')
    'mDNS Workload Manager (UDP 5353)' = @('nvpair-workload-manager', 'UDP', '5353')
    'mDNS Errors (UDP 5353)' = @('nvpair-errors', 'UDP', '5353')
    'Workload Manager (TCP 14320)' = @('nvpair-workload-manager', 'TCP', '14320')
    'Cluster Manager (TCP 14321)' = @('nvpair-cluster-manager', 'TCP', '14321')
    'Engine Manager (TCP 14322)' = @('nvpair-engine-manager', 'TCP', '14322')
}

$seeds = @(
    'Nvidia Corporation\Personal AI Router', 'Nvidia Corporation\PAIR', 'nvpair-updater'
)
$createdDataDirectories = @()
$markers = @{}
$probes = @()
try {
    $installer = (Get-Item -LiteralPath $installer).FullName
    $signature = (Get-AuthenticodeSignature -LiteralPath $installer).Status
    $evidence.installer = @{
        filename = Split-Path $installer -Leaf; size_bytes = (Get-Item -LiteralPath $installer).Length
        sha256 = (Get-FileHash -LiteralPath $installer).Hash; signature_status = [string]$signature
    }
    Assert-Equal $signature 'NotSigned' 'Reference installer signature'
    Assert-CleanInstallState
    foreach ($seed in $seeds) {
        if (Test-Path -LiteralPath (Join-Path $env:LOCALAPPDATA $seed)) { throw "Pre-existing data root: $seed" }
    }

    Copy-Item -LiteralPath (Join-Path $env:SystemRoot 'System32\ping.exe') -Destination $probe
    $probes += Start-HookProbe
    try {
        Invoke-Silent $installer '/S' 'install'
        $evidence.install_closed_fixture = $probes[0].HasExited
        Assert-Equal $evidence.install_closed_fixture $true 'Install closed the running fixture'

        $files = Get-FileInventory $installDir
        $evidence.installed_files_sha256 = $files
        $staged = Get-FileInventory $packed
        Assert-Equal $files.Count ($staged.Count + 1) 'Installed file count (packed app plus uninstaller)'
        foreach ($path in $staged.Keys) { Assert-Equal $files[$path] $staged[$path] "Installed bytes for $path" }
        $required = @(
            'PAIR.exe', 'Uninstall PAIR.exe', 'resources\app.asar', 'LICENSE.electron.txt', 'LICENSES.chromium.html',
            'resources\LICENSE', 'resources\THIRD_PARTY_NOTICES.md', 'resources\cli-bin\manifest.json',
            'resources\tools\manifest.json', 'resources\tools\inference-dispatcher.exe',
            'resources\scripts\collectlogs.exe', 'resources\scripts\collect-logs.ps1',
            'resources\scripts\wipe-app-data.cmd', 'resources\scripts\wipe-app-data.ps1'
        )
        $components = (Get-Content -LiteralPath 'services/versions.json' -Raw | ConvertFrom-Json).components
        foreach ($name in $components.PSObject.Properties.Name) { $required += "resources\cli-bin\$name.exe" }
        foreach ($path in $required) {
            if (-not $files.ContainsKey($path)) { throw "Missing required installed file: $path" }
        }

        $arp = Read-Registration $arpKey
        $registration = Read-Registration $installKey
        if ($null -eq $arp -or $null -eq $registration) { throw 'Missing HKLM x64 install/ARP registration.' }
        $evidence.registration = @{ install_location = $registration.InstallLocation; arp = $arp }
        Assert-Equal $registration.InstallLocation $installDir 'Registered install location'
        Assert-Equal $arp.DisplayName $product 'ARP display name'
        Assert-Equal $arp.DisplayVersion $version 'ARP display version'
        Assert-Equal $arp.UninstallString "`"$uninstaller`" /allusers" 'Uninstall command'
        Assert-Equal $arp.QuietUninstallString "`"$uninstaller`" /allusers /S" 'Quiet uninstall command'

        $shell = New-Object -ComObject WScript.Shell
        $evidence.shortcut_targets = @{}
        foreach ($name in $shortcuts.Keys) {
            if (-not (Test-Path -LiteralPath $shortcuts[$name] -PathType Leaf)) { throw "Missing $name shortcut." }
            $target = $shell.CreateShortcut($shortcuts[$name]).TargetPath
            $evidence.shortcut_targets[$name] = $target
            Assert-Equal $target $app "$name shortcut target"
        }

        $rules = @{}
        $evidence.firewall = $rules
        foreach ($rule in Get-PairRules) {
            $address = $rule | Get-NetFirewallAddressFilter
            $port = $rule | Get-NetFirewallPortFilter
            $rules.Add($rule.DisplayName, @{
                program = ($rule | Get-NetFirewallApplicationFilter).Program
                direction = [string]$rule.Direction; action = [string]$rule.Action
                enabled = [string]$rule.Enabled; profile = [string]$rule.Profile
                remote_address = $address.RemoteAddress -join ','; local_address = $address.LocalAddress -join ','
                protocol = [string]$port.Protocol; local_port = $port.LocalPort -join ','; remote_port = $port.RemotePort -join ','
            })
        }
        Assert-Equal $rules.Count $expectedRules.Count 'Installed firewall rule count'
        foreach ($name in $expectedRules.Keys) {
            $binary, $protocol, $localPort = $expectedRules[$name]
            $expected = @{
                program = Join-Path $installDir "resources\cli-bin\$binary.exe"
                direction = 'Inbound'; action = 'Allow'; enabled = 'True'; profile = 'Any'
                remote_address = 'LocalSubnet'; local_address = 'Any'
                protocol = $protocol; local_port = $localPort; remote_port = 'Any'
            }
            $rule = $rules["$product $name"]
            if ($null -eq $rule) { throw "Missing firewall rule: $name" }
            foreach ($field in $expected.Keys) { Assert-Equal $rule[$field] $expected[$field] "$name firewall $field" }
        }

        $before = @{}
        foreach ($seed in $seeds) {
            $directory = Join-Path $env:LOCALAPPDATA $seed
            foreach ($path in @((Split-Path -Parent $directory), $directory)) {
                if (-not (Test-Path -LiteralPath $path -PathType Container)) {
                    New-Item -ItemType Directory -Path $path | Out-Null
                    $createdDataDirectories += $path
                }
            }
            $marker = Join-Path $directory 'pair-ci-marker.txt'
            New-Item -ItemType File -Path $marker -Value "Disposable PAIR installer probe: $seed" | Out-Null
            $markers[$seed] = $marker
            $before[$seed] = (Get-FileHash -LiteralPath $marker).Hash
        }
        $evidence.seed_sha256_before_uninstall = $before
        $probes += Start-HookProbe
    } finally {
        if (Test-Path -LiteralPath $uninstaller -PathType Leaf) {
            Invoke-Silent $uninstaller '/allusers /S' 'uninstall'
        }
    }

    $evidence.uninstall_closed_fixture = $probes[1].HasExited
    Assert-Equal $evidence.uninstall_closed_fixture $true 'Uninstall closed the running fixture'
    Assert-CleanInstallState
    $evidence.install_state_removed = $true
    $after = @{}
    $evidence.seed_sha256_after_uninstall = $after
    foreach ($seed in $seeds) {
        $after[$seed] = (Get-FileHash -LiteralPath $markers[$seed]).Hash
        Assert-Equal $after[$seed] $before[$seed] "Retained data in $seed"
    }
    Write-Host "Verified $($files.Count) installed files, both shortcuts and registry entries, $($rules.Count) firewall rules, both process hooks, complete uninstall and $($after.Count) retained data markers."
} finally {
    $evidence | ConvertTo-Json -Depth 6 | Set-Content -LiteralPath (Join-Path $artifactDir.FullName 'evidence.json') -Encoding utf8
    foreach ($process in $probes) {
        if (-not $process.HasExited) { $process.Kill() }
        $process.Dispose()
    }
    foreach ($marker in $markers.Values) {
        try { [IO.File]::Delete($marker) }
        catch [IO.IOException], [UnauthorizedAccessException] { Write-Verbose "Could not remove marker: $marker" }
    }
    # Bottom up, never recursively: leave directories with any other contents.
    for ($i = $createdDataDirectories.Count - 1; $i -ge 0; $i--) {
        $directory = $createdDataDirectories[$i]
        try { [IO.Directory]::Delete($directory, $false) }
        catch [IO.IOException], [UnauthorizedAccessException] { Write-Verbose "Leaving directory: $directory" }
    }
    $registry.Dispose()
}
