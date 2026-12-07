//go:build !wasip1

package fakeplatform

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)

type rig struct {
	s     *Server
	clock *Clock
	got   []Delivery
}

func newRig(t *testing.T, form Form) *rig {
	t.Helper()
	r := &rig{clock: NewClock(t0)}
	s, err := New(Options{Now: r.clock.Now, Form: form, Webhooks: func(d Delivery) { r.got = append(r.got, d) }})
	if err != nil {
		t.Fatal(err)
	}
	r.s = s
	return r
}

// do sends one API request as the host would: to the api host, with a valid
// token unless tok is given.
func (r *rig) do(t *testing.T, method, path string, body any, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Host = APIHost
	if _, ok := hdr["Authorization"]; !ok {
		req.Header.Set("Authorization", "Bearer "+r.s.MintToken())
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.s.ServeHTTP(w, req)
	return w
}

func (r *rig) order(t *testing.T, id string) map[string]any {
	t.Helper()
	w := r.do(t, "GET", "/v1/stores/"+DefaultStore+"/orders/"+id, nil, nil)
	if w.Code != 200 {
		t.Fatalf("GET order: %d %s", w.Code, w.Body)
	}
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	return m
}

func (r *rig) status(t *testing.T, id, action string, extra map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]any{"action": action, "occurred_at": r.clock.Now().Format(time.RFC3339)}
	for k, v := range extra {
		body[k] = v
	}
	return r.do(t, "POST", "/v1/stores/"+DefaultStore+"/orders/"+id+"/status", body, nil)
}

func TestSecretsAreGeneratedPerRun(t *testing.T) {
	a, b := newRig(t, FormPrefixed), newRig(t, FormPrefixed)
	if len(a.s.WebhookSecret()) < 32 || bytes.Equal(a.s.WebhookSecret(), b.s.WebhookSecret()) {
		t.Fatal("each run must generate its own random webhook secret of at least 32 bytes")
	}
	ida, seca := a.s.ClientCredentials()
	idb, secb := b.s.ClientCredentials()
	if ida == idb || seca == secb || seca == "" {
		t.Fatal("client credentials must be random per run")
	}
	if a.s.MintToken() == b.s.MintToken() {
		t.Fatal("tokens must be random")
	}
}

func TestWebhookSignatureForms(t *testing.T) {
	for _, form := range []Form{FormPrefixed, FormPlain} {
		r := newRig(t, form)
		id := r.s.NewOrder(OrderSpec{Service: "delivery"})
		if len(r.got) != 1 {
			t.Fatalf("form %v: want one webhook, got %d", form, len(r.got))
		}
		d := r.got[0]
		mac := hmac.New(sha256.New, r.s.WebhookSecret())
		seq := d.Header.Get(SequenceHeader)
		if seq == "" {
			t.Fatal("every delivery carries a sequence id")
		}
		if form == FormPrefixed {
			mac.Write([]byte(seq + " "))
		}
		mac.Write(d.Body)
		if got := d.Header.Get(SignatureHeader); got != hex.EncodeToString(mac.Sum(nil)) {
			t.Fatalf("form %v: signature does not verify", form)
		}
		if !Verify(form, r.s.WebhookSecret(), d.Header, d.Body) {
			t.Fatal("Verify must accept the fake's own signature")
		}
		var ev Event
		if err := json.Unmarshal(d.Body, &ev); err != nil || ev.Event != EventOrderPlaced || ev.OrderID != id || ev.StoreID != DefaultStore || ev.EventID == "" {
			t.Fatalf("event %+v %v", ev, err)
		}
		if strings.Contains(string(d.Body), "Invented") {
			t.Fatal("a webhook is a doorbell: it carries no order content and no customer data")
		}
	}
}

