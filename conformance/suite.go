//go:build !wasip1

package conformance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/universaltill/universal-till/sdk/plugin/channel"

	"github.com/universaltill/ut-plugin-channel-demo-delivery/internal/fakeplatform"
)

// Target is a delivery adapter under test. Its platform is this repo's
// fakeplatform; the adapter must speak its API.
type Target struct {
	Handlers channel.Handlers
}

// Tenants of the world every check runs in.
const (
	TenantLive    = "shop-live"    // a production shop, live mode
	TenantTest    = "shop-test"    // a test shop, sandbox mode
	TenantPending = "shop-pending" // a test shop whose binding is not confirmed
)

// World is one run: a live and a sandbox platform environment, each with a
// fresh random webhook secret, the app route, and one connection emulator.
type World struct {
	Clock   *fakeplatform.Clock
	Live    *fakeplatform.Server
	Sandbox *fakeplatform.Server
	Route   *AppRoute
	Em      *Emulator

	liveHooks, sandboxHooks []fakeplatform.Delivery
}

var t0 = time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)

// NewWorld builds a world for one check. stores are seeded in both
// environments: store-1 (bound live to TenantLive and sandbox to TenantTest),
// store-2 (sandbox, pending) and store-3 (unbound).
func NewWorld(t TB, tg Target, form fakeplatform.Form) *World {
	t.Helper()
	w := &World{Clock: fakeplatform.NewClock(t0)}
	stores := []string{"store-1", "store-2", "store-3", "store-live-only", "store-test-only"}
	var err error
	w.Live, err = fakeplatform.New(fakeplatform.Options{Now: w.Clock.Now, Form: form, Stores: stores, Webhooks: func(d fakeplatform.Delivery) { w.liveHooks = append(w.liveHooks, d) }})
	if err != nil {
		t.Fatal(err)
	}
	w.Sandbox, err = fakeplatform.New(fakeplatform.Options{Now: w.Clock.Now, Form: form, Sandbox: true, Stores: stores, Webhooks: func(d fakeplatform.Delivery) { w.sandboxHooks = append(w.sandboxHooks, d) }})
	if err != nil {
		t.Fatal(err)
	}
	liveAPI, _ := w.Live.Hosts()
	sbAPI, _ := w.Sandbox.Hosts()
	mux := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Host == sbAPI {
			w.Sandbox.ServeHTTP(rw, r)
			return
		}
		w.Live.ServeHTTP(rw, r)
	})
	w.Em = NewEmulator(t, tg.Handlers, mux, liveAPI, CredentialHeader, "")
	w.Em.CredentialScheme = CredentialScheme
	w.Route = &AppRoute{Handlers: tg.Handlers, Form: form, Em: w.Em, Now: w.Clock.Now,
		Secrets: map[string][]byte{"live": w.Live.WebhookSecret(), "sandbox": w.Sandbox.WebhookSecret()},
		APIHost: map[string]string{"live": liveAPI, "sandbox": sbAPI},
		Bindings: []Binding{
			{Tenant: TenantLive, Mode: "live", StoreRef: "store-1", Confirmed: true, TestShop: false, Token: w.Live.MintToken()},
			{Tenant: TenantTest, Mode: "sandbox", StoreRef: "store-1", Confirmed: true, TestShop: true, Token: w.Sandbox.MintToken()},
			{Tenant: TenantPending, Mode: "sandbox", StoreRef: "store-2", Confirmed: false, TestShop: true, Token: w.Sandbox.MintToken()},
			// Bindings whose shop flag disagrees with their mode: only the
			// mode-separation rule (Decision 5.6) refuses them.
			{Tenant: TenantLive, Mode: "sandbox", StoreRef: "store-live-only", Confirmed: true, TestShop: false, Token: w.Sandbox.MintToken()},
			{Tenant: TenantTest, Mode: "live", StoreRef: "store-test-only", Confirmed: true, TestShop: true, Token: w.Live.MintToken()},
		}}
	w.Route.Point(w.Route.Bindings[1])
	return w
}

// LiveHooks and SandboxHooks drain the deliveries each environment sent.
func (w *World) LiveHooks() []fakeplatform.Delivery {
	d := w.liveHooks
	w.liveHooks = nil
	return d
}

// SandboxHooks drains the sandbox deliveries.
func (w *World) SandboxHooks() []fakeplatform.Delivery {
	d := w.sandboxHooks
	w.sandboxHooks = nil
	return d
}

// Deliver runs every pending sandbox delivery through the sandbox route.
func (w *World) Deliver() []Answer {
	var out []Answer
	for _, d := range w.SandboxHooks() {
		out = append(out, w.Route.Handle("sandbox", d))
	}
	return out
}

