param()
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
$root = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$output = Join-Path $root 'xmcl-electron-app/build/output'
$unpacked = Join-Path $output 'win-unpacked'
$public = Join-Path $root 'xmcl-electron-app/build/certificates/windows-preview.cer'
$certificate = [System.Security.Cryptography.X509Certificates.X509Certificate2]::new($public)
$expected = $certificate.Thumbprint
$sha256 = $certificate.GetCertHashString([System.Security.Cryptography.HashAlgorithmName]::SHA256)
if ($sha256 -ne $env:XMCL_WINDOWS_CERT_SHA256) { throw 'The public certificate fingerprint changed.' }
$installer = @(Get-ChildItem $output -Filter '*-selfsigned-setup.exe')
$zip = @(Get-ChildItem $output -Filter '*-selfsigned.zip')
if ($installer.Count -ne 1 -or $zip.Count -ne 1) { throw 'Expected one self-signed installer and portable ZIP.' }
$signtool = Get-ChildItem "${env:ProgramFiles(x86)}/Windows Kits/10/bin/*/x64/signtool.exe" |
  Sort-Object FullName -Descending | Select-Object -First 1
if (!$signtool) { throw 'Windows SDK signtool.exe is required for Authenticode verification.' }
$records = [System.Collections.Generic.List[object]]::new()
function Confirm-ProjectSignature([string]$file, [string]$scope) {
  if (!(Test-Path -LiteralPath $file -PathType Leaf)) { throw "Missing signed file: $scope" }
  $signature = Get-AuthenticodeSignature -LiteralPath $file
  if (!$signature.SignerCertificate -or $signature.SignerCertificate.Thumbprint -ne $expected) {
    throw "The signature publisher does not match the pinned project identity: $scope"
  }
  if (!$signature.TimeStamperCertificate) { throw "Missing trusted timestamp: $scope" }
  if ($signature.Status -ne 'Valid') { throw "Authenticode failed after runner-only trust setup: $scope ($($signature.Status))" }
  & $signtool.FullName verify /pa /all /tw /v $file
  if ($LASTEXITCODE -ne 0) { throw "signtool rejected the signed file: $scope" }
  $records.Add([ordered]@{
    scope = $scope
    name = [IO.Path]::GetFileName($file)
    bytes = (Get-Item -LiteralPath $file).Length
    sha256 = (Get-FileHash -LiteralPath $file -Algorithm SHA256).Hash.ToLowerInvariant()
    authenticode = [string]$signature.Status
    signerThumbprint = $signature.SignerCertificate.Thumbprint
    timestampSubject = $signature.TimeStamperCertificate.Subject
  })
}
$trustPath = "Cert:/CurrentUser/Root/$expected"
if (Test-Path $trustPath) { throw 'Refuse to change an existing trusted certificate.' }
$beforeTrust = Get-AuthenticodeSignature -LiteralPath $installer[0].FullName
if (!$beforeTrust.SignerCertificate -or $beforeTrust.SignerCertificate.Thumbprint -ne $expected) {
  throw 'The installer has no matching Authenticode signature.'
}
if ($beforeTrust.Status -eq 'Valid') { throw 'The preview certificate unexpectedly already has system trust.' }
$zipDirectory = Join-Path $env:RUNNER_TEMP 'xmcl-selfsigned-portable'
$installed = Join-Path $env:RUNNER_TEMP 'xmcl-selfsigned-install'
foreach ($directory in @($zipDirectory, $installed)) {
  if (Test-Path $directory) { throw "Refuse to replace an existing validation directory: $directory" }
}
$trustAdded = $false
try {
  # This affects only the ephemeral CI runner. No user-machine trust is changed.
  Import-Certificate -FilePath $public -CertStoreLocation Cert:/CurrentUser/Root | Out-Null
  $trustAdded = $true
  Confirm-ProjectSignature $installer[0].FullName 'installer'
  Confirm-ProjectSignature (Join-Path $unpacked 'XMCL Tailscale.exe') 'unpacked/app'
  Confirm-ProjectSignature (Join-Path $unpacked 'resources/tailscale-relay/xmcl-tailscale-relay.exe') 'unpacked/relay'
  Expand-Archive -LiteralPath $zip[0].FullName -DestinationPath $zipDirectory
  Confirm-ProjectSignature (Join-Path $zipDirectory 'XMCL Tailscale.exe') 'portable/app'
  Confirm-ProjectSignature (Join-Path $zipDirectory 'resources/tailscale-relay/xmcl-tailscale-relay.exe') 'portable/relay'
  $process = Start-Process -FilePath $installer[0].FullName -ArgumentList @('/S', "/D=$installed") -Wait -PassThru
  if ($process.ExitCode -ne 0) { throw "NSIS installation failed: $($process.ExitCode)" }
  $marker = Get-Content -LiteralPath (Join-Path $installed 'resources/xmcl-private-build.json') -Raw | ConvertFrom-Json
  $revision = (git -C $root rev-parse HEAD).Trim()
  if ($LASTEXITCODE -ne 0 -or $marker.revision -ne $revision -or $marker.updates -ne 'manual-complete-package-only') {
    throw 'The installed package has the wrong revision or update policy.'
  }
  Confirm-ProjectSignature (Join-Path $installed 'XMCL Tailscale.exe') 'installed/app'
  $helper = Join-Path $installed 'resources/tailscale-relay/xmcl-tailscale-relay.exe'
  Confirm-ProjectSignature $helper 'installed/relay'
  $uninstaller = @(Get-ChildItem $installed -Filter '*uninstall*.exe')
  if ($uninstaller.Count -ne 1) { throw 'Missing installed NSIS uninstaller.' }
  Confirm-ProjectSignature $uninstaller[0].FullName 'installed/uninstaller'
  & $helper --help
  if ($LASTEXITCODE -ne 0) { throw 'The installed relay could not start.' }
  # Flip one byte in an executable section; never execute this negative fixture.
  $tampered = Join-Path $env:RUNNER_TEMP 'xmcl-tampered-relay.exe'
  if (Test-Path $tampered) { throw 'Refuse to replace an existing tamper fixture.' }
  $bytes = [IO.File]::ReadAllBytes($helper)
  $pe = [BitConverter]::ToInt32($bytes, 0x3c)
  $sections = $pe + 24 + [BitConverter]::ToUInt16($bytes, $pe + 20)
  $code = [BitConverter]::ToInt32($bytes, $sections + 20)
  $bytes[$code + 16] = $bytes[$code + 16] -bxor 1
  [IO.File]::WriteAllBytes($tampered, $bytes)
  $tamperedSignature = Get-AuthenticodeSignature -LiteralPath $tampered
  if ($tamperedSignature.Status -ne 'HashMismatch') { throw 'The tampered executable was not rejected as HashMismatch.' }
} finally {
  if ($trustAdded) {
    $trusted = Get-Item -LiteralPath $trustPath
    if ($trusted.Thumbprint -ne $expected) { throw 'Refuse to remove a different trust-store entry.' }
    Remove-Item -LiteralPath $trustPath
  }
  $certificate.Dispose()
}
if (Test-Path $trustPath) { throw 'Runner-only test trust was not removed.' }
$afterTrust = Get-AuthenticodeSignature -LiteralPath $installer[0].FullName
if ($afterTrust.Status -eq 'Valid') { throw 'The self-signed preview unexpectedly remained trusted.' }
Copy-Item -LiteralPath $public -Destination (Join-Path $output 'XMCL-Tailscale-Preview-SelfSigned.cer')
$report = [ordered]@{
  revision = $revision
  selfSigned = $true
  publiclyTrusted = $false
  subject = 'CN=hw20201 XMCL Tailscale Preview'
  certificateSha256 = $sha256
  certificateThumbprint = $expected
  certificateNotBefore = (Get-AuthenticodeSignature -LiteralPath $installer[0].FullName).SignerCertificate.NotBefore.ToUniversalTime().ToString('o')
  trustBeforeTest = [string]$beforeTrust.Status
  trustAfterCleanup = [string]$afterTrust.Status
  temporaryRunnerTrustRemoved = $true
  installedCompletePackage = $true
  tamperedExecutableStatus = [string]$tamperedSignature.Status
  signedFiles = $records.ToArray()
}
$report | ConvertTo-Json -Depth 8 | Set-Content -LiteralPath (Join-Path $output 'windows-selfsigned-verification.json') -Encoding utf8
$checksumFiles = @(Get-ChildItem $output -File | Where-Object { $_.Name -match '(selfsigned.*\.(exe|zip)$|\.cer$|verification.*\.json$)' } | Sort-Object Name)
$checksums = $checksumFiles | ForEach-Object { '{0}  {1}' -f (Get-FileHash $_.FullName -Algorithm SHA256).Hash.ToLowerInvariant(), $_.Name }
$checksums | Set-Content -LiteralPath (Join-Path $output 'SHA256SUMS') -Encoding ascii
Write-Output ($report | ConvertTo-Json -Depth 8)
