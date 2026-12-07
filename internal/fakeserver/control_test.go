//go:build !wasip1

package fakeserver

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/universaltill/ut-plugin-channel-demo-delivery/internal/fakeplatform"
)

const testToken = "control-token-for-this-test-only"

type ctlRig struct {
	t    *testing.T
	srv  *fakeplatform.Server
	clk  *offsetClock
	h    http.Handler
	mu   sync.Mutex
	got  []fakeplatform.Delivery
	logs []DeliveryRecord
}

func newCtlRig(t *testing.T) *ctlRig {
	t.Helper()
	r := &ctlRig{t: t}
	now := time.Now()
	r.clk = newOffsetClock(func() time.Time { return now })
	srv, err := fakeplatform.New(fakeplatform.Options{Now: r.clk.Now, Sandbox: true, Webhooks: func(d fakeplatform.Delivery) {
		r.mu.Lock()
		r.got = append(r.got, d)
		r.mu.Unlock()
	}})
	if err != nil {
		t.Fatal(err)
	}
	r.srv = srv
	r.h = newControl(srv, r.clk, testToken, func() []DeliveryRecord { return r.logs })
	return r
}

func (r *ctlRig) events() []fakeplatform.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []fakeplatform.Event
	for _, d := range r.got {
		var e fakeplatform.Event
		_ = json.Unmarshal(d.Body, &e)
		out = append(out, e)
	}
	return out
}

