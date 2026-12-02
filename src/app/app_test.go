//go:build !wasip1

package app

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/universaltill/universal-till/sdk/plugin/channel"

	"github.com/universaltill/ut-plugin-channel-demo-delivery/conformance"
	"github.com/universaltill/ut-plugin-channel-demo-delivery/internal/fakeplatform"
)

var t0 = time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)

type rig struct {
	fp    *fakeplatform.Server
	clock *fakeplatform.Clock
	em    *conformance.Emulator
	hooks []fakeplatform.Delivery
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{clock: fakeplatform.NewClock(t0)}
	fp, err := fakeplatform.New(fakeplatform.Options{Now: r.clock.Now, Webhooks: func(d fakeplatform.Delivery) { r.hooks = append(r.hooks, d) }})
	if err != nil {
		t.Fatal(err)
	}
	r.fp = fp
	r.em = conformance.NewDeliveryEmulator(t, Handlers(), fp, fakeplatform.DefaultStore)
	prev := now
	now = r.clock.Now
	t.Cleanup(func() { now = prev })
	return r
}

func (r *rig) webhook(t *testing.T, d fakeplatform.Delivery) (channel.WebhookResult, error) {
	t.Helper()
	h := map[string]string{}
	for k := range d.Header {
		h[k] = d.Header.Get(k)
	}
	res := r.em.Ask(channel.AskWebhook, channel.WebhookInput{Headers: h, Body: d.Body})
	if res.Err != nil {
		return channel.WebhookResult{}, res.Err
	}
	var w channel.WebhookResult
	if err := json.Unmarshal(res.Answer, &w); err != nil {
		t.Fatalf("answer %s: %v", res.Answer, err)
	}
	return w, nil
}

// submitted returns every order record submitted so far, decoded.
func (r *rig) submitted(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, b := range r.em.Host.Submitted {
		if b.Kind != channel.KindOrder {
			t.Fatalf("unexpected kind %q", b.Kind)
		}
		for _, raw := range b.Records {
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			out = append(out, m)
		}
	}
	return out
}

func (r *rig) fetch(t *testing.T, ids ...string) {
	t.Helper()
	if res := r.em.Ask(channel.AskFetch, channel.FetchInput{Event: channel.EventOrderChanged, ResourceIDs: ids}); res.Err != nil {
		t.Fatalf("fetch: %v", res.Err)
	}
}

// op queues one order.status operation and drains the outbox.
func (r *rig) op(t *testing.T, id string, p channel.OrderStatusPayload) channel.Ack {
	t.Helper()
	if p.OccurredAt == "" {
		p.OccurredAt = r.clock.Now().Format(time.RFC3339)
	}
	r.em.Host.QueueOrderStatus(id, p)
	if res := r.em.Ask(channel.AskOutbox, nil); res.Err != nil {
		t.Fatalf("outbox: %v", res.Err)
	}
	a, ok := r.em.Host.Acks[id]
	if !ok {
		t.Fatalf("op %s was not acknowledged", id)
	}
	return a
}

func errCode(a channel.Ack) string {
	if a.Error == nil {
		return ""
	}
	return fmt.Sprintf("%s/%v", a.Error.Code, a.Error.Retryable)
}

// noPersonalData fails when any invented contact value or the note text is in
// the logs, the cursors or the acks.
func (r *rig) noLeaks(t *testing.T, note string) {
	t.Helper()
	b, _ := json.Marshal(struct {
		L []channel.LogLine
		C map[string][]byte
		A map[string]channel.Ack
	}{r.em.Host.Logs, r.em.Host.Cursors, r.em.Host.Acks})
	for _, v := range []string{"Invented Person", "+440000000000", "Invented Street", note} {
		if v != "" && strings.Contains(string(b), v) {
			t.Fatalf("%q leaked into logs, cursors or acks: %s", v, b)
		}
	}
}

