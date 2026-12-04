#!/bin/sh
# Nazgul updater for Linux / macOS / FreeBSD. Keeps the existing token and port.
# Usage: curl -fsSL {{SAURON_URL}}/update.sh | sudo sh
set -e
SAURON="{{SAURON_URL}}"
BIN=/usr/local/bin/nazgul

if [ "$(id -u)" -ne 0 ]; then
  echo "Please run as root: curl -fsSL $SAURON/update.sh | sudo sh"
  exit 1
fi
if [ ! -x "$BIN" ]; then
  echo "Nazgul is not installed here. Install it with the command from the Sauron dashboard."
  exit 1
fi

OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m)
case "$ARCH" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  armv7*|armv6*|armhf) ARCH=arm ;;
  i386|i686) ARCH=386 ;;
  *) echo "Unsupported architecture: $ARCH"; exit 1 ;;
esac

OLD=$("$BIN" version 2>/dev/null || echo "?")
echo ">> Downloading nazgul-$OS-$ARCH from Sauron"
if command -v curl >/dev/null 2>&1; then curl -fsSL "$SAURON/download/nazgul-$OS-$ARCH" -o "$BIN.new"
else wget -qO "$BIN.new" "$SAURON/download/nazgul-$OS-$ARCH"; fi
chmod 755 "$BIN.new"

"$BIN" stop >/dev/null 2>&1 || true
mv -f "$BIN.new" "$BIN"
"$BIN" start >/dev/null
echo "Nazgul updated: $OLD -> $("$BIN" version)"
