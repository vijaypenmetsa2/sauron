#!/bin/sh
# Nazgul container entrypoint (Synology, Unraid, TrueNAS, any Docker host).
# Runs inside a plain alpine container started with --privileged --network host --pid host -v /:/host:ro
# It fetches the agent from Sauron on every start (so restarting the container updates it),
# installs smartctl for drive health, registers with Sauron, then runs the agent.
SAURON="{{SAURON_URL}}"
# The token comes from the NAZGUL_TOKEN environment variable (preferred: env
# vars aren't visible in other users' `ps` output) or, for older setups, --token.
TOKEN="${NAZGUL_TOKEN:-}"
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
[ -n "$TOKEN" ] || { echo "Set NAZGUL_TOKEN (copy the command from the Sauron dashboard)"; exit 1; }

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
  # We share the host's network, so its Tailscale address (100.64.0.0/10) is
  # visible on our interfaces. Without it Sauron has to guess from the request's
  # source IP, which can be a Docker gateway on Sauron's side (e.g. 172.x.0.1).
  IP=$(ip -4 -o addr show 2>/dev/null | awk '{print $4}' | cut -d/ -f1 \
    | grep -E '^100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.' | head -n1)
  wget -qO- --header="Authorization: Bearer $TOKEN" --header="Content-Type: application/json" \
    --post-data="{\"name\":\"$NAME\",\"ip\":\"$IP\",\"port\":$PORT}" "$SAURON/api/register" >/dev/null 2>&1 \
    && echo ">> Registered with Sauron as '$NAME' ${IP:+($IP)}" \
    || echo "!! Could not register automatically - add this machine in the Sauron UI instead."
fi

echo ">> The Nazgul rides (port $PORT)"
export NAZGUL_TOKEN="$TOKEN"
exec "$BIN" run --port "$PORT"