func TestWebhookIsADoorbellWithTheStoreRef(t *testing.T) {
	r := newRig(t)
	id := r.fp.NewOrder(fakeplatform.OrderSpec{Service: "delivery", WithNote: true})
	w, err := r.webhook(t, r.hooks[0])
	if err != nil {
		t.Fatal(err)
	}
	if w.Event != channel.EventOrderChanged || w.StoreRef != fakeplatform.DefaultStore || len(w.ResourceIDs) != 1 || w.ResourceIDs[0] != id || w.DedupeID == "" {
		t.Fatalf("%+v", w)
	}
	if w.Order != nil || w.Refused != nil || w.NeverAutoAccept {
		t.Fatal("a doorbell answer carries no order: the host re-fetches it (ADR-0215 Decision 2)")
	}
	// Parse only: no host call but Log, no tenant data touched.
	for fn, n := range r.em.Host.Calls {
		if fn != channel.FnLog && n > 0 {
			t.Fatalf("webhook called %s", fn)
		}
	}
	if len(r.em.Seen()) != 0 || len(r.em.Host.Submitted) != 0 || len(r.em.Host.Cursors) != 0 {
		t.Fatal("the webhook ask persists nothing and calls nothing (no raw body at rest)")
	}
}

// The event's own time rides to the host so it can drop a captured request
// replayed after the dedupe window (ADR-0215 Decision 5, contract 14.9).
func TestWebhookCarriesTheEventTime(t *testing.T) {
	r := newRig(t)
	r.fp.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	w, err := r.webhook(t, r.hooks[0])
	if err != nil {
		t.Fatal(err)
	}
	if w.OccurredAt != t0.Format(time.RFC3339) {
		t.Fatalf("occurred_at = %q, want %q", w.OccurredAt, t0.Format(time.RFC3339))
	}
	// A valid time in another offset is converted to UTC for the host.
	body := []byte(`{"event_id":"e1","event":"order.placed","store_id":"store-1","order_id":"o1","occurred_at":"2030-01-02T12:00:00+02:00"}`)
	got, err := r.webhook(t, fakeplatform.Delivery{Body: body})
	if err != nil {
		t.Fatal(err)
	}
	if got.OccurredAt != "2030-01-02T10:00:00Z" {
		t.Fatalf("+02:00 time forwarded as %q, want 2030-01-02T10:00:00Z", got.OccurredAt)
	}
	// An unparseable time is left out, never forwarded.
	for _, at := range []string{"yesterday", ""} {
		body := []byte(`{"event_id":"e1","event":"order.placed","store_id":"store-1","order_id":"o1","occurred_at":"` + at + `"}`)
		got, err := r.webhook(t, fakeplatform.Delivery{Body: body})
		if err != nil {
			t.Fatal(err)
		}
		if got.OccurredAt != "" {
			t.Fatalf("occurred_at %q forwarded as %q", at, got.OccurredAt)
		}
	}
}

func TestWebhookEvents(t *testing.T) {
	r := newRig(t)
	id := r.fp.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	rid := r.fp.PartnerRefund(id, 100)
	r.fp.RepeatRefund(id, rid)
	r.fp.LinkStore(fakeplatform.DefaultStore)
	r.fp.MenuResultNext("error")
	r.em.Ask(channel.AskOutbox, nil) // nothing queued
	got := []channel.WebhookResult{}
	for _, d := range r.hooks {
		w, err := r.webhook(t, d)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, w)
	}
	if got[1].DedupeID != "refund:"+rid || got[2].DedupeID != got[1].DedupeID || got[1].Event != channel.EventOrderChanged {
		t.Fatalf("a refund dedupes by refund_id across platform retries: %+v %+v", got[1], got[2])
	}
	if got[3].Event != EventStoreLinked || got[3].StoreRef != fakeplatform.DefaultStore {
		t.Fatalf("store.linked: %+v", got[3])
	}
	body := []byte(`{"event_id":"e9","event":"menu.upload_result","store_id":"store-1","upload_id":"up-9","result":"error","occurred_at":"2030-01-02T12:00:00Z"}`)
	if w, err := r.webhook(t, fakeplatform.Delivery{Body: body}); err != nil || w.Event != EventMenuResult || w.DedupeID != "menu:up-9" {
		t.Fatalf("menu result: %+v %v", w, err)
	}
	other := []byte(`{"event_id":"e10","event":"courier.assigned","store_id":"store-1","occurred_at":"2030-01-02T12:00:00Z"}`)
	if w, err := r.webhook(t, fakeplatform.Delivery{Body: other}); err != nil || w.Event != channel.EventOther {
		t.Fatalf("unknown event: %+v %v", w, err)
	}
}

