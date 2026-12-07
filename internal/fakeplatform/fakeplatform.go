// Package fakeplatform is an invented food-delivery platform for tests: an
// http.Handler that plays the platform's API host and auth host in the test
// process, plus the platform's outgoing webhooks, handed to a callback (no
// network). It implements every scenario trigger of ADR-0215 Decision 12.
//
// Nothing here is a real platform's API: names, paths and fields are made
// up, neutral, and live under the reserved .example TLD (RFC 2606). The
// webhook secret, the client credentials and every token are generated per
// run with crypto/rand; none is ever a constant, a file or a fixture.
//
// The platform holds invented customer contact data (name, phone, address)
// under each order's "customer" object, so an adapter that decodes it can be
// caught; a webhook is a doorbell and carries no order content at all.
package fakeplatform

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Hosts of the two environments (manifest channel.hosts).
const (
	APIHost         = "api.demo-delivery.example"
	AuthHost        = "auth.demo-delivery.example"
	SandboxAPIHost  = "api.sandbox.demo-delivery.example"
	SandboxAuthHost = "auth.sandbox.demo-delivery.example"
)

// DefaultStore is the store every new Server is seeded with; OtherStore is a
// second store of the same platform (another restaurant).
const (
	DefaultStore = "store-1"
	OtherStore   = "store-2"
)

// DefaultAcceptWindow is the platform's own time to accept an ASAP order.
const DefaultAcceptWindow = 10 * time.Minute

// TokenLifetime is how long an access token lives.
const TokenLifetime = 300 * time.Second

// Webhook events (body field "event").
const (
	EventOrderPlaced    = "order.placed"
	EventOrderStatus    = "order.status_changed"
	EventOrderCancelled = "order.cancelled"
	EventOrderRefunded  = "order.refunded"
	EventMenuResult     = "menu.upload_result"
	EventStoreLinked    = "store.linked"
)

// RejectReasons is the platform's closed reject vocabulary.
var RejectReasons = map[string]bool{"busy": true, "item_unavailable": true, "closing_early": true, "other": true, "pos_offline": true, "order_invalid": true}

// CancelReasons is the platform's closed cancel vocabulary.
var CancelReasons = map[string]bool{"store_cancelled": true, "item_unavailable": true, "other": true}

// Clock is a manual clock for tests (no time.Sleep anywhere).
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

// NewClock starts a clock at t.
func NewClock(t time.Time) *Clock { return &Clock{t: t.UTC()} }

// Now is the current time.
func (c *Clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }

