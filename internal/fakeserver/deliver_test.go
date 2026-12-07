//go:build !wasip1

package fakeserver

import (
	"context"
	"encoding/pem"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/universaltill/ut-plugin-channel-demo-delivery/internal/fakeplatform"
)

type hit struct {
	h    http.Header
	body []byte
}

func receiver(t *testing.T, code int) (*httptest.Server, chan hit) {
	t.Helper()
	ch := make(chan hit, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		ch <- hit{r.Header.Clone(), b}
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	return srv, ch
}

func newPlatform(t *testing.T, form fakeplatform.Form, sink func(fakeplatform.Delivery)) *fakeplatform.Server {
	t.Helper()
	s, err := fakeplatform.New(fakeplatform.Options{Form: form, Webhooks: sink})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestDelivererPostsSignedInOrder(t *testing.T) {
	for _, form := range []fakeplatform.Form{fakeplatform.FormPrefixed, fakeplatform.FormPlain} {
		t.Run(form.String(), func(t *testing.T) {
			rcv, ch := receiver(t, 200)
			d := newDeliverer(rcv.URL+"/hooks/x", http.DefaultClient, 8)
			plat := newPlatform(t, form, d.enqueue)
			d.start()
			a := plat.NewOrder(fakeplatform.OrderSpec{})
			b := plat.NewOrder(fakeplatform.OrderSpec{})
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var got []hit
			for len(got) < 2 {
				select {
				case h := <-ch:
					got = append(got, h)
				case <-ctx.Done():
					t.Fatal("callback not reached")
				}
			}
			for i, h := range got {
				if !fakeplatform.Verify(form, plat.WebhookSecret(), h.h, h.body) {
					t.Fatalf("delivery %d: signature must verify with the run's secret", i)
				}
				if h.h.Get(fakeplatform.SequenceHeader) == "" {
					t.Fatal("sequence header missing")
				}
			}
			d.stop(time.Minute)
			log := d.log()
			if len(log) != 2 || log[0].OrderID != a || log[1].OrderID != b || log[0].Seq != 1 || log[1].Seq != 2 ||
				log[0].Status != 200 || log[0].Error != "" || log[0].Event != fakeplatform.EventOrderPlaced || log[0].EventID == "" {
				t.Fatalf("log %+v", log)
			}
		})
	}
}

func TestDelivererRecordsFailuresWithoutBodyOrSignature(t *testing.T) {
	rcv, ch := receiver(t, 500)
	d := newDeliverer(rcv.URL, http.DefaultClient, 8)
	plat := newPlatform(t, fakeplatform.FormPrefixed, d.enqueue)
	d.start()
	plat.NewOrder(fakeplatform.OrderSpec{WithNote: true, Note: "allergy: peanuts"})
	<-ch
	rcv.Close() // the next one cannot connect
	plat.NewOrder(fakeplatform.OrderSpec{})
	d.stop(time.Minute)
	log := d.log()
	if len(log) != 2 || log[0].Status != 500 || log[0].Error != "callback_status" || log[1].Status != 0 || log[1].Error != "callback_unreachable" {
		t.Fatalf("log %+v", log)
	}
	// DeliveryRecord has no field that could carry a body, note or signature.
	if b := mustJSON(t, log); bytesContains(b, "peanuts") || bytesContains(b, "sha") || bytesContains(b, "Signature") {
		t.Fatalf("log leaks content: %s", b)
	}
}

func TestDelivererQueueFullIsRecordedAndNeverBlocks(t *testing.T) {
	d := newDeliverer("http://127.0.0.1:9/", http.DefaultClient, 1) // worker not started
	plat := newPlatform(t, fakeplatform.FormPrefixed, d.enqueue)
	plat.NewOrder(fakeplatform.OrderSpec{})
	plat.NewOrder(fakeplatform.OrderSpec{}) // would block if enqueue blocked
	log := d.log()
	if len(log) != 1 || log[0].Error != "queue_full" || log[0].Seq != 2 {
		t.Fatalf("log %+v", log)
	}
}

// A hung callback must not hold shutdown for queue x callbackTimeout: stop
// gives the queue the grace, then aborts the in-flight post and fails the rest
// fast, each recorded as "shutdown".
func TestDelivererStopIsBoundedByGrace(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 8)
	rcv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(rcv.Close)
	t.Cleanup(func() { close(release) }) // runs before rcv.Close (LIFO)
	c, err := callbackClient("")
	if err != nil {
		t.Fatal(err)
	}
	d := newDeliverer(rcv.URL, c, 8)
	plat := newPlatform(t, fakeplatform.FormPrefixed, d.enqueue)
	d.start()
	for range 3 {
		plat.NewOrder(fakeplatform.OrderSpec{})
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("callback never reached")
	}
	stopped := make(chan struct{})
	go func() { d.stop(50 * time.Millisecond); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second): // well under one callbackTimeout
		t.Fatal("stop must return within the grace, not wait for a hung callback")
	}
	log := d.log()
	if len(log) != 3 {
		t.Fatalf("log %+v", log)
	}
	for _, r := range log {
		if r.Error != "shutdown" || r.Status != 0 {
			t.Fatalf("an aborted delivery is recorded as shutdown: %+v", log)
		}
	}
}

// --callback-ca: an https loopback callback is trusted only through the given
// PEM file; without it the post fails, and a missing or empty file refuses.
func TestCallbackClientTrustsCallbackCA(t *testing.T) {
	ch := make(chan struct{}, 1)
	rcv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { ch <- struct{}{} }))
	rcv.Config.ErrorLog = log.New(io.Discard, "", 0) // the untrusted case's handshake error is expected
	rcv.StartTLS()
	t.Cleanup(rcv.Close)
	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rcv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	body := fakeplatform.Delivery{Header: http.Header{}, Body: []byte(`{}`)}

	trusted, err := callbackClient(caFile)
	if err != nil {
		t.Fatal(err)
	}
	if status, code := newDeliverer(rcv.URL, trusted, 1).post(context.Background(), body); status != 200 || code != "" {
		t.Fatalf("trusted https callback -> %d %q", status, code)
	}
	<-ch

	untrusted, err := callbackClient("")
	if err != nil {
		t.Fatal(err)
	}
	if status, code := newDeliverer(rcv.URL, untrusted, 1).post(context.Background(), body); status != 0 || code != "callback_unreachable" {
		t.Fatalf("untrusted https callback -> %d %q", status, code)
	}
	select {
	case <-ch:
		t.Fatal("an untrusted callback must not receive the webhook")
	default:
	}

	empty := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(empty, []byte("no certificate here"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{filepath.Join(dir, "missing.pem"), empty} {
		if _, err := callbackClient(f); err == nil {
			t.Fatalf("%s must be refused", filepath.Base(f))
		}
	}
}
