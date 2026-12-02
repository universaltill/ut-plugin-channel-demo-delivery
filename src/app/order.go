package app

import (
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/universaltill/universal-till/sdk/plugin/channel"
)

// Order is the record this adapter submits: the SDK's channel.Order plus the
// delivery additions of sales-channel-v1.md section 14.3 (the `delivery`
// object, the order `note`, and per line `modifiers` and `note`). Lines
// shadows the embedded Order.Lines with the extended line. There is no
// customer field at all.
type Order struct {
	channel.Order
	Lines    []Line    `json:"lines"`
	Delivery *Delivery `json:"delivery,omitempty"`
	// Note is the customer's free text as written (it may hold an allergy or
	// a phone number). It is handed to the host, which seals it and erases it
	// on the 72-hour clock; it is never logged here.
	Note string `json:"note,omitempty"`
}

// Line is channel.OrderLine plus modifiers and a line note.
type Line struct {
	channel.OrderLine
	Modifiers []Modifier `json:"modifiers,omitempty"`
	Note      string     `json:"note,omitempty"`
}

// Modifier is a chosen option. PriceDeltaMinor is informational: it is
// already inside the line's UnitPriceMinor. Name is the second exemption of
// the personal-data gate (contract 9.3), at most 256 bytes.
type Modifier struct {
	ExternalID      string `json:"external_id"`
	Name            string `json:"name"`
	Qty             int64  `json:"qty"`
	PriceDeltaMinor int64  `json:"price_delta_minor"`
}

// Delivery is the section 14.3 `delivery` object, minus the keys the cloud
// owns (`writeback`, `expired_by_platform`).
type Delivery struct {
	Service          string `json:"service"`
	AcceptBy         string `json:"accept_by,omitempty"`
	ScheduledStartAt string `json:"scheduled_start_at,omitempty"`
	PrepMinutes      int    `json:"prep_minutes,omitempty"`
	CourierRef       string `json:"courier_ref,omitempty"`
	PickupCode       string `json:"pickup_code,omitempty"`
	TipMinor         int64  `json:"tip_minor,omitempty"`
	Fees             []Fee  `json:"fees,omitempty"`
}

// Fee is informational, outside total_minor.
type Fee struct {
	Kind        string `json:"kind"`
	AmountMinor int64  `json:"amount_minor"`
}

// apiOrder is the platform's order. Only these fields are decoded: the
// platform's `customer` object (name, phone, address) is NOT, so it cannot
// reach a record, a log, a cursor or an ack. Keep it so.
type apiOrder struct {
	ID           string    `json:"id"`
	StoreID      string    `json:"store_id"`
	DisplayID    string    `json:"display_id"`
	Status       string    `json:"status"`
	PlacedAt     string    `json:"placed_at"`
	UpdatedAt    string    `json:"updated_at"`
	Version      int64     `json:"version"`
	Service      string    `json:"service"`
	ScheduledFor string    `json:"scheduled_for"`
	AcceptBy     string    `json:"accept_by"`
	PrepMinutes  int       `json:"prep_minutes"`
	Currency     string    `json:"currency"`
	Items        []apiItem `json:"items"`
	Note         string    `json:"note"`
	DeliveryFee  int64     `json:"delivery_fee"`
	DeliveryTax  int64     `json:"delivery_fee_tax_bp"`
	Tip          int64     `json:"tip"`
	Fees         []struct {
		Kind   string `json:"kind"`
		Amount int64  `json:"amount"`
	} `json:"fees"`
	Total      int64  `json:"total"`
	CourierRef string `json:"courier_ref"`
	PickupCode string `json:"pickup_code"`
	Refunds    []struct {
		RefundID string `json:"refund_id"`
		Amount   int64  `json:"amount"`
	} `json:"refunds"`
}

type apiItem struct {
	ID        string `json:"id"`
	PLU       string `json:"plu"`
	Name      string `json:"name"`
	Quantity  int64  `json:"quantity"`
	UnitPrice int64  `json:"unit_price"`
	TaxRateBP int64  `json:"tax_rate_bp"`
	Modifiers []struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Quantity int64  `json:"quantity"`
		Price    int64  `json:"price"`
	} `json:"modifiers"`
	Note string `json:"note"`
}