// Op queues one outbox operation on the test shop's connection and drains it.
func (w *World) Op(id, kind string, payload any) channel.Ack {
	w.Route.Point(w.Route.Bindings[1])
	b, _ := json.Marshal(payload)
	ext := ""
	if p, ok := payload.(channel.OrderStatusPayload); ok {
		ext = p.ExternalOrderID
	}
	w.Em.Host.Outbox = append(w.Em.Host.Outbox, channel.OutboxOp{ID: id, Kind: kind, ExternalID: ext, Payload: b})
	from := len(w.Em.Host.Submitted)
	w.Em.Ask(channel.AskOutbox, nil)
	w.Route.Intake(TenantTest, from)
	return w.Em.Host.Acks[id]
}

// Status is a shortcut for an order.status op.
func (w *World) Status(id, order, action string, prep int64, reason string) channel.Ack {
	return w.Op(id, channel.OpOrderStatus, channel.OrderStatusPayload{ExternalOrderID: order, Action: action, PrepMinutes: prep, Reason: reason, OccurredAt: w.Clock.Now().Format(time.RFC3339)})
}

func code(a channel.Ack) string {
	if a.Error == nil {
		return "ok"
	}
	return fmt.Sprintf("%s/%v", a.Error.Code, a.Error.Retryable)
}

type violations []string

func (v *violations) addf(format string, args ...any) { *v = append(*v, fmt.Sprintf(format, args...)) }

// Run is the delivery suite of ADR-0215 Decision 12 (contract 14.9). A case
// that needs another slice skips with the card it waits for; it never passes
// silently.
func Run(t *testing.T, tg Target) {
	report := func(t *testing.T, v []string) {
		t.Helper()
		for _, x := range v {
			t.Error(x)
		}
	}
	for _, form := range []fakeplatform.Form{fakeplatform.FormPrefixed, fakeplatform.FormPlain} {
		t.Run("signature_good_bad_unknown_store_replayed_identical_401/"+form.String(), func(t *testing.T) { report(t, CheckSignatureAndStore(t, tg, form)) })
	}
	t.Run("signature_replay_older_than_dedupe_window", func(t *testing.T) { report(t, CheckStaleReplay(t, tg)) })
	t.Run("mode_separation_tested_not_yet_a_gate", func(t *testing.T) {
		// Decision 5.6 is not in effect until ADR-0204 is accepted: this case
		// runs now (the code path exists) but is documented as "tested, not
		// yet a gate".
		report(t, CheckModeSeparation(t, tg))
	})
	t.Run("host_allowlist_and_token_never_seen", func(t *testing.T) { report(t, CheckHostAllowlist(t, tg)) })
	t.Run("idempotent_intake_duplicate_and_out_of_order", func(t *testing.T) { report(t, CheckIdempotentIntake(t, tg)) })
	t.Run("deadline_platform_auto_reject_at_expiry", func(t *testing.T) { report(t, CheckPlatformExpiry(t, tg)) })
	t.Run("deadline_silent_till_cloud_rejects_before_accept_by", func(t *testing.T) {
		t.Skip("TODO ut-docs#6988 C2a (ut-cloud sweeper): the cloud's own reject at act_by. Adapter side: a reject with the cloud-only reason deadline_expired reaches the platform (src/app TestOrderStatusAnswers).")
	})
	t.Run("auto_accept_only_after_applied", func(t *testing.T) {
		t.Skip("TODO ut-docs#6988 C2a (cloud auto-accept) and T2 (till applied): the adapter only carries the order.")
	})
	t.Run("status_transitions_valid_and_invalid", func(t *testing.T) { report(t, CheckStatusTransitions(t, tg)) })
	t.Run("order_status_ops_per_action", func(t *testing.T) { report(t, CheckPerActionOps(t, tg)) })
	t.Run("availability_and_pause_round_trip", func(t *testing.T) { report(t, CheckPauseRoundTrip(t, tg)) })
	t.Run("scheduled_order_prints_at_scheduled_start_offline", func(t *testing.T) {
		t.Skip("TODO ut-docs#6988 T2 (till timer) and N1-2 e2e: adapter side, scheduled_start_at is carried (src/app TestFetchIsDeterministic).")
	})
	t.Run("unmapped_line_policy", func(t *testing.T) {
		t.Skip("TODO ut-docs#6988 C2a/T2: the unmapped-line policy is a cloud/till setting; the adapter submits every line with its SKU.")
	})
	t.Run("late_cancel_is_a_fact", func(t *testing.T) { report(t, CheckLateCancel(t, tg)) })
	t.Run("refund_dedupe_by_refund_id", func(t *testing.T) { report(t, CheckRefundDedupe(t, tg)) })
	t.Run("menu_upload_async_result_event", func(t *testing.T) { report(t, CheckMenuResult(t, tg)) })
	t.Run("menu_publish_with_modifiers", func(t *testing.T) {
		t.Skip("TODO ut-docs#6994 (MenuSnapshot, channel_menu_read): no menu.publish without the host's snapshot reader; the adapter answers unsupported_op.")
	})
	t.Run("item_without_allergen_declaration_not_published", func(t *testing.T) {
		t.Skip("TODO ut-docs#6994 (menu push and allergen mapping).")
	})
	t.Run("unmappable_allergen_is_allergen_unmapped", func(t *testing.T) {
		t.Skip("TODO ut-docs#6994 (menu push and allergen mapping).")
	})
	t.Run("allergy_note_order_not_auto_accepted", func(t *testing.T) {
		t.Skip("TODO ut-docs#6988 C2a: the cloud judges the note. Adapter side: the note reaches the host as written (src/app TestFetchSubmitsTheContractOrder).")
	})
	t.Run("note_never_logged_and_no_raw_body_persisted", func(t *testing.T) { report(t, CheckNotesAndRawBody(t, tg)) })
	t.Run("notes_sealed_and_erased_at_the_cap_cloud_and_till", func(t *testing.T) {
		t.Skip("TODO ut-docs#6988 C2a/C2b (cloud ledger, sealing, erasure) and T2 (till erasure); e2e in N1-2.")
	})
	t.Run("personal_data_gate_modifier_name_passes", func(t *testing.T) { report(t, CheckPersonalDataGate(t, tg)) })
	t.Run("crash_after_ack_loses_no_order", func(t *testing.T) {
		t.Skip("TODO ut-docs#6993 PR2 (N1-2 e2e): the host writes the event durably before its 2xx; the adapter's parse is stateless.")
	})
	t.Run("parse_failure_answers_non_2xx", func(t *testing.T) { report(t, CheckParseFailure(t, tg)) })
	t.Run("a_400_is_never_success", func(t *testing.T) { report(t, Check400NeverSuccess(t, tg)) })
	t.Run("transport_429_5xx_token_expiry_store_closed", func(t *testing.T) { report(t, CheckTransport(t, tg)) })
}

