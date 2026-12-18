package config

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestDefaultsAndTokens(t *testing.T) {
	c, err := Load(env(map[string]string{
		"TOKENS": "usdt:0x1111111111111111111111111111111111111111, USDC:0x2222222222222222222222222222222222222222",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Confirmations != 12 || c.ReorgWindow != 64 || c.PollInterval != 2*time.Second || c.StartBlock != -1 {
		t.Fatalf("defaults: %+v", c)
	}
	if len(c.Tokens) != 2 || c.Tokens[0].Symbol != "USDT" || c.Tokens[1].Symbol != "USDC" {
		t.Fatalf("tokens: %+v", c.Tokens)
	}
}

func TestInvalid(t *testing.T) {
	_, err := Load(env(map[string]string{
		"CONFIRMATIONS": "100", "REORG_WINDOW": "10", "POLL_INTERVAL": "soon", "TOKENS": "USDT", "START_BLOCK": "-5",
	}))
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"REORG_WINDOW", "POLL_INTERVAL", "TOKENS", "START_BLOCK"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error misses %s: %v", want, err)
		}
	}
}

func TestRequire(t *testing.T) {
	c, _ := Load(env(map[string]string{"ADMIN_TOKEN": "short"}))
	if err := c.Require("ADMIN_TOKEN"); err == nil {
		t.Error("short admin token accepted")
	}
	if err := c.Require("DATABASE_URL", "HD_XPUB"); err == nil || !strings.Contains(err.Error(), "DATABASE_URL, HD_XPUB") {
		t.Errorf("err = %v", err)
	}
}