func TestVerifyRefusesTampering(t *testing.T) {
	r := newRig(t, FormPrefixed)
	r.s.NewOrder(OrderSpec{Service: "delivery"})
	d := r.got[0]
	secret := r.s.WebhookSecret()
	h := d.Header.Clone()
	h.Set(SequenceHeader, "other")
	if Verify(FormPrefixed, secret, h, d.Body) {
		t.Fatal("a changed sequence header must not verify in the prefixed form")
	}
	if Verify(FormPrefixed, secret, d.Header, append([]byte(" "), d.Body...)) {
		t.Fatal("a changed body must not verify")
	}
	if Verify(FormPlain, secret, d.Header, d.Body) {
		t.Fatal("the prefixed signature must not verify as the plain form")
	}
	if Verify(FormPrefixed, []byte("another-secret-of-enough-length-xx"), d.Header, d.Body) {
		t.Fatal("another secret must not verify")
	}
}

func TestBadSignatureAndWrongStoreTriggers(t *testing.T) {
	r := newRig(t, FormPrefixed)
	r.s.BadSignatureNext()
	r.s.NewOrder(OrderSpec{Service: "delivery"})
	if Verify(FormPrefixed, r.s.WebhookSecret(), r.got[0].Header, r.got[0].Body) {
		t.Fatal("webhook_bad_signature: the next delivery must not verify")
	}
	r.s.NewOrder(OrderSpec{Service: "delivery"})
	if !Verify(FormPrefixed, r.s.WebhookSecret(), r.got[1].Header, r.got[1].Body) {
		t.Fatal("the trigger is one-shot")
	}
	r.s.WrongStoreNext("store-unbound")
	r.s.NewOrder(OrderSpec{Service: "delivery"})
	var ev Event
	_ = json.Unmarshal(r.got[2].Body, &ev)
	if ev.StoreID != "store-unbound" || !Verify(FormPrefixed, r.s.WebhookSecret(), r.got[2].Header, r.got[2].Body) {
		t.Fatalf("webhook_wrong_store: a validly signed webhook naming another store, got %+v", ev)
	}
}

func TestDuplicateWebhookKeepsEventIDAndChangesSequence(t *testing.T) {
	r := newRig(t, FormPrefixed)
	r.s.NewOrder(OrderSpec{Service: "delivery"})
	r.s.DuplicateWebhook()
	if len(r.got) != 2 {
		t.Fatalf("want 2 deliveries, got %d", len(r.got))
	}
	var a, b Event
	_ = json.Unmarshal(r.got[0].Body, &a)
	_ = json.Unmarshal(r.got[1].Body, &b)
	if a.EventID != b.EventID || r.got[0].Header.Get(SequenceHeader) == r.got[1].Header.Get(SequenceHeader) {
		t.Fatal("a retry is the same event with a new sequence id")
	}
	if !Verify(FormPrefixed, r.s.WebhookSecret(), r.got[1].Header, r.got[1].Body) {
		t.Fatal("the retry is signed")
	}
}

func TestOrderShapeAndNoContactLeakWithoutAsking(t *testing.T) {
	r := newRig(t, FormPrefixed)
	id := r.s.NewOrder(OrderSpec{Service: "collection", WithModifiers: true, WithNote: true})
	o := r.order(t, id)
	if o["status"] != "placed" || o["service"] != "collection" || o["accept_by"] != t0.Add(DefaultAcceptWindow).Format(time.RFC3339) {
		t.Fatalf("order %v", o)
	}
	items := o["items"].([]any)
	if len(items[0].(map[string]any)["modifiers"].([]any)) == 0 || o["note"] == "" {
		t.Fatal("with_modifiers and with_note must be honoured")
	}
	// The platform does hold invented contact data (so an adapter that decodes
	// it would be caught); it is under "customer" only.
	if c, ok := o["customer"].(map[string]any); !ok || c["phone"] == "" {
		t.Fatal("the fake must carry invented contact data under customer")
	}
	sched := r.s.NewOrder(OrderSpec{Service: "delivery", Scheduled: true})
	if so := r.order(t, sched); so["scheduled_for"] == "" || so["asap"] != false {
		t.Fatalf("scheduled order %v", so)
	}
}

