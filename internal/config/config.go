// Package config reads settings from environment variables. Secrets (the
// admin token, the xpub) only ever come from the environment, never from
// code or files committed to the repository.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type TokenSpec struct {
	Symbol   string
	Contract string
}

type Config struct {
	DatabaseURL   string
	RPCURL        string
	Tokens        []TokenSpec
	Confirmations uint64
	ReorgWindow   uint64
	BatchSize     uint64
	PollInterval  time.Duration
	StartBlock    int64

	HTTPAddr      string
	PublicBaseURL string
	AdminToken    string
	HDXpub        string
	DefaultExpiry time.Duration
	MaxExpiry     time.Duration

	LogLevel string
}

// Load reads the environment. getenv is os.Getenv outside tests.
func Load(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	var errs []error
	str := func(k, def string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return def
	}
	uint64v := func(k string, def uint64) uint64 {
		s := str(k, "")
		if s == "" {
			return def
		}
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", k, err))
		}
		return n
	}
	dur := func(k string, def time.Duration) time.Duration {
		s := str(k, "")
		if s == "" {
			return def
		}
		d, err := time.ParseDuration(s)
		if err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("%s: want a positive duration like 30m", k))
		}
		return d
	}

	c := Config{
		DatabaseURL:   str("DATABASE_URL", ""),
		RPCURL:        str("RPC_URL", ""),
		Confirmations: uint64v("CONFIRMATIONS", 12),
		ReorgWindow:   uint64v("REORG_WINDOW", 64),
		BatchSize:     uint64v("BATCH_SIZE", 500),
		PollInterval:  dur("POLL_INTERVAL", 2*time.Second),
		HTTPAddr:      str("HTTP_ADDR", ":8080"),
		PublicBaseURL: strings.TrimRight(str("PUBLIC_BASE_URL", "http://localhost:8080"), "/"),
		AdminToken:    str("ADMIN_TOKEN", ""),
		HDXpub:        str("HD_XPUB", ""),
		DefaultExpiry: dur("DEFAULT_EXPIRY", 30*time.Minute),
		MaxExpiry:     dur("MAX_EXPIRY", 24*time.Hour),
		LogLevel:      str("LOG_LEVEL", "info"),
	}
	if s := str("START_BLOCK", "-1"); s != "" {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n < -1 {
			errs = append(errs, errors.New("START_BLOCK: want a block number, or -1 for the current head"))
		}
		c.StartBlock = n
	}
	for _, part := range strings.Split(str("TOKENS", ""), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		sym, addr, ok := strings.Cut(part, ":")
		if !ok || sym == "" || addr == "" {
			errs = append(errs, fmt.Errorf("TOKENS: %q is not SYMBOL:CONTRACT", part))
			continue
		}
		c.Tokens = append(c.Tokens, TokenSpec{Symbol: strings.ToUpper(sym), Contract: addr})
	}
	if c.ReorgWindow < c.Confirmations {
		errs = append(errs, errors.New("REORG_WINDOW must be at least CONFIRMATIONS"))
	}
	return c, errors.Join(errs...)
}

// Require reports missing settings that a command needs.
func (c Config) Require(names ...string) error {
	var missing []string
	for _, n := range names {
		var v string
		switch n {
		case "DATABASE_URL":
			v = c.DatabaseURL
		case "RPC_URL":
			v = c.RPCURL
		case "HD_XPUB":
			v = c.HDXpub
		case "ADMIN_TOKEN":
			v = c.AdminToken
			if v != "" && len(v) < 16 {
				return errors.New("ADMIN_TOKEN must be at least 16 characters")
			}
		case "TOKENS":
			if len(c.Tokens) > 0 {
				v = "ok"
			}
		}
		if v == "" {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required environment variables: %s (see .env.example)", strings.Join(missing, ", "))
	}
	return nil
}
