# Installer for the jennah CLI (Windows).
#
#   irm https://storage.googleapis.com/jennah-cli-dist/install.ps1 | iex
#
# Artifacts are public objects in a GCS bucket; no GitHub token or GCP auth is
# needed. Override behavior with env vars:
#   JENNAH_VERSION      pin a version, e.g. jnh-v1.2.3 (default: latest)
#   JENNAH_INSTALL_DIR  install target dir (default: %LOCALAPPDATA%\Programs\jennah)
#   JENNAH_BASE_URL     artifact base URL  (default: the public bucket)
$ErrorActionPreference = "Stop"

$Base = if ($env:JENNAH_BASE_URL) { $env:JENNAH_BASE_URL } else { "https://storage.googleapis.com/jennah-cli-dist" }
$InstallDir = if ($env:JENNAH_INSTALL_DIR) { $env:JENNAH_INSTALL_DIR } else { "$env:LOCALAPPDATA\Programs\jennah" }

$arch = switch ($env:PROCESSOR_ARCHITECTURE) {
  "AMD64" { "amd64" }
  "ARM64" { "arm64" }
  default { throw "unsupported arch: $env:PROCESSOR_ARCHITECTURE" }
}

# Default to the latest/ mirror; pin an exact version with JENNAH_VERSION.
if ($env:JENNAH_VERSION) {
  $ver = $env:JENNAH_VERSION
  $path = "cli/$ver"
} else {
  $ver = (Invoke-RestMethod "$Base/cli/stable.txt").Trim()
  $path = "cli/latest"
}
if (-not $ver) { throw "could not resolve version" }

$asset = "$ver-windows-$arch.zip"
$tmp = New-Item -ItemType Directory -Path (Join-Path $env:TEMP ([System.Guid]::NewGuid()))
try {
  Write-Host "Downloading $asset ..."
  Invoke-WebRequest "$Base/$path/$asset" -OutFile "$tmp\$asset"

  # Verify checksum when the manifest is available.
  try {
    $sums = (Invoke-WebRequest "$Base/$path/checksums.txt" -UseBasicParsing).Content
    $line = ($sums -split "`n" | Where-Object { $_ -match "  $([regex]::Escape($asset))$" })
    if ($line) {
      $want = ($line -replace '\s.*', '').ToLower()
      $got  = (Get-FileHash "$tmp\$asset" -Algorithm SHA256).Hash.ToLower()
      if ($want -ne $got) { throw "checksum verification failed" }
    }
  } catch {
    if ($_.Exception.Message -eq "checksum verification failed") { throw }
  }

  New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
  Expand-Archive "$tmp\$asset" -DestinationPath $InstallDir -Force

  # Add InstallDir to the persisted user PATH if it isn't there yet.
  $userPath = [Environment]::GetEnvironmentVariable("Path", "User")
  if ($userPath -notlike "*$InstallDir*") {
    [Environment]::SetEnvironmentVariable("Path", "$userPath;$InstallDir", "User")
    Write-Host "Added $InstallDir to your PATH (restart your shell to pick it up)."
  }

  Write-Host "Installed jnh $ver to $InstallDir\jnh.exe"
} finally {
  Remove-Item -Recurse -Force $tmp
}
