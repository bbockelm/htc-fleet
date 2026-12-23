# Waits until htc-wsl's distribution runs with its settings and htc-zygote is
# there, ready to enroll with the service that the Windows workflow installs
# for.
param([string]$Service = 'https://fleet.invalid', [int]$Minutes = 10)
$deadline = (Get-Date).AddMinutes($Minutes)
$ready = "To connect this machine to ${Service}: htc-wsl enroll"
do {
  Start-Sleep 5
  $missing = @()
  try {
    $text = (& "$PSScriptRoot\htc-wsl-status.ps1") -join "`n"
  } catch {
    $text = "$_"
    $missing += $text
  }
  if (-not $text.Contains('Distribution: running')) { $missing += 'the distribution does not run' }
  if ($text -match '(?m)^Restart: ') { $missing += 'it has yet to start again for its settings' }
  if ($text -match '(?m)^Problem: ') { $missing += 'there is a problem' }
  if (-not $text.Contains($ready)) { $missing += "htc-zygote is not ready to enroll with $Service" }
} until (-not $missing -or (Get-Date) -gt $deadline)
$text
if ($missing) { throw "after $Minutes minutes: $($missing -join '; ')" }
