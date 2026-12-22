# Builds htc-fleet-wsl-VERSION-x64-unsigned.msi from what "make windows" put in
# bin\windows: htc-wsl.exe and htc-fleet-wsl.tar.gz. With -Setup it also builds
# the setup program around it, htc-fleet-setup-VERSION-x64-unsigned.exe, with
# the release keys of keys\ci.pub and keys\offline.pub. Needs WiX 5, and for
# -Setup its extension for bundles:
#   dotnet tool install --global wix --version 5.0.2
#   wix extension add -g WixToolset.Bal.wixext/5.0.2
#
#   windows\msi\build.ps1 -Version 1.2.3 [-Setup] [-BinDir bin\windows] [-Out DIR]
param(
    [Parameter(Mandatory)] [string]$Version,
    [switch]$Setup,
    [string]$BinDir = 'bin\windows',
    [string]$Out = 'bin\windows'
)
$ErrorActionPreference = 'Stop'
$here = Split-Path -Parent $MyInvocation.MyCommand.Path
$root = Join-Path $here '..\..'

# An MSI's version is three numbers: the first two below 256, the third below 65536.
$found = [regex]::Match($Version, '^v?(\d+)\.(\d+)\.(\d+)')
if (-not $found.Success) { throw "the version $Version does not start with three numbers" }
$msiVersion = '{0}.{1}.{2}' -f $found.Groups[1].Value, $found.Groups[2].Value, $found.Groups[3].Value

New-Item -ItemType Directory -Force $Out | Out-Null
$BinDir = (Resolve-Path $BinDir).Path
$Out = (Resolve-Path $Out).Path
Copy-Item -Force (Join-Path $root 'LICENSE') (Join-Path $BinDir 'LICENSE.txt')

# Signing goes here, once there is a certificate: htc-wsl.exe before it goes
# into the MSI and the setup program, then the MSI, whose name then loses
# "-unsigned".
#   signtool sign /fd SHA256 /tr <timestamp URL> /td SHA256 ... "$BinDir\htc-wsl.exe"

$msi = Join-Path $Out "htc-fleet-wsl-$Version-x64-unsigned.msi"
wix build -arch x64 -d "Version=$msiVersion" -d "BinDir=$BinDir" -o $msi (Join-Path $here 'htc-fleet-wsl.wxs')
if ($LASTEXITCODE -ne 0) { throw "wix build failed with $LASTEXITCODE" }

#   signtool sign ... $msi
Write-Host $msi
if (-not $Setup) { return }

$keys = @(Get-Content (Join-Path $root 'keys\ci.pub'), (Join-Path $root 'keys\offline.pub') |
    ForEach-Object { $_.Trim() } | Where-Object { $_ }) -join ','
$exe = Join-Path $Out "htc-fleet-setup-$Version-x64-unsigned.exe"
wix build -arch x64 -ext WixToolset.Bal.wixext -d "Version=$msiVersion" -d "BinDir=$BinDir" -d "Msi=$msi" -d "ReleaseKeys=$keys" `
    -d "Theme=$(Join-Path $here 'setup-theme.xml')" `
    -o $exe (Join-Path $here 'htc-fleet-setup.wxs')
if ($LASTEXITCODE -ne 0) { throw "wix build of the setup program failed with $LASTEXITCODE" }

# Signing the setup program goes here: its engine, then the whole, whose name
# then loses "-unsigned".
#   wix burn detach $exe -engine "$Out\engine.exe"
#   signtool sign ... "$Out\engine.exe"
#   wix burn reattach $exe -engine "$Out\engine.exe" -o $exe
#   signtool sign ... $exe
Write-Host $exe
