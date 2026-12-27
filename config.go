package main

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/xtls/xray-core/app/dispatcher"
	applog "github.com/xtls/xray-core/app/log"
	"github.com/xtls/xray-core/app/policy"
	"github.com/xtls/xray-core/app/proxyman"
	"github.com/xtls/xray-core/app/reverse"
	"github.com/xtls/xray-core/app/router"
	clog "github.com/xtls/xray-core/common/log"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/proxy/blackhole"
	"github.com/xtls/xray-core/proxy/freedom"
	"github.com/xtls/xray-core/proxy/vless"
	vlessinbound "github.com/xtls/xray-core/proxy/vless/inbound"
	vlessoutbound "github.com/xtls/xray-core/proxy/vless/outbound"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/splithttp"
	xtls "github.com/xtls/xray-core/transport/internet/tls"
	"github.com/xtls/xray-core/transport/internet/websocket"
)

const (
	modePortal                 = "portal"
	modeBridge                 = "bridge"
	transportWS                = "ws"
	transportXHTTP             = "xhttp"
	defaultPort                = 10000
	defaultInternalPort        = 10001
	defaultRenderPort          = 443
	defaultFingerprint         = "chrome"
	defaultWSHeartbeat         = 25
	defaultHealthTimeout       = 90 * time.Second
	defaultHealthRetryInterval = 3 * time.Second
)

var (
	uuidPattern   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	wsPathPattern = regexp.MustCompile(`^/[a-zA-Z0-9_-]+(/[a-zA-Z0-9_-]+)*$`)
	hostPattern   = regexp.MustCompile(`^[a-zA-Z0-9.-]+$`)
)

type Config struct {
	Mode                string
	Transport           string
	Port                int
	InternalPort        int
	WSPath              string
	ReverseDomain       string
	LogLevel            string
	BridgeUUID          string
	ClientUUID          string
	RenderDomain        string
	RenderPort          int
	BridgeTLS           bool
	TLSFingerprint      string
	WaitHealth          bool
	HealthTimeout       time.Duration
	HealthRetryInterval time.Duration
}

func loadEnvConfig() (Config, error) {
	return parseConfig(os.Getenv)
}

func parseConfig(getenv func(string) string) (Config, error) {
	cfg := Config{
		Mode:                strings.ToLower(envOrDefault(getenv, "MODE", modePortal)),
		Transport:           strings.ToLower(envOrDefault(getenv, "TRANSPORT", transportWS)),
		InternalPort:        defaultInternalPort,
		WSPath:              envOrDefault(getenv, "WS_PATH", "/ws"),
		ReverseDomain:       envOrDefault(getenv, "REVERSE_DOMAIN", "reverse.bridge.internal"),
		LogLevel:            strings.ToLower(envOrDefault(getenv, "LOG_LEVEL", "warning")),
		BridgeUUID:          strings.TrimSpace(getenv("BRIDGE_UUID")),
		ClientUUID:          strings.TrimSpace(getenv("CLIENT_UUID")),
		RenderDomain:        normalizeHost(getenv("RENDER_DOMAIN")),
		RenderPort:          defaultRenderPort,
		BridgeTLS:           true,
		TLSFingerprint:      strings.ToLower(envOrDefault(getenv, "TLS_FINGERPRINT", defaultFingerprint)),
		WaitHealth:          true,
		HealthTimeout:       defaultHealthTimeout,
		HealthRetryInterval: defaultHealthRetryInterval,
	}

	if cfg.Mode != modePortal && cfg.Mode != modeBridge {
		return Config{}, fmt.Errorf("invalid MODE: %s", cfg.Mode)
	}

	if cfg.Transport != transportWS && cfg.Transport != transportXHTTP {
		return Config{}, fmt.Errorf("invalid TRANSPORT: %s", cfg.Transport)
	}

	if !uuidPattern.MatchString(cfg.BridgeUUID) {
		return Config{}, fmt.Errorf("invalid BRIDGE_UUID")
	}

	if !wsPathPattern.MatchString(cfg.WSPath) || cfg.WSPath == "/health" {
		return Config{}, fmt.Errorf("invalid WS_PATH: %s", cfg.WSPath)
	}

	if !hostPattern.MatchString(cfg.ReverseDomain) {
		return Config{}, fmt.Errorf("invalid REVERSE_DOMAIN: %s", cfg.ReverseDomain)
	}

	switch cfg.LogLevel {
	case "debug", "info", "warning", "error", "none":
	default:
		return Config{}, fmt.Errorf("invalid LOG_LEVEL: %s", cfg.LogLevel)
	}

	switch cfg.Mode {
	case modePortal:
		portStr := envOrDefault(getenv, "PORT", strconv.Itoa(defaultPort))
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return Config{}, fmt.Errorf("invalid PORT: %s", portStr)
		}
		if port == cfg.InternalPort {
			return Config{}, fmt.Errorf("PORT conflicts with internal listener port %d", cfg.InternalPort)
		}
		cfg.Port = port

		if !uuidPattern.MatchString(cfg.ClientUUID) {
			return Config{}, fmt.Errorf("invalid CLIENT_UUID")
		}
		if strings.EqualFold(cfg.BridgeUUID, cfg.ClientUUID) {
			return Config{}, fmt.Errorf("BRIDGE_UUID and CLIENT_UUID must differ")
		}

	case modeBridge:
		if cfg.RenderDomain == "" || cfg.RenderDomain == "[your-domain]" || !hostPattern.MatchString(cfg.RenderDomain) {
			return Config{}, fmt.Errorf("invalid RENDER_DOMAIN: %s", cfg.RenderDomain)
		}
		if cfg.TLSFingerprint == "none" {
			cfg.TLSFingerprint = ""
		} else if cfg.TLSFingerprint != "" && xtls.GetFingerprint(cfg.TLSFingerprint) == nil {
			return Config{}, fmt.Errorf("invalid TLS_FINGERPRINT: %s", cfg.TLSFingerprint)
		}
		waitHealthRaw := strings.ToLower(envOrDefault(getenv, "WAIT_HEALTH", "true"))
		switch waitHealthRaw {
		case "true", "1", "yes":
			cfg.WaitHealth = true
		case "false", "0", "no":
			cfg.WaitHealth = false
		default:
			return Config{}, fmt.Errorf("invalid WAIT_HEALTH: %s", waitHealthRaw)
		}
	}

	return cfg, nil
}

