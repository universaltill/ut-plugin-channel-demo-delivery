//go:build !wasip1

package conformance

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"sort"
	"time"

	"github.com/universaltill/universal-till/sdk/plugin/channel"

	"github.com/universaltill/ut-plugin-channel-demo-delivery/internal/fakeplatform"
)

// AppRoute models the cloud's app-level webhook route
// (`POST /hooks/channel/{plugin_key}/app/{mode}`, ADR-0215 Decision 5,
// ut-cloud internal/channelhook app.go) in the order of work the cloud uses,
// so an adapter and its fake platform can be run through it end to end in
// one process. It is NOT the cloud host: ut-cloud's channelhook tests pin
// the real route. What it adds here is the adapter's side of each rule.
//
//  1. the signature over the raw bytes with the mode's app secret;
//  2. only then the plugin's parse (channel.webhook.ask, no tenant);
//  3. the store id must fit the manifest pattern and appear in the signed body;
//  4. the tenant comes from the host's own CONFIRMED (mode, store_ref)
//     binding, and the tenant's test flag must agree with the mode
//     (Decision 5.6, "tested, not yet a gate" until ADR-0204 is accepted);
//  5. dedupe for 7 days; then the host re-fetches the order (doorbell).
//
// Every refusal is the same Answer (Unauthorized); Reason is for the test's
// own diagnostics and is never part of what a caller would see.
type AppRoute struct {
	Handlers channel.Handlers
	Form     fakeplatform.Form
	// Secrets per mode ("live", "sandbox"); none = fail closed.
	Secrets map[string][]byte
	// Bindings is the host's binding table.
	Bindings []Binding
	// Em is the one connection emulator; the route points it at the resolved
	// connection (account = the mode's API host, store) before a fetch.
	Em *Emulator
	// APIHost per mode.
	APIHost map[string]string
	Now     func() time.Time

	seen map[string]time.Time
	// Store is the cloud's order intake, per tenant and external id.
	Store *OrderStore
}

// Binding is one confirmed (or pending) store binding of a tenant.
type Binding struct {
	Tenant    string
	Mode      string
	StoreRef  string
	Confirmed bool
	// TestShop is the tenant's test flag (ADR-0204): a test shop is served
	// only by the sandbox route, a live shop only by the live route.
	TestShop bool
	// Token is the credential the host holds for this connection.
	Token string
}

// Answer is what the route answers the platform.
type Answer struct {
	Status int
	Body   string
	Reason string // diagnostics only
	Tenant string
	Event  string
	Dup    bool
}

// Unauthorized is the one identical refusal (contract section 11).
const unauthorizedBody = `{"error":"unauthorized"}`

// DedupeWindow is the host's dedupe retention.
const DedupeWindow = 7 * 24 * time.Hour

var storeRefPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func deny(reason string) Answer {
	return Answer{Status: http.StatusUnauthorized, Body: unauthorizedBody, Reason: reason}
}

