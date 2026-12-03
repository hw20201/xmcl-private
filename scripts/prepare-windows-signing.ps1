param()
$ErrorActionPreference = 'Stop'
if (!$env:RUNNER_TEMP -or !$env:XMCL_WINDOWS_PFX_BASE64 -or !$env:XMCL_WINDOWS_PFX_PASSWORD -or !$env:XMCL_WINDOWS_CERT_SHA256) {
  throw 'The private signing job requires the project PFX, password and public certificate fingerprint.'
}
$directory = Join-Path $env:RUNNER_TEMP 'xmcl-signing'
if (Test-Path $directory) { throw 'Refuse to overwrite an existing signing directory.' }
New-Item -ItemType Directory -Path $directory | Out-Null
$pfx = Join-Path $directory 'publisher.pfx'
[System.IO.File]::WriteAllBytes($pfx, [Convert]::FromBase64String($env:XMCL_WINDOWS_PFX_BASE64))
$flags = [System.Security.Cryptography.X509Certificates.X509KeyStorageFlags]::EphemeralKeySet
$certificate = [System.Security.Cryptography.X509Certificates.X509Certificate2]::new($pfx, $env:XMCL_WINDOWS_PFX_PASSWORD, $flags)
try {
  if (!$certificate.HasPrivateKey) { throw 'The project PFX has no private key.' }
  if ($certificate.Subject -ne 'CN=hw20201 XMCL Tailscale Preview' -or $certificate.Issuer -ne $certificate.Subject) {
    throw 'Unexpected project signing identity.'
  }
  if ($certificate.NotAfter -le (Get-Date).AddDays(30)) { throw 'The project certificate expires too soon.' }
  $sha256 = $certificate.GetCertHashString([System.Security.Cryptography.HashAlgorithmName]::SHA256)
  $public = Join-Path $PSScriptRoot '../xmcl-electron-app/build/certificates/windows-preview.cer'
  if ($sha256 -ne $env:XMCL_WINDOWS_CERT_SHA256 -or (Get-FileHash $public -Algorithm SHA256).Hash -ne $sha256) {
    throw 'The signing key does not match the pinned project public certificate.'
  }
  $eku = $certificate.Extensions | Where-Object { $_.Oid.Value -eq '2.5.29.37' }
  if (!$eku -or !(@($eku.EnhancedKeyUsages | ForEach-Object Value) -contains '1.3.6.1.5.5.7.3.3')) {
    throw 'The certificate is not restricted to code signing.'
  }
  "WIN_CSC_LINK=$pfx" | Out-File -FilePath $env:GITHUB_ENV -Append -Encoding utf8
  "XMCL_WINDOWS_CERT_THUMBPRINT=$($certificate.Thumbprint)" | Out-File -FilePath $env:GITHUB_ENV -Append -Encoding utf8
  Write-Output "Prepared the project self-signed identity. Certificate SHA-256: $sha256"
} finally {
  $certificate.Dispose()
}