func envOrDefault(getenv func(string) string, key, fallback string) string {
	val := strings.TrimSpace(getenv(key))
	if val == "" {
		return fallback
	}
	return val
}

func normalizeHost(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	if idx := strings.IndexByte(s, '/'); idx >= 0 {
		s = s[:idx]
	}
	return s
}

func buildLogConfig(level string) *applog.Config {
	if level == "none" {
		return &applog.Config{
			ErrorLogType:  applog.LogType_None,
			AccessLogType: applog.LogType_None,
		}
	}
	sev := clog.Severity_Warning
	switch level {
	case "debug":
		sev = clog.Severity_Debug
	case "info":
		sev = clog.Severity_Info
	case "error":
		sev = clog.Severity_Error
	}
	return &applog.Config{
		ErrorLogType:  applog.LogType_Console,
		ErrorLogLevel: sev,
		AccessLogType: applog.LogType_None,
	}
}

func buildStreamConfig(cfg Config, isOutbound bool) *internet.StreamConfig {
	transport := cfg.Transport
	if transport == "" {
		transport = transportWS
	}

	var streamCfg *internet.StreamConfig
	switch transport {
	case transportXHTTP:
		xhttpCfg := &splithttp.Config{
			Path:          cfg.WSPath,
			Mode:          "packet-up",
			XPaddingBytes: &splithttp.RangeConfig{From: 100, To: 1000},
		}
		if isOutbound {
			xhttpCfg.Host = cfg.RenderDomain
			xhttpCfg.Xmux = &splithttp.XmuxConfig{
				MaxConcurrency:   &splithttp.RangeConfig{From: 16, To: 32},
				HMaxRequestTimes: &splithttp.RangeConfig{From: 600, To: 900},
				HMaxReusableSecs: &splithttp.RangeConfig{From: 1800, To: 3000},
			}
		}
		streamCfg = &internet.StreamConfig{
			ProtocolName: "splithttp",
			TransportSettings: []*internet.TransportConfig{
				{
					ProtocolName: "splithttp",
					Settings:     serial.ToTypedMessage(xhttpCfg),
				},
			},
		}
	default:
		wsCfg := &websocket.Config{
			Path:            cfg.WSPath,
			HeartbeatPeriod: defaultWSHeartbeat,
		}
		if isOutbound {
			wsCfg.Host = cfg.RenderDomain
		}
		streamCfg = &internet.StreamConfig{
			ProtocolName: "websocket",
			TransportSettings: []*internet.TransportConfig{
				{
					ProtocolName: "websocket",
					Settings:     serial.ToTypedMessage(wsCfg),
				},
			},
		}
	}

	if isOutbound && cfg.BridgeTLS {
		streamCfg.SecurityType = serial.GetMessageType(&xtls.Config{})
		streamCfg.SecuritySettings = []*serial.TypedMessage{
			serial.ToTypedMessage(&xtls.Config{
				ServerName:    cfg.RenderDomain,
				AllowInsecure: false,
				Fingerprint:   cfg.TLSFingerprint,
			}),
		}
	}

	return streamCfg
}

// direct protobuf config
func buildXrayConfig(cfg Config) (*core.Config, error) {
	switch cfg.Mode {
	case modePortal:
		return buildPortalConfig(cfg), nil
	case modeBridge:
		return buildBridgeConfig(cfg), nil
	default:
		return nil, fmt.Errorf("unsupported mode: %s", cfg.Mode)
	}
}

