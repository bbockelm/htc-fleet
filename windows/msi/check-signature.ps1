# Fails unless each file has a valid Authenticode signature with a timestamp.
#
#   windows\msi\check-signature.ps1 FILE...
param([Parameter(Mandatory, ValueFromRemainingArguments)] [string[]]$Path)
$ErrorActionPreference = 'Stop'
foreach ($p in $Path) {
    $sig = Get-AuthenticodeSignature -LiteralPath $p
    if ($sig.Status -ne 'Valid') { throw "$p`: the signature is $($sig.Status): $($sig.StatusMessage)" }
    if (-not $sig.TimeStamperCertificate) { throw "$p`: the signature has no timestamp" }
    Write-Host "$p`: signed by $($sig.SignerCertificate.Subject), timestamped by $($sig.TimeStamperCertificate.Subject)"
}