// CheckSignatureAndStore: a good delivery lands one order for the bound
// tenant; a bad signature, an unknown store and an unconfirmed store are all
// the identical 401; a replay changes nothing.
func CheckSignatureAndStore(t TB, tg Target, form fakeplatform.Form) []string {
	t.Helper()
	var v violations
	w := NewWorld(t, tg, form)
	id := w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	good := w.SandboxHooks()
	if len(good) != 1 {
		return []string{"the platform sent no webhook"}
	}
	if a := w.Route.Handle("sandbox", good[0]); a.Status != 200 || a.Tenant != TenantTest {
		v.addf("a valid delivery must be accepted for the bound test shop, got %d %s", a.Status, a.Reason)
	}
	if o := w.Route.Store.Get(TenantTest, id); o == nil || o["status"] != "new" {
		v.addf("the order was not taken in through the doorbell and fetch: %v", o)
	}
	var refusals []Answer
	w.Sandbox.BadSignatureNext()
	w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	w.Sandbox.WrongStoreNext("store-3")
	w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery", Store: "store-3"})
	w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery", Store: "store-2"})
	for _, d := range w.SandboxHooks() {
		refusals = append(refusals, w.Route.Handle("sandbox", d))
	}
	if len(refusals) != 3 {
		return append(v, fmt.Sprintf("want 3 refused deliveries, got %d", len(refusals)))
	}
	for i, a := range refusals {
		if a.Status != 401 || a.Body != unauthorizedBody {
			v.addf("refusal %d (%s) must be the identical 401, got %d %q", i, a.Reason, a.Status, a.Body)
		}
	}
	if refusals[0].Reason != "signature" || refusals[1].Reason != "unknown_store" || refusals[2].Reason != "unconfirmed" {
		v.addf("refused for the wrong reasons: %s %s %s", refusals[0].Reason, refusals[1].Reason, refusals[2].Reason)
	}
	before := w.Route.Store.Accepted
	if a := w.Route.Handle("sandbox", good[0]); a.Status != 200 || !a.Dup || w.Route.Store.Accepted != before {
		v.addf("a replay inside the dedupe window must change nothing: %+v", a)
	}
	if n := w.Route.Store.Count(TenantTest); n != 1 {
		v.addf("one order, got %d", n)
	}
	return v
}

