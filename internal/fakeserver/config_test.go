//go:build !wasip1

package fakeserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func okConfig(t *testing.T) Config {
	t.Helper()
	return Config{
		Mode: "sandbox", Form: "prefixed",
		Listen: "127.0.0.1:0", ControlListen: "127.0.0.1:0",
		Callback: "http://127.0.0.1:9/hooks/x",
		Handoff:  filepath.Join(t.TempDir(), "handoff.json"),
		Stores:   []string{"store-1", "store-2"},
	}
}

func TestValidateAcceptsLoopbackConfig(t *testing.T) {
	c := okConfig(t)
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	c.Listen, c.ControlListen, c.Callback = "[::1]:0", "127.0.0.2:0", "https://[::1]:8443/h"
	if err := c.Validate(); err != nil {
		t.Fatalf("ipv6 loopback / 127.0.0.0/8 must be accepted: %v", err)
	}
}

func TestValidateRefusals(t *testing.T) {
	existing := filepath.Join(t.TempDir(), "there.json")
	if err := os.WriteFile(existing, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		mut  func(*Config)
		want string
	}{
		{"listen all v4", func(c *Config) { c.Listen = "0.0.0.0:0" }, "listen address must be a loopback IP literal"},
		{"listen all v6", func(c *Config) { c.Listen = "[::]:0" }, "listen address must be a loopback IP literal"},
		{"listen lan", func(c *Config) { c.Listen = "10.0.0.1:0" }, "listen address must be a loopback IP literal"},
		{"listen hostname", func(c *Config) { c.Listen = "localhost:0" }, "listen address must be a loopback IP literal"},
		{"listen no port", func(c *Config) { c.Listen = "127.0.0.1" }, "listen address must be a loopback IP literal"},
		{"control all", func(c *Config) { c.ControlListen = "0.0.0.0:0" }, "control-listen address must be a loopback IP literal"},
		{"control hostname", func(c *Config) { c.ControlListen = "localhost:0" }, "control-listen address must be a loopback IP literal"},
		{"callback lan", func(c *Config) { c.Callback = "http://10.0.0.1/h" }, "callback"},
		{"callback hostname", func(c *Config) { c.Callback = "http://localhost:80/h" }, "callback"},
		{"callback scheme", func(c *Config) { c.Callback = "ftp://127.0.0.1/h" }, "callback"},
		{"callback userinfo", func(c *Config) { c.Callback = "http://u:p@127.0.0.1/h" }, "callback"},
		{"callback empty", func(c *Config) { c.Callback = "" }, "callback"},
		{"handoff relative", func(c *Config) { c.Handoff = "handoff.json" }, "handoff"},
		{"handoff empty", func(c *Config) { c.Handoff = "" }, "handoff"},
		{"handoff exists", func(c *Config) { c.Handoff = existing }, "handoff"},
		{"mode", func(c *Config) { c.Mode = "prod" }, "mode"},
		{"form", func(c *Config) { c.Form = "md5" }, "form"},
		{"store id", func(c *Config) { c.Stores = []string{"bad id"} }, "store"},
		{"store dup", func(c *Config) { c.Stores = []string{"a", "a"} }, "store"},
		{"no stores", func(c *Config) { c.Stores = nil }, "store"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := okConfig(t)
			tc.mut(&c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
	if b, _ := os.ReadFile(existing); string(b) != "keep" {
		t.Fatal("an existing handoff file must be left untouched")
	}
}