func TestWebhookRefusesWhatItCannotParse(t *testing.T) {
	r := newRig(t)
	for name, body := range map[string]string{
		"not json":          `{`,
		"no store":          `{"event_id":"e1","event":"order.placed","order_id":"ord-1"}`,
		"store with slash":  `{"event_id":"e1","event":"order.placed","store_id":"a/b","order_id":"ord-1"}`,
		"order id path":     `{"event_id":"e1","event":"order.placed","store_id":"store-1","order_id":"../x"}`,
		"no event id":       `{"event":"order.placed","store_id":"store-1","order_id":"ord-1"}`,
		"order without id":  `{"event_id":"e1","event":"order.placed","store_id":"store-1"}`,
		"refund without id": `{"event_id":"e1","event":"order.refunded","store_id":"store-1","order_id":"ord-1"}`,
		"trailing data":     `{"event_id":"e1","event":"order.placed","store_id":"store-1","order_id":"ord-1"} {}`,
	} {
		if _, err := r.webhook(t, fakeplatform.Delivery{Body: []byte(body)}); err == nil {
			t.Errorf("%s: a parse failure must fail the ask (the host answers non-2xx)", name)
		}
	}
}

func TestFetchSubmitsTheContractOrder(t *testing.T) {
	r := newRig(t)
	id := r.fp.NewOrder(fakeplatform.OrderSpec{Service: "delivery", WithModifiers: true, WithNote: true, LineNote: "Invented line note"})
	r.fetch(t, id)
	recs := r.submitted(t)
	if len(recs) != 1 {
		t.Fatalf("want 1 record, got %d", len(recs))
	}
	o := recs[0]
	if o["external_id"] != id || o["status"] != "new" || o["currency"] != "GBP" || o["order_number"] != "D-0001" {
		t.Fatalf("%v", o)
	}
	d := o["delivery"].(map[string]any)
	if d["service"] != "delivery" || d["accept_by"] != t0.Add(fakeplatform.DefaultAcceptWindow).Format(time.RFC3339) || d["tip_minor"] != float64(100) || d["pickup_code"] == nil {
		t.Fatalf("delivery %v", d)
	}
	if _, ok := d["expired_by_platform"]; ok {
		t.Fatal("expired_by_platform and writeback are cloud-owned")
	}
	if o["note"] != "Invented note: no nuts please" {
		t.Fatalf("the note travels to the host as written: %v", o["note"])
	}
	l0 := o["lines"].([]any)[0].(map[string]any)
	mods := l0["modifiers"].([]any)
	if len(mods) != 2 || mods[0].(map[string]any)["name"] != "Extra cheese" || l0["note"] != "Invented line note" {
		t.Fatalf("line %v", l0)
	}
	if l0["unit_price_minor"] != float64(950) {
		t.Fatalf("the unit price includes the modifiers: %v", l0["unit_price_minor"])
	}
	if o["total_minor"] != float64(250+2*950+300) || o["shipping_minor"] != float64(250) {
		t.Fatalf("total %v shipping %v", o["total_minor"], o["shipping_minor"])
	}
	raw, _ := json.Marshal(o)
	for _, k := range []string{"customer", "Invented Person", "phone", "address", "email"} {
		if strings.Contains(string(raw), k) {
			t.Fatalf("%q in a submitted order: %s", k, raw)
		}
	}
	r.noLeaks(t, "no nuts")
	r.noLeaks(t, "Invented line note")
}

func TestFetchIsDeterministic(t *testing.T) {
	r := newRig(t)
	id := r.fp.NewOrder(fakeplatform.OrderSpec{Service: "collection", Scheduled: true, WithModifiers: true})
	r.fetch(t, id)
	r.fetch(t, id)
	b := r.em.Host.Submitted
	if len(b) != 2 || string(b[0].Records[0]) != string(b[1].Records[0]) {
		t.Fatal("re-fetching an unchanged order submits byte-identical records")
	}
	var o map[string]any
	_ = json.Unmarshal(b[0].Records[0], &o)
	if o["delivery"].(map[string]any)["scheduled_start_at"] == nil || o["delivery"].(map[string]any)["service"] != "collection" {
		t.Fatalf("scheduled collection: %v", o["delivery"])
	}
}

