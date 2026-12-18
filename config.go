package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"time"
)

// Config comes from environment variables only.
type Config struct {
	EtsyKeystring    string
	EtsySharedSecret string
	EtsyRedirectURI  string
	BambuddyURL      string
	BambuddyAPIKey   string
	HAWebhookURL     string
	StateDir         string
	ListenAddr       string
	SKUTagPrefix     string
	PollInterval     time.Duration
	MaxQuantity      int
	ManualStart      bool
	LogLevel         slog.Level
}

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func loadConfig() (Config, error) {
	c := Config{
		EtsyKeystring:    os.Getenv("ETSY_KEYSTRING"),
		EtsySharedSecret: os.Getenv("ETSY_SHARED_SECRET"),
		EtsyRedirectURI:  env("ETSY_REDIRECT_URI", "https://localhost/etsy-to-bambuddy/callback"),
		BambuddyURL:      env("BAMBUDDY_URL", "http://bambuddy:8000"),
		BambuddyAPIKey:   os.Getenv("BAMBUDDY_API_KEY"),
		HAWebhookURL:     os.Getenv("HA_WEBHOOK_URL"),
		StateDir:         env("STATE_DIR", "/state"),
		ListenAddr:       env("LISTEN_ADDR", "127.0.0.1:8080"),
		SKUTagPrefix:     env("SKU_TAG_PREFIX", "sku:"),
	}
	var errs []error
	fail := func(name string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	if c.EtsyKeystring == "" {
		fail("ETSY_KEYSTRING", errors.New("required"))
	}
	if c.EtsySharedSecret == "" {
		fail("ETSY_SHARED_SECRET", errors.New("required"))
	}
	var err error
	c.PollInterval, err = time.ParseDuration(env("POLL_INTERVAL", "5m"))
	if err == nil && c.PollInterval < time.Minute {
		err = errors.New("must be at least 1m")
	}
	fail("POLL_INTERVAL", err)
	c.MaxQuantity, err = strconv.Atoi(env("MAX_QUANTITY", "20"))
	if err == nil && c.MaxQuantity < 1 {
		err = errors.New("must be at least 1")
	}
	fail("MAX_QUANTITY", err)
	c.ManualStart, err = strconv.ParseBool(env("QUEUE_MANUAL_START", "true"))
	fail("QUEUE_MANUAL_START", err)
	fail("LOG_LEVEL", c.LogLevel.UnmarshalText([]byte(env("LOG_LEVEL", "info"))))
	return c, errors.Join(errs...)
}
