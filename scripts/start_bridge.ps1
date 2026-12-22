param(
    [ValidateSet("native", "wsl-go", "wsl")]
    [string]$Mode = "native",
    [string]$Distro = "Ubuntu-22.04",
    [switch]$Rebuild
)

$ErrorActionPreference = 'Stop'
$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$CliPath = Join-Path $PSScriptRoot 'ebo_cli.py'
$StopScript = Join-Path $PSScriptRoot 'stop_bridge.ps1'

# Stop any running instance of any backend first (ports 18580/8554 + single robot session)
& $StopScript -Mode all -Distro $Distro -Quiet
Start-Sleep -Milliseconds 300

function Resolve-GoBin {
    $GoBin = $env:EBO_GO_BIN
    if (-not $GoBin) {
        $cmd = Get-Command go -ErrorAction SilentlyContinue
        if ($cmd) { $GoBin = $cmd.Source }
    }
    if (-not $GoBin -or -not (Test-Path $GoBin)) {
        Write-Error "Go toolchain not found in PATH or EBO_GO_BIN. Install Go 1.24+ or build bridges/windows first."
        exit 1
    }
    return $GoBin
}

if ($Mode -eq "native") {
    $LocalBinDir = Join-Path $RepoRoot 'local\bin'
    $RuntimeDir = Join-Path $RepoRoot 'local\runtime'
    New-Item -ItemType Directory -Force -Path $LocalBinDir, $RuntimeDir | Out-Null

    $WinExe = Join-Path $LocalBinDir 'ebo-win-bridge.exe'
    $WinSrc = Join-Path $RepoRoot 'bridges\windows'
    $LogOut = Join-Path $RuntimeDir 'win-bridge.log'
    $LogErr = Join-Path $RuntimeDir 'win-bridge.err.log'

    if ($Rebuild -or -not (Test-Path $WinExe)) {
        $GoBin = Resolve-GoBin
        Write-Output "Building native Windows bridge -> $WinExe ..."
        Push-Location $WinSrc
        try {
            & $GoBin build -o $WinExe ./cmd/ebo-win-bridge
            if ($LASTEXITCODE -ne 0) {
                throw "go build failed with exit code $LASTEXITCODE"
            }
        } finally {
            Pop-Location
        }
    }

    Start-Process -FilePath $WinExe `
        -ArgumentList '-repo', $RepoRoot `
        -WorkingDirectory $RepoRoot `
        -RedirectStandardOutput $LogOut `
        -RedirectStandardError $LogErr `
        -WindowStyle Hidden | Out-Null
} elseif ($Mode -eq "wsl-go") {
    $LocalBinDir = Join-Path $RepoRoot 'local\bin'
    $RuntimeDir = Join-Path $RepoRoot 'local\runtime'
    New-Item -ItemType Directory -Force -Path $LocalBinDir, $RuntimeDir | Out-Null

    $LinuxBin = Join-Path $LocalBinDir 'ebo-bridge-linux'
    $LinuxCli = Join-Path $LocalBinDir 'ebo-cli-linux'
    $WinSrc = Join-Path $RepoRoot 'bridges\windows'

    if ($Rebuild -or -not (Test-Path $LinuxBin) -or -not (Test-Path $LinuxCli)) {
        $GoBin = Resolve-GoBin
        Write-Output "Cross-compiling pure-Go Linux/WSL2 bridge & CLI -> $LinuxBin ..."
        $oldGOOS = $env:GOOS
        $oldGOARCH = $env:GOARCH
        $oldCGO = $env:CGO_ENABLED
        Push-Location $WinSrc
        try {
            $env:GOOS = 'linux'
            $env:GOARCH = 'amd64'
            $env:CGO_ENABLED = '0'
            & $GoBin build -o $LinuxBin ./cmd/ebo-win-bridge
            if ($LASTEXITCODE -ne 0) { throw "linux bridge build failed ($LASTEXITCODE)" }
            & $GoBin build -o $LinuxCli ./cmd/ebo-cli
            if ($LASTEXITCODE -ne 0) { throw "linux cli build failed ($LASTEXITCODE)" }
        } finally {
            $env:GOOS = $oldGOOS
            $env:GOARCH = $oldGOARCH
            $env:CGO_ENABLED = $oldCGO
            Pop-Location
        }
    }

    $RepoForward = $RepoRoot -replace '\\', '/'
    $WslRoot = (wsl.exe -d $Distro -- wslpath -u $RepoForward).Trim()
    # Copy Linux binaries into user's ~/.local/bin (native ext4, zero root required) and launch detached via setsid -f
    $BashScript = @"
set -e
BIN_DIR="`$HOME/.local/bin"
mkdir -p "`$BIN_DIR" '$WslRoot/local/runtime'
cp -f '$WslRoot/local/bin/ebo-bridge-linux' "`$BIN_DIR/ebo-bridge-linux"
cp -f '$WslRoot/local/bin/ebo-cli-linux' "`$BIN_DIR/ebo-cli-linux"
chmod +x "`$BIN_DIR/ebo-bridge-linux" "`$BIN_DIR/ebo-cli-linux"
setsid -f "`$BIN_DIR/ebo-bridge-linux" -repo '$WslRoot' </dev/null >'$WslRoot/local/runtime/wsl-go-bridge.log' 2>'$WslRoot/local/runtime/wsl-go-bridge.err.log'
"@ -replace "`r`n", "`n"
    $BashScript | wsl.exe -d $Distro -- bash -s
    if ($LASTEXITCODE -ne 0) {
        Write-Error "Failed to launch pure-Go bridge in WSL2 distro $Distro."
        exit 1
    }
} else {
    $RepoForward = $RepoRoot -replace '\\', '/'
    $WslRoot = (wsl.exe -d $Distro -- wslpath -u $RepoForward).Trim()
    wsl.exe -d $Distro -u root -- bash -c "mkdir -p /opt/ebo; cp -f '$WslRoot/bridges/wsl/start_wsl_bridge.sh' /opt/ebo/start_wsl_bridge.sh && sed -i 's/\r$//' /opt/ebo/start_wsl_bridge.sh && chmod +x /opt/ebo/start_wsl_bridge.sh"
    if ($LASTEXITCODE -ne 0) {
        Write-Error "Failed to prepare WSL2 bridge script in distro $Distro."
        exit 1
    }
    Start-Process -FilePath 'wsl.exe' `
        -ArgumentList '-d', $Distro, '-u', 'root', '--', '/opt/ebo/start_wsl_bridge.sh', $WslRoot `
        -WindowStyle Hidden | Out-Null
}

for ($i = 0; $i -lt 15; $i++) {
    Start-Sleep -Seconds 1
    try {
        $out = python $CliPath status 2>$null
        if ($LASTEXITCODE -eq 0 -and $out) {
            Write-Output $out
            exit 0
        }
    } catch {}
}

Write-Error "Bridge ($Mode) did not respond within 15s."
exit 1
