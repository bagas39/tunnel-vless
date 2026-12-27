#!/usr/bin/env bash
set -euo pipefail

if [ "$(id -u)" -ne 0 ]; then
  echo "run as root: sudo bash host/setup.sh" >&2
  exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
ENV_FILE="${SCRIPT_DIR}/.env"

if [ ! -f "$ENV_FILE" ]; then
  echo "missing ${ENV_FILE} (copy .env.example first)" >&2
  exit 1
fi

# strip windows crlf
set -a
source <(sed 's/\r$//' "$ENV_FILE")
set +a

RENDER_DOMAIN="${RENDER_DOMAIN:-}"
BRIDGE_UUID="${BRIDGE_UUID:-}"
TRANSPORT="${TRANSPORT:-ws}"
WS_PATH="${WS_PATH:-/ws}"
REVERSE_DOMAIN="${REVERSE_DOMAIN:-reverse.bridge.internal}"
HEARTBEAT_MIN_MIN="${HEARTBEAT_MIN_MIN:-5}"
HEARTBEAT_MAX_MIN="${HEARTBEAT_MAX_MIN:-10}"
RECONNECT_MIN_MIN="${RECONNECT_MIN_MIN:-30}"
RECONNECT_MAX_MIN="${RECONNECT_MAX_MIN:-60}"
TLS_FINGERPRINT="${TLS_FINGERPRINT:-chrome}"
LOG_LEVEL="${LOG_LEVEL:-warning}"

RENDER_DOMAIN="${RENDER_DOMAIN#https://}"
RENDER_DOMAIN="${RENDER_DOMAIN#http://}"
RENDER_DOMAIN="${RENDER_DOMAIN%%/*}"

if [ -z "$RENDER_DOMAIN" ] || [ "$RENDER_DOMAIN" = "[your-domain]" ] || ! [[ "$RENDER_DOMAIN" =~ ^[a-zA-Z0-9.-]+$ ]]; then
  echo "invalid RENDER_DOMAIN: ${RENDER_DOMAIN}" >&2
  exit 1
fi

if [ -z "$BRIDGE_UUID" ] || [ "$BRIDGE_UUID" = "[your-bridge-uuid]" ] || ! [[ "$BRIDGE_UUID" =~ ^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$ ]]; then
  echo "invalid BRIDGE_UUID" >&2
  exit 1
fi

if ! [[ "$WS_PATH" =~ ^/[a-zA-Z0-9_-]+(/[a-zA-Z0-9_-]+)*$ ]] || [ "$WS_PATH" = "/health" ]; then
  echo "invalid WS_PATH: ${WS_PATH}" >&2
  exit 1
fi

if ! [[ "$REVERSE_DOMAIN" =~ ^[a-zA-Z0-9.-]+$ ]]; then
  echo "invalid REVERSE_DOMAIN: ${REVERSE_DOMAIN}" >&2
  exit 1
fi

if ! [[ "$HEARTBEAT_MIN_MIN" =~ ^[0-9]+$ ]] || ! [[ "$HEARTBEAT_MAX_MIN" =~ ^[0-9]+$ ]] \
  || [ "$HEARTBEAT_MIN_MIN" -lt 1 ] || [ "$HEARTBEAT_MAX_MIN" -gt 14 ] \
  || [ "$HEARTBEAT_MIN_MIN" -gt "$HEARTBEAT_MAX_MIN" ]; then
  echo "HEARTBEAT_MIN_MIN/MAX must be 1..14 (min <= max)" >&2
  exit 1
fi

if ! [[ "$RECONNECT_MIN_MIN" =~ ^[0-9]+$ ]] || ! [[ "$RECONNECT_MAX_MIN" =~ ^[0-9]+$ ]] \
  || [ "$RECONNECT_MIN_MIN" -lt 5 ] || [ "$RECONNECT_MAX_MIN" -gt 1440 ] \
  || [ "$RECONNECT_MIN_MIN" -gt "$RECONNECT_MAX_MIN" ]; then
  echo "RECONNECT_MIN_MIN/MAX must be 5..1440 (min <= max)" >&2
  exit 1
fi

HEARTBEAT_RANDOM_SPAN=$((HEARTBEAT_MAX_MIN - HEARTBEAT_MIN_MIN))
RECONNECT_RANDOM_SPAN=$((RECONNECT_MAX_MIN - RECONNECT_MIN_MIN))

TRANSPORT="${TRANSPORT,,}"
case "$TRANSPORT" in
  ws|xhttp) ;;
  *)
    echo "invalid TRANSPORT: ${TRANSPORT}" >&2
    exit 1
    ;;
esac

TLS_FINGERPRINT="${TLS_FINGERPRINT,,}"
case "$TLS_FINGERPRINT" in
  chrome|firefox|safari|ios|android|edge|random|randomized|none) ;;
  *)
    echo "invalid TLS_FINGERPRINT: ${TLS_FINGERPRINT}" >&2
    exit 1
    ;;
esac

case "$LOG_LEVEL" in
  debug|info|warning|error|none) ;;
  *)
    echo "invalid LOG_LEVEL: ${LOG_LEVEL}" >&2
    exit 1
    ;;
esac

missing_pkgs=()
command -v curl >/dev/null 2>&1 || missing_pkgs+=(curl)
if [ ! -d /etc/ssl/certs ] || [ -z "$(ls -A /etc/ssl/certs 2>/dev/null || true)" ]; then
  missing_pkgs+=(ca-certificates)
