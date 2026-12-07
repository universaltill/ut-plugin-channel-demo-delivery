//go:build !wasip1

package fakeserver

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/universaltill/ut-plugin-channel-demo-delivery/internal/fakeplatform"
)

const maxControlBody = 64 << 10

// ctl is the control API: every Decision 12 trigger, the clock, and read-only
// state. Plain HTTP on loopback; every route needs the per-run bearer token.
type ctl struct {
	srv          *fakeplatform.Server
	clk          *offsetClock
	tokHash      [sha256.Size]byte
	deliveries   func() []DeliveryRecord
	defaultStore string
}

func newControl(srv *fakeplatform.Server, clk *offsetClock, token string, deliveries func() []DeliveryRecord) *ctl {
	return &ctl{srv: srv, clk: clk, tokHash: sha256.Sum256([]byte(token)), deliveries: deliveries}
}

type apiErr struct {
	status int
	code   string
	msg    string
}

func bad(msg string) *apiErr { return &apiErr{400, "bad_request", msg} }

func reply(w http.ResponseWriter, status int, data any, e *apiErr) {
	body := map[string]any{"data": data, "error": nil}
	if e != nil {
		status = e.status
		body = map[string]any{"data": nil, "error": map[string]string{"code": e.code, "message": e.msg}}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (c *ctl) authorized(r *http.Request) bool {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	h := sha256.Sum256([]byte(tok))
	return subtle.ConstantTimeCompare(h[:], c.tokHash[:]) == 1 && ok
}

func (c *ctl) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !c.authorized(r) {
		reply(w, 0, nil, &apiErr{401, "unauthorized", "missing or wrong control token"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxControlBody)
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 2 || parts[0] != "v1" {
		reply(w, 0, nil, &apiErr{404, "not_found", "unknown route"})
		return
	}
	var (
		data any
		e    *apiErr
		want = http.MethodGet
	)
	switch {
	case len(parts) == 3 && parts[1] == "triggers":
		want = http.MethodPost
		t, ok := triggers[parts[2]]
		if !ok {
			e = &apiErr{404, "unknown_trigger", "unknown trigger"}
		} else if r.Method != want {
			e = &apiErr{405, "method_not_allowed", "use POST"}
		} else {
			data, e = t(c, r.Body)
		}
	case len(parts) == 3 && parts[1] == "clock" && parts[2] == "advance":
		want = http.MethodPost
		if r.Method != want {
			e = &apiErr{405, "method_not_allowed", "use POST"}
		} else {
			data, e = trig(advance)(c, r.Body)
		}
	case len(parts) == 2 && parts[1] == "deliveries":
		if r.Method != want {
			e = &apiErr{405, "method_not_allowed", "use GET"}
		} else {
			data = c.deliveries()
		}
	case len(parts) == 3 && (parts[1] == "orders" || parts[1] == "stores"):
		if r.Method != want {
			e = &apiErr{405, "method_not_allowed", "use GET"}
		} else if !idRe.MatchString(parts[2]) {
			e = bad("invalid id")
		} else if parts[1] == "orders" {
			data, e = c.order(parts[2])
		} else {
			data, e = c.store(parts[2])
		}
	default:
		e = &apiErr{404, "not_found", "unknown route"}
	}
	reply(w, http.StatusOK, data, e)
}

func (c *ctl) order(id string) (any, *apiErr) {
	st := c.srv.OrderStatus(id)
	if st == "" {
		return nil, &apiErr{404, "unknown_order", "unknown order"}
	}
	return map[string]any{"status": st, "status_calls": c.srv.StatusCalls(id)}, nil
}

func (c *ctl) store(id string) (any, *apiErr) {
	st := c.srv.StoreState(id)
	if st == "" {
		return nil, &apiErr{404, "unknown_store", "unknown store"}
	}
	return map[string]any{"state": st}, nil
}

// storeOK validates a store id argument: well formed and one this run has.
func (c *ctl) storeOK(id string) *apiErr {
	if !idRe.MatchString(id) || c.srv.StoreState(id) == "" {
		return bad("unknown store")
	}
	return nil
}

// orderOK validates an order id argument.
func (c *ctl) orderOK(id string) *apiErr {
	if !idRe.MatchString(id) {
		return bad("invalid order id")
	}
	if c.srv.OrderStatus(id) == "" {
		return &apiErr{404, "unknown_order", "unknown order"}
	}
	return nil
}

// trigger decodes its own arguments (unknown fields refused) and runs.
type trigger func(c *ctl, body io.Reader) (any, *apiErr)

func trig[A any](f func(c *ctl, a A) (any, *apiErr)) trigger {
	return func(c *ctl, body io.Reader) (any, *apiErr) {
		var a A
		dec := json.NewDecoder(body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&a); err != nil && !errors.Is(err, io.EOF) {
			return nil, bad("invalid JSON body")
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return nil, bad("invalid JSON body")
		}
		return f(c, a)
	}
}

type none struct{}

func inRange(v, lo, hi int) bool { return v >= lo && v <= hi }

func advance(c *ctl, a struct {
	Seconds int `json:"seconds"`
}) (any, *apiErr) {
	if !inRange(a.Seconds, 1, 86400) {
		return nil, bad("seconds must be 1..86400")
	}
	c.clk.Advance(time.Duration(a.Seconds) * time.Second)
	return map[string]any{}, nil
}

// triggers is the Decision 12 table; the test fails on a missing row.
var triggers = map[string]trigger{
	"new_order": trig(func(c *ctl, a struct {
		Store         string `json:"store"`
		Scheduled     bool   `json:"scheduled"`
		Service       string `json:"service"`
		WithModifiers bool   `json:"with_modifiers"`
		WithNote      bool   `json:"with_note"`
		Note          string `json:"note"`
		LineNote      string `json:"line_note"`
		BadTotal      bool   `json:"bad_total"`
	}) (any, *apiErr) {
		if a.Store == "" {
			a.Store = c.defaultStore
		}
		if a.Store != "" {
			if e := c.storeOK(a.Store); e != nil {
				return nil, e
			}
		}
		if a.Service != "" && a.Service != "delivery" && a.Service != "collection" {
			return nil, bad("service must be delivery or collection")
		}
		if len(a.Note) > 2000 || len(a.LineNote) > 2000 {
			return nil, bad("note too long")
		}
		id := c.srv.NewOrder(fakeplatform.OrderSpec{Store: a.Store, Scheduled: a.Scheduled, Service: a.Service,
			WithModifiers: a.WithModifiers, WithNote: a.WithNote, Note: a.Note, LineNote: a.LineNote, BadTotal: a.BadTotal})
		if id == "" {
			return nil, &apiErr{409, "store_not_open", "the store does not take orders"}
		}
		return map[string]string{"order_id": id}, nil
	}),
	"duplicate_webhook": trig(func(c *ctl, _ none) (any, *apiErr) { c.srv.DuplicateWebhook(); return map[string]any{}, nil }),
	"out_of_order_events": trig(func(c *ctl, a struct {
		OrderID  string   `json:"order_id"`
		Statuses []string `json:"statuses"`
	}) (any, *apiErr) {
		if e := c.orderOK(a.OrderID); e != nil {
			return nil, e
		}
		if !inRange(len(a.Statuses), 1, 10) {
			return nil, bad("statuses must hold 1..10 entries")
		}
		for _, s := range a.Statuses {
			if !idRe.MatchString(s) {
				return nil, bad("invalid status")
			}
		}
		c.srv.OutOfOrderEvents(a.OrderID, a.Statuses...)
		return map[string]any{}, nil
	}),
	"cancel_after_accept": trig(func(c *ctl, a struct {
		OrderID string `json:"order_id"`
	}) (any, *apiErr) {
		if e := c.orderOK(a.OrderID); e != nil {
			return nil, e
		}
		c.srv.CancelAfterAccept(a.OrderID)
		return map[string]any{}, nil
	}),
	"accept_window": trig(func(c *ctl, a struct {
		Seconds int `json:"seconds"`
	}) (any, *apiErr) {
		if !inRange(a.Seconds, 1, 86400) {
			return nil, bad("seconds must be 1..86400")
		}
		c.srv.SetAcceptWindow(time.Duration(a.Seconds) * time.Second)
		return map[string]any{}, nil
	}),
	"expire": trig(func(c *ctl, _ none) (any, *apiErr) { c.srv.Expire(); return map[string]any{}, nil }),
	"partner_refund": trig(func(c *ctl, a struct {
		OrderID string `json:"order_id"`
		Amount  int64  `json:"amount"`
	}) (any, *apiErr) {
		if e := c.orderOK(a.OrderID); e != nil {
			return nil, e
		}
		if a.Amount < 1 || a.Amount > 1_000_000_000 {
			return nil, bad("amount must be a positive number of minor units")
		}
		return map[string]string{"refund_id": c.srv.PartnerRefund(a.OrderID, a.Amount)}, nil
	}),
	"repeat_refund": trig(func(c *ctl, a struct {
		OrderID  string `json:"order_id"`
		RefundID string `json:"refund_id"`
	}) (any, *apiErr) {
		if e := c.orderOK(a.OrderID); e != nil {
			return nil, e
		}
		if !idRe.MatchString(a.RefundID) {
			return nil, bad("invalid refund id")
		}
		c.srv.RepeatRefund(a.OrderID, a.RefundID)
		return map[string]any{}, nil
	}),
	"conflict_next": trig(func(c *ctl, _ none) (any, *apiErr) { c.srv.ConflictNext(); return map[string]any{}, nil }),
	"rate_limit_next": trig(func(c *ctl, a struct {
		N          int `json:"n"`
		RetryAfter int `json:"retry_after_s"`
	}) (any, *apiErr) {
		if !inRange(a.N, 1, 100) || !inRange(a.RetryAfter, 0, 3600) {
			return nil, bad("n must be 1..100 and retry_after_s 0..3600")
		}
		c.srv.RateLimitNext(a.N, a.RetryAfter)
		return map[string]any{}, nil
	}),
	"fail_next": trig(func(c *ctl, a struct {
		N int `json:"n"`
	}) (any, *apiErr) {
		if !inRange(a.N, 1, 100) {
			return nil, bad("n must be 1..100")
		}
		c.srv.FailNext(a.N)
		return map[string]any{}, nil
	}),
	"bad_request_next":   trig(func(c *ctl, _ none) (any, *apiErr) { c.srv.BadRequestNext(); return map[string]any{}, nil }),
	"expire_tokens":      trig(func(c *ctl, _ none) (any, *apiErr) { c.srv.ExpireTokens(); return map[string]any{}, nil }),
	"bad_signature_next": trig(func(c *ctl, _ none) (any, *apiErr) { c.srv.BadSignatureNext(); return map[string]any{}, nil }),
	"wrong_store_next": trig(func(c *ctl, a struct {
		Store string `json:"store"`
	}) (any, *apiErr) {
		if !idRe.MatchString(a.Store) {
			return nil, bad("invalid store id") // any well-formed id: the point is a store that is not the event's own
		}
		c.srv.WrongStoreNext(a.Store)
		return map[string]any{}, nil
	}),
	"menu_result_next": trig(func(c *ctl, a struct {
		Result string `json:"result"`
	}) (any, *apiErr) {
		if a.Result != "ok" && a.Result != "error" {
			return nil, bad("result must be ok or error")
		}
		c.srv.MenuResultNext(a.Result)
		return map[string]any{}, nil
	}),
	"close_store": trig(func(c *ctl, a struct {
		Store string `json:"store"`
	}) (any, *apiErr) {
		if e := c.storeOK(a.Store); e != nil {
			return nil, e
		}
		c.srv.CloseStore(a.Store)
		return map[string]any{}, nil
	}),
	"link_store": trig(func(c *ctl, a struct {
		Store string `json:"store"`
	}) (any, *apiErr) {
		if !idRe.MatchString(a.Store) {
			return nil, bad("invalid store id") // store.linked may name a store this run has not got yet
		}
		c.srv.LinkStore(a.Store)
		return map[string]any{}, nil
	}),
}