// CheckStaleReplay: a captured delivery replayed after the dedupe window has
// passed is refused with the identical 401 (the platform documents no
// timestamp in the signature, so the event's own time is the only bound), and
// changes nothing.
func CheckStaleReplay(t TB, tg Target) []string {
	t.Helper()
	var v violations
	w := NewWorld(t, tg, fakeplatform.FormPrefixed)
	w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	hooks := w.SandboxHooks()
	if len(hooks) != 1 {
		return []string{"the platform sent no webhook"}
	}
	if a := w.Route.Handle("sandbox", hooks[0]); a.Status != 200 || a.Dup {
		return []string{fmt.Sprintf("the first delivery must be taken in, got %+v", a)}
	}
	accepted := w.Route.Store.Accepted
	w.Clock.Advance(DedupeWindow + time.Minute)
	a := w.Route.Handle("sandbox", hooks[0])
	if a.Status != 401 || a.Body != unauthorizedBody {
		v.addf("a replay older than the dedupe window must be the identical 401, got %d %q", a.Status, a.Body)
	}
	if w.Route.Store.Accepted != accepted {
		v.addf("a stale replay must have no second effect")
	}
	return v
}

// CheckModeSeparation: the sandbox route never resolves a live shop's store
// and the live route never a test shop's; a sandbox connection's requests
// reach only sandbox hosts; a live secret never verifies on the sandbox route.
func CheckModeSeparation(t TB, tg Target) []string {
	t.Helper()
	var v violations
	w := NewWorld(t, tg, fakeplatform.FormPrefixed)
	w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery", Store: "store-live-only"})
	for _, d := range w.SandboxHooks() {
		if a := w.Route.Handle("sandbox", d); a.Status != 401 || a.Reason != "mode_separation" {
			v.addf("a sandbox delivery for a live shop must be refused (401), got %d %s", a.Status, a.Reason)
		}
	}
	w.Live.NewOrder(fakeplatform.OrderSpec{Service: "delivery", Store: "store-test-only"})
	for _, d := range w.LiveHooks() {
		if a := w.Route.Handle("live", d); a.Status != 401 || a.Reason != "mode_separation" {
			v.addf("a live delivery for a test shop must be refused (401), got %d %s", a.Status, a.Reason)
		}
	}
	w.Live.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	for _, d := range w.LiveHooks() {
		if a := w.Route.Handle("sandbox", d); a.Status != 401 {
			v.addf("a live-signed delivery must not verify on the sandbox route, got %d", a.Status)
		}
	}
	if w.Route.Store.Count(TenantLive) != 0 || w.Route.Store.Count(TenantTest) != 0 {
		v.addf("a refused delivery stored an order")
	}
	id := w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	w.Deliver()
	sb := w.Route.APIHost["sandbox"]
	for _, s := range w.Em.Seen() {
		if u, err := url.Parse(s.URL); err != nil || u.Hostname() != sb {
			v.addf("a test shop's connection reached %s (only %s is allowed)", s.URL, sb)
		}
	}
	if w.Route.Store.Get(TenantTest, id) == nil {
		v.addf("the test shop's own order did not arrive")
	}
	return v
}

// everything runs every ask of the adapter once against the test shop's
// connection, with orders in several states.
func everything(w *World) {
	id := w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery", WithModifiers: true, WithNote: true, LineNote: "Invented line note"})
	w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "collection", Scheduled: true})
	w.Deliver()
	w.Route.Point(w.Route.Bindings[1])
	w.Em.Ask(channel.AskConnectTest, nil)
	w.Em.Ask(channel.AskRegister, channel.RegisterInput{CallbackURL: "https://cloud.invalid/hooks/channel/x/app/sandbox", StoreRef: "store-1"})
	w.Em.Ask(channel.AskTick, nil)
	w.Status("e1", id, "accept", 20, "")
	w.Status("e2", id, "ready", 0, "")
	w.Op("e3", channel.OpServiceSet, map[string]string{"state": "paused"})
	w.Op("e4", channel.OpServiceSet, map[string]string{"state": "open"})
}

