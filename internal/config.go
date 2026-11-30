package internal

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type settings struct {
	addr, root           string
	appName              string
	baseURL              *url.URL
	maxFile, maxRequest  int64
	maxConcurrentUploads int
	defaultTTL, maxTTL   time.Duration
	uploadTimeout, grace time.Duration
	gcInterval           time.Duration
	logLevel             slog.Level
	uploadUsersFile      string
	uploadSessionTTL     time.Duration
}

func readSettings() (settings, error) {
	cfg := settings{
		addr:            envDefault("LISTEN_ADDR", ":8080"),
		root:            envDefault("STORAGE_ROOT", "data"),
		appName:         strings.TrimSpace(os.Getenv("APP_NAME")),
		uploadUsersFile: os.Getenv("UPLOAD_USERS_FILE"),
	}
	if cfg.appName == "" {
		cfg.appName = "Utakata"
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
	var requestOverhead int64
	for _, entry := range []struct {
		key, fallback string
		value         *int64
	}{
		{"MAX_FILE_SIZE", "1073741824", &cfg.maxFile},
		{"UPLOAD_REQUEST_OVERHEAD", "1048576", &requestOverhead},
	} {
		value, err := strconv.ParseInt(envDefault(entry.key, entry.fallback), 10, 64)
		if err != nil || value <= 0 || value == math.MaxInt64 {
			return cfg, fmt.Errorf("%s must be a positive byte count below %d", entry.key, int64(math.MaxInt64))
		}
		*entry.value = value
	}
	if cfg.maxFile >= math.MaxInt64-requestOverhead {
		return cfg, fmt.Errorf("MAX_FILE_SIZE plus UPLOAD_REQUEST_OVERHEAD must be below %d", int64(math.MaxInt64))
	}
	cfg.maxRequest = cfg.maxFile + requestOverhead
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
		{"UPLOAD_SESSION_TTL", "8h", &cfg.uploadSessionTTL},
	} {
		value, err := time.ParseDuration(envDefault(entry.key, entry.fallback))
		if err != nil || value <= 0 {
			return cfg, fmt.Errorf("%s must be a positive duration such as 15m", entry.key)
		}
		*entry.value = value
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
