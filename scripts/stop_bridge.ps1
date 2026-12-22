param(
    [ValidateSet("all", "native", "wsl-go", "wsl")]
    [string]$Mode = "all",
    [string]$Distro = "Ubuntu-22.04",
    [switch]$Quiet
)

$ErrorActionPreference = 'SilentlyContinue'
$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$CliPath = Join-Path $PSScriptRoot 'ebo_cli.py'
$RuntimeDir = Join-Path $RepoRoot 'local\runtime'
$PidFile = Join-Path $RuntimeDir 'win-bridge.pid'
$LocalBinDir = Join-Path $RepoRoot 'local\bin'

function Stop-NativeBridge {
    # Best-effort graceful session release before terminating process
    $hasWinBridge = Get-Process -Name 'ebo-win-bridge' -ErrorAction SilentlyContinue
    if ($hasWinBridge) {
        try {
            python $CliPath release *> $null
            Start-Sleep -Milliseconds 200
        } catch {}
    }

    if (Test-Path $PidFile) {
        $rawPid = (Get-Content $PidFile -ErrorAction SilentlyContinue | Select-Object -First 1).Trim()
        if ($rawPid -match '^\d+$') {
            Stop-Process -Id ([int]$rawPid) -Force -ErrorAction SilentlyContinue
        }
        Remove-Item $PidFile -Force -ErrorAction SilentlyContinue
    }

    Get-Process -Name 'ebo-win-bridge' -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue

    # Stop only go2rtc instances owned by this repository's local/bin or local/runtime
    Get-CimInstance Win32_Process -Filter "Name = 'go2rtc.exe'" -ErrorAction SilentlyContinue | ForEach-Object {
        if (($_.ExecutablePath -and $_.ExecutablePath.StartsWith($LocalBinDir, [System.StringComparison]::OrdinalIgnoreCase)) -or
            ($_.CommandLine -and $_.CommandLine.IndexOf($RuntimeDir, [System.StringComparison]::OrdinalIgnoreCase) -ge 0)) {
            Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue
        }
    }
}

function Stop-WslGoBridge {
    if (-not (Get-Command wsl.exe -ErrorAction SilentlyContinue)) {
        return
    }
    try {
        python $CliPath release *> $null
        Start-Sleep -Milliseconds 150
    } catch {}
    wsl.exe -d $Distro -- bash -c "pkill -f 'ebo-bridge-linux' 2>/dev/null || true; pkill -f 'go2rtc.*local/runtime/go2rtc.yaml' 2>/dev/null || true" *> $null
    wsl.exe -d $Distro -u root -- bash -c "pkill -f '/opt/ebo/ebo-bridge-linux' 2>/dev/null || true" *> $null
}

function Stop-WslBridge {
    if (-not (Get-Command wsl.exe -ErrorAction SilentlyContinue)) {
        return
    }
    wsl.exe -d $Distro -u root -- bash -c "pkill -f ebo_server_x86.py 2>/dev/null || true; pkill -f '/opt/ebo/mediamtx' 2>/dev/null || true; pkill -9 qemu-arm 2>/dev/null || true; pkill -f 'ffmpeg.*rtsp://.*8554/ebo' 2>/dev/null || true" *> $null
}

if ($Mode -eq "all" -or $Mode -eq "native") {
    Stop-NativeBridge
}
if ($Mode -eq "all" -or $Mode -eq "wsl-go") {
    Stop-WslGoBridge
}
if ($Mode -eq "all" -or $Mode -eq "wsl") {
    Stop-WslBridge
}

if (-not $Quiet) {
    Write-Output "EBO SE x86 bridge stopped (mode=$Mode)."
}