fi

if [ "${#missing_pkgs[@]}" -gt 0 ]; then
  if command -v apt-get >/dev/null 2>&1; then
    echo "installing: ${missing_pkgs[*]}"
    apt-get update -qq
    DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "${missing_pkgs[@]}"
  else
    echo "missing tools (no apt-get): ${missing_pkgs[*]}" >&2
    exit 1
  fi
fi

BIN_TARGET="/usr/local/bin/tunnel-vless"
if [ -f "${REPO_ROOT}/bin/tunnel-vless" ]; then
  install -m 755 "${REPO_ROOT}/bin/tunnel-vless" "$BIN_TARGET"
  echo "installed ${BIN_TARGET} from bin/tunnel-vless"
elif [ -f "${SCRIPT_DIR}/tunnel-vless" ]; then
  install -m 755 "${SCRIPT_DIR}/tunnel-vless" "$BIN_TARGET"
  echo "installed ${BIN_TARGET} from host/tunnel-vless"
elif [ -f "${REPO_ROOT}/go.mod" ] && command -v go >/dev/null 2>&1; then
  echo "building tunnel-vless from source"
  (cd "$REPO_ROOT" && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$BIN_TARGET" .)
  chmod 755 "$BIN_TARGET"
  echo "built ${BIN_TARGET}"
elif [ -x "$BIN_TARGET" ]; then
  echo "tunnel-vless already present"
else
  echo "missing binary: place linux binary at bin/tunnel-vless or install go" >&2
  exit 1
fi

if ! id -u tunnel-vless >/dev/null 2>&1; then
  useradd --system --no-create-home --shell /usr/sbin/nologin tunnel-vless
  echo "created user tunnel-vless"
fi

mkdir -p /etc/tunnel-vless
chown root:tunnel-vless /etc/tunnel-vless
chmod 750 /etc/tunnel-vless

cat > /etc/tunnel-vless/bridge.env <<EOF
MODE=bridge
RENDER_DOMAIN=${RENDER_DOMAIN}
BRIDGE_UUID=${BRIDGE_UUID}
TRANSPORT=${TRANSPORT}
WS_PATH=${WS_PATH}
REVERSE_DOMAIN=${REVERSE_DOMAIN}
TLS_FINGERPRINT=${TLS_FINGERPRINT}
LOG_LEVEL=${LOG_LEVEL}
EOF

chown tunnel-vless:tunnel-vless /etc/tunnel-vless/bridge.env
chmod 600 /etc/tunnel-vless/bridge.env

CURL_BIN="$(command -v curl)"
SYSTEMCTL_BIN="$(command -v systemctl)"

cat > /etc/systemd/system/tunnel-vless.service <<EOF
[Unit]
Description=VLESS reverse bridge
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=tunnel-vless
Group=tunnel-vless
EnvironmentFile=/etc/tunnel-vless/bridge.env
ExecStart=${BIN_TARGET}
Restart=always
RestartSec=5
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
EOF

cat > /etc/systemd/system/tunnel-vless-heartbeat.service <<EOF
[Unit]
Description=VLESS bridge health check
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
User=tunnel-vless
Group=tunnel-vless
ExecStart=${CURL_BIN} -fsS --max-time 15 https://${RENDER_DOMAIN}/health
NoNewPrivileges=true
EOF

cat > /etc/systemd/system/tunnel-vless-heartbeat.timer <<EOF
[Unit]
Description=VLESS bridge health check timer

[Timer]
OnActiveSec=1min
OnUnitActiveSec=${HEARTBEAT_MIN_MIN}min
RandomizedDelaySec=${HEARTBEAT_RANDOM_SPAN}min
FixedRandomDelay=false
AccuracySec=15s
Persistent=true

[Install]
WantedBy=timers.target
EOF

cat > /etc/systemd/system/tunnel-vless-reconnect.service <<EOF
[Unit]
Description=VLESS bridge reconnect
After=network-online.target

[Service]
Type=oneshot
ExecStart=${SYSTEMCTL_BIN} restart tunnel-vless.service
EOF

cat > /etc/systemd/system/tunnel-vless-reconnect.timer <<EOF
[Unit]
Description=VLESS bridge reconnect timer

[Timer]
# delay after boot
OnActiveSec=${RECONNECT_MIN_MIN}min
OnUnitActiveSec=${RECONNECT_MIN_MIN}min
RandomizedDelaySec=${RECONNECT_RANDOM_SPAN}min
FixedRandomDelay=false
AccuracySec=30s
Persistent=false

[Install]
WantedBy=timers.target
EOF

systemctl daemon-reload
systemctl enable tunnel-vless.service tunnel-vless-heartbeat.timer tunnel-vless-reconnect.timer
systemctl restart tunnel-vless.service tunnel-vless-heartbeat.timer tunnel-vless-reconnect.timer

if "$CURL_BIN" -fsS --max-time 15 "https://${RENDER_DOMAIN}/health" >/dev/null; then
  echo "health: ok (https://${RENDER_DOMAIN}/health)"
else
  echo "health: unreachable (https://${RENDER_DOMAIN}/health)" >&2
fi

echo "done"
echo "  sudo systemctl status tunnel-vless.service"
echo "  sudo systemctl list-timers 'tunnel-vless*'"
echo "  sudo journalctl -u tunnel-vless -n 30 --no-pager"
