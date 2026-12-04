#!/bin/sh
# Nazgul uninstaller: curl -fsSL {{SAURON_URL}}/uninstall.sh | sudo sh
BIN=/usr/local/bin/nazgul
if [ "$(id -u)" -ne 0 ]; then
  echo "Please run as root: curl -fsSL {{SAURON_URL}}/uninstall.sh | sudo sh"
  exit 1
fi
if [ -x "$BIN" ]; then
  "$BIN" stop >/dev/null 2>&1 || true
  "$BIN" uninstall >/dev/null 2>&1 || true
fi
rm -f "$BIN" /etc/systemd/system/nazgul.service /Library/LaunchDaemons/nazgul.plist /etc/init.d/nazgul /etc/nazgul/token
rmdir /etc/nazgul 2>/dev/null || true
command -v systemctl >/dev/null 2>&1 && systemctl daemon-reload >/dev/null 2>&1 || true
echo "Nazgul removed. (Remove the node from the Sauron dashboard if you like.)"
