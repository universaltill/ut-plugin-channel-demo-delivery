package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/universaltill/universal-till/sdk/plugin/channel"
)

// Neutral webhook events of the cloud's app-level route (ut-cloud
// channelhook app.go) that the SDK of this pin has no constant for.
const (
	EventStoreLinked = "store_linked"
	EventMenuResult  = "menu_result"
)

// Handlers is the adapter's whole surface. No OAuth callback (client
// credentials: the host holds them), no import (the cloud catalogue is the
// master; menu push waits for channel_menu_read, ut-docs#6994) and no contact
// (declared absent: staff contact the customer through the platform).
func Handlers() channel.Handlers {
	return channel.Handlers{
		channel.AskConnectTest: connectTest,
		channel.AskRegister:    register,
		channel.AskWebhook:     webhook,
		channel.AskFetch:       fetch,
		channel.AskOutbox:      drainOutbox,
		channel.AskTick:        tick,
	}
}

type apiStore struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Status       string            `json:"status"`
	OrderCount   int64             `json:"order_count"`
	Capabilities map[string]string `json:"capabilities"`
}

// connectTest reads the bound store and writes nothing.
func connectTest(channel.Event) (any, error) {
	var st apiStore
	if err := getJSON("", &st); err != nil {
		return nil, err
	}
	return channel.ConnectTestResult{AccountName: clip(st.Name, 100), Orders: st.OrderCount}, nil
}

// register confirms that the store the connection is bound to is the one the
// merchant named, and reports what the platform allows. The callback address
// is the host's and is never logged.
func register(ev channel.Event) (any, error) {
	var in channel.RegisterInput
	if err := ev.Decode(&in); err != nil || !storeRefRe.MatchString(in.StoreRef) {
		return nil, errors.New("register input names no valid store")
	}
	var st apiStore
	if err := getJSON("", &st); err != nil {
		return nil, err
	}
	if st.ID != in.StoreRef {
		return nil, errors.New("the platform store is not the one named")
	}
	caps := map[string]string{}
	for _, k := range []string{channel.CapOrderReject, channel.CapCancel, channel.CapPrep} {
		switch v := st.Capabilities[k]; v {
		case channel.DirPush, "absent", "order", "store", "none":
			caps[k] = v
		}
	}
	return channel.RegisterResult{StoreRef: st.ID, Capabilities: caps}, nil
}

// wireEvent is the platform's webhook body: a doorbell. Only these fields are
// decoded.
type wireEvent struct {
	EventID  string `json:"event_id"`
	Event    string `json:"event"`
	StoreID  string `json:"store_id"`
	OrderID  string `json:"order_id"`
	RefundID string `json:"refund_id"`
	UploadID string `json:"upload_id"`
	// OccurredAt is the platform's own event time; the host drops an event
	// older than its dedupe window by it (a captured request replayed later).
	OccurredAt string `json:"occurred_at"`
}

// webhook parses a webhook the host has already verified (signature over the
// raw bytes, ADR-0215 Decision 5). It has no tenant context: it makes no host
// call but Log, persists nothing, and says only what happened and to which
// store. The host resolves the tenant from its own confirmed binding of the
// store, and re-fetches the order with AskFetch (a doorbell, Decision 2).
func webhook(ev channel.Event) (any, error) {
	var in channel.WebhookInput
	if err := ev.Decode(&in); err != nil {
		return nil, errors.New("webhook input is not valid JSON")
	}
	var w wireEvent
	dec := json.NewDecoder(bytes.NewReader(in.Body))
	if err := dec.Decode(&w); err != nil {
		return nil, refuse("bad_json")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, refuse("trailing_data")
	}
	if !storeRefRe.MatchString(w.StoreID) || !okID(w.EventID) {
		return nil, refuse("bad_envelope")
	}
	res := channel.WebhookResult{DedupeID: "evt:" + w.EventID, StoreRef: w.StoreID}
	// Forwarded as RFC 3339 UTC (the form the host accepts); a valid time in
	// another offset is converted, an unparseable one is left out rather than
	// failing a genuine webhook.
	if t, err := time.Parse(time.RFC3339, w.OccurredAt); err == nil && len(w.OccurredAt) <= 40 {
		res.OccurredAt = t.UTC().Format(time.RFC3339)
	}
	switch w.Event {
	case "order.placed", "order.status_changed", "order.cancelled":
		if !okID(w.OrderID) {
			return nil, refuse("bad_order_id")
		}
		res.Event, res.ResourceIDs = channel.EventOrderChanged, []string{w.OrderID}
	case "order.refunded":
		// A platform retry carries a new event id but the same refund id: the
		// refund is deduplicated by refund_id (ADR-0215 Decision 5).
		if !okID(w.OrderID) || !okID(w.RefundID) {
			return nil, refuse("bad_refund_id")
		}
		res.Event, res.ResourceIDs, res.DedupeID = channel.EventOrderChanged, []string{w.OrderID}, "refund:"+w.RefundID
	case "store.linked":
		res.Event = EventStoreLinked
	case "menu.upload_result":
		if !okID(w.UploadID) {
			return nil, refuse("bad_upload_id")
		}
		res.Event, res.DedupeID = EventMenuResult, "menu:"+w.UploadID
	default:
		res.Event = channel.EventOther
	}
	return res, nil
}

// refuse logs a parse refusal by code and fails the ask, so the host answers
// non-2xx and the platform retries.
func refuse(code string) error {
	channel.Log(channel.LevelWarn, "webhook.refused", map[string]any{"code": code})
	return errors.New("webhook refused: " + code)
}