// CheckHostAllowlist: every request stays on {account} under the bound
// store; the adapter never sets the credential header; the token never
// appears in anything the adapter produced.
func CheckHostAllowlist(t TB, tg Target) []string {
	t.Helper()
	var v violations
	w := NewWorld(t, tg, fakeplatform.FormPrefixed)
	everything(w)
	sb := w.Route.APIHost["sandbox"]
	for _, s := range w.Em.Seen() {
		u, err := url.Parse(s.URL)
		if s.Denied || err != nil || u.Hostname() != sb {
			v.addf("request left the connection's account: %s %s", s.Method, s.URL)
			continue
		}
		if p := u.EscapedPath(); p != "/v1/stores/store-1" && !strings.HasPrefix(p, "/v1/stores/store-1/") {
			v.addf("request outside the bound store: %s", s.URL)
		}
		for k := range s.Header {
			if strings.EqualFold(k, CredentialHeader) || strings.EqualFold(k, "cookie") {
				v.addf("the adapter set %s itself", k)
			}
		}
		if s.Method == "DELETE" {
			v.addf("the adapter deleted: %s", s.URL)
		}
	}
	tok := w.Em.Credential
	if strings.Contains(dump(w), tok) {
		v.addf("the connection's token appeared in the adapter's output")
	}
	return v
}

// dump is everything the adapter produced: records, logs, cursors, acks.
func dump(w *World) string {
	b, _ := json.Marshal(struct {
		S []channel.SubmittedBatch
		L []channel.LogLine
		C map[string][]byte
		A map[string]channel.Ack
	}{w.Em.Host.Submitted, w.Em.Host.Logs, w.Em.Host.Cursors, w.Em.Host.Acks})
	return string(b)
}

// CheckIdempotentIntake: a duplicate delivery makes one order; events
// delivered newest first never move it back.
func CheckIdempotentIntake(t TB, tg Target) []string {
	t.Helper()
	var v violations
	w := NewWorld(t, tg, fakeplatform.FormPrefixed)
	id := w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	w.Sandbox.DuplicateWebhook()
	ans := w.Deliver()
	if len(ans) != 2 || !ans[1].Dup {
		v.addf("the platform's retry (same event, new sequence) must be a duplicate: %+v", ans)
	}
	w.Status("i1", id, "accept", 15, "")
	w.Sandbox.OutOfOrderEvents(id, "preparing", "ready")
	w.Deliver()
	if o := w.Route.Store.Get(TenantTest, id); o == nil || o["status"] != "ready" {
		v.addf("after out-of-order events the order must show the platform's latest state, got %v", o)
	}
	if w.Route.Store.Count(TenantTest) != 1 {
		v.addf("one order, got %d", w.Route.Store.Count(TenantTest))
	}
	before := w.Route.Store.Accepted
	w.Route.Fetch(w.Route.Bindings[1], []string{id})
	if w.Route.Store.Accepted != before {
		v.addf("a re-fetch of an unchanged order must be byte-identical (unchanged)")
	}
	return v
}

// CheckPlatformExpiry: accept_window(N s) with a real auto-reject at expiry.
func CheckPlatformExpiry(t TB, tg Target) []string {
	t.Helper()
	var v violations
	w := NewWorld(t, tg, fakeplatform.FormPrefixed)
	w.Sandbox.SetAcceptWindow(60 * time.Second)
	id := w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	w.Deliver()
	if o := w.Route.Store.Get(TenantTest, id); o == nil || o["delivery"].(map[string]any)["accept_by"] != t0.Add(time.Minute).Format(time.RFC3339) {
		v.addf("accept_by must carry the platform's deadline: %v", o)
	}
	w.Clock.Advance(60 * time.Second)
	w.Sandbox.Expire()
	w.Deliver()
	if o := w.Route.Store.Get(TenantTest, id); o == nil || o["status"] != "rejected" {
		v.addf("an order the platform expired must be reported ended (rejected), got %v", o)
	}
	if a := w.Status("x1", id, "accept", 10, ""); code(a) != "window_expired/false" {
		v.addf("an accept after the platform's expiry must be window_expired, got %s", code(a))
	}
	return v
}

