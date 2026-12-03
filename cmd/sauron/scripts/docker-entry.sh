#!/bin/sh
# Nazgul container entrypoint (Synology, Unraid, TrueNAS, any Docker host).
# Runs inside a plain alpine container started with --privileged --network host --pid host -v /:/host:ro
# It fetches the agent from Sauron on every start (so restarting the container updates it),
# installs smartctl for drive health, registers with Sauron, then runs the agent.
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
    *) shift ;;
  esac
done
[ -n "$TOKEN" ] || { echo "--token is required"; exit 1; }

case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  armv7*|armv6*) ARCH=arm ;;
  i386|i686) ARCH=386 ;;
  *) echo "unsupported arch $(uname -m)"; exit 1 ;;
esac

if ! command -v smartctl >/dev/null 2>&1; then
  echo ">> Installing smartmontools (drive health)"
  apk add --no-cache smartmontools >/dev/null 2>&1 || echo "!! could not install smartmontools; drive health will be missing"
fi

BIN=/usr/local/bin/nazgul
mkdir -p /usr/local/bin
echo ">> Fetching nazgul-linux-$ARCH from $SAURON"
if wget -qO "$BIN.tmp" "$SAURON/download/nazgul-linux-$ARCH"; then
  chmod 755 "$BIN.tmp" && mv -f "$BIN.tmp" "$BIN"
elif [ -x "$BIN" ]; then
  echo "!! Sauron unreachable, starting the copy we already have"
else
  echo "!! Could not download the agent from $SAURON"; sleep 30; exit 1
fi

if [ "$REGISTER" = 1 ]; then
  [ -n "$NAME" ] || NAME=$(cat "${NAZGUL_HOST_ROOT:-}/etc/hostname" 2>/dev/null || hostname)
  # Sauron sees our source IP; on a host-network container that's the NAS's own address
  # (its Tailscale IP when Sauron is reached over Tailscale).
  wget -qO- --header="Authorization: Bearer $TOKEN" --header="Content-Type: application/json" \
    --post-data="{\"name\":\"$NAME\",\"port\":$PORT}" "$SAURON/api/register" >/dev/null 2>&1 \
    && echo ">> Registered with Sauron as '$NAME'" \
    || echo "!! Could not register automatically - add this machine in the Sauron UI instead."
fi

echo ">> The Nazgul rides (port $PORT)"
exec "$BIN" run --token "$TOKEN" --port "$PORT"
