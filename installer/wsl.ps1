    # What htc-fleet needs of Windows and WSL, and how it gets there. The
    # one-line installer and the setup program both run this. It needs Say,
    # Warn and Fail.
    $minBuild = 22621
    $minWsl = [version]'2.0.9'
    $wslExe = "$env:SystemRoot\System32\wsl.exe"
    $env:WSL_UTF8 = '1'

    # Run a program and return the lines it prints, its errors among them.
    # Windows PowerShell would otherwise stop at the first line of an error.
    function Invoke-Program([string]$program, [string[]]$arguments) {
        $ErrorActionPreference = 'Continue'
        & $program @arguments 2>&1 | ForEach-Object { "$_" }
    }

    function Test-Admin {
        $id = [Security.Principal.WindowsIdentity]::GetCurrent()
        (New-Object Security.Principal.WindowsPrincipal $id).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
    }

    function Get-WslVersion {
        $out = Invoke-Program $wslExe '--version'
        if ($LASTEXITCODE -ne 0 -or -not $out) { return $null }
        $found = [regex]::Match(($out -join "`n"), '(\d+\.\d+\.\d+)')
        if (-not $found.Success) { return $null }
        [version]$found.Groups[1].Value
    }

    function Get-FeatureState([string]$name) {
        $f = Get-WindowsOptionalFeature -Online -FeatureName $name -ErrorAction SilentlyContinue
        if ($f) { "$($f.State)" } else { '' }
    }

    function Test-RestartPending {
        foreach ($name in 'VirtualMachinePlatform', 'Microsoft-Windows-Subsystem-Linux') {
            if ((Get-FeatureState $name) -eq 'EnablePending') { return $true }
        }
        $false
    }

    # Whether Windows' hypervisor runs, which WSL 2 needs.
    function Test-Hypervisor {
        try { [bool](Get-CimInstance Win32_ComputerSystem).HypervisorPresent } catch { $true }
    }

    # Whether the firmware says that virtualization is off. While the
    # hypervisor runs, Windows does not say, and this is false.
    function Test-FirmwareVirtualizationOff {
        try { [bool](@(Get-CimInstance Win32_Processor) | Where-Object { $_.VirtualizationFirmwareEnabled -eq $false }) }
        catch { $false }
    }

    # WSL installed for every account, by its own installer.
    function Test-WslForAll { Test-Path (Join-Path $env:ProgramFiles 'WSL\wsl.exe') }

    # The accounts for which WSL's package from the Microsoft Store is
    # registered; none if that is not known.
    function Get-WslPackageUsers {
        try {
            @(Get-AppxPackage -AllUsers -Name 'MicrosoftCorporationII.WindowsSubsystemForLinux' -ErrorAction Stop) |
                ForEach-Object { $_.PackageUserInformation } |
                Where-Object { "$($_.InstallState)" -eq 'Installed' } |
                ForEach-Object { if ($_.UserSecurityId.Username) { $_.UserSecurityId.Username } else { $_.UserSecurityId.Sid } } |
                Sort-Object -Unique
        } catch { @() }
    }

    # Installs WSL for every account with the installer from WSL's releases
    # on GitHub, signed by Microsoft. It returns whether Windows must restart.
    function Install-WslForAll {
        $release = Invoke-RestMethod -UseBasicParsing -Uri 'https://api.github.com/repos/microsoft/WSL/releases/latest' -UserAgent 'htc-fleet-installer'
        $asset = @($release.assets | Where-Object { $_.name -match '^wsl\..*x64\.msi$' }) | Select-Object -First 1
        if (-not $asset) { throw "WSL's release $($release.tag_name) has no installer for x64" }
        $file = Join-Path ([IO.Path]::GetTempPath()) ("wsl-" + [guid]::NewGuid() + ".msi")
        $log = Join-Path ([IO.Path]::GetTempPath()) 'htc-fleet-wsl-install.log'
        try {
            Say "Downloading WSL $($release.tag_name)."
            Invoke-WebRequest -UseBasicParsing -Uri $asset.browser_download_url -OutFile $file
            $sig = Get-AuthenticodeSignature $file
            if ($sig.Status -ne 'Valid' -or $sig.SignerCertificate.Subject -notmatch 'O=Microsoft Corporation') {
                throw "the WSL installer from GitHub is not signed by Microsoft"
            }
            Say "Installing WSL $($release.tag_name) for every account."
            $p = Start-Process msiexec.exe -Wait -PassThru -ArgumentList @('/i', "`"$file`"", '/qn', '/norestart', '/l*v', "`"$log`"")
            if ($p.ExitCode -ne 0 -and $p.ExitCode -ne 3010) { throw "WSL's installer failed with $($p.ExitCode); see $log" }
            $p.ExitCode -eq 3010
        } finally {
            Remove-Item -Force -ErrorAction SilentlyContinue $file
        }
    }

    # Checks Windows, and installs, updates and turns on what WSL 2 needs.
    # It returns why Windows must restart before htc-fleet is installed, or
    # nothing.
    function Initialize-Wsl {
        if (-not (Test-Admin)) { Fail "run this in PowerShell as an administrator" }
        $build = [int](Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion').CurrentBuild
        if ($build -lt $minBuild) { Fail "this needs Windows 11, version 22H2 or later; this is build $build" }
        if ($env:PROCESSOR_ARCHITECTURE -ne 'AMD64') { Fail "this needs a 64-bit Intel or AMD processor" }

        if (Test-RestartPending) { return "WSL is being installed." }
        if (-not (Test-Hypervisor) -and (Test-FirmwareVirtualizationOff)) {
            Fail ("virtualization is turned off in this PC's firmware, so WSL 2 cannot run. Turn it on in the UEFI or BIOS " +
                "settings (https://aka.ms/enablevirtualization), then run this again")
        }
        $wsl = Get-WslVersion
        if (-not $wsl) {
            Say "Installing WSL."
            & $wslExe --install --no-distribution | Out-Host
            if ($LASTEXITCODE -ne 0) { Fail "wsl --install failed with $LASTEXITCODE" }
            if (Test-RestartPending) { return "WSL is installed." }
            $wsl = Get-WslVersion
            if (-not $wsl) { Fail "WSL was installed but does not answer; restart Windows and run this again" }
        }
        if ($wsl -lt $minWsl) {
            Say "Updating WSL from $wsl."
            & $wslExe --update | Out-Host
            if ($LASTEXITCODE -ne 0) { Fail "wsl --update failed with $LASTEXITCODE" }
        }
        if ((Get-FeatureState 'VirtualMachinePlatform') -eq 'Disabled') {
            Say "Turning on Virtual Machine Platform, which WSL 2 needs."
            $r = Enable-WindowsOptionalFeature -Online -FeatureName VirtualMachinePlatform -All -NoRestart
            if ($r.RestartNeeded) { return "Virtual Machine Platform is on." }
        }
        if (-not (Test-Hypervisor)) {
            Warn ("Windows' hypervisor does not run, so WSL 2 may not start. If the distribution does not start, turn on " +
                "virtualization in the PC's UEFI or BIOS settings (https://aka.ms/enablevirtualization).")
        }

        # htc-fleet runs WSL under an account of its own, which WSL from the
        # Microsoft Store, registered for some people only, does not reach.
        if (-not (Test-WslForAll)) {
            $users = @(Get-WslPackageUsers)
            if ($users) {
                Say "WSL is installed only for $($users -join ', '), from the Microsoft Store. htc-fleet runs under an account of its own, which needs WSL installed for every account."
            } else {
                Say "WSL is not installed for every account on this PC. htc-fleet runs under an account of its own, which needs that."
            }
            $restart = $false
            try { $restart = Install-WslForAll } catch { Warn "WSL could not be installed for every account: $($_.Exception.Message)" }
            if ($restart) { return "WSL is installed for every account." }
            if (-not (Test-WslForAll)) {
                Warn ("WSL is still not installed for every account, so the distribution may not start. To do it yourself, " +
                    "install the .msi from https://github.com/microsoft/WSL/releases and run this again.")
            }
        }
        ''
    }