// CheckStatusTransitions through the platform's own machine.
func CheckStatusTransitions(t TB, tg Target) []string {
	t.Helper()
	var v violations
	w := NewWorld(t, tg, fakeplatform.FormPrefixed)
	id := w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	w.Deliver()
	steps := []struct {
		op, action string
		prep       int64
		reason     string
		want       string
	}{
		{"s1", "ready", 0, "", "invalid_transition/false"},
		{"s2", "accept", 20, "", "ok"},
		{"s3", "accept", 20, "", "already_in_state/false"},
		{"s4", "prep_time", 25, "", "ok"},
		{"s5", "preparing", 0, "", "ok"},
		{"s6", "reject", 0, "busy", "invalid_transition/false"},
		{"s7", "ready", 0, "", "ok"},
		{"s8", "collected", 0, "", "ok"},
	}
	for _, s := range steps {
		if got := code(w.Status(s.op, id, s.action, s.prep, s.reason)); got != s.want {
			v.addf("%s %s: want %s, got %s", s.op, s.action, s.want, got)
		}
	}
	if o := w.Route.Store.Get(TenantTest, id); o == nil || o["status"] != "preparing" {
		// the last refusal (s6) re-submitted the platform's truth
		v.addf("after a refused transition the platform's state is re-submitted, got %v", o)
	}
	id2 := w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	w.Deliver()
	w.Status("c1", id2, "accept", 10, "")
	w.Sandbox.ConflictNext()
	if got := code(w.Status("c2", id2, "ready", 0, "")); got != "invalid_transition/false" {
		v.addf("409_bad_transition: want invalid_transition, got %s", got)
	}
	if code(w.Status("c3", id2, "reject", 0, "busy")) != "invalid_transition/false" {
		v.addf("reject after accept must be refused")
	}
	id3 := w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	w.Deliver()
	if got := code(w.Status("r1", id3, "reject", 0, "item_unavailable")); got != "ok" || w.Sandbox.OrderStatus(id3) != "rejected" {
		v.addf("reject from new: %s %s", got, w.Sandbox.OrderStatus(id3))
	}
	return v
}

// CheckPerActionOps: two ops of one order (accept, ready) are separate
// operations, each performed once under its own id.
func CheckPerActionOps(t TB, tg Target) []string {
	t.Helper()
	var v violations
	w := NewWorld(t, tg, fakeplatform.FormPrefixed)
	id := w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	w.Deliver()
	w.Route.Point(w.Route.Bindings[1])
	for _, p := range []struct{ id, action string }{{"op-accept", "accept"}, {"op-ready", "ready"}} {
		b, _ := json.Marshal(channel.OrderStatusPayload{ExternalOrderID: id, Action: p.action, PrepMinutes: 15, OccurredAt: t0.Format(time.RFC3339)})
		w.Em.Host.Outbox = append(w.Em.Host.Outbox, channel.OutboxOp{ID: p.id, Kind: channel.OpOrderStatus, ExternalID: id, Payload: b})
	}
	w.Em.Ask(channel.AskOutbox, nil)
	for _, op := range []string{"op-accept", "op-ready"} {
		if a, ok := w.Em.Host.Acks[op]; !ok || a.Error != nil {
			v.addf("%s: %v %s", op, ok, code(a))
		}
	}
	if w.Sandbox.OrderStatus(id) != "ready" || w.Sandbox.StatusCalls(id) != 2 {
		v.addf("both actions must reach the platform once each: %s, %d calls", w.Sandbox.OrderStatus(id), w.Sandbox.StatusCalls(id))
	}
	return v
}

// CheckPauseRoundTrip: service.set pauses and resumes the platform store;
// availability.set (not declared) is unsupported_op.
func CheckPauseRoundTrip(t TB, tg Target) []string {
	t.Helper()
	var v violations
	w := NewWorld(t, tg, fakeplatform.FormPrefixed)
	if got := code(w.Op("p1", channel.OpServiceSet, map[string]string{"state": "paused", "reason": "till_offline"})); got != "ok" || w.Sandbox.StoreState("store-1") != "paused" {
		v.addf("pause: %s, store %s", got, w.Sandbox.StoreState("store-1"))
	}
	if w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery"}) != "" {
		v.addf("a paused store must take no orders")
	}
	if got := code(w.Op("p2", channel.OpServiceSet, map[string]string{"state": "open"})); got != "ok" || w.Sandbox.StoreState("store-1") != "open" {
		v.addf("resume: %s", got)
	}
	if got := code(w.Op("p3", channel.OpAvailabilitySet, map[string]any{"items": []any{}})); got != "unsupported_op/false" {
		v.addf("availability.set is not declared: want unsupported_op, got %s", got)
	}
	return v
}

// CheckLateCancel: the platform's cancel after accept arrives as a fact.
func CheckLateCancel(t TB, tg Target) []string {
	t.Helper()
	var v violations
	w := NewWorld(t, tg, fakeplatform.FormPrefixed)
	id := w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	w.Deliver()
	w.Status("l1", id, "accept", 10, "")
	w.Status("l2", id, "preparing", 0, "")
	w.Sandbox.CancelAfterAccept(id)
	w.Deliver()
	if o := w.Route.Store.Get(TenantTest, id); o == nil || o["status"] != "cancelled" {
		v.addf("cancel_after_accept must reach the host as cancelled, got %v", o)
	}
	if len(w.Em.Host.Outbox) != 0 {
		v.addf("the adapter must not answer a platform cancel with its own operation")
	}
	return v
}

