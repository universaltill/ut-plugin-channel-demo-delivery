//go:build !wasip1

// Command fakeplatform runs the invented delivery platform as a process for an
// end-to-end harness (ut-docs#6993). It is test tooling: it is not part of the
// plugin module and never enters the package. See README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/universaltill/ut-plugin-channel-demo-delivery/internal/fakeserver"
)

func parseFlags(args []string) (fakeserver.Config, error) {
	var c fakeserver.Config
	var stores string
	fs := flag.NewFlagSet("fakeplatform", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&c.Mode, "mode", "sandbox", "sandbox or live")
	fs.StringVar(&c.Form, "form", "prefixed", "webhook signature form: prefixed or plain")
	fs.StringVar(&c.Listen, "listen", "127.0.0.1:0", "API and auth host (TLS), a loopback IP literal with a port")
	fs.StringVar(&c.ControlListen, "control-listen", "127.0.0.1:0", "control API (plain HTTP), a loopback IP literal with a port")
	fs.StringVar(&c.Callback, "callback", "", "webhook callback URL on a loopback IP literal (required)")
	fs.StringVar(&c.CallbackCA, "callback-ca", "", "PEM file to trust for an https callback")
	fs.StringVar(&c.Handoff, "handoff", "", "absolute path of the 0600 secrets file, must not exist (required)")
	fs.StringVar(&stores, "stores", "store-1,store-2", "comma-separated store ids")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if fs.NArg() != 0 {
		return c, errors.New("unexpected arguments")
	}
	if c.Callback == "" || c.Handoff == "" {
		return c, errors.New("--callback and --handoff are required")
	}
	c.Stores = strings.Split(stores, ",")
	return c, nil
}

func main() {
	cfg, err := parseFlags(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakeplatform:", err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := fakeserver.Run(ctx, cfg, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "fakeplatform:", err)
		os.Exit(1)
	}
}
