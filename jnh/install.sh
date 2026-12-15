#!/bin/sh
# Installer for the jennah CLI (macOS and Linux).
#
#   curl -fsSL https://raw.githubusercontent.com/alphauslabs/jennah/main/jnh/install.sh | bash
#
# Artifacts are published to public GitHub Releases on alphauslabs/jennah; no
# GitHub token is required (GITHUB_TOKEN or GH_TOKEN is used if present to
# avoid shared-IP API rate limits). Override behavior with env vars:
#   JENNAH_VERSION      pin a version, e.g. jnh-v0.64.0 (default: latest)
#   JENNAH_INSTALL_DIR  install target dir (default: /usr/local/bin)
#   JENNAH_REPO         GitHub owner/repo (default: alphauslabs/jennah)
#   JENNAH_BASE_URL     custom static mirror base URL (overrides GitHub)
set -e

REPO="${JENNAH_REPO:-alphauslabs/jennah}"
BIN="jnh"
INSTALL_DIR="${JENNAH_INSTALL_DIR:-/usr/local/bin}"

os=$(uname -s | tr '[:upper:]' '[:lower:]')
arch=$(uname -m)
case "$arch" in
  x86_64|amd64) arch="amd64" ;;
  arm64|aarch64) arch="arm64" ;;
  *) echo "unsupported arch: $arch" >&2; exit 1 ;;
esac
case "$os" in
  darwin|linux) ;;
  *) echo "unsupported os: $os" >&2; exit 1 ;;
esac

resolve_github_latest() {
  api_url="https://api.github.com/repos/${REPO}/releases?per_page=30"
  tok="${GITHUB_TOKEN:-${GH_TOKEN:-}}"
  if [ -n "$tok" ]; then
    json=$(curl -fsSL -H "Accept: application/vnd.github+json" -H "User-Agent: jnh-installer" -H "Authorization: Bearer ${tok}" "$api_url")
  else
    json=$(curl -fsSL -H "Accept: application/vnd.github+json" -H "User-Agent: jnh-installer" "$api_url")
  fi

  if command -v jq >/dev/null 2>&1; then
    printf '%s\n' "$json" | jq -r '[.[] | select(.draft == false and .prerelease == false and (.tag_name | startswith("jnh-v")))][0].tag_name // empty'
    return
  fi

  if command -v python3 >/dev/null 2>&1; then
    printf '%s\n' "$json" | python3 -c '
import json, sys
for r in json.load(sys.stdin):
    tag = r.get("tag_name") or ""
    if not r.get("draft") and not r.get("prerelease") and tag.startswith("jnh-v"):
        print(tag)
        break
'
    return
  fi

  printf '%s\n' "$json" | awk '
    /^  \{/ { tag=""; draft=""; pre="" }
    /^    "tag_name":/ {
      gsub(/^    "tag_name":[[:space:]]*"|"[[:space:]]*,?[[:space:]]*$/, "")
      tag=$0
    }
    /^    "draft":/ {
      gsub(/^    "draft":[[:space:]]*|,[[:space:]]*$/, "")
      draft=$0
    }
    /^    "prerelease":/ {
      gsub(/^    "prerelease":[[:space:]]*|,[[:space:]]*$/, "")
      pre=$0
    }
    /^  \}/ {
      if (tag ~ /^jnh-v/ && draft == "false" && pre == "false") {
        print tag
        exit
      }
    }
  '
}

if [ -n "$JENNAH_BASE_URL" ]; then
  BASE="${JENNAH_BASE_URL%/}"
  if [ -n "$JENNAH_VERSION" ]; then
    ver="$JENNAH_VERSION"
    download_dir="${BASE}/cli/${ver}"
  else
    ver=$(curl -fsSL "${BASE}/cli/stable.txt" | tr -d '[:space:]')
    download_dir="${BASE}/cli/latest"
  fi
else
  if [ -n "$JENNAH_VERSION" ]; then
    ver="$JENNAH_VERSION"
  else
    ver=$(resolve_github_latest | tr -d '[:space:]')
  fi
  download_dir="https://github.com/${REPO}/releases/download/${ver}"
fi
[ -n "$ver" ] || { echo "could not resolve latest jnh-v* version" >&2; exit 1; }

asset="${ver}-${os}-${arch}.tar.gz"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

echo "Downloading ${asset} ..."
curl -fsSL "${download_dir}/${asset}" -o "$tmp/$asset"

# Verify checksum when the manifest is available.
if curl -fsSL "${download_dir}/checksums.txt" -o "$tmp/checksums.txt" 2>/dev/null; then
  if command -v sha256sum >/dev/null 2>&1; then
    (cd "$tmp" && grep " ${asset}\$" checksums.txt | sha256sum -c -) \
      || { echo "checksum verification failed" >&2; exit 1; }
  elif command -v shasum >/dev/null 2>&1; then
    (cd "$tmp" && grep " ${asset}\$" checksums.txt | shasum -a 256 -c -) \
      || { echo "checksum verification failed" >&2; exit 1; }
  fi
fi

tar xzf "$tmp/$asset" -C "$tmp"

# Elevate only when the target dir isn't writable by the current user.
if [ -w "$INSTALL_DIR" ]; then
  mv "$tmp/$BIN" "$INSTALL_DIR/$BIN"
else
  echo "Installing to ${INSTALL_DIR} (needs sudo)"
  sudo mv "$tmp/$BIN" "$INSTALL_DIR/$BIN"
fi
chmod +x "$INSTALL_DIR/$BIN"

echo "Installed $BIN ${ver} to $INSTALL_DIR/$BIN"
"$INSTALL_DIR/$BIN" version 2>/dev/null || true