// Handle runs one delivery through the route.
func (a *AppRoute) Handle(mode string, d fakeplatform.Delivery) Answer {
	if a.seen == nil {
		a.seen = map[string]time.Time{}
	}
	if a.Store == nil {
		a.Store = NewOrderStore()
	}
	secret := a.Secrets[mode]
	if (mode != "live" && mode != "sandbox") || len(secret) == 0 {
		return deny("mode_or_secret")
	}
	if !fakeplatform.Verify(a.Form, secret, d.Header, d.Body) {
		return deny("signature")
	}
	hdr := map[string]string{}
	for k := range d.Header {
		hdr[k] = d.Header.Get(k)
	}
	res := a.Em.Ask(channel.AskWebhook, channel.WebhookInput{Headers: hdr, Body: d.Body})
	if res.Err != nil {
		return Answer{Status: http.StatusServiceUnavailable, Reason: "parse_failed"}
	}
	var w channel.WebhookResult
	dec := json.NewDecoder(bytes.NewReader(res.Answer))
	if err := dec.Decode(&w); err != nil || w.DedupeID == "" || len(w.DedupeID) > 128 {
		return Answer{Status: http.StatusServiceUnavailable, Reason: "bad_answer"}
	}
	if w.OccurredAt != "" {
		if at, err := time.Parse(time.RFC3339, w.OccurredAt); err != nil || a.Now().Sub(at) > DedupeWindow {
			return deny("replay")
		}
	}
	if !storeRefPattern.MatchString(w.StoreRef) || !bytes.Contains(d.Body, []byte(w.StoreRef)) {
		return deny("store_ref")
	}
	var b *Binding
	for i := range a.Bindings {
		if a.Bindings[i].Mode == mode && a.Bindings[i].StoreRef == w.StoreRef {
			b = &a.Bindings[i]
		}
	}
	if b == nil {
		return deny("unknown_store")
	}
	if !b.Confirmed {
		if w.Event == "store_linked" {
			b.Confirmed = true
			return Answer{Status: 200, Tenant: b.Tenant, Event: w.Event}
		}
		return deny("unconfirmed")
	}
	if b.TestShop != (mode == "sandbox") {
		return deny("mode_separation")
	}
	key := b.Tenant + "|" + w.DedupeID
	if at, ok := a.seen[key]; ok && a.Now().Sub(at) < DedupeWindow {
		return Answer{Status: 200, Tenant: b.Tenant, Event: w.Event, Dup: true}
	}
	a.seen[key] = a.Now()
	if w.Event == channel.EventOrderChanged && len(w.ResourceIDs) > 0 {
		a.Fetch(*b, w.ResourceIDs)
	}
	return Answer{Status: 200, Tenant: b.Tenant, Event: w.Event}
}

// Point aims the connection emulator at binding b.
func (a *AppRoute) Point(b Binding) {
	a.Em.Account, a.Em.StoreRef, a.Em.Credential = a.APIHost[b.Mode], b.StoreRef, b.Token
}

// Fetch is the host's doorbell answer: AskFetch on the resolved connection,
// then intake of what it submitted.
func (a *AppRoute) Fetch(b Binding, ids []string) {
	a.Point(b)
	from := len(a.Em.Host.Submitted)
	a.Em.Ask(channel.AskFetch, channel.FetchInput{Event: channel.EventOrderChanged, ResourceIDs: ids})
	a.Intake(b.Tenant, from)
}

// Intake stores every order record submitted since batch index from.
func (a *AppRoute) Intake(tenant string, from int) {
	if a.Store == nil {
		a.Store = NewOrderStore()
	}
	for _, batch := range a.Em.Host.Submitted[from:] {
		for _, raw := range batch.Records {
			a.Store.Put(tenant, raw)
		}
	}
}

// OrderStore is the cloud's idempotent intake as the adapter can observe it:
// one order per (tenant, external_id); a record whose external_version is
// older than the stored one never moves it back (status_not_regressed); an
// identical one is "unchanged".
type OrderStore struct {
	orders    map[string]json.RawMessage
	versions  map[string]string
	Accepted  int
	Unchanged int
	Stale     int
}

// NewOrderStore is empty.
func NewOrderStore() *OrderStore {
	return &OrderStore{orders: map[string]json.RawMessage{}, versions: map[string]string{}}
}

// Put takes one record.
func (s *OrderStore) Put(tenant string, raw json.RawMessage) {
	var id struct {
		ExternalID      string `json:"external_id"`
		ExternalVersion string `json:"external_version"`
	}
	_ = json.Unmarshal(raw, &id)
	k := tenant + "|" + id.ExternalID
	cur, ok := s.versions[k]
	switch {
	case ok && id.ExternalVersion < cur:
		s.Stale++
	case ok && id.ExternalVersion == cur && bytes.Equal(s.orders[k], raw):
		s.Unchanged++
	default:
		s.orders[k], s.versions[k] = append(json.RawMessage(nil), raw...), id.ExternalVersion
		s.Accepted++
	}
}

// Get is a stored order, decoded.
func (s *OrderStore) Get(tenant, externalID string) map[string]any {
	raw, ok := s.orders[tenant+"|"+externalID]
	if !ok {
		return nil
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return m
}

// Count is the number of distinct orders of a tenant.
func (s *OrderStore) Count(tenant string) int {
	n := 0
	keys := make([]string, 0, len(s.orders))
	for k := range s.orders {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if len(k) > len(tenant) && k[:len(tenant)+1] == tenant+"|" {
			n++
		}
	}
	return n
}