// Contract bounds (sales-channel-v1.md 14.3).
const (
	maxNoteBytes      = 500
	maxModifierName   = 256
	maxLineName       = 250
	maxLines          = 200
	maxModifiers      = 50
	maxFetchIDs       = 250
	orderPageLimit    = 50
	cursorOrdersSince = "orders.since"
)

// statusMap is the platform's status to the contract's reported status. An
// order the platform expired itself reports "rejected" (it ended unaccepted);
// the cloud owns `delivery.expired_by_platform`.
var statusMap = map[string]string{
	"placed": "new", "accepted": "accepted", "rejected": "rejected", "expired": "rejected",
	"preparing": "preparing", "ready": "ready", "picked_up": "collected", "cancelled": "cancelled",
}

// refusal is an order this adapter will not submit, by the contract's
// refusal code (never the order's content).
type refusal struct{ code string }

func (r *refusal) Error() string { return "order refused: " + r.code }

func utc(s string) (string, bool) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return "", false
	}
	return t.UTC().Format(time.RFC3339), true
}

// mapOrder turns the platform's order into the contract record. It refuses
// (never truncates or repairs) a note over 500 bytes, totals that do not add
// up, and anything malformed.
func mapOrder(o apiOrder) (Order, error) {
	malformed := &refusal{channel.RefusedMalformed}
	placed, ok := utc(o.PlacedAt)
	status, known := statusMap[o.Status]
	if !okID(o.ID) || !ok || !known || o.Version < 1 || len(o.Currency) != 3 || len(o.Items) == 0 || len(o.Items) > maxLines {
		return Order{}, malformed
	}
	if o.Service != "delivery" && o.Service != "collection" {
		return Order{}, malformed
	}
	if len(o.Note) > maxNoteBytes {
		return Order{}, &refusal{channel.RefusedNoteTooLong}
	}
	out := Order{Order: channel.Order{
		Identity:            channel.Identity{ExternalID: o.ID, ExternalVersion: fmt.Sprintf("%010d", o.Version)},
		OrderNumber:         clip(o.DisplayID, 64),
		PlacedAt:            placed,
		Currency:            o.Currency,
		Status:              status,
		ShippingMinor:       o.DeliveryFee,
		ShippingTaxBP:       o.DeliveryTax,
		ShippingTaxIncluded: true,
	}, Note: o.Note}
	if out.OrderNumber == "" {
		out.OrderNumber = o.ID
	}
	var sum int64 = o.DeliveryFee
	for _, it := range o.Items {
		if !okID(it.ID) || it.Quantity < 1 || it.UnitPrice < 0 || it.TaxRateBP < 0 || it.TaxRateBP > 10000 || it.Name == "" || len(it.Modifiers) > maxModifiers {
			return Order{}, malformed
		}
		if len(it.Note) > maxNoteBytes {
			return Order{}, &refusal{channel.RefusedNoteTooLong}
		}
		l := Line{OrderLine: channel.OrderLine{ExternalID: it.ID, SKU: clip(it.PLU, 64), Name: clip(it.Name, maxLineName),
			Qty: it.Quantity, UnitPriceMinor: it.UnitPrice, TaxBP: it.TaxRateBP, TaxIncluded: true}, Note: it.Note}
		for _, m := range it.Modifiers {
			if !okID(m.ID) || m.Name == "" || m.Quantity < 1 || m.Price < 0 {
				return Order{}, malformed
			}
			l.Modifiers = append(l.Modifiers, Modifier{ExternalID: m.ID, Name: clip(m.Name, maxModifierName), Qty: m.Quantity, PriceDeltaMinor: m.Price})
			l.UnitPriceMinor += m.Price * m.Quantity
		}
		sum += l.UnitPriceMinor * l.Qty
		out.Lines = append(out.Lines, l)
	}
	if sum != o.Total {
		return Order{}, &refusal{channel.RefusedTotalMismatch}
	}
	out.TotalMinor = o.Total
	for _, r := range o.Refunds {
		out.RefundTotalMinor += r.Amount
	}
	if out.RefundTotalMinor < 0 || out.RefundTotalMinor > out.TotalMinor {
		return Order{}, malformed
	}
	if out.RefundTotalMinor > 0 {
		out.Status = "partially_refunded"
		if out.RefundTotalMinor == out.TotalMinor {
			out.Status = "refunded"
		}
	}
	d := &Delivery{Service: o.Service, PrepMinutes: o.PrepMinutes, CourierRef: clip(o.CourierRef, 64), PickupCode: clip(o.PickupCode, 32), TipMinor: o.Tip}
	if d.PrepMinutes < 0 || d.PrepMinutes > 1440 || d.TipMinor < 0 {
		return Order{}, malformed
	}
	if o.Status == "placed" {
		if t, ok := utc(o.AcceptBy); ok {
			d.AcceptBy = t
		}
	}
	if o.ScheduledFor != "" {
		t, ok := utc(o.ScheduledFor)
		if !ok {
			return Order{}, malformed
		}
		d.ScheduledStartAt = t
	}
	for _, f := range o.Fees {
		if f.Kind == "" || f.Amount < 0 || len(d.Fees) >= 20 {
			return Order{}, malformed
		}
		d.Fees = append(d.Fees, Fee{Kind: clip(f.Kind, 64), AmountMinor: f.Amount})
	}
	out.Delivery = d
	return out, nil
}

