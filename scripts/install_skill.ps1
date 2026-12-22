param(
    [ValidateSet("local", "global", "all")]
    [string]$Scope = "local",
    [string[]]$Targets = @(),
    [switch]$SkipBuild
)

$ErrorActionPreference = 'Stop'
$RepoRoot = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$WinSrc = Join-Path $RepoRoot 'bridges\windows'
$LocalBinDir = Join-Path $RepoRoot 'local\bin'
New-Item -ItemType Directory -Force -Path $LocalBinDir | Out-Null

$BridgeExe = Join-Path $LocalBinDir 'ebo-win-bridge.exe'
$CliExe = Join-Path $LocalBinDir 'ebo-cli.exe'
$SkillSrc = Join-Path $RepoRoot 'skill\SKILL.md'

if (-not (Test-Path -LiteralPath $SkillSrc)) {
    throw "Skill template missing: $SkillSrc"
}

if (-not $SkipBuild -or -not (Test-Path -LiteralPath $BridgeExe) -or -not (Test-Path -LiteralPath $CliExe)) {
    $GoBin = $env:EBO_GO_BIN
    if (-not $GoBin) {
        $cmd = Get-Command go -ErrorAction SilentlyContinue
        if ($cmd) { $GoBin = $cmd.Source }
    }
    if (-not $GoBin -or -not (Test-Path -LiteralPath $GoBin)) {
        throw "Go toolchain not found in PATH or EBO_GO_BIN. Install Go 1.24+ or pass -SkipBuild after building local/bin binaries."
    }
    Push-Location $WinSrc
    try {
        Write-Output "Building ebo-win-bridge.exe and ebo-cli.exe..."
        & $GoBin build -o $BridgeExe ./cmd/ebo-win-bridge
        if ($LASTEXITCODE -ne 0) { throw "build ebo-win-bridge failed" }
        & $GoBin build -o $CliExe ./cmd/ebo-cli
        if ($LASTEXITCODE -ne 0) { throw "build ebo-cli failed" }
    } finally {
        Pop-Location
    }
}

# Resolve install targets by scope:
#   local  -> workspace .agents/skills/ebo_body (fallback: <repo>/.agents/skills/ebo_body)
#   global -> Codex (~/.codex/skills/ebo_body + workspace codex/skills/ebo_body if present)
#             + AGY CLI / T3 (~/.gemini/config/skills/ebo_body)
#   all    -> both local and global
if ($Targets.Count -eq 0) {
    $resolved = @()
    $parentDir = Split-Path -Parent $RepoRoot
    if ($Scope -eq "local" -or $Scope -eq "all") {
        $parentAgents = Join-Path $parentDir '.agents\skills'
        if (Test-Path -LiteralPath $parentAgents -PathType Container) {
            $resolved += (Join-Path $parentAgents 'ebo_body')
        } else {
            $resolved += (Join-Path $RepoRoot '.agents\skills\ebo_body')
        }
    }
    if ($Scope -eq "global" -or $Scope -eq "all") {
        $resolved += (Join-Path $env:USERPROFILE '.codex\skills\ebo_body')
        $parentCodex = Join-Path $parentDir 'codex\skills'
        if (Test-Path -LiteralPath $parentCodex -PathType Container) {
            $resolved += (Join-Path $parentCodex 'ebo_body')
        }
        $resolved += (Join-Path $env:USERPROFILE '.gemini\config\skills\ebo_body')
    }
    $Targets = $resolved | Select-Object -Unique
}

$cliHash = (Get-FileHash -LiteralPath $CliExe -Algorithm SHA256).Hash
$skillHash = (Get-FileHash -LiteralPath $SkillSrc -Algorithm SHA256).Hash

foreach ($target in $Targets) {
    $binDir = Join-Path $target 'bin'
    New-Item -ItemType Directory -Force -Path $binDir | Out-Null

    $dstCli = Join-Path $binDir 'ebo.exe'
    $dstSkill = Join-Path $target 'SKILL.md'
    $dstCfg = Join-Path $binDir 'ebo.config.json'

    Copy-Item -LiteralPath $CliExe -Destination $dstCli -Force
    Copy-Item -LiteralPath $SkillSrc -Destination $dstSkill -Force

    $cfgJson = @{ repo_root = $RepoRoot } | ConvertTo-Json -Depth 2
    [System.IO.File]::WriteAllText($dstCfg, $cfgJson + "`n", (New-Object System.Text.UTF8Encoding $false))

    if ((Get-FileHash -LiteralPath $dstCli -Algorithm SHA256).Hash -ne $cliHash) {
        throw "SHA-256 mismatch for installed binary: $dstCli"
    }
    if ((Get-FileHash -LiteralPath $dstSkill -Algorithm SHA256).Hash -ne $skillHash) {
        throw "SHA-256 mismatch for installed SKILL.md: $dstSkill"
    }
    Write-Output "Installed and verified ebo_body skill: $target"
}
