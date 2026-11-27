package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var version = "dev"

type settings struct {
	addr, root           string
	baseURL              *url.URL
	maxFile, maxRequest  int64
	maxConcurrentUploads int
	defaultTTL, maxTTL   time.Duration
	uploadTimeout, grace time.Duration
	gcInterval           time.Duration
	logLevel             slog.Level
}

func readSettings() (settings, error) {
	cfg := settings{
		addr: envDefault("LISTEN_ADDR", ":8080"),
		root: envDefault("STORAGE_ROOT", "data"),
	}
	if envDefault("STORAGE_TYPE", "filesystem") != "filesystem" {
		return cfg, errors.New("STORAGE_TYPE must be filesystem")
	}
	if value := os.Getenv("BASE_URL"); value != "" {
		u, err := url.Parse(value)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
			u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" ||
			(u.Path != "" && u.Path != "/") {
			return cfg, errors.New("BASE_URL must be an HTTP or HTTPS origin")
		}
		cfg.baseURL = u
	}
	for _, entry := range []struct {
		key, fallback string
		value         *int64
	}{
		{"MAX_FILE_SIZE", "33554432", &cfg.maxFile},
		{"MAX_REQUEST_SIZE", "34603008", &cfg.maxRequest},
	} {
		value, err := strconv.ParseInt(envDefault(entry.key, entry.fallback), 10, 64)
		if err != nil || value <= 0 || value == math.MaxInt64 {
			return cfg, fmt.Errorf("%s must be a positive byte count below %d", entry.key, int64(math.MaxInt64))
		}
		*entry.value = value
	}
	concurrentUploads, err := strconv.Atoi(envDefault("MAX_CONCURRENT_UPLOADS", "4"))
	if err != nil || concurrentUploads <= 0 {
		return cfg, errors.New("MAX_CONCURRENT_UPLOADS must be a positive integer")
	}
	cfg.maxConcurrentUploads = concurrentUploads
	for _, entry := range []struct {
		key, fallback string
		value         *time.Duration
	}{
		{"DEFAULT_TTL", "24h", &cfg.defaultTTL},
		{"MAX_TTL", "168h", &cfg.maxTTL},
		{"GC_INTERVAL", "1h", &cfg.gcInterval},
		{"UPLOAD_TIMEOUT", "15m", &cfg.uploadTimeout},
		{"GC_GRACE_PERIOD", "2h", &cfg.grace},
	} {
		value, err := time.ParseDuration(envDefault(entry.key, entry.fallback))
		if err != nil || value <= 0 {
			return cfg, fmt.Errorf("%s must be a positive duration such as 15m", entry.key)
		}
		*entry.value = value
	}
	if cfg.maxRequest <= cfg.maxFile {
		return cfg, errors.New("MAX_REQUEST_SIZE must exceed MAX_FILE_SIZE to allow form data")
	}
	if cfg.defaultTTL > cfg.maxTTL {
		return cfg, errors.New("DEFAULT_TTL must not exceed MAX_TTL")
	}
	if cfg.grace <= cfg.uploadTimeout {
		return cfg, errors.New("GC_GRACE_PERIOD must exceed UPLOAD_TIMEOUT")
	}
	if err := cfg.logLevel.UnmarshalText([]byte(strings.ToUpper(envDefault("LOG_LEVEL", "info")))); err != nil {
		return cfg, errors.New("LOG_LEVEL must be debug, info, warn, or error")
	}
	return cfg, nil
}

func envDefault(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Printf("Utakata %s\n", version)
		return
	}
	if err := run(); err != nil {
		slog.Error("service failed", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := readSettings()
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.logLevel}))
	if err := os.MkdirAll(cfg.root, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(cfg.root)
	if err != nil {
		return err
	}
	defer root.Close()
	app := newApplication(cfg, store{root: root}, logger)
	listener, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	sweepDone := make(chan struct{})
	go func() {
		defer close(sweepDone)
		ticker := time.NewTicker(cfg.gcInterval)
		defer ticker.Stop()
		for ctx.Err() == nil {
			if failures := app.store.sweep(ctx, time.Now(), cfg.grace); failures != 0 {
				logger.Warn("storage sweep will retry", "failed_entries", failures)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	server := &http.Server{
		Handler:           app.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	logger.Info("listening", "address", listener.Addr().String())

	select {
	case err = <-served:
		stop()
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = server.Shutdown(shutdown)
		cancel()
		if err != nil {
			server.Close()
		}
	}
	<-sweepDone
	return err
}