// Advance moves the clock forward.
func (c *Clock) Advance(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// Delivery is one outgoing webhook request.
type Delivery struct {
	Header http.Header
	Body   []byte
}

// Event is a webhook body: a doorbell naming what changed, never the order.
type Event struct {
	EventID    string `json:"event_id"`
	Event      string `json:"event"`
	StoreID    string `json:"store_id"`
	OrderID    string `json:"order_id,omitempty"`
	Status     string `json:"status,omitempty"`
	RefundID   string `json:"refund_id,omitempty"`
	UploadID   string `json:"upload_id,omitempty"`
	Result     string `json:"result,omitempty"`
	OccurredAt string `json:"occurred_at"`
}

// Options configure a Server.
type Options struct {
	// Now is the clock (required for deterministic tests; time.Now if nil).
	Now func() time.Time
	// Form is the webhook signature form.
	Form Form
	// Sandbox makes the server play the sandbox hosts instead of the live ones.
	Sandbox bool
	// Webhooks receives every outgoing webhook (nil = dropped).
	Webhooks func(Delivery)
	// Stores seeds the stores (default DefaultStore and OtherStore).
	Stores []string
}

// Server is one platform environment.
type Server struct {
	mu       sync.Mutex
	now      func() time.Time
	form     Form
	api      string
	auth     string
	sink     func(Delivery)
	secret   []byte
	clientID string
	clientSe string
	tokens   map[string]time.Time // token -> expiry

	window time.Duration
	stores map[string]*store
	orders map[string]*Order
	nextID int
	seq    int
	idem   map[string]idemAnswer
	calls  map[string]int
	last   *Delivery

	// one-shot or counted triggers
	badSig     bool
	wrongStore string
	conflict   bool
	rateN      int
	retryAfter int
	failN      int
	badReq     bool
	menuResult string
}

type store struct {
	ID    string
	Name  string
	State string // open | paused | closed
}

type idemAnswer struct {
	code int
	body []byte
}

// Order is the platform's own order (its wire shape).
type Order struct {
	ID           string   `json:"id"`
	StoreID      string   `json:"store_id"`
	DisplayID    string   `json:"display_id"`
	Status       string   `json:"status"`
	PlacedAt     string   `json:"placed_at"`
	UpdatedAt    string   `json:"updated_at"`
	Version      int      `json:"version"`
	Service      string   `json:"service"`
	ASAP         bool     `json:"asap"`
	ScheduledFor string   `json:"scheduled_for"`
	AcceptBy     string   `json:"accept_by"`
	PrepMinutes  int      `json:"prep_minutes"`
	Currency     string   `json:"currency"`
	Items        []Item   `json:"items"`
	Note         string   `json:"note"`
	DeliveryFee  int64    `json:"delivery_fee"`
	DeliveryTax  int64    `json:"delivery_fee_tax_bp"`
	Tip          int64    `json:"tip"`
	Fees         []Fee    `json:"fees"`
	Total        int64    `json:"total"`
	CourierRef   string   `json:"courier_ref"`
	PickupCode   string   `json:"pickup_code"`
	Refunds      []Refund `json:"refunds"`
	RejectReason string   `json:"reject_reason,omitempty"`
	CancelReason string   `json:"cancel_reason,omitempty"`
	Customer     Customer `json:"customer"`
}

// Item is an order line; UnitPrice excludes modifiers.
type Item struct {
	ID        string     `json:"id"`
	PLU       string     `json:"plu"`
	Name      string     `json:"name"`
	Quantity  int64      `json:"quantity"`
	UnitPrice int64      `json:"unit_price"`
	TaxRateBP int64      `json:"tax_rate_bp"`
	Modifiers []Modifier `json:"modifiers"`
	Note      string     `json:"note"`
}

// Modifier is a chosen option, priced per unit of its line.
type Modifier struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Quantity int64  `json:"quantity"`
	Price    int64  `json:"price"`
}

// Fee is a platform fee, outside the total.
type Fee struct {
	Kind   string `json:"kind"`
	Amount int64  `json:"amount"`
}

// Refund is a partner-fault refund (money only).
type Refund struct {
	RefundID string `json:"refund_id"`
	Amount   int64  `json:"amount"`
}

// Customer is invented contact data. An adapter must never decode it.
type Customer struct {
	Name    string `json:"name"`
	Phone   string `json:"phone"`
	Address string `json:"address"`
}

func random(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("fakeplatform: crypto/rand: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// New starts a platform with fresh random credentials.
func New(o Options) (*Server, error) {
	if o.Now == nil {
		o.Now = func() time.Time { return time.Now().UTC() }
	}
	s := &Server{now: o.Now, form: o.Form, api: APIHost, auth: AuthHost, sink: o.Webhooks,
		tokens: map[string]time.Time{}, window: DefaultAcceptWindow, stores: map[string]*store{},
		orders: map[string]*Order{}, idem: map[string]idemAnswer{}, calls: map[string]int{}}
	if o.Sandbox {
		s.api, s.auth = SandboxAPIHost, SandboxAuthHost
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	// Hex text, not raw bytes: a partner secret must survive a Key Vault
	// entry / secret file (no CR, LF or NUL). Entropy is still 256 bits.
	s.secret = []byte(hex.EncodeToString(secret))
	s.clientID, s.clientSe = "client-"+random(8), random(24)
	ids := o.Stores
	if len(ids) == 0 {
		ids = []string{DefaultStore, OtherStore}
	}
	for i, id := range ids {
		s.stores[id] = &store{ID: id, Name: fmt.Sprintf("Demo Kitchen %d", i+1), State: "open"}
	}
	return s, nil
}

// WebhookSecret is this run's webhook secret (a copy). The test hands it to
// the host emulator; it is never written anywhere.
func (s *Server) WebhookSecret() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.secret...)
}

// ClientCredentials are this run's partner client id and secret.
func (s *Server) ClientCredentials() (id, secret string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clientID, s.clientSe
}

// APIHost and AuthHost of this environment.
func (s *Server) Hosts() (api, auth string) { return s.api, s.auth }

// MintToken issues a token as the token endpoint would (the host's job).
func (s *Server) MintToken() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mintLocked()
}

