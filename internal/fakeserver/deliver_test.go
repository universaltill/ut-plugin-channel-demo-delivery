//go:build !wasip1

package fakeserver

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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
			d.stop()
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
	d.stop()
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
