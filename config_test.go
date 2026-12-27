package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xtls/xray-core/app/dispatcher"
	applog "github.com/xtls/xray-core/app/log"
	"github.com/xtls/xray-core/app/policy"
	"github.com/xtls/xray-core/app/proxyman"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/proxy/vless"
	vlessoutbound "github.com/xtls/xray-core/proxy/vless/outbound"
)

const (
	testBridgeUUID = "11111111-1111-4111-8111-111111111111"
	testClientUUID = "22222222-2222-4222-8222-222222222222"
)

func mapGetenv(vals map[string]string) func(string) string {
	return func(k string) string { return vals[k] }
}

func TestParseConfigPortalValid(t *testing.T) {
	cfg, err := parseConfig(mapGetenv(map[string]string{
		"BRIDGE_UUID": testBridgeUUID,
		"CLIENT_UUID": testClientUUID,
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Mode != modePortal || cfg.Transport != transportWS || cfg.Port != defaultPort || cfg.WSPath != "/ws" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	cfgXHTTP, err := parseConfig(mapGetenv(map[string]string{
		"TRANSPORT":   "xhttp",
		"BRIDGE_UUID": testBridgeUUID,
		"CLIENT_UUID": testClientUUID,
		"WS_PATH":     "/xhttp",
	}))
	if err != nil || cfgXHTTP.Transport != transportXHTTP {
		t.Fatalf("unexpected xhttp config: %+v (err=%v)", cfgXHTTP, err)
	}
}

func TestParseConfigBridgeValid(t *testing.T) {
	cfg, err := parseConfig(mapGetenv(map[string]string{
		"MODE":          "bridge",
		"RENDER_DOMAIN": "https://demo.onrender.com/ignored",
		"BRIDGE_UUID":   testBridgeUUID,
		"WS_PATH":       "/api/stream",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.RenderDomain != "demo.onrender.com" || cfg.WSPath != "/api/stream" || cfg.Transport != transportWS || cfg.TLSFingerprint != "chrome" || !cfg.WaitHealth {
		t.Fatalf("unexpected bridge config: %+v", cfg)
	}

	cfgNone, err := parseConfig(mapGetenv(map[string]string{
		"MODE":            "bridge",
		"TRANSPORT":       "xhttp",
		"RENDER_DOMAIN":   "demo.onrender.com",
		"BRIDGE_UUID":     testBridgeUUID,
		"TLS_FINGERPRINT": "none",
		"WAIT_HEALTH":     "false",
	}))
	if err != nil || cfgNone.Transport != transportXHTTP || cfgNone.TLSFingerprint != "" || cfgNone.WaitHealth {
		t.Fatalf("expected xhttp, empty fingerprint, waitHealth=false, got %+v (err=%v)", cfgNone, err)
	}
}

func TestParseConfigErrors(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{
			name: "missing bridge uuid",
			env:  map[string]string{"CLIENT_UUID": testClientUUID},
		},
		{
			name: "invalid transport",
			env:  map[string]string{"TRANSPORT": "grpc", "BRIDGE_UUID": testBridgeUUID, "CLIENT_UUID": testClientUUID},
		},
		{
			name: "same bridge and client uuid",
			env:  map[string]string{"BRIDGE_UUID": testBridgeUUID, "CLIENT_UUID": strings.ToUpper(testBridgeUUID)},
		},
		{
			name: "ws path equals health",
			env:  map[string]string{"BRIDGE_UUID": testBridgeUUID, "CLIENT_UUID": testClientUUID, "WS_PATH": "/health"},
		},
		{
			name: "ws path trailing slash",
			env:  map[string]string{"BRIDGE_UUID": testBridgeUUID, "CLIENT_UUID": testClientUUID, "WS_PATH": "/ws/"},
		},
		{
			name: "port collides with internal port",
			env:  map[string]string{"BRIDGE_UUID": testBridgeUUID, "CLIENT_UUID": testClientUUID, "PORT": "10001"},
		},
		{
			name: "invalid log level",
			env:  map[string]string{"BRIDGE_UUID": testBridgeUUID, "CLIENT_UUID": testClientUUID, "LOG_LEVEL": "verbose"},
		},
		{
			name: "bridge placeholder domain",
			env:  map[string]string{"MODE": "bridge", "BRIDGE_UUID": testBridgeUUID, "RENDER_DOMAIN": "[your-domain]"},
		},
		{
			name: "bridge invalid utls fingerprint",
			env:  map[string]string{"MODE": "bridge", "BRIDGE_UUID": testBridgeUUID, "RENDER_DOMAIN": "demo.onrender.com", "TLS_FINGERPRINT": "bogus"},
		},
		{
			name: "bridge invalid wait health",
			env:  map[string]string{"MODE": "bridge", "BRIDGE_UUID": testBridgeUUID, "RENDER_DOMAIN": "demo.onrender.com", "WAIT_HEALTH": "maybe"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseConfig(mapGetenv(tc.env)); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func newTestClientInstance(t *testing.T, transport string, portalPort int, wsPath, uuid string) *core.Instance {
	t.Helper()
	clientStreamCfg := buildStreamConfig(Config{
		Transport:    transport,
		WSPath:       wsPath,
		RenderDomain: "127.0.0.1",
		BridgeTLS:    false,
	}, true)

	cfg := &core.Config{
		App: []*serial.TypedMessage{
			serial.ToTypedMessage(&applog.Config{
				ErrorLogType:  applog.LogType_None,
				AccessLogType: applog.LogType_None,
			}),
			serial.ToTypedMessage(&dispatcher.Config{}),
			serial.ToTypedMessage(&policy.Config{}),
			serial.ToTypedMessage(&proxyman.OutboundConfig{}),
		},
		Outbound: []*core.OutboundHandlerConfig{
			{
				Tag: "to-portal",
				SenderSettings: serial.ToTypedMessage(&proxyman.SenderConfig{
					StreamSettings: clientStreamCfg,
				}),
				ProxySettings: serial.ToTypedMessage(&vlessoutbound.Config{
					Vnext: &protocol.ServerEndpoint{
						Address: xnet.NewIPOrDomain(xnet.ParseAddress("127.0.0.1")),
						Port:    uint32(portalPort),
						User: &protocol.User{
							Account: serial.ToTypedMessage(&vless.Account{
								Id:         uuid,
								Encryption: "none",
							}),
						},
					},
				}),
			},
		},
	}
	inst, err := core.New(cfg)
	if err != nil {
		t.Fatalf("core.New client: %v", err)
	}
	if err := inst.Start(); err != nil {
		t.Fatalf("start client: %v", err)
	}
	return inst
}

func TestEndToEndPortalBridgeTraffic(t *testing.T) {
	for _, transport := range []string{transportWS, transportXHTTP} {
		t.Run(transport, func(t *testing.T) {
			targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("hello-from-internal"))
			}))
			defer targetSrv.Close()

			wsPath := "/ws"
			if transport == transportXHTTP {
				wsPath = "/xhttp"
			}

			portalInternalPort := freePort(t)
			portalCfg := Config{
				Mode:          modePortal,
				Transport:     transport,
				Port:          freePort(t),
				InternalPort:  portalInternalPort,
				WSPath:        wsPath,
				ReverseDomain: "reverse.bridge.internal",
				LogLevel:      "none",
				BridgeUUID:    testBridgeUUID,
				ClientUUID:    testClientUUID,
			}

			pbPortal, err := buildXrayConfig(portalCfg)
			if err != nil {
				t.Fatalf("build portal config: %v", err)
			}
			portalInst, err := core.New(pbPortal)
			if err != nil {
				t.Fatalf("core.New portal: %v", err)
			}
			if err := portalInst.Start(); err != nil {
				t.Fatalf("start portal: %v", err)
			}
			defer portalInst.Close()

			portalHTTP := httptest.NewServer(newPortalHandler(transport, wsPath, portalInternalPort))
			defer func() {
				// close xray first
				_ = portalInst.Close()
				portalHTTP.CloseClientConnections()
				portalHTTP.Close()
			}()

			respHealth, err := http.Get(portalHTTP.URL + "/health")
			if err != nil {
				t.Fatalf("GET /health: %v", err)
			}
			healthBody, _ := io.ReadAll(respHealth.Body)
			respHealth.Body.Close()
			if respHealth.StatusCode != http.StatusOK || string(healthBody) != "ok" {
				t.Fatalf("unexpected /health response: %d %q", respHealth.StatusCode, string(healthBody))
			}

			resp404, err := http.Get(portalHTTP.URL + "/nope")
			if err != nil {
				t.Fatalf("GET /nope: %v", err)
			}
			resp404.Body.Close()
			if resp404.StatusCode != http.StatusNotFound {
				t.Fatalf("expected 404, got %d", resp404.StatusCode)
			}

			if transport == transportWS {
				respSub, err := http.Get(portalHTTP.URL + wsPath + "/extra")
				if err != nil {
					t.Fatalf("GET ws subpath: %v", err)
				}
				respSub.Body.Close()
				if respSub.StatusCode != http.StatusNotFound {
					t.Fatalf("expected 404 for ws subpath, got %d", respSub.StatusCode)
				}
			}

			portalHTTPPort := portalHTTP.Listener.Addr().(*net.TCPAddr).Port
			bridgeCfg := Config{
				Mode:          modeBridge,
				Transport:     transport,
				WSPath:        wsPath,
				ReverseDomain: "reverse.bridge.internal",
				LogLevel:      "none",
				BridgeUUID:    testBridgeUUID,
				RenderDomain:  "127.0.0.1",
				RenderPort:    portalHTTPPort,
				BridgeTLS:     false,
			}
			pbBridge, err := buildXrayConfig(bridgeCfg)
			if err != nil {
				t.Fatalf("build bridge config: %v", err)
			}
			bridgeInst, err := core.New(pbBridge)
			if err != nil {
				t.Fatalf("core.New bridge: %v", err)
			}
			if err := bridgeInst.Start(); err != nil {
				t.Fatalf("start bridge: %v", err)
			}
			defer bridgeInst.Close()

			clientInst := newTestClientInstance(t, transport, portalHTTPPort, wsPath, testClientUUID)
			defer clientInst.Close()

			httpClient := &http.Client{
				Timeout: 5 * time.Second,
				Transport: &http.Transport{
					DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
						dest, err := xnet.ParseDestination(network + ":" + addr)
						if err != nil {
							return nil, err
						}
						return core.Dial(ctx, clientInst, dest)
					},
				},
			}

			var lastErr error
			for attempt := 0; attempt < 25; attempt++ {
				resp, err := httpClient.Get(targetSrv.URL)
				if err == nil {
					body, readErr := io.ReadAll(resp.Body)
					resp.Body.Close()
					if readErr == nil && resp.StatusCode == http.StatusOK && string(body) == "hello-from-internal" {
						lastErr = nil
						break
					}
					lastErr = readErr
				} else {
					lastErr = err
				}
				time.Sleep(150 * time.Millisecond)
			}
			if lastErr != nil {
				t.Fatalf("end-to-end VLESS (%s) request failed: %v", transport, lastErr)
			}

			// bridge uuid blocked
			bridgeAsClient := newTestClientInstance(t, transport, portalHTTPPort, wsPath, testBridgeUUID)
			defer bridgeAsClient.Close()

			blockedClient := &http.Client{
				Timeout: 2 * time.Second,
				Transport: &http.Transport{
					DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
						dest, err := xnet.ParseDestination(network + ":" + addr)
						if err != nil {
							return nil, err
						}
						return core.Dial(ctx, bridgeAsClient, dest)
					},
				},
			}
			if resp, err := blockedClient.Get(targetSrv.URL); err == nil {
				resp.Body.Close()
				t.Fatalf("expected bridge UUID traffic to target to be blocked, got status %d", resp.StatusCode)
			}
		})
	}
}

func TestWaitForPortalHealthColdStart(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		if attempts.Add(1) < 3 {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	cfg := Config{
		RenderDomain:        "127.0.0.1",
		RenderPort:          srv.Listener.Addr().(*net.TCPAddr).Port,
		BridgeTLS:           false,
		HealthTimeout:       2 * time.Second,
		HealthRetryInterval: 25 * time.Millisecond,
	}
	if err := waitForPortalHealth(context.Background(), cfg); err != nil {
		t.Fatalf("expected health check to succeed after cold start, got: %v", err)
	}
	if got := attempts.Load(); got != 3 {
		t.Fatalf("expected 3 attempts, got %d", got)
	}
}

func TestWaitForPortalHealthTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	cfg := Config{
		RenderDomain:        "127.0.0.1",
		RenderPort:          srv.Listener.Addr().(*net.TCPAddr).Port,
		BridgeTLS:           false,
		HealthTimeout:       120 * time.Millisecond,
		HealthRetryInterval: 25 * time.Millisecond,
	}
	if err := waitForPortalHealth(context.Background(), cfg); err == nil {
		t.Fatalf("expected timeout error, got nil")
	}
}