func (s *Server) mintLocked() string {
	t := "tok-" + random(16)
	s.tokens[t] = s.now().Add(TokenLifetime)
	return t
}

func (s *Server) ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// ---- triggers (ADR-0215 Decision 12) ----

// OrderSpec is new_order(asap|scheduled, service, with_modifiers, with_note).
type OrderSpec struct {
	Store         string // default DefaultStore
	Scheduled     bool
	Service       string // delivery | collection
	WithModifiers bool
	WithNote      bool
	// Note overrides the invented note text (WithNote is implied).
	Note string
	// LineNote is an optional note on the first line.
	LineNote string
	// BadTotal makes the platform's total disagree with its lines.
	BadTotal bool
}

// NewOrder places an order and sends order.placed. It returns "" when the
// store does not take orders (closed or paused).
func (s *Server) NewOrder(sp OrderSpec) string {
	s.mu.Lock()
	if sp.Store == "" {
		sp.Store = DefaultStore
	}
	st, ok := s.stores[sp.Store]
	if !ok || st.State != "open" {
		s.mu.Unlock()
		return ""
	}
	s.nextID++
	now := s.now()
	o := &Order{ID: fmt.Sprintf("ord-%d", s.nextID), StoreID: sp.Store, DisplayID: fmt.Sprintf("D-%04d", s.nextID),
		Status: "placed", PlacedAt: s.ts(now), Service: sp.Service, ASAP: !sp.Scheduled, AcceptBy: s.ts(now.Add(s.window)),
		Currency: "GBP", DeliveryTax: 2000, Fees: []Fee{{Kind: "bag", Amount: 10}}, Tip: 100,
		CourierRef: "courier-" + strconv.Itoa(s.nextID), PickupCode: fmt.Sprintf("%04d", 1000+s.nextID),
		Customer: Customer{Name: "Invented Person", Phone: "+440000000000", Address: "1 Invented Street"}}
	if sp.Service == "delivery" {
		o.DeliveryFee = 250
	}
	if sp.Scheduled {
		o.ScheduledFor = s.ts(now.Add(2 * time.Hour))
	}
	o.Items = []Item{{ID: "ln-1", PLU: "SKU-BURGER", Name: "Burger", Quantity: 2, UnitPrice: 850, TaxRateBP: 2000},
		{ID: "ln-2", PLU: "SKU-FRIES", Name: "Fries", Quantity: 1, UnitPrice: 300, TaxRateBP: 2000}}
	if sp.WithModifiers {
		o.Items[0].Modifiers = []Modifier{{ID: "mod-cheese", Name: "Extra cheese", Quantity: 1, Price: 100}, {ID: "mod-noonion", Name: "No onion", Quantity: 1, Price: 0}}
	}
	if sp.WithNote || sp.Note != "" {
		o.Note = "Invented note: no nuts please"
		if sp.Note != "" {
			o.Note = sp.Note
		}
	}
	o.Items[0].Note = sp.LineNote
	o.Total = o.DeliveryFee
	for _, it := range o.Items {
		unit := it.UnitPrice
		for _, m := range it.Modifiers {
			unit += m.Price * m.Quantity
		}
		o.Total += unit * it.Quantity
	}
	if sp.BadTotal {
		o.Total++
	}
	s.touch(o)
	s.orders[o.ID] = o
	s.emitLocked(Event{Event: EventOrderPlaced, StoreID: o.StoreID, OrderID: o.ID})
	s.mu.Unlock()
	return o.ID
}

