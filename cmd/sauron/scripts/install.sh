#!/bin/sh
# Nazgul installer for Linux / macOS / FreeBSD.
# Usage: curl -fsSL {{SAURON_URL}}/install.sh | sudo sh -s -- --token <TOKEN> [--port 9877] [--name myhost] [--no-register]
set -e

SAURON="{{SAURON_URL}}"
TOKEN=""
PORT=9877
NAME=""
REGISTER=1

while [ $# -gt 0 ]; do
  case "$1" in
    --token) TOKEN="$2"; shift 2 ;;
    --port) PORT="$2"; shift 2 ;;
    --name) NAME="$2"; shift 2 ;;
    --no-register) REGISTER=0; shift ;;
    *) echo "unknown option: $1"; exit 1 ;;
  esac
done

if [ "$(id -u)" -ne 0 ]; then
  echo "Please run as root, e.g.: curl -fsSL $SAURON/install.sh | sudo sh -s -- --token <TOKEN>"
  exit 1
fi
[ -n "$TOKEN" ] || { echo "--token is required (copy it from the Sauron dashboard)"; exit 1; }

OS=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$OS" in linux|darwin|freebsd) ;; *) echo "Unsupported OS: $OS"; exit 1 ;; esac
ARCH=$(uname -m)
case "$ARCH" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  armv7*|armv6*|armhf) ARCH=arm ;;
  i386|i686) ARCH=386 ;;
  *) echo "Unsupported architecture: $ARCH"; exit 1 ;;
esac

fetch() { # url dest
  if command -v curl >/dev/null 2>&1; then curl -fsSL "$1" -o "$2"
  else wget -qO "$2" "$1"; fi
}

BIN=/usr/local/bin/nazgul
mkdir -p /usr/local/bin

if [ -x "$BIN" ]; then
  echo ">> Removing previous Nazgul service"
  "$BIN" stop >/dev/null 2>&1 || true
  "$BIN" uninstall >/dev/null 2>&1 || true
fi

echo ">> Downloading nazgul-$OS-$ARCH from Sauron"
fetch "$SAURON/download/nazgul-$OS-$ARCH" "$BIN.tmp"
chmod 755 "$BIN.tmp"
mv -f "$BIN.tmp" "$BIN"

echo ">> Installing boot-time service"
"$BIN" install --token "$TOKEN" --port "$PORT"
"$BIN" start

# Open the port on common Linux firewalls if they are active.
if command -v ufw >/dev/null 2>&1 && ufw status 2>/dev/null | grep -q "Status: active"; then
  ufw allow "$PORT"/tcp >/dev/null 2>&1 || true
fi
if command -v firewall-cmd >/dev/null 2>&1 && firewall-cmd --state >/dev/null 2>&1; then
  firewall-cmd --permanent --add-port="$PORT"/tcp >/dev/null 2>&1 && firewall-cmd --reload >/dev/null 2>&1 || true
fi

if [ "$REGISTER" = 1 ]; then
  IP=""
  for ts in tailscale /Applications/Tailscale.app/Contents/MacOS/Tailscale; do
    if command -v "$ts" >/dev/null 2>&1 || [ -x "$ts" ]; then
      IP=$("$ts" ip -4 2>/dev/null | head -n1) || true
      [ -n "$IP" ] && break
    fi
  done
  [ -n "$NAME" ] || NAME=$(hostname -s 2>/dev/null || hostname)
  BODY="{\"name\":\"$NAME\",\"ip\":\"$IP\",\"port\":$PORT}"
  echo ">> Registering with Sauron as '$NAME' ${IP:+($IP)}"
  if command -v curl >/dev/null 2>&1; then
    curl -fsS -X POST "$SAURON/api/register" -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" -d "$BODY" >/dev/null \
      || echo "!! Could not register automatically - add this machine in the Sauron UI instead."
  else
    wget -qO- --header="Authorization: Bearer $TOKEN" --header="Content-Type: application/json" --post-data="$BODY" "$SAURON/api/register" >/dev/null \
      || echo "!! Could not register automatically - add this machine in the Sauron UI instead."
  fi
fi

echo ""
echo "The Nazgul rides. Listening on port $PORT and starts on boot."
echo "Uninstall: curl -fsSL $SAURON/uninstall.sh | sudo sh"