// fetchOne re-reads one order. A missing order is (nil, nil).
func fetchOne(id string) (*apiOrder, error) {
	var o apiOrder
	if err := getJSON("/orders/"+esc(id), &o); err != nil {
		var se *statusError
		if errors.As(err, &se) && se.Status == 404 {
			return nil, nil
		}
		return nil, err
	}
	return &o, nil
}

// submitOrders maps and submits; refused orders are logged by code and
// external id only and never submitted.
func submitOrders(orders []apiOrder) error {
	var recs []Order
	for _, o := range orders {
		rec, err := mapOrder(o)
		var rf *refusal
		if errors.As(err, &rf) {
			f := map[string]any{"code": rf.code}
			if okID(o.ID) {
				f["order"] = o.ID
			}
			channel.Log(channel.LevelWarn, "order.refused", f)
			continue
		}
		recs = append(recs, rec)
	}
	for len(recs) > 0 {
		n := min(len(recs), channel.MaxBatchRecords)
		res, err := channel.Submit(channel.KindOrder, recs[:n])
		if err != nil {
			return err
		}
		rejected := 0
		for _, r := range res {
			if r.Status == channel.ResultRejected {
				rejected++
			}
		}
		if rejected > 0 {
			channel.Log(channel.LevelWarn, "submit.rejected", map[string]any{"rejected": rejected, "of": len(res)})
		}
		recs = recs[n:]
	}
	return nil
}

// fetch re-reads the named orders (the host's answer to a doorbell webhook)
// and submits them.
func fetch(ev channel.Event) (any, error) {
	var in channel.FetchInput
	if err := ev.Decode(&in); err != nil {
		return nil, errors.New("fetch input is not valid JSON")
	}
	if len(in.ResourceIDs) > maxFetchIDs {
		in.ResourceIDs = in.ResourceIDs[:maxFetchIDs]
	}
	var got []apiOrder
	for _, id := range in.ResourceIDs {
		if !okID(id) {
			continue
		}
		o, err := fetchOne(id)
		if err != nil {
			return nil, err
		}
		if o != nil {
			got = append(got, *o)
		}
	}
	if err := submitOrders(got); err != nil {
		return nil, err
	}
	return map[string]any{"fetched": len(got)}, nil
}

// tick is the reconcile safety net for a missed webhook: orders updated since
// the cursor.
func tick(channel.Event) (any, error) {
	since := ""
	if b, err := channel.CursorGet(cursorOrdersSince); err == nil && timeRe.Match(b) {
		since = string(b)
	}
	path := "/orders?limit=" + fmt.Sprint(orderPageLimit)
	if since != "" {
		path += "&updated_since=" + url.QueryEscape(since)
	}
	var page struct {
		Orders []apiOrder `json:"orders"`
	}
	if err := getJSON(path, &page); err != nil {
		return nil, err
	}
	if err := submitOrders(page.Orders); err != nil {
		return nil, err
	}
	newest := since
	for _, o := range page.Orders {
		if t, ok := utc(o.UpdatedAt); ok && t > newest {
			newest = t
		}
	}
	if newest != since {
		if err := channel.CursorSet(cursorOrdersSince, []byte(newest)); err != nil {
			return nil, err
		}
	}
	return map[string]any{"orders": len(page.Orders)}, nil
}
