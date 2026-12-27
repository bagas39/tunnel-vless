package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/xtls/xray-core/core"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := loadEnvConfig()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if cfg.Mode == modeBridge && cfg.WaitHealth {
		if err := waitForPortalHealth(ctx, cfg); err != nil {
			return err
		}
	}

	xrayCfg, err := buildXrayConfig(cfg)
	if err != nil {
		return err
	}

	instance, err := core.New(xrayCfg)
	if err != nil {
		return fmt.Errorf("init xray core: %w", err)
	}
	if err := instance.Start(); err != nil {
		return fmt.Errorf("start xray core: %w", err)
	}
	defer instance.Close()

	if cfg.Mode == modeBridge {
		fmt.Fprintf(os.Stderr, "bridge started -> %s%s (transport=%s)\n", cfg.RenderDomain, cfg.WSPath, cfg.Transport)
		<-ctx.Done()
		return nil
	}

	srv := newPortalServer(cfg)
	errCh := make(chan error, 1)
	go func() {
		fmt.Fprintf(os.Stderr, "portal listening on :%d (transport=%s path=%s)\n", cfg.Port, cfg.Transport, cfg.WSPath)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("http server: %w", err)
		}
		return nil
	case <-ctx.Done():
		// close xray first
		_ = instance.Close()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		return nil
	}
}

func newPortalServer(cfg Config) *http.Server {
	return &http.Server{
		Addr:              ":" + strconv.Itoa(cfg.Port),
		Handler:           newPortalHandler(cfg.Transport, cfg.WSPath, cfg.InternalPort),
		ReadHeaderTimeout: 10 * time.Second,
	}
}

func newPortalHandler(transport, wsPath string, internalPort int) http.Handler {
	target, _ := url.Parse("http://127.0.0.1:" + strconv.Itoa(internalPort))
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	proxy.Transport = &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		DisableCompression: true,
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write([]byte("ok"))
			}
			return
		}

		// xhttp uses subpaths
		matchTransport := r.URL.Path == wsPath
		if transport == transportXHTTP && strings.HasPrefix(r.URL.Path, wsPath+"/") {
			matchTransport = true
		}
		if matchTransport {
			proxy.ServeHTTP(w, r)
			return
		}

		http.NotFound(w, r)
	})
}

func portalHealthURL(cfg Config) string {
	scheme := "https"
	defaultP := 443
	if !cfg.BridgeTLS {
		scheme = "http"
		defaultP = 80
	}
	host := cfg.RenderDomain
	if cfg.RenderPort != 0 && cfg.RenderPort != defaultP {
		host = net.JoinHostPort(host, strconv.Itoa(cfg.RenderPort))
	}
	return scheme + "://" + host + "/health"
}

func waitForPortalHealth(ctx context.Context, cfg Config) error {
	healthURL := portalHealthURL(cfg)
	timeout := cfg.HealthTimeout
	if timeout <= 0 {
		timeout = defaultHealthTimeout
	}
	retryInterval := cfg.HealthRetryInterval
	if retryInterval <= 0 {
		retryInterval = defaultHealthRetryInterval
	}

	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := &http.Client{Timeout: 15 * time.Second}
	loggedWait := false

	for {
		req, err := http.NewRequestWithContext(waitCtx, http.MethodGet, healthURL, nil)
		if err != nil {
			return fmt.Errorf("health request: %w", err)
		}

		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				if loggedWait {
					fmt.Fprintf(os.Stderr, "portal ready: %s\n", healthURL)
				}
				return nil
			}
		}

		if waitCtx.Err() != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("portal health timeout: %s", healthURL)
		}

		if !loggedWait {
			fmt.Fprintf(os.Stderr, "waiting for portal health: %s\n", healthURL)
			loggedWait = true
		}

		timer := time.NewTimer(retryInterval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("portal health timeout: %s", healthURL)
		case <-timer.C:
		}
	}
}
