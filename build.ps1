# build.ps1 - builds DBuddy (Go + Wails v3) for Windows. macOS and Linux: build.sh.
# Run from the project folder:  powershell -ExecutionPolicy Bypass -File build.ps1
# Switches: -Installer (or -NSIS) also builds an NSIS installer; -Run starts the exe after the build.
[CmdletBinding()]   # unknown switches are an error instead of being ignored
param([Alias('NSIS', 'Setup')][switch]$Installer, [switch]$Run)
$ErrorActionPreference = 'Stop'
$root = $PSScriptRoot

function Need($cmd, $hint) {
    if (-not (Get-Command $cmd -ErrorAction SilentlyContinue)) { throw "'$cmd' not found. $hint" }
}
function Run($exe, [string[]]$a) {
    & $exe @a
    if ($LASTEXITCODE -ne 0) { throw "Command failed: $exe $($a -join ' ')" }
}

Need go  'Install Go 1.26+ from https://go.dev/dl/ and open a new terminal.'
Need npm 'Install Node.js LTS from https://nodejs.org/ and open a new terminal.'
$env:Path += ";$(go env GOPATH)\bin"
if (-not (Get-Command wails3 -ErrorAction SilentlyContinue)) {
    Write-Host '==> Installing wails3'
    Run go @('install', 'github.com/wailsapp/wails/v3/cmd/wails3@v3.1.0')
}

# 1. Wails scaffolding (Taskfile, build\, vite config) is taken from a fresh template once.
if (-not (Test-Path (Join-Path $root 'Taskfile.yml'))) {
    Write-Host '==> Copying Wails scaffolding from the template'
    $tmp = Join-Path $env:TEMP ("dbuddy-scaffold-" + [guid]::NewGuid().ToString('N').Substring(0, 8))
    New-Item -ItemType Directory $tmp | Out-Null
    Push-Location $tmp
    try { Run wails3 @('init', '-n', 'dbuddy', '-t', 'vanilla', '-skipgomodtidy') } finally { Pop-Location }
    # keep our main.go, go.mod and index.html; the template's demo service is not needed
    robocopy (Join-Path $tmp 'dbuddy') $root /E /NFL /NDL /NJH /NJS /NP `
        /XF main.go greetservice.go go.mod go.sum index.html /XD .git | Out-Null
    if ($LASTEXITCODE -ge 8) { throw "robocopy failed with code $LASTEXITCODE" }
    $global:LASTEXITCODE = 0
    Remove-Item $tmp -Recurse -Force

    $cfg = Join-Path $root 'build\config.yml'
    $t = [IO.File]::ReadAllText($cfg)
    $t = $t -replace 'companyName: ".*?"', 'companyName: "DBuddy"' `
            -replace 'productName: ".*?"', 'productName: "DBuddy"' `
            -replace 'productIdentifier: ".*?"', 'productIdentifier: "app.dbuddy"' `
            -replace 'description: ".*?"', 'description: "Digging companion: tracklists, wantlists, Soulseek"' `
            -replace 'copyright: ".*?"', 'copyright: "(c) 2026"'
    [IO.File]::WriteAllText($cfg, $t, (New-Object Text.UTF8Encoding $false))
    Push-Location $root
    try { & wails3 task common:update:build-assets; if ($LASTEXITCODE -ne 0) { Write-Warning 'Could not update the exe metadata; the template defaults will be used.' } }
    finally { Pop-Location; $global:LASTEXITCODE = 0 }
}

# Release builds stamp their version (from the git tag) into the exe and installer.
if ($env:DBUDDY_VERSION) {
    $cfg = Join-Path $root 'build\config.yml'
    $t = [IO.File]::ReadAllText($cfg)
    $t = [regex]::Replace($t, '(?m)^(\s+)version: ".*?"', ('$1version: "' + $env:DBUDDY_VERSION + '"'))
    [IO.File]::WriteAllText($cfg, $t, (New-Object Text.UTF8Encoding $false))
    Push-Location $root
    try { Run wails3 @('task', 'common:update:build-assets') } finally { Pop-Location }
}

# 2. App icon. assets\appicon.png is the big picture; assets\icon.ico has hand-made small sizes.
# The template would regenerate icon.ico from appicon.png, so let it do that first, then put ours on top
# (the task then counts as up to date and leaves it alone).
# The icon task runs again inside every build, so its recipe gets one more step that puts our
# icon.ico back right after the generated one.
Copy-Item (Join-Path $root 'assets\appicon.png') (Join-Path $root 'build\appicon.png') -Force
Copy-Item (Join-Path $root 'assets\icon.ico') (Join-Path $root 'build\windows\icon.ico') -Force
$tf = Join-Path $root 'build\Taskfile.yml'
$t = [IO.File]::ReadAllText($tf)
if ($t -notmatch 'assets/icon\.ico') {
    $line = [regex]::Match($t, '(?m)^([ \t]*)- wails3 generate icons [^\r\n]*')
    if (-not $line.Success) { throw "Could not find the icon step in $tf" }
    $copy = $line.Groups[1].Value + '- powershell -NoProfile -Command "Copy-Item -Force ''../assets/icon.ico'' ''windows/icon.ico''"'
    $t = $t.Insert($line.Index + $line.Length, "`n" + $copy)
    [IO.File]::WriteAllText($tf, $t, (New-Object Text.UTF8Encoding $false))
}

# NSIS for the installer. winget installs it but does not put it on PATH.
function Find-Makensis {
    $c = Get-Command makensis -ErrorAction SilentlyContinue
    if ($c) { return $c.Source }
    foreach ($d in @("${env:ProgramFiles(x86)}\NSIS", "$env:ProgramFiles\NSIS", "$env:LOCALAPPDATA\Programs\NSIS")) {
        $p = Join-Path $d 'makensis.exe'
        if (Test-Path $p) { return $p }
    }
    return $null
}
if ($Installer) {
    $nsis = Find-Makensis
    if (-not $nsis) {
        if (Get-Command winget -ErrorAction SilentlyContinue) {
            Write-Host '==> NSIS not found, installing it with winget'
            & winget install -e --id NSIS.NSIS --accept-package-agreements --accept-source-agreements
            $global:LASTEXITCODE = 0
            $nsis = Find-Makensis
        }
        if (-not $nsis) { throw 'NSIS (makensis.exe) not found. Install it from https://nsis.sourceforge.io/Download and run again.' }
    }
    $env:Path = (Split-Path $nsis) + ';' + $env:Path
}

# 3. Build
Push-Location $root
try {
    Write-Host '==> go mod tidy'
    Run go @('mod', 'tidy')
    Write-Host '==> Building (production: no console, -H windowsgui)'
    Run wails3 @('build')
    if ($Installer) {
        # per-user install: no administrator rights needed, goes to %LOCALAPPDATA%\Programs
        Write-Host '==> Building the installer'
        Run wails3 @('task', 'windows:package', 'INSTALL_SCOPE=user')
    }
} finally { Pop-Location }

$exe = Get-ChildItem (Join-Path $root 'bin') -Filter '*.exe' -ErrorAction SilentlyContinue |
       Where-Object { $_.Name -notmatch 'installer' } | Select-Object -First 1
if (-not $exe) { throw "The build finished but no exe was found in $root\bin; check the output above." }
Write-Host "==> Done: $($exe.FullName)"
if ($Installer) {
    $setup = Get-ChildItem (Join-Path $root 'bin') -Filter '*installer*.exe' -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($setup) { Write-Host "==> Installer: $($setup.FullName)" } else { Write-Warning 'No installer found in bin; check the NSIS output above.' }
}
if ($Run) { Start-Process $exe.FullName }