func TestFetchRefusesOrdersTheContractCannotHold(t *testing.T) {
	r := newRig(t)
	long := strings.Repeat("n", 501)
	a := r.fp.NewOrder(fakeplatform.OrderSpec{Service: "delivery", Note: long})
	b := r.fp.NewOrder(fakeplatform.OrderSpec{Service: "delivery", BadTotal: true})
	c := r.fp.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	r.fetch(t, a, b, c, "ord-missing")
	recs := r.submitted(t)
	if len(recs) != 1 || recs[0]["external_id"] != c {
		t.Fatalf("only the good order is submitted, got %d", len(recs))
	}
	codes := map[string]bool{}
	for _, l := range r.em.Host.Logs {
		if l.Code == "order.refused" {
			codes[fmt.Sprint(l.Fields["code"])] = true
		}
	}
	if !codes[channel.RefusedNoteTooLong] || !codes[channel.RefusedTotalMismatch] {
		t.Fatalf("refusals are logged by code: %v", r.em.Host.Logs)
	}
	r.noLeaks(t, long)
}

func TestTickPullsSinceTheCursor(t *testing.T) {
	r := newRig(t)
	r.fp.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	if res := r.em.Ask(channel.AskTick, nil); res.Err != nil {
		t.Fatal(res.Err)
	}
	if n := len(r.submitted(t)); n != 1 {
		t.Fatalf("first tick: %d", n)
	}
	cur := string(r.em.Host.Cursors[cursorOrdersSince])
	if cur != t0.Format(time.RFC3339) {
		t.Fatalf("cursor %q", cur)
	}
	first := string(r.em.Host.Submitted[0].Records[0])
	r.clock.Advance(time.Minute)
	b := r.fp.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	r.em.Host.Submitted = nil
	r.em.Ask(channel.AskTick, nil)
	// The cursor is inclusive (an order changed in the cursor's own second is
	// never missed), so the boundary order may come again: byte-identical, so
	// the host counts it unchanged. Nothing older than the cursor is re-read.
	sawB := false
	for _, raw := range r.em.Host.Submitted[0].Records {
		var o map[string]any
		_ = json.Unmarshal(raw, &o)
		switch {
		case o["external_id"] == b:
			sawB = true
		case string(raw) != first:
			t.Fatalf("a re-read order must be byte-identical: %s", raw)
		}
	}
	if !sawB || string(r.em.Host.Cursors[cursorOrdersSince]) != t0.Add(time.Minute).Format(time.RFC3339) {
		t.Fatalf("second tick: new order seen %v, cursor %s", sawB, r.em.Host.Cursors[cursorOrdersSince])
	}
	r.clock.Advance(time.Minute)
	r.em.Host.Submitted = nil
	r.em.Ask(channel.AskTick, nil)
	if n := len(r.submitted(t)); n != 1 {
		t.Fatalf("third tick re-reads only the boundary order, got %d", n)
	}
}

func TestConnectTestReadsOnly(t *testing.T) {
	r := newRig(t)
	before := r.fp.Fingerprint()
	res := r.em.Ask(channel.AskConnectTest, nil)
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	var c channel.ConnectTestResult
	_ = json.Unmarshal(res.Answer, &c)
	if c.AccountName != "Demo Kitchen 1" || r.fp.Fingerprint() != before || len(r.em.Host.Submitted) != 0 {
		t.Fatalf("%+v", c)
	}
	for _, s := range r.em.Seen() {
		if s.Method != "GET" {
			t.Fatalf("connect test wrote: %s %s", s.Method, s.URL)
		}
	}
}

func TestRegisterConfirmsTheStore(t *testing.T) {
	r := newRig(t)
	res := r.em.Ask(channel.AskRegister, channel.RegisterInput{CallbackURL: "https://cloud.invalid/hooks/channel/x/app/sandbox", StoreRef: fakeplatform.DefaultStore})
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	var out channel.RegisterResult
	_ = json.Unmarshal(res.Answer, &out)
	if out.StoreRef != fakeplatform.DefaultStore || out.Capabilities[channel.CapOrderReject] != channel.DirPush {
		t.Fatalf("%+v", out)
	}
	if res := r.em.Ask(channel.AskRegister, channel.RegisterInput{StoreRef: fakeplatform.OtherStore}); res.Err == nil {
		t.Fatal("a store_ref other than the connection's is refused")
	}
	for _, l := range r.em.Host.Logs {
		if strings.Contains(fmt.Sprint(l.Fields), "cloud.invalid") {
			t.Fatal("the callback address is never logged")
		}
	}
}