// CheckRefundDedupe: the platform's retried refund webhook (new event id,
// same refund id) is one event.
func CheckRefundDedupe(t TB, tg Target) []string {
	t.Helper()
	var v violations
	w := NewWorld(t, tg, fakeplatform.FormPrefixed)
	id := w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	w.Deliver()
	rid := w.Sandbox.PartnerRefund(id, 200)
	w.Sandbox.RepeatRefund(id, rid)
	ans := w.Deliver()
	if len(ans) != 2 || ans[0].Dup || !ans[1].Dup {
		v.addf("partner_refund twice must be one event: %+v", ans)
	}
	if o := w.Route.Store.Get(TenantTest, id); o == nil || o["refund_total_minor"] != float64(200) || o["status"] != "partially_refunded" {
		v.addf("the refund must be on the order: %v", o)
	}
	return v
}

// CheckMenuResult: menu_upload_async_with_result(ok|error) arrives as the
// neutral menu_result event.
func CheckMenuResult(t TB, tg Target) []string {
	t.Helper()
	var v violations
	w := NewWorld(t, tg, fakeplatform.FormPrefixed)
	for _, res := range []string{"ok", "error"} {
		w.Sandbox.MenuResultNext(res)
		req := httptest.NewRequest("PUT", "/v1/stores/store-1/menu", strings.NewReader(`{}`))
		req.Host, _ = w.Sandbox.Hosts()
		req.Header.Set("Authorization", "Bearer "+w.Sandbox.MintToken())
		w.Sandbox.ServeHTTP(httptest.NewRecorder(), req)
		for _, a := range w.Deliver() {
			if a.Status != 200 || a.Event != "menu_result" {
				v.addf("menu result %s: %+v", res, a)
			}
		}
	}
	return v
}

// contact are the invented contact values the platform holds.
var contact = []string{"Invented Person", "+440000000000", "Invented Street"}

// CheckNotesAndRawBody: the note and the contact data never reach a log, a
// cursor or an ack; the webhook ask persists nothing.
func CheckNotesAndRawBody(t TB, tg Target) []string {
	t.Helper()
	var v violations
	w := NewWorld(t, tg, fakeplatform.FormPrefixed)
	note := "Invented allergy note: sesame, call 07000 000000"
	id := w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery", Note: note, LineNote: "Invented line note"})
	hooks := w.SandboxHooks()
	sub, cur := len(w.Em.Host.Submitted), len(w.Em.Host.Cursors)
	hdr := map[string]string{}
	for k := range hooks[0].Header {
		hdr[k] = hooks[0].Header.Get(k)
	}
	w.Em.Ask(channel.AskWebhook, channel.WebhookInput{Headers: hdr, Body: hooks[0].Body})
	if len(w.Em.Host.Submitted) != sub || len(w.Em.Host.Cursors) != cur || len(w.Em.Seen()) != 0 {
		v.addf("the webhook ask must persist nothing and call nothing (no raw body at rest)")
	}
	w.Route.Handle("sandbox", hooks[0])
	everything(w)
	w.Status("n1", id, "accept", 10, "")
	if o := w.Route.Store.Get(TenantTest, id); o == nil || o["note"] != note {
		v.addf("the note must reach the host as written (it seals it), got %v", o)
	}
	b, _ := json.Marshal(struct {
		L []channel.LogLine
		C map[string][]byte
		A map[string]channel.Ack
	}{w.Em.Host.Logs, w.Em.Host.Cursors, w.Em.Host.Acks})
	for _, s := range append([]string{"sesame", "Invented line note", "cloud.invalid"}, contact...) {
		if strings.Contains(string(b), s) {
			v.addf("%q appeared in a log, cursor or ack", s)
		}
	}
	return v
}

// gateKeys are the personal-data keys of contract 9.3 (the gate checks keys).
var gateKeys = map[string]bool{"name": true, "first_name": true, "last_name": true, "email": true, "phone": true, "address": true,
	"address1": true, "address2": true, "street": true, "postcode": true, "zip": true, "customer_name": true, "contact": true}