func buildPortalConfig(cfg Config) *core.Config {
	reverseRuleDomain := []*router.Domain{
		{Type: router.Domain_Full, Value: cfg.ReverseDomain},
	}

	return &core.Config{
		App: []*serial.TypedMessage{
			serial.ToTypedMessage(buildLogConfig(cfg.LogLevel)),
			serial.ToTypedMessage(&dispatcher.Config{}),
			serial.ToTypedMessage(&policy.Config{}),
			serial.ToTypedMessage(&proxyman.InboundConfig{}),
			serial.ToTypedMessage(&proxyman.OutboundConfig{}),
			serial.ToTypedMessage(&reverse.Config{
				PortalConfig: []*reverse.PortalConfig{
					{Tag: "portal", Domain: cfg.ReverseDomain},
				},
			}),
			serial.ToTypedMessage(&router.Config{
				DomainStrategy: router.Config_AsIs,
				Rule: []*router.RoutingRule{
					{
						InboundTag: []string{"vless-in"},
						UserEmail:  []string{"bridge"},
						Domain:     reverseRuleDomain,
						TargetTag:  &router.RoutingRule_Tag{Tag: "portal"},
					},
					{
						InboundTag: []string{"vless-in"},
						UserEmail:  []string{"bridge"},
						TargetTag:  &router.RoutingRule_Tag{Tag: "block"},
					},
					{
						InboundTag: []string{"vless-in"},
						UserEmail:  []string{"client"},
						Domain:     reverseRuleDomain,
						TargetTag:  &router.RoutingRule_Tag{Tag: "block"},
					},
					{
						InboundTag: []string{"vless-in"},
						UserEmail:  []string{"client"},
						TargetTag:  &router.RoutingRule_Tag{Tag: "portal"},
					},
				},
			}),
		},
		Inbound: []*core.InboundHandlerConfig{
			{
				Tag: "vless-in",
				ReceiverSettings: serial.ToTypedMessage(&proxyman.ReceiverConfig{
					PortList: &xnet.PortList{
						Range: []*xnet.PortRange{xnet.SinglePortRange(xnet.Port(cfg.InternalPort))},
					},
					Listen:         xnet.NewIPOrDomain(xnet.ParseAddress("127.0.0.1")),
					StreamSettings: buildStreamConfig(cfg, false),
				}),
				ProxySettings: serial.ToTypedMessage(&vlessinbound.Config{
					Clients: []*protocol.User{
						{
							Email:   "bridge",
							Account: serial.ToTypedMessage(&vless.Account{Id: cfg.BridgeUUID}),
						},
						{
							Email:   "client",
							Account: serial.ToTypedMessage(&vless.Account{Id: cfg.ClientUUID}),
						},
					},
					Decryption: "none",
				}),
			},
		},
		// block unmatched traffic
		Outbound: []*core.OutboundHandlerConfig{
			{
				Tag:           "block",
				ProxySettings: serial.ToTypedMessage(&blackhole.Config{}),
			},
		},
	}
}

func buildBridgeConfig(cfg Config) *core.Config {
	return &core.Config{
		App: []*serial.TypedMessage{
			serial.ToTypedMessage(buildLogConfig(cfg.LogLevel)),
			serial.ToTypedMessage(&dispatcher.Config{}),
			serial.ToTypedMessage(&policy.Config{}),
			serial.ToTypedMessage(&proxyman.InboundConfig{}),
			serial.ToTypedMessage(&proxyman.OutboundConfig{}),
			serial.ToTypedMessage(&reverse.Config{
				BridgeConfig: []*reverse.BridgeConfig{
					{Tag: "bridge", Domain: cfg.ReverseDomain},
				},
			}),
			serial.ToTypedMessage(&router.Config{
				DomainStrategy: router.Config_AsIs,
				Rule: []*router.RoutingRule{
					{
						InboundTag: []string{"bridge"},
						Domain: []*router.Domain{
							{Type: router.Domain_Full, Value: cfg.ReverseDomain},
						},
						TargetTag: &router.RoutingRule_Tag{Tag: "to-portal"},
					},
					{
						InboundTag: []string{"bridge"},
						TargetTag:  &router.RoutingRule_Tag{Tag: "direct"},
					},
				},
			}),
		},
		Outbound: []*core.OutboundHandlerConfig{
			{
				Tag: "to-portal",
				SenderSettings: serial.ToTypedMessage(&proxyman.SenderConfig{
					StreamSettings: buildStreamConfig(cfg, true),
				}),
				ProxySettings: serial.ToTypedMessage(&vlessoutbound.Config{
					Vnext: &protocol.ServerEndpoint{
						Address: xnet.NewIPOrDomain(xnet.ParseAddress(cfg.RenderDomain)),
						Port:    uint32(cfg.RenderPort),
						User: &protocol.User{
							Account: serial.ToTypedMessage(&vless.Account{
								Id:         cfg.BridgeUUID,
								Encryption: "none",
							}),
						},
					},
				}),
			},
			{
				Tag: "direct",
				ProxySettings: serial.ToTypedMessage(&freedom.Config{
					DomainStrategy: internet.DomainStrategy_AS_IS,
				}),
			},
		},
	}
}