func (s *Server) touch(o *Order) {
	o.Version++
	o.UpdatedAt = s.ts(s.now())
}

// emitLocked signs and hands one webhook to the sink.
func (s *Server) emitLocked(ev Event) {
	if ev.EventID == "" {
		s.seq++
		ev.EventID = fmt.Sprintf("evt-%d", s.seq)
	}
	if ev.OccurredAt == "" {
		ev.OccurredAt = s.ts(s.now())
	}
	if s.wrongStore != "" {
		ev.StoreID, s.wrongStore = s.wrongStore, ""
	}
	body, _ := json.Marshal(ev)
	s.sendLocked(body)
}

func (s *Server) sendLocked(body []byte) {
	s.seq++
	seqID := fmt.Sprintf("seq-%d-%s", s.seq, random(4))
	secret := s.secret
	if s.badSig {
		secret, s.badSig = []byte("not-the-secret-"+random(8)), false
	}
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set(SequenceHeader, seqID)
	h.Set(SignatureHeader, Sign(s.form, secret, seqID, body))
	d := Delivery{Header: h, Body: body}
	s.last = &d
	if s.sink != nil {
		sink := s.sink
		s.mu.Unlock()
		sink(d)
		s.mu.Lock()
	}
}

// DuplicateWebhook re-sends the last delivery: the same event, a new
// sequence id (a platform retry).
func (s *Server) DuplicateWebhook() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last != nil {
		s.sendLocked(append([]byte(nil), s.last.Body...))
	}
}

// OutOfOrderEvents moves the order through the given statuses and delivers
// their webhooks newest first.
func (s *Server) OutOfOrderEvents(orderID string, statuses ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.orders[orderID]
	if o == nil {
		return
	}
	var evs []Event
	for _, st := range statuses {
		o.Status = st
		s.touch(o)
		s.seq++
		evs = append(evs, Event{EventID: fmt.Sprintf("evt-%d", s.seq), Event: EventOrderStatus, StoreID: o.StoreID, OrderID: o.ID, Status: st, OccurredAt: s.ts(s.now())})
	}
	for i := len(evs) - 1; i >= 0; i-- {
		s.emitLocked(evs[i])
	}
}

// CancelAfterAccept is the platform (or its customer) cancelling an order
// staff already accepted.
func (s *Server) CancelAfterAccept(orderID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o := s.orders[orderID]; o != nil {
		o.Status, o.CancelReason = "cancelled", "customer_request"
		s.touch(o)
		s.emitLocked(Event{Event: EventOrderCancelled, StoreID: o.StoreID, OrderID: o.ID, Status: o.Status})
	}
}

// SetAcceptWindow is accept_window(N s).
func (s *Server) SetAcceptWindow(d time.Duration) { s.mu.Lock(); s.window = d; s.mu.Unlock() }

// Expire auto-rejects every placed order whose accept_by has passed (the
// platform's own timer, run on the injected clock).
func (s *Server) Expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
}

func (s *Server) expireLocked() {
	now := s.now()
	ids := make([]string, 0, len(s.orders))
	for id := range s.orders {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		o := s.orders[id]
		if o.Status != "placed" {
			continue
		}
		if by, err := time.Parse(time.RFC3339, o.AcceptBy); err == nil && !now.Before(by) {
			o.Status = "expired"
			s.touch(o)
			s.emitLocked(Event{Event: EventOrderStatus, StoreID: o.StoreID, OrderID: o.ID, Status: o.Status})
		}
	}
}

