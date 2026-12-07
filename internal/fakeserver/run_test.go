//go:build !wasip1

package fakeserver

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/universaltill/ut-plugin-channel-demo-delivery/internal/fakeplatform"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

type running struct {
	t         *testing.T
	cfg       Config
	h         Handoff
	out, errb *syncBuf
	cancel    context.CancelFunc
	done      chan error
	hits      chan hit
}

// startRun starts Run on loopback with a recording callback and waits for Ready.
func startRun(t *testing.T, form string) *running {
	t.Helper()
	return startRunWith(t, form, nil)
}

// startRunWith is startRun with a hook to adjust the Config before Run.
func startRunWith(t *testing.T, form string, adjust func(*Config)) *running {
	t.Helper()
	rcv, ch := receiver(t, 200)
	r := &running{t: t, out: &syncBuf{}, errb: &syncBuf{}, done: make(chan error, 1), hits: ch}
	ready := make(chan Handoff, 1)
	r.cfg = Config{Mode: "sandbox", Form: form, Listen: "127.0.0.1:0", ControlListen: "127.0.0.1:0",
		Callback: rcv.URL + "/hooks/channel/demo/app/sandbox", Handoff: filepath.Join(t.TempDir(), "handoff.json"),
		Stores: []string{"store-1", "store-2"}, Ready: ready}
	if adjust != nil {
		adjust(&r.cfg)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	t.Cleanup(cancel)
	go func() { r.done <- Run(ctx, r.cfg, r.out, r.errb) }()
	select {
	case r.h = <-ready:
	case err := <-r.done:
		t.Fatalf("Run returned early: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("Run never became ready")
	}
	return r
}

func (r *running) stop() {
	r.t.Helper()
	r.cancel()
	select {
	case err := <-r.done:
		if err != nil {
			r.t.Fatalf("Run on shutdown: %v", err)
		}
	case <-time.After(20 * time.Second):
		r.t.Fatal("Run did not return after cancel")
	}
}

func (r *running) tlsClient() *http.Client {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(r.h.CAPEM)) {
		r.t.Fatal("ca_pem")
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		Proxy:           nil,
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, r.h.APIAddr)
		},
	}}
}

