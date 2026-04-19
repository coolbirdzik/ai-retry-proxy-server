package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"
)

func main() {
	configPath := flag.String("config", "config.json", "path to config file (JSON or JSONC)")
	listenAddr := flag.String("listen", "", "override listen address from config (e.g. :9090)")
	flag.Parse()

	cfg, err := loadConfig(*configPath)
	if err != nil {
		slog.Error("failed to load config", "error", err)
		os.Exit(1)
	}

	if *listenAddr != "" {
		cfg.Proxy.Listen = *listenAddr
	}

	// Configure structured logger.
	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.Proxy.LogLevel)); err != nil {
		level = slog.LevelInfo
	}
	slog.SetDefault(slog.New(newColorHandler(os.Stderr, level)))

	// Log configured provider endpoints.
	for id, p := range cfg.Provider {
		origin, _ := p.upstreamOrigin()
		slog.Info("provider registered",
			"id", id,
			"upstream", origin,
			"endpoint", "http://"+cfg.Proxy.Listen+"/"+id+"/...",
		)
	}

	reqLog, err := newRequestLogger()
	if err != nil {
		slog.Warn("request logging disabled", "error", err)
	}

	proxy := newProxy(cfg, reqLog)

	slog.Info("retry-proxy listening",
		"addr", cfg.Proxy.Listen,
		"providers", len(cfg.Provider),
		"max_attempts", cfg.Proxy.Retry.MaxAttempts,
		"retry_on", cfg.Proxy.Retry.RetryOn,
	)

	srv := &http.Server{
		Addr:    cfg.Proxy.Listen,
		Handler: proxy,
	}
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
}
