//go:build !wasip1

// Package fakeserver runs internal/fakeplatform as a standalone process for an
// end-to-end harness (ut-docs#6993): TLS for the platform's two hosts on a
// loopback port, a bearer-guarded loopback control API for every Decision 12
// trigger, signed webhooks posted to a loopback callback, and the per-run
// secrets handed over in one 0600 file. Test tooling only; nothing here is
// linked into the plugin module.
package fakeserver

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// Config is one fake-platform run.
type Config struct {
	Mode          string // sandbox | live
	Form          string // prefixed | plain
	Listen        string // API + auth host, TLS, loopback IP literal
	ControlListen string // control API, plain HTTP, loopback IP literal
	Callback      string // http(s)://<loopback IP literal>[:port]/path
	CallbackCA    string // optional PEM file to trust for an https callback
	Handoff       string // absolute path, must not exist
	Stores        []string

	// Now is the base clock (nil = time.Now); tests inject one.
	Now func() time.Time
	// Ready, when set, receives the handoff once the servers are serving.
	Ready chan<- Handoff
}

var idRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// loopbackAddr requires "<loopback IP literal>:<port>" (no hostname, so no
// resolver and no wildcard bind).
func loopbackAddr(a string) bool {
	host, port, err := net.SplitHostPort(a)
	if err != nil || port == "" {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

// Validate checks every rule that needs no I/O besides a stat of the handoff.
func (c *Config) Validate() error {
	if c.Mode != "sandbox" && c.Mode != "live" {
		return errors.New("mode must be sandbox or live")
	}
	if c.Form != "prefixed" && c.Form != "plain" {
		return errors.New("form must be prefixed or plain")
	}
	if !loopbackAddr(c.Listen) {
		return errors.New("listen address must be a loopback IP literal with a port")
	}
	if !loopbackAddr(c.ControlListen) {
		return errors.New("control-listen address must be a loopback IP literal with a port")
	}
	u, err := url.Parse(c.Callback)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Host == "" {
		return errors.New("callback must be an http(s) URL without userinfo")
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err != nil || !ip.IsLoopback() {
		return errors.New("callback host must be a loopback IP literal")
	}
	if !filepath.IsAbs(c.Handoff) {
		return errors.New("handoff path must be absolute")
	}
	if _, err := os.Lstat(c.Handoff); err == nil {
		return errors.New("handoff path already exists")
	}
	if len(c.Stores) == 0 {
		return errors.New("at least one store is required")
	}
	seen := map[string]bool{}
	for _, s := range c.Stores {
		if !idRe.MatchString(s) || seen[s] {
			return fmt.Errorf("store id %q is invalid or repeated", s)
		}
		seen[s] = true
	}
	return nil
}