// PartnerRefund records a partner-fault refund and announces it. It returns
// the refund id.
func (s *Server) PartnerRefund(orderID string, amount int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.orders[orderID]
	if o == nil {
		return ""
	}
	rid := fmt.Sprintf("rf-%s-%d", o.ID, len(o.Refunds)+1)
	o.Refunds = append(o.Refunds, Refund{RefundID: rid, Amount: amount})
	s.touch(o)
	s.emitLocked(Event{Event: EventOrderRefunded, StoreID: o.StoreID, OrderID: o.ID, RefundID: rid})
	return rid
}

// RepeatRefund is the platform's retry of a refund webhook: a new event id,
// the same refund id, nothing new recorded.
func (s *Server) RepeatRefund(orderID, refundID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o := s.orders[orderID]; o != nil {
		s.emitLocked(Event{Event: EventOrderRefunded, StoreID: o.StoreID, OrderID: o.ID, RefundID: refundID})
	}
}

// ConflictNext makes the next status call answer 409 bad_transition.
func (s *Server) ConflictNext() { s.mu.Lock(); s.conflict = true; s.mu.Unlock() }

// RateLimitNext makes the next n API calls answer 429 with Retry-After.
func (s *Server) RateLimitNext(n, retryAfterS int) {
	s.mu.Lock()
	s.rateN, s.retryAfter = n, retryAfterS
	s.mu.Unlock()
}

// FailNext makes the next n API calls answer 503 (5xx_then_ok).
func (s *Server) FailNext(n int) { s.mu.Lock(); s.failN = n; s.mu.Unlock() }

// BadRequestNext makes the next API call answer a bare 400 (an aggregator's
// "no" with no detail, which an adapter must never read as success).
func (s *Server) BadRequestNext() { s.mu.Lock(); s.badReq = true; s.mu.Unlock() }

// ExpireTokens invalidates every token issued so far (token_expiry).
func (s *Server) ExpireTokens() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for t := range s.tokens {
		s.tokens[t] = time.Time{}
	}
}

// BadSignatureNext signs the next webhook with a wrong secret.
func (s *Server) BadSignatureNext() { s.mu.Lock(); s.badSig = true; s.mu.Unlock() }

// WrongStoreNext makes the next webhook name storeID instead of its own
// store, validly signed (webhook_wrong_store).
func (s *Server) WrongStoreNext(storeID string) { s.mu.Lock(); s.wrongStore = storeID; s.mu.Unlock() }

// MenuResultNext sets the asynchronous result of the next menu upload.
func (s *Server) MenuResultNext(result string) { s.mu.Lock(); s.menuResult = result; s.mu.Unlock() }

// CloseStore is store_closed.
func (s *Server) CloseStore(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.stores[id]; st != nil {
		st.State = "closed"
	}
}

// LinkStore announces store.linked (the platform confirming our app).
func (s *Server) LinkStore(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.emitLocked(Event{Event: EventStoreLinked, StoreID: id})
}

// StoreState is open, paused or closed.
func (s *Server) StoreState(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.stores[id]; st != nil {
		return st.State
	}
	return ""
}

// StatusCalls counts the status changes applied to an order.
func (s *Server) StatusCalls(orderID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[orderID]
}

// OrderStatus is the platform's own status of an order.
func (s *Server) OrderStatus(orderID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if o := s.orders[orderID]; o != nil {
		return o.Status
	}
	return ""
}

// Fingerprint changes whenever anything the platform holds changes.
func (s *Server) Fingerprint() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, _ := json.Marshal(struct {
		O map[string]*Order
		S map[string]*store
	}{s.orders, s.stores})
	return string(b)
}

// ---- HTTP ----

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func errJSON(w http.ResponseWriter, code int, e string) {
	writeJSON(w, code, map[string]string{"error": e})
}