func TestStatusMachineAndConflicts(t *testing.T) {
	r := newRig(t, FormPrefixed)
	id := r.s.NewOrder(OrderSpec{Service: "delivery"})
	if w := r.status(t, id, "ready", nil); w.Code != 409 || !strings.Contains(w.Body.String(), `"bad_transition"`) || !strings.Contains(w.Body.String(), `"status":"placed"`) {
		t.Fatalf("ready before accept: %d %s", w.Code, w.Body)
	}
	if w := r.status(t, id, "accept", map[string]any{"prep_minutes": 20}); w.Code != 200 {
		t.Fatalf("accept: %d %s", w.Code, w.Body)
	}
	if w := r.status(t, id, "accept", map[string]any{"prep_minutes": 20}); w.Code != 409 || !strings.Contains(w.Body.String(), `"status":"accepted"`) {
		t.Fatalf("second accept: %d %s", w.Code, w.Body)
	}
	for _, a := range []string{"preparing", "ready", "collected"} {
		if w := r.status(t, id, a, nil); w.Code != 200 {
			t.Fatalf("%s: %d %s", a, w.Code, w.Body)
		}
	}
	if o := r.order(t, id); o["status"] != "picked_up" {
		t.Fatalf("collected maps to picked_up, got %v", o["status"])
	}
	id2 := r.s.NewOrder(OrderSpec{Service: "delivery"})
	if w := r.status(t, id2, "reject", map[string]any{"reason": "free text with a phone 0700"}); w.Code != 400 {
		t.Fatalf("a reason outside the vocabulary is refused, got %d", w.Code)
	}
	if w := r.status(t, id2, "reject", map[string]any{"reason": "busy"}); w.Code != 200 {
		t.Fatalf("reject: %d %s", w.Code, w.Body)
	}
	id3 := r.s.NewOrder(OrderSpec{Service: "delivery"})
	r.status(t, id3, "accept", map[string]any{"prep_minutes": 15})
	if w := r.status(t, id3, "prep_time", map[string]any{"prep_minutes": 241}); w.Code != 400 {
		t.Fatalf("prep_minutes over 240 refused, got %d", w.Code)
	}
	if w := r.status(t, id3, "prep_time", map[string]any{"prep_minutes": 35}); w.Code != 200 || r.order(t, id3)["prep_minutes"] != float64(35) {
		t.Fatalf("prep_time: %d %s", w.Code, w.Body)
	}
	r.s.ConflictNext()
	if w := r.status(t, id3, "ready", nil); w.Code != 409 {
		t.Fatalf("409_bad_transition trigger: %d", w.Code)
	}
	if w := r.status(t, id3, "ready", nil); w.Code != 200 {
		t.Fatalf("the trigger is one-shot: %d", w.Code)
	}
	if w := r.status(t, "nope", "accept", nil); w.Code != 404 {
		t.Fatalf("unknown order: %d", w.Code)
	}
	if w := r.status(t, id3, "teleport", nil); w.Code != 400 {
		t.Fatalf("unknown action: %d", w.Code)
	}
}

func TestIdempotencyKeyAnswersTheSameOnce(t *testing.T) {
	r := newRig(t, FormPrefixed)
	id := r.s.NewOrder(OrderSpec{Service: "delivery"})
	body := map[string]any{"action": "accept", "prep_minutes": 10, "occurred_at": t0.Format(time.RFC3339)}
	h := map[string]string{"Idempotency-Key": "op-1"}
	a := r.do(t, "POST", "/v1/stores/"+DefaultStore+"/orders/"+id+"/status", body, h)
	b := r.do(t, "POST", "/v1/stores/"+DefaultStore+"/orders/"+id+"/status", body, h)
	if a.Code != 200 || b.Code != 200 || a.Body.String() != b.Body.String() || r.s.StatusCalls(id) != 1 {
		t.Fatalf("retry with the same key: %d %d, applied %d times", a.Code, b.Code, r.s.StatusCalls(id))
	}
}