func TestOrderStatusHappyPath(t *testing.T) {
	r := newRig(t)
	id := r.fp.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	if a := r.op(t, "op-accept", channel.OrderStatusPayload{ExternalOrderID: id, Action: "accept", PrepMinutes: 20}); a.Error != nil || a.ExternalID != id {
		t.Fatalf("accept: %+v", a)
	}
	if a := r.op(t, "op-prep", channel.OrderStatusPayload{ExternalOrderID: id, Action: "prep_time", PrepMinutes: 30}); a.Error != nil {
		t.Fatalf("prep_time: %s", errCode(a))
	}
	for _, act := range []string{"preparing", "ready", "collected"} {
		if a := r.op(t, "op-"+act, channel.OrderStatusPayload{ExternalOrderID: id, Action: act}); a.Error != nil {
			t.Fatalf("%s: %s", act, errCode(a))
		}
	}
	if r.fp.OrderStatus(id) != "picked_up" {
		t.Fatalf("platform status %s", r.fp.OrderStatus(id))
	}
	// Each op carried its own id as the idempotency key.
	for _, s := range r.em.Seen() {
		if s.Method == "POST" && s.Header["Idempotency-Key"] == "" {
			t.Fatal("every write carries the op id as Idempotency-Key")
		}
	}
}

func TestOrderStatusAnswers(t *testing.T) {
	r := newRig(t)
	id := r.fp.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	r.op(t, "a1", channel.OrderStatusPayload{ExternalOrderID: id, Action: "accept", PrepMinutes: 15})
	if a := r.op(t, "a2", channel.OrderStatusPayload{ExternalOrderID: id, Action: "accept", PrepMinutes: 15}); errCode(a) != "already_in_state/false" {
		t.Fatalf("a repeat is already_in_state: %s", errCode(a))
	}
	r.em.Host.Submitted = nil
	if a := r.op(t, "a3", channel.OrderStatusPayload{ExternalOrderID: id, Action: "collected"}); errCode(a) != "invalid_transition/false" {
		t.Fatalf("collected before ready: %s", errCode(a))
	}
	if recs := r.submitted(t); len(recs) != 1 || recs[0]["status"] != "accepted" {
		t.Fatalf("after a refusal the platform's truth is re-submitted: %v", recs)
	}
	id2 := r.fp.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	r.fp.SetAcceptWindow(time.Minute)
	id3 := r.fp.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	r.clock.Advance(time.Minute)
	if a := r.op(t, "a4", channel.OrderStatusPayload{ExternalOrderID: id3, Action: "accept", PrepMinutes: 15}); errCode(a) != "window_expired/false" {
		t.Fatalf("accept after the platform expired it: %s", errCode(a))
	}
	// id2 has the default ten-minute window: still open, so the cloud's
	// deadline reject (a cloud-only reason) reaches the platform.
	if a := r.op(t, "a5", channel.OrderStatusPayload{ExternalOrderID: id2, Action: "reject", Reason: "deadline_expired"}); a.Error != nil {
		t.Fatalf("reject: %s", errCode(a))
	}
	if got := r.fp.OrderStatus(id2); got != "rejected" {
		t.Fatalf("reject reached the platform: %s", got)
	}
	if a := r.op(t, "a6", channel.OrderStatusPayload{ExternalOrderID: id, Action: "reject", Reason: "call 07000 000000"}); errCode(a) != "invalid_payload/false" {
		t.Fatalf("a reason outside the vocabulary is never sent: %s", errCode(a))
	}
	if a := r.op(t, "a7", channel.OrderStatusPayload{ExternalOrderID: id, Action: "teleport"}); errCode(a) != "unsupported_action/false" {
		t.Fatalf("unknown action: %s", errCode(a))
	}
	if a := r.op(t, "a8", channel.OrderStatusPayload{ExternalOrderID: "../x", Action: "ready"}); errCode(a) != "invalid_payload/false" {
		t.Fatalf("bad id: %s", errCode(a))
	}
	if a := r.op(t, "a9", channel.OrderStatusPayload{ExternalOrderID: "ord-missing", Action: "ready"}); errCode(a) != "not_found/false" {
		t.Fatalf("unknown order: %s", errCode(a))
	}
}