// ServeHTTP plays the auth host (token endpoint) and the API host.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host := strings.ToLower(r.Host)
	if i := strings.IndexByte(host, ':'); i >= 0 {
		host = host[:i]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch host {
	case s.auth:
		s.serveAuth(w, r)
	case s.api:
		s.serveAPI(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) serveAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/oauth2/token" {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil || r.PostForm.Get("grant_type") != "client_credentials" {
		errJSON(w, 400, "unsupported_grant_type")
		return
	}
	if r.PostForm.Get("client_id") != s.clientID || r.PostForm.Get("client_secret") != s.clientSe {
		errJSON(w, 401, "invalid_client")
		return
	}
	writeJSON(w, 200, map[string]any{"access_token": s.mintLocked(), "token_type": "Bearer", "expires_in": int(TokenLifetime / time.Second)})
}

func (s *Server) authorized(r *http.Request) (bool, string) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	exp, known := s.tokens[tok]
	switch {
	case !ok || !known:
		return false, "unauthorized"
	case !s.now().Before(exp):
		return false, "token_expired"
	}
	return true, ""
}

func (s *Server) serveAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		errJSON(w, http.StatusMethodNotAllowed, "nothing_is_deleted")
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 3 || parts[0] != "v1" || parts[1] != "stores" {
		http.NotFound(w, r)
		return
	}
	if ok, code := s.authorized(r); !ok {
		errJSON(w, 401, code)
		return
	}
	if s.rateN > 0 {
		s.rateN--
		w.Header().Set("Retry-After", strconv.Itoa(s.retryAfter))
		errJSON(w, 429, "rate_limited")
		return
	}
	if s.failN > 0 {
		s.failN--
		errJSON(w, 503, "unavailable")
		return
	}
	if s.badReq {
		s.badReq = false
		w.WriteHeader(400)
		return
	}
	s.expireLocked()
	st := s.stores[parts[2]]
	if st == nil {
		errJSON(w, 404, "not_found")
		return
	}
	rest := parts[3:]
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		n := 0
		for _, o := range s.orders {
			if o.StoreID == st.ID {
				n++
			}
		}
		writeJSON(w, 200, map[string]any{"id": st.ID, "name": st.Name, "status": st.State, "order_count": n,
			"capabilities": map[string]string{"order_reject": "push", "cancel": "push", "prep": "order"}})
	case len(rest) == 1 && rest[0] == "orders" && r.Method == http.MethodGet:
		s.listOrders(w, r, st)
	case len(rest) == 2 && rest[0] == "orders" && r.Method == http.MethodGet:
		o := s.orders[rest[1]]
		if o == nil || o.StoreID != st.ID {
			errJSON(w, 404, "not_found")
			return
		}
		writeJSON(w, 200, o)
	case len(rest) == 3 && rest[0] == "orders" && rest[2] == "status" && r.Method == http.MethodPost:
		s.postStatus(w, r, st, rest[1])
	case len(rest) == 1 && rest[0] == "service" && r.Method == http.MethodPut:
		s.putService(w, r, st)
	case len(rest) == 1 && rest[0] == "menu" && r.Method == http.MethodPut:
		s.seq++
		up := fmt.Sprintf("up-%d", s.seq)
		res := s.menuResult
		if res == "" {
			res = "ok"
		}
		s.menuResult = ""
		writeJSON(w, 202, map[string]string{"upload_id": up})
		s.emitLocked(Event{Event: EventMenuResult, StoreID: st.ID, UploadID: up, Result: res})
	default:
		errJSON(w, 404, "not_found")
	}
}

func (s *Server) listOrders(w http.ResponseWriter, r *http.Request, st *store) {
	var since time.Time
	if v := r.URL.Query().Get("updated_since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			errJSON(w, 400, "invalid")
			return
		}
		since = t
	}
	out := []*Order{}
	for _, o := range s.orders {
		u, _ := time.Parse(time.RFC3339, o.UpdatedAt)
		if o.StoreID == st.ID && !u.Before(since) {
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt < out[j].UpdatedAt
		}
		return out[i].ID < out[j].ID
	})
	writeJSON(w, 200, map[string]any{"orders": out})
}