func TestAcceptWindowAutoRejectsAtExpiry(t *testing.T) {
	r := newRig(t, FormPrefixed)
	r.s.SetAcceptWindow(90 * time.Second)
	id := r.s.NewOrder(OrderSpec{Service: "delivery"})
	r.clock.Advance(89 * time.Second)
	r.s.Expire()
	if r.order(t, id)["status"] != "placed" {
		t.Fatal("not before the window ends")
	}
	r.clock.Advance(time.Second)
	r.s.Expire()
	if r.order(t, id)["status"] != "expired" {
		t.Fatal("accept_window: the platform auto-rejects at expiry")
	}
	last := r.got[len(r.got)-1]
	var ev Event
	_ = json.Unmarshal(last.Body, &ev)
	if ev.Event != EventOrderStatus || ev.OrderID != id {
		t.Fatalf("the expiry is announced: %+v", ev)
	}
	if w := r.status(t, id, "accept", map[string]any{"prep_minutes": 10}); w.Code != 409 || !strings.Contains(w.Body.String(), "window_expired") {
		t.Fatalf("accept after expiry: %d %s", w.Code, w.Body)
	}
}

func TestCancelAfterAcceptAndRefundDedupe(t *testing.T) {
	r := newRig(t, FormPrefixed)
	id := r.s.NewOrder(OrderSpec{Service: "delivery"})
	r.status(t, id, "accept", map[string]any{"prep_minutes": 10})
	r.s.CancelAfterAccept(id)
	if r.order(t, id)["status"] != "cancelled" {
		t.Fatal("cancel_after_accept")
	}
	id2 := r.s.NewOrder(OrderSpec{Service: "delivery"})
	n := len(r.got)
	rid := r.s.PartnerRefund(id2, 200)
	r.s.RepeatRefund(id2, rid)
	if len(r.got) != n+2 {
		t.Fatal("partner_refund sends a webhook, and the platform's retry sends it again")
	}
	var a, b Event
	_ = json.Unmarshal(r.got[n].Body, &a)
	_ = json.Unmarshal(r.got[n+1].Body, &b)
	if a.RefundID != rid || b.RefundID != rid || a.EventID == b.EventID {
		t.Fatalf("the refund id is stable while the event id changes per retry: %+v %+v", a, b)
	}
	if refunds := r.order(t, id2)["refunds"].([]any); len(refunds) != 1 {
		t.Fatalf("one refund recorded, got %d", len(refunds))
	}
}

func TestOutOfOrderEventsDeliverNewestFirst(t *testing.T) {
	r := newRig(t, FormPrefixed)
	id := r.s.NewOrder(OrderSpec{Service: "delivery"})
	r.status(t, id, "accept", map[string]any{"prep_minutes": 10})
	n := len(r.got)
	r.s.OutOfOrderEvents(id, "preparing", "ready")
	if len(r.got) != n+2 {
		t.Fatalf("want two deliveries, got %d", len(r.got)-n)
	}
	var first, second Event
	_ = json.Unmarshal(r.got[n].Body, &first)
	_ = json.Unmarshal(r.got[n+1].Body, &second)
	if first.Status != "ready" || second.Status != "preparing" || r.order(t, id)["status"] != "ready" {
		t.Fatalf("out_of_order_events: %+v then %+v", first, second)
	}
}