func TestOrderStatusTransportFailures(t *testing.T) {
	r := newRig(t)
	id := r.fp.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	r.fp.RateLimitNext(conformance.MaxAttempts, 30)
	if a := r.op(t, "b1", channel.OrderStatusPayload{ExternalOrderID: id, Action: "accept", PrepMinutes: 10}); errCode(a) != "rate_limited/true" {
		t.Fatalf("429 past the host's retries: %s", errCode(a))
	}
	r.fp.FailNext(1)
	if a := r.op(t, "b2", channel.OrderStatusPayload{ExternalOrderID: id, Action: "accept", PrepMinutes: 10}); errCode(a) != "channel_error/true" {
		t.Fatalf("5xx: %s", errCode(a))
	}
	if a := r.op(t, "b3", channel.OrderStatusPayload{ExternalOrderID: id, Action: "accept", PrepMinutes: 10}); a.Error != nil {
		t.Fatalf("then ok: %s", errCode(a))
	}
	r.fp.ExpireTokens()
	if a := r.op(t, "b4", channel.OrderStatusPayload{ExternalOrderID: id, Action: "ready"}); errCode(a) != "unauthorized/true" {
		t.Fatalf("token expiry: %s", errCode(a))
	}
	r.em.RefreshToken(r.fp)
	if a := r.op(t, "b5", channel.OrderStatusPayload{ExternalOrderID: id, Action: "ready"}); a.Error != nil {
		t.Fatalf("after the host refreshed: %s", errCode(a))
	}
	if a := r.op(t, "b6", channel.OrderStatusPayload{ExternalOrderID: id, Action: "accept", PrepMinutes: 999}); errCode(a) != "invalid_payload/false" {
		t.Fatalf("prep minutes out of range never reach the platform: %s", errCode(a))
	}
	r.fp.CloseStore(fakeplatform.DefaultStore)
	if a := r.op(t, "b7", channel.OrderStatusPayload{ExternalOrderID: id, Action: "collected"}); errCode(a) != "store_closed/false" {
		t.Fatalf("store closed: %s", errCode(a))
	}
}

func TestActionTargetsMatchThePlatform(t *testing.T) {
	for a, want := range actions {
		if got := fakeplatform.StatusFor(a); got != want {
			t.Errorf("%s: adapter expects %q, platform moves to %q", a, want, got)
		}
	}
}

func TestA400IsNeverSuccess(t *testing.T) {
	if a := ackForStatus(400, nil, "accept"); a.Error == nil || a.Error.Retryable {
		t.Fatalf("a 400 is a non-retryable failure: %+v", a)
	}
	if a := ackForStatus(200, nil, "accept"); a.Error != nil {
		t.Fatal("200 is success")
	}
}

func TestServiceSetAndUnsupportedOps(t *testing.T) {
	r := newRig(t)
	queue := func(id, kind string, payload string) channel.Ack {
		r.em.Host.Outbox = append(r.em.Host.Outbox, channel.OutboxOp{ID: id, Kind: kind, Payload: json.RawMessage(payload)})
		r.em.Ask(channel.AskOutbox, nil)
		return r.em.Host.Acks[id]
	}
	if a := queue("s1", channel.OpServiceSet, `{"state":"paused","reason":"till_offline"}`); a.Error != nil || r.fp.StoreState(fakeplatform.DefaultStore) != "paused" {
		t.Fatalf("pause: %s %s", errCode(a), r.fp.StoreState(fakeplatform.DefaultStore))
	}
	if a := queue("s2", channel.OpServiceSet, `{"open":true}`); a.Error != nil || r.fp.StoreState(fakeplatform.DefaultStore) != "open" {
		t.Fatalf("resume (SDK payload form): %s", errCode(a))
	}
	if a := queue("s3", channel.OpServiceSet, `{"state":"maybe"}`); errCode(a) != "invalid_payload/false" {
		t.Fatalf("bad state: %s", errCode(a))
	}
	for _, k := range []string{channel.OpAvailabilitySet, channel.OpMenuPublish, channel.OpStockSet, channel.OpOrderCancel, "listing.delete"} {
		if a := queue("u-"+k, k, `{}`); errCode(a) != "unsupported_op/false" {
			t.Fatalf("%s: %s", k, errCode(a))
		}
	}
}