// statusTarget is the platform status each action moves to, and the statuses
// it may move from.
var statusTarget = map[string]struct {
	to   string
	from []string
}{
	"accept":    {"accepted", []string{"placed"}},
	"reject":    {"rejected", []string{"placed"}},
	"preparing": {"preparing", []string{"accepted"}},
	"ready":     {"ready", []string{"accepted", "preparing"}},
	"collected": {"picked_up", []string{"ready"}},
	"prep_time": {"", []string{"accepted", "preparing"}},
	"cancel":    {"cancelled", []string{"accepted", "preparing", "ready"}},
}

// StatusFor is the platform status an action targets ("" for prep_time).
func StatusFor(action string) string { return statusTarget[action].to }

func (s *Server) postStatus(w http.ResponseWriter, r *http.Request, st *store, id string) {
	key := r.Header.Get("Idempotency-Key")
	if a, ok := s.idem[key]; key != "" && ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(a.code)
		_, _ = w.Write(a.body)
		return
	}
	rec := &recorder{ResponseWriter: w}
	s.applyStatus(rec, r, st, id)
	if key != "" && rec.code != 0 && rec.code < 500 && rec.code != 429 {
		s.idem[key] = idemAnswer{code: rec.code, body: rec.body}
	}
}

type recorder struct {
	http.ResponseWriter
	code int
	body []byte
}

func (r *recorder) WriteHeader(c int) { r.code = c; r.ResponseWriter.WriteHeader(c) }
func (r *recorder) Write(b []byte) (int, error) {
	r.body = append(r.body, b...)
	return r.ResponseWriter.Write(b)
}

func (s *Server) applyStatus(w http.ResponseWriter, r *http.Request, st *store, id string) {
	var in struct {
		Action      string `json:"action"`
		Reason      string `json:"reason"`
		PrepMinutes int    `json:"prep_minutes"`
		OccurredAt  string `json:"occurred_at"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		errJSON(w, 400, "invalid")
		return
	}
	o := s.orders[id]
	if o == nil || o.StoreID != st.ID {
		errJSON(w, 404, "not_found")
		return
	}
	tgt, known := statusTarget[in.Action]
	if !known {
		errJSON(w, 400, "unknown_action")
		return
	}
	if st.State == "closed" {
		errJSON(w, 422, "store_closed")
		return
	}
	switch in.Action {
	case "accept", "prep_time":
		if in.PrepMinutes < 1 || in.PrepMinutes > 240 {
			errJSON(w, 400, "invalid_prep_minutes")
			return
		}
	case "reject":
		if !RejectReasons[in.Reason] {
			errJSON(w, 400, "invalid_reason")
			return
		}
	case "cancel":
		if in.Reason != "" && !CancelReasons[in.Reason] {
			errJSON(w, 400, "invalid_reason")
			return
		}
	}
	if o.Status == "expired" {
		writeJSON(w, 409, map[string]string{"error": "window_expired", "status": o.Status})
		return
	}
	allowed := false
	for _, f := range tgt.from {
		allowed = allowed || f == o.Status
	}
	if s.conflict || !allowed {
		s.conflict = false
		writeJSON(w, 409, map[string]string{"error": "bad_transition", "status": o.Status})
		return
	}
	switch in.Action {
	case "prep_time", "accept":
		o.PrepMinutes = in.PrepMinutes
	case "reject":
		o.RejectReason = in.Reason
	case "cancel":
		o.CancelReason = in.Reason
	}
	if tgt.to != "" {
		o.Status = tgt.to
	}
	s.touch(o)
	s.calls[o.ID]++
	writeJSON(w, 200, map[string]any{"id": o.ID, "status": o.Status, "version": o.Version})
}

func (s *Server) putService(w http.ResponseWriter, r *http.Request, st *store) {
	var in struct {
		State  string `json:"state"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || (in.State != "open" && in.State != "paused") {
		errJSON(w, 400, "invalid")
		return
	}
	if st.State == "closed" {
		errJSON(w, 422, "store_closed")
		return
	}
	st.State = in.State
	writeJSON(w, 200, map[string]string{"id": st.ID, "status": st.State})
}
