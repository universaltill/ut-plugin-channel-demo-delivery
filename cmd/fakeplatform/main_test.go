//go:build !wasip1

package main

import (
	"reflect"
	"testing"
)

func TestParseFlagsMapsToConfig(t *testing.T) {
	cfg, err := parseFlags([]string{"--mode", "live", "--form", "plain", "--listen", "127.0.0.1:8443",
		"--control-listen", "[::1]:9000", "--callback", "http://127.0.0.1:1/h", "--callback-ca", "/x/ca.pem",
		"--handoff", "/tmp/h.json", "--stores", "a,b-2"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != "live" || cfg.Form != "plain" || cfg.Listen != "127.0.0.1:8443" || cfg.ControlListen != "[::1]:9000" ||
		cfg.Callback != "http://127.0.0.1:1/h" || cfg.CallbackCA != "/x/ca.pem" || cfg.Handoff != "/tmp/h.json" ||
		!reflect.DeepEqual(cfg.Stores, []string{"a", "b-2"}) {
		t.Fatalf("%+v", cfg)
	}
}

func TestParseFlagsDefaultsAndRefusals(t *testing.T) {
	cfg, err := parseFlags([]string{"--callback", "http://127.0.0.1:1/h", "--handoff", "/tmp/h.json"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != "sandbox" || cfg.Form != "prefixed" || cfg.Listen != "127.0.0.1:0" || cfg.ControlListen != "127.0.0.1:0" ||
		!reflect.DeepEqual(cfg.Stores, []string{"store-1", "store-2"}) {
		t.Fatalf("defaults %+v", cfg)
	}
	for _, args := range [][]string{{}, {"--callback", "http://127.0.0.1:1/h"}, {"--handoff", "/tmp/h.json"}, {"--bogus"}, {"extra"}} {
		if _, err := parseFlags(args); err == nil {
			t.Fatalf("%v must be refused", args)
		}
	}
}
