# tunnel-vless

Minimal Go wrapper and selective build of `xray-core` (`v1.260327.0`) for a VLESS reverse tunnel (`VLESS + WebSocket/XHTTP + TLS`, portal/bridge mode). Lets external devices reach `*.ub.ac.id` services through an Ubuntu host on the internal network without port forwarding or a public IP.

> Running VLESS setups on Render can occasionally trigger automated security checks. If that happens, see [tunnel-ub](https://github.com/bagas39/tunnel-ub) for a GOST v3 (`WSS + SOCKS5`) alternative that is less likely to get flagged.

## Architecture

```text
+-----------------------+  WSS/XHTTP (CLIENT_UUID) +-----------------------------------+
| External Client       | -----------------------> | tunnel-vless (MODE=portal)        |
| Split: *.ub.ac.id     |                          | :$PORT -> /health (200 ok)        |
+-----------------------+                          |        -> $WS_PATH (127.0.0.1:    |
                                                   |           10001 VLESS in-process) |
+-----------------------+  WSS/XHTTP (BRIDGE_UUID) |   bridge -> portal register       |
| UB Network Host       | -----------------------> |   client -> portal forward        |
| tunnel-vless (bridge) |                          |   other  -> blackhole             |
+-----------------------+                          +-----------------------------------+
```

- Single Go binary handles both `MODE=portal` (Render) and `MODE=bridge` (Ubuntu host), replacing Caddy, `entrypoint.sh`, and the full `xray` CLI.
- Selective imports in `xray_imports.go` compile only VLESS, WebSocket, XHTTP (`splithttp`), TLS, TCP/UDP, blackhole, freedom, router, and reverse portal/bridge. Unused protocols and transports (`vmess`, `trojan`, `shadowsocks`, `wireguard`, `grpc`, `kcp`) and `geoip.dat` / `geosite.dat` are excluded.
- Config is assembled in memory using typed Xray protobuf structs (`common/serial.ToTypedMessage`), avoiding `infra/conf` (which pulls in every protocol) and avoiding writing credentials to `/tmp`.
- `TRANSPORT=ws` is the default (WebSocket with `heartbeatPeriod: 25`). Set `TRANSPORT=xhttp` on Render, the bridge, and client to use XHTTP (`packet-up`, random `xPaddingBytes: 100-1000`, and `xmux` connection rotation).
- Outbound TLS connections from both the bridge (`TLS_FINGERPRINT`, default `chrome`) and client (`tlsSettings.fingerprint`) use uTLS (`v1.8.x`) ClientHello mimicry.
- On the Ubuntu host, `MODE=bridge` checks `/health` until `200 ok` (up to 90s, set `WAIT_HEALTH=false` to skip) before opening the tunnel, `tunnel-vless-heartbeat.timer` (5-10 min random) pings `/health`, and `tunnel-vless-reconnect.timer` (30-60 min random) restarts the session.

## Files

| Path | Role |
| --- | --- |
| `main.go`, `config.go`, `xray_imports.go`, `config_test.go` | Dual-mode Go wrapper, selective Xray imports, HTTP/WS/XHTTP frontend, and E2E tests |
| `Dockerfile`, `.dockerignore`, `render.yaml` | Multi-stage Go build (`golang:1.26-alpine` -> `alpine:3.20`) for Render |
| `host/.env.example`, `host/setup.sh`, `host/uninstall.sh` | Ubuntu bridge installer and systemd units |
| `client/client-config.json` | Split-routing template for `v2rayN` / `v2rayNG` (`fakedns` for `domain:ub.ac.id` + DoH) |
| `client/generate-configs.ps1` | Generates UUIDs, `host/.env`, `client/client-local.json`, and a `vless://` URI |

## Setup

### 1. Generate local credentials

Run from the repo root on Windows:

```powershell
.\client\generate-configs.ps1 -RenderDomain "[your-domain]"
```

Writes `host/.env` and `client/client-local.json` (gitignored) and prints the Render env vars and `vless://` URI. Pass `-Transport xhttp` if you want to generate XHTTP (`packet-up` + `xmux`) configs instead of `ws`.

### 2. Deploy on Render

1. Push the repo to GitHub.
2. Create a Blueprint or Docker Web Service on Render. `render.yaml` sets `region: singapore`, `plan: free`, `healthCheckPath: /health`, `TRANSPORT: ws`, `WS_PATH: /ws`, and `REVERSE_DOMAIN: reverse.bridge.internal`.
3. Add `BRIDGE_UUID` and `CLIENT_UUID` from step 1 in Render's environment settings (and set `TRANSPORT=xhttp` if you chose XHTTP).
4. Check `/health` once deployed:

```bash
curl https://[your-domain]/health
```

### 3. Install the bridge on the Ubuntu host

Cross-compile the Linux binary from Windows (or let `host/setup.sh` build it if Go 1.26+ is installed on Ubuntu):

```powershell
$env:CGO_ENABLED="0"; $env:GOOS="linux"; $env:GOARCH="amd64"
go build -trimpath -ldflags="-s -w" -o bin/tunnel-vless .
```

Copy `bin/tunnel-vless` and `host/.env` to the Ubuntu host on the internal network (or copy `host/.env.example` to `host/.env` and fill in `RENDER_DOMAIN` and `BRIDGE_UUID`), then run:

```bash
sudo bash host/setup.sh
```

To uninstall:

```bash
sudo bash host/uninstall.sh
# --purge-bin removes binary
```

### 4. Configure the client

Import `client/client-local.json` as a custom Xray config in `v2rayN` (Windows) or `v2rayNG` (Android). Only `domain:ub.ac.id` uses the portal; other traffic goes direct.

To route a private subnet as well, pass `-TargetCidr "[your-subnet-cidr]"` to `generate-configs.ps1` or append it to the `ip` rule in `client/client-local.json`.

## Verification

Run Go tests locally (includes end-to-end tests for both `ws` and `xhttp`):

```bash
go test -v ./...
```

On the Ubuntu host:

```bash
sudo systemctl status tunnel-vless.service
sudo systemctl list-timers 'tunnel-vless*'
sudo journalctl -u tunnel-vless -n 30 --no-pager
```

From Windows with the client running:

```powershell
curl.exe --proxy socks5h://127.0.0.1:10808 -I https://[target-subdomain].ub.ac.id
```

## License

Licensed under [MPL-2.0](LICENSE). Built on top of [XTLS/Xray-core](https://github.com/XTLS/Xray-core) (MPL-2.0).

## Disclaimer

This project is for educational purposes and networking lab study only. Use it only on networks and hosts you own or have permission to access.
