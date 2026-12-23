# Prints what "htc-wsl status" says, and fails if it does not answer within
# $Seconds.
param([int]$Seconds = 60)
$htcWsl = "$env:ProgramFiles\htc-fleet\htc-wsl.exe"
$out = Join-Path $env:RUNNER_TEMP "htc-wsl-status-$PID.txt"
$p = Start-Process $htcWsl -ArgumentList status -NoNewWindow -PassThru `
  -RedirectStandardOutput $out -RedirectStandardError "$out.err"
if (-not $p.WaitForExit($Seconds * 1000)) {
  Stop-Process -Id $p.Id -Force -ErrorAction SilentlyContinue
  throw "htc-wsl status did not answer within $Seconds seconds"
}
Get-Content $out, "$out.err" -ErrorAction SilentlyContinue
Remove-Item $out, "$out.err" -ErrorAction SilentlyContinue