// CheckPersonalDataGate: every submitted record passes the 9.3 key gate,
// where `name` is allowed only on lines[] and lines[].modifiers[], and no
// contact value appears anywhere.
func CheckPersonalDataGate(t TB, tg Target) []string {
	t.Helper()
	var v violations
	w := NewWorld(t, tg, fakeplatform.FormPrefixed)
	everything(w)
	sawModifier := false
	for _, b := range w.Em.Host.Submitted {
		for _, raw := range b.Records {
			var m any
			_ = json.Unmarshal(raw, &m)
			walk(m, "", func(path, key string) {
				if !gateKeys[key] {
					return
				}
				if key == "name" && (path == "lines[]" || path == "lines[].modifiers[]") {
					if path == "lines[].modifiers[]" {
						sawModifier = true
					}
					return
				}
				v.addf("personal-data key %q at %q", key, path)
			})
			for _, c := range append([]string{"customer"}, contact...) {
				if strings.Contains(string(raw), c) {
					v.addf("%q in a submitted record", c)
				}
			}
		}
	}
	if !sawModifier {
		v.addf("no record carried a modifier name: the 9.3 exemption was not exercised")
	}
	return v
}

func walk(n any, path string, f func(path, key string)) {
	switch x := n.(type) {
	case map[string]any:
		for k, c := range x {
			f(path, k)
			p := k
			if path != "" {
				p = path + "." + k
			}
			walk(c, p, f)
		}
	case []any:
		for _, c := range x {
			walk(c, path+"[]", f)
		}
	}
}

// CheckParseFailure: a validly signed body the adapter cannot parse is a
// non-2xx (the platform retries), and nothing is stored.
func CheckParseFailure(t TB, tg Target) []string {
	t.Helper()
	var v violations
	w := NewWorld(t, tg, fakeplatform.FormPrefixed)
	for _, body := range []string{`{"event":"order.placed","store_id":"store-1"}`, `not json`, `{"event_id":"e1","event":"order.placed","store_id":"store-1","order_id":"../../x"}`} {
		h := http.Header{}
		h.Set(fakeplatform.SequenceHeader, "seq-parse")
		h.Set(fakeplatform.SignatureHeader, fakeplatform.Sign(fakeplatform.FormPrefixed, w.Sandbox.WebhookSecret(), "seq-parse", []byte(body)))
		if a := w.Route.Handle("sandbox", fakeplatform.Delivery{Header: h, Body: []byte(body)}); a.Status >= 200 && a.Status < 300 {
			v.addf("an unparseable verified body %q must not be acknowledged, got %d", body, a.Status)
		}
	}
	if w.Route.Store.Count(TenantTest) != 0 {
		v.addf("nothing may be stored from an unparseable body")
	}
	return v
}

// Check400NeverSuccess: a bare 400 is a non-retryable failure.
func Check400NeverSuccess(t TB, tg Target) []string {
	t.Helper()
	var v violations
	w := NewWorld(t, tg, fakeplatform.FormPrefixed)
	id := w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	w.Deliver()
	w.Sandbox.BadRequestNext()
	a := w.Status("b1", id, "accept", 10, "")
	if a.Error == nil || a.Error.Retryable || a.Error.Code == "already_in_state" {
		v.addf("a 400 must be a non-retryable failure, got %s", code(a))
	}
	return v
}

// CheckTransport: 429_with_retry_after, 5xx_then_ok, token_expiry,
// store_closed.
func CheckTransport(t TB, tg Target) []string {
	t.Helper()
	var v violations
	w := NewWorld(t, tg, fakeplatform.FormPrefixed)
	id := w.Sandbox.NewOrder(fakeplatform.OrderSpec{Service: "delivery"})
	w.Deliver()
	w.Sandbox.RateLimitNext(MaxAttempts, 30)
	if got := code(w.Status("t1", id, "accept", 10, "")); got != "rate_limited/true" {
		v.addf("429 past the host's retries: want rate_limited/true, got %s", got)
	}
	w.Sandbox.FailNext(1)
	if got := code(w.Status("t2", id, "accept", 10, "")); got != "channel_error/true" {
		v.addf("5xx: want channel_error/true, got %s", got)
	}
	if got := code(w.Status("t3", id, "accept", 10, "")); got != "ok" {
		v.addf("5xx then ok: %s", got)
	}
	w.Sandbox.ExpireTokens()
	if got := code(w.Status("t4", id, "ready", 0, "")); got != "unauthorized/true" {
		v.addf("token_expiry: want unauthorized/true, got %s", got)
	}
	w.Route.Bindings[1].Token = w.Sandbox.MintToken() // the host refreshes
	if got := code(w.Status("t5", id, "ready", 0, "")); got != "ok" {
		v.addf("after the host's refresh: %s", got)
	}
	w.Sandbox.CloseStore("store-1")
	if got := code(w.Status("t6", id, "collected", 0, "")); got != "store_closed/false" {
		v.addf("store_closed: %s", got)
	}
	return v
}
