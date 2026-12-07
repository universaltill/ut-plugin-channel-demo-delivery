//go:build !wasip1

package fakeserver

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/universaltill/ut-plugin-channel-demo-delivery/internal/fakeplatform"
)

// Handoff is the one place the per-run secrets leave the process: a 0600 JSON
// file at a path the harness chose, removed on exit. Never stdout or stderr.
type Handoff struct {
	APIAddr       string   `json:"api_addr"`
	ControlAddr   string   `json:"control_addr"`
	Mode          string   `json:"mode"`
	Form          string   `json:"form"`
	APIHost       string   `json:"api_host"`
	AuthHost      string   `json:"auth_host"`
	CAPEM         string   `json:"ca_pem"`
	ClientID      string   `json:"client_id"`
	ClientSecret  string   `json:"client_secret"`
	WebhookSecret string   `json:"webhook_secret"`
	ControlToken  string   `json:"control_token"`
	Stores        []string `json:"stores"`
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

const (
	queueSize       = 256
	callbackTimeout = 10 * time.Second
)

// shutdownGrace bounds each of: server shutdown, delivery drain (a var so a
// test can shorten it).
var shutdownGrace = 5 * time.Second

// callbackClient never uses a proxy and never follows a redirect, so the
// binary cannot be turned into an outbound request tool.
func callbackClient(caFile string) (*http.Client, error) {
	tr := &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, errors.New("callback-ca is not readable")
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("callback-ca holds no certificate")
		}
		tr.TLSClientConfig.RootCAs = pool
	}
	return &http.Client{Timeout: callbackTimeout, Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

func randHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func writeHandoff(path string, h Handoff) error {
	b, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(append(b, '\n')); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}

// Run serves one fake platform until ctx ends. It returns nil on a clean
// shutdown and always removes the handoff file it wrote.
func Run(ctx context.Context, cfg Config, stdout, stderr io.Writer) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	logw := &lockedWriter{w: stderr}
	logf := func(format string, args ...any) { fmt.Fprintf(logw, format+"\n", args...) }

	client, err := callbackClient(cfg.CallbackCA)
	if err != nil {
		return err
	}
	apiLn, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return errors.New("cannot listen on the API address")
	}
	ctlLn, err := net.Listen("tcp", cfg.ControlListen)
	if err != nil {
		_ = apiLn.Close()
		return errors.New("cannot listen on the control address")
	}

	clk := newOffsetClock(cfg.Now)
	del := newDeliverer(cfg.Callback, client, queueSize)
	del.logf = logf
	plat, err := fakeplatform.New(fakeplatform.Options{Now: clk.Now, Sandbox: cfg.Mode == "sandbox",
		Form:     map[string]fakeplatform.Form{"prefixed": fakeplatform.FormPrefixed, "plain": fakeplatform.FormPlain}[cfg.Form],
		Webhooks: del.enqueue, Stores: cfg.Stores})
	if err != nil {
		_ = apiLn.Close()
		_ = ctlLn.Close()
		return err
	}
	apiHost, authHost := plat.Hosts()
	// Wall clock, not clk: TLS clients check validity against their own
	// clock, whatever base time a harness injects for the platform.
	cert, caPEM, err := selfSigned([]string{apiHost, authHost}, time.Now())
	if err != nil {
		_ = apiLn.Close()
		_ = ctlLn.Close()
		return err
	}
	token, err := randHex(32)
	if err != nil {
		_ = apiLn.Close()
		_ = ctlLn.Close()
		return err
	}
	id, secret := plat.ClientCredentials()
	h := Handoff{APIAddr: apiLn.Addr().String(), ControlAddr: ctlLn.Addr().String(), Mode: cfg.Mode, Form: cfg.Form,
		APIHost: apiHost, AuthHost: authHost, CAPEM: string(caPEM), ClientID: id, ClientSecret: secret,
		WebhookSecret: string(plat.WebhookSecret()), ControlToken: token, Stores: cfg.Stores}
	if err := writeHandoff(cfg.Handoff, h); err != nil {
		_ = apiLn.Close()
		_ = ctlLn.Close()
		return errors.New("cannot write the handoff file")
	}
	defer os.Remove(cfg.Handoff)

	control := newControl(plat, clk, token, del.log)
	control.defaultStore = cfg.Stores[0]
	// Only the two hosts have a certificate; any other SNI fails the handshake.
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(hi *tls.ClientHelloInfo) (*tls.Certificate, error) {
		if hi.ServerName == apiHost || hi.ServerName == authHost {
			return &cert, nil
		}
		return nil, errors.New("no certificate for this name")
	}}
	// The servers' own error lines (bad handshakes, recovered panics) go
	// through the run's stderr writer, never the process-wide default logger.
	errLog := log.New(logw, "", 0)
	apiSrv := &http.Server{Handler: plat, ReadHeaderTimeout: 10 * time.Second, ErrorLog: errLog}
	ctlSrv := &http.Server{Handler: control, ReadHeaderTimeout: 10 * time.Second, ErrorLog: errLog}

	del.start()
	errc := make(chan error, 2)
	go func() { errc <- apiSrv.Serve(tls.NewListener(apiLn, tlsCfg)) }()
	go func() { errc <- ctlSrv.Serve(ctlLn) }()

	line, _ := json.Marshal(map[string]any{"ready": true, "api_addr": h.APIAddr, "control_addr": h.ControlAddr, "handoff": cfg.Handoff})
	_, _ = fmt.Fprintf(stdout, "%s\n", line)
	logf("ready mode=%s form=%s", cfg.Mode, cfg.Form)
	if cfg.Ready != nil {
		select {
		case cfg.Ready <- h:
		case <-ctx.Done():
		}
	}

	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-errc:
	}
	sctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	// Shutdown leaves whatever is still open at the deadline (e.g. a
	// handshaken connection that never sent a request); close it, so no
	// connection or serving goroutine outlives Run.
	for _, s := range []*http.Server{apiSrv, ctlSrv} {
		if s.Shutdown(sctx) != nil {
			_ = s.Close()
		}
	}
	del.stop(shutdownGrace)
	logf("shutdown")
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return errors.New("serve failed")
	}
	return nil
}
