$ErrorActionPreference = 'Stop'
$root = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$output = Join-Path $root 'local\bin\panel'
$program = Join-Path $output 'EboPanel.exe'
$desktop = [Environment]::GetFolderPath('DesktopDirectory')
$path = Join-Path $desktop 'EBO SE 遥控.lnk'
$shell = New-Object -ComObject WScript.Shell
$shortcut = $shell.CreateShortcut($path)
if ((Test-Path -LiteralPath $path) -and $shortcut.TargetPath -ne $program) {
    throw 'A desktop shortcut with this name already points to another program.'
}

dotnet publish (Join-Path $PSScriptRoot 'panel\EboPanel.csproj') -c Release --no-self-contained -o $output --artifacts-path (Join-Path $root 'local\panel-build')
if ($LASTEXITCODE -ne 0) { throw 'Panel build failed.' }

$shortcut.TargetPath = $program
$shortcut.WorkingDirectory = $root
$shortcut.Arguments = ''
$shortcut.IconLocation = "$program,0"
$shortcut.Description = '打开 EBO SE 本机遥控网页'
$shortcut.Save()
Write-Output $path
