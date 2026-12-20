# Builds htc-fleet-wsl-VERSION-x64-unsigned.msi from what "make windows" put in
# bin\windows: htc-wsl.exe and htc-fleet-wsl.tar.gz. Needs WiX 5:
#   dotnet tool install --global wix --version 5.0.2
#
#   windows\msi\build.ps1 -Version 1.2.3 [-BinDir bin\windows] [-Out DIR]
param(
    [Parameter(Mandatory)] [string]$Version,
    [string]$BinDir = 'bin\windows',
    [string]$Out = 'bin\windows'
)
$ErrorActionPreference = 'Stop'
$here = Split-Path -Parent $MyInvocation.MyCommand.Path

# An MSI's version is three numbers: the first two below 256, the third below 65536.
$found = [regex]::Match($Version, '^v?(\d+)\.(\d+)\.(\d+)')
if (-not $found.Success) { throw "the version $Version does not start with three numbers" }
$msiVersion = '{0}.{1}.{2}' -f $found.Groups[1].Value, $found.Groups[2].Value, $found.Groups[3].Value

New-Item -ItemType Directory -Force $Out | Out-Null
$BinDir = (Resolve-Path $BinDir).Path
$Out = (Resolve-Path $Out).Path
Copy-Item -Force (Join-Path $here '..\..\LICENSE') (Join-Path $BinDir 'LICENSE.txt')

# Signing goes here, once there is a certificate: htc-wsl.exe before it goes
# into the MSI, then the MSI, whose name then loses "-unsigned".
#   signtool sign /fd SHA256 /tr <timestamp URL> /td SHA256 ... "$BinDir\htc-wsl.exe"

$msi = Join-Path $Out "htc-fleet-wsl-$Version-x64-unsigned.msi"
wix build -arch x64 -d "Version=$msiVersion" -d "BinDir=$BinDir" -o $msi (Join-Path $here 'htc-fleet-wsl.wxs')
if ($LASTEXITCODE -ne 0) { throw "wix build failed with $LASTEXITCODE" }

#   signtool sign ... $msi
Write-Host $msi