func TestRateLimitFiveXXTokenExpiryAndStoreClosed(t *testing.T) {
	r := newRig(t, FormPrefixed)
	id := r.s.NewOrder(OrderSpec{Service: "delivery"})
	r.s.RateLimitNext(1, 7)
	if w := r.status(t, id, "accept", map[string]any{"prep_minutes": 10}); w.Code != 429 || w.Header().Get("Retry-After") != "7" {
		t.Fatalf("429_with_retry_after: %d %q", w.Code, w.Header().Get("Retry-After"))
	}
	r.s.FailNext(2)
	for i := 0; i < 2; i++ {
		if w := r.status(t, id, "accept", map[string]any{"prep_minutes": 10}); w.Code != 503 {
			t.Fatalf("5xx_then_ok %d: %d", i, w.Code)
		}
	}
	if w := r.status(t, id, "accept", map[string]any{"prep_minutes": 10}); w.Code != 200 {
		t.Fatalf("then ok: %d %s", w.Code, w.Body)
	}
	tok := r.s.MintToken()
	r.s.ExpireTokens()
	if w := r.do(t, "GET", "/v1/stores/"+DefaultStore, nil, map[string]string{"Authorization": "Bearer " + tok}); w.Code != 401 || !strings.Contains(w.Body.String(), "token_expired") {
		t.Fatalf("token_expiry: %d %s", w.Code, w.Body)
	}
	if w := r.do(t, "GET", "/v1/stores/"+DefaultStore, nil, map[string]string{"Authorization": "Bearer nope"}); w.Code != 401 {
		t.Fatalf("unknown token: %d", w.Code)
	}
	if w := r.do(t, "GET", "/v1/stores/"+DefaultStore, nil, nil); w.Code != 200 {
		t.Fatalf("a fresh token works: %d", w.Code)
	}
	r.s.CloseStore(DefaultStore)
	id2 := r.s.NewOrder(OrderSpec{Service: "delivery"})
	if id2 != "" {
		t.Fatal("a closed store takes no new orders")
	}
	if w := r.status(t, id, "ready", nil); w.Code != 422 || !strings.Contains(w.Body.String(), "store_closed") {
		t.Fatalf("store_closed: %d %s", w.Code, w.Body)
	}
}

func TestBadRequestNext(t *testing.T) {
	r := newRig(t, FormPrefixed)
	id := r.s.NewOrder(OrderSpec{Service: "delivery"})
	r.s.BadRequestNext()
	if w := r.status(t, id, "accept", map[string]any{"prep_minutes": 10}); w.Code != 400 || r.s.OrderStatus(id) != "placed" {
		t.Fatalf("400 trigger: %d %s", w.Code, r.s.OrderStatus(id))
	}
	if w := r.status(t, id, "accept", map[string]any{"prep_minutes": 10}); w.Code != 200 {
		t.Fatalf("one-shot: %d", w.Code)
	}
}

func TestTokenEndpointOnTheAuthHostOnly(t *testing.T) {
	r := newRig(t, FormPrefixed)
	id, sec := r.s.ClientCredentials()
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {id}, "client_secret": {sec}}
	post := func(host string, f url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/oauth2/token", strings.NewReader(f.Encode()))
		req.Host = host
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		r.s.ServeHTTP(w, req)
		return w
	}
	w := post(AuthHost, form)
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &tok) != nil || tok.AccessToken == "" || tok.ExpiresIn <= 0 {
		t.Fatalf("token: %d %s", w.Code, w.Body)
	}
	if g := r.do(t, "GET", "/v1/stores/"+DefaultStore, nil, map[string]string{"Authorization": "Bearer " + tok.AccessToken}); g.Code != 200 {
		t.Fatalf("the issued token works: %d", g.Code)
	}
	bad := url.Values{"grant_type": {"client_credentials"}, "client_id": {id}, "client_secret": {"wrong"}}
	if w := post(AuthHost, bad); w.Code != 401 {
		t.Fatalf("wrong secret: %d", w.Code)
	}
	if w := post(APIHost, form); w.Code != 404 {
		t.Fatalf("the token endpoint is on the auth host only: %d", w.Code)
	}
	r.clock.Advance(time.Duration(tok.ExpiresIn) * time.Second)
	if g := r.do(t, "GET", "/v1/stores/"+DefaultStore, nil, map[string]string{"Authorization": "Bearer " + tok.AccessToken}); g.Code != 401 {
		t.Fatalf("a token expires: %d", g.Code)
	}
}

