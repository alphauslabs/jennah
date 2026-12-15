# Installer for the jennah CLI (Windows).
#
#   irm https://raw.githubusercontent.com/alphauslabs/jennah/main/jnh/install.ps1 | iex
#
# Artifacts are published to public GitHub Releases on alphauslabs/jennah; no
# GitHub token is required (GITHUB_TOKEN or GH_TOKEN is used if present to
# avoid shared-IP API rate limits). Override behavior with env vars:
#   JENNAH_VERSION      pin a version, e.g. jnh-v0.64.0 (default: latest)
#   JENNAH_INSTALL_DIR  install target dir (default: %LOCALAPPDATA%\Programs\jennah)
#   JENNAH_REPO         GitHub owner/repo (default: alphauslabs/jennah)
#   JENNAH_BASE_URL     custom static mirror base URL (overrides GitHub)
$ErrorActionPreference = "Stop"

$Repo = if ($env:JENNAH_REPO) { $env:JENNAH_REPO } else { "alphauslabs/jennah" }
$InstallDir = if ($env:JENNAH_INSTALL_DIR) { $env:JENNAH_INSTALL_DIR } else { "$env:LOCALAPPDATA\Programs\jennah" }

$arch = switch ($env:PROCESSOR_ARCHITECTURE) {
  "AMD64" { "amd64" }
  "ARM64" { "arm64" }
  default { throw "unsupported arch: $env:PROCESSOR_ARCHITECTURE" }
}

if ($env:JENNAH_BASE_URL) {
  $Base = $env:JENNAH_BASE_URL.TrimEnd("/")
  if ($env:JENNAH_VERSION) {
    $ver = $env:JENNAH_VERSION
    $downloadDir = "$Base/cli/$ver"
  } else {
    $ver = (Invoke-RestMethod "$Base/cli/stable.txt").Trim()
    $downloadDir = "$Base/cli/latest"
  }
} else {
  if ($env:JENNAH_VERSION) {
    $ver = $env:JENNAH_VERSION
  } else {
    $headers = @{
      Accept       = "application/vnd.github+json"
      "User-Agent" = "jnh-installer"
    }
    if ($env:GITHUB_TOKEN) {
      $headers["Authorization"] = "Bearer $($env:GITHUB_TOKEN)"
    } elseif ($env:GH_TOKEN) {
      $headers["Authorization"] = "Bearer $($env:GH_TOKEN)"
    }
    $releases = Invoke-RestMethod "https://api.github.com/repos/$Repo/releases?per_page=30" -Headers $headers
    $rel = $releases | Where-Object { -not $_.draft -and -not $_.prerelease -and $_.tag_name -like "jnh-v*" } | Select-Object -First 1
    if (-not $rel) { throw "could not resolve latest jnh-v* release from $Repo" }
    $ver = $rel.tag_name.Trim()
  }
  $downloadDir = "https://github.com/$Repo/releases/download/$ver"
}
if (-not $ver) { throw "could not resolve version" }

$asset = "$ver-windows-$arch.zip"
$tmp = New-Item -ItemType Directory -Path (Join-Path $env:TEMP ([System.Guid]::NewGuid()))
try {
  Write-Host "Downloading $asset ..."
  Invoke-WebRequest "$downloadDir/$asset" -OutFile "$tmp\$asset"

  # Verify checksum when the manifest is available.
  try {
    $sums = (Invoke-WebRequest "$downloadDir/checksums.txt" -UseBasicParsing).Content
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