func (r *running) control(method, path, body, token string) (int, envelope) {
	r.t.Helper()
	req, _ := http.NewRequest(method, "http://"+r.h.ControlAddr+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer resp.Body.Close()
	var env envelope
	b, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(b, &env); err != nil {
		r.t.Fatalf("%s: %q", path, b)
	}
	return resp.StatusCode, env
}

func TestRunHandoffTLSAndWebhook(t *testing.T) {
	for _, form := range []string{"prefixed", "plain"} {
		t.Run(form, func(t *testing.T) {
			r := startRun(t, form)
			// Handoff: 0600, the documented fields, values that match the running server.
			st, err := os.Stat(r.cfg.Handoff)
			if err != nil || st.Mode().Perm() != 0o600 {
				t.Fatalf("handoff mode %v %v", st, err)
			}
			raw, _ := os.ReadFile(r.cfg.Handoff)
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			for _, k := range []string{"api_addr", "control_addr", "mode", "form", "api_host", "auth_host", "ca_pem",
				"client_id", "client_secret", "webhook_secret", "control_token", "stores"} {
				if _, ok := m[k]; !ok {
					t.Fatalf("handoff lacks %q", k)
				}
			}
			var onDisk Handoff
			_ = json.Unmarshal(raw, &onDisk)
			if onDisk.APIAddr != r.h.APIAddr || onDisk.WebhookSecret != r.h.WebhookSecret || onDisk.Mode != "sandbox" || onDisk.Form != form ||
				onDisk.APIHost != "api.sandbox.demo-delivery.example" || onDisk.AuthHost != "auth.sandbox.demo-delivery.example" ||
				len(onDisk.WebhookSecret) != 64 || len(onDisk.Stores) != 2 {
				t.Fatalf("handoff %+v", onDisk)
			}
			// Stdout: exactly one ready line.
			lines := strings.Split(strings.TrimSpace(r.out.String()), "\n")
			var ready struct {
				Ready bool `json:"ready"`
			}
			if len(lines) != 1 || json.Unmarshal([]byte(lines[0]), &ready) != nil || !ready.Ready ||
				!strings.Contains(lines[0], `"api_addr":"`+r.h.APIAddr+`"`) || !strings.Contains(lines[0], `"control_addr":"`+r.h.ControlAddr+`"`) ||
				!strings.Contains(lines[0], `"handoff":`) {
				t.Fatalf("stdout %q", r.out.String())
			}

			// TLS: token from the auth host, store read on the api host.
			c := r.tlsClient()
			resp, err := c.PostForm("https://"+onDisk.AuthHost+"/oauth2/token", url.Values{
				"grant_type": {"client_credentials"}, "client_id": {onDisk.ClientID}, "client_secret": {onDisk.ClientSecret}})
			if err != nil {
				t.Fatal(err)
			}
			var tok struct {
				AccessToken string `json:"access_token"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&tok)
			resp.Body.Close()
			if resp.StatusCode != 200 || tok.AccessToken == "" {
				t.Fatalf("token -> %d", resp.StatusCode)
			}
			req, _ := http.NewRequest("GET", "https://"+onDisk.APIHost+"/v1/stores/store-1", nil)
			req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
			if resp, err = c.Do(req); err != nil || resp.StatusCode != 200 {
				t.Fatalf("store read: %v %v", resp, err)
			}
			resp.Body.Close()
			// Unknown Host on a valid name -> 404; any other SNI fails the handshake.
			req, _ = http.NewRequest("GET", "https://"+onDisk.APIHost+"/v1/stores/store-1", nil)
			req.Host = "elsewhere.example"
			if resp, err = c.Do(req); err != nil || resp.StatusCode != 404 {
				t.Fatalf("unknown host: %v %v", resp, err)
			}
			resp.Body.Close()
			if resp, err = c.Get("https://evil.example/"); err == nil {
				resp.Body.Close()
				t.Fatal("another SNI must fail the handshake")
			}
			// The server itself refuses: even a client that skips verification
			// gets no certificate for another name.
			sniConn, err := tls.Dial("tcp", r.h.APIAddr, &tls.Config{ServerName: "evil.example", InsecureSkipVerify: true})
			if err == nil {
				sniConn.Close()
				t.Fatal("the server must not present a certificate for another SNI")
			}

			// Control: auth, trigger, signed webhook at the callback, delivery log.
			if code, _ := r.control("POST", "/v1/triggers/new_order", `{}`, ""); code != 401 {
				t.Fatalf("no token -> %d", code)
			}
			if code, _ := r.control("POST", "/v1/triggers/new_order", `{}`, "wrong"); code != 401 {
				t.Fatalf("wrong token -> %d", code)
			}
			code, env := r.control("POST", "/v1/triggers/new_order", `{}`, onDisk.ControlToken)
			var o struct {
				OrderID string `json:"order_id"`
			}
			if code != 200 || json.Unmarshal(env.Data, &o) != nil || o.OrderID == "" {
				t.Fatalf("new_order -> %d %s", code, env.Data)
			}
			var h hit
			select {
			case h = <-r.hits:
			case <-time.After(20 * time.Second):
				t.Fatal("callback not reached")
			}
			f := fakeplatform.FormPrefixed
			if form == "plain" {
				f = fakeplatform.FormPlain
			}
			if !fakeplatform.Verify(f, []byte(onDisk.WebhookSecret), h.h, h.body) || h.h.Get(fakeplatform.SequenceHeader) == "" {
				t.Fatal("webhook must verify with the handoff secret")
			}
			if ev := eventOf(h.body); ev.Event != fakeplatform.EventOrderPlaced || ev.OrderID != o.OrderID {
				t.Fatalf("event %+v", ev)
			}
			deadline := time.Now().Add(20 * time.Second)
			var recs []DeliveryRecord
			for len(recs) == 0 && time.Now().Before(deadline) {
				_, env = r.control("GET", "/v1/deliveries", "", onDisk.ControlToken)
				_ = json.Unmarshal(env.Data, &recs)
				runtime.Gosched()
			}
			if len(recs) != 1 || recs[0].Status != 200 || recs[0].OrderID != o.OrderID {
				t.Fatalf("deliveries %+v", recs)
			}

			// Shutdown: Run returns nil, handoff removed, listeners closed, no secret printed.
			// Drop the client's spare pre-dialled connections first, so shutdown
			// does not spend its grace on them (TestRunClosesConnectionsLeftAfterGrace
			// covers that path).
			c.CloseIdleConnections()
			http.DefaultClient.CloseIdleConnections()
			r.stop()
			if _, err := os.Stat(r.cfg.Handoff); !os.IsNotExist(err) {
				t.Fatal("the handoff file must be removed on exit")
			}
			for _, a := range []string{r.h.APIAddr, r.h.ControlAddr} {
				if conn, err := net.DialTimeout("tcp", a, time.Second); err == nil {
					conn.Close()
					t.Fatalf("%s still listening", a)
				}
			}
			// The servers' own error lines (here: the refused SNI handshake) go
			// through Run's stderr writer, so the secret scan below sees them.
			if !strings.Contains(r.errb.String(), "TLS handshake error") {
				t.Fatalf("server error lines must go to Run's stderr writer, got %q", r.errb.String())
			}
			all := r.out.String() + r.errb.String()
			for _, secret := range []string{onDisk.ClientSecret, onDisk.WebhookSecret, onDisk.ControlToken, tok.AccessToken, onDisk.ClientID} {
				if strings.Contains(all, secret) {
					t.Fatalf("a secret leaked to stdout/stderr: %q", secret[:6])
				}
			}
		})
	}
}

func TestRunRefusesBadConfigBeforeBindingOrWriting(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{Mode: "sandbox", Form: "prefixed", Listen: "0.0.0.0:0", ControlListen: "127.0.0.1:0",
		Callback: "http://127.0.0.1:9/h", Handoff: filepath.Join(dir, "h.json"), Stores: []string{"store-1"}}
	err := Run(context.Background(), cfg, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "listen address must be a loopback IP literal") {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Stat(cfg.Handoff); !os.IsNotExist(err) {
		t.Fatal("no handoff file may be written for a refused config")
	}
	// An existing handoff is refused and left untouched.
	cfg.Listen = "127.0.0.1:0"
	if err := os.WriteFile(cfg.Handoff, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), cfg, io.Discard, io.Discard); err == nil {
		t.Fatal("existing handoff must refuse")
	}
	if b, _ := os.ReadFile(cfg.Handoff); string(b) != "keep" {
		t.Fatal("existing handoff was touched")
	}
}

func TestRunFailureAfterBindRemovesHandoffAndFreesPorts(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	cfg := Config{Mode: "live", Form: "plain", Listen: "127.0.0.1:0", ControlListen: busy.Addr().String(),
		Callback: "http://127.0.0.1:9/h", Handoff: filepath.Join(t.TempDir(), "h.json"), Stores: []string{"store-1"}}
	if err := Run(context.Background(), cfg, io.Discard, io.Discard); err == nil {
		t.Fatal("a port in use must fail the start")
	}
	if _, err := os.Stat(cfg.Handoff); !os.IsNotExist(err) {
		t.Fatal("no handoff file after a failed start")
	}
}

// O_EXCL, not only Validate's stat: a file planted between the check and the
// write is refused and left as it was.
func TestWriteHandoffNeverOverwrites(t *testing.T) {
	p := filepath.Join(t.TempDir(), "h.json")
	if err := os.WriteFile(p, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeHandoff(p, Handoff{ControlToken: "x"}); err == nil {
		t.Fatal("an existing file must be refused")
	}
	if b, _ := os.ReadFile(p); string(b) != "keep" {
		t.Fatalf("existing file changed: %q", b)
	}
}

// The callback client never follows a redirect off the loopback callback.
func TestCallbackClientDoesNotFollowRedirects(t *testing.T) {
	other, otherHits := receiver(t, 200)
	redir := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusFound))
	t.Cleanup(redir.Close)
	c, err := callbackClient("")
	if err != nil {
		t.Fatal(err)
	}
	if status, code := newDeliverer(redir.URL, c, 1).post(context.Background(), fakeplatform.Delivery{Header: http.Header{}, Body: []byte(`{}`)}); status != http.StatusFound || code != "callback_status" {
		t.Fatalf("redirect -> %d %q", status, code)
	}
	select {
	case <-otherHits:
		t.Fatal("the redirect target must not be reached")
	default:
	}
}

// TLS validity is checked against the client's wall clock, so the certificate
// must not follow an injected platform clock: a harness that injects a base
// time far from now must still complete the handshake.
func TestRunCertificateUsesWallClock(t *testing.T) {
	past := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	r := startRunWith(t, "prefixed", func(c *Config) { c.Now = func() time.Time { return past } })
	defer r.stop()
	resp, err := r.tlsClient().PostForm("https://"+r.h.AuthHost+"/oauth2/token", url.Values{
		"grant_type": {"client_credentials"}, "client_id": {r.h.ClientID}, "client_secret": {r.h.ClientSecret}})
	if err != nil {
		t.Fatalf("handshake with an injected base clock: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("token -> %d", resp.StatusCode)
	}
}

// A client that finished the TLS handshake but never sent a request keeps its
// connection in StateNew, which Shutdown leaves alone for 5 s. Once the grace
// is spent Run must close what is left, not return with the connection (and
// its serving goroutine) still alive.
func TestRunClosesConnectionsLeftAfterGrace(t *testing.T) {
	old := shutdownGrace
	shutdownGrace = 100 * time.Millisecond
	t.Cleanup(func() { shutdownGrace = old })
	r := startRun(t, "prefixed")
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(r.h.CAPEM))
	conn, err := tls.Dial("tcp", r.h.APIAddr, &tls.Config{ServerName: r.h.APIHost, RootCAs: pool, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	r.stop()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the server must close a connection left after the grace, read: %v", err)
	}
}