func TestServicePauseAndMenuUploadResult(t *testing.T) {
	r := newRig(t, FormPrefixed)
	if w := r.do(t, "PUT", "/v1/stores/"+DefaultStore+"/service", map[string]any{"state": "paused", "reason": "till_offline"}, nil); w.Code != 200 {
		t.Fatalf("pause: %d %s", w.Code, w.Body)
	}
	if r.s.StoreState(DefaultStore) != "paused" || r.s.NewOrder(OrderSpec{Service: "delivery"}) != "" {
		t.Fatal("a paused store takes no orders")
	}
	if w := r.do(t, "PUT", "/v1/stores/"+DefaultStore+"/service", map[string]any{"state": "open"}, nil); w.Code != 200 || r.s.StoreState(DefaultStore) != "open" {
		t.Fatalf("resume: %d", w.Code)
	}
	if w := r.do(t, "PUT", "/v1/stores/"+DefaultStore+"/service", map[string]any{"state": "maybe"}, nil); w.Code != 400 {
		t.Fatalf("bad state: %d", w.Code)
	}
	for _, res := range []string{"ok", "error"} {
		r.s.MenuResultNext(res)
		w := r.do(t, "PUT", "/v1/stores/"+DefaultStore+"/menu", map[string]any{"categories": []any{}}, nil)
		if w.Code != 202 {
			t.Fatalf("menu upload: %d", w.Code)
		}
		var ev Event
		_ = json.Unmarshal(r.got[len(r.got)-1].Body, &ev)
		if ev.Event != EventMenuResult || ev.Result != res || ev.UploadID == "" {
			t.Fatalf("menu_upload_async_with_result(%s): %+v", res, ev)
		}
	}
}

func TestNoDeleteAndOnlyKnownHosts(t *testing.T) {
	r := newRig(t, FormPrefixed)
	id := r.s.NewOrder(OrderSpec{Service: "delivery"})
	if w := r.do(t, "DELETE", "/v1/stores/"+DefaultStore+"/orders/"+id, nil, nil); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("nothing is ever deleted: %d", w.Code)
	}
	req := httptest.NewRequest("GET", "/v1/stores/"+DefaultStore, nil)
	req.Host = "evil.example"
	req.Header.Set("Authorization", "Bearer "+r.s.MintToken())
	w := httptest.NewRecorder()
	r.s.ServeHTTP(w, req)
	if w.Code != 404 {
		t.Fatalf("another host: %d", w.Code)
	}
}

func TestListOrdersSince(t *testing.T) {
	r := newRig(t, FormPrefixed)
	a := r.s.NewOrder(OrderSpec{Service: "delivery"})
	r.clock.Advance(time.Minute)
	b := r.s.NewOrder(OrderSpec{Service: "delivery"})
	w := r.do(t, "GET", "/v1/stores/"+DefaultStore+"/orders?updated_since="+url.QueryEscape(t0.Add(30*time.Second).Format(time.RFC3339)), nil, nil)
	var page struct {
		Orders []struct {
			ID string `json:"id"`
		} `json:"orders"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Orders) != 1 || page.Orders[0].ID != b {
		t.Fatalf("list since: %d %s (a=%s)", w.Code, w.Body, a)
	}
}

// The cloud's partner secret source treats the file bytes as the secret and
// refuses CR, LF and NUL, so the secret is printable hex text of 32 random
// bytes (256 bits), never raw bytes.
func TestWebhookSecretIsHexText(t *testing.T) {
	a, b := newRig(t, FormPrefixed), newRig(t, FormPrefixed)
	sa := string(a.s.WebhookSecret())
	if len(sa) != 64 || strings.Trim(sa, "0123456789abcdef") != "" {
		t.Fatalf("webhook secret must be 64 lowercase hex chars, got %d chars", len(sa))
	}
	if sa == string(b.s.WebhookSecret()) {
		t.Fatal("webhook secret must differ per run")
	}
}
