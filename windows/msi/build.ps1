# Builds htc-fleet-wsl-VERSION-x64-unsigned.msi from what "make windows" put in
# bin\windows: htc-wsl.exe and htc-fleet-wsl.tar.gz. With -Setup it also builds
# the setup program around it, htc-fleet-setup-VERSION-x64-unsigned.exe, with
# the release keys of keys\ci.pub and keys\offline.pub. Needs WiX 5.0.2:
#   dotnet tool install --global wix --version 5.0.2
# For -Setup it adds WiX's extension for bundles, of the same version, to the
# user's cache of extensions.
#
# With -Signed the names lack "-unsigned"; the release workflow's job
# windows-sign signs each file before the next one packs it. With -Msi FILE,
# -Setup builds no MSI and puts that one in the setup program.
#
#   windows\msi\build.ps1 -Version 1.2.3 [-Setup [-Msi FILE]] [-Signed] [-BinDir bin\windows] [-Out DIR]
param(
    [Parameter(Mandatory)] [string]$Version,
    [switch]$Setup,
    [string]$Msi,
    [switch]$Signed,
    [string]$BinDir = 'bin\windows',
    [string]$Out = 'bin\windows'
)
$ErrorActionPreference = 'Stop'
$here = Split-Path -Parent $MyInvocation.MyCommand.Path
$root = Join-Path $here '..\..'
if ($Msi -and -not $Setup) { throw '-Msi goes with -Setup' }

$wixVersion = '5.0.2'
$wix = "$(wix --version)"
if ($LASTEXITCODE -ne 0 -or $wix -notmatch "^$([regex]::Escape($wixVersion))(\+|$)") {
    throw "this needs WiX $wixVersion, not $wix`: dotnet tool install --global wix --version $wixVersion"
}

# An MSI's version is three numbers: the first two below 256, the third below 65536.
$found = [regex]::Match($Version, '^v?(\d+)\.(\d+)\.(\d+)')
if (-not $found.Success) { throw "the version $Version does not start with three numbers" }
$msiVersion = '{0}.{1}.{2}' -f $found.Groups[1].Value, $found.Groups[2].Value, $found.Groups[3].Value
$suffix = if ($Signed) { '' } else { '-unsigned' }

New-Item -ItemType Directory -Force $Out | Out-Null
$BinDir = (Resolve-Path $BinDir).Path
$Out = (Resolve-Path $Out).Path
Copy-Item -Force (Join-Path $root 'LICENSE') (Join-Path $BinDir 'LICENSE.txt')

if ($Msi) {
    $Msi = (Resolve-Path $Msi).Path
} else {
    $Msi = Join-Path $Out "htc-fleet-wsl-$Version-x64$suffix.msi"
    wix build -arch x64 -d "Version=$msiVersion" -d "BinDir=$BinDir" -o $Msi (Join-Path $here 'htc-fleet-wsl.wxs')
    if ($LASTEXITCODE -ne 0) { throw "wix build failed with $LASTEXITCODE" }
    Write-Host $Msi
}
if (-not $Setup) { return }

$keys = @(Get-Content (Join-Path $root 'keys\ci.pub'), (Join-Path $root 'keys\offline.pub') |
    ForEach-Object { $_.Trim() } | Where-Object { $_ }) -join ','
# WiX's extension for bundles. Its file is not named after its package, so
# wix build cannot find it by the package's name: it gets the file's path.
wix extension add -g "WixToolset.Bal.wixext/$wixVersion"
if ($LASTEXITCODE -ne 0) { throw "wix extension add failed with $LASTEXITCODE" }
$cache = if ($env:WIX_EXTENSIONS) { $env:WIX_EXTENSIONS } else { $env:USERPROFILE }
$balDir = Join-Path $cache ".wix\extensions\WixToolset.Bal.wixext\$wixVersion\wixext5"
$bal = @(Get-ChildItem $balDir -Filter '*.wixext.dll')
if ($bal.Count -ne 1) { throw "$balDir has $($bal.Count) extensions, not one" }

# Signed, the bundle's engine is signed before the whole: wix burn detach,
# then reattach.
$exe = Join-Path $Out "htc-fleet-setup-$Version-x64$suffix.exe"
wix build -arch x64 -ext $bal[0].FullName -d "Version=$msiVersion" -d "BinDir=$BinDir" -d "Msi=$Msi" -d "ReleaseKeys=$keys" `
    -d "Theme=$(Join-Path $here 'setup-theme.xml')" `
    -o $exe (Join-Path $here 'htc-fleet-setup.wxs')
if ($LASTEXITCODE -ne 0) { throw "wix build of the setup program failed with $LASTEXITCODE" }
Write-Host $exe
