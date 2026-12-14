#!/bin/sh
# Installer for the jennah CLI (macOS + Linux).
#
#   curl -fsSL https://storage.googleapis.com/jennah-cli-dist/install.sh | bash
#
# Artifacts are public objects in a GCS bucket; no GitHub token or GCP auth is
# needed. Override behavior with env vars:
#   JENNAH_VERSION      pin a version, e.g. jnh-v1.2.3 (default: latest)
#   JENNAH_INSTALL_DIR  install target dir  (default: /usr/local/bin)
#   JENNAH_BASE_URL     artifact base URL   (default: the public bucket)
set -e

BASE="${JENNAH_BASE_URL:-https://storage.googleapis.com/jennah-cli-dist}"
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

# Default to the latest/ mirror; pin an exact version with JENNAH_VERSION.
if [ -n "$JENNAH_VERSION" ]; then
  ver="$JENNAH_VERSION"
  path="cli/${ver}"
else
  ver=$(curl -fsSL "$BASE/cli/stable.txt" | tr -d '[:space:]')
  path="cli/latest"
fi
[ -n "$ver" ] || { echo "could not resolve version" >&2; exit 1; }

asset="${ver}-${os}-${arch}.tar.gz"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

echo "Downloading ${asset} ..."
curl -fsSL "$BASE/${path}/${asset}" -o "$tmp/$asset"

# Verify checksum when the manifest is available.
if curl -fsSL "$BASE/${path}/checksums.txt" -o "$tmp/checksums.txt" 2>/dev/null; then
  (cd "$tmp" && grep " ${asset}\$" checksums.txt | sha256sum -c -) \
    || { echo "checksum verification failed" >&2; exit 1; }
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
