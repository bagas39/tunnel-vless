#!/usr/bin/env bash
set -euo pipefail

if [ "$(id -u)" -ne 0 ]; then
  echo "run as root: sudo bash host/uninstall.sh" >&2
  exit 1
fi

PURGE_BIN=false
if [ "${1:-}" = "--purge-bin" ]; then
  PURGE_BIN=true
fi

systemctl stop tunnel-vless.service tunnel-vless-heartbeat.timer tunnel-vless-heartbeat.service tunnel-vless-reconnect.timer tunnel-vless-reconnect.service 2>/dev/null || true
systemctl disable tunnel-vless.service tunnel-vless-heartbeat.timer tunnel-vless-reconnect.timer 2>/dev/null || true

rm -f /etc/systemd/system/tunnel-vless.service
rm -f /etc/systemd/system/tunnel-vless-heartbeat.service
rm -f /etc/systemd/system/tunnel-vless-heartbeat.timer
rm -f /etc/systemd/system/tunnel-vless-reconnect.service
rm -f /etc/systemd/system/tunnel-vless-reconnect.timer
rm -rf /etc/tunnel-vless

systemctl daemon-reload

if [ "$PURGE_BIN" = true ]; then
  rm -f /usr/local/bin/tunnel-vless
  echo "removed /usr/local/bin/tunnel-vless"
fi

echo "removed tunnel-vless units and /etc/tunnel-vless"