type envelope struct {
	Data  json.RawMessage `json:"data"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (r *ctlRig) do(method, path, body, token string) (int, envelope) {
	r.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, req)
	var env envelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		r.t.Fatalf("%s %s: not a JSON envelope: %q", method, path, w.Body.String())
	}
	return w.Code, env
}

func (r *ctlRig) trig(name, body string) (int, envelope) {
	r.t.Helper()
	return r.do("POST", "/v1/triggers/"+name, body, testToken)
}

func (r *ctlRig) mustOK(name, body string) json.RawMessage {
	r.t.Helper()
	code, env := r.trig(name, body)
	if code != 200 || env.Error != nil {
		r.t.Fatalf("%s %s -> %d %+v", name, body, code, env.Error)
	}
	return env.Data
}

func (r *ctlRig) newOrder() string {
	r.t.Helper()
	var d struct {
		OrderID string `json:"order_id"`
	}
	if err := json.Unmarshal(r.mustOK("new_order", `{}`), &d); err != nil || d.OrderID == "" {
		r.t.Fatalf("new_order: %v %q", err, d.OrderID)
	}
	return d.OrderID
}

// api calls the platform's own API as the host would.
func (r *ctlRig) api(method, path, body string) *httptest.ResponseRecorder {
	r.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = "api.sandbox.demo-delivery.example"
	req.Header.Set("Authorization", "Bearer "+r.srv.MintToken())
	w := httptest.NewRecorder()
	r.srv.ServeHTTP(w, req)
	return w
}

func (r *ctlRig) accept(id string) int {
	r.t.Helper()
	return r.api("POST", "/v1/stores/store-1/orders/"+id+"/status",
		`{"action":"accept","prep_minutes":15,"occurred_at":"`+r.clk.Now().Format(time.RFC3339)+`"}`).Code
}

func TestControlRequiresBearerToken(t *testing.T) {
	r := newCtlRig(t)
	for _, tok := range []string{"", "wrong", testToken + "x", testToken[:5]} {
		for _, p := range []string{"/v1/triggers/new_order", "/v1/clock/advance", "/v1/deliveries", "/v1/orders/x", "/v1/stores/store-1"} {
			m := "POST"
			if strings.HasPrefix(p, "/v1/deliveries") || strings.HasPrefix(p, "/v1/orders") || strings.HasPrefix(p, "/v1/stores") {
				m = "GET"
			}
			if code, env := r.do(m, p, `{}`, tok); code != 401 || env.Error == nil || env.Error.Code != "unauthorized" {
				t.Fatalf("%s %s token %q -> %d, want 401", m, p, tok, code)
			}
		}
	}
	if len(r.events()) != 0 {
		t.Fatal("an unauthorised call must not fire anything")
	}
	req := httptest.NewRequest("POST", "/v1/triggers/new_order", strings.NewReader(`{}`))
	req.Header.Set("Authorization", testToken) // no Bearer scheme
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatalf("scheme-less token -> %d", w.Code)
	}
}

func TestControlErrorShapes(t *testing.T) {
	r := newCtlRig(t)
	if code, env := r.trig("nope", `{}`); code != 404 || env.Error.Code != "unknown_trigger" {
		t.Fatalf("unknown trigger -> %d %+v", code, env.Error)
	}
	if code, _ := r.do("GET", "/v1/triggers/new_order", "", testToken); code != 405 {
		t.Fatalf("GET trigger -> %d", code)
	}
	if code, _ := r.do("GET", "/v1/clock/advance", "", testToken); code != 405 {
		t.Fatalf("GET advance -> %d", code)
	}
	if code, _ := r.do("POST", "/v1/deliveries", "{}", testToken); code != 405 {
		t.Fatalf("POST deliveries -> %d", code)
	}
	if code, _ := r.do("GET", "/v1/other", "", testToken); code != 404 {
		t.Fatalf("unknown route -> %d", code)
	}
	// "oversized" is valid JSON padded past 64 KiB: only the body cap can refuse it.
	for name, body := range map[string]string{
		"unknown field":   `{"nope":1}`,
		"wrong type":      `{"scheduled":"yes"}`,
		"bad service":     `{"service":"drone"}`,
		"bad store id":    `{"store":"a/b"}`,
		"unknown store":   `{"store":"store-9"}`,
		"trailing json":   `{} {}`,
		"not json":        `nope`,
		"oversized":       `{"store":"store-1"` + strings.Repeat(" ", 70<<10) + `}`,
		"note too long":   `{"note":"` + strings.Repeat("x", 2001) + `"}`,
		"bad total + bad": `{"bad_total":1}`,
	} {
		if code, env := r.trig("new_order", body); code != 400 || env.Error == nil || env.Error.Code != "bad_request" {
			t.Fatalf("%s -> %d %+v", name, code, env.Error)
		}
	}
	if len(r.events()) != 0 {
		t.Fatal("a refused call must not fire anything")
	}
	if code, _ := r.trig("new_order", ``); code != 200 {
		t.Fatalf("an empty body means no arguments, got %d", code)
	}
}

func TestControlEveryTriggerIsRegistered(t *testing.T) {
	// Decision 12 names (ADR-0215) -> the route. A trigger without a table row
	// fails here.
	want := []string{"new_order", "duplicate_webhook", "out_of_order_events", "cancel_after_accept",
		"accept_window", "expire", "partner_refund", "repeat_refund", "conflict_next", "rate_limit_next",
		"fail_next", "bad_request_next", "expire_tokens", "bad_signature_next", "wrong_store_next",
		"menu_result_next", "close_store", "link_store"}
	for _, n := range want {
		if _, ok := triggers[n]; !ok {
			t.Errorf("trigger %q has no row", n)
		}
	}
	if len(triggers) != len(want) {
		t.Errorf("triggers has %d rows, test lists %d", len(triggers), len(want))
	}
}

func TestControlTriggerEffects(t *testing.T) {
	t.Run("new_order and store_not_open", func(t *testing.T) {
		r := newCtlRig(t)
		id := r.newOrder()
		if ev := r.events(); len(ev) != 1 || ev[0].Event != fakeplatform.EventOrderPlaced || ev[0].OrderID != id {
			t.Fatalf("events %+v", ev)
		}
		r.mustOK("new_order", `{"store":"store-2","scheduled":true,"service":"collection","with_modifiers":true,"with_note":true,"note":"n","line_note":"l"}`)
		r.mustOK("close_store", `{"store":"store-1"}`)
		if code, env := r.trig("new_order", `{}`); code != 409 || env.Error.Code != "store_not_open" {
			t.Fatalf("closed store -> %d %+v", code, env.Error)
		}
	})
	t.Run("duplicate_webhook", func(t *testing.T) {
		r := newCtlRig(t)
		r.newOrder()
		r.mustOK("duplicate_webhook", ``)
		ev := r.events()
		if len(ev) != 2 || ev[0].EventID != ev[1].EventID {
			t.Fatalf("want the same event twice, got %+v", ev)
		}
		if string(r.got[0].Header.Get(fakeplatform.SequenceHeader)) == r.got[1].Header.Get(fakeplatform.SequenceHeader) {
			t.Fatal("a retry has a new sequence id")
		}
	})
	t.Run("out_of_order_events", func(t *testing.T) {
		r := newCtlRig(t)
		id := r.newOrder()
		r.mustOK("out_of_order_events", `{"order_id":"`+id+`","statuses":["accepted","preparing","ready"]}`)
		ev := r.events()
		if len(ev) != 4 || ev[1].Status != "ready" || ev[3].Status != "accepted" {
			t.Fatalf("want newest first, got %+v", ev)
		}
		if r.srv.OrderStatus(id) != "ready" {
			t.Fatal("platform status is the last one")
		}
		if code, _ := r.trig("out_of_order_events", `{"order_id":"`+id+`","statuses":[]}`); code != 400 {
			t.Fatalf("empty statuses -> %d", code)
		}
	})
	t.Run("cancel_after_accept", func(t *testing.T) {
		r := newCtlRig(t)
		id := r.newOrder()
		r.mustOK("cancel_after_accept", `{"order_id":"`+id+`"}`)
		if r.srv.OrderStatus(id) != "cancelled" {
			t.Fatal("not cancelled")
		}
		if code, env := r.trig("cancel_after_accept", `{"order_id":"nope"}`); code != 404 || env.Error.Code != "unknown_order" {
			t.Fatalf("unknown order -> %d %+v", code, env.Error)
		}
	})
	t.Run("accept_window, clock advance and expire", func(t *testing.T) {
		r := newCtlRig(t)
		r.mustOK("accept_window", `{"seconds":30}`)
		id := r.newOrder()
		r.mustOK("expire", ``)
		if r.srv.OrderStatus(id) == "expired" {
			t.Fatal("not yet due")
		}
		if code, _ := r.do("POST", "/v1/clock/advance", `{"seconds":31}`, testToken); code != 200 {
			t.Fatalf("advance -> %d", code)
		}
		r.mustOK("expire", ``)
		ev := r.events()
		if r.srv.OrderStatus(id) != "expired" || ev[len(ev)-1].Status != "expired" || ev[len(ev)-1].Event != fakeplatform.EventOrderStatus {
			t.Fatalf("want expired + status_changed, got %+v", ev)
		}
		for _, body := range []string{`{"seconds":0}`, `{"seconds":-5}`, `{"seconds":86401}`, `{"seconds":"x"}`, `{}`} {
			if code, _ := r.do("POST", "/v1/clock/advance", body, testToken); code != 400 {
				t.Fatalf("advance %s -> %d", body, code)
			}
			if code, _ := r.trig("accept_window", body); code != 400 {
				t.Fatalf("accept_window %s -> %d", body, code)
			}
		}
	})
	t.Run("token expires after advancing 300 s", func(t *testing.T) {
		r := newCtlRig(t)
		r.newOrder()
		tok := r.srv.MintToken()
		get := func() int {
			req := httptest.NewRequest("GET", "/v1/stores/store-1", nil)
			req.Host = "api.sandbox.demo-delivery.example"
			req.Header.Set("Authorization", "Bearer "+tok)
			w := httptest.NewRecorder()
			r.srv.ServeHTTP(w, req)
			return w.Code
		}
		if get() != 200 {
			t.Fatal("fresh token")
		}
		r.do("POST", "/v1/clock/advance", `{"seconds":300}`, testToken)
		if get() != 401 {
			t.Fatal("token must be expired after 300 s")
		}
	})
	t.Run("refunds", func(t *testing.T) {
		r := newCtlRig(t)
		id := r.newOrder()
		var d struct {
			RefundID string `json:"refund_id"`
		}
		if err := json.Unmarshal(r.mustOK("partner_refund", `{"order_id":"`+id+`","amount":250}`), &d); err != nil || d.RefundID == "" {
			t.Fatalf("refund id %q %v", d.RefundID, err)
		}
		r.mustOK("repeat_refund", `{"order_id":"`+id+`","refund_id":"`+d.RefundID+`"}`)
		ev := r.events()
		if len(ev) != 3 || ev[1].RefundID != d.RefundID || ev[2].RefundID != d.RefundID || ev[1].EventID == ev[2].EventID {
			t.Fatalf("events %+v", ev)
		}
		for _, b := range []string{`{"order_id":"` + id + `","amount":0}`, `{"order_id":"` + id + `","amount":-1}`} {
			if code, _ := r.trig("partner_refund", b); code != 400 {
				t.Fatalf("%s -> %d", b, code)
			}
		}
	})
	t.Run("conflict_next", func(t *testing.T) {
		r := newCtlRig(t)
		id := r.newOrder()
		r.mustOK("conflict_next", ``)
		if c := r.accept(id); c != 409 {
			t.Fatalf("next status call -> %d, want 409", c)
		}
		if c := r.accept(id); c != 200 {
			t.Fatalf("then ok, got %d", c)
		}
	})
	t.Run("rate_limit_next", func(t *testing.T) {
		r := newCtlRig(t)
		r.mustOK("rate_limit_next", `{"n":1,"retry_after_s":7}`)
		w := r.api("GET", "/v1/stores/store-1", "")
		if w.Code != 429 || w.Header().Get("Retry-After") != "7" {
			t.Fatalf("-> %d %q", w.Code, w.Header().Get("Retry-After"))
		}
		if r.api("GET", "/v1/stores/store-1", "").Code != 200 {
			t.Fatal("only n calls")
		}
		for _, b := range []string{`{"n":0,"retry_after_s":1}`, `{"n":101,"retry_after_s":1}`, `{"n":1,"retry_after_s":3601}`, `{"n":1,"retry_after_s":-1}`} {
			if code, _ := r.trig("rate_limit_next", b); code != 400 {
				t.Fatalf("%s -> %d", b, code)
			}
		}
	})
	t.Run("fail_next", func(t *testing.T) {
		r := newCtlRig(t)
		r.mustOK("fail_next", `{"n":2}`)
		if a, b, c := r.api("GET", "/v1/stores/store-1", "").Code, r.api("GET", "/v1/stores/store-1", "").Code, r.api("GET", "/v1/stores/store-1", "").Code; a != 503 || b != 503 || c != 200 {
			t.Fatalf("%d %d %d", a, b, c)
		}
		if code, _ := r.trig("fail_next", `{"n":0}`); code != 400 {
			t.Fatalf("n=0 -> %d", code)
		}
	})
	t.Run("bad_request_next", func(t *testing.T) {
		r := newCtlRig(t)
		r.mustOK("bad_request_next", ``)
		if r.api("GET", "/v1/stores/store-1", "").Code != 400 || r.api("GET", "/v1/stores/store-1", "").Code != 200 {
			t.Fatal("one bare 400, then ok")
		}
	})
	t.Run("expire_tokens", func(t *testing.T) {
		r := newCtlRig(t)
		tok := r.srv.MintToken()
		r.mustOK("expire_tokens", ``)
		req := httptest.NewRequest("GET", "/v1/stores/store-1", nil)
		req.Host = "api.sandbox.demo-delivery.example"
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		r.srv.ServeHTTP(w, req)
		if w.Code != 401 {
			t.Fatalf("-> %d", w.Code)
		}
	})
	t.Run("bad_signature_next", func(t *testing.T) {
		r := newCtlRig(t)
		r.mustOK("bad_signature_next", ``)
		r.newOrder()
		d := r.got[0]
		if fakeplatform.Verify(fakeplatform.FormPrefixed, r.srv.WebhookSecret(), d.Header, d.Body) {
			t.Fatal("the next delivery must fail verification")
		}
	})
	t.Run("wrong_store_next", func(t *testing.T) {
		r := newCtlRig(t)
		r.mustOK("wrong_store_next", `{"store":"store-2"}`)
		r.newOrder()
		if ev := r.events(); ev[0].StoreID != "store-2" {
			t.Fatalf("store %q", ev[0].StoreID)
		}
		if code, _ := r.trig("wrong_store_next", `{"store":"a b"}`); code != 400 {
			t.Fatalf("bad id -> %d", code)
		}
	})
	t.Run("menu_result_next", func(t *testing.T) {
		r := newCtlRig(t)
		r.mustOK("menu_result_next", `{"result":"error"}`)
		if r.api("PUT", "/v1/stores/store-1/menu", `{}`).Code != 202 {
			t.Fatal("menu upload")
		}
		ev := r.events()
		if len(ev) != 1 || ev[0].Event != fakeplatform.EventMenuResult || ev[0].Result != "error" {
			t.Fatalf("%+v", ev)
		}
		if code, _ := r.trig("menu_result_next", `{"result":"maybe"}`); code != 400 {
			t.Fatalf("bad result -> %d", code)
		}
	})
	t.Run("close_store and link_store", func(t *testing.T) {
		r := newCtlRig(t)
		r.mustOK("close_store", `{"store":"store-2"}`)
		if r.srv.StoreState("store-2") != "closed" {
			t.Fatal("not closed")
		}
		r.mustOK("link_store", `{"store":"store-1"}`)
		if ev := r.events(); len(ev) != 1 || ev[0].Event != fakeplatform.EventStoreLinked || ev[0].StoreID != "store-1" {
			t.Fatalf("%+v", ev)
		}
		if code, env := r.trig("close_store", `{"store":"store-9"}`); code != 400 {
			t.Fatalf("unknown store -> %d %+v", code, env.Error)
		}
	})
}

func TestControlReadOnlyState(t *testing.T) {
	r := newCtlRig(t)
	id := r.newOrder()
	var o struct {
		Status      string `json:"status"`
		StatusCalls int    `json:"status_calls"`
	}
	code, env := r.do("GET", "/v1/orders/"+id, "", testToken)
	if code != 200 || json.Unmarshal(env.Data, &o) != nil || o.Status != "placed" || o.StatusCalls != 0 {
		t.Fatalf("order -> %d %s", code, env.Data)
	}
	r.accept(id)
	_, env = r.do("GET", "/v1/orders/"+id, "", testToken)
	_ = json.Unmarshal(env.Data, &o)
	if o.Status != "accepted" || o.StatusCalls != 1 {
		t.Fatalf("after accept %+v", o)
	}
	if code, env := r.do("GET", "/v1/orders/nope", "", testToken); code != 404 || env.Error.Code != "unknown_order" {
		t.Fatalf("unknown order -> %d", code)
	}
	if code, _ := r.do("GET", "/v1/orders/a%2Fb", "", testToken); code != 400 && code != 404 {
		t.Fatalf("bad id -> %d", code)
	}
	var st struct {
		State string `json:"state"`
	}
	code, env = r.do("GET", "/v1/stores/store-1", "", testToken)
	if code != 200 || json.Unmarshal(env.Data, &st) != nil || st.State != "open" {
		t.Fatalf("store -> %d %s", code, env.Data)
	}
	if code, _ := r.do("GET", "/v1/stores/store-9", "", testToken); code != 404 {
		t.Fatalf("unknown store -> %d", code)
	}
	r.logs = []DeliveryRecord{{Seq: 1, EventID: "evt-1", Event: "order.placed", OrderID: id, Status: 200}}
	code, env = r.do("GET", "/v1/deliveries", "", testToken)
	if code != 200 || !bytes.Contains(env.Data, []byte(`"event_id":"evt-1"`)) || !bytes.Contains(env.Data, []byte(`"seq":1`)) {
		t.Fatalf("deliveries -> %d %s", code, env.Data)
	}
}
